package main

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

const regimeOverrideSchemaDDL = `
CREATE TABLE IF NOT EXISTS regime_overrides (
    scope TEXT NOT NULL CHECK (scope IN ('live','paper')),
    source TEXT NOT NULL DEFAULT '',
    strategy_id TEXT NOT NULL CHECK (strategy_id != ''),
    fingerprint TEXT NOT NULL,
    state TEXT NOT NULL CHECK (state IN ('active','cleared','expired')),
    label TEXT NOT NULL DEFAULT '',
    actor TEXT NOT NULL DEFAULT '',
    reason TEXT NOT NULL DEFAULT '',
    set_at_ms INTEGER NOT NULL DEFAULT 0,
    expires_at_ms INTEGER NOT NULL DEFAULT 0,
    revision INTEGER NOT NULL CHECK (revision > 0),
    updated_at_ms INTEGER NOT NULL,
    PRIMARY KEY (scope, source, strategy_id),
    CHECK (state != 'active' OR label != ''),
    CHECK (scope = 'paper' OR source = '')
);

CREATE TABLE IF NOT EXISTS regime_override_events (
    event_id INTEGER PRIMARY KEY AUTOINCREMENT,
    scope TEXT NOT NULL CHECK (scope IN ('live','paper')),
    source TEXT NOT NULL DEFAULT '',
    strategy_id TEXT NOT NULL CHECK (strategy_id != ''),
    fingerprint TEXT NOT NULL,
    revision INTEGER NOT NULL CHECK (revision > 0),
    action TEXT NOT NULL CHECK (action IN ('set','clear','expire','retire')),
    label TEXT NOT NULL DEFAULT '',
    prev_state TEXT NOT NULL DEFAULT '',
    prev_label TEXT NOT NULL DEFAULT '',
    actor TEXT NOT NULL DEFAULT '',
    reason TEXT NOT NULL DEFAULT '',
    at_ms INTEGER NOT NULL,
    expires_at_ms INTEGER NOT NULL DEFAULT 0,
    request_id TEXT NOT NULL DEFAULT '',
    request_digest TEXT NOT NULL DEFAULT '',
    UNIQUE (scope, source, strategy_id, revision)
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_override_events_request
    ON regime_override_events(request_id) WHERE request_id != '';
CREATE INDEX IF NOT EXISTS idx_override_events_strategy
    ON regime_override_events(scope, source, strategy_id, at_ms);
CREATE TRIGGER IF NOT EXISTS regime_override_events_no_update
BEFORE UPDATE ON regime_override_events
BEGIN
    SELECT RAISE(ABORT, 'regime override events are append-only');
END;
CREATE TRIGGER IF NOT EXISTS regime_override_events_no_delete
BEFORE DELETE ON regime_override_events
BEGIN
    SELECT RAISE(ABORT, 'regime override events are append-only');
END;

CREATE TABLE IF NOT EXISTS regime_override_alerts (
    event_id INTEGER PRIMARY KEY REFERENCES regime_override_events(event_id),
    state TEXT NOT NULL CHECK (state IN ('pending','sending','delivered','failed','uncertain')),
    attempts INTEGER NOT NULL DEFAULT 0,
    detail TEXT NOT NULL DEFAULT '',
    updated_at_ms INTEGER NOT NULL
);
CREATE TRIGGER IF NOT EXISTS regime_override_alerts_no_delete
BEFORE DELETE ON regime_override_alerts
BEGIN
    SELECT RAISE(ABORT, 'regime override alert records are kept');
END;
`

const (
	regimeOverrideAlertPending   = "pending"
	regimeOverrideAlertSending   = "sending"
	regimeOverrideAlertDelivered = "delivered"
	regimeOverrideAlertFailed    = "failed"
	regimeOverrideAlertUncertain = "uncertain"

	regimeOverrideActionRetire = "retire"
)

func (sdb *StateDB) migrateRegimeOverrideSchema() error {
	if _, err := sdb.db.Exec(regimeOverrideSchemaDDL); err != nil {
		return fmt.Errorf("create regime override tables: %w", err)
	}
	return nil
}

type regimeOverrideRow struct {
	Partition   RiskPartition
	StrategyID  string
	StorageID   string
	Fingerprint string
	State       string
	Label       string
	Actor       string
	Reason      string
	SetAt       time.Time
	ExpiresAt   *time.Time
	Revision    int64
	UpdatedAt   time.Time
}

type regimeOverrideEvent struct {
	EventID     int64      `json:"event_id"`
	Partition   string     `json:"partition"`
	StrategyID  string     `json:"strategy_id"`
	Revision    int64      `json:"revision"`
	Action      string     `json:"action"`
	Label       string     `json:"label,omitempty"`
	PrevState   string     `json:"prev_state,omitempty"`
	PrevLabel   string     `json:"prev_label,omitempty"`
	Actor       string     `json:"actor,omitempty"`
	Reason      string     `json:"reason,omitempty"`
	At          time.Time  `json:"at"`
	ExpiresAt   *time.Time `json:"expires_at,omitempty"`
	RequestID   string     `json:"request_id,omitempty"`
	AlertState  string     `json:"alert_state,omitempty"`
	AlertDetail string     `json:"alert_detail,omitempty"`
}

type regimeOverrideChange struct {
	Partition        RiskPartition
	StrategyID       string
	Fingerprint      string
	Action           string
	Label            string
	Actor            string
	Reason           string
	At               time.Time
	ExpiresAt        *time.Time
	ExpectedRevision int64
	RequestID        string
	RequestDigest    string
}

type regimeOverrideCommit struct {
	Row      regimeOverrideRow
	Event    regimeOverrideEvent
	Replayed bool
}

var errRegimeOverrideRevisionMoved = errors.New("the override revision moved")

func msToTime(ms int64) time.Time {
	if ms <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms).UTC()
}

func optionalMsTime(ms int64) *time.Time {
	if ms <= 0 {
		return nil
	}
	t := time.UnixMilli(ms).UTC()
	return &t
}

func optionalTimeMs(t *time.Time) int64 {
	if t == nil || t.IsZero() {
		return 0
	}
	return t.UTC().UnixMilli()
}

func validRegimeOverridePartition(p RiskPartition) error {
	switch p.Scope {
	case ScopeLive:
		if p.Source != "" {
			return fmt.Errorf("live partition carries paper source %q", p.Source)
		}
		return nil
	case ScopePaper:
		return nil
	}
	return fmt.Errorf("override record has no owning partition")
}

func (sdb *StateDB) regimeOverrideOwner(procID string, p RiskPartition) (string, error) {
	if err := validRegimeOverridePartition(p); err != nil {
		return "", fmt.Errorf("strategy %q: %w", procID, err)
	}
	sid, err := sdb.toStorageID(procID)
	if err != nil {
		return "", err
	}
	if sdb.ident != nil {
		if owned, ok := sdb.ident.procPartition[procID]; ok && owned != p {
			return "", fmt.Errorf("strategy %q is owned by the %s partition in the %s state file, not %s", procID, partitionLabel(owned), sdb.storageRoleOf(), partitionLabel(p))
		}
	}
	return sid, nil
}

const regimeOverrideRowColumns = `scope, source, strategy_id, fingerprint, state, label, actor, reason, set_at_ms, expires_at_ms, revision, updated_at_ms`

type regimeOverrideRowScanner interface {
	Scan(dest ...any) error
}

func scanRegimeOverrideRow(sc regimeOverrideRowScanner) (regimeOverrideRow, error) {
	var r regimeOverrideRow
	var scope string
	var setMs, expMs, updMs int64
	if err := sc.Scan(&scope, &r.Partition.Source, &r.StorageID, &r.Fingerprint, &r.State, &r.Label, &r.Actor, &r.Reason, &setMs, &expMs, &r.Revision, &updMs); err != nil {
		return r, err
	}
	r.Partition.Scope = PortfolioScope(scope)
	r.SetAt, r.ExpiresAt, r.UpdatedAt = msToTime(setMs), optionalMsTime(expMs), msToTime(updMs)
	return r, nil
}

func (sdb *StateDB) loadRegimeOverrideRows() ([]regimeOverrideRow, error) {
	if sdb == nil || sdb.db == nil {
		return nil, fmt.Errorf("state db unavailable")
	}
	rows, err := sdb.db.Query(`SELECT ` + regimeOverrideRowColumns + ` FROM regime_overrides ORDER BY scope, source, strategy_id`)
	if err != nil {
		return nil, fmt.Errorf("read regime overrides: %w", err)
	}
	defer rows.Close()
	var out []regimeOverrideRow
	for rows.Next() {
		r, err := scanRegimeOverrideRow(rows)
		if err != nil {
			return nil, fmt.Errorf("read regime override row: %w", err)
		}
		r.StrategyID = sdb.fromStorageID(r.StorageID)
		out = append(out, r)
	}
	return out, rows.Err()
}

func (sdb *StateDB) loadRegimeOverrideRow(procID string, p RiskPartition) (*regimeOverrideRow, error) {
	if sdb == nil || sdb.db == nil {
		return nil, fmt.Errorf("state db unavailable")
	}
	sid, err := sdb.regimeOverrideOwner(procID, p)
	if err != nil {
		return nil, err
	}
	return readRegimeOverrideRow(sdb.db, sid, p, procID)
}

type regimeOverrideQueryer interface {
	QueryRow(query string, args ...any) *sql.Row
}

func readRegimeOverrideRow(q regimeOverrideQueryer, sid string, p RiskPartition, procID string) (*regimeOverrideRow, error) {
	r, err := scanRegimeOverrideRow(q.QueryRow(`SELECT `+regimeOverrideRowColumns+` FROM regime_overrides WHERE scope = ? AND source = ? AND strategy_id = ?`, string(p.Scope), p.Source, sid))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read regime override for %s: %w", procID, err)
	}
	r.StrategyID = procID
	return &r, nil
}

func scanRegimeOverrideEvent(sc regimeOverrideRowScanner, sdb *StateDB) (regimeOverrideEvent, error) {
	var e regimeOverrideEvent
	var scope, source, sid string
	var atMs, expMs int64
	var alertState, alertDetail sql.NullString
	if err := sc.Scan(&e.EventID, &scope, &source, &sid, &e.Revision, &e.Action, &e.Label, &e.PrevState, &e.PrevLabel, &e.Actor, &e.Reason, &atMs, &expMs, &e.RequestID, &alertState, &alertDetail); err != nil {
		return e, err
	}
	e.Partition = RiskPartition{Scope: PortfolioScope(scope), Source: source}.String()
	e.StrategyID = sdb.fromStorageID(sid)
	e.At, e.ExpiresAt = msToTime(atMs), optionalMsTime(expMs)
	e.AlertState, e.AlertDetail = alertState.String, alertDetail.String
	return e, nil
}

const regimeOverrideEventSelect = `SELECT e.event_id, e.scope, e.source, e.strategy_id, e.revision, e.action, e.label, e.prev_state, e.prev_label,
    e.actor, e.reason, e.at_ms, e.expires_at_ms, e.request_id, a.state, a.detail
    FROM regime_override_events e LEFT JOIN regime_override_alerts a ON a.event_id = e.event_id`

func (sdb *StateDB) loadRegimeOverrideEvents(procID string, p RiskPartition, limit int) ([]regimeOverrideEvent, error) {
	if sdb == nil || sdb.db == nil {
		return nil, fmt.Errorf("state db unavailable")
	}
	sid, err := sdb.regimeOverrideOwner(procID, p)
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 20
	}
	rows, err := sdb.db.Query(regimeOverrideEventSelect+` WHERE e.scope = ? AND e.source = ? AND e.strategy_id = ? ORDER BY e.event_id DESC LIMIT ?`, string(p.Scope), p.Source, sid, limit)
	if err != nil {
		return nil, fmt.Errorf("read regime override events: %w", err)
	}
	defer rows.Close()
	var out []regimeOverrideEvent
	for rows.Next() {
		e, err := scanRegimeOverrideEvent(rows, sdb)
		if err != nil {
			return nil, fmt.Errorf("read regime override event: %w", err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (sdb *StateDB) loadRegimeOverrideEventsSince(since time.Time) ([]regimeOverrideEvent, error) {
	if sdb == nil || sdb.db == nil {
		return nil, fmt.Errorf("state db unavailable")
	}
	rows, err := sdb.db.Query(regimeOverrideEventSelect+` WHERE e.at_ms >= ? ORDER BY e.event_id`, since.UTC().UnixMilli())
	if err != nil {
		return nil, fmt.Errorf("read regime override events: %w", err)
	}
	defer rows.Close()
	var out []regimeOverrideEvent
	for rows.Next() {
		e, err := scanRegimeOverrideEvent(rows, sdb)
		if err != nil {
			return nil, fmt.Errorf("read regime override event: %w", err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (sdb *StateDB) loadAllRegimeOverrideEvents() ([]regimeOverrideEvent, error) {
	return sdb.loadRegimeOverrideEventsSince(time.UnixMilli(0))
}

func (sdb *StateDB) eventByRequestID(tx *sql.Tx, requestID string) (*regimeOverrideEvent, string, error) {
	row := tx.QueryRow(regimeOverrideEventSelect+` WHERE e.request_id = ?`, requestID)
	e, err := scanRegimeOverrideEvent(row, sdb)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	var digest string
	if err := tx.QueryRow(`SELECT request_digest FROM regime_override_events WHERE event_id = ?`, e.EventID).Scan(&digest); err != nil {
		return nil, "", err
	}
	return &e, digest, nil
}

func (sdb *StateDB) commitRegimeOverrideChange(ch regimeOverrideChange) (regimeOverrideCommit, error) {
	if sdb == nil || sdb.db == nil {
		return regimeOverrideCommit{}, fmt.Errorf("state db unavailable")
	}
	sid, err := sdb.regimeOverrideOwner(ch.StrategyID, ch.Partition)
	if err != nil {
		return regimeOverrideCommit{}, err
	}
	return sdb.commitRegimeOverrideChangeRaw(ch, sid)
}

func (sdb *StateDB) commitRegimeOverrideChangeRaw(ch regimeOverrideChange, sid string) (regimeOverrideCommit, error) {
	var out regimeOverrideCommit
	if sdb == nil || sdb.db == nil {
		return out, fmt.Errorf("state db unavailable")
	}
	if sdb.readOnly {
		return out, fmt.Errorf("%s state file is open read-only", sdb.storageRoleOf())
	}
	if err := validRegimeOverridePartition(ch.Partition); err != nil {
		return out, err
	}
	if strings.TrimSpace(sid) == "" {
		return out, fmt.Errorf("override change has no stored strategy id")
	}
	at := ch.At.UTC()
	if at.IsZero() {
		return out, fmt.Errorf("override change has no time")
	}
	tx, err := sdb.db.Begin()
	if err != nil {
		return out, fmt.Errorf("begin regime override change: %w", err)
	}
	defer tx.Rollback()
	if ch.RequestID != "" {
		prior, digest, err := sdb.eventByRequestID(tx, ch.RequestID)
		if err != nil {
			return out, fmt.Errorf("read prior request %s: %w", ch.RequestID, err)
		}
		if prior != nil {
			if digest != ch.RequestDigest || prior.StrategyID != ch.StrategyID {
				return out, fmt.Errorf("request id %s was already used for a different override change", ch.RequestID)
			}
			cur, err := readRegimeOverrideRow(tx, sid, ch.Partition, ch.StrategyID)
			if err != nil {
				return out, err
			}
			if cur != nil {
				out.Row = *cur
			}
			out.Event, out.Replayed = *prior, true
			return out, nil
		}
	}
	cur, err := readRegimeOverrideRow(tx, sid, ch.Partition, ch.StrategyID)
	if err != nil {
		return out, err
	}
	curRev, curState, curLabel := int64(0), "", ""
	if cur != nil {
		curRev, curState, curLabel = cur.Revision, cur.State, cur.Label
	}
	if ch.ExpectedRevision >= 0 && ch.ExpectedRevision != curRev {
		return out, fmt.Errorf("%w: expected revision %d, current revision %d", errRegimeOverrideRevisionMoved, ch.ExpectedRevision, curRev)
	}
	next := regimeOverrideRow{Partition: ch.Partition, StrategyID: ch.StrategyID, StorageID: sid, Fingerprint: ch.Fingerprint, Revision: curRev + 1, UpdatedAt: at}
	switch ch.Action {
	case regimeOverrideActionSet:
		if strings.TrimSpace(ch.Label) == "" {
			return out, fmt.Errorf("a set needs a label")
		}
		next.State, next.Label, next.Actor, next.Reason, next.SetAt, next.ExpiresAt = regimeOverrideStateActive, ch.Label, ch.Actor, ch.Reason, at, ch.ExpiresAt
	case regimeOverrideActionClear, regimeOverrideActionRetire:
		if curState != regimeOverrideStateActive {
			return out, fmt.Errorf("strategy %s has no active override to clear", ch.StrategyID)
		}
		next.State, next.Actor, next.Reason = regimeOverrideStateCleared, ch.Actor, ch.Reason
		next.SetAt = at
		if ch.Fingerprint == "" {
			next.Fingerprint = cur.Fingerprint
		}
	case regimeOverrideActionExpire:
		if curState != regimeOverrideStateActive || cur.ExpiresAt == nil || cur.ExpiresAt.After(at) {
			return out, fmt.Errorf("strategy %s has no override due to expire", ch.StrategyID)
		}
		next.State, next.Actor, next.Reason, next.SetAt, next.Fingerprint = regimeOverrideStateExpired, ch.Actor, ch.Reason, at, cur.Fingerprint
	default:
		return out, fmt.Errorf("unknown override action %q", ch.Action)
	}
	if _, err := tx.Exec(`INSERT INTO regime_overrides (`+regimeOverrideRowColumns+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(scope, source, strategy_id) DO UPDATE SET
		    fingerprint = excluded.fingerprint, state = excluded.state, label = excluded.label,
		    actor = excluded.actor, reason = excluded.reason, set_at_ms = excluded.set_at_ms,
		    expires_at_ms = excluded.expires_at_ms, revision = excluded.revision, updated_at_ms = excluded.updated_at_ms
		WHERE regime_overrides.revision = ?`,
		string(ch.Partition.Scope), ch.Partition.Source, sid, next.Fingerprint, next.State, next.Label, next.Actor, next.Reason,
		next.SetAt.UnixMilli(), optionalTimeMs(next.ExpiresAt), next.Revision, at.UnixMilli(), curRev); err != nil {
		return out, fmt.Errorf("write regime override for %s: %w", ch.StrategyID, err)
	}
	res, err := tx.Exec(`INSERT INTO regime_override_events
		(scope, source, strategy_id, fingerprint, revision, action, label, prev_state, prev_label, actor, reason, at_ms, expires_at_ms, request_id, request_digest)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		string(ch.Partition.Scope), ch.Partition.Source, sid, next.Fingerprint, next.Revision, ch.Action, next.Label, curState, curLabel,
		ch.Actor, ch.Reason, at.UnixMilli(), optionalTimeMs(next.ExpiresAt), ch.RequestID, ch.RequestDigest)
	if err != nil {
		return out, fmt.Errorf("record regime override event for %s: %w", ch.StrategyID, err)
	}
	eventID, err := res.LastInsertId()
	if err != nil {
		return out, err
	}
	if _, err := tx.Exec(`INSERT INTO regime_override_alerts (event_id, state, attempts, detail, updated_at_ms) VALUES (?, 'pending', 0, '', ?)`, eventID, at.UnixMilli()); err != nil {
		return out, fmt.Errorf("queue regime override alert for %s: %w", ch.StrategyID, err)
	}
	var revCheck int64
	if err := tx.QueryRow(`SELECT revision FROM regime_overrides WHERE scope = ? AND source = ? AND strategy_id = ?`, string(ch.Partition.Scope), ch.Partition.Source, sid).Scan(&revCheck); err != nil || revCheck != next.Revision {
		return out, fmt.Errorf("%w: the row did not take revision %d", errRegimeOverrideRevisionMoved, next.Revision)
	}
	if storeCommitHook != nil {
		if err := storeCommitHook(sdb.storageRoleOf()); err != nil {
			return out, fmt.Errorf("commit hook (%s): %w", sdb.storageRoleOf(), err)
		}
	}
	if err := tx.Commit(); err != nil {
		return out, fmt.Errorf("commit regime override change for %s: %w", ch.StrategyID, err)
	}
	out.Row = next
	out.Event = regimeOverrideEvent{EventID: eventID, Partition: ch.Partition.String(), StrategyID: ch.StrategyID, Revision: next.Revision,
		Action: ch.Action, Label: next.Label, PrevState: curState, PrevLabel: curLabel, Actor: ch.Actor, Reason: ch.Reason,
		At: at, ExpiresAt: next.ExpiresAt, RequestID: ch.RequestID, AlertState: regimeOverrideAlertPending}
	return out, nil
}

func (sdb *StateDB) regimeOverrideAlertsInState(states ...string) ([]regimeOverrideEvent, error) {
	if sdb == nil || sdb.db == nil {
		return nil, fmt.Errorf("state db unavailable")
	}
	marks := make([]string, len(states))
	args := make([]any, len(states))
	for i, s := range states {
		marks[i], args[i] = "?", s
	}
	rows, err := sdb.db.Query(regimeOverrideEventSelect+` WHERE a.state IN (`+strings.Join(marks, ",")+`) ORDER BY e.event_id`, args...)
	if err != nil {
		return nil, fmt.Errorf("read regime override alerts: %w", err)
	}
	defer rows.Close()
	var out []regimeOverrideEvent
	for rows.Next() {
		e, err := scanRegimeOverrideEvent(rows, sdb)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (sdb *StateDB) transitionRegimeOverrideAlert(eventID int64, from []string, to, detail string, at time.Time, attempt bool) (bool, error) {
	if sdb == nil || sdb.db == nil {
		return false, fmt.Errorf("state db unavailable")
	}
	marks := make([]string, len(from))
	args := []any{to, detail, at.UTC().UnixMilli()}
	inc := 0
	if attempt {
		inc = 1
	}
	args = append(args, inc, eventID)
	for i, s := range from {
		marks[i] = "?"
		args = append(args, s)
	}
	res, err := sdb.db.Exec(`UPDATE regime_override_alerts SET state = ?, detail = ?, updated_at_ms = ?, attempts = attempts + ?
		WHERE event_id = ? AND state IN (`+strings.Join(marks, ",")+`)`, args...)
	if err != nil {
		return false, fmt.Errorf("update regime override alert %d: %w", eventID, err)
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (sdb *StateDB) regimeOverrideStorageIDsKnown() map[string]bool {
	if sdb == nil || sdb.ident == nil {
		return nil
	}
	out := make(map[string]bool, len(sdb.ident.storeToProc))
	for sid := range sdb.ident.storeToProc {
		out[sid] = true
	}
	return out
}

func (sdb *StateDB) regimeOverrideEventByRequest(requestID string) (*regimeOverrideEvent, string, error) {
	if sdb == nil || sdb.db == nil {
		return nil, "", fmt.Errorf("state db unavailable")
	}
	if strings.TrimSpace(requestID) == "" {
		return nil, "", nil
	}
	row := sdb.db.QueryRow(regimeOverrideEventSelect+` WHERE e.request_id = ?`, requestID)
	e, err := scanRegimeOverrideEvent(row, sdb)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	var digest string
	if err := sdb.db.QueryRow(`SELECT request_digest FROM regime_override_events WHERE event_id = ?`, e.EventID).Scan(&digest); err != nil {
		return nil, "", err
	}
	return &e, digest, nil
}
