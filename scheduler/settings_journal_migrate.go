package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

type settingsJournalCopyStep struct {
	Table        string
	CopiedRowID  int64
	CopiedRows   int64
	Copied       bool
	VerifiedID   int64
	VerifiedRows int64
	Verified     bool
	RowsDone     int64
}

type settingsJournalSourceRow struct {
	rowid int64
	vals  []any
	bytes int64
}

func settingsJournalSourceColumns(ctx context.Context, q ledgerCtxQueryer, t settingsJournalTableSpec) (bool, error) {
	cols, present, err := ledgerTableColumnsCtx(ctx, q, t.name)
	if err != nil || !present {
		return false, err
	}
	for _, c := range t.columns {
		if _, ok := cols[c]; !ok {
			return false, journalUnavailable(journalReasonMigrationClash, "the embedded table %s has no column %s", t.name, c)
		}
	}
	return true, nil
}

func readSettingsJournalSourceRows(ctx context.Context, q ledgerCtxQueryer, t settingsJournalTableSpec, after, through int64, maxRows int, maxBytes int64) ([]settingsJournalSourceRow, error) {
	rows, err := q.QueryContext(ctx, `SELECT rowid, `+strings.Join(t.columns, ", ")+` FROM `+t.name+` WHERE rowid > ? AND rowid <= ? ORDER BY rowid LIMIT ?`, after, through, maxRows)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", t.name, err)
	}
	defer rows.Close()
	var out []settingsJournalSourceRow
	var total int64
	for rows.Next() {
		r := settingsJournalSourceRow{vals: make([]any, len(t.columns)), bytes: 16}
		ptrs := make([]any, 0, len(t.columns)+1)
		ptrs = append(ptrs, &r.rowid)
		for i := range r.vals {
			ptrs = append(ptrs, &r.vals[i])
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, fmt.Errorf("scan %s: %w", t.name, err)
		}
		for _, v := range r.vals {
			switch s := v.(type) {
			case string:
				r.bytes += int64(len(s))
			case []byte:
				r.bytes += int64(len(s))
			default:
				r.bytes += 8
			}
		}
		if total += r.bytes; total > maxBytes && len(out) > 0 {
			break
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func settingsJournalSourceDigest(rows []settingsJournalSourceRow) (string, error) {
	h := sha256.New()
	for _, r := range rows {
		if err := captureHashValue(h, r.rowid); err != nil {
			return "", err
		}
		for _, v := range r.vals {
			if err := captureHashValue(h, v); err != nil {
				return "", err
			}
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func settingsJournalFenced(t settingsJournalTableSpec, rows []settingsJournalSourceRow, restore bool) {
	if t.name != "settings_journal_meta" {
		return
	}
	for _, r := range rows {
		if r.vals[0] == "schema_version" && restore && r.vals[1] == settingsJournalFenceVersion {
			r.vals[1] = settingsJournalSchemaVersion
		}
	}
}

func (jf *settingsJournalFile) migrateStep(life context.Context) (done bool, err error) {
	jf.writeMu.Lock()
	defer jf.writeMu.Unlock()
	defer func() { err = jf.migrationError(err) }()
	if err := jf.checkIdentity(); err != nil {
		return false, err
	}
	ctx, cancel := context.WithTimeout(life, 5*settingsJournalReadTimeout)
	defer cancel()
	conn, err := jf.writer.Conn(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Close()
	if err := jf.admitLocked(conn, settingsJournalCapacity.growth); err != nil {
		return false, err
	}
	meta, err := jf.embeddedMeta(ctx)
	if err != nil {
		return false, err
	}
	if meta["file_id"] != jf.fileID || meta["schema_version"] != settingsJournalFenceVersion {
		return false, journalUnavailable(journalReasonMigrationClash, "the embedded journal changed its identity during the migration")
	}
	step := settingsJournalCopyStep{}
	column := "copied"
	if jf.phase == journalStatusVerifying {
		column = "verified"
	}
	err = conn.QueryRowContext(ctx, `SELECT table_name, copied_rowid, copied_rows, copied, verified_rowid, verified_rows, verified FROM journal_migration WHERE `+column+` = 0 ORDER BY rowid LIMIT 1`).
		Scan(&step.Table, &step.CopiedRowID, &step.CopiedRows, &step.Copied, &step.VerifiedID, &step.VerifiedRows, &step.Verified)
	switch {
	case err == sql.ErrNoRows && jf.phase == journalStatusCopying:
		if err := jf.setPhase(ctx, conn, journalStatusVerifying, nil); err != nil {
			return false, err
		}
		return false, nil
	case err == sql.ErrNoRows:
		return true, jf.cutOver(ctx, conn)
	case err != nil:
		return false, err
	}
	t, ok := settingsJournalTable(step.Table)
	if !ok {
		return false, journalUnavailable(journalReasonMigrationClash, "unknown table %s in the migration record", step.Table)
	}
	present, err := settingsJournalSourceColumns(ctx, jf.pins, t)
	if err != nil {
		return false, err
	}
	if jf.phase == journalStatusCopying {
		return false, jf.copyBatch(ctx, conn, t, step, present)
	}
	return false, jf.verifyBatch(ctx, conn, t, step, present)
}

func (jf *settingsJournalFile) migrationError(err error) error {
	err = classifySettingsJournalError(err)
	if code, _ := journalUnavailableCode(err); code != journalReasonCapacityLimit {
		return err
	}
	space, spaceErr := measureSettingsJournalSpace(jf.specs, jf.path)
	ctx, cancel := context.WithTimeout(context.Background(), settingsJournalReadTimeout)
	defer cancel()
	var pages int64
	if spaceErr != nil || space.Available < settingsJournalCapacity.growth || jf.writer.QueryRowContext(ctx, `PRAGMA page_count`).Scan(&pages) != nil ||
		pages+settingsJournalCapacity.growth/settingsJournalPageBytes <= settingsJournalCapacity.maxPages {
		return err
	}
	return journalUnavailable(journalReasonMigrationLarge, "the embedded journal does not fit in a journal file of %d bytes, and the copy stopped at %d; the old tables stay whole; %s", settingsJournalCapacity.maxPages*settingsJournalPageBytes, pages*settingsJournalPageBytes, settingsJournalStartEmpty)
}

const settingsJournalMaxRowID = int64(1<<63 - 1)

func (jf *settingsJournalFile) copyBatch(ctx context.Context, conn *sql.Conn, t settingsJournalTableSpec, step settingsJournalCopyStep, present bool) error {
	var rows []settingsJournalSourceRow
	var err error
	if present {
		if rows, err = readSettingsJournalSourceRows(ctx, jf.pins, t, step.CopiedRowID, settingsJournalMaxRowID, settingsJournalCapacity.batchRows, settingsJournalCapacity.batchBytes); err != nil {
			return err
		}
	}
	settingsJournalFenced(t, rows, true)
	if err := settingsJournalFault("copy_before:"+t.name, jf.role); err != nil {
		return err
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if len(rows) == 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE journal_migration SET copied = 1 WHERE table_name = ?`, t.name); err != nil {
			return err
		}
	} else {
		last := rows[len(rows)-1].rowid
		have, err := readSettingsJournalSourceRows(ctx, tx, t, step.CopiedRowID, last, len(rows)+1, settingsJournalMaxRowID)
		if err != nil {
			return err
		}
		held := make(map[int64]settingsJournalSourceRow, len(have))
		for _, r := range have {
			held[r.rowid] = r
		}
		marks := strings.TrimSuffix(strings.Repeat("?, ", len(t.columns)+1), ", ")
		stmt, err := tx.PrepareContext(ctx, `INSERT INTO `+t.name+` (rowid, `+strings.Join(t.columns, ", ")+`) VALUES (`+marks+`)`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		matched := 0
		for _, r := range rows {
			if prev, ok := held[r.rowid]; ok {
				if !slices.Equal(prev.vals, r.vals) {
					return journalUnavailable(journalReasonMigrationClash, "row %d of %s differs between the embedded journal and the journal file", r.rowid, t.name)
				}
				matched++
				continue
			}
			if _, err := stmt.ExecContext(ctx, append([]any{r.rowid}, r.vals...)...); err != nil {
				if strings.Contains(err.Error(), "append-only") || strings.Contains(err.Error(), "UNIQUE") {
					return journalUnavailable(journalReasonMigrationClash, "row %d of %s: %v", r.rowid, t.name, err)
				}
				return fmt.Errorf("copy row %d of %s: %w", r.rowid, t.name, err)
			}
		}
		if matched != len(have) {
			return journalUnavailable(journalReasonMigrationClash, "%s holds %d rows in the journal file that the embedded journal lacks", t.name, len(have)-matched)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE journal_migration SET copied_rowid = ?, copied_rows = copied_rows + ? WHERE table_name = ?`, last, len(rows), t.name); err != nil {
			return err
		}
	}
	if err := settingsJournalFault("copy_commit:"+t.name, jf.role); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return settingsJournalFault("copy_after:"+t.name, jf.role)
}

func (jf *settingsJournalFile) verifyBatch(ctx context.Context, conn *sql.Conn, t settingsJournalTableSpec, step settingsJournalCopyStep, present bool) error {
	var source []settingsJournalSourceRow
	var err error
	if present {
		if source, err = readSettingsJournalSourceRows(ctx, jf.pins, t, step.VerifiedID, settingsJournalMaxRowID, settingsJournalCapacity.batchRows, settingsJournalCapacity.batchBytes); err != nil {
			return err
		}
	}
	settingsJournalFenced(t, source, true)
	through := settingsJournalMaxRowID
	if len(source) > 0 {
		through = source[len(source)-1].rowid
	}
	copied, err := readSettingsJournalSourceRows(ctx, conn, t, step.VerifiedID, through, len(source)+1, settingsJournalMaxRowID)
	if err != nil {
		return err
	}
	a, err := settingsJournalSourceDigest(source)
	if err != nil {
		return err
	}
	b, err := settingsJournalSourceDigest(copied)
	if err != nil {
		return err
	}
	if len(source) != len(copied) || a != b {
		return journalUnavailable(journalReasonMigrationClash, "%s after row %d: the embedded journal holds %d rows (%s), the journal file %d (%s)", t.name, step.VerifiedID, len(source), shortFingerprint(a), len(copied), shortFingerprint(b))
	}
	if err := settingsJournalFault("verify_before:"+t.name, jf.role); err != nil {
		return err
	}
	if len(source) > 0 {
		_, err = conn.ExecContext(ctx, `UPDATE journal_migration SET verified_rowid = ?, verified_rows = verified_rows + ? WHERE table_name = ?`, through, len(source), t.name)
	} else if step.VerifiedRows != step.CopiedRows {
		return journalUnavailable(journalReasonMigrationClash, "%s: %d rows were copied and %d were verified", t.name, step.CopiedRows, step.VerifiedRows)
	} else {
		_, err = conn.ExecContext(ctx, `UPDATE journal_migration SET verified = 1 WHERE table_name = ?`, t.name)
	}
	if err != nil {
		return err
	}
	return settingsJournalFault("verify_after:"+t.name, jf.role)
}

func (jf *settingsJournalFile) setPhase(ctx context.Context, conn *sql.Conn, status string, fn func(tx *sql.Tx) error) error {
	if err := settingsJournalFault("phase_before:"+status, jf.role); err != nil {
		return err
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if fn != nil {
		if err := fn(tx); err != nil {
			return err
		}
	}
	res, err := tx.ExecContext(ctx, `UPDATE journal_pair SET status = ? WHERE id = 1 AND status = ?`, status, jf.phase)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return fmt.Errorf("the journal status changed during the migration (%v)", err)
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	jf.phase = status
	return settingsJournalFault("phase_after:"+status, jf.role)
}

func (jf *settingsJournalFile) cutOver(ctx context.Context, conn *sql.Conn) error {
	seqs := map[string]int64{}
	rows, err := jf.pins.QueryContext(ctx, `SELECT name, seq FROM sqlite_sequence WHERE name LIKE 'settings_journal_%'`)
	if err != nil {
		return fmt.Errorf("read the embedded row counters: %w", err)
	}
	for rows.Next() {
		var name string
		var seq int64
		if err := rows.Scan(&name, &seq); err != nil {
			rows.Close()
			return err
		}
		seqs[name] = seq
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	return jf.setPhase(ctx, conn, journalStatusAuthoritative, func(tx *sql.Tx) error {
		for _, t := range settingsJournalAllTables() {
			seq, ok := seqs[t.name]
			if !ok {
				continue
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM sqlite_sequence WHERE name = ?`, t.name); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO sqlite_sequence (name, seq) VALUES (?, ?)`, t.name, seq); err != nil {
				return err
			}
		}
		var total int64
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(verified_rows), 0) FROM journal_migration`).Scan(&total); err != nil {
			return err
		}
		if err := validateSettingsJournalSchemaAll(ctx, tx); err != nil {
			return err
		}
		return jf.addPoint(ctx, tx, total, settingsJournalRowsDigest(nil, "migrated"), nil)
	})
}

func (w *settingsJournalWorker) maintain(migrate bool) time.Duration {
	wait := time.Hour
	for _, role := range w.j.order {
		if d := w.maintainFile(w.j.files[role], migrate); d < wait {
			wait = d
		}
	}
	return wait
}

func (w *settingsJournalWorker) maintainFile(jf *settingsJournalFile, migrate bool) (wait time.Duration) {
	if jf.lost.CompareAndSwap(true, false) {
		w.fileLost(jf)
	}
	if jf.isAvailable() {
		if migrate {
			w.resumeWrites(jf)
		}
		return settingsJournalCapacity.retry
	}
	if jf.stopped || (w.j.life.Err() != nil && jf.attempted) {
		return time.Hour
	}
	jf.attempted = true
	if d := time.Until(jf.nextOpen); d > 0 {
		return d
	}
	fail := func(err error) time.Duration {
		if w.j.life.Err() != nil && errors.Is(err, context.Canceled) {
			return time.Hour
		}
		err = classifySettingsJournalError(err)
		jf.setUnavailable(err)
		jf.writeMu.Lock()
		jf.releaseHandles()
		jf.writeMu.Unlock()
		if !settingsJournalRetryable(err) {
			jf.stopped = true
			return time.Hour
		}
		jf.nextOpen = time.Now().Add(settingsJournalCapacity.retry)
		return settingsJournalCapacity.retry
	}
	defer func() {
		if r := recover(); r != nil {
			wait = fail(fmt.Errorf("journal open panic: %v", r))
		}
	}()
	if jf.prep.JournalID == "" {
		if err := jf.prepare(); err != nil {
			return fail(err)
		}
	}
	if jf.writer == nil {
		if err := jf.openCompanion(w.j.runID); err != nil {
			return fail(err)
		}
	}
	if jf.phase != journalStatusAuthoritative {
		pending := func() {
			if s := jf.current(); s.reason != journalReasonMigrationPending {
				jf.setUnavailable(journalUnavailable(journalReasonMigrationPending, "the embedded journal moves to %s", jf.path))
			}
		}
		if jf.open.Load() == nil {
			pending()
		}
		if !migrate {
			return 0
		}
		done, err := jf.migrateStep(w.j.life)
		if err != nil {
			return fail(err)
		}
		if !done {
			pending()
			return 0
		}
		fmt.Printf("[settings-journal] %s journal moved to %s; the state file keeps the old rows until go-trader settings-journal drop-source\n", jf.role, jf.path)
	}
	if err := jf.verifyPair(); err != nil {
		return fail(err)
	}
	jf.publishOpen()
	if err := w.fileReady(jf); err != nil {
		return fail(err)
	}
	if jf.blocked.Load() == nil {
		jf.causeEnded()
	}
	return time.Hour
}

func (w *settingsJournalWorker) resumeWrites(jf *settingsJournalFile) {
	if jf.blocked.Load() == nil {
		jf.nextOpen = time.Now().Add(settingsJournalCapacity.retry)
		return
	}
	if time.Now().Before(jf.nextOpen) {
		return
	}
	jf.nextOpen = time.Now().Add(settingsJournalCapacity.retry)
	jf.appendPoint("resume")
}

func (w *settingsJournalWorker) fileReady(jf *settingsJournalFile) error {
	ctx, cancel := context.WithTimeout(context.Background(), settingsJournalReadTimeout)
	runs, err := settingsJournalStateRuns(ctx, jf.pins, jf.newest.CommitRun)
	cancel()
	if err != nil {
		return err
	}
	own := jf.stamper.ownRuns()
	runs = slices.DeleteFunc(runs, func(r stateCommitRun) bool { return own[r.RunID] })
	if len(runs) > 0 {
		owners, err := jf.liveOwners()
		if err != nil {
			return err
		}
		var rows []settingsJournalRow
		for _, o := range owners {
			rows = append(rows, newSettingsJournalRow("settings_journal_gaps", map[string]interface{}{
				"owner_key": o.OwnerKey, "run_id": w.j.runID, "gap_seq": int64(0), "at": w.now(), "reason": settingsGapUnobservedRun,
				"last_boundary_seq": int64(0), "detail": fmt.Sprintf("%d state commit runs from commit %d to commit %d have no journal record", len(runs), runs[0].FirstSeq, runs[len(runs)-1].LastSeq),
			}))
		}
		if err := jf.append(rows); err != nil {
			return err
		}
	}
	if jf.roster != nil {
		w.retireAbsent(jf, jf.roster)
		jf.roster = nil
	}
	return nil
}

func (w *settingsJournalWorker) fileLost(jf *settingsJournalFile) {
	jf.stopped = true
	for _, id := range w.ownerIDs() {
		o := w.owners[id]
		if o.file != jf {
			continue
		}
		w.dropTail(o)
		w.openGap(o, settingsGapOwnerUnavailable, jf.unavailableReason(), nil)
		o.bound = false
		o.unavailable = jf.unavailableReason()
		w.publish(o)
	}
}
