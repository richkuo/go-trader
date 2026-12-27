package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"
	"time"
)

const (
	settingsJournalDefaultRetentionDays = 30
	settingsGapRetentionPruned          = "retention_pruned"
	settingsJournalPruneEndedWAL        = "wal_limit"
	settingsJournalPruneEndedShutdown   = "shutdown"
)

type settingsJournalPruneLimits struct {
	first      time.Duration
	every      time.Duration
	pause      time.Duration
	hold       time.Duration
	fast       time.Duration
	read       time.Duration
	fastRead   time.Duration
	yield      time.Duration
	startBatch int64
	minBatch   int64
	maxBatch   int64
	startCount int64
	minCount   int64
	walGrowth  int64
}

var settingsJournalPruneTuning = settingsJournalPruneLimits{
	first: time.Minute, every: time.Hour, pause: time.Second, hold: 250 * time.Millisecond,
	fast: 50 * time.Millisecond, read: settingsJournalReadTimeout, fastRead: settingsJournalReadTimeout / 4, yield: 5 * time.Second,
	startBatch: 64, minBatch: 4, maxBatch: 256, startCount: 16384, minCount: 256, walGrowth: 32 << 20,
}

var settingsJournalPruneTables = []settingsJournalTableSpec{
	{
		name: "settings_journal_prunes",
		ddl: `CREATE TABLE IF NOT EXISTS settings_journal_prunes (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    owner_key TEXT NOT NULL,
    run_id TEXT NOT NULL,
    first_boundary_seq INTEGER NOT NULL,
    last_boundary_seq INTEGER NOT NULL,
    boundaries INTEGER NOT NULL,
    control_spans INTEGER NOT NULL,
    engine_spans INTEGER NOT NULL,
    first_boundary_at TEXT NOT NULL,
    last_boundary_at TEXT NOT NULL,
    cutoff TEXT NOT NULL,
    pruned_at TEXT NOT NULL,
    pruned_by_run TEXT NOT NULL,
    record_digest TEXT NOT NULL,
    UNIQUE(owner_key, run_id)
)`,
		key: []string{"owner_key", "run_id"},
		columns: []string{"owner_key", "run_id", "first_boundary_seq", "last_boundary_seq", "boundaries", "control_spans",
			"engine_spans", "first_boundary_at", "last_boundary_at", "cutoff", "pruned_at", "pruned_by_run", "record_digest"},
	},
}

var settingsJournalPrunableTables = []string{"settings_journal_control_spans", "settings_journal_engine_spans", "settings_journal_boundaries"}

func settingsJournalPruneTriggerNames() []string {
	return settingsJournalTriggerNamesFor(settingsJournalPruneTables)
}

func validateSettingsJournalPruneSchemaTx(ctx context.Context, q settingsJournalQueryer) error {
	return validateSettingsJournalTablesTx(ctx, q, settingsJournalPruneTables, settingsJournalPruneTriggerNames())
}

func (c *Config) settingsJournalRetentionDays() int {
	if c == nil || c.SettingsJournalRetentionDays == nil || *c.SettingsJournalRetentionDays == 0 {
		return settingsJournalDefaultRetentionDays
	}
	return *c.SettingsJournalRetentionDays
}

func settingsJournalRetentionRaw(c *Config) string {
	if c == nil || c.SettingsJournalRetentionDays == nil {
		return "absent"
	}
	return fmt.Sprintf("%d", *c.SettingsJournalRetentionDays)
}

func validateSettingsJournalConfig(c *Config) []string {
	if c == nil || c.SettingsJournalRetentionDays == nil {
		return nil
	}
	if v := *c.SettingsJournalRetentionDays; v < 0 || v > regimeHistoryMaxRetentionDays {
		return []string{fmt.Sprintf("settings_journal_retention_days must be between 0 and %d (0 selects %d days), got %d", regimeHistoryMaxRetentionDays, settingsJournalDefaultRetentionDays, v)}
	}
	return nil
}

type settingsJournalPruneGate struct {
	life    context.Context
	halt    context.CancelFunc
	mu      sync.Mutex
	blocked time.Time
	cancel  context.CancelFunc
	yielded bool
}

func (g *settingsJournalPruneGate) yield(d time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.blocked = time.Now().Add(d)
	if g.cancel != nil {
		g.yielded = true
		g.cancel()
	}
}

func (g *settingsJournalPruneGate) resume() {
	g.mu.Lock()
	g.blocked = time.Time{}
	g.mu.Unlock()
}

func (g *settingsJournalPruneGate) begin() (context.Context, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.life.Err() != nil || time.Now().Before(g.blocked) {
		return nil, false
	}
	ctx, cancel := context.WithCancel(g.life)
	g.cancel = cancel
	g.yielded = false
	return ctx, true
}

func (g *settingsJournalPruneGate) end() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.cancel()
	g.cancel = nil
	return g.yielded
}

type settingsJournalPruneStatus struct {
	At            string `json:"at,omitempty"`
	Running       bool   `json:"running,omitempty"`
	Cutoff        string `json:"cutoff"`
	RunID         string `json:"run_id"`
	OwnerRuns     int64  `json:"owner_runs"`
	SkippedRuns   int64  `json:"skipped_owner_runs"`
	Boundaries    int64  `json:"boundaries"`
	ControlSpans  int64  `json:"control_spans"`
	EngineSpans   int64  `json:"engine_spans"`
	LongestHoldMS int64  `json:"longest_hold_ms"`
	LongestReadMS int64  `json:"longest_read_ms"`
	Ended         string `json:"ended,omitempty"`
	Error         string `json:"error,omitempty"`
}

type settingsJournalPruneUnit struct {
	owner    string
	run      string
	first    int64
	last     int64
	upto     int64
	firstAt  string
	lastAt   string
	rows     [3]int64
	table    int
	counted  int64
	recorded bool
}

func (u *settingsJournalPruneUnit) totalled() bool {
	return u.recorded || u.table == len(settingsJournalPrunableTables)
}

type settingsJournalPruneFile struct {
	jf       *settingsJournalFile
	cutoff   time.Time
	nextID   int64
	run      string
	owners   []string
	unit     *settingsJournalPruneUnit
	batch    int64
	count    int64
	skipped  error
	walStart int64
	out      settingsJournalPruneStatus
}

type settingsJournalPruner struct {
	j      *settingsJournal
	limits settingsJournalPruneLimits
	next   time.Time
	roles  []storageRole
	cutoff time.Time
	file   *settingsJournalPruneFile
}

func newSettingsJournalPruner(j *settingsJournal) *settingsJournalPruner {
	return &settingsJournalPruner{j: j, limits: j.pruneLimits, next: time.Now().Add(j.pruneLimits.first)}
}

func (j *settingsJournal) startRetention(days int) {
	if j != nil {
		j.retentionDays.Store(int64(days))
	}
}

func (j *settingsJournal) lastPrune(role storageRole) *settingsJournalPruneStatus {
	j.vmu.Lock()
	defer j.vmu.Unlock()
	if s, ok := j.pruned[role]; ok {
		return &s
	}
	return nil
}

func (p *settingsJournalPruner) step() (wait time.Duration) {
	defer func() {
		if r := recover(); r != nil {
			p.endFile(fmt.Errorf("prune panic: %v", r))
			wait = p.limits.pause
		}
	}()
	life := p.j.pruneGate.life
	if life.Err() != nil {
		p.endFile(nil)
		return p.limits.every
	}
	days := p.j.retentionDays.Load()
	if days <= 0 {
		return p.limits.first
	}
	if p.file == nil && len(p.roles) == 0 {
		if d := time.Until(p.next); d > 0 {
			return d
		}
		p.next = time.Now().Add(p.limits.every)
		p.cutoff = settingsJournalNow().AddDate(0, 0, -int(days))
		p.roles = append([]storageRole(nil), p.j.order...)
	}
	if p.file == nil {
		role := p.roles[0]
		p.roles = p.roles[1:]
		if jf := p.j.files[role]; jf != nil && jf.available {
			p.file = &settingsJournalPruneFile{jf: jf, cutoff: p.cutoff, batch: p.limits.startBatch, count: p.limits.startCount, walStart: jf.walSize(),
				out: settingsJournalPruneStatus{Cutoff: formatTime(p.cutoff), RunID: p.j.runID, Running: true}}
		}
		return 0
	}
	f := p.file
	switch {
	case f.unit != nil && !f.unit.totalled():
		p.total(life, f)
	case f.unit != nil:
		return p.batch(life, f)
	case len(f.owners) > 0:
		p.plan(life, f)
	default:
		if more, err := f.discover(life, p.j.runID, p.limits.read); err != nil || !more {
			p.endFile(err)
		}
	}
	return 0
}

func (p *settingsJournalPruner) endFile(err error) {
	f := p.file
	p.file = nil
	if f == nil {
		return
	}
	f.out.At = formatTime(settingsJournalNow())
	f.out.Running = false
	if p.j.pruneGate.life.Err() != nil {
		f.out.Ended = settingsJournalPruneEndedShutdown
		err = nil
	}
	if err != nil {
		f.out.Error = err.Error()
		fmt.Fprintf(os.Stderr, "[settings-journal] WARN: %s retention pass stopped (%v); its transaction rolled back, trading is unaffected and the next pass tries again\n", f.jf.role, err)
	} else if f.out.Boundaries > 0 {
		fmt.Printf("[settings-journal] %s retention removed %d boundaries, %d control spans and %d engine spans older than %s (longest hold %d ms)\n", f.jf.role, f.out.Boundaries, f.out.ControlSpans, f.out.EngineSpans, f.out.Cutoff, f.out.LongestHoldMS)
	}
	if f.out.SkippedRuns > 0 {
		fmt.Fprintf(os.Stderr, "[settings-journal] WARN: %s retention skipped %d finished owner runs that are too slow to read (first: %v); the next pass tries them again\n", f.jf.role, f.out.SkippedRuns, f.skipped)
	}
	p.publish(f)
}

func (p *settingsJournalPruner) publish(f *settingsJournalPruneFile) {
	p.j.vmu.Lock()
	defer p.j.vmu.Unlock()
	p.j.pruned[f.jf.role] = f.out
}

func (p *settingsJournalPruner) noteRead(f *settingsJournalPruneFile, began time.Time) time.Duration {
	took := time.Since(began)
	f.out.LongestReadMS = max(f.out.LongestReadMS, took.Milliseconds())
	return took
}

func (p *settingsJournalPruner) skip(life context.Context, f *settingsJournalPruneFile, owner string, err error) {
	if life.Err() != nil || !errors.Is(err, context.DeadlineExceeded) {
		p.endFile(err)
		return
	}
	f.unit = nil
	f.out.SkippedRuns++
	if f.skipped == nil {
		f.skipped = fmt.Errorf("run %s of owner %s: %w", f.run, owner, err)
	}
	p.publish(f)
}

func (p *settingsJournalPruner) plan(life context.Context, f *settingsJournalPruneFile) {
	owner := f.owners[0]
	f.owners = f.owners[1:]
	ctx, cancel, err := f.jf.readCtxWithin(life, p.limits.read)
	if err != nil {
		p.endFile(err)
		return
	}
	defer cancel()
	began := time.Now()
	u, err := planSettingsJournalPrune(ctx, f.jf.db, owner, f.run, p.j.runID, f.cutoff)
	p.noteRead(f, began)
	switch {
	case err == nil:
		u.counted = u.first - 1
		f.unit = &u
	case errors.Is(err, errSettingsJournalPruneProtected):
	default:
		p.skip(life, f, owner, settingsJournalReadError(ctx, err))
	}
}

func (p *settingsJournalPruner) total(life context.Context, f *settingsJournalPruneFile) {
	u := f.unit
	span := min(f.count, u.last-u.counted)
	table := settingsJournalPrunableTables[u.table]
	ctx, cancel, err := f.jf.readCtxWithin(life, p.limits.read)
	if err != nil {
		p.endFile(err)
		return
	}
	defer cancel()
	began := time.Now()
	var n int64
	err = f.jf.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+table+` WHERE owner_key = ? AND run_id = ? AND boundary_seq BETWEEN ? AND ?`,
		u.owner, u.run, u.counted+1, u.counted+span).Scan(&n)
	took := p.noteRead(f, began)
	if err != nil {
		err = settingsJournalReadError(ctx, fmt.Errorf("total %s: %w", table, err))
		if life.Err() == nil && errors.Is(err, context.DeadlineExceeded) && span > p.limits.minCount {
			f.count = max(p.limits.minCount, span/2)
			return
		}
		p.skip(life, f, u.owner, err)
		return
	}
	u.rows[u.table] += n
	u.counted += span
	if u.counted == u.last {
		u.table++
		u.counted = u.first - 1
	}
	if took <= p.limits.fastRead {
		f.count = min(p.limits.startCount, f.count*2)
	}
}

func (p *settingsJournalPruner) batch(life context.Context, f *settingsJournalPruneFile) time.Duration {
	u := f.unit
	from := max(u.first, u.upto-f.batch+1)
	began := time.Now()
	err := f.jf.warmPruneRows(life, u, from, p.limits.read)
	read := p.noteRead(f, began)
	if err != nil {
		if rows := u.upto - from + 1; life.Err() == nil && errors.Is(err, context.DeadlineExceeded) && rows > p.limits.minBatch {
			f.batch = max(p.limits.minBatch, rows/2)
			return p.limits.pause
		}
		p.endFile(err)
		return 0
	}
	ctx, ok := p.j.pruneGate.begin()
	if !ok {
		return p.limits.pause
	}
	removed, hold, err := f.jf.pruneBatch(ctx, p.j.runID, *u, from, f.cutoff, p.limits.hold)
	yielded := p.j.pruneGate.end()
	f.out.LongestHoldMS = max(f.out.LongestHoldMS, hold.Milliseconds())
	switch {
	case err == nil:
	case life.Err() != nil:
		p.endFile(err)
		return 0
	case yielded || errors.Is(err, errSettingsJournalPruneBusy):
		return p.limits.pause
	case errors.Is(err, context.DeadlineExceeded) && f.batch > p.limits.minBatch:
		f.batch = max(p.limits.minBatch, f.batch/2)
		return p.limits.pause
	case errors.Is(err, errSettingsJournalPruneProtected):
		f.unit = nil
		return p.limits.pause
	default:
		p.endFile(err)
		return 0
	}
	f.out.ControlSpans += removed[0]
	f.out.EngineSpans += removed[1]
	f.out.Boundaries += removed[2]
	u.recorded = true
	u.upto = from - 1
	if u.upto < u.first {
		f.unit = nil
		f.out.OwnerRuns++
	}
	if hold <= p.limits.fast && read <= p.limits.fastRead {
		f.batch = min(p.limits.maxBatch, f.batch*2)
	}
	if f.jf.walSize()-f.walStart > p.limits.walGrowth {
		f.out.Ended = settingsJournalPruneEndedWAL
		p.endFile(nil)
		return 0
	}
	p.publish(f)
	return p.limits.pause
}

var (
	errSettingsJournalPruneBusy      = errors.New("the state file connection is busy")
	errSettingsJournalPruneProtected = errors.New("the run is protected from retention")
)

func (jf *settingsJournalFile) walSize() int64 {
	info, err := os.Stat(jf.path + "-wal")
	if err != nil {
		return 0
	}
	return info.Size()
}

func (f *settingsJournalPruneFile) discover(life context.Context, currentRun string, limit time.Duration) (bool, error) {
	ctx, cancel, err := f.jf.readCtxWithin(life, limit)
	if err != nil {
		return false, err
	}
	defer cancel()
	probe := func(id int64) (gotID int64, run, at string, err error) {
		err = f.jf.db.QueryRowContext(ctx, `SELECT id, run_id, boundary_at FROM settings_journal_boundaries WHERE id >= ? ORDER BY id LIMIT 1`, id).Scan(&gotID, &run, &at)
		return
	}
	start, run, at, err := probe(f.nextID)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && run == currentRun) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("find the oldest run: %w", err)
	}
	var top int64
	if err := f.jf.db.QueryRowContext(ctx, `SELECT id FROM settings_journal_boundaries ORDER BY id DESC LIMIT 1`).Scan(&top); err != nil {
		return false, fmt.Errorf("find the newest boundary: %w", err)
	}
	end, lo, hi := start, start+1, top
	for lo <= hi {
		mid := lo + (hi-lo)/2
		id, r, a, err := probe(mid)
		if err != nil {
			return false, fmt.Errorf("find the end of run %s: %w", run, err)
		}
		if r == run {
			end, at, lo = id, a, id+1
		} else {
			hi = mid - 1
		}
	}
	f.nextID = end + 1
	if old, err := settingsJournalOlder(at, f.cutoff); err != nil || !old {
		return false, err
	}
	owners, err := f.jf.db.QueryContext(ctx, `SELECT owner_key FROM settings_journal_owners ORDER BY owner_key`)
	if err != nil {
		return false, fmt.Errorf("list journal owners: %w", err)
	}
	defer owners.Close()
	for owners.Next() {
		var k string
		if err := owners.Scan(&k); err != nil {
			return false, fmt.Errorf("list journal owners: %w", err)
		}
		f.owners = append(f.owners, k)
	}
	f.run = run
	return true, owners.Err()
}

func settingsJournalOlder(at string, cutoff time.Time) (bool, error) {
	ts, err := time.Parse(time.RFC3339Nano, at)
	if err != nil {
		return false, fmt.Errorf("boundary time %q: %w", at, err)
	}
	return ts.Before(cutoff), nil
}

type settingsJournalRowQueryer interface {
	QueryRowContext(ctx context.Context, query string, args ...interface{}) *sql.Row
}

func planSettingsJournalPrune(ctx context.Context, q settingsJournalRowQueryer, owner, run, currentRun string, cutoff time.Time) (settingsJournalPruneUnit, error) {
	u := settingsJournalPruneUnit{owner: owner, run: run}
	var lastID int64
	if run == currentRun {
		return u, errSettingsJournalPruneProtected
	}
	edge := `SELECT id, boundary_seq, boundary_at FROM settings_journal_boundaries WHERE owner_key = ? AND run_id = ? ORDER BY boundary_seq `
	err := q.QueryRowContext(ctx, edge+"DESC LIMIT 1", owner, run).Scan(&lastID, &u.last, &u.lastAt)
	if errors.Is(err, sql.ErrNoRows) {
		return u, errSettingsJournalPruneProtected
	}
	if err != nil {
		return u, fmt.Errorf("last boundary of run %s: %w", run, err)
	}
	var firstID int64
	if err := q.QueryRowContext(ctx, edge+"ASC LIMIT 1", owner, run).Scan(&firstID, &u.first, &u.firstAt); err != nil {
		return u, fmt.Errorf("first boundary of run %s: %w", run, err)
	}
	u.upto = u.last
	old, err := settingsJournalOlder(u.lastAt, cutoff)
	if err != nil {
		return u, err
	}
	if !old {
		return u, errSettingsJournalPruneProtected
	}
	var superseded bool
	if err := q.QueryRowContext(ctx, `SELECT CASE
		WHEN EXISTS (SELECT 1 FROM settings_journal_owner_events WHERE owner_key = ?1 AND event = 'retired') THEN 1
		WHEN EXISTS (SELECT 1 FROM settings_journal_boundaries WHERE owner_key = ?1 AND run_id > ?2 AND id > ?3) THEN 1
		ELSE EXISTS (SELECT 1 FROM settings_journal_boundaries WHERE owner_key = ?1 AND run_id < ?2 AND id > ?3) END`, owner, run, lastID).Scan(&superseded); err != nil {
		return u, fmt.Errorf("later run of owner %s: %w", owner, err)
	}
	if !superseded {
		return u, errSettingsJournalPruneProtected
	}
	var recorded int
	err = q.QueryRowContext(ctx, `SELECT 1 FROM settings_journal_prunes WHERE owner_key = ? AND run_id = ?`, owner, run).Scan(&recorded)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return u, fmt.Errorf("prune record of run %s: %w", run, err)
	}
	u.recorded = recorded == 1
	return u, nil
}

func (jf *settingsJournalFile) warmPruneRows(life context.Context, u *settingsJournalPruneUnit, from int64, limit time.Duration) error {
	ctx, cancel, err := jf.readCtxWithin(life, limit)
	if err != nil {
		return err
	}
	defer cancel()
	for _, table := range settingsJournalPrunableTables {
		var bytes sql.NullInt64
		if err := jf.db.QueryRowContext(ctx, `SELECT SUM(LENGTH(record_digest)) FROM `+table+` WHERE owner_key = ? AND run_id = ? AND boundary_seq BETWEEN ? AND ?`,
			u.owner, u.run, from, u.upto).Scan(&bytes); err != nil {
			return settingsJournalReadError(ctx, fmt.Errorf("read rows before removal: %w", err))
		}
	}
	return nil
}

func (jf *settingsJournalFile) pruneBatch(gate context.Context, currentRun string, u settingsJournalPruneUnit, from int64, cutoff time.Time, limit time.Duration) (removed [3]int64, hold time.Duration, err error) {
	conn, release, err := borrowSettingsJournalWriter(gate, jf.writer, limit)
	if err != nil {
		return removed, 0, errors.Join(errSettingsJournalPruneBusy, err)
	}
	borrowed := time.Now()
	defer func() {
		release()
		hold = time.Since(borrowed)
	}()
	jf.writeMu.Lock()
	defer jf.writeMu.Unlock()
	ctx, cancel := context.WithTimeout(gate, limit)
	defer cancel()
	defer func() {
		if err != nil && ctx.Err() != nil {
			err = errors.Join(ctx.Err(), err)
		}
	}()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return removed, 0, fmt.Errorf("begin retention batch: %w", err)
	}
	defer tx.Rollback()
	now, err := planSettingsJournalPrune(ctx, tx, u.owner, u.run, currentRun, cutoff)
	if err != nil {
		return removed, 0, err
	}
	if now.upto > u.upto || now.first != u.first || now.recorded != u.recorded {
		return removed, 0, fmt.Errorf("run %s of owner %s changed during the pass", u.run, u.owner)
	}
	if !u.recorded {
		if err := recordSettingsJournalPrune(ctx, tx, jf.role, currentRun, u, cutoff); err != nil {
			return removed, 0, err
		}
	}
	args := []interface{}{u.owner, u.run, from, u.upto}
	const span = ` WHERE owner_key = ? AND run_id = ? AND boundary_seq BETWEEN ? AND ?`
	for i, table := range settingsJournalPrunableTables {
		var want int64
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+table+span, args...).Scan(&want); err != nil {
			return removed, 0, fmt.Errorf("total %s: %w", table, err)
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM `+table+span, args...)
		if err != nil {
			return removed, 0, fmt.Errorf("remove from %s: %w", table, err)
		}
		if removed[i], err = res.RowsAffected(); err != nil || removed[i] != want {
			return removed, 0, fmt.Errorf("remove from %s: %d rows went, %d expected (%v)", table, removed[i], want, err)
		}
	}
	if err := settingsJournalFault("prune_batch", jf.role); err != nil {
		return removed, 0, err
	}
	if err := tx.Commit(); err != nil {
		return removed, 0, fmt.Errorf("commit retention batch: %w", err)
	}
	return removed, 0, nil
}

func recordSettingsJournalPrune(ctx context.Context, tx *sql.Tx, role storageRole, currentRun string, u settingsJournalPruneUnit, cutoff time.Time) error {
	var gap int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(gap_seq), 0) + 1 FROM settings_journal_gaps WHERE owner_key = ? AND run_id = ?`, u.owner, u.run).Scan(&gap); err != nil {
		return fmt.Errorf("next gap of run %s: %w", u.run, err)
	}
	rows := []settingsJournalRow{
		newSettingsJournalRow("settings_journal_prunes", map[string]interface{}{
			"owner_key": u.owner, "run_id": u.run, "first_boundary_seq": u.first, "last_boundary_seq": u.last,
			"boundaries":        u.rows[slices.Index(settingsJournalPrunableTables, "settings_journal_boundaries")],
			"control_spans":     u.rows[slices.Index(settingsJournalPrunableTables, "settings_journal_control_spans")],
			"engine_spans":      u.rows[slices.Index(settingsJournalPrunableTables, "settings_journal_engine_spans")],
			"first_boundary_at": u.firstAt, "last_boundary_at": u.lastAt, "cutoff": formatTime(cutoff),
			"pruned_at": formatTime(settingsJournalNow()), "pruned_by_run": currentRun,
		}),
		newSettingsJournalRow("settings_journal_gaps", map[string]interface{}{
			"owner_key": u.owner, "run_id": u.run, "gap_seq": gap, "at": u.lastAt, "reason": settingsGapRetentionPruned,
			"last_boundary_seq": u.last, "detail": fmt.Sprintf("retention removes boundaries %d to %d (%s to %s)", u.first, u.last, u.firstAt, u.lastAt),
		}),
	}
	for _, r := range rows {
		if err := insertSettingsJournalRow(ctx, tx, role, r); err != nil {
			return err
		}
	}
	return nil
}
