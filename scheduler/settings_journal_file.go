package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"time"

	sqlite3 "modernc.org/sqlite/lib"
)

const (
	settingsJournalCompanionSuffix = ".settings-journal.db"
	settingsJournalFenceVersion    = "moved:2"
	settingsJournalPageBytes       = 4096
	settingsJournalStartEmpty      = "to record again, stop the scheduler and run go-trader settings-journal reset --leave-source --apply, which starts an empty journal and keeps the old tables"
)

var settingsJournalPairDDL = []string{
	`CREATE TABLE IF NOT EXISTS journal_pair (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    journal_id TEXT NOT NULL,
    state_id TEXT NOT NULL,
    status TEXT NOT NULL,
    file_id TEXT NOT NULL,
    source TEXT NOT NULL,
    created_at TEXT NOT NULL,
    created_run TEXT NOT NULL
)`,
	`CREATE TABLE IF NOT EXISTS journal_points (
    append_seq INTEGER PRIMARY KEY,
    previous_head TEXT NOT NULL,
    rows INTEGER NOT NULL,
    rows_digest TEXT NOT NULL,
    commit_seq INTEGER NOT NULL,
    commit_run_id TEXT NOT NULL,
    commit_id TEXT NOT NULL,
    at TEXT NOT NULL,
    head TEXT NOT NULL
)`,
	`CREATE TABLE IF NOT EXISTS journal_migration (
    table_name TEXT PRIMARY KEY,
    copied_rowid INTEGER NOT NULL,
    copied_rows INTEGER NOT NULL,
    copied INTEGER NOT NULL,
    verified_rowid INTEGER NOT NULL,
    verified_rows INTEGER NOT NULL,
    verified INTEGER NOT NULL
)`,
}

type settingsJournalFileSpec struct {
	Role      storageRole
	StatePath string
	Path      string
}

func settingsJournalPath(statePath string) string {
	return canonicalDBPath(statePath) + settingsJournalCompanionSuffix
}

func (l storageLayout) journalFiles() []settingsJournalFileSpec {
	out := make([]settingsJournalFileSpec, 0, len(l.Files))
	for _, f := range l.Files {
		path := f.Canonical
		if path == "" {
			path = f.Path
		}
		if f.InMemory || isInMemoryDBPath(path) {
			continue
		}
		canonical := canonicalDBPath(path)
		out = append(out, settingsJournalFileSpec{Role: f.Role, StatePath: canonical, Path: canonical + settingsJournalCompanionSuffix})
	}
	return out
}

func (st *StateStore) JournalLayout() []settingsJournalFileSpec {
	return st.Layout().journalFiles()
}

var sqliteFileSuffixes = []string{"", "-wal", "-shm", "-journal", ".lock"}

func checkSettingsJournalPath(specs []settingsJournalFileSpec, role storageRole) (exists bool, stamp ledgerFileStamp, err error) {
	var own settingsJournalFileSpec
	for _, s := range specs {
		if s.Role == role {
			own = s
		}
	}
	if own.Path == "" {
		return false, stamp, journalUnavailable(journalReasonUnavailable, "the %s state file has no journal path", role)
	}
	type name struct {
		path  string
		owner string
	}
	var foreign []name
	for _, s := range specs {
		for _, suffix := range sqliteFileSuffixes {
			foreign = append(foreign, name{s.StatePath + suffix, string(s.Role) + " state file"})
			if s.Role != role {
				foreign = append(foreign, name{s.Path + suffix, string(s.Role) + " journal file"})
			}
		}
		foreign = append(foreign, name{s.StatePath + ".manual-action.lock", string(s.Role) + " state file"})
	}
	inodes := map[[2]uint64]string{}
	for _, f := range foreign {
		info, err := os.Lstat(f.path)
		if err != nil {
			continue
		}
		if st, err := ledgerStampOf(info); err == nil {
			inodes[[2]uint64{st.Dev, st.Ino}] = f.owner
		}
	}
	for _, suffix := range sqliteFileSuffixes {
		path := own.Path + suffix
		for _, f := range foreign {
			if f.path == path {
				return false, stamp, journalUnavailable(journalReasonPathAlias, "%s is also a path of the %s", path, f.owner)
			}
		}
		info, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, stamp, journalUnavailable(journalReasonUnavailable, "%v", err)
		}
		if !info.Mode().IsRegular() {
			return false, stamp, journalUnavailable(journalReasonPathAlias, "%s is not a regular file (%s)", path, info.Mode().Type())
		}
		got, err := ledgerStampOf(info)
		if err != nil {
			return false, stamp, journalUnavailable(journalReasonUnavailable, "%v", err)
		}
		if got.Nlink != 1 {
			return false, stamp, journalUnavailable(journalReasonPathAlias, "%s has %d hard links", path, got.Nlink)
		}
		if owner, ok := inodes[[2]uint64{got.Dev, got.Ino}]; ok {
			return false, stamp, journalUnavailable(journalReasonPathAlias, "%s is the same file as the %s", path, owner)
		}
		if suffix == "" {
			exists, stamp = true, got
		}
	}
	return exists, stamp, nil
}

func settingsJournalReadDSN(path string, busy int) string {
	q := url.Values{}
	q.Add("mode", "rw")
	q.Add("_pragma", fmt.Sprintf("busy_timeout(%d)", busy))
	q.Add("_pragma", "query_only(1)")
	return (&url.URL{Scheme: "file", Path: path, RawQuery: q.Encode()}).String()
}

func openSettingsJournalReaders(path string, conns int) (*sql.DB, error) {
	db, err := sql.Open("sqlite", settingsJournalReadDSN(path, settingsJournalBusyMillis))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(conns)
	db.SetMaxIdleConns(conns)
	return db, nil
}

func openSettingsJournalWriter(path string, create bool, maxPages int64) (*sql.DB, error) {
	mode := "rw"
	if create {
		mode = "rwc"
	}
	q := url.Values{}
	q.Add("mode", mode)
	q.Add("_pragma", fmt.Sprintf("busy_timeout(%d)", settingsJournalBusyMillis))
	q.Add("_pragma", "temp_store(2)")
	q.Add("_pragma", "synchronous(2)")
	q.Add("_pragma", fmt.Sprintf("max_page_count(%d)", maxPages))
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: path, RawQuery: q.Encode()}).String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	return db, nil
}

func classifySettingsJournalError(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := journalUnavailableCode(err); ok {
		return err
	}
	switch sqlitePrimaryCode(err) {
	case sqlite3.SQLITE_BUSY, sqlite3.SQLITE_LOCKED:
		return journalUnavailable(journalReasonBusy, "%v", err)
	case sqlite3.SQLITE_CORRUPT, sqlite3.SQLITE_NOTADB:
		return journalUnavailable(journalReasonDamaged, "%v", err)
	case sqlite3.SQLITE_FULL:
		return journalUnavailable(journalReasonCapacityLimit, "%v", err)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return journalUnavailable(journalReasonBusy, "%v", err)
	}
	return &settingsJournalUnavailable{Code: journalReasonUnavailable, Detail: err.Error(), cause: err}
}

func settingsJournalRetryable(err error) bool {
	code, _ := journalUnavailableCode(err)
	switch code {
	case journalReasonBusy, journalReasonLockHeld, journalReasonStateReserve, journalReasonCapacityLimit, journalReasonCapacityUnknown, journalReasonLogLimit, journalReasonUnavailable:
		return true
	}
	return false
}

type settingsJournalStatePrep struct {
	StateID   string
	JournalID string
	Stage     string
	Source    string
}

func prepareSettingsJournalState(sdb *StateDB, specs []settingsJournalFileSpec, role storageRole) (settingsJournalStatePrep, error) {
	var prep settingsJournalStatePrep
	var path string
	for _, s := range specs {
		if s.Role == role {
			path = s.Path
		}
	}
	companion, _, err := checkSettingsJournalPath(specs, role)
	if err != nil {
		return prep, err
	}
	conn, release, err := borrowStateWriter(context.Background(), sdb.db, settingsJournalInitTimeout)
	if err != nil {
		return prep, err
	}
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), settingsJournalInitTimeout)
	defer cancel()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return prep, fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback()
	if err := settingsJournalFault("init_tx", role); err != nil {
		return prep, err
	}
	for _, ddl := range stateCommitDDL {
		if _, err := tx.ExecContext(ctx, ddl); err != nil {
			return prep, fmt.Errorf("create the state commit tables: %w", err)
		}
	}
	now := formatTime(time.Now().UTC())
	err = tx.QueryRowContext(ctx, `SELECT i.state_id, p.journal_id, p.stage, p.source FROM state_identity i JOIN state_journal_pair p ON p.id = i.id WHERE i.id = 1`).Scan(&prep.StateID, &prep.JournalID, &prep.Stage, &prep.Source)
	if err == nil {
		return prep, nil
	}
	if err != sql.ErrNoRows {
		return prep, fmt.Errorf("read the journal pair: %w", err)
	}
	if companion {
		return prep, journalUnavailable(journalReasonForeign, "a journal file exists beside a state file that names no journal; restore the matching pair or run go-trader settings-journal reset")
	}
	if prep, err = createSettingsJournalPair(ctx, tx, specs, path, now, false); err != nil {
		return prep, err
	}
	if err := settingsJournalFault("fence_before", role); err != nil {
		return prep, err
	}
	if err := tx.Commit(); err != nil {
		return prep, fmt.Errorf("commit: %w", err)
	}
	if err := settingsJournalFault("fence_after", role); err != nil {
		return prep, err
	}
	return prep, nil
}

func createSettingsJournalPair(ctx context.Context, tx *sql.Tx, specs []settingsJournalFileSpec, path, now string, leave bool) (settingsJournalStatePrep, error) {
	prep := settingsJournalStatePrep{JournalID: randomSettingsJournalID(), Stage: stateJournalStageCreating, Source: stateJournalSourceNone}
	meta, err := readEmbeddedSettingsJournalMeta(ctx, tx)
	if err != nil {
		return prep, err
	}
	version, embedded := meta["schema_version"]
	switch {
	case embedded && version != settingsJournalSchemaVersion:
		return prep, journalUnavailable(journalReasonForeign, "the embedded journal has schema version %q and the state file names no journal", version)
	case embedded && leave:
		prep.Source = stateJournalSourceLeft
	case embedded:
		prep.Source = stateJournalSourceEmbedded
		if err := admitSettingsJournalMigration(ctx, tx, specs, path); err != nil {
			return prep, err
		}
	}
	if err := tx.QueryRowContext(ctx, `SELECT state_id FROM state_identity WHERE id = 1`).Scan(&prep.StateID); err == sql.ErrNoRows {
		prep.StateID = randomSettingsJournalID()
		if _, err := tx.ExecContext(ctx, `INSERT INTO state_identity (id, state_id, created_at) VALUES (1, ?, ?)`, prep.StateID, now); err != nil {
			return prep, fmt.Errorf("write the state identity: %w", err)
		}
	} else if err != nil {
		return prep, fmt.Errorf("read the state identity: %w", err)
	}
	if err := fenceEmbeddedSettingsJournal(ctx, tx, now); err != nil {
		return prep, fmt.Errorf("fence the embedded journal: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO state_journal_pair (id, journal_id, stage, source, created_at) VALUES (1, ?, ?, ?, ?)`, prep.JournalID, prep.Stage, prep.Source, now); err != nil {
		return prep, fmt.Errorf("write the journal pair: %w", err)
	}
	return prep, nil
}

func admitSettingsJournalMigration(ctx context.Context, tx *sql.Tx, specs []settingsJournalFileSpec, path string) error {
	var used, size int64
	used, err := settingsJournalUsedPages(ctx, tx)
	if err != nil {
		return fmt.Errorf("measure the state file: %w", err)
	}
	if err := tx.QueryRowContext(ctx, `PRAGMA page_size`).Scan(&size); err != nil {
		return fmt.Errorf("measure the state file: %w", err)
	}
	if used, err = boundEmbeddedSettingsJournal(ctx, tx, used, settingsJournalCapacity.softPages*settingsJournalPageBytes/size, size); err != nil {
		return err
	}
	space, err := measureSettingsJournalSpace(specs, path)
	if err != nil {
		return journalUnavailable(journalReasonMigrationSpace, "the free space is unknown: %v", err)
	}
	if need := space.Reserve + settingsJournalCapacity.growth + used*size; space.Available < need {
		return journalUnavailable(journalReasonMigrationSpace, "%d bytes are free, the copy of the embedded journal needs %d; the embedded journal stays complete and the next start tries again", space.Available, need)
	}
	return nil
}

func boundEmbeddedSettingsJournal(ctx context.Context, q ledgerCtxQueryer, used, limit, pageBytes int64) (int64, error) {
	if used <= limit {
		return used, nil
	}
	rows, err := q.QueryContext(ctx, `SELECT name, tbl_name FROM sqlite_master WHERE rootpage > 0`)
	if err != nil {
		return 0, fmt.Errorf("list the tables of the state file: %w", err)
	}
	defer rows.Close()
	others, journal := []string{"sqlite_schema"}, []string(nil)
	tables := settingsJournalAllTables()
	for rows.Next() {
		var name, table string
		if err := rows.Scan(&name, &table); err != nil {
			return 0, fmt.Errorf("list the tables of the state file: %w", err)
		}
		if slices.ContainsFunc(tables, func(t settingsJournalTableSpec) bool { return t.name == table }) {
			journal = append(journal, name)
		} else {
			others = append(others, name)
		}
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("list the tables of the state file: %w", err)
	}
	rows.Close()
	tally := func(names []string, enough int64) (pages int64, complete bool, err error) {
		part, cancel := ctx, context.CancelFunc(func() {})
		if d, ok := ctx.Deadline(); ok {
			part, cancel = context.WithTimeout(ctx, time.Until(d)/3)
		}
		defer cancel()
		for _, name := range names {
			var n int64
			if err := q.QueryRowContext(part, `SELECT COUNT(*) FROM (SELECT 1 FROM dbstat WHERE name = ? LIMIT ?)`, name, enough-pages).Scan(&n); err != nil {
				if part.Err() != nil {
					return pages, false, nil
				}
				return pages, false, fmt.Errorf("measure %s: %w", name, err)
			}
			if pages += n; pages >= enough {
				return pages, false, nil
			}
		}
		return pages, true, nil
	}
	tooLarge := func(pages int64) error {
		return journalUnavailable(journalReasonMigrationLarge, "the embedded journal holds at least %d bytes and a journal file takes %d; the old tables stay readable for captures; %s", pages*pageBytes, limit*pageBytes, settingsJournalStartEmpty)
	}
	rest, complete, err := tally(others, used-limit)
	switch {
	case err != nil:
		return 0, err
	case rest >= used-limit:
		return used - rest, nil
	case complete:
		return 0, tooLarge(used - rest)
	}
	own, complete, err := tally(journal, limit+1)
	switch {
	case err != nil:
		return 0, err
	case own > limit:
		return 0, tooLarge(own)
	case complete:
		return own, nil
	}
	return 0, journalUnavailable(journalReasonMigrationUnsized, "the state file holds %d bytes and the size of its embedded journal was not measured in time; the old tables stay readable for captures; stop the scheduler and run go-trader settings-journal reset --apply, which measures it without a time limit", used*pageBytes)
}

func fenceEmbeddedSettingsJournal(ctx context.Context, tx *sql.Tx, now string) error {
	meta := settingsJournalTables[0]
	if _, err := tx.ExecContext(ctx, meta.ddl); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DROP TRIGGER IF EXISTS `+meta.name+`_no_update`); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `UPDATE settings_journal_meta SET value = ? WHERE key = 'schema_version'`, settingsJournalFenceVersion)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		if _, err := tx.ExecContext(ctx, `INSERT INTO settings_journal_meta (key, value, created_at) VALUES ('schema_version', ?, ?)`, settingsJournalFenceVersion, now); err != nil {
			return err
		}
	}
	return ensureSettingsJournalGuards(ctx, tx, meta)
}

type settingsJournalOpenState struct {
	available bool
	reason    string
	detail    string
	phase     string
	fileID    string
	journalID string
	db        *sql.DB
}

func (jf *settingsJournalFile) current() *settingsJournalOpenState {
	if jf == nil {
		return &settingsJournalOpenState{reason: journalReasonUnavailable, detail: "no journal for this file"}
	}
	if s := jf.open.Load(); s != nil {
		return s
	}
	return &settingsJournalOpenState{reason: journalReasonOpening}
}

func (jf *settingsJournalFile) isAvailable() bool {
	return jf.current().available
}

func (s *settingsJournalOpenState) why() string {
	if s.available {
		return ""
	}
	if s.detail == "" {
		return s.reason
	}
	return s.reason + ": " + s.detail
}

func (jf *settingsJournalFile) unavailableReason() string { return jf.current().why() }

func (jf *settingsJournalFile) setUnavailable(err error) {
	next := &settingsJournalOpenState{reason: journalReasonUnavailable, detail: err.Error()}
	var u *settingsJournalUnavailable
	if errors.As(err, &u) {
		next.reason, next.detail = u.Code, u.Detail
	}
	prev := jf.open.Load()
	next.phase = jf.phase
	if prev != nil {
		next.db, next.fileID, next.journalID = prev.db, prev.fileID, prev.journalID
	}
	jf.open.Store(next)
	if prev == nil || prev.available || prev.reason != next.reason {
		fmt.Fprintf(os.Stderr, "[settings-journal] WARN: %s journal unavailable (%s); research evidence for its strategies shows a gap and trading is unaffected\n", jf.role, next.why())
	}
}

func (jf *settingsJournalFile) releaseHandles() {
	if jf.db != nil {
		jf.db.Close()
	}
	if jf.writer != nil {
		jf.writer.Close()
	}
	jf.db, jf.writer = nil, nil
	jf.lock.Release()
	jf.lock = nil
}

func (jf *settingsJournalFile) close() {
	if jf == nil {
		return
	}
	jf.writeMu.Lock()
	defer jf.writeMu.Unlock()
	jf.releaseHandles()
	if jf.pins != nil {
		jf.pins.Close()
	}
}

func (jf *settingsJournalFile) checkIdentity() error {
	exists, stamp, err := checkSettingsJournalPath(jf.specs, jf.role)
	if err != nil {
		return err
	}
	if !exists {
		return journalUnavailable(journalReasonMissing, "the journal file was removed while the scheduler was running")
	}
	if stamp.Dev != jf.stamp.Dev || stamp.Ino != jf.stamp.Ino {
		return journalUnavailable(journalReasonReplaced, "the journal file was replaced while the scheduler was running")
	}
	return nil
}

func (jf *settingsJournalFile) openCompanion(runID string) (err error) {
	jf.writeMu.Lock()
	defer jf.writeMu.Unlock()
	defer func() {
		if err != nil {
			jf.releaseHandles()
			err = classifySettingsJournalError(err)
		}
	}()
	exists, before, err := checkSettingsJournalPath(jf.specs, jf.role)
	if err != nil {
		return err
	}
	if !exists && jf.prep.Stage != stateJournalStageCreating {
		return journalUnavailable(journalReasonMissing, "the state file acknowledged journal %s, and %s is missing; restore it or run go-trader settings-journal reset", jf.prep.JournalID, jf.path)
	}
	if err := settingsJournalFault("open", jf.role); err != nil {
		return err
	}
	jf.lock, err = acquireStateDBLock(jf.path)
	if err != nil {
		var held *stateDBLockedError
		if errors.As(err, &held) {
			return journalUnavailable(journalReasonLockHeld, "%v", err)
		}
		return err
	}
	if !exists {
		if err := jf.admitLocked(nil, settingsJournalCapacity.growth); err != nil {
			return err
		}
	}
	if jf.writer, err = openSettingsJournalWriter(jf.path, !exists, settingsJournalCapacity.maxPages); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), settingsJournalInitTimeout)
	defer cancel()
	conn, err := jf.writer.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	var objects int
	if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master`).Scan(&objects); err != nil {
		return err
	}
	_, after, err := checkSettingsJournalPath(jf.specs, jf.role)
	if err != nil {
		return err
	}
	if exists && (after.Dev != before.Dev || after.Ino != before.Ino) {
		return journalUnavailable(journalReasonReplaced, "%s was replaced during the open", jf.path)
	}
	jf.stamp = after
	switch {
	case objects == 0 && jf.prep.Stage == stateJournalStageCreating:
		var mode string
		if err := conn.QueryRowContext(ctx, `PRAGMA journal_mode = WAL`).Scan(&mode); err != nil {
			return err
		}
		if mode != "wal" {
			return journalUnavailable(journalReasonUnavailable, "the journal file uses journal mode %q", mode)
		}
		if err := settingsJournalFault("create_before", jf.role); err != nil {
			return err
		}
		if err := jf.initialize(ctx, conn, runID); err != nil {
			return err
		}
		if err := settingsJournalFault("create_after", jf.role); err != nil {
			return err
		}
	case objects == 0:
		return journalUnavailable(journalReasonDamaged, "%s is empty, and the state file acknowledged journal %s", jf.path, jf.prep.JournalID)
	}
	if jf.db, err = openSettingsJournalReaders(jf.path, 6); err != nil {
		return err
	}
	side, err := loadSettingsJournalJournalSide(ctx, conn)
	if err != nil {
		return err
	}
	if side.JournalID != jf.prep.JournalID || side.StateID != jf.prep.StateID {
		return journalUnavailable(journalReasonForeign, "%s holds journal %s of state %s, the state file %s expects journal %s", jf.path, side.JournalID, side.StateID, jf.prep.StateID, jf.prep.JournalID)
	}
	jf.fileID, jf.phase = side.FileID, side.Status
	return nil
}

func (jf *settingsJournalFile) initialize(ctx context.Context, conn *sql.Conn, runID string) error {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, ddl := range settingsJournalPairDDL {
		if _, err := tx.ExecContext(ctx, ddl); err != nil {
			return err
		}
	}
	if err := ensureSettingsJournalSchema(ctx, tx); err != nil {
		return err
	}
	now := formatTime(time.Now().UTC())
	status, fileID := journalStatusAuthoritative, ""
	if jf.prep.Source == stateJournalSourceEmbedded {
		status = journalStatusCopying
		meta, err := jf.embeddedMeta(ctx)
		if err != nil {
			return err
		}
		if fileID = meta["file_id"]; fileID == "" || meta["schema_version"] != settingsJournalFenceVersion {
			return journalUnavailable(journalReasonMigrationClash, "the embedded journal has no usable identity (version %q)", meta["schema_version"])
		}
	} else {
		fileID = randomSettingsJournalID()
		for _, kv := range [][2]string{{"schema_version", settingsJournalSchemaVersion}, {"file_id", fileID}, {"created_run", runID}} {
			if _, err := tx.ExecContext(ctx, `INSERT INTO settings_journal_meta (key, value, created_at) VALUES (?, ?, ?)`, kv[0], kv[1], now); err != nil {
				return err
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO journal_pair (id, journal_id, state_id, status, file_id, source, created_at, created_run) VALUES (1, ?, ?, ?, ?, ?, ?, ?)`,
		jf.prep.JournalID, jf.prep.StateID, status, fileID, jf.prep.Source, now, runID); err != nil {
		return err
	}
	if status == journalStatusAuthoritative {
		if err := jf.addPoint(ctx, tx, 0, settingsJournalRowsDigest(nil, "created"), nil); err != nil {
			return err
		}
	} else {
		for _, t := range settingsJournalAllTables() {
			if _, err := tx.ExecContext(ctx, `INSERT INTO journal_migration (table_name, copied_rowid, copied_rows, copied, verified_rowid, verified_rows, verified) VALUES (?, 0, 0, 0, 0, 0, 0)`, t.name); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

func (jf *settingsJournalFile) embeddedMeta(ctx context.Context) (map[string]string, error) {
	return readEmbeddedSettingsJournalMeta(ctx, jf.pins)
}

func (jf *settingsJournalFile) verifyPair() error {
	ctx, cancel := context.WithTimeout(context.Background(), settingsJournalReadTimeout)
	defer cancel()
	jtx, err := jf.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer jtx.Rollback()
	if err := validateSettingsJournalSchemaAll(ctx, jtx); err != nil {
		return journalUnavailable(journalReasonDamaged, "%v", err)
	}
	stx, err := jf.pins.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer stx.Rollback()
	view, err := resolveSettingsJournalPair(ctx, stx, jtx, nil)
	if err != nil {
		return err
	}
	if !view.Result.Accepted {
		return &settingsJournalUnavailable{Code: view.Result.Reason, Detail: view.Result.Detail}
	}
	acked := int64(0)
	if view.State.Ack != nil {
		acked = view.State.Ack.Seq
	}
	jf.stamper.written.Store(acked)
	jf.relation.Store(&view.Result)
	jf.newest = *view.Journal.Newest
	return nil
}

func (jf *settingsJournalFile) publishOpen() {
	jf.phase = journalStatusAuthoritative
	jf.open.Store(&settingsJournalOpenState{available: true, phase: jf.phase, fileID: jf.fileID, journalID: jf.prep.JournalID, db: jf.db})
	p := jf.newest
	jf.stamper.ack.Store(&p)
}

func settingsJournalStateRuns(ctx context.Context, q ledgerCtxQueryer, afterRun string) ([]stateCommitRun, error) {
	rows, err := q.QueryContext(ctx, `SELECT run_ordinal, commit_run_id, first_seq, last_seq, last_commit_id FROM state_commit_runs
		WHERE run_ordinal > COALESCE((SELECT run_ordinal FROM state_commit_runs WHERE commit_run_id = ?), 0) ORDER BY run_ordinal`, afterRun)
	if err != nil {
		return nil, fmt.Errorf("read the state commit runs: %w", err)
	}
	defer rows.Close()
	var out []stateCommitRun
	for rows.Next() {
		var r stateCommitRun
		if err := rows.Scan(&r.Ordinal, &r.RunID, &r.FirstSeq, &r.LastSeq, &r.LastID); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func openSettingsJournalForInspection(path string) (*sql.DB, func(), error) {
	noop := func() {}
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, noop, journalUnavailable(journalReasonMissing, "%s does not exist", path)
	}
	if err != nil {
		return nil, noop, journalUnavailable(journalReasonUnavailable, "%v", err)
	}
	if !info.Mode().IsRegular() {
		return nil, noop, journalUnavailable(journalReasonPathAlias, "%s is not a regular file", path)
	}
	db, err := openQuietSQLite(path)
	if err != nil {
		return nil, noop, classifySettingsJournalError(err)
	}
	return db, func() { db.Close() }, nil
}

func openQuietSQLite(path string) (*sql.DB, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	params := "mode=ro&cache=private&readonly_shm=1"
	if _, err := os.Lstat(abs + "-wal"); errors.Is(err, fs.ErrNotExist) {
		params = "mode=ro&cache=private&immutable=1"
	} else if _, err := os.Lstat(abs + "-shm"); errors.Is(err, fs.ErrNotExist) {
		params = "mode=ro&cache=private"
	}
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: abs, RawQuery: params}).String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(fmt.Sprintf("PRAGMA busy_timeout=%d", stateDBBusyTimeoutMillis)); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

func openStateDBInspect(path string) (*StateDB, error) {
	if isInMemoryDBPath(path) {
		return nil, fmt.Errorf("read-only open needs a real file, got %q", path)
	}
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("stat state db %q: %w", path, err)
	}
	db, err := openQuietSQLite(path)
	if err != nil {
		return nil, fmt.Errorf("open db read-only: %w", err)
	}
	return &StateDB{db: db, path: path, role: storageRolePrimary, readOnly: true}, nil
}
