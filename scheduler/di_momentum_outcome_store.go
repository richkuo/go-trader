package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	diMomentumOutcomeSchemaVersion = "1"
	diMomentumOutcomeRuleVersion   = "di_momentum_reach.v1"

	diMomentumOutcomePending     = "pending"
	diMomentumOutcomeResolved    = "resolved"
	diMomentumOutcomeExpired     = "expired"
	diMomentumOutcomeAmbiguous   = "ambiguous"
	diMomentumOutcomeIncomplete  = "incomplete"
	diMomentumOutcomeUnavailable = "unavailable"

	diMomentumStopReached    = "reached"
	diMomentumStopNotReached = "not_reached"
	diMomentumStopUnknown    = "unknown"

	diMomentumStopReasonPath = "path_incomplete"

	diMomentumSourceEmbedded      = "embedded"
	diMomentumSourceSharedPrimary = "shared_primary"
	diMomentumSourceSharedBackup  = "shared_backup"

	diMomentumOutcomePruneBatch = 200
)

var (
	errDIMomentumOutcomeOff       = errors.New("outcome records are off for this state file until restart")
	errDIMomentumOutcomeTxBroken  = errors.New("the reservation transaction cannot continue after the outcome companion failed")
	errDIMomentumOutcomeStale     = errors.New("the outcome row changed since it was read; the work is dropped")
	errDIMomentumOutcomeFenced    = errors.New("the strategy enable generation changed; the work is dropped")
	errDIMomentumOutcomeNoSchema  = errors.New("the outcome table is not present in this state file")
	diMomentumOutcomeTerminalList = []string{diMomentumOutcomeResolved, diMomentumOutcomeExpired, diMomentumOutcomeAmbiguous, diMomentumOutcomeIncomplete, diMomentumOutcomeUnavailable}
)

var diMomentumOutcomeSchemaDDL = []string{
	`CREATE TABLE IF NOT EXISTS di_momentum_outcomes (
    scope TEXT NOT NULL,
    source TEXT NOT NULL,
    strategy_id TEXT NOT NULL,
    event_id TEXT NOT NULL,
    activation_id TEXT NOT NULL,
    position_id TEXT NOT NULL,
    profile TEXT NOT NULL,
    definition_digest TEXT NOT NULL,
    definition_json TEXT NOT NULL,
    signal_json TEXT NOT NULL,
    series_json TEXT NOT NULL,
    feed_host TEXT NOT NULL,
    feed_namespace TEXT NOT NULL,
    feed_symbol TEXT NOT NULL,
    timeframe TEXT NOT NULL,
    interval_ms INTEGER NOT NULL,
    source_class TEXT NOT NULL,
    source_detail TEXT NOT NULL,
    anchor_open_ms INTEGER NOT NULL,
    anchor_close_ms INTEGER NOT NULL,
    anchor_close REAL NOT NULL,
    atr REAL NOT NULL,
    direction TEXT NOT NULL,
    stop_kind TEXT NOT NULL DEFAULT '',
    stop_trigger REAL,
    stop_copied_at_ms INTEGER NOT NULL DEFAULT 0,
    stop_distance_atr REAL,
    stop_omitted TEXT NOT NULL DEFAULT '',
    rule_version TEXT NOT NULL,
    horizon_bars INTEGER NOT NULL,
    pullback_atr REAL NOT NULL,
    hist_artifact_sha256 TEXT NOT NULL DEFAULT '',
    hist_measurement_sha256 TEXT NOT NULL DEFAULT '',
    hist_cell_json TEXT NOT NULL DEFAULT '',
    hist_reach_n INTEGER,
    hist_determinate INTEGER,
    hist_reason TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL,
    unavailable_reason TEXT NOT NULL DEFAULT '',
    bars_done INTEGER NOT NULL DEFAULT 0,
    running_atr REAL NOT NULL DEFAULT 0,
    stop_reached INTEGER NOT NULL DEFAULT 0,
    last_open_ms INTEGER NOT NULL DEFAULT 0,
    last_bar_sha256 TEXT NOT NULL DEFAULT '',
    evidence_sha256 TEXT NOT NULL DEFAULT '',
    hold_reason TEXT NOT NULL DEFAULT '',
    move_atr REAL,
    stop_result TEXT NOT NULL DEFAULT '',
    stop_reason TEXT NOT NULL DEFAULT '',
    terminal_reason TEXT NOT NULL DEFAULT '',
    terminal_bars INTEGER NOT NULL DEFAULT 0,
    revision INTEGER NOT NULL DEFAULT 0,
    reserved_at_ms INTEGER NOT NULL,
    finalized_at_ms INTEGER NOT NULL DEFAULT 0,
    updated_at_ms INTEGER NOT NULL,
    run_id TEXT NOT NULL,
    PRIMARY KEY (scope, source, strategy_id, event_id)
)`,
	`CREATE INDEX IF NOT EXISTS idx_di_momentum_outcomes_status ON di_momentum_outcomes(status, scope, source, strategy_id, event_id)`,
	`CREATE INDEX IF NOT EXISTS idx_di_momentum_outcomes_event ON di_momentum_outcomes(event_id)`,
	`CREATE INDEX IF NOT EXISTS idx_di_momentum_outcomes_final ON di_momentum_outcomes(finalized_at_ms) WHERE status <> 'pending'`,
}

type diMomentumOutcomeStop struct {
	Kind        string
	TriggerPx   float64
	CopiedAtMs  int64
	DistanceATR *float64
	Omitted     string
}

type diMomentumOutcomeHistory struct {
	ArtifactSHA256    string
	MeasurementSHA256 string
	CellJSON          string
	ReachN            *int64
	Determinate       *int64
	Reason            string
}

type diMomentumOutcomeDraft struct {
	SignalJSON   string
	SeriesJSON   string
	FeedKey      marketFeedKey
	IntervalMs   int64
	SourceClass  string
	SourceDetail string
	AnchorOpenMs int64
	AnchorClose  int64
	ClosePx      float64
	ATR          float64
	Direction    string
	Stop         diMomentumOutcomeStop
	RuleVersion  string
	HorizonBars  int
	PullbackATR  float64
	History      diMomentumOutcomeHistory
	Unavailable  string
}

type diMomentumOutcomeCursor struct {
	BarsDone      int     `json:"bars_done"`
	Running       float64 `json:"running"`
	StopReached   bool    `json:"stop_reached"`
	LastOpenMs    int64   `json:"last_open_ms"`
	LastBarSHA256 string  `json:"last_bar_sha"`
	EvidenceSHA   string  `json:"evidence_sha"`
}

type diMomentumOutcomeTerminal struct {
	Status     string   `json:"status"`
	MoveATR    *float64 `json:"move_atr"`
	Bars       int      `json:"bars"`
	Reason     string   `json:"reason"`
	StopResult string   `json:"stop_result"`
	StopReason string   `json:"stop_reason"`
}

type diMomentumOutcomeRow struct {
	Role         storageRole
	Scope        string
	Source       string
	StoredID     string
	ProcID       string
	EventID      string
	FeedKey      marketFeedKey
	IntervalMs   int64
	SourceClass  string
	AnchorOpenMs int64
	AnchorClose  int64
	ClosePx      float64
	ATR          float64
	Direction    string
	StopATR      *float64
	StopOmitted  string
	RuleVersion  string
	HorizonBars  int
	PullbackATR  float64
	Cursor       diMomentumOutcomeCursor
	Revision     int64
	ReservedAtMs int64
}

func (r diMomentumOutcomeRow) horizonEndMs() int64 {
	return r.AnchorClose + int64(r.HorizonBars)*r.IntervalMs
}

func (r diMomentumOutcomeRow) series() diMomentumSeriesKey {
	return diMomentumSeriesKey{Key: r.FeedKey, Class: r.SourceClass}
}

func diMomentumOutcomeIsTerminal(status string) bool {
	for _, s := range diMomentumOutcomeTerminalList {
		if s == status {
			return true
		}
	}
	return false
}

func (s *diMomentumStore) ensureOutcomeSchemaTx(ctx context.Context, tx *sql.Tx) error {
	if s.fault != nil {
		if err := s.fault("outcome_schema"); err != nil {
			return err
		}
	}
	for _, stmt := range diMomentumOutcomeSchemaDDL {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO di_momentum_meta (key, value) VALUES ('outcome_schema_version', ?)`, diMomentumOutcomeSchemaVersion); err != nil {
		return err
	}
	var version string
	if err := tx.QueryRowContext(ctx, `SELECT value FROM di_momentum_meta WHERE key = 'outcome_schema_version'`).Scan(&version); err != nil {
		return err
	}
	if version != diMomentumOutcomeSchemaVersion {
		return fmt.Errorf("outcome schema version %q is not %q", version, diMomentumOutcomeSchemaVersion)
	}
	return nil
}

func (s *diMomentumStore) outcomeOff(role storageRole, fs *diMomentumFileState, reason string) {
	if fs.outcomeOff {
		return
	}
	fs.outcomeOff = true
	fmt.Printf("[di-momentum] WARN: outcome schema for the %s state file is unavailable (%s); outcome records there are off until restart (warnings and trading unaffected)\n", role, reason)
}

func diMomentumNullFloat(v *float64) any {
	if v == nil {
		return nil
	}
	return *v
}

func diMomentumNullInt(v *int64) any {
	if v == nil {
		return nil
	}
	return *v
}

func (s *diMomentumStore) saveOutcomeCompanion(ctx context.Context, tx *sql.Tx, role storageRole, fs *diMomentumFileState, b diMomentumReachBinding,
	defJSON string, ev *diMomentumEventRecord, d *diMomentumOutcomeDraft) error {
	if fs.outcomeOff {
		return errDIMomentumOutcomeOff
	}
	if s.fault != nil {
		if err := s.fault("outcome_savepoint"); err != nil {
			return fmt.Errorf("%w: %v", errDIMomentumOutcomeTxBroken, err)
		}
	}
	if _, err := tx.ExecContext(ctx, `SAVEPOINT di_momentum_outcome`); err != nil {
		return fmt.Errorf("%w: %v", errDIMomentumOutcomeTxBroken, err)
	}
	err := func() error {
		if err := s.ensureOutcomeSchemaTx(ctx, tx); err != nil {
			if !diMomentumBusyErr(err) {
				s.outcomeOff(role, fs, err.Error())
			}
			return err
		}
		if s.fault != nil {
			if err := s.fault("outcome_insert"); err != nil {
				return err
			}
		}
		status, reason := diMomentumOutcomePending, ""
		if d.Unavailable != "" {
			status, reason = diMomentumOutcomeUnavailable, d.Unavailable
		}
		nowMs := time.Now().UTC().UnixMilli()
		finalized := int64(0)
		stopResult, stopReason := "", ""
		if status == diMomentumOutcomeUnavailable {
			finalized = nowMs
			stopResult, stopReason = diMomentumStopUnknown, d.Stop.Omitted
			if stopReason == "" {
				stopReason = "outcome_unavailable"
			}
		}
		var trigger *float64
		if d.Stop.Kind != "" {
			v := d.Stop.TriggerPx
			trigger = &v
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO di_momentum_outcomes
(scope, source, strategy_id, event_id, activation_id, position_id, profile, definition_digest, definition_json, signal_json, series_json,
 feed_host, feed_namespace, feed_symbol, timeframe, interval_ms, source_class, source_detail, anchor_open_ms, anchor_close_ms, anchor_close, atr, direction,
 stop_kind, stop_trigger, stop_copied_at_ms, stop_distance_atr, stop_omitted, rule_version, horizon_bars, pullback_atr,
 hist_artifact_sha256, hist_measurement_sha256, hist_cell_json, hist_reach_n, hist_determinate, hist_reason,
 status, unavailable_reason, stop_result, stop_reason, reserved_at_ms, finalized_at_ms, updated_at_ms, run_id)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			b.Scope, b.Source, b.StrategyID, ev.ID, b.ActivationID, b.PositionID, b.Profile, b.Digest, defJSON, d.SignalJSON, d.SeriesJSON,
			d.FeedKey.Host, d.FeedKey.Namespace, d.FeedKey.Symbol, d.FeedKey.Timeframe, d.IntervalMs, d.SourceClass, d.SourceDetail,
			d.AnchorOpenMs, d.AnchorClose, d.ClosePx, d.ATR, d.Direction,
			d.Stop.Kind, diMomentumNullFloat(trigger), d.Stop.CopiedAtMs, diMomentumNullFloat(d.Stop.DistanceATR), d.Stop.Omitted,
			d.RuleVersion, d.HorizonBars, d.PullbackATR,
			d.History.ArtifactSHA256, d.History.MeasurementSHA256, d.History.CellJSON, diMomentumNullInt(d.History.ReachN), diMomentumNullInt(d.History.Determinate), d.History.Reason,
			status, reason, stopResult, stopReason, nowMs, finalized, nowMs, s.runID)
		return err
	}()
	if err != nil {
		if _, rerr := tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT di_momentum_outcome`); rerr != nil {
			return fmt.Errorf("%w: %v; the savepoint did not roll back: %v", errDIMomentumOutcomeTxBroken, err, rerr)
		}
		if _, rerr := tx.ExecContext(ctx, `RELEASE SAVEPOINT di_momentum_outcome`); rerr != nil {
			return fmt.Errorf("%w: %v; the savepoint was not released: %v", errDIMomentumOutcomeTxBroken, err, rerr)
		}
		return err
	}
	if _, err := tx.ExecContext(ctx, `RELEASE SAVEPOINT di_momentum_outcome`); err != nil {
		return fmt.Errorf("%w: %v", errDIMomentumOutcomeTxBroken, err)
	}
	ev.OutcomeRecorded = true
	if d.Unavailable != "" {
		ev.OutcomeUnavailable = d.Unavailable
	}
	return nil
}

func (s *diMomentumStore) outcomeDB(procID string, admitted map[storageRole]bool) (*StateDB, storageRole, error) {
	if s == nil || s.st == nil {
		return nil, "", errDIMomentumNotAdmitted
	}
	db, err := s.st.dbForStrategy(procID)
	if err != nil {
		return nil, "", err
	}
	if db.readOnly || isInMemoryDBPath(db.path) {
		return nil, "", errDIMomentumNotAdmitted
	}
	role := db.storageRoleOf()
	if admitted != nil && !admitted[role] {
		return nil, "", errDIMomentumNotAdmitted
	}
	return db, role, nil
}

func (s *diMomentumStore) outcomeTx(db *StateDB, role storageRole, admit func() error, fn func(ctx context.Context, tx *sql.Tx) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	fs := s.fileState(role)
	if fs.latched {
		return errDIMomentumLatched
	}
	if fs.outcomeOff {
		return errDIMomentumOutcomeOff
	}
	conn, release, err := s.borrow(db.db)
	if err != nil {
		return err
	}
	defer release()
	if !fs.outcomeSchemaReady {
		if err := s.ensureOutcomeSchemaOwnTx(conn); err != nil {
			if diMomentumBusyErr(err) {
				return errDIMomentumContention
			}
			s.outcomeOff(role, fs, err.Error())
			return errDIMomentumOutcomeOff
		}
		fs.outcomeSchemaReady = true
	}
	if admit != nil {
		if err := admit(); err != nil {
			return err
		}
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
	if err := fn(ctx, tx); err != nil {
		if diMomentumBusyErr(err) {
			return errDIMomentumContention
		}
		return err
	}
	if s.fault != nil {
		if err := s.fault("outcome_commit"); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		if diMomentumBusyErr(err) {
			return errDIMomentumContention
		}
		return err
	}
	return nil
}

func (s *diMomentumStore) ensureOutcomeSchemaOwnTx(conn *sql.Conn) error {
	ctx, cancel := context.WithTimeout(context.Background(), s.txTimeout)
	defer cancel()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, stmt := range diMomentumSchemaDDL {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	if err := s.ensureOutcomeSchemaTx(ctx, tx); err != nil {
		return err
	}
	return tx.Commit()
}

type diMomentumOutcomeScan struct {
	Rows   []diMomentumOutcomeRow
	Series []diMomentumSeriesKey
	Next   string
	Total  int
}

func diMomentumOutcomeRowKey(r diMomentumOutcomeRow) string {
	return r.Scope + "\x00" + r.Source + "\x00" + r.StoredID + "\x00" + r.EventID
}

func (s *diMomentumStore) scanPendingOutcomes(ctx context.Context, db *StateDB, role storageRole, owned map[string]string, after string, limit int) (diMomentumOutcomeScan, error) {
	var out diMomentumOutcomeScan
	if len(owned) == 0 || limit <= 0 {
		return out, nil
	}
	reader, release, err := db.edgeReadHandle()
	if err != nil {
		return out, err
	}
	defer release()
	tx, err := reader.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	var present int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'di_momentum_outcomes'`).Scan(&present); err != nil {
		return out, err
	}
	if present == 0 {
		return out, errDIMomentumOutcomeNoSchema
	}
	stored := make([]string, 0, len(owned))
	for sid := range owned {
		stored = append(stored, sid)
	}
	ph := strings.TrimSuffix(strings.Repeat("?,", len(stored)), ",")
	args := make([]any, 0, len(stored))
	for _, sid := range stored {
		args = append(args, sid)
	}
	rows, err := tx.QueryContext(ctx, `SELECT scope, source, strategy_id, event_id, feed_host, feed_namespace, feed_symbol, timeframe, interval_ms, source_class,
 anchor_open_ms, anchor_close_ms, anchor_close, atr, direction, stop_distance_atr, stop_omitted, rule_version, horizon_bars, pullback_atr,
 bars_done, running_atr, stop_reached, last_open_ms, last_bar_sha256, evidence_sha256, revision, reserved_at_ms
FROM di_momentum_outcomes WHERE status = 'pending' AND strategy_id IN (`+ph+`)
ORDER BY scope, source, strategy_id, event_id`, args...)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	var all []diMomentumOutcomeRow
	for rows.Next() {
		var r diMomentumOutcomeRow
		var stop sql.NullFloat64
		var reached int
		if err := rows.Scan(&r.Scope, &r.Source, &r.StoredID, &r.EventID, &r.FeedKey.Host, &r.FeedKey.Namespace, &r.FeedKey.Symbol, &r.FeedKey.Timeframe,
			&r.IntervalMs, &r.SourceClass, &r.AnchorOpenMs, &r.AnchorClose, &r.ClosePx, &r.ATR, &r.Direction, &stop, &r.StopOmitted, &r.RuleVersion,
			&r.HorizonBars, &r.PullbackATR, &r.Cursor.BarsDone, &r.Cursor.Running, &reached, &r.Cursor.LastOpenMs, &r.Cursor.LastBarSHA256,
			&r.Cursor.EvidenceSHA, &r.Revision, &r.ReservedAtMs); err != nil {
			return out, err
		}
		if stop.Valid {
			v := stop.Float64
			r.StopATR = &v
		}
		r.Cursor.StopReached = reached != 0
		r.Role = role
		r.ProcID = owned[r.StoredID]
		all = append(all, r)
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	out.Total = len(all)
	seen := make(map[diMomentumSeriesKey]bool)
	for _, r := range all {
		if sk := r.series(); !seen[sk] {
			seen[sk] = true
			out.Series = append(out.Series, sk)
		}
	}
	start := 0
	if after != "" {
		start = len(all)
		for i, r := range all {
			if diMomentumOutcomeRowKey(r) > after {
				start = i
				break
			}
		}
	}
	for i := 0; i < len(all) && len(out.Rows) < limit; i++ {
		out.Rows = append(out.Rows, all[(start+i)%len(all)])
	}
	if len(out.Rows) > 0 {
		out.Next = diMomentumOutcomeRowKey(out.Rows[len(out.Rows)-1])
	}
	return out, nil
}

type diMomentumOutcomeUpdate struct {
	Row      diMomentumOutcomeRow
	Cursor   diMomentumOutcomeCursor
	Hold     string
	Terminal *diMomentumOutcomeTerminal
}

func (s *diMomentumStore) applyOutcomeUpdate(db *StateDB, u diMomentumOutcomeUpdate, admit func() error) error {
	return s.outcomeTx(db, u.Row.Role, admit, func(ctx context.Context, tx *sql.Tx) error {
		if s.fault != nil {
			if err := s.fault("outcome_update"); err != nil {
				return err
			}
		}
		nowMs := time.Now().UTC().UnixMilli()
		status, finalized := diMomentumOutcomePending, int64(0)
		var move any
		stopResult, stopReason, reason, bars := "", "", "", 0
		if t := u.Terminal; t != nil {
			status, finalized = t.Status, nowMs
			move = diMomentumNullFloat(t.MoveATR)
			stopResult, stopReason, reason, bars = t.StopResult, t.StopReason, t.Reason, t.Bars
		}
		c := u.Cursor
		res, err := tx.ExecContext(ctx, `UPDATE di_momentum_outcomes SET bars_done = ?, running_atr = ?, stop_reached = ?, last_open_ms = ?, last_bar_sha256 = ?,
 evidence_sha256 = ?, hold_reason = ?, status = ?, move_atr = ?, stop_result = ?, stop_reason = ?, terminal_reason = ?, terminal_bars = ?,
 finalized_at_ms = ?, updated_at_ms = ?, revision = revision + 1
WHERE scope = ? AND source = ? AND strategy_id = ? AND event_id = ? AND status = 'pending' AND revision = ?`,
			c.BarsDone, c.Running, boolToInt(c.StopReached), c.LastOpenMs, c.LastBarSHA256, c.EvidenceSHA, u.Hold, status, move, stopResult, stopReason,
			reason, bars, finalized, nowMs, u.Row.Scope, u.Row.Source, u.Row.StoredID, u.Row.EventID, u.Row.Revision)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return errDIMomentumOutcomeStale
		}
		return nil
	})
}

func (s *diMomentumStore) pruneOutcomes(db *StateDB, role storageRole, stored []string, beforeMs int64, admit func() error) (int64, error) {
	if len(stored) == 0 {
		return 0, nil
	}
	var n int64
	err := s.outcomeTx(db, role, admit, func(ctx context.Context, tx *sql.Tx) error {
		ph := strings.TrimSuffix(strings.Repeat("?,", len(stored)), ",")
		args := []any{beforeMs}
		for _, sid := range stored {
			args = append(args, sid)
		}
		args = append(args, diMomentumOutcomePruneBatch)
		res, err := tx.ExecContext(ctx, `DELETE FROM di_momentum_outcomes WHERE rowid IN (
SELECT rowid FROM di_momentum_outcomes WHERE status <> 'pending' AND finalized_at_ms > 0 AND finalized_at_ms < ? AND strategy_id IN (`+ph+`)
ORDER BY finalized_at_ms LIMIT ?)`, args...)
		if err != nil {
			return err
		}
		n, _ = res.RowsAffected()
		return nil
	})
	return n, err
}

func countDIMomentumOutcomes(db *StateDB) (map[string]int64, bool, error) {
	ok, err := tableExists(db, "di_momentum_outcomes")
	if err != nil || !ok {
		return nil, false, err
	}
	rows, err := db.db.Query(`SELECT status, COUNT(*) FROM di_momentum_outcomes GROUP BY status`)
	if err != nil {
		return nil, true, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var status string
		var n int64
		if err := rows.Scan(&status, &n); err != nil {
			return out, true, err
		}
		out[status] = n
	}
	return out, true, rows.Err()
}

func diMomentumOutcomeJSON(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(raw)
}
