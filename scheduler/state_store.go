package main

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

// StateStore owns the physical state files and the immutable identity map. It
// is the only handle the daemon, the status server, the workers and the CLIs
// hold: every write is routed to the file that owns the row, and every read
// that spans scopes is combined here.
type StateStore struct {
	layout storageLayout
	ident  storageIdentityMap
	files  map[storageRole]*StateDB
	order  []storageRole

	mu sync.Mutex
	// pendingAcks is keyed by the OWNING strategy, so a transaction that
	// persists one book can only acknowledge that book's actions. Keying by
	// scope alone would let a single-strategy save delete a queue row whose
	// effect is still only in memory for another strategy.
	pendingAcks    map[string][]int64
	appliedActions map[storageKey]bool
	failures       map[RiskPartition]int
	saveExtra      func(tx *sql.Tx, role storageRole) error
	holdSignal     func(p RiskPartition, held bool)
	holdCauses     func(p RiskPartition, causes []string)
	limitRecovery  limitRecoveryHold
	ledgerSlot     chan struct{}
	stampers       map[storageRole]*stateCommitStamper
	journalCopies  map[storageRole]ledgerJournalCopy
}

type limitRecoveryHold struct {
	startup    bool
	unreadable string
	failed     map[int64]int64
}

func newStateStore(layout storageLayout, ident storageIdentityMap) *StateStore {
	return &StateStore{
		layout:         layout,
		ident:          ident,
		files:          make(map[storageRole]*StateDB, len(layout.Files)),
		pendingAcks:    make(map[string][]int64),
		appliedActions: make(map[storageKey]bool),
		failures:       make(map[RiskPartition]int),
		ledgerSlot:     make(chan struct{}, 1),
		stampers:       make(map[storageRole]*stateCommitStamper),
	}
}

func OpenStateStore(layout storageLayout, ident storageIdentityMap) (*StateStore, error) {
	return openStateStoreWithRoles(layout, ident, openStateDBForRole)
}

// OpenStateStoreReadOnly opens every file with no schema DDL and no migration,
// for the one-shot reporting modes and the inspection command.
func OpenStateStoreReadOnly(layout storageLayout, ident storageIdentityMap) (*StateStore, error) {
	return openStateStoreWith(layout, ident, openStateDBReadOnly)
}

func openStateStoreWith(layout storageLayout, ident storageIdentityMap, open func(string) (*StateDB, error)) (*StateStore, error) {
	return openStateStoreWithRoles(layout, ident, func(path string, _ storageRole) (*StateDB, error) { return open(path) })
}

func openStateStoreWithRoles(layout storageLayout, ident storageIdentityMap, open func(string, storageRole) (*StateDB, error)) (*StateStore, error) {
	st := newStateStore(layout, ident)
	for _, spec := range layout.Files {
		db, err := open(spec.Path, spec.Role)
		if err != nil {
			st.Close()
			return nil, fmt.Errorf("open %s state file %q: %w", spec.Role, spec.Path, err)
		}
		db.role = spec.Role
		db.ident = ident.fileIdentity(spec.Role)
		st.files[spec.Role] = db
		st.order = append(st.order, spec.Role)
	}
	return st, nil
}

// singleFileStore wraps one already-open handle so the legacy single-file
// helpers and the tests keep working through the same surface.
func singleFileStore(sdb *StateDB) *StateStore {
	st := newStateStore(storageLayout{Files: []storageFileSpec{{
		Role:       storageRolePrimary,
		Path:       sdb.path,
		Partitions: []RiskPartition{livePartition, defaultPaperPartition},
	}}}, storageIdentityMap{})
	st.files[storageRolePrimary] = sdb
	st.order = []storageRole{storageRolePrimary}
	return st
}

func (st *StateStore) Close() error {
	if st == nil {
		return nil
	}
	var firstErr error
	for _, role := range st.order {
		if db := st.files[role]; db != nil {
			if err := db.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

func (st *StateStore) Split() bool {
	return st != nil && st.layout.Split
}

func (st *StateStore) Layout() storageLayout {
	if st == nil {
		return storageLayout{}
	}
	return st.layout
}

func (st *StateStore) file(role storageRole) *StateDB {
	if st == nil {
		return nil
	}
	return st.files[role]
}

func (st *StateStore) primary() *StateDB {
	return st.file(storageRolePrimary)
}

// liveFile resolves the handle that owns the live-only tables: wallet ledgers,
// transfers, the cashflow journal and resting limit orders.
func (st *StateStore) liveFile() (*StateDB, error) {
	if st == nil {
		return nil, fmt.Errorf("state store unavailable")
	}
	db := st.primary()
	if db == nil {
		return nil, fmt.Errorf("primary state file unavailable")
	}
	return db, nil
}

func (st *StateStore) hasLiveScope() bool {
	return st != nil && st.ident.hasScope(ScopeLive)
}

// scopeForRole stamps combined reads. A file that owns both modes cannot name
// one, so the row stays unscoped exactly as the single-file store always did.
func (st *StateStore) scopeForRole(role storageRole) PortfolioScope {
	scopes := st.layout.scopesForRole(role)
	if len(scopes) != 1 {
		return scopeUnassigned
	}
	return scopes[0]
}

func (st *StateStore) fileForRole(role storageRole) (*StateDB, error) {
	if st == nil {
		return nil, fmt.Errorf("state store unavailable")
	}
	db := st.file(role)
	if db == nil {
		return nil, fmt.Errorf("no %s state file", role)
	}
	return db, nil
}

// dbForStrategy resolves the file that owns one strategy's books. Unknown
// ownership is an error before any mutation, never a guess.
func (st *StateStore) dbForStrategy(processID string) (*StateDB, error) {
	if st == nil {
		return nil, fmt.Errorf("state store unavailable")
	}
	if !st.layout.Split {
		db := st.primary()
		if db == nil {
			return nil, fmt.Errorf("primary state file unavailable")
		}
		return db, nil
	}
	ident, ok := st.ident.storageFor(processID)
	if !ok {
		return nil, fmt.Errorf("strategy %q has no storage owner", processID)
	}
	db := st.file(ident.Role)
	if db == nil {
		return nil, fmt.Errorf("no %s state file for strategy %q", ident.Role, processID)
	}
	return db, nil
}

func (st *StateStore) settingsJournalIdentity(processID string) (storageRole, string, error) {
	db, err := st.dbForStrategy(processID)
	if err != nil {
		return "", "", err
	}
	sid, err := db.toStorageID(processID)
	if err != nil {
		return "", "", err
	}
	return db.storageRoleOf(), sid, nil
}

func (st *StateStore) scopeForStrategy(processID string) (PortfolioScope, bool) {
	if st == nil {
		return scopeUnassigned, false
	}
	return st.ident.scopeFor(processID)
}

func (st *StateStore) partitionForStrategy(processID string) (RiskPartition, bool) {
	if st == nil {
		return unassignedPartition, false
	}
	return st.ident.partitionFor(processID)
}

func (st *StateStore) ownedProcessIDs(ids []string, role storageRole) []string {
	if !st.layout.Split {
		return ids
	}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if ident, ok := st.ident.storageFor(id); ok && ident.Role == role {
			out = append(out, id)
		}
	}
	return out
}

// ---------------------------------------------------------------- saving

func (st *StateStore) buildRequest(state *AppState, role storageRole, parts []RiskPartition, fullFile, writeMeta bool) scopeSaveRequest {
	owned := make(map[RiskPartition]bool, len(parts))
	for _, p := range parts {
		owned[p] = true
	}
	scopes := scopesOfPartitions(parts)
	scopeOf := make(map[string]PortfolioScope, len(state.Strategies))
	ids := make([]string, 0, len(state.Strategies))
	for id := range state.Strategies {
		part, mapped := st.ident.partitionFor(id)
		if !mapped {
			// No identity entry: the legacy single-file store, where the
			// primary owns every row. A split layout never guesses.
			if st.layout.Split || !fullFile {
				continue
			}
			scopeOf[id] = scopeUnassigned
			ids = append(ids, id)
			continue
		}
		if !owned[part] {
			continue
		}
		scopeOf[id] = part.Scope
		ids = append(ids, id)
	}
	sort.Strings(ids)
	states := make([]*StrategyState, 0, len(ids))
	for _, id := range ids {
		if s := state.Strategies[id]; s != nil {
			states = append(states, s)
		}
	}
	return scopeSaveRequest{
		Strategies:      states,
		ScopeOf:         scopeOf,
		Scopes:          scopes,
		Partitions:      parts,
		FullFile:        fullFile,
		IncludeUnscoped: fullFile && !st.layout.Split,
		WriteMeta:       writeMeta,
		AckActionID:     st.acksForStrategies(ids),
		Extra:           st.saveExtraFor(role),
	}
}

func (st *StateStore) saveExtraFor(role storageRole) func(tx *sql.Tx) error {
	if st.saveExtra == nil {
		return nil
	}
	extra := st.saveExtra
	return func(tx *sql.Tx) error { return extra(tx, role) }
}

// scopesOfPartitions reduces a file's partitions to the distinct execution
// modes its SQL filter needs, in the stable order live then paper.
func scopesOfPartitions(parts []RiskPartition) []PortfolioScope {
	hasLive := false
	hasPaper := false
	for _, p := range parts {
		switch p.Scope {
		case ScopeLive:
			hasLive = true
		case ScopePaper:
			hasPaper = true
		}
	}
	out := make([]PortfolioScope, 0, 2)
	if hasLive {
		out = append(out, ScopeLive)
	}
	if hasPaper {
		out = append(out, ScopePaper)
	}
	return out
}

// SaveAll persists every partition, one transaction per physical file. A failed
// file leaves its partitions' in-memory state untouched for retry; the other
// files' committed effects are already durable and are never replayed.
func (st *StateStore) SaveAll(state *AppState) map[RiskPartition]error {
	return st.SaveAllCycle(state, nil)
}

func (st *StateStore) SaveAllCycle(state *AppState, probe func(role storageRole) stateSaveHook) map[RiskPartition]error {
	out := make(map[RiskPartition]error, 2)
	if st == nil || state == nil {
		return out
	}
	for _, role := range st.order {
		db := st.file(role)
		parts := st.layout.partitionsForRole(role)
		req := st.buildRequest(state, role, parts, true, role == storageRolePrimary)
		if probe != nil {
			req.AfterCommit = probe(role)
		}
		err := st.saveStamped(db, state, req, role)
		if err == nil {
			st.clearAcks(strategyIDs(req.Strategies))
		}
		for _, p := range parts {
			out[p] = err
			st.recordSaveOutcome(p, err)
		}
	}
	return out
}

// SavePartition persists one partition's books and risk row. Where one file
// owns more than one partition it replaces only that partition's rows, so the
// other partition's books survive.
func (st *StateStore) SavePartition(state *AppState, p RiskPartition) error {
	if st == nil || state == nil {
		return fmt.Errorf("state store unavailable")
	}
	role := st.layout.roleForPartition(p)
	db := st.file(role)
	if db == nil {
		return fmt.Errorf("no %s state file for the %s partition", role, partitionLabel(p))
	}
	fullFile := len(st.layout.partitionsForRole(role)) == 1
	req := st.buildRequest(state, role, []RiskPartition{p}, fullFile, fullFile && role == storageRolePrimary)
	err := db.saveStateSubset(state, req)
	if err == nil {
		st.clearAcks(strategyIDs(req.Strategies))
	}
	st.recordSaveOutcome(p, err)
	return err
}

func (st *StateStore) SaveStrategyBook(s *StrategyState) error {
	return st.saveStrategyBookQueueing(s, nil)
}

// SaveStrategyBookQueueingManualAction persists the book and the queued action
// atomically. An operator recovery that placed exchange-side orders records the
// new ids and the row that repairs the daemon's memory in one transaction, so a
// rejected write can never leave a restored order resting with nothing naming
// it and nothing holding the cycle back.
func (st *StateStore) SaveStrategyBookQueueingManualAction(s *StrategyState, a PendingManualAction) error {
	if s != nil && a.StrategyID != s.ID {
		return fmt.Errorf("queued action names strategy %q, the book names %q", a.StrategyID, s.ID)
	}
	return st.saveStrategyBookQueueing(s, &a)
}

func (st *StateStore) saveStrategyBookQueueing(s *StrategyState, queue *PendingManualAction) error {
	if st == nil || s == nil {
		return fmt.Errorf("state store unavailable")
	}
	if s.robinhoodPartitionSavePending {
		return fmt.Errorf("strategy %s holds a shared Robinhood settlement that commits only with a full live partition save", s.ID)
	}
	db, err := st.dbForStrategy(s.ID)
	if err != nil {
		return err
	}
	scope, _ := st.scopeForStrategy(s.ID)
	acks := st.acksForStrategies([]string{s.ID})
	if err := db.saveStrategyBookWithAcks(s, scope, acks, queue); err != nil {
		return err
	}
	st.clearAcks([]string{s.ID})
	return nil
}

// ------------------------------------------------- manual action acknowledgement

// recordAppliedManualAction marks an action applied in memory and queues its
// acknowledgement for the transaction that persists the effect. A failed action
// never reaches this set, so it survives every later success.
func (st *StateStore) recordAppliedManualAction(strategyID string, role storageRole, id int64) {
	if st == nil {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	key := storageKey{Role: role, ID: fmt.Sprintf("%d", id)}
	if st.appliedActions[key] {
		return
	}
	st.appliedActions[key] = true
	st.pendingAcks[strategyID] = append(st.pendingAcks[strategyID], id)
}

func (st *StateStore) manualActionApplied(role storageRole, id int64) bool {
	if st == nil {
		return false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.appliedActions[storageKey{Role: role, ID: fmt.Sprintf("%d", id)}]
}

func (st *StateStore) acksForStrategies(ids []string) []int64 {
	if st == nil {
		return nil
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	var out []int64
	for _, id := range ids {
		out = append(out, st.pendingAcks[id]...)
	}
	return out
}

func (st *StateStore) clearAcks(ids []string) {
	if st == nil {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	for _, id := range ids {
		ident, ok := st.ident.storageFor(id)
		role := storageRolePrimary
		if ok {
			role = ident.Role
		}
		for _, actionID := range st.pendingAcks[id] {
			delete(st.appliedActions, storageKey{Role: role, ID: fmt.Sprintf("%d", actionID)})
		}
		delete(st.pendingAcks, id)
	}
}

// strategyIDs names the books one save request covers, for acknowledgement.
func strategyIDs(states []*StrategyState) []string {
	out := make([]string, 0, len(states))
	for _, s := range states {
		if s != nil {
			out = append(out, s.ID)
		}
	}
	return out
}

// ------------------------------------------------------- persistence hold

var stateSaveOutcomeFault = func(p RiskPartition) error { return nil }

func (st *StateStore) recordSaveOutcome(p RiskPartition, err error) {
	if st == nil {
		return
	}
	if err == nil {
		err = stateSaveOutcomeFault(p)
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if err != nil {
		st.failures[p]++
	} else {
		delete(st.failures, p)
	}
	st.emitHoldLocked(p)
}

func (st *StateStore) emitHoldLocked(p RiskPartition) {
	causes := st.holdCausesLocked(p)
	if st.holdCauses != nil {
		st.holdCauses(p, causes)
		return
	}
	if st.holdSignal != nil {
		st.holdSignal(p, len(causes) > 0)
	}
}

func (st *StateStore) setHoldSignal(signal func(p RiskPartition, held bool)) {
	if st == nil {
		return
	}
	st.mu.Lock()
	st.holdSignal = signal
	st.mu.Unlock()
}

func (st *StateStore) setHoldCauseSignal(signal func(p RiskPartition, causes []string)) {
	if st == nil {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.holdCauses = signal
	seen := make(map[RiskPartition]bool)
	for _, spec := range st.layout.Files {
		for _, p := range st.layout.partitionsForRole(spec.Role) {
			if !seen[p] {
				seen[p] = true
				st.emitHoldLocked(p)
			}
		}
	}
}

func (st *StateStore) saveFailures(p RiskPartition) int {
	if st == nil {
		return 0
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.failures[p]
}

const (
	persistenceHoldSaveFailed          = "save_failed"
	persistenceHoldLimitQueueStartup   = "limit_queue_startup"
	persistenceHoldLimitQueueUnread    = "limit_queue_unreadable"
	persistenceHoldLimitCommitRetrying = "limit_fill_commit"
)

func persistenceHoldCauseText(cause string) (string, bool) {
	switch cause {
	case persistenceHoldSaveFailed:
		return "a state save failed and no later save succeeded", true
	case persistenceHoldLimitQueueStartup:
		return "the scheduler has not finished its first pass over the resting limit order queue since it started", true
	case persistenceHoldLimitQueueUnread:
		return "the resting limit order queue could not be read, so a filled order may not be booked yet", true
	case persistenceHoldLimitCommitRetrying:
		return "a proven limit fill could not be committed with its book and is waiting for a retry", true
	}
	return "", false
}

func (st *StateStore) holdCausesLocked(p RiskPartition) []string {
	var causes []string
	if st.failures[p] > 0 {
		causes = append(causes, persistenceHoldSaveFailed)
	}
	if p == livePartition {
		if st.limitRecovery.startup {
			causes = append(causes, persistenceHoldLimitQueueStartup)
		}
		if st.limitRecovery.unreadable != "" {
			causes = append(causes, persistenceHoldLimitQueueUnread)
		}
		if len(st.limitRecovery.failed) > 0 {
			causes = append(causes, persistenceHoldLimitCommitRetrying)
		}
	}
	return causes
}

func (st *StateStore) persistenceHoldCauses(p RiskPartition) []string {
	if st == nil {
		return nil
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.holdCausesLocked(p)
}

// persistenceHoldsPartition reports an unacknowledged save failure, and for the
// live partition a resting limit queue that is not yet verified, unreadable or
// waiting on a failed fill commit. While it holds, the partition takes no
// position-increasing action; closes, trailing stops, ratchet, protection sync
// and hedge management keep running.
func (st *StateStore) persistenceHoldsPartition(p RiskPartition) bool {
	return len(st.persistenceHoldCauses(p)) > 0
}

func (st *StateStore) persistenceHoldReason(p RiskPartition) string {
	causes := st.persistenceHoldCauses(p)
	if len(causes) == 0 {
		return ""
	}
	texts := make([]string, 0, len(causes))
	for _, c := range causes {
		if text, ok := persistenceHoldCauseText(c); ok {
			texts = append(texts, text)
		}
	}
	return strings.Join(texts, "; ")
}

func (st *StateStore) beginLimitRecovery() {
	if st == nil {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.limitRecovery.startup = true
	st.emitHoldLocked(livePartition)
}

func (st *StateStore) noteLimitFillCommitFailed(rows map[int64]int64) {
	if st == nil || len(rows) == 0 {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.limitRecovery.failed == nil {
		st.limitRecovery.failed = make(map[int64]int64)
	}
	for id, oid := range rows {
		st.limitRecovery.failed[id] = oid
	}
	st.emitHoldLocked(livePartition)
}

func (st *StateStore) clearLimitFillCommitFailed(id int64) {
	if st == nil {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if _, ok := st.limitRecovery.failed[id]; !ok {
		return
	}
	delete(st.limitRecovery.failed, id)
	st.emitHoldLocked(livePartition)
}

func (st *StateStore) limitFillCommitPending() map[int64]int64 {
	if st == nil {
		return nil
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	out := make(map[int64]int64, len(st.limitRecovery.failed))
	for id, oid := range st.limitRecovery.failed {
		out[id] = oid
	}
	return out
}

type limitRecoveryPass struct {
	read       bool
	unreadable string
	present    map[int64]int64
	deferred   bool
}

func (st *StateStore) finishLimitRecoveryPass(pass limitRecoveryPass) {
	if st == nil {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.limitRecovery.unreadable = pass.unreadable
	if pass.read && pass.unreadable == "" {
		for id, oid := range st.limitRecovery.failed {
			if got, ok := pass.present[id]; !ok || got != oid {
				delete(st.limitRecovery.failed, id)
			}
		}
		if !pass.deferred {
			st.limitRecovery.startup = false
		}
	}
	st.emitHoldLocked(livePartition)
}

// ------------------------------------------------------------ routed writes

func (st *StateStore) InsertTrade(strategyID string, trade Trade) error {
	db, err := st.dbForStrategy(strategyID)
	if err != nil {
		return err
	}
	return db.InsertTrade(strategyID, trade)
}

func (st *StateStore) ReconcileModelOnlyClose(u modelOnlyCloseCorrection) error {
	db, err := st.dbForStrategy(u.StrategyID)
	if err != nil {
		return err
	}
	return db.ReconcileModelOnlyClose(u)
}

func (st *StateStore) LoadModelOnlyCloseBasis(strategyID, symbol, closeReason string, closedAt time.Time) (*modelOnlyClosedBasis, error) {
	db, err := st.dbForStrategy(strategyID)
	if err != nil {
		return nil, err
	}
	return db.LoadModelOnlyCloseBasis(strategyID, symbol, closeReason, closedAt)
}

func (st *StateStore) MarkModelOnlyCloseAbandoned(strategyID, symbol string, ts time.Time) error {
	db, err := st.dbForStrategy(strategyID)
	if err != nil {
		return err
	}
	return db.MarkModelOnlyCloseAbandoned(strategyID, symbol, ts)
}

func (st *StateStore) SetInitialCapital(strategyID string, value float64) error {
	db, err := st.dbForStrategy(strategyID)
	if err != nil {
		return err
	}
	return db.SetInitialCapital(strategyID, value)
}

func (st *StateStore) PersistSharedWalletPoolStateTransition(s *StrategyState) error {
	if s == nil {
		return fmt.Errorf("strategy state is nil")
	}
	db, err := st.dbForStrategy(s.ID)
	if err != nil {
		return err
	}
	return db.PersistSharedWalletPoolStateTransition(s)
}

func (st *StateStore) InsertPendingManualAction(a PendingManualAction) error {
	db, err := st.dbForStrategy(a.StrategyID)
	if err != nil {
		return err
	}
	if err := db.InsertPendingManualAction(a); err != nil {
		return err
	}
	if a.ExchangeOrderID != "" {
		settleBookedHLSends(st, a.StrategyID)
	}
	return nil
}

// InsertTradeDiagnostics stamps the owning scope on the row so the background
// worker can name the file it must update.
func (st *StateStore) InsertTradeDiagnostics(row *TradeDiagnosticsRow) error {
	if row == nil {
		return fmt.Errorf("nil diagnostics row")
	}
	db, err := st.dbForStrategy(row.StrategyID)
	if err != nil {
		return err
	}
	scope, _ := st.scopeForStrategy(row.StrategyID)
	row.Scope = scope
	row.SourceRole = db.storageRoleOf()
	return db.InsertTradeDiagnostics(row)
}

// UpdateTradeDiagnosticsMetrics needs the owning file's role: a bare row
// identifier cannot choose a file, and with several paper files a scope alone
// cannot either.
func (st *StateStore) UpdateTradeDiagnosticsMetrics(role storageRole, rowID int64, timeframe string, m *tradeQualityMetrics, status string) error {
	if st == nil {
		return fmt.Errorf("state store unavailable")
	}
	if st.layout.Split && role == "" {
		return fmt.Errorf("diagnostics row %d carries no source file; refusing to guess a state file", rowID)
	}
	if role == "" {
		role = storageRolePrimary
	}
	db, err := st.fileForRole(role)
	if err != nil {
		return err
	}
	return db.UpdateTradeDiagnosticsMetrics(rowID, timeframe, m, status)
}

func (st *StateStore) UpdateTradeStampedFields(strategyID string, ts time.Time, entryATR float64, stopLossOID int64, stopLossTriggerPx float64, tpOIDs []int64, stopLossATRMult *float64, tpTiersJSON string) error {
	db, err := st.dbForStrategy(strategyID)
	if err != nil {
		return err
	}
	return db.UpdateTradeStampedFields(strategyID, ts, entryATR, stopLossOID, stopLossTriggerPx, tpOIDs, stopLossATRMult, tpTiersJSON)
}

func (st *StateStore) HasTradeWithExchangeOrderID(strategyID, exchangeOrderID string) (bool, error) {
	db, err := st.dbForStrategy(strategyID)
	if err != nil {
		return false, err
	}
	return db.HasTradeWithExchangeOrderID(strategyID, exchangeOrderID)
}

// storeLiveDB resolves the primary handle for a live-only table write. A
// resolution failure is reported once and the caller skips that ingestion, so a
// misconfigured layout never writes exchange ledger rows into the wrong file.
func storeLiveDB(store *StateStore) *StateDB {
	db, err := store.liveFile()
	if err != nil {
		fmt.Fprintf(os.Stderr, "[storage] WARN: %v\n", err)
		return nil
	}
	return db
}

// allPartitionsSaveBlocked reports the existing three-strike rule, now per
// partition: every active partition must be blocked before a whole cycle is
// skipped.
func allPartitionsSaveBlocked(store *StateStore, cfg *Config) bool {
	if store == nil || cfg == nil {
		return false
	}
	parts := activePartitions(cfg.Strategies)
	if len(parts) == 0 {
		return false
	}
	for _, p := range parts {
		if store.saveFailures(p) < 3 {
			return false
		}
	}
	return true
}

// partitionSaveBlocked reports the three-strike skip for one partition.
func partitionSaveBlocked(store *StateStore, p RiskPartition) bool {
	return store != nil && store.saveFailures(p) >= 3
}

// dueStrategiesPersistable drops the strategies of any partition whose saves
// have failed three times running; every other partition keeps trading.
func dueStrategiesPersistable(store *StateStore, due []StrategyConfig) []StrategyConfig {
	if store == nil {
		return due
	}
	out := make([]StrategyConfig, 0, len(due))
	for _, sc := range due {
		if partitionSaveBlocked(store, partitionFor(sc)) {
			continue
		}
		out = append(out, sc)
	}
	return out
}

// reportStateOwnershipFailure prints the singleton guard message for a failed
// ownership acquisition, naming the file and the holder.
func reportStateOwnershipFailure(err error) string {
	var locked *stateDBLockedError
	var msg string
	if errors.As(err, &locked) {
		msg = fmt.Sprintf("%s — refusing to start so this process can't double-trade against the same state files. If no other go-trader is actually running, the lock auto-releases on exit; check `pgrep -af go-trader`. (exit %d)", locked.Error(), ExitSingletonLock)
	} else {
		msg = fmt.Sprintf("could not acquire state file ownership: %v — refusing to start. (exit %d)", err, ExitSingletonLock)
	}
	fmt.Fprintf(os.Stderr, "[singleton] CRITICAL: %s\n", msg)
	return msg
}

// sendStartupRefusalDM pages the owner about a refusal that systemd keeps down
// under RestartPreventExitStatus. Every such exit must reach the notifier, not
// stderr alone.
func sendStartupRefusalDM(notifier *MultiNotifier, guard, msg string) bool {
	if notifier == nil || !notifier.HasOwner() {
		return false
	}
	return notifier.SendOwnerDMDelivered(fmt.Sprintf("**%s** — %s", guard, msg))
}

// storageRefusalDMBody names each rejection so the owner can act without the
// journal.
func storageRefusalDMBody(si storageInspection) string {
	var b strings.Builder
	fmt.Fprintf(&b, "refusing to start with a rejected storage layout (exit %d):", ExitStorageOwnership)
	for _, r := range si.Rejections {
		b.WriteString("\n- ")
		b.WriteString(r)
	}
	return b.String()
}

// manualActionLock takes the manual-action lock of the file that owns one
// strategy. Manual commands coexist with a running daemon, so they take this
// lock only, never file ownership.
func (st *StateStore) manualActionLock(strategyID string) (func(), error) {
	db, err := st.dbForStrategy(strategyID)
	if err != nil {
		return nil, err
	}
	return acquireManualActionFileLock(db.path)
}

// openToolStateStore opens every state file for a CLI command. Migrations run
// exactly as they always did, and no ownership lock is taken: manual commands
// coexist with a running daemon through the per-file manual-action lock.
func openToolStateStore(cfg *Config) (*StateStore, error) {
	layout, err := resolveStorageLayout(cfg)
	if err != nil {
		return nil, err
	}
	ident, err := buildStorageIdentityMap(cfg, layout)
	if err != nil {
		return nil, err
	}
	return OpenStateStore(layout, ident)
}

// openToolStateStoreReadOnly opens every existing state file with no DDL and no
// migration, for reporting commands.
func openToolStateStoreReadOnly(cfg *Config) (*StateStore, error) {
	layout, err := resolveStorageLayout(cfg)
	if err != nil {
		return nil, err
	}
	ident, err := buildStorageIdentityMap(cfg, layout)
	if err != nil {
		return nil, err
	}
	present := storageLayout{Split: layout.Split}
	for _, spec := range layout.Files {
		if _, statErr := os.Stat(spec.Canonical); statErr != nil {
			continue
		}
		present.Files = append(present.Files, spec)
	}
	if len(present.Files) == 0 {
		return nil, fmt.Errorf("no state file exists yet")
	}
	return OpenStateStoreReadOnly(present, ident)
}

// acquireBackfillOwnership takes file ownership plus every file's manual-action
// lock for the apply window, so a backfill can never race a scheduler or a
// manual write. It replaces the old process-name probe.
func acquireBackfillOwnership(cfg *Config) (release func(), err error) {
	layout, err := resolveStorageLayout(cfg)
	if err != nil {
		return nil, err
	}
	owned, err := acquireStateOwnership(layout.Files)
	if err != nil {
		return nil, err
	}
	var manualLocks []func()
	releaseAll := func() {
		for i := len(manualLocks) - 1; i >= 0; i-- {
			manualLocks[i]()
		}
		owned.Release()
	}
	for _, spec := range layout.Files {
		unlock, lockErr := acquireManualActionFileLock(spec.Path)
		if lockErr != nil {
			releaseAll()
			return nil, lockErr
		}
		manualLocks = append(manualLocks, unlock)
	}
	return releaseAll, nil
}

// bindPlanToStore stamps a plan with the file and stored identifier it was
// built against, so applying it to another file is refused.
func bindPlanToStore(store *StateStore, procID string) (storageRole, string, error) {
	db, err := store.dbForStrategy(procID)
	if err != nil {
		return "", "", err
	}
	storageID, err := db.toStorageID(procID)
	if err != nil {
		return "", "", err
	}
	return db.storageRoleOf(), storageID, nil
}

// readOnly reports a store whose files were opened with no DDL and no write
// path: the one-shot reporting modes and every inspection command.
func (st *StateStore) readOnly() bool {
	if st == nil {
		return false
	}
	for _, role := range st.order {
		if db := st.file(role); db != nil && db.readOnly {
			return true
		}
	}
	return false
}

func (st *StateStore) LoadEntryGuards(state *AppState, cfgs []StrategyConfig, persisted map[string]bool) error {
	if st == nil || state == nil {
		return fmt.Errorf("state store unavailable")
	}
	byRole := make(map[storageRole]map[string]entryGuardLoadOwner)
	for _, sc := range cfgs {
		if sc.ID == "" {
			continue
		}
		db, err := st.dbForStrategy(sc.ID)
		if err != nil {
			return err
		}
		role := db.storageRoleOf()
		if byRole[role] == nil {
			byRole[role] = make(map[string]entryGuardLoadOwner)
		}
		part := partitionFor(sc)
		if mapped, ok := st.partitionForStrategy(sc.ID); ok && mapped != part {
			return fmt.Errorf("strategy %q is mapped to the %s partition, its configuration to %s", sc.ID, partitionLabel(mapped), partitionLabel(part))
		}
		byRole[role][sc.ID] = entryGuardLoadOwner{Partition: part, PreExisting: persisted[sc.ID]}
	}
	for _, role := range st.order {
		if byRole[role] == nil {
			continue
		}
		db := st.file(role)
		if db == nil {
			return fmt.Errorf("no %s state file", role)
		}
		guards, err := db.loadEntryGuards(byRole[role])
		if err != nil {
			return err
		}
		for id, g := range guards {
			if s := state.Strategies[id]; s != nil {
				s.EntryGuard = g
			}
		}
	}
	return nil
}

func (st *StateStore) ReserveEntryIntent(s *StrategyState, in *entryIntent) error {
	if s == nil {
		return fmt.Errorf("strategy state is nil")
	}
	db, err := st.dbForStrategy(s.ID)
	if err != nil {
		return err
	}
	return db.reserveEntryIntent(s, in)
}

func (st *StateStore) TransitionEntryIntent(strategyID string, in *entryIntent, from []string, to string) error {
	db, err := st.dbForStrategy(strategyID)
	if err != nil {
		return err
	}
	return db.transitionEntryIntent(strategyID, in, from, to)
}

func (st *StateStore) PersistEntryGuardProgress(s *StrategyState) error {
	if s == nil {
		return fmt.Errorf("strategy state is nil")
	}
	db, err := st.dbForStrategy(s.ID)
	if err != nil {
		return err
	}
	return db.persistEntryGuardProgress(s)
}

func (st *StateStore) ReadEntryIntent(strategyID string, p RiskPartition, intentID string) (*entryIntent, error) {
	db, err := st.dbForStrategy(strategyID)
	if err != nil {
		return nil, err
	}
	sid, err := db.entryOwner(strategyID, p)
	if err != nil {
		return nil, err
	}
	in, storedID, err := db.readEntryIntent(intentID)
	if err != nil {
		return nil, err
	}
	if storedID != sid || in.Partition != p {
		return nil, fmt.Errorf("attempt %s belongs to another strategy or partition", intentID)
	}
	in.StrategyID = strategyID
	return in, nil
}

func (st *StateStore) ReleaseEntryIntentByOperator(strategyID string, prior *entryIntent, evidenceJSON string, nowMs int64) error {
	db, err := st.dbForStrategy(strategyID)
	if err != nil {
		return err
	}
	return db.releaseEntryIntentByOperator(strategyID, prior, evidenceJSON, nowMs)
}

func (st *StateStore) MarkEntryIntentReplayDelivered(strategyID string, in *entryIntent, seq int64) error {
	db, err := st.dbForStrategy(strategyID)
	if err != nil {
		return err
	}
	return db.markEntryIntentReplayDelivered(strategyID, in, seq)
}

func (st *StateStore) LoadRobinhoodOrderGuards(state *AppState, cfgs []StrategyConfig) error {
	if st == nil || state == nil {
		return fmt.Errorf("state store unavailable")
	}
	for _, sc := range cfgs {
		if !isRobinhoodLiveSpot(sc) {
			continue
		}
		if s := state.Strategies[sc.ID]; s != nil {
			s.RobinhoodOrders = newRobinhoodOrderGuard()
		}
	}
	owned, err := st.ownedUnresolvedRobinhoodAttempts(cfgs)
	if err != nil {
		return err
	}
	for _, o := range owned {
		s := state.Strategies[o.ProcID]
		if s == nil || s.RobinhoodOrders == nil {
			return fmt.Errorf("unresolved Robinhood order attempt %s belongs to strategy %q, which has no state", o.Attempt.AttemptID, o.ProcID)
		}
		o.Attempt.StrategyID = o.ProcID
		s.RobinhoodOrders.Attempts[o.Attempt.AttemptID] = o.Attempt
	}
	return nil
}

func (st *StateStore) ReadRobinhoodAttempt(strategyID, attemptID string) (*robinhoodOrderAttempt, error) {
	db, err := st.dbForStrategy(strategyID)
	if err != nil {
		return nil, err
	}
	sid, err := db.robinhoodAttemptOwner(strategyID)
	if err != nil {
		return nil, err
	}
	a, storedID, err := db.readRobinhoodAttempt(attemptID)
	if err != nil {
		return nil, err
	}
	if storedID != sid {
		return nil, fmt.Errorf("attempt %s belongs to another strategy", attemptID)
	}
	a.StrategyID = strategyID
	return a, nil
}

func robinhoodRoleOwnsLive(layout storageLayout, role storageRole) bool {
	if !layout.Split {
		return true
	}
	for _, scope := range layout.scopesForRole(role) {
		if scope == ScopeLive {
			return true
		}
	}
	return false
}
