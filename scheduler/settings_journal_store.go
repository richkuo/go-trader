package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const settingsJournalSchemaVersion = "1"

const (
	settingsJournalInitTimeout   = 2 * time.Second
	settingsJournalAppendTimeout = 2 * time.Second
	settingsJournalReadTimeout   = 2 * time.Second
	settingsJournalFirstCycleMax = time.Second
	settingsJournalBusyMillis    = 250
	settingsJournalMaxReadRows   = 500
	settingsJournalPointWindow   = 1024
)

type settingsJournalTableSpec struct {
	name    string
	ddl     string
	key     []string
	columns []string
}

var settingsJournalTables = []settingsJournalTableSpec{
	{
		name: "settings_journal_meta",
		ddl: `CREATE TABLE IF NOT EXISTS settings_journal_meta (
    key TEXT PRIMARY KEY,
    value TEXT NOT NULL,
    created_at TEXT NOT NULL
)`,
		key:     []string{"key"},
		columns: []string{"key", "value", "created_at"},
	},
	{
		name: "settings_journal_owners",
		ddl: `CREATE TABLE IF NOT EXISTS settings_journal_owners (
    owner_key TEXT PRIMARY KEY,
    file_id TEXT NOT NULL,
    partition TEXT NOT NULL,
    storage_strategy_id TEXT NOT NULL,
    incarnation INTEGER NOT NULL,
    platform TEXT NOT NULL,
    strategy_type TEXT NOT NULL,
    created_at TEXT NOT NULL,
    created_run TEXT NOT NULL,
    binding_reason TEXT NOT NULL,
    record_digest TEXT NOT NULL,
    UNIQUE(file_id, storage_strategy_id, incarnation)
)`,
		key:     []string{"owner_key"},
		columns: []string{"owner_key", "file_id", "partition", "storage_strategy_id", "incarnation", "platform", "strategy_type", "created_at", "created_run", "binding_reason", "record_digest"},
	},
	{
		name: "settings_journal_owner_events",
		ddl: `CREATE TABLE IF NOT EXISTS settings_journal_owner_events (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    owner_key TEXT NOT NULL,
    event TEXT NOT NULL,
    reason TEXT NOT NULL,
    at TEXT NOT NULL,
    run_id TEXT NOT NULL,
    record_digest TEXT NOT NULL,
    UNIQUE(owner_key, event)
)`,
		key:     []string{"owner_key", "event"},
		columns: []string{"owner_key", "event", "reason", "at", "run_id", "record_digest"},
	},
	{
		name: "settings_journal_revisions",
		ddl: `CREATE TABLE IF NOT EXISTS settings_journal_revisions (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    owner_key TEXT NOT NULL,
    revision_seq INTEGER NOT NULL,
    run_id TEXT NOT NULL,
    generation INTEGER NOT NULL,
    adopted_at TEXT NOT NULL,
    cause TEXT NOT NULL,
    projection_version INTEGER NOT NULL,
    source_commit TEXT NOT NULL,
    projection_digest TEXT NOT NULL,
    projection_json TEXT NOT NULL,
    record_digest TEXT NOT NULL,
    UNIQUE(owner_key, revision_seq)
)`,
		key:     []string{"owner_key", "revision_seq"},
		columns: []string{"owner_key", "revision_seq", "run_id", "generation", "adopted_at", "cause", "projection_version", "source_commit", "projection_digest", "projection_json", "record_digest"},
	},
	{
		name: "settings_journal_boundaries",
		ddl: `CREATE TABLE IF NOT EXISTS settings_journal_boundaries (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    owner_key TEXT NOT NULL,
    run_id TEXT NOT NULL,
    boundary_seq INTEGER NOT NULL,
    generation INTEGER NOT NULL,
    cycle INTEGER NOT NULL,
    boundary_at TEXT NOT NULL,
    revision_seq INTEGER NOT NULL,
    projection_digest TEXT NOT NULL,
    source_commit TEXT NOT NULL,
    segment_start_seq INTEGER NOT NULL,
    extends_previous INTEGER NOT NULL,
    book_cash REAL NOT NULL,
    save_receipt TEXT NOT NULL,
    cash_anchor TEXT NOT NULL,
    record_digest TEXT NOT NULL,
    UNIQUE(owner_key, run_id, boundary_seq)
)`,
		key:     []string{"owner_key", "run_id", "boundary_seq"},
		columns: []string{"owner_key", "run_id", "boundary_seq", "generation", "cycle", "boundary_at", "revision_seq", "projection_digest", "source_commit", "segment_start_seq", "extends_previous", "book_cash", "save_receipt", "cash_anchor", "record_digest"},
	},
	{
		name: "settings_journal_gaps",
		ddl: `CREATE TABLE IF NOT EXISTS settings_journal_gaps (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    owner_key TEXT NOT NULL,
    run_id TEXT NOT NULL,
    gap_seq INTEGER NOT NULL,
    at TEXT NOT NULL,
    reason TEXT NOT NULL,
    last_boundary_seq INTEGER NOT NULL,
    detail TEXT NOT NULL,
    record_digest TEXT NOT NULL,
    UNIQUE(owner_key, run_id, gap_seq)
)`,
		key:     []string{"owner_key", "run_id", "gap_seq"},
		columns: []string{"owner_key", "run_id", "gap_seq", "at", "reason", "last_boundary_seq", "detail", "record_digest"},
	},
	{
		name: "settings_journal_cash_events",
		ddl: `CREATE TABLE IF NOT EXISTS settings_journal_cash_events (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    owner_key TEXT NOT NULL,
    run_id TEXT NOT NULL,
    event_seq INTEGER NOT NULL,
    at TEXT NOT NULL,
    reason TEXT NOT NULL,
    before_cash REAL,
    after_cash REAL NOT NULL,
    bound_boundary_seq INTEGER NOT NULL,
    proven INTEGER NOT NULL,
    unproven_reason TEXT NOT NULL,
    record_digest TEXT NOT NULL,
    UNIQUE(owner_key, run_id, event_seq)
)`,
		key:     []string{"owner_key", "run_id", "event_seq"},
		columns: []string{"owner_key", "run_id", "event_seq", "at", "reason", "before_cash", "after_cash", "bound_boundary_seq", "proven", "unproven_reason", "record_digest"},
	},
}

var settingsJournalControlTables = []settingsJournalTableSpec{
	{
		name: "settings_journal_control_spans",
		ddl: `CREATE TABLE IF NOT EXISTS settings_journal_control_spans (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    owner_key TEXT NOT NULL,
    run_id TEXT NOT NULL,
    boundary_seq INTEGER NOT NULL,
    span_seq INTEGER NOT NULL,
    partition TEXT NOT NULL,
    generation INTEGER NOT NULL,
    revision_seq INTEGER NOT NULL,
    projection_digest TEXT NOT NULL,
    from_cycle INTEGER NOT NULL,
    to_cycle INTEGER NOT NULL,
    covered_from TEXT NOT NULL,
    covered_to TEXT NOT NULL,
    run_start INTEGER NOT NULL,
    passes INTEGER NOT NULL,
    status TEXT NOT NULL,
    breaks TEXT NOT NULL,
    controls TEXT NOT NULL,
    boundary_digest TEXT NOT NULL,
    previous_span_seq INTEGER NOT NULL,
    previous_boundary_seq INTEGER NOT NULL,
    previous_boundary_digest TEXT NOT NULL,
    record_digest TEXT NOT NULL,
    UNIQUE(owner_key, run_id, boundary_seq)
)`,
		key: []string{"owner_key", "run_id", "boundary_seq"},
		columns: []string{"owner_key", "run_id", "boundary_seq", "span_seq", "partition", "generation", "revision_seq",
			"projection_digest", "from_cycle", "to_cycle", "covered_from", "covered_to", "run_start", "passes", "status",
			"breaks", "controls", "boundary_digest", "previous_span_seq", "previous_boundary_seq", "previous_boundary_digest",
			"record_digest"},
	},
}

func settingsJournalAllTables() []settingsJournalTableSpec {
	out := make([]settingsJournalTableSpec, 0, len(settingsJournalTables)+len(settingsJournalControlTables)+len(settingsJournalEngineTables)+len(settingsJournalPruneTables)+len(settingsJournalTrimTables))
	out = append(out, settingsJournalTables...)
	out = append(out, settingsJournalControlTables...)
	out = append(out, settingsJournalEngineTables...)
	out = append(out, settingsJournalPruneTables...)
	return append(out, settingsJournalTrimTables...)
}

func settingsJournalGuardDDL(t settingsJournalTableSpec) []string {
	conds := make([]string, len(t.key))
	for i, k := range t.key {
		conds[i] = fmt.Sprintf("%s = NEW.%s", k, k)
	}
	deletable := ""
	if sjContainsString(settingsJournalPrunableTables, t.name) {
		deletable = "WHEN NOT EXISTS (SELECT 1 FROM settings_journal_prunes p WHERE p.owner_key = OLD.owner_key AND p.run_id = OLD.run_id AND OLD.boundary_seq BETWEEN p.first_boundary_seq AND p.last_boundary_seq) " +
			"AND NOT EXISTS (SELECT 1 FROM settings_journal_trims t WHERE t.owner_key = OLD.owner_key AND t.run_id = OLD.run_id AND t.last_boundary_seq >= OLD.boundary_seq AND t.first_boundary_seq <= OLD.boundary_seq) "
	}
	return []string{
		fmt.Sprintf(`CREATE TRIGGER %s_no_update BEFORE UPDATE ON %s BEGIN SELECT RAISE(ABORT, 'settings journal rows are append-only'); END`, t.name, t.name),
		fmt.Sprintf(`CREATE TRIGGER %s_no_delete BEFORE DELETE ON %s %sBEGIN SELECT RAISE(ABORT, 'settings journal rows are append-only'); END`, t.name, t.name, deletable),
		fmt.Sprintf(`CREATE TRIGGER %s_no_replace BEFORE INSERT ON %s WHEN EXISTS (SELECT 1 FROM %s WHERE %s) BEGIN SELECT RAISE(ABORT, 'settings journal rows are append-only'); END`, t.name, t.name, t.name, strings.Join(conds, " AND ")),
	}
}

func ensureSettingsJournalGuards(ctx context.Context, tx *sql.Tx, t settingsJournalTableSpec) error {
	names := settingsJournalTriggerNamesFor([]settingsJournalTableSpec{t})
	for i, want := range settingsJournalGuardDDL(t) {
		var have string
		err := tx.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type = 'trigger' AND name = ?`, names[i]).Scan(&have)
		if err == nil && have == want {
			continue
		}
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		if err == nil {
			if _, err := tx.ExecContext(ctx, "DROP TRIGGER "+names[i]); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, want); err != nil {
			return err
		}
	}
	return nil
}

func settingsJournalTriggerNames() []string {
	return settingsJournalTriggerNamesFor(settingsJournalTables)
}

func settingsJournalControlTriggerNames() []string {
	return settingsJournalTriggerNamesFor(settingsJournalControlTables)
}

func settingsJournalEngineTriggerNames() []string {
	return settingsJournalTriggerNamesFor(settingsJournalEngineTables)
}

func settingsJournalTriggerNamesFor(tables []settingsJournalTableSpec) []string {
	var out []string
	for _, t := range tables {
		out = append(out, t.name+"_no_update", t.name+"_no_delete", t.name+"_no_replace")
	}
	return out
}

var settingsJournalFault = func(point string, role storageRole) error { return nil }

type settingsJournalFile struct {
	role      storageRole
	statePath string
	path      string
	specs     []settingsJournalFileSpec
	prep      settingsJournalStatePrep
	stamper   *stateCommitStamper
	pins      *sql.DB
	open      atomic.Pointer[settingsJournalOpenState]
	blocked   atomic.Pointer[settingsJournalUnavailable]
	relation  atomic.Pointer[settingsJournalPairResult]
	lost      atomic.Bool

	writeMu        sync.Mutex
	lock           *stateDBLock
	db             *sql.DB
	writer         *sql.DB
	stamp          ledgerFileStamp
	newest         settingsJournalPoint
	pending        settingsJournalPoint
	fileID         string
	phase          string
	nextCheckpoint time.Time

	prepare   func() error
	reported  string
	stopped   bool
	attempted bool
	nextOpen  time.Time
	roster    map[string]bool
}

type settingsJournalRow struct {
	table  string
	values map[string]interface{}
}

func settingsJournalRecordDigest(table string, values map[string]interface{}) string {
	keys := make([]string, 0, len(values))
	for k := range values {
		if k == "record_digest" {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	h := sha256.New()
	fmt.Fprintf(h, "go-trader/settings-journal/v%s/%s\n", settingsJournalSchemaVersion, table)
	for _, k := range keys {
		raw, _ := json.Marshal(values[k])
		fmt.Fprintf(h, "%s=%s\n", k, raw)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func newSettingsJournalRow(table string, values map[string]interface{}) settingsJournalRow {
	values["record_digest"] = settingsJournalRecordDigest(table, values)
	return settingsJournalRow{table: table, values: values}
}

func settingsJournalTable(name string) (settingsJournalTableSpec, bool) {
	for _, t := range settingsJournalAllTables() {
		if t.name == name {
			return t, true
		}
	}
	return settingsJournalTableSpec{}, false
}

func randomSettingsJournalID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("t%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

func newSettingsJournalFile(st *StateStore, role storageRole) *settingsJournalFile {
	jf := &settingsJournalFile{role: role, stopped: true}
	sdb := st.file(role)
	if sdb == nil {
		jf.setUnavailable(journalUnavailable(journalReasonUnavailable, "state file unavailable"))
		return jf
	}
	if sdb.readOnly {
		jf.setUnavailable(journalUnavailable(journalReasonUnavailable, "state file is open read-only"))
		return jf
	}
	jf.specs = st.JournalLayout()
	for _, spec := range jf.specs {
		if spec.Role == role {
			jf.path, jf.statePath = spec.Path, spec.StatePath
		}
	}
	if jf.path == "" {
		jf.setUnavailable(journalUnavailable(journalReasonUnavailable, "in-memory state file"))
		return jf
	}
	jf.stamper = newStateCommitStamper(role)
	st.stampers[role] = jf.stamper
	pins, err := openSettingsJournalReaders(jf.statePath, 3)
	if err != nil {
		jf.setUnavailable(journalUnavailable(journalReasonUnavailable, "open the state reader: %v", err))
		return jf
	}
	jf.pins = pins
	jf.prepare = func() (err error) {
		if err := settingsJournalFault("init", role); err != nil {
			return journalUnavailable(journalReasonUnavailable, "initialization failed: %v", err)
		}
		if jf.prep, err = prepareSettingsJournalState(sdb, pins, jf.specs, role); err != nil {
			jf.prep = settingsJournalStatePrep{}
			if _, ok := journalUnavailableCode(err); !ok && sqlitePrimaryCode(err) == 0 && !errors.Is(err, context.DeadlineExceeded) {
				return journalUnavailable(journalReasonUnavailable, "initialization failed: %v", err)
			}
			return classifySettingsJournalError(err)
		}
		return nil
	}
	if err := jf.prepare(); err != nil {
		jf.setUnavailable(err)
		jf.stopped = !settingsJournalRetryable(err)
		jf.nextOpen = time.Now().Add(settingsJournalCapacity.retry)
		return jf
	}
	jf.stopped = false
	return jf
}

func discardSettingsJournalWriter(conn *sql.Conn) {
	conn.Raw(func(interface{}) error { return driver.ErrBadConn })
	conn.Close()
}

func ensureSettingsJournalSchema(ctx context.Context, tx *sql.Tx) error {
	for _, t := range settingsJournalAllTables() {
		if _, err := tx.ExecContext(ctx, t.ddl); err != nil {
			return fmt.Errorf("create %s: %w", t.name, err)
		}
		if err := ensureSettingsJournalGuards(ctx, tx, t); err != nil {
			return fmt.Errorf("guard %s: %w", t.name, err)
		}
	}
	return validateSettingsJournalSchemaAll(ctx, tx)
}

func validateSettingsJournalSchemaAll(ctx context.Context, q settingsJournalQueryer) error {
	if err := validateSettingsJournalEarlierSchema(ctx, q); err != nil {
		return err
	}
	return validateSettingsJournalTrimSchemaTx(ctx, q)
}

func validateSettingsJournalEarlierSchema(ctx context.Context, q settingsJournalQueryer) error {
	for _, check := range []func(context.Context, settingsJournalQueryer) error{validateSettingsJournalSchemaTx, validateSettingsJournalControlSchemaTx, validateSettingsJournalEngineSchemaTx, validateSettingsJournalPruneSchemaTx} {
		if err := check(ctx, q); err != nil {
			return err
		}
	}
	return nil
}

type settingsJournalQueryer interface {
	QueryContext(ctx context.Context, query string, args ...interface{}) (*sql.Rows, error)
}

func validateSettingsJournalSchemaTx(ctx context.Context, q settingsJournalQueryer) error {
	return validateSettingsJournalTablesTx(ctx, q, settingsJournalTables, settingsJournalTriggerNames())
}

func validateSettingsJournalControlSchemaTx(ctx context.Context, q settingsJournalQueryer) error {
	return validateSettingsJournalTablesTx(ctx, q, settingsJournalControlTables, settingsJournalControlTriggerNames())
}

func validateSettingsJournalEngineSchemaTx(ctx context.Context, q settingsJournalQueryer) error {
	return validateSettingsJournalTablesTx(ctx, q, settingsJournalEngineTables, settingsJournalEngineTriggerNames())
}

func validateSettingsJournalTablesTx(ctx context.Context, q settingsJournalQueryer, tables []settingsJournalTableSpec, triggers []string) error {
	for _, t := range tables {
		rows, err := q.QueryContext(ctx, fmt.Sprintf("PRAGMA table_info(%s)", t.name))
		if err != nil {
			return fmt.Errorf("inspect %s: %w", t.name, err)
		}
		have := map[string]bool{}
		for rows.Next() {
			var cid, notnull, pk int
			var name, typ string
			var dflt sql.NullString
			if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
				rows.Close()
				return fmt.Errorf("inspect %s: %w", t.name, err)
			}
			have[name] = true
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return fmt.Errorf("inspect %s: %w", t.name, err)
		}
		for _, c := range t.columns {
			if !have[c] {
				return journalUnavailable(journalReasonDamaged, "journal table %s is incomplete: column %s is missing", t.name, c)
			}
		}
	}
	rows, err := q.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'trigger' AND name LIKE 'settings_journal_%'`)
	if err != nil {
		return fmt.Errorf("inspect guards: %w", err)
	}
	have := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return err
		}
		have[name] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("inspect guards: %w", err)
	}
	for _, name := range triggers {
		if !have[name] {
			return journalUnavailable(journalReasonDamaged, "journal guard %s is missing", name)
		}
	}
	return nil
}

var errSettingsJournalConflict = errors.New("a journal row with the same key holds different contents")

func (jf *settingsJournalFile) append(rows []settingsJournalRow) error {
	if !jf.isAvailable() {
		return fmt.Errorf("journal unavailable: %s", jf.unavailableReason())
	}
	if len(rows) == 0 {
		return nil
	}
	if err := settingsJournalFault("append", jf.role); err != nil {
		return err
	}
	if n := settingsJournalRowsBytes(rows); n > settingsJournalCapacity.batchBytes {
		return journalUnavailable(journalReasonBatchLimit, "one journal write holds %d bytes, the limit is %d", n, settingsJournalCapacity.batchBytes)
	}
	return jf.write(context.Background(), settingsJournalAppendTimeout, settingsJournalRowsCritical(rows), settingsJournalRowsDigest(rows, ""), int64(len(rows)), func(w settingsJournalWriteTx) error {
		if err := settingsJournalFault("append_tx", jf.role); err != nil {
			return err
		}
		for _, r := range rows {
			if err := insertSettingsJournalRow(w.ctx, w.tx, jf.role, r); err != nil {
				return err
			}
		}
		return nil
	})
}

func (jf *settingsJournalFile) appendPoint(note string) error {
	if !jf.isAvailable() {
		return fmt.Errorf("journal unavailable: %s", jf.unavailableReason())
	}
	return jf.write(context.Background(), settingsJournalAppendTimeout, true, settingsJournalRowsDigest(nil, note), 0, func(settingsJournalWriteTx) error { return nil })
}

func settingsJournalRowsDigest(rows []settingsJournalRow, note string) string {
	h := sha256.New()
	fmt.Fprintf(h, "go-trader/settings-journal/rows/v1\n%s\n", note)
	for _, r := range rows {
		fmt.Fprintf(h, "%s=%v\n", r.table, r.values["record_digest"])
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (jf *settingsJournalFile) addPoint(ctx context.Context, tx *sql.Tx, rows int64, digest string, commit *stateCommitRef) error {
	prev, err := newestSettingsJournalPoint(ctx, tx)
	if err != nil {
		return err
	}
	p := settingsJournalPoint{JournalID: jf.prep.JournalID, Seq: 1, Rows: rows, RowsDigest: digest, At: formatTime(time.Now().UTC())}
	if prev != nil {
		p.Seq, p.Prev = prev.Seq+1, prev.Head
		p.CommitSeq, p.CommitRun, p.CommitID = prev.CommitSeq, prev.CommitRun, prev.CommitID
	}
	if commit != nil {
		p.CommitSeq, p.CommitRun, p.CommitID = commit.Seq, commit.RunID, commit.ID
	}
	p.Head = p.digest()
	if _, err := tx.ExecContext(ctx, `INSERT INTO journal_points (append_seq, previous_head, rows, rows_digest, commit_seq, commit_run_id, commit_id, at, head) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		p.Seq, p.Prev, p.Rows, p.RowsDigest, p.CommitSeq, p.CommitRun, p.CommitID, p.At, p.Head); err != nil {
		return fmt.Errorf("write journal point %d: %w", p.Seq, err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM journal_points WHERE append_seq <= ? AND append_seq < ?`, p.Seq-settingsJournalPointWindow, jf.stamper.written.Load()); err != nil {
		return fmt.Errorf("trim journal points: %w", err)
	}
	jf.pending = p
	return nil
}

func insertSettingsJournalRow(ctx context.Context, tx *sql.Tx, role storageRole, r settingsJournalRow) error {
	spec, ok := settingsJournalTable(r.table)
	if !ok {
		return fmt.Errorf("unknown journal table %q", r.table)
	}
	conds := make([]string, len(spec.key))
	keyArgs := make([]interface{}, len(spec.key))
	for i, k := range spec.key {
		conds[i] = k + " = ?"
		keyArgs[i] = r.values[k]
	}
	var existing string
	err := tx.QueryRowContext(ctx, fmt.Sprintf("SELECT record_digest FROM %s WHERE %s", spec.name, strings.Join(conds, " AND ")), keyArgs...).Scan(&existing)
	if err == nil {
		if existing == r.values["record_digest"] {
			return nil
		}
		return fmt.Errorf("%s: %w", spec.name, errSettingsJournalConflict)
	}
	if err != sql.ErrNoRows {
		return fmt.Errorf("probe %s: %w", spec.name, err)
	}
	if err := settingsJournalFault("append_row:"+spec.name, role); err != nil {
		return err
	}
	marks := make([]string, len(spec.columns))
	args := make([]interface{}, len(spec.columns))
	for i, c := range spec.columns {
		marks[i] = "?"
		args[i] = r.values[c]
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s)", spec.name, strings.Join(spec.columns, ", "), strings.Join(marks, ", ")), args...); err != nil {
		return fmt.Errorf("insert %s: %w", spec.name, err)
	}
	return nil
}

func (jf *settingsJournalFile) reader() *sql.DB { return jf.current().db }

type settingsJournalOwnerRow struct {
	OwnerKey    string
	Partition   string
	StorageID   string
	Incarnation int64
	Platform    string
	Type        string
	Retired     bool
	RetireNote  string
}

func (jf *settingsJournalFile) readCtx() (context.Context, context.CancelFunc, error) {
	return jf.readCtxWithin(context.Background(), settingsJournalReadTimeout)
}

func settingsJournalReadError(ctx context.Context, err error) error {
	if cause := ctx.Err(); err != nil && cause != nil && !errors.Is(err, cause) {
		return fmt.Errorf("%w (%w)", cause, err)
	}
	return err
}

func (jf *settingsJournalFile) readCtxWithin(parent context.Context, limit time.Duration) (context.Context, context.CancelFunc, error) {
	if !jf.isAvailable() {
		return nil, nil, fmt.Errorf("journal unavailable: %s", jf.unavailableReason())
	}
	if err := settingsJournalFault("read", jf.role); err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithTimeout(parent, limit)
	return ctx, cancel, nil
}

func (jf *settingsJournalFile) latestOwner(storageID string) (*settingsJournalOwnerRow, error) {
	ctx, cancel, err := jf.readCtx()
	if err != nil {
		return nil, err
	}
	defer cancel()
	row := jf.reader().QueryRowContext(ctx, `SELECT o.owner_key, o.partition, o.storage_strategy_id, o.incarnation, o.platform, o.strategy_type,
		EXISTS (SELECT 1 FROM settings_journal_owner_events e WHERE e.owner_key = o.owner_key AND e.event = 'retired'),
		COALESCE((SELECT e.reason FROM settings_journal_owner_events e WHERE e.owner_key = o.owner_key AND e.event = 'retired'), '')
		FROM settings_journal_owners o WHERE o.file_id = ? AND o.storage_strategy_id = ? ORDER BY o.incarnation DESC LIMIT 1`, jf.current().fileID, storageID)
	var o settingsJournalOwnerRow
	var retired int
	if err := row.Scan(&o.OwnerKey, &o.Partition, &o.StorageID, &o.Incarnation, &o.Platform, &o.Type, &retired, &o.RetireNote); err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	o.Retired = retired != 0
	return &o, nil
}

func (jf *settingsJournalFile) liveOwners() ([]settingsJournalOwnerRow, error) {
	ctx, cancel, err := jf.readCtx()
	if err != nil {
		return nil, err
	}
	defer cancel()
	rows, err := jf.reader().QueryContext(ctx, `SELECT o.owner_key, o.partition, o.storage_strategy_id, o.incarnation, o.platform, o.strategy_type
		FROM settings_journal_owners o
		WHERE o.file_id = ? AND NOT EXISTS (SELECT 1 FROM settings_journal_owner_events e WHERE e.owner_key = o.owner_key AND e.event = 'retired')
		ORDER BY o.storage_strategy_id, o.incarnation LIMIT ?`, jf.current().fileID, settingsJournalMaxReadRows*20)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []settingsJournalOwnerRow
	for rows.Next() {
		var o settingsJournalOwnerRow
		if err := rows.Scan(&o.OwnerKey, &o.Partition, &o.StorageID, &o.Incarnation, &o.Platform, &o.Type); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

type settingsJournalRevisionHead struct {
	Seq              int64
	ProjectionDigest string
	SourceCommit     string
	AdoptedAt        string
}

func (jf *settingsJournalFile) latestRevision(ownerKey string) (*settingsJournalRevisionHead, error) {
	ctx, cancel, err := jf.readCtx()
	if err != nil {
		return nil, err
	}
	defer cancel()
	var h settingsJournalRevisionHead
	err = jf.reader().QueryRowContext(ctx, `SELECT revision_seq, projection_digest, source_commit, adopted_at FROM settings_journal_revisions WHERE owner_key = ? ORDER BY revision_seq DESC LIMIT 1`, ownerKey).Scan(&h.Seq, &h.ProjectionDigest, &h.SourceCommit, &h.AdoptedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &h, nil
}

type settingsJournalBoundaryRow struct {
	RunID           string  `json:"run_id"`
	BoundarySeq     int64   `json:"boundary_seq"`
	Generation      int64   `json:"generation"`
	Cycle           int64   `json:"cycle"`
	BoundaryAt      string  `json:"boundary_at"`
	RevisionSeq     int64   `json:"revision_seq"`
	SegmentStartSeq int64   `json:"segment_start_seq"`
	Extends         bool    `json:"extends_previous"`
	BookCash        float64 `json:"book_cash"`
	CashAnchor      string  `json:"-"`
	RecordDigest    string  `json:"record_digest"`
}

func scanSettingsJournalBoundaries(rows *sql.Rows) ([]settingsJournalBoundaryRow, error) {
	defer rows.Close()
	var out []settingsJournalBoundaryRow
	for rows.Next() {
		var b settingsJournalBoundaryRow
		var ext int
		if err := rows.Scan(&b.RunID, &b.BoundarySeq, &b.Generation, &b.Cycle, &b.BoundaryAt, &b.RevisionSeq, &b.SegmentStartSeq, &ext, &b.BookCash, &b.CashAnchor, &b.RecordDigest); err != nil {
			return nil, err
		}
		b.Extends = ext == 1
		out = append(out, b)
	}
	return out, rows.Err()
}

const settingsJournalBoundaryColumns = `run_id, boundary_seq, generation, cycle, boundary_at, revision_seq, segment_start_seq, extends_previous, book_cash, cash_anchor, record_digest`

func (jf *settingsJournalFile) lastBoundary(ownerKey string) (*settingsJournalBoundaryRow, error) {
	ctx, cancel, err := jf.readCtx()
	if err != nil {
		return nil, err
	}
	defer cancel()
	rows, err := jf.reader().QueryContext(ctx, `SELECT `+settingsJournalBoundaryColumns+` FROM settings_journal_boundaries WHERE owner_key = ? ORDER BY id DESC LIMIT 1`, ownerKey)
	if err != nil {
		return nil, err
	}
	got, err := scanSettingsJournalBoundaries(rows)
	if err != nil || len(got) == 0 {
		return nil, err
	}
	return &got[0], nil
}

func (jf *settingsJournalFile) boundary(ownerKey, runID string, seq int64) (*settingsJournalBoundaryRow, error) {
	ctx, cancel, err := jf.readCtx()
	if err != nil {
		return nil, err
	}
	defer cancel()
	rows, err := jf.reader().QueryContext(ctx, `SELECT `+settingsJournalBoundaryColumns+` FROM settings_journal_boundaries WHERE owner_key = ? AND run_id = ? AND boundary_seq = ?`, ownerKey, runID, seq)
	if err != nil {
		return nil, err
	}
	got, err := scanSettingsJournalBoundaries(rows)
	if err != nil || len(got) == 0 {
		return nil, err
	}
	return &got[0], nil
}

func (jf *settingsJournalFile) recentBoundaries(ownerKey string, limit int) ([]settingsJournalBoundaryRow, error) {
	if limit <= 0 || limit > settingsJournalMaxReadRows {
		limit = settingsJournalMaxReadRows
	}
	ctx, cancel, err := jf.readCtx()
	if err != nil {
		return nil, err
	}
	defer cancel()
	rows, err := jf.reader().QueryContext(ctx, `SELECT `+settingsJournalBoundaryColumns+` FROM settings_journal_boundaries WHERE owner_key = ? ORDER BY id DESC LIMIT ?`, ownerKey, limit)
	if err != nil {
		return nil, err
	}
	return scanSettingsJournalBoundaries(rows)
}

func (jf *settingsJournalFile) prunedThrough(ownerKey string) (string, error) {
	ctx, cancel, err := jf.readCtx()
	if err != nil {
		return "", err
	}
	defer cancel()
	var through string
	var newest time.Time
	for _, table := range []string{"settings_journal_prunes", "settings_journal_trims"} {
		var raw string
		err := jf.reader().QueryRowContext(ctx, `SELECT last_boundary_at FROM `+table+` WHERE owner_key = ? ORDER BY id DESC LIMIT 1`, ownerKey).Scan(&raw)
		if err == sql.ErrNoRows {
			continue
		}
		if err != nil {
			return "", err
		}
		at, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			return "", err
		}
		if through == "" || at.After(newest) {
			through, newest = raw, at
		}
	}
	return through, nil
}

func (jf *settingsJournalFile) trimCuts(ownerKey string) (map[[2]string]bool, error) {
	ctx, cancel, err := jf.readCtx()
	if err != nil {
		return nil, err
	}
	defer cancel()
	rows, err := jf.reader().QueryContext(ctx, `SELECT run_id, next_boundary_at FROM settings_journal_trims WHERE owner_key = ? ORDER BY id DESC LIMIT ?`, ownerKey, settingsJournalMaxReadRows)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[[2]string]bool{}
	for rows.Next() {
		var cut [2]string
		if err := rows.Scan(&cut[0], &cut[1]); err != nil {
			return nil, err
		}
		out[cut] = true
	}
	return out, rows.Err()
}

type settingsJournalGapRow struct {
	RunID           string `json:"run_id"`
	GapSeq          int64  `json:"gap_seq"`
	At              string `json:"at"`
	Reason          string `json:"reason"`
	LastBoundarySeq int64  `json:"last_boundary_seq"`
	Detail          string `json:"detail,omitempty"`
}

func (jf *settingsJournalFile) recentGaps(ownerKey string, limit int) ([]settingsJournalGapRow, error) {
	if limit <= 0 || limit > settingsJournalMaxReadRows {
		limit = settingsJournalMaxReadRows
	}
	ctx, cancel, err := jf.readCtx()
	if err != nil {
		return nil, err
	}
	defer cancel()
	rows, err := jf.reader().QueryContext(ctx, `SELECT run_id, gap_seq, at, reason, last_boundary_seq, detail FROM settings_journal_gaps WHERE owner_key = ? AND reason <> ? ORDER BY id DESC LIMIT ?`, ownerKey, settingsGapRetentionPruned, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []settingsJournalGapRow
	for rows.Next() {
		var g settingsJournalGapRow
		if err := rows.Scan(&g.RunID, &g.GapSeq, &g.At, &g.Reason, &g.LastBoundarySeq, &g.Detail); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}
