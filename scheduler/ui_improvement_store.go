package main

import (
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

const (
	improvementAccepted          = "accepted"
	improvementOK                = "ok"
	improvementInvalid           = "invalid"
	improvementFailed            = "failed"
	improvementTuningRequested   = "tuning_requested"
	improvementTuningStarted     = "tuning_started"
	improvementTuningFailed      = "tuning_failed"
	improvementTuningInterrupted = "tuning_interrupted"
	improvementRanked            = "ranked"
	improvementRankingFailed     = "ranking_failed"
	improvementSuggestion        = "suggestion"
	improvementRejected          = "rejected"

	improvementHistoryLimit = 20
)

const strategyImprovementSchemaDDL = `
CREATE TABLE IF NOT EXISTS strategy_improvement_events (
    rowid INTEGER PRIMARY KEY AUTOINCREMENT,
    partition TEXT NOT NULL,
    request_id TEXT NOT NULL,
    event_kind TEXT NOT NULL CHECK (event_kind IN ('accepted', 'ok', 'invalid', 'failed', 'tuning_requested', 'tuning_started',
        'tuning_failed', 'tuning_interrupted', 'ranked', 'ranking_failed', 'suggestion', 'rejected')),
    attempt INTEGER NOT NULL DEFAULT 0,
    strategy_id TEXT NOT NULL DEFAULT '',
    suggestion_key TEXT NOT NULL DEFAULT '',
    run_id TEXT NOT NULL DEFAULT '',
    provider TEXT NOT NULL DEFAULT '',
    model TEXT NOT NULL DEFAULT '',
    model_verification TEXT NOT NULL DEFAULT '',
    effort TEXT NOT NULL DEFAULT '',
    timeout_s INTEGER NOT NULL DEFAULT 0,
    min_closed_trades INTEGER NOT NULL DEFAULT 0,
    max_strategies INTEGER NOT NULL DEFAULT 0,
    bundle_version INTEGER NOT NULL DEFAULT 0,
    bundle_sha256 TEXT NOT NULL DEFAULT '',
    snapshot_sha256 TEXT NOT NULL DEFAULT '',
    config_sha256 TEXT NOT NULL DEFAULT '',
    roster_sha256 TEXT NOT NULL DEFAULT '',
    evidence_cutoff TEXT NOT NULL DEFAULT '',
    spec_sha256 TEXT NOT NULL DEFAULT '',
    payload_json TEXT NOT NULL DEFAULT '',
    error TEXT NOT NULL DEFAULT '',
    usage_json TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    bundle_json TEXT NOT NULL DEFAULT ''
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_strategy_improvement_accepted ON strategy_improvement_events(request_id) WHERE event_kind = 'accepted';
CREATE UNIQUE INDEX IF NOT EXISTS idx_strategy_improvement_outcome ON strategy_improvement_events(partition, request_id) WHERE event_kind IN ('ok', 'invalid', 'failed');
CREATE UNIQUE INDEX IF NOT EXISTS idx_strategy_improvement_requested ON strategy_improvement_events(partition, request_id, attempt) WHERE event_kind = 'tuning_requested';
CREATE UNIQUE INDEX IF NOT EXISTS idx_strategy_improvement_started ON strategy_improvement_events(partition, request_id, attempt) WHERE event_kind = 'tuning_started';
CREATE UNIQUE INDEX IF NOT EXISTS idx_strategy_improvement_attempt_end ON strategy_improvement_events(partition, request_id, attempt) WHERE event_kind IN ('tuning_failed', 'tuning_interrupted', 'ranked', 'ranking_failed');
CREATE UNIQUE INDEX IF NOT EXISTS idx_strategy_improvement_suggestion ON strategy_improvement_events(partition, request_id, attempt, strategy_id, suggestion_key) WHERE event_kind = 'suggestion';
CREATE UNIQUE INDEX IF NOT EXISTS idx_strategy_improvement_rejected ON strategy_improvement_events(partition, request_id, attempt, strategy_id, suggestion_key) WHERE event_kind = 'rejected';
CREATE INDEX IF NOT EXISTS idx_strategy_improvement_request ON strategy_improvement_events(partition, request_id, rowid);

CREATE TRIGGER IF NOT EXISTS strategy_improvement_events_immutable
BEFORE UPDATE ON strategy_improvement_events
BEGIN SELECT RAISE(ABORT, 'strategy improvement events are immutable'); END;

CREATE TRIGGER IF NOT EXISTS strategy_improvement_events_retained
BEFORE DELETE ON strategy_improvement_events
BEGIN SELECT RAISE(ABORT, 'strategy improvement events are retained'); END;

CREATE TRIGGER IF NOT EXISTS strategy_improvement_events_owned
BEFORE INSERT ON strategy_improvement_events
WHEN NEW.event_kind <> 'accepted' AND NOT EXISTS (SELECT 1 FROM strategy_improvement_events a
    WHERE a.event_kind = 'accepted' AND a.request_id = NEW.request_id AND a.partition = NEW.partition)
BEGIN SELECT RAISE(ABORT, 'strategy improvement event has no accepted request in this partition'); END;
`

var (
	errImprovementUnknownRequest = errors.New("no accepted improvement analysis with this id in the partition")
	errImprovementConflict       = errors.New("improvement analysis transition conflicts with the stored history")
	errImprovementPending        = errors.New("the partition already has an analysis waiting for its provider outcome")
)

func (sdb *StateDB) migrateStrategyImprovementSchema() error {
	if _, err := sdb.db.Exec(strategyImprovementSchemaDDL); err != nil {
		return fmt.Errorf("create strategy improvement tables: %w", err)
	}
	return nil
}

type improvementEvent struct {
	RowID             int64     `json:"row_id"`
	Partition         string    `json:"partition"`
	RequestID         string    `json:"request_id"`
	Kind              string    `json:"event_kind"`
	Attempt           int       `json:"attempt"`
	StrategyID        string    `json:"strategy_id,omitempty"`
	SuggestionKey     string    `json:"suggestion_key,omitempty"`
	RunID             string    `json:"run_id,omitempty"`
	Provider          string    `json:"provider,omitempty"`
	Model             string    `json:"model,omitempty"`
	ModelVerification string    `json:"model_verification,omitempty"`
	Effort            string    `json:"effort,omitempty"`
	TimeoutS          int       `json:"timeout_s,omitempty"`
	MinClosedTrades   int       `json:"min_closed_trades,omitempty"`
	MaxStrategies     int       `json:"max_strategies,omitempty"`
	BundleVersion     int       `json:"bundle_version,omitempty"`
	BundleSHA256      string    `json:"bundle_sha256,omitempty"`
	SnapshotSHA256    string    `json:"snapshot_sha256,omitempty"`
	ConfigSHA256      string    `json:"config_sha256,omitempty"`
	RosterSHA256      string    `json:"roster_sha256,omitempty"`
	EvidenceCutoff    string    `json:"evidence_cutoff,omitempty"`
	SpecSHA256        string    `json:"spec_sha256,omitempty"`
	PayloadJSON       string    `json:"-"`
	Error             string    `json:"error,omitempty"`
	UsageJSON         string    `json:"-"`
	CreatedAt         time.Time `json:"created_at"`
	BundleJSON        string    `json:"-"`
	storedStrategyID  string
}

func (e improvementEvent) sameContent(o improvementEvent) bool {
	e.RowID, o.RowID = 0, 0
	e.CreatedAt, o.CreatedAt = time.Time{}, time.Time{}
	e.BundleJSON, o.BundleJSON = "", ""
	e.storedStrategyID, o.storedStrategyID = "", ""
	return e == o
}

func improvementAttemptEnd(kind string) bool {
	switch kind {
	case improvementTuningFailed, improvementTuningInterrupted, improvementRanked, improvementRankingFailed:
		return true
	}
	return false
}

func improvementOutcome(kind string) bool {
	return kind == improvementOK || kind == improvementInvalid || kind == improvementFailed
}

const improvementEventColumns = `rowid, partition, request_id, event_kind, attempt, strategy_id, suggestion_key, run_id, provider, model,
	model_verification, effort, timeout_s, min_closed_trades, max_strategies, bundle_version, bundle_sha256, snapshot_sha256,
	config_sha256, roster_sha256, evidence_cutoff, spec_sha256, payload_json, error, usage_json, created_at`

func (sdb *StateDB) scanImprovementEvent(row interface{ Scan(...interface{}) error }) (improvementEvent, error) {
	var ev improvementEvent
	var created string
	if err := row.Scan(&ev.RowID, &ev.Partition, &ev.RequestID, &ev.Kind, &ev.Attempt, &ev.storedStrategyID, &ev.SuggestionKey,
		&ev.RunID, &ev.Provider, &ev.Model, &ev.ModelVerification, &ev.Effort, &ev.TimeoutS, &ev.MinClosedTrades,
		&ev.MaxStrategies, &ev.BundleVersion, &ev.BundleSHA256, &ev.SnapshotSHA256, &ev.ConfigSHA256, &ev.RosterSHA256,
		&ev.EvidenceCutoff, &ev.SpecSHA256, &ev.PayloadJSON, &ev.Error, &ev.UsageJSON, &created); err != nil {
		return ev, err
	}
	if ev.storedStrategyID != "" {
		ev.StrategyID = sdb.fromStorageID(ev.storedStrategyID)
	}
	ev.CreatedAt = parseTime(created)
	return ev, nil
}

type improvementQueryer interface {
	Query(string, ...interface{}) (*sql.Rows, error)
	QueryRow(string, ...interface{}) *sql.Row
}

func (sdb *StateDB) requireImprovementTable(q improvementQueryer) error {
	ok, err := sdb.tableExistsTx(q, "strategy_improvement_events")
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("the %s state file has no strategy_improvement_events table", sdb.storageRoleOf())
	}
	return nil
}

func (sdb *StateDB) readImprovementEventsTx(q improvementQueryer, partition, requestID string) ([]improvementEvent, error) {
	rows, err := q.Query(`SELECT `+improvementEventColumns+` FROM strategy_improvement_events
		WHERE partition = ? AND request_id = ? ORDER BY rowid ASC`, partition, requestID)
	if err != nil {
		return nil, fmt.Errorf("query improvement events: %w", err)
	}
	defer rows.Close()
	var out []improvementEvent
	for rows.Next() {
		ev, err := sdb.scanImprovementEvent(rows)
		if err != nil {
			return nil, fmt.Errorf("scan improvement event: %w", err)
		}
		out = append(out, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate improvement events: %w", err)
	}
	return out, nil
}

type improvementAttempt struct {
	Attempt     int                `json:"attempt"`
	Requested   *improvementEvent  `json:"requested,omitempty"`
	Started     *improvementEvent  `json:"started,omitempty"`
	End         *improvementEvent  `json:"end,omitempty"`
	Suggestions []improvementEvent `json:"suggestions,omitempty"`
	Rejections  []improvementEvent `json:"rejections,omitempty"`
}

type improvementRequest struct {
	Accepted improvementEvent      `json:"accepted"`
	Outcome  *improvementEvent     `json:"outcome,omitempty"`
	Attempts []*improvementAttempt `json:"attempts"`
}

func (r *improvementRequest) attempt(n int) *improvementAttempt {
	for _, a := range r.Attempts {
		if a.Attempt == n {
			return a
		}
	}
	return nil
}

func (r *improvementRequest) latest() *improvementAttempt {
	if len(r.Attempts) == 0 {
		return nil
	}
	return r.Attempts[len(r.Attempts)-1]
}

func (r *improvementRequest) maxAttempt() int {
	if a := r.latest(); a != nil {
		return a.Attempt
	}
	return 0
}

func (r *improvementRequest) activeAttempt() *improvementAttempt {
	if a := r.latest(); a != nil && a.End == nil {
		return a
	}
	return nil
}

func buildImprovementRequest(events []improvementEvent) (*improvementRequest, error) {
	var req *improvementRequest
	for i := range events {
		ev := events[i]
		if ev.Kind == improvementAccepted {
			req = &improvementRequest{Accepted: ev}
		}
	}
	if req == nil {
		return nil, errImprovementUnknownRequest
	}
	byAttempt := map[int]*improvementAttempt{}
	get := func(n int) *improvementAttempt {
		a := byAttempt[n]
		if a == nil {
			a = &improvementAttempt{Attempt: n}
			byAttempt[n] = a
		}
		return a
	}
	for i := range events {
		ev := events[i]
		switch {
		case ev.Kind == improvementAccepted:
		case improvementOutcome(ev.Kind):
			req.Outcome = &ev
		case ev.Kind == improvementTuningRequested:
			get(ev.Attempt).Requested = &ev
		case ev.Kind == improvementTuningStarted:
			get(ev.Attempt).Started = &ev
		case improvementAttemptEnd(ev.Kind):
			get(ev.Attempt).End = &ev
		case ev.Kind == improvementSuggestion:
			a := get(ev.Attempt)
			a.Suggestions = append(a.Suggestions, ev)
		case ev.Kind == improvementRejected:
			a := get(ev.Attempt)
			a.Rejections = append(a.Rejections, ev)
		}
	}
	nums := make([]int, 0, len(byAttempt))
	for n := range byAttempt {
		nums = append(nums, n)
	}
	sort.Ints(nums)
	for _, n := range nums {
		req.Attempts = append(req.Attempts, byAttempt[n])
	}
	if req.Attempts == nil {
		req.Attempts = []*improvementAttempt{}
	}
	return req, nil
}

func (sdb *StateDB) writableImprovement() error {
	if sdb == nil || sdb.db == nil {
		return fmt.Errorf("state db unavailable")
	}
	if sdb.readOnly {
		return fmt.Errorf("%s state file is open read-only", sdb.storageRoleOf())
	}
	return nil
}

func (sdb *StateDB) insertImprovementRow(tx *sql.Tx, ev *improvementEvent) error {
	stored := ev.storedStrategyID
	if stored == "" && ev.StrategyID != "" {
		sid, err := sdb.toStorageID(ev.StrategyID)
		if err != nil {
			return err
		}
		stored = sid
	}
	created := ev.CreatedAt
	if created.IsZero() {
		created = time.Now().UTC()
	}
	res, err := tx.Exec(`INSERT INTO strategy_improvement_events
		(partition, request_id, event_kind, attempt, strategy_id, suggestion_key, run_id, provider, model, model_verification, effort,
		 timeout_s, min_closed_trades, max_strategies, bundle_version, bundle_sha256, snapshot_sha256, config_sha256, roster_sha256,
		 evidence_cutoff, spec_sha256, payload_json, error, usage_json, created_at, bundle_json)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		ev.Partition, ev.RequestID, ev.Kind, ev.Attempt, stored, ev.SuggestionKey, ev.RunID, ev.Provider, ev.Model,
		ev.ModelVerification, ev.Effort, ev.TimeoutS, ev.MinClosedTrades, ev.MaxStrategies, ev.BundleVersion, ev.BundleSHA256,
		ev.SnapshotSHA256, ev.ConfigSHA256, ev.RosterSHA256, ev.EvidenceCutoff, ev.SpecSHA256, ev.PayloadJSON, ev.Error,
		ev.UsageJSON, formatTime(created), ev.BundleJSON)
	if err != nil {
		return fmt.Errorf("insert improvement %s %s: %w", ev.Kind, ev.RequestID, err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return err
	}
	ev.RowID = id
	ev.CreatedAt = created
	ev.storedStrategyID = stored
	return nil
}

type improvementTxCheck func(tx *sql.Tx) error

func (sdb *StateDB) InsertImprovementAccepted(ev *improvementEvent, check improvementTxCheck) error {
	if err := sdb.writableImprovement(); err != nil {
		return err
	}
	if ev == nil || ev.RequestID == "" || ev.Partition == "" || ev.BundleJSON == "" || ev.BundleSHA256 == "" {
		return fmt.Errorf("an accepted improvement analysis needs a request id, a partition and a frozen bundle")
	}
	ev.Kind = improvementAccepted
	ev.Attempt = 0
	tx, err := sdb.db.Begin()
	if err != nil {
		return fmt.Errorf("begin improvement admission: %w", err)
	}
	defer tx.Rollback()
	if err := sdb.requireImprovementTable(tx); err != nil {
		return err
	}
	if check != nil {
		if err := check(tx); err != nil {
			return err
		}
	}
	if err := sdb.insertImprovementRow(tx, ev); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit improvement admission %s: %w", ev.RequestID, err)
	}
	return nil
}

func improvementTransitionError(req *improvementRequest, ev improvementEvent) (bool, error) {
	conflict := func(format string, args ...interface{}) (bool, error) {
		return false, fmt.Errorf("%w: %s", errImprovementConflict, fmt.Sprintf(format, args...))
	}
	same := func(prev *improvementEvent) (bool, error) {
		if prev.sameContent(ev) {
			return true, nil
		}
		return conflict("analysis %s already has a different %s event for attempt %d", ev.RequestID, prev.Kind, prev.Attempt)
	}
	switch {
	case improvementOutcome(ev.Kind):
		if req.Outcome != nil {
			return same(req.Outcome)
		}
		return false, nil
	case ev.Kind == improvementTuningRequested || ev.Kind == improvementTuningFailed && req.attempt(ev.Attempt) == nil:
		if a := req.attempt(ev.Attempt); a != nil && a.Requested != nil && ev.Kind == improvementTuningRequested {
			return same(a.Requested)
		}
		if req.Outcome == nil || req.Outcome.Kind != improvementOK || req.Outcome.SpecSHA256 == "" {
			return conflict("analysis %s has no validated proposal to research", ev.RequestID)
		}
		if ev.Attempt != req.maxAttempt()+1 {
			return conflict("attempt %d is not the next attempt (latest %d)", ev.Attempt, req.maxAttempt())
		}
		if prev := req.latest(); prev != nil && prev.End == nil {
			return conflict("attempt %d is still active", prev.Attempt)
		}
		return false, nil
	}
	a := req.attempt(ev.Attempt)
	switch ev.Kind {
	case improvementTuningStarted:
		if a == nil || a.Requested == nil {
			return conflict("attempt %d was never requested", ev.Attempt)
		}
		if a.Started != nil {
			return same(a.Started)
		}
		if a.End != nil {
			return conflict("attempt %d already ended with %s", ev.Attempt, a.End.Kind)
		}
		return false, nil
	case improvementTuningFailed, improvementTuningInterrupted, improvementRankingFailed, improvementRanked:
		if a != nil && a.End != nil {
			return same(a.End)
		}
		if a == nil || a.Requested == nil {
			return conflict("attempt %d was never requested", ev.Attempt)
		}
		if ev.Kind == improvementRanked && a.Started == nil {
			return conflict("attempt %d never started", ev.Attempt)
		}
		if ev.Kind == improvementRankingFailed && a.Started == nil {
			return conflict("attempt %d never started", ev.Attempt)
		}
		return false, nil
	case improvementRejected:
		latest := req.latest()
		if a == nil || latest == nil || latest.Attempt != ev.Attempt || a.End == nil || a.End.Kind != improvementRanked {
			return conflict("attempt %d is not the current ranked attempt", ev.Attempt)
		}
		var found bool
		for _, s := range a.Suggestions {
			if s.storedStrategyID == ev.storedStrategyID && s.SuggestionKey == ev.SuggestionKey {
				found = true
			}
		}
		if !found {
			return conflict("attempt %d has no suggestion %s for strategy %s", ev.Attempt, ev.SuggestionKey, ev.StrategyID)
		}
		for i := range a.Rejections {
			r := a.Rejections[i]
			if r.storedStrategyID == ev.storedStrategyID && r.SuggestionKey == ev.SuggestionKey {
				return true, nil
			}
		}
		return false, nil
	}
	return conflict("event kind %q cannot be appended here", ev.Kind)
}

func (sdb *StateDB) AppendImprovementEvent(ev *improvementEvent, check improvementTxCheck) (bool, error) {
	if err := sdb.writableImprovement(); err != nil {
		return false, err
	}
	if ev == nil || ev.Kind == improvementAccepted || ev.Kind == improvementSuggestion {
		return false, fmt.Errorf("use the admission or ranking writer for this event")
	}
	tx, err := sdb.db.Begin()
	if err != nil {
		return false, fmt.Errorf("begin improvement transition: %w", err)
	}
	defer tx.Rollback()
	if err := sdb.requireImprovementTable(tx); err != nil {
		return false, err
	}
	events, err := sdb.readImprovementEventsTx(tx, ev.Partition, ev.RequestID)
	if err != nil {
		return false, err
	}
	req, err := buildImprovementRequest(events)
	if err != nil {
		return false, fmt.Errorf("%w: %s", err, ev.RequestID)
	}
	if ev.Kind == improvementRejected {
		if a := req.attempt(ev.Attempt); a != nil {
			for _, s := range a.Suggestions {
				if s.StrategyID == ev.StrategyID && s.SuggestionKey == ev.SuggestionKey {
					ev.storedStrategyID = s.storedStrategyID
				}
			}
		}
	}
	dup, err := improvementTransitionError(req, *ev)
	if err != nil || dup {
		return false, err
	}
	if check != nil {
		if err := check(tx); err != nil {
			return false, err
		}
	}
	if err := sdb.insertImprovementRow(tx, ev); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit improvement %s %s: %w", ev.Kind, ev.RequestID, err)
	}
	return true, nil
}

func (sdb *StateDB) AppendImprovementRanking(ranked *improvementEvent, suggestions []improvementEvent) (bool, error) {
	if err := sdb.writableImprovement(); err != nil {
		return false, err
	}
	ranked.Kind = improvementRanked
	tx, err := sdb.db.Begin()
	if err != nil {
		return false, fmt.Errorf("begin improvement ranking: %w", err)
	}
	defer tx.Rollback()
	if err := sdb.requireImprovementTable(tx); err != nil {
		return false, err
	}
	events, err := sdb.readImprovementEventsTx(tx, ranked.Partition, ranked.RequestID)
	if err != nil {
		return false, err
	}
	req, err := buildImprovementRequest(events)
	if err != nil {
		return false, fmt.Errorf("%w: %s", err, ranked.RequestID)
	}
	dup, err := improvementTransitionError(req, *ranked)
	if err != nil || dup {
		return false, err
	}
	if err := sdb.insertImprovementRow(tx, ranked); err != nil {
		return false, err
	}
	for i := range suggestions {
		s := suggestions[i]
		s.Kind = improvementSuggestion
		s.Partition, s.RequestID, s.Attempt, s.RunID = ranked.Partition, ranked.RequestID, ranked.Attempt, ranked.RunID
		s.CreatedAt = ranked.CreatedAt
		if err := sdb.insertImprovementRow(tx, &s); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit improvement ranking %s: %w", ranked.RequestID, err)
	}
	return true, nil
}

func (sdb *StateDB) ReadImprovementRequest(partition, requestID string) (*improvementRequest, error) {
	if sdb == nil || sdb.db == nil {
		return nil, fmt.Errorf("state db unavailable")
	}
	tx, err := sdb.db.Begin()
	if err != nil {
		return nil, fmt.Errorf("begin improvement read: %w", err)
	}
	defer tx.Rollback()
	if err := sdb.requireImprovementTable(tx); err != nil {
		return nil, err
	}
	events, err := sdb.readImprovementEventsTx(tx, partition, requestID)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return buildImprovementRequest(events)
}

func (sdb *StateDB) ReadImprovementBundle(partition, requestID string) (string, error) {
	if sdb == nil || sdb.db == nil {
		return "", fmt.Errorf("state db unavailable")
	}
	var bundle string
	err := sdb.db.QueryRow(`SELECT bundle_json FROM strategy_improvement_events WHERE partition = ? AND request_id = ? AND event_kind = 'accepted'`,
		partition, requestID).Scan(&bundle)
	if errors.Is(err, sql.ErrNoRows) {
		return "", errImprovementUnknownRequest
	}
	return bundle, err
}

func (sdb *StateDB) readImprovementRequestIDs(where string, args ...interface{}) ([]string, []string, error) {
	if sdb == nil || sdb.db == nil {
		return nil, nil, fmt.Errorf("state db unavailable")
	}
	if err := sdb.requireImprovementTable(sdb.db); err != nil {
		return nil, nil, err
	}
	rows, err := sdb.db.Query(`SELECT partition, request_id FROM strategy_improvement_events WHERE event_kind = 'accepted'`+where, args...)
	if err != nil {
		return nil, nil, fmt.Errorf("query improvement requests: %w", err)
	}
	defer rows.Close()
	var parts, ids []string
	for rows.Next() {
		var p, id string
		if err := rows.Scan(&p, &id); err != nil {
			return nil, nil, err
		}
		parts = append(parts, p)
		ids = append(ids, id)
	}
	return parts, ids, rows.Err()
}

func (sdb *StateDB) ReadImprovementHistory(partition string, limit int) ([]*improvementRequest, error) {
	_, ids, err := sdb.readImprovementRequestIDs(` AND partition = ? ORDER BY rowid DESC LIMIT ?`, partition, limit)
	if err != nil {
		return nil, err
	}
	out := make([]*improvementRequest, 0, len(ids))
	for _, id := range ids {
		req, err := sdb.ReadImprovementRequest(partition, id)
		if err != nil {
			return nil, err
		}
		out = append(out, req)
	}
	return out, nil
}

func (sdb *StateDB) ReadAllImprovementRequests() ([]*improvementRequest, error) {
	parts, ids, err := sdb.readImprovementRequestIDs(` ORDER BY rowid ASC`)
	if err != nil {
		return nil, err
	}
	out := make([]*improvementRequest, 0, len(ids))
	for i := range ids {
		req, err := sdb.ReadImprovementRequest(parts[i], ids[i])
		if err != nil {
			return nil, err
		}
		out = append(out, req)
	}
	return out, nil
}

func (st *StateStore) improvementFile(p RiskPartition) (*StateDB, error) {
	if st == nil {
		return nil, fmt.Errorf("state store unavailable")
	}
	if p == unassignedPartition {
		return nil, fmt.Errorf("partition %s has no owning state file", p)
	}
	role := st.layout.roleForPartition(p)
	if !partitionInList(p, st.layout.partitionsForRole(role)) {
		return nil, fmt.Errorf("partition %s is not owned by any state file", p)
	}
	db := st.file(role)
	if db == nil {
		return nil, fmt.Errorf("state file for partition %s unavailable", p)
	}
	return db, nil
}

type improvementWrongFileRow struct {
	Role      string `json:"role"`
	RowID     int64  `json:"rowid"`
	RequestID string `json:"request_id"`
	Partition string `json:"partition"`
}

func inspectImprovementEventRows(db *StateDB, owned []RiskPartition) (int64, []improvementWrongFileRow, error) {
	present, err := tableExists(db, "strategy_improvement_events")
	if err != nil || !present {
		return 0, nil, err
	}
	rows, err := db.db.Query(`SELECT rowid, request_id, partition FROM strategy_improvement_events ORDER BY rowid`)
	if err != nil {
		return 0, nil, err
	}
	defer rows.Close()
	var total int64
	var wrong []improvementWrongFileRow
	for rows.Next() {
		var r improvementWrongFileRow
		if err := rows.Scan(&r.RowID, &r.RequestID, &r.Partition); err != nil {
			return 0, nil, err
		}
		total++
		p, perr := parseRiskPartition(r.Partition)
		if perr != nil || p == unassignedPartition || !partitionInList(p, owned) {
			r.Role = string(db.storageRoleOf())
			wrong = append(wrong, r)
		}
	}
	return total, wrong, rows.Err()
}

func formatImprovementWrongRows(rows []improvementWrongFileRow) string {
	parts := make([]string, 0, len(rows))
	for _, r := range rows {
		parts = append(parts, fmt.Sprintf("rowid %d request %s partition %q", r.RowID, r.RequestID, r.Partition))
	}
	return strings.Join(parts, "; ")
}

type improvementInspection struct {
	Rows      int64                     `json:"rows"`
	WrongFile []improvementWrongFileRow `json:"wrong_file_rows,omitempty"`
	Error     string                    `json:"error,omitempty"`
}

func (ie *improvementInspection) errorSuffix() string {
	if ie.Error == "" {
		return ""
	}
	return " (unavailable: " + ie.Error + ")"
}

func addImprovementInspection(si *storageInspection, cfg *Config, open func(string) (*StateDB, error)) {
	if si == nil || cfg == nil {
		return
	}
	layout, err := resolveStorageLayout(cfg)
	if err != nil {
		return
	}
	for i := range si.Files {
		fi := &si.Files[i]
		if !fi.Present {
			continue
		}
		db, err := open(fi.Canonical)
		if err != nil {
			fi.ImprovementEvents = &improvementInspection{Error: err.Error()}
			continue
		}
		total, wrong, err := inspectImprovementEventRows(db, layout.partitionsForRole(fi.Role))
		db.Close()
		res := &improvementInspection{Rows: total, WrongFile: wrong}
		if err != nil {
			res.Error = err.Error()
		}
		fi.ImprovementEvents = res
		if len(wrong) > 0 {
			si.Rejections = append(si.Rejections, fmt.Sprintf("%s state file holds strategy improvement rows for a partition it does not own: %s",
				fi.Role, formatImprovementWrongRows(wrong)))
		}
	}
}
