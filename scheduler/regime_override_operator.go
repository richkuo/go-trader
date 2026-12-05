package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	regimeOverrideQueueCap       = 16
	regimeOverrideLockAttempt    = 2 * time.Second
	regimeOverrideHandlerWait    = 20 * time.Second
	regimeOverrideResultKeep     = 256
	regimeOverrideAlertMaxRetry  = 20
	regimeOverrideResultQueued   = "queued"
	regimeOverrideResultCommit   = "committed"
	regimeOverrideResultRefused  = "refused"
	regimeOverrideResultFailed   = "failed"
	regimeOverrideResultReplayed = "replayed"
)

type regimeOverrideRequest struct {
	RequestID        string `json:"request_id"`
	StrategyID       string `json:"strategy_id"`
	Action           string `json:"action"`
	Label            string `json:"label,omitempty"`
	Reason           string `json:"reason"`
	Actor            string `json:"actor"`
	TTLSeconds       int64  `json:"ttl_seconds,omitempty"`
	ExpectedRevision *int64 `json:"expected_revision,omitempty"`
	ConfigDigest     string `json:"config_digest,omitempty"`
}

func (r regimeOverrideRequest) digest() string {
	clone := r
	clone.RequestID = ""
	clone.ExpectedRevision = nil
	blob, _ := json.Marshal(clone)
	sum := sha256.Sum256(blob)
	return hex.EncodeToString(sum[:])
}

func (r regimeOverrideRequest) formatErrors() []string {
	var errs []string
	if !validRegimeOverrideRequestID(r.RequestID) {
		errs = append(errs, "request_id must be 16 to 64 characters of letters, digits, '-' or '_'")
	}
	if strings.TrimSpace(r.StrategyID) == "" {
		errs = append(errs, "strategy is required")
	}
	switch r.Action {
	case regimeOverrideActionSet:
		if strings.TrimSpace(r.Label) == "" {
			errs = append(errs, "a set needs --label")
		}
		if r.TTLSeconds < 0 {
			errs = append(errs, "the expiry must not be negative")
		}
		if r.TTLSeconds > 0 {
			ttl := time.Duration(r.TTLSeconds) * time.Second
			if ttl < regimeOverrideMinDuration || ttl > regimeOverrideMaxDuration {
				errs = append(errs, fmt.Sprintf("the expiry must be between %s and %s", regimeOverrideMinDuration, regimeOverrideMaxDuration))
			}
		}
	case regimeOverrideActionClear:
		if r.Label != "" || r.TTLSeconds != 0 {
			errs = append(errs, "a clear takes no label or expiry")
		}
	default:
		errs = append(errs, "action must be set or clear")
	}
	reason := strings.TrimSpace(r.Reason)
	if reason == "" {
		errs = append(errs, "a reason is required for the audit record")
	} else if len(reason) > regimeOverrideMaxReasonLen {
		errs = append(errs, fmt.Sprintf("the reason is longer than %d characters", regimeOverrideMaxReasonLen))
	}
	actor := strings.TrimSpace(r.Actor)
	if actor == "" || len(actor) > regimeOverrideMaxActorLen {
		errs = append(errs, "the actor must be 1 to 120 characters")
	}
	return errs
}

func validRegimeOverrideRequestID(id string) bool {
	if len(id) < 16 || len(id) > 64 {
		return false
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func newRegimeOverrideRequestID() string {
	raw, err := newManualRegimeRandomHex()
	if err != nil {
		return fmt.Sprintf("ro-%d", time.Now().UnixNano())
	}
	return "ro-" + raw[:32]
}

func regimeOverrideConfigDigest(sc StrategyConfig, rc *RegimeConfig) string {
	blob, _ := json.Marshal(struct {
		Strategy StrategyConfig `json:"strategy"`
		Regime   *RegimeConfig  `json:"regime"`
	}{sc, rc})
	sum := sha256.Sum256(blob)
	return hex.EncodeToString(sum[:16])
}

type regimeOverrideResult struct {
	RequestID  string    `json:"request_id"`
	StrategyID string    `json:"strategy_id"`
	Action     string    `json:"action"`
	State      string    `json:"state"`
	Detail     string    `json:"detail,omitempty"`
	Revision   int64     `json:"revision,omitempty"`
	Label      string    `json:"label,omitempty"`
	EventID    int64     `json:"event_id,omitempty"`
	UpdatedAt  time.Time `json:"updated_at"`
}

type regimeOverrideJob struct {
	req  regimeOverrideRequest
	done chan struct{}
	res  regimeOverrideResult
}

type regimeOverrideBoundaryDeps struct {
	ReadOnly bool
	Cfg      *Config
	Store    *StateStore
	Server   *StatusServer
	Notify   *MultiNotifier
	Now      func() time.Time
}

type regimeOverrideFileStatus struct {
	Role   string    `json:"role"`
	Error  string    `json:"error,omitempty"`
	ReadAt time.Time `json:"read_at"`
}

type regimeOverrideOperator struct {
	queue chan *regimeOverrideJob
	wake  chan struct{}
	now   func() time.Time

	mu            sync.Mutex
	inflight      map[string]*regimeOverrideJob
	results       map[string]regimeOverrideResult
	resultDigest  map[string]string
	resultOrder   []string
	rows          map[string]regimeOverrideRow
	lastVerified  map[string]regimeOverrideView
	files         []regimeOverrideFileStatus
	started       bool
	startedAlerts bool
	lastBoundary  time.Time
}

func newRegimeOverrideOperator() *regimeOverrideOperator {
	return &regimeOverrideOperator{
		queue:        make(chan *regimeOverrideJob, regimeOverrideQueueCap),
		wake:         make(chan struct{}, 1),
		now:          func() time.Time { return time.Now().UTC() },
		inflight:     map[string]*regimeOverrideJob{},
		results:      map[string]regimeOverrideResult{},
		resultDigest: map[string]string{},
		rows:         map[string]regimeOverrideRow{},
		lastVerified: map[string]regimeOverrideView{},
	}
}

var globalRegimeOverrideOperator *regimeOverrideOperator

func (o *regimeOverrideOperator) Wake() <-chan struct{} {
	if o == nil {
		return nil
	}
	return o.wake
}

var errRegimeOverrideQueueFull = errors.New("the regime override queue is full")

func (o *regimeOverrideOperator) submit(req regimeOverrideRequest) (*regimeOverrideJob, error) {
	if errs := req.formatErrors(); len(errs) > 0 {
		return nil, fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	o.mu.Lock()
	if job, ok := o.inflight[req.RequestID]; ok {
		o.mu.Unlock()
		if job.req.digest() != req.digest() {
			return nil, fmt.Errorf("request id %s is already queued with a different change", req.RequestID)
		}
		return job, nil
	}
	if prior, ok := o.results[req.RequestID]; ok {
		if o.resultDigest[req.RequestID] != req.digest() {
			o.mu.Unlock()
			return nil, fmt.Errorf("request id %s was already used for a different override change", req.RequestID)
		}
		if prior.State == regimeOverrideResultCommit || prior.State == regimeOverrideResultReplayed {
			o.mu.Unlock()
			job := &regimeOverrideJob{req: req, done: make(chan struct{}), res: prior}
			close(job.done)
			return job, nil
		}
		o.dropResultLocked(req.RequestID)
	}
	job := &regimeOverrideJob{req: req, done: make(chan struct{})}
	job.res = regimeOverrideResult{RequestID: req.RequestID, StrategyID: req.StrategyID, Action: req.Action, State: regimeOverrideResultQueued,
		Detail: "accepted; the scheduler commits it at its next cycle boundary", UpdatedAt: o.now()}
	select {
	case o.queue <- job:
	default:
		o.mu.Unlock()
		return nil, errRegimeOverrideQueueFull
	}
	o.inflight[req.RequestID] = job
	o.mu.Unlock()
	select {
	case o.wake <- struct{}{}:
	default:
	}
	return job, nil
}

func (o *regimeOverrideOperator) wait(job *regimeOverrideJob, d time.Duration) regimeOverrideResult {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-job.done:
	case <-timer.C:
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if r, ok := o.results[job.req.RequestID]; ok {
		return r
	}
	return job.res
}

func (o *regimeOverrideOperator) dropResultLocked(id string) {
	delete(o.results, id)
	delete(o.resultDigest, id)
	for i, cur := range o.resultOrder {
		if cur == id {
			o.resultOrder = append(o.resultOrder[:i], o.resultOrder[i+1:]...)
			break
		}
	}
}

func (o *regimeOverrideOperator) finish(job *regimeOverrideJob, res regimeOverrideResult) {
	res.UpdatedAt = o.now()
	o.mu.Lock()
	job.res = res
	if o.inflight[job.req.RequestID] == job {
		delete(o.inflight, job.req.RequestID)
	}
	if _, ok := o.results[res.RequestID]; !ok {
		o.resultOrder = append(o.resultOrder, res.RequestID)
	}
	o.results[res.RequestID] = res
	o.resultDigest[res.RequestID] = job.req.digest()
	for len(o.resultOrder) > regimeOverrideResultKeep {
		delete(o.results, o.resultOrder[0])
		delete(o.resultDigest, o.resultOrder[0])
		o.resultOrder = o.resultOrder[1:]
	}
	o.mu.Unlock()
	close(job.done)
}

type regimeOverrideLocks struct {
	release []func()
}

func (l *regimeOverrideLocks) unlock() {
	for i := len(l.release) - 1; i >= 0; i-- {
		l.release[i]()
	}
	l.release = nil
}

func lockRegimeOverrideFile(db *StateDB, strategyID string) (*regimeOverrideLocks, error) {
	locks := &regimeOverrideLocks{}
	release, err := acquireManualActionFileLockWithWait(db.path, regimeOverrideLockAttempt)
	if err != nil {
		return nil, fmt.Errorf("the owning state file's manual-action lock is busy: %v", err)
	}
	locks.release = append(locks.release, release)
	if strategyID != "" {
		deadline := time.Now().Add(regimeOverrideLockAttempt)
		for {
			if rel, ok := tryLockEntryAttempt(strategyID); ok {
				locks.release = append(locks.release, rel)
				break
			}
			if time.Now().After(deadline) {
				locks.unlock()
				return nil, fmt.Errorf("an entry attempt for %s is in progress", strategyID)
			}
			time.Sleep(25 * time.Millisecond)
		}
	}
	return locks, nil
}

func findStrategyConfig(cfg *Config, id string) (StrategyConfig, bool) {
	if cfg == nil {
		return StrategyConfig{}, false
	}
	for _, sc := range cfg.Strategies {
		if sc.ID == id {
			return sc, true
		}
	}
	return StrategyConfig{}, false
}

func (o *regimeOverrideOperator) RunBoundary(d regimeOverrideBoundaryDeps) {
	if o == nil || d.Cfg == nil || d.Store == nil {
		return
	}
	if d.Now == nil {
		d.Now = o.now
	}
	var outer []func()
	if d.Server != nil {
		d.Server.tradeActionMu.Lock()
		outer = append(outer, d.Server.tradeActionMu.Unlock)
		d.Server.configWriteMu.Lock()
		outer = append(outer, d.Server.configWriteMu.Unlock)
	}
	func() {
		defer func() {
			for i := len(outer) - 1; i >= 0; i-- {
				outer[i]()
			}
		}()
		now := d.Now().UTC()
		o.loadRows(d)
		if d.ReadOnly {
			o.publish(d.Cfg, d.Store, now)
			return
		}
		if !o.started {
			o.retireUnmatched(d, now)
			o.started = true
		}
		for {
			select {
			case job := <-o.queue:
				o.finish(job, o.apply(job.req, d, d.Now().UTC()))
				continue
			default:
			}
			break
		}
		o.expireDue(d, d.Now().UTC())
		o.publish(d.Cfg, d.Store, d.Now().UTC())
		o.mu.Lock()
		o.lastBoundary = now
		o.mu.Unlock()
	}()
	if !d.ReadOnly {
		o.deliverAlerts(d)
	}
}

func (o *regimeOverrideOperator) loadRows(d regimeOverrideBoundaryDeps) {
	rows := map[string]regimeOverrideRow{}
	var files []regimeOverrideFileStatus
	now := d.Now().UTC()
	failedRoles := map[storageRole]string{}
	for _, role := range d.Store.order {
		db := d.Store.file(role)
		st := regimeOverrideFileStatus{Role: string(role), ReadAt: now}
		loaded, err := db.loadRegimeOverrideRows()
		if err != nil {
			st.Error = err.Error()
			failedRoles[role] = err.Error()
			files = append(files, st)
			continue
		}
		known := db.regimeOverrideStorageIDsKnown()
		for _, r := range loaded {
			if known != nil && !known[r.StorageID] {
				r.StrategyID = ""
			}
			key := r.StrategyID
			if key == "" {
				key = "\x00" + string(role) + "\x00" + r.Partition.String() + "\x00" + r.StorageID
			}
			rows[key] = r
		}
		files = append(files, st)
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	for key, prior := range o.rows {
		if prior.StrategyID == "" {
			continue
		}
		db, err := d.Store.dbForStrategy(prior.StrategyID)
		if err != nil {
			continue
		}
		if _, failed := failedRoles[db.storageRoleOf()]; failed {
			if _, ok := rows[key]; !ok {
				rows[key] = prior
			}
		}
	}
	o.rows = rows
	o.files = files
}

func (o *regimeOverrideOperator) fileReadError(d regimeOverrideBoundaryDeps, strategyID string) string {
	db, err := d.Store.dbForStrategy(strategyID)
	if err != nil {
		return err.Error()
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, f := range o.files {
		if f.Role == string(db.storageRoleOf()) && f.Error != "" {
			return f.Error
		}
	}
	return ""
}

func (o *regimeOverrideOperator) rowMatchesConfig(r regimeOverrideRow, cfg *Config, store *StateStore) bool {
	if r.StrategyID == "" {
		return false
	}
	sc, ok := findStrategyConfig(cfg, r.StrategyID)
	if !ok || partitionFor(sc) != r.Partition || r.Fingerprint != regimeOverrideFingerprint(sc) {
		return false
	}
	if _, err := store.dbForStrategy(sc.ID); err != nil {
		return false
	}
	return true
}

func (o *regimeOverrideOperator) retireUnmatched(d regimeOverrideBoundaryDeps, now time.Time) {
	o.mu.Lock()
	var stale []regimeOverrideRow
	for _, r := range o.rows {
		if r.State == regimeOverrideStateActive && !o.rowMatchesConfig(r, d.Cfg, d.Store) {
			stale = append(stale, r)
		}
	}
	o.mu.Unlock()
	sort.Slice(stale, func(i, j int) bool { return stale[i].StorageID < stale[j].StorageID })
	for _, r := range stale {
		db := o.fileForRow(d.Store, r)
		if db == nil {
			log.Printf("[regime-override] WARN: an active override row for stored strategy %q (%s) has no owning state file; it stays in place and no strategy reads it", r.StorageID, r.Partition)
			continue
		}
		ch := regimeOverrideChange{Partition: r.Partition, StrategyID: r.StorageID, Fingerprint: r.Fingerprint, Action: regimeOverrideActionRetire,
			Actor: "go-trader", Reason: "the strategy that set this override is no longer configured with the same identity, so a later strategy cannot inherit it", At: now, ExpectedRevision: r.Revision}
		commit, err := db.commitRegimeOverrideChangeRaw(ch, r.StorageID)
		if err != nil {
			log.Printf("[regime-override] CRITICAL: could not retire the active override for stored strategy %q (%s): %v", r.StorageID, r.Partition, err)
			continue
		}
		log.Printf("[regime-override] retired the active override %q for stored strategy %q (%s) at startup: no configured strategy with the same identity owns it (revision %d)", r.Label, r.StorageID, r.Partition, commit.Row.Revision)
		o.mu.Lock()
		for key, cur := range o.rows {
			if cur.StorageID == r.StorageID && cur.Partition == r.Partition {
				commit.Row.StrategyID = cur.StrategyID
				o.rows[key] = commit.Row
			}
		}
		o.mu.Unlock()
	}
}

func (o *regimeOverrideOperator) fileForRow(store *StateStore, r regimeOverrideRow) *StateDB {
	for _, role := range store.order {
		db := store.file(role)
		if db == nil {
			continue
		}
		rows, err := db.loadRegimeOverrideRows()
		if err != nil {
			continue
		}
		for _, cur := range rows {
			if cur.StorageID == r.StorageID && cur.Partition == r.Partition && cur.Revision == r.Revision {
				return db
			}
		}
	}
	return nil
}

func (o *regimeOverrideOperator) currentRow(id string) (regimeOverrideRow, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	r, ok := o.rows[id]
	return r, ok
}

func (o *regimeOverrideOperator) refuse(req regimeOverrideRequest, format string, args ...any) regimeOverrideResult {
	return regimeOverrideResult{RequestID: req.RequestID, StrategyID: req.StrategyID, Action: req.Action, State: regimeOverrideResultRefused, Detail: fmt.Sprintf(format, args...)}
}

func (o *regimeOverrideOperator) apply(req regimeOverrideRequest, d regimeOverrideBoundaryDeps, now time.Time) regimeOverrideResult {
	if errs := req.formatErrors(); len(errs) > 0 {
		return o.refuse(req, "%s", strings.Join(errs, "; "))
	}
	sc, ok := findStrategyConfig(d.Cfg, req.StrategyID)
	if !ok {
		return o.refuse(req, "strategy %q is not configured in the running scheduler", req.StrategyID)
	}
	if db, err := d.Store.dbForStrategy(sc.ID); err == nil {
		prior, digest, err := db.regimeOverrideEventByRequest(req.RequestID)
		if err != nil {
			return o.refuse(req, "the prior use of request id %s cannot be checked (%v); nothing was written", req.RequestID, err)
		}
		if prior != nil {
			if digest != req.digest() || prior.StrategyID != sc.ID {
				return o.refuse(req, "request id %s was already used for a different override change", req.RequestID)
			}
			return regimeOverrideResult{RequestID: req.RequestID, StrategyID: sc.ID, Action: req.Action, State: regimeOverrideResultReplayed,
				Detail: fmt.Sprintf("this request was already committed as event %d (revision %d)", prior.EventID, prior.Revision), Revision: prior.Revision, Label: prior.Label, EventID: prior.EventID}
		}
	}
	if req.ConfigDigest != "" && req.ConfigDigest != regimeOverrideConfigDigest(sc, d.Cfg.Regime) {
		return o.refuse(req, "the running configuration of %s changed after this request was confirmed; review it and send the request again", sc.ID)
	}
	if why := o.fileReadError(d, sc.ID); why != "" {
		return o.refuse(req, "the override record of %s cannot be read (%s), so no change is written", sc.ID, why)
	}
	cur, hasRow := o.currentRow(sc.ID)
	curRev := int64(0)
	if hasRow {
		curRev = cur.Revision
	}
	if req.ExpectedRevision != nil && *req.ExpectedRevision != curRev {
		return o.refuse(req, "the override of %s moved from revision %d to %d after this request was confirmed; review it and send the request again", sc.ID, *req.ExpectedRevision, curRev)
	}
	var expires *time.Time
	switch req.Action {
	case regimeOverrideActionSet:
		if !sc.RegimeOverrideAllowed {
			return o.refuse(req, "strategy %s does not opt in with regime_override_allowed", sc.ID)
		}
		if errs := regimeOverrideLabelErrors(sc, d.Cfg.Regime, req.Label); len(errs) > 0 {
			return o.refuse(req, "label %q is not valid for %s: %s", req.Label, sc.ID, strings.Join(errs, "; "))
		}
		if req.TTLSeconds > 0 {
			t := now.Add(time.Duration(req.TTLSeconds) * time.Second)
			expires = &t
		}
	case regimeOverrideActionClear:
		if !hasRow || cur.State != regimeOverrideStateActive {
			return o.refuse(req, "strategy %s has no active override to clear", sc.ID)
		}
	}
	db, err := d.Store.dbForStrategy(sc.ID)
	if err != nil {
		return o.refuse(req, "the storage owner of %s is unknown: %v", sc.ID, err)
	}
	locks, err := lockRegimeOverrideFile(db, sc.ID)
	if err != nil {
		return o.refuse(req, "%v; send the request again", err)
	}
	defer locks.unlock()
	ch := regimeOverrideChange{Partition: partitionFor(sc), StrategyID: sc.ID, Fingerprint: regimeOverrideFingerprint(sc), Action: req.Action,
		Label: strings.TrimSpace(req.Label), Actor: strings.TrimSpace(req.Actor), Reason: strings.TrimSpace(req.Reason), At: now, ExpiresAt: expires,
		ExpectedRevision: curRev, RequestID: req.RequestID, RequestDigest: req.digest()}
	commit, err := db.commitRegimeOverrideChange(ch)
	if err != nil {
		if errors.Is(err, errRegimeOverrideRevisionMoved) {
			return o.refuse(req, "%v", err)
		}
		return regimeOverrideResult{RequestID: req.RequestID, StrategyID: sc.ID, Action: req.Action, State: regimeOverrideResultFailed,
			Detail: fmt.Sprintf("the change was not committed (%v); the prior revision %d stays in force", err, curRev)}
	}
	o.mu.Lock()
	o.rows[sc.ID] = commit.Row
	o.mu.Unlock()
	o.publish(d.Cfg, d.Store, now)
	state := regimeOverrideResultCommit
	detail := fmt.Sprintf("committed revision %d", commit.Row.Revision)
	if commit.Replayed {
		state = regimeOverrideResultReplayed
		detail = fmt.Sprintf("this request was already committed as event %d (revision %d)", commit.Event.EventID, commit.Event.Revision)
	}
	log.Printf("[regime-override] %s %s by %s: %s", req.Action, sc.ID, ch.Actor, detail)
	return regimeOverrideResult{RequestID: req.RequestID, StrategyID: sc.ID, Action: req.Action, State: state, Detail: detail,
		Revision: commit.Event.Revision, Label: commit.Event.Label, EventID: commit.Event.EventID}
}

func (o *regimeOverrideOperator) expireDue(d regimeOverrideBoundaryDeps, now time.Time) {
	o.mu.Lock()
	var due []regimeOverrideRow
	for _, r := range o.rows {
		if r.StrategyID != "" && r.State == regimeOverrideStateActive && r.ExpiresAt != nil && !r.ExpiresAt.After(now) {
			due = append(due, r)
		}
	}
	o.mu.Unlock()
	sort.Slice(due, func(i, j int) bool { return due[i].StrategyID < due[j].StrategyID })
	for _, r := range due {
		db, err := d.Store.dbForStrategy(r.StrategyID)
		if err != nil {
			log.Printf("[regime-override] WARN: expiry of %s waits: storage owner unknown: %v", r.StrategyID, err)
			continue
		}
		locks, err := lockRegimeOverrideFile(db, r.StrategyID)
		if err != nil {
			log.Printf("[regime-override] WARN: expiry of %s waits for the next boundary: %v", r.StrategyID, err)
			continue
		}
		commit, err := db.commitRegimeOverrideChange(regimeOverrideChange{Partition: r.Partition, StrategyID: r.StrategyID, Fingerprint: r.Fingerprint,
			Action: regimeOverrideActionExpire, Actor: "go-trader", Reason: "the override reached its expiry", At: now, ExpectedRevision: r.Revision})
		locks.unlock()
		if err != nil {
			log.Printf("[regime-override] WARN: expiry of %s was not committed (%v); new exposure is held until it commits", r.StrategyID, err)
			continue
		}
		log.Printf("[regime-override] %s override %q expired (revision %d)", r.StrategyID, r.Label, commit.Row.Revision)
		o.mu.Lock()
		o.rows[r.StrategyID] = commit.Row
		o.mu.Unlock()
	}
}

func regimeOverrideViewForRow(sc StrategyConfig, cfg *Config, r regimeOverrideRow, now time.Time) regimeOverrideView {
	v := regimeOverrideView{StrategyID: sc.ID, Label: r.Label, Revision: r.Revision, Actor: r.Actor, Reason: r.Reason, SetAt: r.SetAt, ExpiresAt: r.ExpiresAt}
	unverified := func(detail string) regimeOverrideView {
		v.Status, v.Detail = regimeOverrideViewUnverified, detail
		return v
	}
	if r.Fingerprint != regimeOverrideFingerprint(sc) {
		return unverified("the stored override was written for a different strategy identity under this storage id")
	}
	if partitionFor(sc) != r.Partition {
		return unverified("the stored override belongs to a different partition")
	}
	if !sc.RegimeOverrideAllowed {
		return unverified("regime_override_allowed is off for a strategy with an active override; clear it")
	}
	if errs := regimeOverrideLabelErrors(sc, cfg.Regime, r.Label); len(errs) > 0 {
		return unverified("the active label is not valid under the current configuration: " + strings.Join(errs, "; "))
	}
	if r.ExpiresAt != nil && !r.ExpiresAt.After(now) {
		return unverified("the override reached its expiry and the expiry is not committed yet")
	}
	v.Status = regimeOverrideViewActive
	v.Windows = regimeOverrideWindows(sc, cfg.Regime)
	return v
}

func (o *regimeOverrideOperator) publish(cfg *Config, store *StateStore, now time.Time) {
	o.mu.Lock()
	views := map[string]regimeOverrideView{}
	for _, sc := range cfg.Strategies {
		r, ok := o.rows[sc.ID]
		readErr := o.fileErrorForLocked(store, sc.ID)
		if readErr != "" && (sc.RegimeOverrideAllowed || ok) {
			v := regimeOverrideView{StrategyID: sc.ID, Status: regimeOverrideViewUnverified, Detail: "the override record cannot be read: " + readErr}
			if prior, had := o.lastVerified[sc.ID]; had {
				v.VerifiedFrom, v.Label, v.Revision, v.Windows = prior.Label, prior.Label, prior.Revision, prior.Windows
			}
			views[sc.ID] = v
			continue
		}
		if !ok || r.State != regimeOverrideStateActive {
			delete(o.lastVerified, sc.ID)
			continue
		}
		v := regimeOverrideViewForRow(sc, cfg, r, now)
		if v.Status == regimeOverrideViewActive {
			o.lastVerified[sc.ID] = v
		} else if prior, had := o.lastVerified[sc.ID]; had && prior.Revision == r.Revision {
			v.VerifiedFrom, v.Windows = prior.Label, prior.Windows
		}
		views[sc.ID] = v
	}
	o.mu.Unlock()
	globalRegimeOverrides.publish(views, now)
}

func (o *regimeOverrideOperator) fileErrorForLocked(store *StateStore, id string) string {
	db, err := store.dbForStrategy(id)
	if err != nil {
		return err.Error()
	}
	for _, f := range o.files {
		if f.Role == string(db.storageRoleOf()) && f.Error != "" {
			return f.Error
		}
	}
	return ""
}

func formatRegimeOverrideAlert(e regimeOverrideEvent) string {
	var b strings.Builder
	switch e.Action {
	case regimeOverrideActionSet:
		fmt.Fprintf(&b, "**REGIME OVERRIDE SET** [%s] %s: label %s (revision %d)", e.Partition, e.StrategyID, e.Label, e.Revision)
		if e.PrevLabel != "" && e.PrevState == regimeOverrideStateActive {
			fmt.Fprintf(&b, ", replaces %s", e.PrevLabel)
		}
		if e.ExpiresAt != nil {
			fmt.Fprintf(&b, ", expires %s", e.ExpiresAt.UTC().Format(time.RFC3339))
		}
	case regimeOverrideActionClear:
		fmt.Fprintf(&b, "**REGIME OVERRIDE CLEARED** [%s] %s: %s removed (revision %d); decisions read the measured regime again", e.Partition, e.StrategyID, e.PrevLabel, e.Revision)
	case regimeOverrideActionExpire:
		fmt.Fprintf(&b, "**REGIME OVERRIDE EXPIRED** [%s] %s: %s expired (revision %d); decisions read the measured regime again", e.Partition, e.StrategyID, e.PrevLabel, e.Revision)
	case regimeOverrideActionRetire:
		fmt.Fprintf(&b, "**REGIME OVERRIDE RETIRED** [%s] stored strategy %s: %s retired because no configured strategy owns it (revision %d)", e.Partition, e.StrategyID, e.PrevLabel, e.Revision)
	}
	fmt.Fprintf(&b, ". Actor: %s. Reason: %s. Event %d.", e.Actor, e.Reason, e.EventID)
	return b.String()
}

type regimeOverrideAlertSender func(msg string) (delivered bool, attempted bool, err error)

func regimeOverrideOwnerDMSender(n *MultiNotifier) regimeOverrideAlertSender {
	return func(msg string) (bool, bool, error) {
		if n == nil {
			return false, false, fmt.Errorf("no notifier")
		}
		dests := n.ownerDMDestinations()
		if len(dests) == 0 {
			return false, false, fmt.Errorf("no owner DM destination is configured")
		}
		var firstErr error
		for _, d := range dests {
			ok, err := d.sendConfirmed(msg)
			if ok {
				return true, true, nil
			}
			if err != nil && firstErr == nil {
				firstErr = err
			}
		}
		return false, true, firstErr
	}
}

var regimeOverrideAlertSenderFor = regimeOverrideOwnerDMSender

func (o *regimeOverrideOperator) deliverAlerts(d regimeOverrideBoundaryDeps) {
	send := regimeOverrideAlertSenderFor(d.Notify)
	now := d.Now().UTC()
	o.mu.Lock()
	firstPass := !o.startedAlerts
	o.startedAlerts = true
	o.mu.Unlock()
	for _, role := range d.Store.order {
		db := d.Store.file(role)
		if db == nil || db.readOnly {
			continue
		}
		if firstPass {
			stuck, err := db.regimeOverrideAlertsInState(regimeOverrideAlertSending)
			if err != nil {
				log.Printf("[regime-override] WARN: alert records in the %s state file cannot be read: %v", role, err)
				continue
			}
			for _, e := range stuck {
				if _, err := db.transitionRegimeOverrideAlert(e.EventID, []string{regimeOverrideAlertSending}, regimeOverrideAlertUncertain,
					"a send was in progress when the scheduler stopped; the transport cannot deduplicate, so it is not resent", now, false); err != nil {
					log.Printf("[regime-override] WARN: alert %d: %v", e.EventID, err)
				}
			}
		}
		pending, err := db.regimeOverrideAlertsInState(regimeOverrideAlertPending, regimeOverrideAlertFailed)
		if err != nil {
			log.Printf("[regime-override] WARN: alert records in the %s state file cannot be read: %v", role, err)
			continue
		}
		for _, e := range pending {
			ok, err := db.transitionRegimeOverrideAlert(e.EventID, []string{regimeOverrideAlertPending, regimeOverrideAlertFailed}, regimeOverrideAlertSending, "", now, true)
			if err != nil || !ok {
				if err != nil {
					log.Printf("[regime-override] WARN: alert %d not sent: the attempt could not be recorded first: %v", e.EventID, err)
				}
				continue
			}
			msg := formatRegimeOverrideAlert(e)
			log.Printf("[regime-override] alert: %s", msg)
			delivered, attempted, sendErr := send(msg)
			next, detail := regimeOverrideAlertDelivered, ""
			switch {
			case delivered:
			case !attempted:
				next, detail = regimeOverrideAlertFailed, fmt.Sprintf("not sent: %v", sendErr)
			default:
				next, detail = regimeOverrideAlertUncertain, fmt.Sprintf("the send returned no confirmation (%v); the transport cannot deduplicate, so it is not resent", sendErr)
			}
			if _, err := db.transitionRegimeOverrideAlert(e.EventID, []string{regimeOverrideAlertSending}, next, detail, d.Now().UTC(), false); err != nil {
				log.Printf("[regime-override] WARN: alert %d outcome %s not recorded: %v", e.EventID, next, err)
			}
		}
	}
}

type regimeOverrideShow struct {
	StrategyID     string                 `json:"strategy_id"`
	Partition      string                 `json:"partition"`
	Allowed        bool                   `json:"regime_override_allowed"`
	Windows        []string               `json:"decision_windows,omitempty"`
	Vocabulary     []string               `json:"labels,omitempty"`
	Durable        *regimeOverrideRowOut  `json:"durable,omitempty"`
	View           *regimeOverrideView    `json:"effective_view,omitempty"`
	PublishedAt    *time.Time             `json:"published_at,omitempty"`
	Measured       map[string]string      `json:"measured,omitempty"`
	Effective      map[string]string      `json:"effective,omitempty"`
	Events         []regimeOverrideEvent  `json:"events,omitempty"`
	Pending        []regimeOverrideResult `json:"pending,omitempty"`
	Unavailable    string                 `json:"unavailable,omitempty"`
	EligibilityErr []string               `json:"eligibility_errors,omitempty"`
}

type regimeOverrideRowOut struct {
	State     string     `json:"state"`
	Label     string     `json:"label,omitempty"`
	Revision  int64      `json:"revision"`
	Actor     string     `json:"actor,omitempty"`
	Reason    string     `json:"reason,omitempty"`
	SetAt     time.Time  `json:"set_at"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

func regimeOverrideRowOutFrom(r *regimeOverrideRow) *regimeOverrideRowOut {
	if r == nil {
		return nil
	}
	return &regimeOverrideRowOut{State: r.State, Label: r.Label, Revision: r.Revision, Actor: r.Actor, Reason: r.Reason, SetAt: r.SetAt, ExpiresAt: r.ExpiresAt}
}

func (o *regimeOverrideOperator) pendingFor(id string) []regimeOverrideResult {
	if o == nil {
		return nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	var out []regimeOverrideResult
	for _, job := range o.inflight {
		if job.req.StrategyID == id {
			out = append(out, job.res)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].RequestID < out[j].RequestID })
	return out
}

func buildRegimeOverrideShow(cfg *Config, store *StateStore, sc StrategyConfig, measured, effective map[string]string) regimeOverrideShow {
	out := regimeOverrideShow{StrategyID: sc.ID, Partition: partitionFor(sc).String(), Allowed: sc.RegimeOverrideAllowed}
	if cfg != nil {
		out.Windows = regimeOverrideWindows(sc, cfg.Regime)
		if sc.RegimeOverrideAllowed {
			out.Vocabulary = regimeOverrideVocabulary(sc, cfg.Regime)
			out.EligibilityErr = regimeOverrideEligibilityErrors(sc, cfg.Regime)
		}
	}
	if v, ok := globalRegimeOverrides.view(sc.ID); ok {
		vv := v
		out.View = &vv
	}
	if at, gen := globalRegimeOverrides.publishedAt(); gen > 0 {
		t := at
		out.PublishedAt = &t
	} else {
		out.Unavailable = "the scheduler has not published an override view yet (no cycle boundary has run since start)"
	}
	out.Measured, out.Effective = measured, effective
	if store != nil {
		db, err := store.dbForStrategy(sc.ID)
		if err != nil {
			out.Unavailable = err.Error()
			return out
		}
		row, err := db.loadRegimeOverrideRow(sc.ID, partitionFor(sc))
		if err != nil {
			out.Unavailable = "durable override record unreadable: " + err.Error()
		} else {
			out.Durable = regimeOverrideRowOutFrom(row)
		}
		events, err := db.loadRegimeOverrideEvents(sc.ID, partitionFor(sc), 10)
		if err == nil {
			out.Events = events
		}
	}
	out.Pending = globalRegimeOverrideOperator.pendingFor(sc.ID)
	return out
}

func (o *regimeOverrideOperator) influences(sc StrategyConfig, st *StrategyState) bool {
	if _, ok := globalRegimeOverrides.view(sc.ID); ok {
		return true
	}
	if st != nil {
		if st.RegimeSource == regimeOverrideSourceOverride {
			return true
		}
		for _, pos := range st.Positions {
			if pos != nil && pos.RegimeOverrideAtOpen != nil {
				return true
			}
		}
	}
	if st != nil {
		for _, pos := range st.Positions {
			if pos != nil && pos.Quantity > 0 && o.rowChangedDuring(sc, pos) {
				return true
			}
		}
	}
	return false
}

func (o *regimeOverrideOperator) rowChangedDuring(sc StrategyConfig, pos *Position) bool {
	if o == nil || pos == nil || !sc.RegimeOverrideAllowed {
		return false
	}
	o.mu.Lock()
	row, ok := o.rows[sc.ID]
	o.mu.Unlock()
	if !ok {
		return false
	}
	return pos.OpenedAt.IsZero() || !pos.OpenedAt.After(row.UpdatedAt)
}
