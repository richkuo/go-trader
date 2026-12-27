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
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const settingsJournalSchemaVersion = "1"

const (
	settingsJournalInitTimeout   = 2 * time.Second
	settingsJournalAppendTimeout = 2 * time.Second
	settingsJournalReadTimeout   = 2 * time.Second
	settingsJournalBusyMillis    = 250
	settingsJournalMaxReadRows   = 500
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
	out := make([]settingsJournalTableSpec, 0, len(settingsJournalTables)+len(settingsJournalControlTables)+len(settingsJournalEngineTables)+len(settingsJournalPruneTables))
	out = append(out, settingsJournalTables...)
	out = append(out, settingsJournalControlTables...)
	out = append(out, settingsJournalEngineTables...)
	return append(out, settingsJournalPruneTables...)
}

func settingsJournalGuardDDL(t settingsJournalTableSpec) []string {
	conds := make([]string, len(t.key))
	for i, k := range t.key {
		conds[i] = fmt.Sprintf("%s = NEW.%s", k, k)
	}
	deletable := ""
	if sjContainsString(settingsJournalPrunableTables, t.name) {
		deletable = "WHEN NOT EXISTS (SELECT 1 FROM settings_journal_prunes p WHERE p.owner_key = OLD.owner_key AND p.run_id = OLD.run_id AND OLD.boundary_seq BETWEEN p.first_boundary_seq AND p.last_boundary_seq) "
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
	path      string
	db        *sql.DB
	writer    *sql.DB
	fileID    string
	available bool
	reason    string
	writeMu   sync.Mutex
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

func openSettingsJournalFile(sdb *StateDB, runID string) *settingsJournalFile {
	jf := &settingsJournalFile{}
	if sdb == nil {
		jf.reason = "state file unavailable"
		return jf
	}
	jf.role = sdb.storageRoleOf()
	jf.path = sdb.path
	if sdb.readOnly {
		jf.reason = "state file is open read-only"
		return jf
	}
	if isInMemoryDBPath(sdb.path) {
		jf.reason = "in-memory state file"
		return jf
	}
	if err := settingsJournalFault("init", jf.role); err != nil {
		jf.reason = "initialization failed: " + err.Error()
		return jf
	}
	abs, err := filepath.Abs(sdb.path)
	if err != nil {
		jf.reason = "resolve path: " + err.Error()
		return jf
	}
	q := url.Values{}
	q.Add("_pragma", fmt.Sprintf("busy_timeout(%d)", settingsJournalBusyMillis))
	q.Add("_pragma", "query_only(1)")
	dsn := (&url.URL{Scheme: "file", Path: abs, RawQuery: q.Encode()}).String()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		jf.reason = "open: " + err.Error()
		return jf
	}
	db.SetMaxOpenConns(6)
	db.SetMaxIdleConns(6)
	fileID, err := initSettingsJournalSchema(sdb.db, jf.role, runID)
	if err != nil {
		db.Close()
		jf.reason = "initialization failed: " + err.Error()
		return jf
	}
	jf.db = db
	jf.writer = sdb.db
	jf.fileID = fileID
	jf.available = true
	return jf
}

func borrowSettingsJournalWriter(ctx context.Context, writer *sql.DB, wait time.Duration) (*sql.Conn, func(), error) {
	waitCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	conn, err := writer.Conn(waitCtx)
	if err != nil {
		return nil, nil, fmt.Errorf("state file connection unavailable: %w", err)
	}
	if _, err := conn.ExecContext(context.Background(), fmt.Sprintf("PRAGMA busy_timeout = %d", settingsJournalBusyMillis)); err != nil {
		discardSettingsJournalWriter(conn)
		return nil, nil, fmt.Errorf("bound the journal busy wait: %w", err)
	}
	release := func() {
		if _, err := conn.ExecContext(context.Background(), fmt.Sprintf("PRAGMA busy_timeout = %d", stateDBBusyTimeoutMillis)); err != nil {
			fmt.Fprintf(os.Stderr, "[settings-journal] WARN: the state file connection's busy timeout was not restored (%v); the connection is replaced\n", err)
			discardSettingsJournalWriter(conn)
			return
		}
		conn.Close()
	}
	return conn, release, nil
}

func discardSettingsJournalWriter(conn *sql.Conn) {
	conn.Raw(func(interface{}) error { return driver.ErrBadConn })
	conn.Close()
}

func initSettingsJournalSchema(writer *sql.DB, role storageRole, runID string) (string, error) {
	conn, release, err := borrowSettingsJournalWriter(context.Background(), writer, settingsJournalInitTimeout)
	if err != nil {
		return "", err
	}
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), settingsJournalInitTimeout)
	defer cancel()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback()
	if err := settingsJournalFault("init_tx", role); err != nil {
		return "", err
	}
	for _, t := range settingsJournalAllTables() {
		if _, err := tx.ExecContext(ctx, t.ddl); err != nil {
			return "", fmt.Errorf("create %s: %w", t.name, err)
		}
		if err := ensureSettingsJournalGuards(ctx, tx, t); err != nil {
			return "", fmt.Errorf("guard %s: %w", t.name, err)
		}
	}
	if err := validateSettingsJournalSchemaTx(ctx, tx); err != nil {
		return "", err
	}
	if err := validateSettingsJournalControlSchemaTx(ctx, tx); err != nil {
		return "", err
	}
	if err := validateSettingsJournalEngineSchemaTx(ctx, tx); err != nil {
		return "", err
	}
	if err := validateSettingsJournalPruneSchemaTx(ctx, tx); err != nil {
		return "", err
	}
	now := formatTime(time.Now().UTC())
	meta := map[string]string{}
	rows, err := tx.QueryContext(ctx, `SELECT key, value FROM settings_journal_meta`)
	if err != nil {
		return "", fmt.Errorf("read meta: %w", err)
	}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			rows.Close()
			return "", fmt.Errorf("scan meta: %w", err)
		}
		meta[k] = v
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return "", err
	}
	rows.Close()
	if v, ok := meta["schema_version"]; ok && v != settingsJournalSchemaVersion {
		return "", fmt.Errorf("journal schema version %q is not %q", v, settingsJournalSchemaVersion)
	}
	if _, ok := meta["schema_version"]; !ok {
		if _, err := tx.ExecContext(ctx, `INSERT INTO settings_journal_meta (key, value, created_at) VALUES ('schema_version', ?, ?)`, settingsJournalSchemaVersion, now); err != nil {
			return "", fmt.Errorf("write schema version: %w", err)
		}
	}
	fileID, ok := meta["file_id"]
	if !ok || fileID == "" {
		fileID = randomSettingsJournalID()
		if _, err := tx.ExecContext(ctx, `INSERT INTO settings_journal_meta (key, value, created_at) VALUES ('file_id', ?, ?)`, fileID, now); err != nil {
			return "", fmt.Errorf("write file identity: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO settings_journal_meta (key, value, created_at) VALUES ('created_run', ?, ?)`, runID, now); err != nil {
			return "", fmt.Errorf("write creating run: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("commit: %w", err)
	}
	return fileID, nil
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
		for _, c := range t.columns {
			if !have[c] {
				return fmt.Errorf("journal table %s is incomplete: column %s is missing", t.name, c)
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
	for _, name := range triggers {
		if !have[name] {
			return fmt.Errorf("journal guard %s is missing", name)
		}
	}
	return nil
}

func (jf *settingsJournalFile) close() {
	if jf == nil || jf.db == nil {
		return
	}
	jf.db.Close()
}

func (jf *settingsJournalFile) unavailableReason() string {
	if jf == nil {
		return "no journal for this file"
	}
	if jf.available {
		return ""
	}
	if jf.reason == "" {
		return "journal unavailable"
	}
	return jf.reason
}

var errSettingsJournalConflict = errors.New("a journal row with the same key holds different contents")

func (jf *settingsJournalFile) append(rows []settingsJournalRow) error {
	if jf == nil || !jf.available {
		return fmt.Errorf("journal unavailable: %s", jf.unavailableReason())
	}
	if len(rows) == 0 {
		return nil
	}
	if err := settingsJournalFault("append", jf.role); err != nil {
		return err
	}
	conn, release, err := borrowSettingsJournalWriter(context.Background(), jf.writer, settingsJournalAppendTimeout)
	if err != nil {
		return fmt.Errorf("journal append: %w", err)
	}
	defer release()
	jf.writeMu.Lock()
	defer jf.writeMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), settingsJournalAppendTimeout)
	defer cancel()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin journal append: %w", err)
	}
	defer tx.Rollback()
	if err := settingsJournalFault("append_tx", jf.role); err != nil {
		return err
	}
	for _, r := range rows {
		if err := insertSettingsJournalRow(ctx, tx, jf.role, r); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit journal append: %w", err)
	}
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
	if jf == nil || !jf.available {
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
	row := jf.db.QueryRowContext(ctx, `SELECT o.owner_key, o.partition, o.storage_strategy_id, o.incarnation, o.platform, o.strategy_type,
		EXISTS (SELECT 1 FROM settings_journal_owner_events e WHERE e.owner_key = o.owner_key AND e.event = 'retired'),
		COALESCE((SELECT e.reason FROM settings_journal_owner_events e WHERE e.owner_key = o.owner_key AND e.event = 'retired'), '')
		FROM settings_journal_owners o WHERE o.file_id = ? AND o.storage_strategy_id = ? ORDER BY o.incarnation DESC LIMIT 1`, jf.fileID, storageID)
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
	rows, err := jf.db.QueryContext(ctx, `SELECT o.owner_key, o.partition, o.storage_strategy_id, o.incarnation, o.platform, o.strategy_type
		FROM settings_journal_owners o
		WHERE o.file_id = ? AND NOT EXISTS (SELECT 1 FROM settings_journal_owner_events e WHERE e.owner_key = o.owner_key AND e.event = 'retired')
		ORDER BY o.storage_strategy_id, o.incarnation LIMIT ?`, jf.fileID, settingsJournalMaxReadRows*20)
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
	err = jf.db.QueryRowContext(ctx, `SELECT revision_seq, projection_digest, source_commit, adopted_at FROM settings_journal_revisions WHERE owner_key = ? ORDER BY revision_seq DESC LIMIT 1`, ownerKey).Scan(&h.Seq, &h.ProjectionDigest, &h.SourceCommit, &h.AdoptedAt)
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
	rows, err := jf.db.QueryContext(ctx, `SELECT `+settingsJournalBoundaryColumns+` FROM settings_journal_boundaries WHERE owner_key = ? ORDER BY id DESC LIMIT 1`, ownerKey)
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
	rows, err := jf.db.QueryContext(ctx, `SELECT `+settingsJournalBoundaryColumns+` FROM settings_journal_boundaries WHERE owner_key = ? AND run_id = ? AND boundary_seq = ?`, ownerKey, runID, seq)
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
	rows, err := jf.db.QueryContext(ctx, `SELECT `+settingsJournalBoundaryColumns+` FROM settings_journal_boundaries WHERE owner_key = ? ORDER BY id DESC LIMIT ?`, ownerKey, limit)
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
	var at string
	err = jf.db.QueryRowContext(ctx, `SELECT last_boundary_at FROM settings_journal_prunes WHERE owner_key = ? ORDER BY id DESC LIMIT 1`, ownerKey).Scan(&at)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return at, err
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
	rows, err := jf.db.QueryContext(ctx, `SELECT run_id, gap_seq, at, reason, last_boundary_seq, detail FROM settings_journal_gaps WHERE owner_key = ? AND reason <> ? ORDER BY id DESC LIMIT ?`, ownerKey, settingsGapRetentionPruned, limit)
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
