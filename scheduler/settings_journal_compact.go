package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strings"

	sqlite "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

const (
	settingsJournalCompactState   = "state"
	settingsJournalCompactJournal = "journal"
	settingsJournalCompactSuffix  = ".compact.db"
	settingsJournalFrameHeader    = 24
)

type settingsJournalUnproven struct {
	path, copy string
	cause      error
}

func (e *settingsJournalUnproven) Error() string {
	return fmt.Sprintf("the result in %s is not proven: %v. Do not start the scheduler. %s holds every record that this run read. Check the disk, then restore the backup of the stopped set.", e.path, e.cause, e.copy)
}

func (e *settingsJournalUnproven) Unwrap() error { return e.cause }

type settingsJournalContent struct{ name, value string }

func (c *settingsJournalCommand) compact(spec settingsJournalFileSpec) error {
	ctx := context.Background()
	target := spec.StatePath
	if c.kind == settingsJournalCompactJournal {
		target = spec.Path
	}
	private := target + settingsJournalCompactSuffix
	if err := c.checkCompactPaths(spec, target, private); err != nil {
		return err
	}
	stamp, err := settingsJournalFileStamp(target)
	if err != nil {
		return err
	}
	if err := requireSettingsJournalWAL(target); err != nil {
		return err
	}
	storage, err := inspectStorageOwnership(c.layout, c.ident, c.cfg, false)
	if err != nil {
		return err
	}
	if !storage.OK() {
		return fmt.Errorf("the storage layout is rejected: %s", strings.Join(storage.Rejections, "; "))
	}
	pair, err := c.compactPair(ctx, spec.StatePath, spec.Path)
	if err != nil {
		return err
	}

	src, err := openQuietSQLite(target)
	if err != nil {
		return err
	}
	defer src.Close()
	pageSize, pages, free, err := settingsJournalPages(ctx, src)
	if err != nil {
		return fmt.Errorf("read the size of %s: %w", target, err)
	}
	fileSize, logSize, live := settingsJournalFileSize(target), settingsJournalFileSize(target+"-wal"), pages-free
	need := settingsJournalCompactNeed(live, pageSize, fileSize, 2)
	available, spaceErr := settingsJournalAvailable(target)
	room := fmt.Sprintf("%d", available)
	if spaceErr != nil {
		room = "unknown"
	}
	fmt.Fprintf(c.out, "%s %s file: %s\n", spec.Role, c.kind, target)
	fmt.Fprintf(c.out, "  size_bytes=%d log_bytes=%d free_pages=%d page_bytes=%d\n", fileSize, logSize, free, pageSize)
	fmt.Fprintf(c.out, "  estimated_bytes_after=%d needed_bytes=%d available_bytes=%s\n", live*pageSize, need, room)
	if spaceErr != nil {
		return spaceErr
	}
	if available < need {
		return settingsJournalShortfall(need, available)
	}
	if !c.apply {
		fmt.Fprintln(c.out, "dry run: the integrity was not checked; add --apply to make the change")
		return nil
	}

	fmt.Fprintf(c.out, "checking %s\n", target)
	if err := settingsJournalIntegrity(ctx, src); err != nil {
		return fmt.Errorf("integrity check of the source: %w", err)
	}
	f, err := os.OpenFile(private, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	keep := false
	defer func() {
		if !keep {
			removeCaptureDestination(private)
		}
	}()
	if err := f.Close(); err != nil {
		return err
	}
	fmt.Fprintf(c.out, "copying to %s\n", private)
	if _, err := src.ExecContext(ctx, "PRAGMA temp_store = MEMORY"); err != nil {
		return err
	}
	if _, err := src.ExecContext(ctx, "VACUUM INTO ?", private); err != nil {
		return fmt.Errorf("copy %s: %w", target, err)
	}
	if err := src.Close(); err != nil {
		return err
	}
	if err := settingsJournalFault("compact:copied", spec.Role); err != nil {
		return err
	}
	fmt.Fprintln(c.out, "proving the copy")
	want, copied, err := readSettingsJournalCopy(ctx, private)
	if err != nil {
		return err
	}
	state, journal := private, spec.Path
	if c.kind == settingsJournalCompactJournal {
		state, journal = spec.StatePath, private
	}
	if got, err := c.compactPair(ctx, state, journal); err != nil {
		return fmt.Errorf("the pair with the copy: %w", err)
	} else if !reflect.DeepEqual(got, pair) {
		return errors.New("the copy changes the pair decision")
	}

	db, conn, err := openSettingsJournalExclusive(ctx, target)
	if err != nil {
		return err
	}
	defer db.Close()
	defer conn.Close()
	prove := func() error {
		if err := settingsJournalIntegrity(ctx, conn); err != nil {
			return fmt.Errorf("integrity check: %w", err)
		}
		return settingsJournalHolds(ctx, conn, target, stamp, want)
	}
	if err := settingsJournalHolds(ctx, conn, target, stamp, want); err != nil {
		return err
	}
	_, pages, _, err = settingsJournalPages(ctx, conn)
	if err != nil {
		return err
	}
	logSize = settingsJournalFileSize(target + "-wal")
	if copied >= pages && logSize == 0 {
		fmt.Fprintf(c.out, "nothing to recover: %s has no unused page that a copy would save\n", target)
		return nil
	}
	if copied < pages {
		need := settingsJournalCompactNeed(copied, pageSize, fileSize, 1)
		if available, err := settingsJournalAvailable(target); err != nil {
			return err
		} else if available < need {
			return settingsJournalShortfall(need, available)
		}
	}

	began := false
	err = func() error {
		if copied < pages {
			fmt.Fprintf(c.out, "writing %d pages into %s\n", copied, target)
			if err := restoreSettingsJournalCopy(conn, private, &began); err != nil {
				return fmt.Errorf("write the copy into the file: %w", err)
			}
		}
		fmt.Fprintln(c.out, "folding the log")
		began = true
		if err := foldSettingsJournalLog(ctx, conn, target); err != nil {
			return err
		}
		fmt.Fprintln(c.out, "proving the result")
		return prove()
	}()
	if err != nil {
		if !began || (sqlitePrimaryCode(err) == sqlite3.SQLITE_FULL && prove() == nil) {
			return fmt.Errorf("%w; every record is still in %s", err, target)
		}
		keep = true
		return &settingsJournalUnproven{target, private, err}
	}
	err = errors.Join(conn.Close(), db.Close())
	if err == nil {
		err = settingsJournalSameFile(target, stamp)
	}
	if err == nil {
		var got settingsJournalPairView
		if got, err = c.compactPair(ctx, spec.StatePath, spec.Path); err == nil && !reflect.DeepEqual(got, pair) {
			err = errors.New("the pair decision changed")
		}
	}
	if err != nil {
		keep = true
		return &settingsJournalUnproven{target, private, err}
	}
	fmt.Fprintf(c.out, "%s: %d bytes before, %d bytes after\n", target, fileSize+logSize, settingsJournalFileSize(target))
	return nil
}

func (c *settingsJournalCommand) checkCompactPaths(own settingsJournalFileSpec, target, private string) error {
	exists, _, err := checkSettingsJournalPath(c.specs, own.Role)
	if err != nil {
		return err
	}
	if target == own.Path && !exists {
		return journalUnavailable(journalReasonMissing, "%s does not exist", target)
	}
	for _, s := range c.specs {
		for _, base := range []string{s.StatePath, s.Path} {
			for _, suffix := range append(slices.Clone(sqliteFileSuffixes), manualActionLockSuffix) {
				if _, err := settingsJournalFileStamp(base + suffix); err != nil && !errors.Is(err, fs.ErrNotExist) {
					return err
				}
			}
			if c.apply || (base == s.Path && s.Role != own.Role) {
				continue
			}
			if quietSQLiteWritesShm(base) {
				return fmt.Errorf("%s has a log without its shared memory file or with only a header, and a dry run would have to write that file; run with --apply", base)
			}
		}
	}
	for _, left := range []struct{ path, why string }{
		{target + "-journal", "belongs to an unfinished change; start the scheduler once, stop it and run again"},
		{private, "is left from a run that stopped; it is never used; delete it and run again"},
		{private + "-journal", "is left from a run that stopped; it is never used; delete it and run again"},
	} {
		if _, err := os.Lstat(left.path); err == nil {
			return fmt.Errorf("%s %s", left.path, left.why)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

func settingsJournalFileStamp(path string) (ledgerFileStamp, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return ledgerFileStamp{}, err
	}
	if !info.Mode().IsRegular() {
		return ledgerFileStamp{}, fmt.Errorf("%s is not a regular file (%s)", path, info.Mode().Type())
	}
	stamp, err := ledgerStampOf(info)
	if err == nil && stamp.Nlink != 1 {
		err = fmt.Errorf("%s has %d hard links", path, stamp.Nlink)
	}
	return stamp, err
}

func settingsJournalSameFile(path string, want ledgerFileStamp) error {
	got, err := settingsJournalFileStamp(path)
	if err != nil {
		return err
	}
	if got.Dev != want.Dev || got.Ino != want.Ino {
		return fmt.Errorf("%s was replaced during the run", path)
	}
	return nil
}

func requireSettingsJournalWAL(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	var header [20]byte
	if _, err := f.ReadAt(header[:], 0); err != nil {
		return fmt.Errorf("read the header of %s: %w", path, err)
	}
	if header[18] != 2 || header[19] != 2 {
		return fmt.Errorf("%s does not use a write-ahead log; run PRAGMA journal_mode=WAL on it with the sqlite3 program and run again", path)
	}
	return nil
}

func (c *settingsJournalCommand) compactPair(ctx context.Context, state, journal string) (settingsJournalPairView, error) {
	db, err := openStateDBInspect(state)
	if err != nil {
		return settingsJournalPairView{}, err
	}
	defer db.Close()
	if _, err := os.Lstat(journal); errors.Is(err, fs.ErrNotExist) {
		view, err := resolveSettingsJournalPair(ctx, db.db, nil, nil)
		if err == nil && view.State.Present {
			err = &settingsJournalUnavailable{Code: view.Result.Reason, Detail: view.Result.Detail}
		}
		return view, err
	}
	jdb, done, err := openSettingsJournalForInspection(journal)
	if err != nil {
		return settingsJournalPairView{}, err
	}
	defer done()
	view, err := resolveSettingsJournalPair(ctx, db.db, jdb, nil)
	switch {
	case err != nil:
	case view.State.Source == stateJournalSourceDropping:
		err = errors.New("the old journal tables are partly removed; run drop-source --apply first")
	case !view.Result.Accepted:
		err = &settingsJournalUnavailable{Code: view.Result.Reason, Detail: view.Result.Detail}
	}
	return view, err
}

func settingsJournalPages(ctx context.Context, q ledgerCtxQueryer) (size, pages, free int64, err error) {
	for _, p := range []struct {
		name string
		to   *int64
	}{{"page_size", &size}, {"page_count", &pages}, {"freelist_count", &free}} {
		if err := q.QueryRowContext(ctx, "PRAGMA "+p.name).Scan(p.to); err != nil {
			return 0, 0, 0, err
		}
	}
	return size, pages, free, nil
}

func settingsJournalCompactNeed(pages, pageSize, fileSize, copies int64) int64 {
	l := settingsJournalCapacity
	return pages*(copies*pageSize+settingsJournalFrameHeader) + settingsJournalLogHeader + max(0, pages*pageSize-fileSize) + l.reserveFloor + l.marginFloor
}

func settingsJournalAvailable(path string) (int64, error) {
	space, err := settingsJournalReadSpace(path)
	if err != nil {
		return 0, fmt.Errorf("read the free space of %s: %w", path, err)
	}
	if space.TotalBlocks == 0 {
		return 0, fmt.Errorf("the file system of %s reports no usable size", path)
	}
	return int64(min(space.Available, 1<<62)), nil
}

func settingsJournalShortfall(need, available int64) error {
	return fmt.Errorf("%d bytes are needed and %d are available; %d are missing", need, available, need-available)
}

func settingsJournalIntegrity(ctx context.Context, q ledgerCtxQueryer) error {
	rows, err := q.QueryContext(ctx, "PRAGMA integrity_check")
	if err != nil {
		return err
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			return err
		}
		lines = append(lines, line)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(lines) == 0 {
		return errors.New("no result")
	}
	if len(lines) != 1 || lines[0] != "ok" {
		return errors.New(lines[0])
	}
	return nil
}

func readSettingsJournalCopy(ctx context.Context, path string) ([]settingsJournalContent, int64, error) {
	db, err := openQuietSQLite(path)
	if err != nil {
		return nil, 0, err
	}
	defer db.Close()
	if err := settingsJournalIntegrity(ctx, db); err != nil {
		return nil, 0, fmt.Errorf("integrity check of the copy: %w", err)
	}
	contents, err := readSettingsJournalContents(ctx, db)
	if err != nil {
		return nil, 0, fmt.Errorf("read the copy: %w", err)
	}
	_, pages, _, err := settingsJournalPages(ctx, db)
	return contents, pages, err
}

func readSettingsJournalContents(ctx context.Context, q ledgerCtxQueryer) ([]settingsJournalContent, error) {
	var out []settingsJournalContent
	for _, name := range []string{"page_size", "encoding", "user_version", "application_id", "auto_vacuum"} {
		var v string
		if err := q.QueryRowContext(ctx, "PRAGMA "+name).Scan(&v); err != nil {
			return nil, fmt.Errorf("read %s: %w", name, err)
		}
		out = append(out, settingsJournalContent{name, v})
	}
	rows, err := q.QueryContext(ctx, `SELECT type, name, tbl_name, sql FROM sqlite_master ORDER BY type, name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var tables []string
	for rows.Next() {
		var kind, name, table string
		var ddl sql.NullString
		if err := rows.Scan(&kind, &name, &table, &ddl); err != nil {
			return nil, err
		}
		out = append(out, settingsJournalContent{"the definition of " + kind + " " + name, fmt.Sprintf("%q %t %q", table, ddl.Valid, ddl.String)})
		if kind == "table" {
			tables = append(tables, name)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, name := range tables {
		sum, err := readSettingsJournalTableSum(ctx, q, name)
		if err != nil {
			return nil, fmt.Errorf("read table %s: %w", name, err)
		}
		out = append(out, settingsJournalContent{"table " + name, sum})
	}
	return out, nil
}

func readSettingsJournalTableSum(ctx context.Context, q ledgerCtxQueryer, table string) (string, error) {
	quote := func(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }
	var kind string
	var keyed bool
	if err := q.QueryRowContext(ctx, `SELECT type, wr FROM pragma_table_list WHERE schema = 'main' AND name = ?`, table).Scan(&kind, &keyed); err != nil {
		return "", err
	}
	if kind != "table" || keyed {
		return "", errors.New("it has no row ids, so its rows cannot be compared")
	}
	names, err := readSettingsJournalNames(ctx, q, table)
	if err != nil {
		return "", err
	}
	i := slices.IndexFunc([]string{"_rowid_", "rowid", "oid"}, func(id string) bool {
		return !slices.ContainsFunc(names, func(n string) bool { return strings.EqualFold(n, id) })
	})
	if i < 0 {
		return "", errors.New("its columns hide the row ids")
	}
	columns := []string{[]string{"_rowid_", "rowid", "oid"}[i]}
	for _, n := range names {
		columns = append(columns, "+"+quote(n))
	}
	rows, err := q.QueryContext(ctx, "SELECT "+strings.Join(columns, ", ")+" FROM "+quote(table)+" ORDER BY 1")
	if err != nil {
		return "", err
	}
	defer rows.Close()
	h, total := sha256.New(), 0
	vals, ptrs := make([]any, len(columns)), make([]any, len(columns))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return "", err
		}
		for _, v := range vals {
			if err := captureHashValue(h, v); err != nil {
				return "", err
			}
		}
		total++
	}
	return fmt.Sprintf("%d %x", total, h.Sum(nil)), rows.Err()
}

func readSettingsJournalNames(ctx context.Context, q ledgerCtxQueryer, table string) ([]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT name FROM pragma_table_xinfo(?) ORDER BY cid`, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

func openSettingsJournalExclusive(ctx context.Context, path string) (*sql.DB, *sql.Conn, error) {
	q := url.Values{}
	q.Add("mode", "rw")
	q.Add("_pragma", fmt.Sprintf("busy_timeout(%d)", stateDBBusyTimeoutMillis))
	q.Add("_pragma", "locking_mode(EXCLUSIVE)")
	q.Add("_pragma", "synchronous(2)")
	q.Add("_pragma", "temp_store(2)")
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: path, RawQuery: q.Encode()}).String())
	if err != nil {
		return nil, nil, err
	}
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(ctx)
	if err == nil {
		var objects int
		if err = conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master`).Scan(&objects); err == nil {
			return db, conn, nil
		}
		conn.Close()
	}
	db.Close()
	if sqlitePrimaryCode(err) == sqlite3.SQLITE_BUSY {
		err = fmt.Errorf("another program has %s open; close it and run the command again (%w)", path, err)
	}
	return nil, nil, err
}

func settingsJournalHolds(ctx context.Context, conn *sql.Conn, path string, stamp ledgerFileStamp, want []settingsJournalContent) error {
	if err := settingsJournalSameFile(path, stamp); err != nil {
		return err
	}
	var mode string
	if err := conn.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
		return err
	}
	if mode != "wal" {
		return fmt.Errorf("%s uses journal mode %s", path, mode)
	}
	got, err := readSettingsJournalContents(ctx, conn)
	if err != nil {
		return err
	}
	for i := range max(len(got), len(want)) {
		switch {
		case i >= len(got):
			return fmt.Errorf("%s differs between %s and its copy", want[i].name, path)
		case i >= len(want) || got[i] != want[i]:
			return fmt.Errorf("%s differs between %s and its copy", got[i].name, path)
		}
	}
	return nil
}

func restoreSettingsJournalCopy(conn *sql.Conn, private string, began *bool) error {
	return conn.Raw(func(driver any) error {
		target, ok := driver.(interface {
			NewRestore(string) (*sqlite.Backup, error)
		})
		if !ok {
			return errors.New("the SQLite driver has no restore")
		}
		restore, err := target.NewRestore((&url.URL{Scheme: "file", Path: private, RawQuery: "mode=ro&immutable=1"}).String())
		if err != nil {
			return err
		}
		*began = true
		more, err := restore.Step(-1)
		if err == nil && more {
			err = errors.New("the restore stopped before the last page")
		}
		if ended := restore.Finish(); ended != nil {
			err = ended
		}
		return err
	})
}

func foldSettingsJournalLog(ctx context.Context, conn *sql.Conn, path string) error {
	var busy, frames, done int
	if err := conn.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &frames, &done); err != nil {
		return fmt.Errorf("fold the log: %w", err)
	}
	if left := settingsJournalFileSize(path + "-wal"); busy != 0 || left != 0 {
		return fmt.Errorf("fold the log: busy=%d, %d bytes are left", busy, left)
	}
	return nil
}
