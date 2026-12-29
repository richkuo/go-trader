package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"
)

var settingsJournalTrimTables = []settingsJournalTableSpec{
	{
		name: "settings_journal_trims",
		ddl: `CREATE TABLE IF NOT EXISTS settings_journal_trims (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    owner_key TEXT NOT NULL,
    run_id TEXT NOT NULL,
    segment_start_seq INTEGER NOT NULL,
    first_boundary_seq INTEGER NOT NULL,
    last_boundary_seq INTEGER NOT NULL,
    boundaries INTEGER NOT NULL,
    control_spans INTEGER NOT NULL,
    engine_spans INTEGER NOT NULL,
    first_boundary_at TEXT NOT NULL,
    first_book_cash TEXT NOT NULL,
    last_boundary_at TEXT NOT NULL,
    last_book_cash TEXT NOT NULL,
    last_boundary_digest TEXT NOT NULL,
    next_boundary_seq INTEGER NOT NULL,
    next_boundary_at TEXT NOT NULL,
    next_boundary_digest TEXT NOT NULL,
    cutoff TEXT NOT NULL,
    trimmed_at TEXT NOT NULL,
    trimmed_by_run TEXT NOT NULL,
    record_digest TEXT NOT NULL,
    UNIQUE(owner_key, run_id, last_boundary_seq)
)`,
		key: []string{"owner_key", "run_id", "last_boundary_seq"},
		columns: []string{"owner_key", "run_id", "segment_start_seq", "first_boundary_seq", "last_boundary_seq", "boundaries",
			"control_spans", "engine_spans", "first_boundary_at", "first_book_cash", "last_boundary_at", "last_book_cash",
			"last_boundary_digest", "next_boundary_seq", "next_boundary_at", "next_boundary_digest", "cutoff", "trimmed_at",
			"trimmed_by_run", "record_digest"},
	},
}

var settingsJournalUptime = time.Since

var errSettingsJournalTrimUnproven = errors.New("the journal rows do not prove the range")

func settingsJournalTrimTriggerNames() []string {
	return settingsJournalTriggerNamesFor(settingsJournalTrimTables)
}

func validateSettingsJournalTrimSchemaTx(ctx context.Context, q settingsJournalQueryer) error {
	return validateSettingsJournalTablesTx(ctx, q, settingsJournalTrimTables, settingsJournalTrimTriggerNames())
}

func (jf *settingsJournalFile) addTrimSchema(ctx context.Context, conn *sql.Conn) error {
	_, present, err := ledgerTableColumnsCtx(ctx, conn, "settings_journal_trims")
	if err != nil || present {
		return err
	}
	if err := validateSettingsJournalEarlierSchema(ctx, conn); err != nil {
		return err
	}
	if err := jf.admitLocked(conn, settingsJournalCapacity.growth); err != nil {
		return err
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, settingsJournalTrimTables[0].ddl); err != nil {
		return fmt.Errorf("create settings_journal_trims: %w", err)
	}
	for _, name := range append([]string{"settings_journal_trims"}, settingsJournalPrunableTables...) {
		t, _ := settingsJournalTable(name)
		if err := ensureSettingsJournalGuards(ctx, tx, t); err != nil {
			return fmt.Errorf("guard %s: %w", name, err)
		}
	}
	if err := settingsJournalFault("trims_before", jf.role); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return settingsJournalFault("trims_after", jf.role)
}

type settingsJournalEdge struct {
	seq        int64
	segment    int64
	revision   int64
	extends    int64
	at         string
	cash       string
	projection string
	source     string
	digest     string
}

func (e settingsJournalEdge) starts() bool { return e.seq == e.segment && e.extends == 0 }

func (e settingsJournalEdge) continues(s settingsJournalEdge) bool {
	return e.extends == 1 && e.segment == s.seq && e.revision == s.revision && e.projection == s.projection && e.source == s.source
}

type settingsJournalTrim struct {
	newest  int64
	after   int64
	want    int64
	segment settingsJournalEdge
	first   settingsJournalEdge
	last    settingsJournalEdge
	next    settingsJournalEdge
}

func settingsJournalTrimError(err error) error {
	if err == nil || errors.Is(err, errSettingsJournalPruneProtected) || errors.Is(err, errSettingsJournalTrimUnproven) || sqlitePrimaryCode(err) != 0 ||
		errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return err
	}
	return fmt.Errorf("%w: %v", errSettingsJournalTrimUnproven, err)
}

func settingsJournalEdgeAt(ctx context.Context, q ledgerCtxQueryer, owner, run string, seq int64) (e settingsJournalEdge, err error) {
	rows, err := readLedgerJournalRows(ctx, q, nil, "settings_journal_boundaries", "owner_key = ? AND run_id = ? AND boundary_seq = ?", owner, run, seq)
	if err != nil {
		return e, err
	}
	if len(rows) != 1 {
		return e, fmt.Errorf("boundary %d is missing", seq)
	}
	for key, dst := range map[string]*int64{"boundary_seq": &e.seq, "segment_start_seq": &e.segment, "revision_seq": &e.revision, "extends_previous": &e.extends} {
		if *dst, err = ledgerJournalInt(rows[0], key); err != nil {
			return e, err
		}
	}
	for key, dst := range map[string]*string{"boundary_at": &e.at, "projection_digest": &e.projection, "source_commit": &e.source, "record_digest": &e.digest} {
		if *dst, err = ledgerJournalText(rows[0], key); err != nil {
			return e, err
		}
	}
	cash, ok := rows[0]["book_cash"].(float64)
	if !ok {
		return e, fmt.Errorf("boundary %d holds no readable cash", seq)
	}
	e.cash = settingsJournalFloat(cash)
	return e, nil
}

func newestSettingsJournalTrim(ctx context.Context, q ledgerCtxQueryer, owner, run string) (ledgerJournalRow, map[string]int64, error) {
	rows, err := readLedgerJournalRows(ctx, q, nil, "settings_journal_trims",
		"owner_key = ?1 AND run_id = ?2 AND last_boundary_seq = (SELECT MAX(last_boundary_seq) FROM settings_journal_trims WHERE owner_key = ?1 AND run_id = ?2)", owner, run)
	if err != nil || len(rows) == 0 {
		return nil, nil, err
	}
	seqs := map[string]int64{}
	for _, key := range []string{"segment_start_seq", "first_boundary_seq", "last_boundary_seq", "next_boundary_seq"} {
		if seqs[key], err = ledgerJournalInt(rows[0], key); err != nil {
			return nil, nil, err
		}
	}
	return rows[0], seqs, nil
}

func settingsJournalNewestWithin(ctx context.Context, q ledgerCtxQueryer, owner, run string, first, last int64) (int64, error) {
	var seq sql.NullInt64
	if err := q.QueryRowContext(ctx, `SELECT MAX(boundary_seq) FROM settings_journal_boundaries WHERE owner_key = ? AND run_id = ? AND boundary_seq BETWEEN ? AND ?`, owner, run, first, last).Scan(&seq); err != nil {
		return 0, fmt.Errorf("newest row of the range %d to %d: %w", first, last, err)
	}
	return seq.Int64, nil
}

func settingsJournalNextSegment(ctx context.Context, q ledgerCtxQueryer, owner, run string, end int64) (next int64, err error) {
	if err := q.QueryRowContext(ctx, `SELECT boundary_seq FROM settings_journal_boundaries WHERE owner_key = ? AND run_id = ? AND boundary_seq > ? ORDER BY boundary_seq LIMIT 1`, owner, run, end).Scan(&next); err != nil {
		return 0, fmt.Errorf("first boundary after %d: %w", end, err)
	}
	if next == end+1 {
		return next, nil
	}
	gaps, err := readLedgerJournalRows(ctx, q, nil, "settings_journal_gaps", "owner_key = ? AND run_id = ? AND last_boundary_seq = ?", owner, run, end)
	if err != nil {
		return 0, err
	}
	if len(gaps) == 0 {
		return 0, fmt.Errorf("no gap record explains the missing boundaries %d to %d", end+1, next-1)
	}
	return next, nil
}

func planSettingsJournalRemoval(ctx context.Context, q ledgerCtxQueryer, owner, run, currentRun string, cutoff time.Time, keep time.Duration) (settingsJournalPruneUnit, error) {
	u := settingsJournalPruneUnit{owner: owner, run: run}
	record, seqs, err := newestSettingsJournalTrim(ctx, q, owner, run)
	if err != nil {
		return u, settingsJournalTrimError(err)
	}
	if record != nil {
		u.first, u.last = seqs["first_boundary_seq"], seqs["last_boundary_seq"]
		if u.upto, err = settingsJournalNewestWithin(ctx, q, owner, run, u.first, u.last); err != nil {
			return u, err
		}
		if u.upto > 0 {
			u.recorded, u.trim = true, &settingsJournalTrim{newest: u.last}
			return u, nil
		}
	}
	whole, err := planSettingsJournalPrune(ctx, q, owner, run, currentRun, cutoff)
	if !errors.Is(err, errSettingsJournalPruneProtected) {
		return whole, err
	}
	u, err = planSettingsJournalTrim(ctx, q, owner, run, record, seqs, cutoff, keep)
	return u, settingsJournalTrimError(err)
}

func planSettingsJournalTrim(ctx context.Context, q ledgerCtxQueryer, owner, run string, record ledgerJournalRow, seqs map[string]int64, cutoff time.Time, keep time.Duration) (settingsJournalPruneUnit, error) {
	u := settingsJournalPruneUnit{owner: owner, run: run}
	var oldest, latest sql.NullInt64
	var pruned bool
	if err := q.QueryRowContext(ctx, `SELECT (SELECT MIN(boundary_seq) FROM settings_journal_boundaries WHERE owner_key = ?1 AND run_id = ?2),
		(SELECT MAX(boundary_seq) FROM settings_journal_boundaries WHERE owner_key = ?1 AND run_id = ?2),
		EXISTS (SELECT 1 FROM settings_journal_prunes WHERE owner_key = ?1 AND run_id = ?2)`, owner, run).Scan(&oldest, &latest, &pruned); err != nil {
		return u, fmt.Errorf("edges of run %s: %w", run, err)
	}
	if !oldest.Valid || pruned {
		return u, errSettingsJournalPruneProtected
	}
	t := &settingsJournalTrim{}
	var err error
	if t.segment, err = settingsJournalEdgeAt(ctx, q, owner, run, oldest.Int64); err != nil {
		return u, err
	}
	if !t.segment.starts() || t.segment.source == "" {
		return u, fmt.Errorf("the oldest boundary %d starts no proven segment", oldest.Int64)
	}
	start := t.segment
	if record != nil {
		t.newest = seqs["last_boundary_seq"]
	}
	if t.newest >= t.segment.seq {
		if seqs["segment_start_seq"] != t.segment.seq || seqs["first_boundary_seq"] <= t.segment.seq {
			return u, fmt.Errorf("the removed range %d to %d does not belong to segment %d", seqs["first_boundary_seq"], t.newest, t.segment.seq)
		}
		if start, err = settingsJournalEdgeAt(ctx, q, owner, run, seqs["next_boundary_seq"]); err != nil {
			return u, err
		}
		if start.seq != t.newest+1 || start.digest != record["next_boundary_digest"] || !start.continues(t.segment) {
			return u, fmt.Errorf("boundary %d does not continue the removed range", start.seq)
		}
		t.after = t.newest
	}
	type row struct {
		seq, segment int64
		at           time.Time
	}
	upTo := func(seq int64) (r row, err error) {
		var raw string
		if err := q.QueryRowContext(ctx, `SELECT boundary_seq, segment_start_seq, boundary_at FROM settings_journal_boundaries WHERE owner_key = ? AND run_id = ? AND boundary_seq <= ? ORDER BY boundary_seq DESC LIMIT 1`, owner, run, seq).Scan(&r.seq, &r.segment, &raw); err != nil {
			return r, fmt.Errorf("newest boundary up to %d: %w", seq, err)
		}
		r.at, err = time.Parse(time.RFC3339Nano, raw)
		return r, err
	}
	from, err := upTo(start.seq)
	if err != nil {
		return u, err
	}
	if !from.at.Before(cutoff) {
		return u, errSettingsJournalPruneProtected
	}
	newest := func(holds func(r row) bool) (row, error) {
		found, lo, hi := from, from.seq, latest.Int64
		for lo < hi {
			mid := lo + (hi-lo+1)/2
			r, err := upTo(mid)
			if err != nil {
				return r, err
			}
			if holds(r) {
				found, lo = r, mid
			} else {
				hi = r.seq - 1
			}
		}
		return found, nil
	}
	expired, err := newest(func(r row) bool { return r.at.Before(cutoff) })
	if err != nil {
		return u, err
	}
	end, err := newest(func(r row) bool { return r.segment == t.segment.seq })
	if err != nil {
		return u, err
	}
	whole, next := end.seq <= expired.seq && end.seq < latest.Int64, expired
	if whole {
		u.first, u.last = t.segment.seq, end.seq
		if next.seq, err = settingsJournalNextSegment(ctx, q, owner, run, end.seq); err != nil {
			return u, err
		}
		if next, err = upTo(next.seq); err != nil {
			return u, err
		}
	} else {
		u.first, u.last, end = max(start.seq, t.segment.seq+1), expired.seq-1, expired
	}
	times := []time.Time{from.at, end.at, expired.at}
	if next.at.Before(cutoff) {
		times = append(times, next.at)
	}
	slices.SortFunc(times, time.Time.Compare)
	if u.first > u.last || times[len(times)-1].Sub(times[0]) < keep {
		return u, errSettingsJournalPruneProtected
	}
	for _, edge := range []struct {
		seq int64
		dst *settingsJournalEdge
	}{{u.first, &t.first}, {u.last, &t.last}, {next.seq, &t.next}} {
		if *edge.dst, err = settingsJournalEdgeAt(ctx, q, owner, run, edge.seq); err != nil {
			return u, err
		}
	}
	if whole && !t.next.starts() || !whole && !t.next.continues(t.segment) {
		return u, fmt.Errorf("boundary %d does not follow the range %d to %d", t.next.seq, u.first, u.last)
	}
	t.want = u.first
	u.upto, u.firstAt, u.lastAt, u.trim = u.last, t.first.at, t.last.at, t
	return u, nil
}

func (u *settingsJournalPruneUnit) proveTrim(ctx context.Context, q ledgerCtxQueryer, from, to int64, cutoff time.Time) (n int64, err error) {
	defer func() { err = settingsJournalTrimError(err) }()
	t := u.trim
	limit := cutoff
	if u.first != t.segment.seq {
		if limit, err = time.Parse(time.RFC3339Nano, t.next.at); err != nil {
			return 0, err
		}
	}
	rows, err := q.QueryContext(ctx, `SELECT boundary_seq, segment_start_seq, revision_seq, extends_previous, projection_digest, source_commit, boundary_at
		FROM settings_journal_boundaries WHERE owner_key = ? AND run_id = ? AND boundary_seq BETWEEN ? AND ? ORDER BY boundary_seq`, u.owner, u.run, from, to)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	want := t.want
	for rows.Next() {
		var e settingsJournalEdge
		if err := rows.Scan(&e.seq, &e.segment, &e.revision, &e.extends, &e.projection, &e.source, &e.at); err != nil {
			return 0, err
		}
		if e.seq != want {
			return 0, fmt.Errorf("boundary %d follows where %d is due", e.seq, want)
		}
		want++
		if e.seq == t.segment.seq {
			if !e.starts() {
				return 0, fmt.Errorf("boundary %d starts no segment", e.seq)
			}
			want = max(want, t.after+1)
		} else if !e.continues(t.segment) {
			return 0, fmt.Errorf("boundary %d does not continue segment %d", e.seq, t.segment.seq)
		}
		at, err := time.Parse(time.RFC3339Nano, e.at)
		if err != nil {
			return 0, err
		}
		if !at.Before(cutoff) || at.After(limit) {
			return 0, errSettingsJournalPruneProtected
		}
		n++
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if to == u.last && want != u.last+1 {
		return 0, fmt.Errorf("the range ends at boundary %d, %d is due", want-1, u.last)
	}
	t.want = want
	return n, nil
}

func checkSettingsJournalTrim(ctx context.Context, tx *sql.Tx, u settingsJournalPruneUnit, cutoff time.Time) error {
	record, seqs, err := newestSettingsJournalTrim(ctx, tx, u.owner, u.run)
	if err != nil {
		return settingsJournalTrimError(err)
	}
	changed := fmt.Errorf("%w: run %s of owner %s changed during the pass", errSettingsJournalTrimUnproven, u.run, u.owner)
	if u.recorded {
		upto, err := settingsJournalNewestWithin(ctx, tx, u.owner, u.run, u.first, u.last)
		if err != nil {
			return err
		}
		if record == nil || seqs["first_boundary_seq"] != u.first || seqs["last_boundary_seq"] != u.last || upto > u.upto {
			return changed
		}
		return nil
	}
	if record != nil && seqs["last_boundary_seq"] != u.trim.newest || record == nil && u.trim.newest != 0 {
		return changed
	}
	for _, want := range []settingsJournalEdge{u.trim.segment, u.trim.first, u.trim.last, u.trim.next} {
		got, err := settingsJournalEdgeAt(ctx, tx, u.owner, u.run, want.seq)
		if err != nil {
			return settingsJournalTrimError(err)
		}
		if got != want {
			return changed
		}
	}
	old, err := settingsJournalOlder(u.lastAt, cutoff)
	if err != nil {
		return settingsJournalTrimError(err)
	}
	if !old {
		return errSettingsJournalPruneProtected
	}
	return nil
}

func settingsJournalTrimRow(u settingsJournalPruneUnit, currentRun string, cutoff time.Time) settingsJournalRow {
	t := u.trim
	return newSettingsJournalRow("settings_journal_trims", map[string]interface{}{
		"owner_key": u.owner, "run_id": u.run, "segment_start_seq": t.segment.seq, "first_boundary_seq": u.first, "last_boundary_seq": u.last,
		"boundaries": u.removes("settings_journal_boundaries"), "control_spans": u.removes("settings_journal_control_spans"), "engine_spans": u.removes("settings_journal_engine_spans"),
		"first_boundary_at": t.first.at, "first_book_cash": t.first.cash, "last_boundary_at": t.last.at, "last_book_cash": t.last.cash,
		"last_boundary_digest": t.last.digest, "next_boundary_seq": t.next.seq, "next_boundary_at": t.next.at, "next_boundary_digest": t.next.digest,
		"cutoff": formatTime(cutoff), "trimmed_at": formatTime(settingsJournalNow()), "trimmed_by_run": currentRun,
	})
}
