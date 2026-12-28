package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"time"
)

type settingsJournalCapacityLimits struct {
	maxPages       int64
	softPages      int64
	logTry         int64
	logMax         int64
	batchBytes     int64
	batchRows      int
	growth         int64
	reserveFloor   int64
	marginFloor    int64
	marginPerState int64
	retry          time.Duration
	checkpointWait time.Duration
}

var settingsJournalCapacity = settingsJournalCapacityLimits{
	maxPages: 1 << 20, softPages: 1<<20 - (64<<20)/settingsJournalPageBytes,
	logTry: 32 << 20, logMax: 64 << 20, batchBytes: 8 << 20, batchRows: 2000, growth: 32 << 20,
	reserveFloor: 256 << 20, marginFloor: 256 << 20, marginPerState: 64 << 20,
	retry: time.Minute, checkpointWait: 5 * time.Second,
}

var settingsJournalReadSpace = readStateDiskSpace

type settingsJournalSpace struct {
	Available int64
	Reserve   int64
}

type settingsJournalVolume struct {
	available int64
	states    int64
	files     []settingsJournalFileSpec
	journals  map[string]int64
}

func (v settingsJournalVolume) reserve(journals int64) int64 {
	l := settingsJournalCapacity
	return max(v.states+journals, l.reserveFloor) + max(l.marginFloor, l.marginPerState*int64(len(v.files)))
}

func readSettingsJournalVolume(specs []settingsJournalFileSpec, path string) (settingsJournalVolume, error) {
	v := settingsJournalVolume{journals: map[string]int64{}}
	own := ""
	for _, s := range specs {
		if s.Path == path {
			own = s.StatePath
		}
	}
	dev, err := readStateDiskFile(own)
	if err != nil {
		return v, fmt.Errorf("read the file system of %s: %w", own, err)
	}
	target := own
	if j, err := readStateDiskFile(path); err == nil {
		dev, target = j, path
	} else if !errors.Is(err, fs.ErrNotExist) {
		return v, fmt.Errorf("read the file system of %s: %w", path, err)
	}
	for _, s := range specs {
		for i, p := range []string{s.StatePath, s.Path} {
			f, err := readStateDiskFile(p)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return v, fmt.Errorf("read the size of %s: %w", p, err)
			}
			switch {
			case f.Device != dev.Device:
			case i == 0:
				v.states += int64(f.Size)
				v.files = append(v.files, s)
			default:
				v.journals[p] = int64(f.Size)
			}
		}
	}
	space, err := settingsJournalReadSpace(target)
	if err != nil {
		return v, fmt.Errorf("read the free space of %s: %w", target, err)
	}
	if space.TotalBlocks == 0 {
		return v, fmt.Errorf("the file system of %s reports no usable size", target)
	}
	v.available = int64(min(space.Available, 1<<62))
	return v, nil
}

func measureSettingsJournalSpace(specs []settingsJournalFileSpec, path string) (settingsJournalSpace, error) {
	v, err := readSettingsJournalVolume(specs, path)
	if err != nil {
		return settingsJournalSpace{}, err
	}
	var journals int64
	for _, n := range v.journals {
		journals += n
	}
	return settingsJournalSpace{Available: v.available, Reserve: v.reserve(journals)}, nil
}

func settingsJournalFileSize(path string) int64 {
	info, err := os.Lstat(path)
	if err != nil {
		return 0
	}
	return info.Size()
}

func (jf *settingsJournalFile) walSize() int64 {
	return settingsJournalFileSize(jf.path + "-wal")
}

func (jf *settingsJournalFile) admitLocked(conn *sql.Conn, growth int64) error {
	space, err := measureSettingsJournalSpace(jf.specs, jf.path)
	if err != nil {
		return journalUnavailable(journalReasonCapacityUnknown, "%v", err)
	}
	wal := jf.walSize()
	if need := space.Reserve + wal + growth; space.Available < need {
		return journalUnavailable(journalReasonStateReserve, "%d bytes are free, the journal keeps %d free for state saves", space.Available, need)
	}
	if conn == nil || wal < settingsJournalCapacity.logTry {
		return nil
	}
	if now := time.Now(); !now.Before(jf.nextCheckpoint) {
		jf.nextCheckpoint = now.Add(settingsJournalCapacity.checkpointWait)
		ctx, cancel := context.WithTimeout(context.Background(), settingsJournalAppendTimeout)
		var busy, frames, done int
		err := conn.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &frames, &done)
		cancel()
		if err != nil {
			return classifySettingsJournalError(fmt.Errorf("checkpoint the journal log: %w", err))
		}
		wal = jf.walSize()
	}
	if wal >= settingsJournalCapacity.logMax {
		return journalUnavailable(journalReasonLogLimit, "the journal log holds %d bytes and a reader keeps it from shrinking", wal)
	}
	return nil
}

func settingsJournalUsedPages(ctx context.Context, q ledgerCtxQueryer) (int64, error) {
	var pages, free int64
	if err := q.QueryRowContext(ctx, `PRAGMA page_count`).Scan(&pages); err != nil {
		return 0, err
	}
	if err := q.QueryRowContext(ctx, `PRAGMA freelist_count`).Scan(&free); err != nil {
		return 0, err
	}
	return pages - free, nil
}

func settingsJournalRowsBytes(rows []settingsJournalRow) int64 {
	var n int64
	for _, r := range rows {
		raw, _ := json.Marshal(r.values)
		n += int64(len(raw))
	}
	return n
}

func settingsJournalRowsCritical(rows []settingsJournalRow) bool {
	for _, r := range rows {
		if r.table != "settings_journal_gaps" && r.table != "settings_journal_prunes" {
			return false
		}
	}
	return true
}

type settingsJournalWriteTx struct {
	ctx    context.Context
	tx     *sql.Tx
	commit *stateCommitRef
}

func (jf *settingsJournalFile) write(parent context.Context, limit time.Duration, critical bool, digest string, rows int64, fn func(w settingsJournalWriteTx) error) (err error) {
	jf.writeMu.Lock()
	defer jf.writeMu.Unlock()
	var used int64
	defer func() {
		if err != nil {
			jf.noteWriteError(err)
		} else if full := settingsJournalFull(used); full != nil {
			jf.block(full)
		} else {
			jf.blocked.Store(nil)
			jf.causeEnded()
		}
	}()
	if jf.writer == nil {
		return journalUnavailable(journalReasonUnavailable, "%s", jf.unavailableReason())
	}
	if err := jf.checkIdentity(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(parent, limit)
	defer cancel()
	defer func() {
		if err != nil && ctx.Err() != nil {
			err = errors.Join(ctx.Err(), err)
		}
	}()
	conn, err := jf.writer.Conn(ctx)
	if err != nil {
		return fmt.Errorf("journal connection unavailable: %w", err)
	}
	defer conn.Close()
	if err := jf.admitLocked(conn, settingsJournalCapacity.growth); err != nil {
		return err
	}
	commit := jf.stamper.committed.Load()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin journal write: %w", err)
	}
	defer tx.Rollback()
	if used, err = settingsJournalUsedPages(ctx, tx); err != nil {
		return fmt.Errorf("measure the journal: %w", err)
	}
	if full := settingsJournalFull(used); full != nil && !critical {
		return full
	}
	if err := fn(settingsJournalWriteTx{ctx: ctx, tx: tx, commit: commit}); err != nil {
		return err
	}
	if err := jf.addPoint(ctx, tx, rows, digest, commit); err != nil {
		return err
	}
	if used, err = settingsJournalUsedPages(ctx, tx); err != nil {
		return fmt.Errorf("measure the journal: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit journal write: %w", err)
	}
	p := jf.pending
	jf.newest = p
	jf.stamper.ack.Store(&p)
	return nil
}

func settingsJournalFull(used int64) *settingsJournalUnavailable {
	if used < settingsJournalCapacity.softPages {
		return nil
	}
	return journalUnavailable(journalReasonCapacityLimit, "the journal uses %d of %d pages; retention must free space", used, settingsJournalCapacity.maxPages)
}

func (jf *settingsJournalFile) block(why *settingsJournalUnavailable) {
	jf.blocked.Store(why)
	if jf.newCause(why.Code, why.Detail) {
		fmt.Fprintf(os.Stderr, "[settings-journal] WARN: %s journal stopped writing (%s); trading is unaffected and recording resumes when the cause ends\n", jf.role, why.Error())
	}
}

func (jf *settingsJournalFile) noteWriteError(err error) {
	late := errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)
	var u *settingsJournalUnavailable
	if !errors.As(classifySettingsJournalError(err), &u) || late {
		return
	}
	switch u.Code {
	case journalReasonStateReserve, journalReasonCapacityLimit, journalReasonCapacityUnknown, journalReasonLogLimit, journalReasonBusy:
		jf.block(u)
	case journalReasonMissing, journalReasonReplaced, journalReasonPathAlias, journalReasonDamaged:
		if jf.isAvailable() {
			jf.setUnavailable(u)
			jf.stamper.ack.Store(nil)
			jf.lost.Store(true)
			jf.releaseHandles()
		}
	}
}

func (jf *settingsJournalFile) status(last *settingsJournalPruneStatus) settingsJournalFileStatus {
	cur := jf.current()
	out := settingsJournalFileStatus{Role: string(jf.role), Available: cur.available, Reason: cur.why(), Path: jf.path, JournalID: cur.journalID, Phase: cur.phase, LastPrune: last}
	if why := jf.blocked.Load(); cur.available && why != nil {
		out.Available, out.Reason = false, why.Error()
	}
	if rel := jf.relation.Load(); cur.available && rel != nil {
		out.Pair = rel.Relation
	}
	if jf.path != "" {
		out.SizeBytes, out.LogBytes = settingsJournalFileSize(jf.path), jf.walSize()
		out.Limit = settingsJournalCapacity.maxPages * settingsJournalPageBytes
	}
	return out
}
