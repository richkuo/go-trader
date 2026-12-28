package main

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const sjScaleEnv = "GO_TRADER_JOURNAL_PRUNE_SCALE"

func sjPruneLimits(t *testing.T, mutate func(l *settingsJournalPruneLimits)) {
	t.Helper()
	prev := settingsJournalPruneTuning
	next := prev
	next.first, next.pause = time.Millisecond, time.Millisecond
	next.startBatch, next.minBatch, next.maxBatch = 4, 4, 8
	if mutate != nil {
		mutate(&next)
	}
	settingsJournalPruneTuning = next
	t.Cleanup(func() { settingsJournalPruneTuning = prev })
}

func sjPrune(t *testing.T, h *sjHarness, days int) map[storageRole]settingsJournalPruneStatus {
	t.Helper()
	h.j.startRetention(days)
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		out := map[storageRole]settingsJournalPruneStatus{}
		for _, role := range h.store.order {
			if s := h.j.lastPrune(role); s != nil && !s.Running {
				out[role] = *s
			}
		}
		if len(out) == len(h.store.order) {
			return out
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatal("the retention pass did not finish")
	return nil
}

func sjPruned(h *sjHarness) bool {
	s := h.j.lastPrune(storageRolePrimary)
	return s != nil && !s.Running
}

func sjRunRows(t *testing.T, path, table, id, run string) int {
	t.Helper()
	var n int
	if err := sjOpenJournal(t, path).QueryRow(`SELECT COUNT(*) FROM `+table+` WHERE run_id = ? AND owner_key IN (SELECT owner_key FROM settings_journal_owners WHERE storage_strategy_id = ?)`, run, id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

type sjAged struct {
	dir, cfgPath, db string
	clk              *lvClock
	oldRun, midRun   string
	oldRows          map[string]int
}

func sjAgedFile(t *testing.T, oldCycles int) *sjAged {
	t.Helper()
	sjSetSource(t, sjTestCommit)
	sjCoalesce(t, 0)
	a := &sjAged{dir: t.TempDir(), clk: lvUseClock(t, "2026-01-01T00:00:00Z"), oldRows: map[string]int{}}
	a.cfgPath, a.db = filepath.Join(a.dir, "config.json"), filepath.Join(a.dir, "state.db")
	write := func(capital float64, ids ...string) {
		var scs []map[string]interface{}
		for _, id := range ids {
			scs = append(scs, sjStrategy(id, capital, nil))
		}
		sjWriteConfig(t, a.cfgPath, a.dir, nil, scs...)
	}
	run := func(start string, cycles int, mid func(h *sjHarness), due ...string) string {
		at := lvAt(start)
		a.clk.ns.Store(at.UnixNano())
		h := sjStart(t, a.dir, a.cfgPath)
		h.observe = true
		for i := 0; i < cycles; i++ {
			at = at.Add(time.Minute)
			a.clk.ns.Store(at.UnixNano())
			if i == cycles/2 && mid != nil {
				mid(h)
			}
			h.runCycle(due...)
		}
		h.stop()
		return h.j.runID
	}
	write(1000, "hl-ev", "hl-gone", "hl-idle")
	a.oldRun = run("2026-01-01T00:00:00Z", oldCycles, func(h *sjHarness) {
		h.engine = strategyEngineGo
		if err := h.reload(func(string) { write(1500, "hl-ev", "hl-gone", "hl-idle") }); err != nil {
			t.Fatal(err)
		}
	})
	write(1500, "hl-ev", "hl-idle")
	a.midRun = run("2026-02-10T00:00:00Z", 6, nil, "hl-ev")
	for _, id := range []string{"hl-ev", "hl-gone", "hl-idle"} {
		a.oldRows[id] = sjRunRows(t, a.db, "settings_journal_boundaries", id, a.oldRun)
	}
	a.clk.set("2026-02-20T00:00:00Z")
	return a
}

func (a *sjAged) start(t *testing.T) *sjHarness {
	t.Helper()
	h := sjStart(t, a.dir, a.cfgPath)
	h.observe = true
	return h
}

func TestSettingsJournalRetentionRemovesFinishedRuns(t *testing.T) {
	sjPruneLimits(t, nil)
	a := sjAgedFile(t, 30)
	var crossing int
	if err := sjOpenJournal(t, a.db).QueryRow(`SELECT COUNT(*) FROM settings_journal_engine_spans e JOIN settings_journal_boundaries b USING (owner_key, run_id, boundary_seq)
		WHERE e.run_id = ? AND e.chain_start_seq < b.segment_start_seq`, a.oldRun).Scan(&crossing); err != nil {
		t.Fatal(err)
	}
	if crossing == 0 {
		t.Fatal("the fixture must hold an engine chain that continues across a segment break")
	}

	var batches atomic.Int32
	prev := settingsJournalFault
	settingsJournalFault = func(point string, role storageRole) error {
		if point == "prune_batch" && batches.Add(1) == 3 {
			return errors.New("injected retention failure")
		}
		return nil
	}
	t.Cleanup(func() { settingsJournalFault = prev })
	h := a.start(t)
	h.runCycle("hl-ev")
	got := sjPrune(t, h, 30)[storageRolePrimary]
	if got.Error == "" || got.Boundaries == 0 {
		t.Fatalf("the injected failure must stop the pass after some batches, got %+v", got)
	}
	h.j.startRetention(0)
	left := sjRunRows(t, a.db, "settings_journal_boundaries", "hl-ev", a.oldRun)
	if left == 0 || left != a.oldRows["hl-ev"]-int(got.Boundaries) {
		t.Fatalf("a failed batch must keep its rows, %d left of %d after %d were removed", left, a.oldRows["hl-ev"], got.Boundaries)
	}
	for _, table := range sjGrowthTables[1:] {
		if n := sjRunRows(t, a.db, table, "hl-ev", a.oldRun); n != left {
			t.Fatalf("each boundary must keep its spans, %s holds %d rows for %d boundaries", table, n, left)
		}
	}
	sjRequireValidEvidence(t, h, a.cfgPath, "hl-ev", "hl-idle")
	h.stop()

	h = a.start(t)
	defer h.stop()
	h.runCycle("hl-ev")
	got = sjPrune(t, h, 30)[storageRolePrimary]
	if got.Error != "" || got.OwnerRuns != 2 {
		t.Fatalf("the next process must finish the partly removed run and the retired owner, got %+v", got)
	}
	for _, table := range sjGrowthTables {
		for _, id := range []string{"hl-ev", "hl-gone"} {
			if n := sjRunRows(t, a.db, table, id, a.oldRun); n != 0 {
				t.Fatalf("%s: %d rows of the old run remain in %s", id, n, table)
			}
		}
		if n := sjRunRows(t, a.db, table, "hl-idle", a.oldRun); n != a.oldRows["hl-idle"] {
			t.Fatalf("an active owner keeps its only run, %s holds %d of %d", table, n, a.oldRows["hl-idle"])
		}
		if n := sjRunRows(t, a.db, table, "hl-ev", a.midRun); n != 6 {
			t.Fatalf("a run inside the retention period must stay, %s holds %d", table, n)
		}
	}
	sjRequireValidEvidence(t, h, a.cfgPath, "hl-ev", "hl-idle")

	db := sjOpenJournal(t, a.db)
	for _, q := range []string{`SELECT COUNT(*) FROM settings_journal_prunes`, `SELECT COUNT(*) FROM settings_journal_gaps WHERE reason = 'retention_pruned'`} {
		var n int
		if err := db.QueryRow(q).Scan(&n); err != nil || n != 2 {
			t.Fatalf("each removed owner run must leave one record: %s gave %d (%v)", q, n, err)
		}
	}
	if view := h.j.strategyView("hl-ev"); view.LastGap == nil || view.LastGap.Cause != settingsJournalCauseShutdown {
		t.Fatalf("a retention record must not hide the restart cause, got %+v", view.LastGap)
	}
	hist, code, why := h.j.history("hl-ev", 50)
	if code != http.StatusOK || hist.Pruned == "" {
		t.Fatalf("the history must show how far retention removed rows, got %d %s %+v", code, why, hist)
	}
	st := h.j.status()
	if st.RetentionDays != 30 || st.Files[0].LastPrune == nil || st.Files[0].LastPrune.OwnerRuns != 2 {
		t.Fatalf("status must show the retention period and the last pass, got %+v", st)
	}
	raw, err := openStateDBInspect(a.db)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	insp := inspectSettingsJournalPair(raw, h.store.JournalLayout(), storageRolePrimary, nil)
	if insp.Retention != "present" || insp.Pruned == nil || insp.Pruned.OwnerRuns != 2 || insp.Pruned.Boundaries != int64(a.oldRows["hl-ev"]+a.oldRows["hl-gone"]) {
		t.Fatalf("storage-inspect must report the removed totals, got %s %+v", insp.Retention, insp.Pruned)
	}
	if text := strings.Join(formatSettingsJournalInspection(&insp), "\n"); !strings.Contains(text, "retention removed: owner_runs=2") {
		t.Fatalf("storage-inspect text must show the removed totals:\n%s", text)
	}
}

func TestSettingsJournalDeleteGuardMigratesOnce(t *testing.T) {
	a := sjAgedFile(t, 6)
	sjEmbedJournal(t, a.db)
	db := sjOpenRaw(t, a.db)
	for _, table := range sjGrowthTables {
		for _, q := range []string{"DROP TRIGGER " + table + "_no_delete",
			fmt.Sprintf(`CREATE TRIGGER IF NOT EXISTS %s_no_delete BEFORE DELETE ON %s BEGIN SELECT RAISE(ABORT, 'settings journal rows are append-only'); END`, table, table)} {
			if _, err := db.Exec(q); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := db.Exec(`DROP TABLE settings_journal_prunes`); err != nil {
		t.Fatal(err)
	}
	version := func() int {
		var v int
		if err := sjOpenJournal(t, a.db).QueryRow("PRAGMA schema_version").Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	raw, err := openStateDBReadOnly(a.db)
	if err != nil {
		t.Fatal(err)
	}
	insp := inspectSettingsJournal(raw, nil)
	raw.Close()
	if !insp.Present || !insp.Complete || insp.Retention != "absent" {
		t.Fatalf("a file from the earlier release must inspect as complete, got %+v", insp)
	}
	a.start(t).stop()
	h := a.start(t)
	h.awaitJournals()
	migrated := version()
	h.stop()
	h = a.start(t)
	h.awaitJournals()
	if again := version(); again != migrated {
		t.Fatalf("the guard must migrate on the first open only, schema versions %d %d", migrated, again)
	}
	copyPath := filepath.Join(t.TempDir(), "copy.db")
	if _, err := sjOpenJournal(t, a.db).Exec(`VACUUM INTO ?`, copyPath); err != nil {
		t.Fatal(err)
	}
	refused := func(path, q string) {
		t.Helper()
		if _, err := sjOpenRaw(t, path).Exec(q); err == nil || !strings.Contains(err.Error(), "append-only") {
			t.Fatalf("%s must abort on %s, got %v", q, path, err)
		}
	}
	for _, path := range []string{settingsJournalPath(a.db), copyPath} {
		for _, table := range sjGrowthTables {
			refused(path, "DELETE FROM "+table)
			refused(path, "UPDATE "+table+" SET record_digest = 'x'")
		}
	}
	h.stop()

	sjPruneLimits(t, nil)
	h = a.start(t)
	defer h.stop()
	h.runCycle()
	if got := sjPrune(t, h, 30)[storageRolePrimary]; got.Error != "" || got.OwnerRuns != 3 {
		t.Fatalf("a migrated file must accept retention, got %+v", got)
	}
	for _, table := range sjGrowthTables {
		refused(settingsJournalPath(a.db), "DELETE FROM "+table)
	}
	for _, q := range []string{"DELETE FROM settings_journal_prunes", "UPDATE settings_journal_prunes SET boundaries = 0",
		"INSERT OR REPLACE INTO settings_journal_prunes SELECT * FROM settings_journal_prunes", "DELETE FROM settings_journal_gaps"} {
		refused(settingsJournalPath(a.db), q)
	}
}

func TestSettingsJournalRetentionYieldsToSaves(t *testing.T) {
	sjPruneLimits(t, nil)
	a := sjAgedFile(t, 60)
	h := a.start(t)
	defer h.stop()
	h.runCycle()

	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	prev := settingsJournalFault
	settingsJournalFault = func(point string, role storageRole) error {
		if point == "prune_batch" && calls.Add(1) == 1 {
			h.j.startRetention(0)
			close(entered)
			<-release
		}
		return nil
	}
	h.j.startRetention(30)
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("no retention batch started")
	}
	a.clk.set("2026-02-20T01:00:00Z")
	h.cycle++
	plan := h.j.prepareCycle(h.cfg, h.cfg.Strategies, h.state, h.cycle)
	out := h.store.SaveAllCycle(h.state, plan.probe)
	close(release)
	for part, err := range out {
		if err != nil {
			t.Fatalf("a save must commit while a batch holds the journal, %s: %v", partitionLabel(part), err)
		}
	}
	plan.finish(out)
	h.settle()
	left := sjRunRows(t, a.db, "settings_journal_boundaries", "hl-ev", a.oldRun)
	for _, table := range sjGrowthTables {
		if n := sjRunRows(t, a.db, table, "hl-ev", a.oldRun); n != left {
			t.Fatalf("a batch must remove whole boundaries, %s holds %d rows for %d boundaries", table, n, left)
		}
	}
	settingsJournalFault = prev

	reader := sjOpenJournal(t, a.db)
	tx, err := reader.Begin()
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err := tx.QueryRow("SELECT COUNT(*) FROM settings_journal_boundaries").Scan(&n); err != nil {
		t.Fatal(err)
	}
	h.j.startRetention(30)
	at := settingsJournalNow()
	before := len(sjBoundaries(t, a.db, "hl-ev"))
	cycles := 0
	for !sjPruned(h) && cycles < 500 {
		cycles++
		a.clk.ns.Store(at.Add(time.Duration(cycles) * time.Minute).UnixNano())
		for part, err := range h.runCycle() {
			if err != nil {
				t.Fatalf("save %d during retention, %s: %v", cycles, partitionLabel(part), err)
			}
		}
	}
	tx.Rollback()
	got := h.j.lastPrune(storageRolePrimary)
	if got == nil || got.Error != "" || got.OwnerRuns != 3 || cycles < 2 {
		t.Fatalf("retention must finish beside %d saves, got %+v", cycles, got)
	}
	var sealed int
	if err := sjOpenJournal(t, a.db).QueryRow(`SELECT COUNT(*) FROM settings_journal_boundaries WHERE run_id = ? AND owner_key LIKE '%|hl-ev|%'`, h.j.runID).Scan(&sealed); err != nil {
		t.Fatal(err)
	}
	if sealed != cycles+2 {
		t.Fatalf("every cycle must seal its boundary during retention, got %d of %d (%d rows before)", sealed, cycles+2, before)
	}
	var fk, busy int
	conn := h.store.file(storageRolePrimary).db
	if err := errors.Join(conn.QueryRow("PRAGMA foreign_keys").Scan(&fk), conn.QueryRow("PRAGMA busy_timeout").Scan(&busy)); err != nil || fk != 1 || busy != stateDBBusyTimeoutMillis {
		t.Fatalf("the save connection must keep its settings, foreign_keys=%d busy_timeout=%d (%v)", fk, busy, err)
	}
}

func TestSettingsJournalRetentionStopsAtTheWALLimit(t *testing.T) {
	sjPruneLimits(t, func(l *settingsJournalPruneLimits) { l.walGrowth = 8 << 10 })
	a := sjAgedFile(t, 60)
	h := a.start(t)
	defer h.stop()
	h.runCycle()
	if _, err := sjOpenJournal(t, a.db).Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		t.Fatal(err)
	}
	tx, err := sjOpenJournal(t, a.db).Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var n int
	if err := tx.QueryRow("SELECT COUNT(*) FROM settings_journal_boundaries").Scan(&n); err != nil {
		t.Fatal(err)
	}
	got := sjPrune(t, h, 30)[storageRolePrimary]
	if got.Error != "" || got.Ended != settingsJournalPruneEndedWAL || got.Boundaries == 0 {
		t.Fatalf("a reader that holds the WAL must end the pass early with no error, got %+v", got)
	}
	if left := sjRunRows(t, a.db, "settings_journal_boundaries", "hl-ev", a.oldRun); left == 0 {
		t.Fatal("the pass must stop before it removes the whole run")
	}
}

func TestSettingsJournalRetentionSetting(t *testing.T) {
	sjSetSource(t, sjTestCommit)
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	write := func(p string, days interface{}) {
		root := map[string]interface{}{}
		if days != nil {
			root["settings_journal_retention_days"] = days
		}
		sjWriteConfig(t, p, dir, root, sjStrategy("hl-ev", 1000, nil))
	}
	for _, c := range []struct {
		days interface{}
		want int
	}{{nil, 30}, {0, 30}, {7, 7}} {
		write(cfgPath, c.days)
		if got := sjLoad(t, cfgPath).settingsJournalRetentionDays(); got != c.want {
			t.Fatalf("setting %v resolves to %d days, want %d", c.days, got, c.want)
		}
	}
	write(cfgPath, -1)
	if _, err := LoadConfig(cfgPath); err == nil || !strings.Contains(err.Error(), "settings_journal_retention_days") {
		t.Fatalf("a negative period must be refused, got %v", err)
	}
	write(cfgPath, nil)
	h := sjStart(t, dir, cfgPath)
	h.runCycle()
	next, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	seven := 7
	next.SettingsJournalRetentionDays = &seven
	if err := validateHotReloadCompatible(h.cfg, next); err == nil || !strings.Contains(err.Error(), "settings_journal_retention_days changed (absent -> 7; restart required)") {
		t.Fatalf("a changed period must need a restart, got %v", err)
	}
	h.stop()
	write(cfgPath, 7)
	h = sjStart(t, dir, cfgPath)
	h.runCycle()
	h.stop()
	if n := sjCount(t, filepath.Join(dir, "state.db"), "settings_journal_revisions", "hl-ev"); n != 1 {
		t.Fatalf("the period is no strategy setting and must add no revision, got %d", n)
	}
}

func TestSettingsJournalRetentionAtScale(t *testing.T) {
	if os.Getenv(sjScaleEnv) != "1" {
		t.Skipf("set %s=1; it writes about 3 GB", sjScaleEnv)
	}
	sjSetSource(t, sjTestCommit)
	sjPruneLimits(t, func(l *settingsJournalPruneLimits) {
		first := l.first
		*l = settingsJournalPruneTuning
		l.first, l.pause = first, 20*time.Millisecond
	})
	clk := lvUseClock(t, "2026-01-01T00:00:00Z")
	dir := t.TempDir()
	cfgPath, path := filepath.Join(dir, "config.json"), filepath.Join(dir, "state.db")
	const owners, rowsPerOwner = 100, 10500
	var scs []map[string]interface{}
	for i := 0; i < owners; i++ {
		scs = append(scs, sjStrategy(fmt.Sprintf("hl-%03d", i), 1000, nil))
	}
	sjWriteConfig(t, cfgPath, dir, nil, scs...)
	h := sjStart(t, dir, cfgPath)
	h.observe = true
	h.runCycle()
	h.stop()
	sjFillScale(t, settingsJournalPath(path), rowsPerOwner)
	info, err := os.Stat(settingsJournalPath(path))
	if err != nil {
		t.Fatal(err)
	}

	clk.set("2026-06-01T00:00:00Z")
	h = sjStart(t, dir, cfgPath)
	defer h.stop()
	h.observe = true
	h.runCycle()
	h.j.startRetention(30)
	var longest time.Duration
	walStart, walMost, saves := h.j.files[storageRolePrimary].walSize(), int64(0), 0
	for deadline := time.Now().Add(45 * time.Second); time.Now().Before(deadline) && !sjPruned(h); saves++ {
		clk.ns.Add(int64(time.Minute))
		began := time.Now()
		for part, err := range h.store.SaveAllCycle(h.state, nil) {
			if err != nil {
				t.Fatalf("save %d, %s: %v", saves, partitionLabel(part), err)
			}
		}
		longest = max(longest, time.Since(began))
		walMost = max(walMost, h.j.files[storageRolePrimary].walSize()-walStart)
		for part, err := range h.runCycle() {
			if err != nil {
				t.Fatalf("cycle %d, %s: %v", saves, partitionLabel(part), err)
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	last := h.j.lastPrune(storageRolePrimary)
	if last == nil {
		t.Fatal("retention must start")
	}
	h.j.close()
	var left int
	if err := sjOpenJournal(t, path).QueryRow(`SELECT COUNT(*) FROM settings_journal_boundaries`).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left >= owners*rowsPerOwner {
		t.Fatalf("retention must remove rows at scale, %d remain", left)
	}
	t.Logf("%s/%s file=%d MiB boundaries=%d left=%d saves=%d longest_save=%s longest_hold=%dms wal_growth=%d KiB last=%+v", runtime.GOOS, runtime.GOARCH, info.Size()>>20,
		owners*rowsPerOwner, left, saves, longest, last.LongestHoldMS, walMost>>10, *last)
	if last.LongestHoldMS > 1000 {
		t.Fatalf("a batch held the journal connection for %d ms", last.LongestHoldMS)
	}
}

func sjFillScale(t *testing.T, path string, rowsPerOwner int) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	for _, q := range []string{"PRAGMA synchronous=OFF", "PRAGMA cache_size=-262144"} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	const chunk = 500
	for _, table := range sjGrowthTables {
		spec, _ := settingsJournalTable(table)
		cols := strings.Join(spec.columns, ", ")
		vals := strings.Replace(cols, "run_id, boundary_seq", "'20260102T000000Z-1-scale', c.n", 1)
		for from := 1; from <= rowsPerOwner; from += chunk {
			q := fmt.Sprintf(`WITH RECURSIVE c(n) AS (SELECT %d UNION ALL SELECT n + 1 FROM c WHERE n < %d)
				INSERT INTO %s (%s) SELECT %s FROM c CROSS JOIN %s WHERE id <= (SELECT COUNT(*) FROM settings_journal_owners)`,
				from, min(from+chunk-1, rowsPerOwner), table, cols, vals, table)
			if _, err := db.Exec(q); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := db.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		t.Fatal(err)
	}
}
