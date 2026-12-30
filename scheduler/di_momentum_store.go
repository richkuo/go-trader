package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	diMomentumSchemaVersion = "1"

	diMomentumModeFreshOpen = "fresh_open"
	diMomentumModeSilent    = "silent"

	diMomentumEventAdverse  = "adverse"
	diMomentumEventRecovery = "recovery"

	diMomentumOutcomeReserved      = "reserved"
	diMomentumOutcomeDelivered     = "delivered"
	diMomentumOutcomeFailed        = "failed"
	diMomentumOutcomeUnknown       = "unknown"
	diMomentumOutcomeSkipped       = "skipped"
	diMomentumOutcomeNoDestination = "no_destination"
)

var (
	errDIMomentumContention  = errors.New("skipped_contention")
	errDIMomentumNotAdmitted = errors.New("advisory writes are not admitted for this state file")
	errDIMomentumLatched     = errors.New("advisory writes are disabled for this state file")

	errDIMomentumNoReservedAttempt = errors.New("no matching reserved attempt exists")
)

var diMomentumSchemaDDL = []string{
	`CREATE TABLE IF NOT EXISTS di_momentum_meta (
    key TEXT PRIMARY KEY,
    value TEXT NOT NULL
)`,
	`CREATE TABLE IF NOT EXISTS di_momentum_activations (
    activation_id TEXT PRIMARY KEY,
    scope TEXT NOT NULL,
    source TEXT NOT NULL,
    strategy_id TEXT NOT NULL,
    position_id TEXT NOT NULL,
    profile TEXT NOT NULL,
    definition_digest TEXT NOT NULL,
    definition_json TEXT NOT NULL,
    mode TEXT NOT NULL,
    run_id TEXT NOT NULL,
    created_at TEXT NOT NULL,
    active INTEGER NOT NULL DEFAULT 1,
    ended_at TEXT NOT NULL DEFAULT '',
    end_reason TEXT NOT NULL DEFAULT '',
    last_bar_open_ms INTEGER NOT NULL DEFAULT 0,
    last_boundary_ms INTEGER NOT NULL DEFAULT 0,
    last_state TEXT NOT NULL DEFAULT '',
    announced INTEGER NOT NULL DEFAULT 0,
    last_adx REAL,
    last_plus_di REAL,
    last_minus_di REAL,
    updated_at TEXT NOT NULL DEFAULT ''
)`,
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_di_momentum_activation_active
    ON di_momentum_activations(scope, source, strategy_id, position_id, profile) WHERE active = 1`,
	`CREATE INDEX IF NOT EXISTS idx_di_momentum_activation_profile
    ON di_momentum_activations(scope, source, strategy_id, profile, active)`,
	`CREATE TABLE IF NOT EXISTS di_momentum_events (
    event_id TEXT PRIMARY KEY,
    activation_id TEXT NOT NULL,
    kind TEXT NOT NULL,
    bar_open_ms INTEGER NOT NULL,
    boundary_ms INTEGER NOT NULL,
    state TEXT NOT NULL,
    prev_state TEXT NOT NULL,
    adx REAL NOT NULL,
    plus_di REAL NOT NULL,
    minus_di REAL NOT NULL,
    message TEXT NOT NULL,
    outcome TEXT NOT NULL,
    detail TEXT NOT NULL DEFAULT '',
    run_id TEXT NOT NULL,
    created_at TEXT NOT NULL
)`,
	`CREATE TABLE IF NOT EXISTS di_momentum_attempts (
    attempt_id TEXT PRIMARY KEY,
    event_id TEXT NOT NULL,
    backend TEXT NOT NULL,
    destination TEXT NOT NULL,
    outcome TEXT NOT NULL,
    detail TEXT NOT NULL DEFAULT '',
    run_id TEXT NOT NULL,
    reserved_at TEXT NOT NULL,
    finished_at TEXT NOT NULL DEFAULT '',
    UNIQUE(event_id, backend, destination)
)`,
	`CREATE INDEX IF NOT EXISTS idx_di_momentum_attempts_outcome ON di_momentum_attempts(outcome, run_id)`,
}

type diMomentumFileState struct {
	schemaReady    bool
	staleConverted bool
	latched        bool
	reason         string
	reachOff       bool

	outcomeSchemaReady bool
	outcomeOff         bool
}

type diMomentumStore struct {
	st    *StateStore
	runID string

	borrowWait time.Duration
	busyMillis int
	txTimeout  time.Duration

	mu    sync.Mutex
	files map[storageRole]*diMomentumFileState
	fault func(stage string) error
}

func newDIMomentumStore(st *StateStore) *diMomentumStore {
	return &diMomentumStore{
		st:         st,
		runID:      diMomentumRandomID(),
		borrowWait: 25 * time.Millisecond,
		busyMillis: 50,
		txTimeout:  250 * time.Millisecond,
		files:      make(map[storageRole]*diMomentumFileState),
	}
}

func diMomentumRandomID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

func diMomentumBusyErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "sqlite_busy") || strings.Contains(msg, "database is locked")
}

func (s *diMomentumStore) borrow(db *sql.DB) (*sql.Conn, func(), error) {
	waitCtx, cancel := context.WithTimeout(context.Background(), s.borrowWait)
	defer cancel()
	conn, err := db.Conn(waitCtx)
	if err != nil {
		return nil, nil, errDIMomentumContention
	}
	if _, err := conn.ExecContext(context.Background(), fmt.Sprintf("PRAGMA busy_timeout = %d", s.busyMillis)); err != nil {
		discardSettingsJournalWriter(conn)
		return nil, nil, errDIMomentumContention
	}
	release := func() {
		if _, err := conn.ExecContext(context.Background(), fmt.Sprintf("PRAGMA busy_timeout = %d", stateDBBusyTimeoutMillis)); err != nil {
			fmt.Fprintf(os.Stderr, "[di-momentum] WARN: the state file connection's busy timeout was not restored (%v); the connection is replaced\n", err)
			discardSettingsJournalWriter(conn)
			return
		}
		conn.Close()
	}
	return conn, release, nil
}

func (s *diMomentumStore) fileState(role storageRole) *diMomentumFileState {
	fs := s.files[role]
	if fs == nil {
		fs = &diMomentumFileState{}
		s.files[role] = fs
	}
	return fs
}

func (s *diMomentumStore) latch(role storageRole, fs *diMomentumFileState, reason string) {
	if fs.latched {
		return
	}
	fs.latched = true
	fs.reason = reason
	fmt.Printf("[di-momentum] WARN: advisory schema for the %s state file is unavailable (%s); advisory writes and sends for that file are off until restart (trading unaffected)\n", role, reason)
}

func (s *diMomentumStore) ensureSchema(conn *sql.Conn) error {
	ctx, cancel := context.WithTimeout(context.Background(), s.txTimeout)
	defer cancel()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if s.fault != nil {
		if err := s.fault("migrate"); err != nil {
			return err
		}
	}
	for _, stmt := range diMomentumSchemaDDL {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO di_momentum_meta (key, value) VALUES ('schema_version', ?)`, diMomentumSchemaVersion); err != nil {
		return err
	}
	var version string
	if err := tx.QueryRowContext(ctx, `SELECT value FROM di_momentum_meta WHERE key = 'schema_version'`).Scan(&version); err != nil {
		return err
	}
	if version != diMomentumSchemaVersion {
		return fmt.Errorf("advisory schema version %q is not %q", version, diMomentumSchemaVersion)
	}
	return tx.Commit()
}

func (s *diMomentumStore) withTx(procID string, admitted map[storageRole]bool, fn func(ctx context.Context, tx *sql.Tx, db *StateDB, role storageRole, fs *diMomentumFileState) error) error {
	if s == nil || s.st == nil {
		return errDIMomentumNotAdmitted
	}
	db, err := s.st.dbForStrategy(procID)
	if err != nil {
		return err
	}
	if db.readOnly || isInMemoryDBPath(db.path) {
		return errDIMomentumNotAdmitted
	}
	role := db.storageRoleOf()
	if !admitted[role] {
		return errDIMomentumNotAdmitted
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	fs := s.fileState(role)
	if fs.latched {
		return errDIMomentumLatched
	}
	conn, release, err := s.borrow(db.db)
	if err != nil {
		return err
	}
	defer release()
	if !fs.schemaReady {
		if err := s.ensureSchema(conn); err != nil {
			if diMomentumBusyErr(err) {
				return errDIMomentumContention
			}
			s.latch(role, fs, err.Error())
			return errDIMomentumLatched
		}
		fs.schemaReady = true
	}
	ctx, cancel := context.WithTimeout(context.Background(), s.txTimeout)
	defer cancel()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		if diMomentumBusyErr(err) {
			return errDIMomentumContention
		}
		return err
	}
	defer tx.Rollback()
	if !fs.staleConverted {
		if _, err := tx.ExecContext(ctx, `UPDATE di_momentum_attempts SET outcome = ?, detail = 'reserved by an earlier run; the send outcome is unknown', finished_at = ? WHERE outcome = ? AND run_id <> ?`,
			diMomentumOutcomeUnknown, time.Now().UTC().Format(time.RFC3339Nano), diMomentumOutcomeReserved, s.runID); err != nil {
			if diMomentumBusyErr(err) {
				return errDIMomentumContention
			}
			return err
		}
	}
	if err := fn(ctx, tx, db, role, fs); err != nil {
		if diMomentumBusyErr(err) {
			return errDIMomentumContention
		}
		return err
	}
	if s.fault != nil {
		if err := s.fault("commit"); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		if diMomentumBusyErr(err) {
			return errDIMomentumContention
		}
		return err
	}
	fs.staleConverted = true
	return nil
}

type diMomentumActivation struct {
	ID             string
	PositionID     string
	Digest         string
	Mode           string
	LastBarOpenMs  int64
	LastBoundaryMs int64
	LastState      string
	Announced      bool
}

type diMomentumObservation struct {
	BarOpenMs  int64
	BoundaryMs int64
	State      string
	Direction  string
	ADX        float64
	PlusDI     float64
	MinusDI    float64
	ATR        float64
}

type diMomentumAttemptRecord struct {
	ID          string
	Backend     string
	Destination string
	dest        diMomentumDestination
}

type diMomentumEventRecord struct {
	ID          string
	Kind        string
	Message     string
	BaseMessage string
	Outcome     string
	Attempts    []diMomentumAttemptRecord
	Reach       *diMomentumReachSnapshot
	ReachReason string

	OutcomeRecorded    bool
	OutcomeUnavailable string
	OutcomeReason      string
}

type diMomentumCommitRequest struct {
	ProcID       string
	Part         RiskPartition
	PositionID   string
	Profile      DIMomentumProfile
	Digest       string
	Current      *diMomentumActivation
	TryResume    bool
	NewMode      string
	Obs          diMomentumObservation
	Message      func(kind string) string
	Destinations []diMomentumDestination
	RouteReasons []string
	Admitted     map[storageRole]bool
	Reach        *diMomentumReachSnapshot
	Outcome      *diMomentumOutcomeDraft
}

type diMomentumCommitResult struct {
	Activation    diMomentumActivation
	Resumed       bool
	Created       bool
	NoOp          bool
	Event         *diMomentumEventRecord
	Restored      *diMomentumReachSnapshot
	RestoreReason string
}

func diMomentumNextState(act diMomentumActivation, state string) (string, bool) {
	kind := ""
	if act.LastBarOpenMs == 0 {
		if act.Mode == diMomentumModeFreshOpen && state == diMomentumStateAgainst {
			kind = diMomentumEventAdverse
		}
	} else if state == diMomentumStateAgainst && act.LastState != diMomentumStateAgainst {
		kind = diMomentumEventAdverse
	} else if act.LastState == diMomentumStateAgainst && state != diMomentumStateAgainst && act.Announced {
		kind = diMomentumEventRecovery
	}
	announced := act.Announced
	switch {
	case kind == diMomentumEventAdverse:
		announced = true
	case state != diMomentumStateAgainst:
		announced = false
	}
	return kind, announced
}

func diMomentumEventID(activationID, kind string, barOpenMs int64) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%d", activationID, kind, barOpenMs)))
	return hex.EncodeToString(sum[:])
}

func diMomentumDefinitionJSON(p DIMomentumProfile) string {
	return fmt.Sprintf(`{"name":%q,"timeframe":%q,"period":%d,"adx_threshold":%v,"calc_version":%q}`,
		p.Name, p.Timeframe, p.Period, p.threshold(), diMomentumCalcVersion)
}

func (s *diMomentumStore) commit(req diMomentumCommitRequest) (diMomentumCommitResult, error) {
	res, err := s.commitOnce(req)
	if err != nil && errors.Is(err, errDIMomentumOutcomeTxBroken) && req.Outcome != nil {
		reason := err.Error()
		req.Outcome = nil
		res, err = s.commitOnce(req)
		if err == nil && res.Event != nil {
			res.Event.OutcomeReason = "the outcome companion was not stored: " + reason
		}
	}
	return res, err
}

func (s *diMomentumStore) commitOnce(req diMomentumCommitRequest) (diMomentumCommitResult, error) {
	var res diMomentumCommitResult
	err := s.withTx(req.ProcID, req.Admitted, func(ctx context.Context, tx *sql.Tx, db *StateDB, role storageRole, fs *diMomentumFileState) error {
		res = diMomentumCommitResult{}
		sid, err := db.toStorageID(req.ProcID)
		if err != nil {
			return err
		}
		scope, source := string(req.Part.Scope), req.Part.Source
		now := time.Now().UTC().Format(time.RFC3339Nano)
		var act *diMomentumActivation
		if req.Current != nil && req.Current.PositionID == req.PositionID && req.Current.Digest == req.Digest {
			cp := *req.Current
			act = &cp
		}
		if act == nil && req.TryResume {
			var loaded diMomentumActivation
			var announced int
			err := tx.QueryRowContext(ctx, `SELECT activation_id, mode, last_bar_open_ms, last_boundary_ms, last_state, announced
FROM di_momentum_activations
WHERE scope = ? AND source = ? AND strategy_id = ? AND position_id = ? AND profile = ? AND definition_digest = ? AND active = 1`,
				scope, source, sid, req.PositionID, req.Profile.Name, req.Digest).Scan(&loaded.ID, &loaded.Mode, &loaded.LastBarOpenMs, &loaded.LastBoundaryMs, &loaded.LastState, &announced)
			switch {
			case err == nil:
				loaded.PositionID = req.PositionID
				loaded.Digest = req.Digest
				loaded.Announced = announced != 0
				act = &loaded
				res.Resumed = true
				if loaded.LastState == diMomentumStateAgainst && loaded.Announced {
					res.Restored, res.RestoreReason = s.restoreReachSnapshot(ctx, tx, diMomentumReachBinding{ActivationID: loaded.ID, Scope: scope, Source: source,
						StrategyID: sid, PositionID: req.PositionID, Profile: req.Profile.Name, Digest: req.Digest})
				} else {
					res.RestoreReason = "the activation is not in an announced adverse state"
				}
			case err != sql.ErrNoRows:
				return err
			}
		}
		if act == nil {
			mode := req.NewMode
			if mode != diMomentumModeFreshOpen {
				mode = diMomentumModeSilent
			}
			created := diMomentumActivation{ID: diMomentumRandomID(), PositionID: req.PositionID, Digest: req.Digest, Mode: mode}
			if _, err := tx.ExecContext(ctx, `UPDATE di_momentum_activations SET active = 0, ended_at = ?, end_reason = 'superseded'
WHERE scope = ? AND source = ? AND strategy_id = ? AND profile = ? AND active = 1`, now, scope, source, sid, req.Profile.Name); err != nil {
				return err
			}
			defJSON := diMomentumDefinitionJSON(req.Profile)
			if _, err := tx.ExecContext(ctx, `INSERT INTO di_momentum_activations
(activation_id, scope, source, strategy_id, position_id, profile, definition_digest, definition_json, mode, run_id, created_at, active, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?)`,
				created.ID, scope, source, sid, req.PositionID, req.Profile.Name, req.Digest, defJSON, mode, s.runID, now, now); err != nil {
				return err
			}
			act = &created
			res.Created = true
		}
		if req.Obs.BarOpenMs <= act.LastBarOpenMs {
			res.Activation = *act
			res.NoOp = true
			return nil
		}
		kind, announced := diMomentumNextState(*act, req.Obs.State)
		prevState := act.LastState
		next := *act
		next.LastBarOpenMs = req.Obs.BarOpenMs
		next.LastBoundaryMs = req.Obs.BoundaryMs
		next.LastState = req.Obs.State
		next.Announced = announced
		if _, err := tx.ExecContext(ctx, `UPDATE di_momentum_activations SET last_bar_open_ms = ?, last_boundary_ms = ?, last_state = ?, announced = ?,
last_adx = ?, last_plus_di = ?, last_minus_di = ?, updated_at = ? WHERE activation_id = ?`,
			next.LastBarOpenMs, next.LastBoundaryMs, next.LastState, boolToInt(next.Announced), req.Obs.ADX, req.Obs.PlusDI, req.Obs.MinusDI, now, next.ID); err != nil {
			return err
		}
		res.Activation = next
		if kind == "" {
			return nil
		}
		msg := ""
		if req.Message != nil {
			msg = req.Message(kind)
		}
		ev := &diMomentumEventRecord{ID: diMomentumEventID(next.ID, kind, req.Obs.BarOpenMs), Kind: kind, Message: msg, Outcome: diMomentumOutcomeReserved}
		detail := ""
		if len(req.Destinations) == 0 {
			ev.Outcome = diMomentumOutcomeNoDestination
			detail = strings.Join(req.RouteReasons, "; ")
		}
		r, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO di_momentum_events
(event_id, activation_id, kind, bar_open_ms, boundary_ms, state, prev_state, adx, plus_di, minus_di, message, outcome, detail, run_id, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			ev.ID, next.ID, kind, req.Obs.BarOpenMs, req.Obs.BoundaryMs, req.Obs.State, prevState, req.Obs.ADX, req.Obs.PlusDI, req.Obs.MinusDI, msg, ev.Outcome, detail, s.runID, now)
		if err != nil {
			return err
		}
		if n, _ := r.RowsAffected(); n == 0 {
			return nil
		}
		for _, d := range req.Destinations {
			at := diMomentumAttemptRecord{ID: diMomentumRandomID(), Backend: d.Backend, Destination: d.Dest, dest: d}
			if _, err := tx.ExecContext(ctx, `INSERT INTO di_momentum_attempts (attempt_id, event_id, backend, destination, outcome, run_id, reserved_at)
VALUES (?, ?, ?, ?, ?, ?, ?)`, at.ID, ev.ID, at.Backend, at.Destination, diMomentumOutcomeReserved, s.runID, now); err != nil {
				return err
			}
			ev.Attempts = append(ev.Attempts, at)
		}
		ev.BaseMessage = msg
		if kind == diMomentumEventAdverse && req.Reach != nil {
			if _, err := s.saveReachSnapshot(ctx, tx, role, fs, diMomentumReachBinding{ActivationID: next.ID, Scope: scope, Source: source,
				StrategyID: sid, PositionID: req.PositionID, Profile: req.Profile.Name, Digest: req.Digest}, ev, req.Reach); err != nil {
				ev.ReachReason = "the reach snapshot was not stored: " + err.Error()
			}
		}
		if kind == diMomentumEventAdverse && req.Outcome != nil {
			if err := s.saveOutcomeCompanion(ctx, tx, role, fs, diMomentumReachBinding{ActivationID: next.ID, Scope: scope, Source: source,
				StrategyID: sid, PositionID: req.PositionID, Profile: req.Profile.Name, Digest: req.Digest}, diMomentumDefinitionJSON(req.Profile), ev, req.Outcome); err != nil {
				if errors.Is(err, errDIMomentumOutcomeTxBroken) {
					return err
				}
				ev.OutcomeReason = "the outcome companion was not stored: " + err.Error()
			}
		}
		res.Event = ev
		return nil
	})
	return res, err
}

func (s *diMomentumStore) recordAttempt(procID string, admitted map[storageRole]bool, attemptID, outcome, detail string) error {
	return s.withTx(procID, admitted, func(ctx context.Context, tx *sql.Tx, db *StateDB, _ storageRole, _ *diMomentumFileState) error {
		r, err := tx.ExecContext(ctx, `UPDATE di_momentum_attempts SET outcome = ?, detail = ?, finished_at = ? WHERE attempt_id = ? AND outcome = ?`,
			outcome, detail, time.Now().UTC().Format(time.RFC3339Nano), attemptID, diMomentumOutcomeReserved)
		if err != nil {
			return err
		}
		n, err := r.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return errDIMomentumNoReservedAttempt
		}
		return nil
	})
}

type diMomentumInspection struct {
	Activations       int64            `json:"activations"`
	ActiveActivations int64            `json:"active_activations"`
	Events            map[string]int64 `json:"events_by_outcome,omitempty"`
	Attempts          map[string]int64 `json:"attempts_by_outcome,omitempty"`
	ReachSnapshots    *int64           `json:"reach_snapshots,omitempty"`
	Outcomes          map[string]int64 `json:"outcomes_by_status,omitempty"`
	Error             string           `json:"error,omitempty"`
}

func inspectDIMomentumRows(db *StateDB) (*diMomentumInspection, error) {
	ok, err := tableExists(db, "di_momentum_activations")
	if err != nil || !ok {
		return nil, err
	}
	out := &diMomentumInspection{Events: map[string]int64{}, Attempts: map[string]int64{}}
	if err := db.db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(active), 0) FROM di_momentum_activations`).Scan(&out.Activations, &out.ActiveActivations); err != nil {
		return out, err
	}
	for table, dst := range map[string]map[string]int64{"di_momentum_events": out.Events, "di_momentum_attempts": out.Attempts} {
		rows, err := db.db.Query(`SELECT outcome, COUNT(*) FROM ` + table + ` GROUP BY outcome`)
		if err != nil {
			return out, err
		}
		for rows.Next() {
			var outcome string
			var n int64
			if err := rows.Scan(&outcome, &n); err != nil {
				rows.Close()
				return out, err
			}
			dst[outcome] = n
		}
		if err := rows.Close(); err != nil {
			return out, err
		}
	}
	n, present, err := countDIMomentumReachSnapshots(db)
	if err != nil {
		return out, err
	}
	if present {
		out.ReachSnapshots = &n
	}
	outcomes, present, err := countDIMomentumOutcomes(db)
	if err != nil {
		return out, err
	}
	if present {
		out.Outcomes = outcomes
	}
	return out, nil
}

func addDIMomentumInspection(si *storageInspection, open func(string) (*StateDB, error)) {
	if si == nil {
		return
	}
	for i := range si.Files {
		fi := &si.Files[i]
		if !fi.Present {
			continue
		}
		db, err := open(fi.Canonical)
		if err != nil {
			fi.DIMomentum = &diMomentumInspection{Error: err.Error()}
			continue
		}
		res, err := inspectDIMomentumRows(db)
		db.Close()
		if err != nil {
			if res == nil {
				res = &diMomentumInspection{}
			}
			res.Error = err.Error()
		}
		fi.DIMomentum = res
	}
}

func formatDIMomentumInspection(di *diMomentumInspection) []string {
	if di == nil {
		return nil
	}
	if di.Error != "" {
		return []string{"  momentum advisory rows: unavailable (" + di.Error + ")"}
	}
	reach := ""
	if di.ReachSnapshots != nil {
		reach = fmt.Sprintf(", reach snapshots %d", *di.ReachSnapshots)
	}
	if di.Outcomes != nil {
		reach += ", outcomes " + formatDIMomentumCounts(di.Outcomes)
	}
	return []string{fmt.Sprintf("  momentum advisory rows: %d activations (%d active), events %s, attempts %s%s (report only)",
		di.Activations, di.ActiveActivations, formatDIMomentumCounts(di.Events), formatDIMomentumCounts(di.Attempts), reach)}
}

func formatDIMomentumCounts(m map[string]int64) string {
	if len(m) == 0 {
		return "none"
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%d", k, m[k]))
	}
	return strings.Join(parts, ",")
}
