package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"modernc.org/sqlite"
)

const (
	sjSlowMark = "sj_slow_reads"
	sjScaleRun = "20260102T000000Z-1-scale"
)

type sjReadDelay func(owner string, seq int64) time.Duration

var (
	sjSlowOnce  sync.Once
	sjSlowDelay atomic.Pointer[sjReadDelay]
)

func sjSlowReads(t *testing.T, h *sjHarness, delay sjReadDelay) {
	t.Helper()
	sjSlowOnce.Do(func() {
		sqlite.MustRegisterScalarFunction("sj_delay", 2, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
			if d := sjSlowDelay.Load(); d != nil {
				if wait := (*d)(args[0].(string), args[1].(int64)); wait > 0 {
					time.Sleep(wait)
				}
			}
			return int64(1), nil
		})
		sqlite.RegisterConnectionHook(func(conn sqlite.ExecQuerierContext, dsn string) error {
			if !strings.Contains(dsn, sjSlowMark) {
				return nil
			}
			for _, table := range sjGrowthTables {
				q := fmt.Sprintf(`CREATE TEMP VIEW %s AS SELECT * FROM main.%s WHERE sj_delay(owner_key, boundary_seq) = 1`, table, table)
				if _, err := conn.ExecContext(context.Background(), q, nil); err != nil {
					return err
				}
			}
			return nil
		})
	})
	sjSlowDelay.Store(&delay)
	t.Cleanup(func() { sjSlowDelay.Store(nil) })
	for _, role := range h.store.order {
		jf := h.j.files[role]
		abs, err := filepath.Abs(jf.path)
		if err != nil {
			t.Fatal(err)
		}
		q := url.Values{sjSlowMark: {"1"}}
		q.Add("_pragma", fmt.Sprintf("busy_timeout(%d)", settingsJournalBusyMillis))
		db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: abs, RawQuery: q.Encode()}).String())
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(6)
		if err := db.Ping(); err != nil {
			t.Fatal(err)
		}
		prev := jf.db
		jf.db = db
		cur := *jf.current()
		cur.db = db
		jf.open.Store(&cur)
		prev.Close()
	}
}

func sjStderr(t *testing.T, run func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	prev := os.Stderr
	os.Stderr = w
	out := make(chan string, 1)
	go func() {
		blob, _ := io.ReadAll(r)
		out <- string(blob)
	}()
	func() {
		defer func() {
			os.Stderr = prev
			w.Close()
		}()
		run()
	}()
	return <-out
}

func sjSlowFixture(t *testing.T, rows int, root map[string]interface{}, strategies ...map[string]interface{}) (*sjHarness, *lvClock) {
	t.Helper()
	sjSetSource(t, sjTestCommit)
	clk := lvUseClock(t, "2026-01-01T00:00:00Z")
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	if src, ok := root["paper_sources"].([]map[string]interface{}); ok {
		for _, s := range src {
			s["db_file"] = filepath.Join(dir, s["id"].(string)+".db")
		}
	}
	sjWriteConfig(t, cfgPath, dir, root, strategies...)
	h := sjStart(t, dir, cfgPath)
	h.observe = true
	h.runCycle()
	h.stop()
	for _, role := range h.store.order {
		sjFillScale(t, h.j.files[role].path, rows)
	}
	clk.set("2026-06-01T00:00:00Z")
	h = sjStart(t, dir, cfgPath)
	h.observe = true
	h.runCycle()
	return h, clk
}

func sjRequireWholeBoundaries(t *testing.T, path, id string, want int) {
	t.Helper()
	for _, table := range sjGrowthTables {
		if n := sjRunRows(t, path, table, id, sjScaleRun); n != want {
			t.Fatalf("%s: %s holds %d rows of the old run, want %d", id, table, n, want)
		}
	}
}

func TestSettingsJournalRetentionContinuesOnSlowReads(t *testing.T) {
	sjPruneLimits(t, func(l *settingsJournalPruneLimits) { l.startBatch, l.maxBatch, l.hold = 256, 256, 5*time.Second })
	const rows = 600
	h, _ := sjSlowFixture(t, rows, nil, sjStrategy("hl-a", 1000, nil))
	defer h.stop()
	path := h.j.files[storageRolePrimary].statePath
	var slow atomic.Bool
	var batches atomic.Int32
	sjSlowReads(t, h, func(_ string, seq int64) time.Duration {
		if slow.Load() && seq <= rows-256 {
			return 3 * time.Millisecond
		}
		return 0
	})
	prev := settingsJournalFault
	settingsJournalFault = func(point string, role storageRole) error {
		if point == "prune_batch" && batches.Add(1) == 2 {
			slow.Store(true)
		}
		return nil
	}
	t.Cleanup(func() { settingsJournalFault = prev })
	got := sjPrune(t, h, 30)[storageRolePrimary]
	if got.Error != "" || got.OwnerRuns != 2 || got.SkippedRuns != 0 || got.LongestReadMS < settingsJournalReadTimeout.Milliseconds() {
		t.Fatalf("a read past its 2 s limit at 256 boundaries must shrink the batch and continue the pass, got %+v", got)
	}
	sjRequireWholeBoundaries(t, path, "hl-a", 0)
	var recorded int
	if err := sjOpenJournal(t, path).QueryRow(`SELECT boundaries FROM settings_journal_prunes WHERE run_id = ?`, sjScaleRun).Scan(&recorded); err != nil || recorded != rows {
		t.Fatalf("the removal record must hold the total of all counted parts, got %d of %d (%v)", recorded, rows, err)
	}
}

func TestSettingsJournalRetentionSkipsAnUnreadableUnit(t *testing.T) {
	sjPruneLimits(t, func(l *settingsJournalPruneLimits) {
		l.startBatch, l.maxBatch, l.minCount, l.read, l.fastRead, l.every = 64, 64, 16, 400*time.Millisecond, 50*time.Millisecond, 50*time.Millisecond
	})
	const rows = 420
	h, clk := sjSlowFixture(t, rows, nil, sjStrategy("hl-a", 1000, nil), sjStrategy("hl-b", 1000, nil), sjStrategy("hl-c", 1000, nil))
	defer h.stop()
	path := h.j.files[storageRolePrimary].statePath
	sjSlowReads(t, h, func(owner string, _ int64) time.Duration {
		switch {
		case strings.Contains(owner, "|hl-a|"):
			return 30 * time.Millisecond
		case strings.Contains(owner, "|hl-b|"):
			return time.Millisecond
		}
		return 0
	})
	got := sjPrune(t, h, 30)[storageRolePrimary]
	if got.Error != "" || got.SkippedRuns == 0 {
		t.Fatalf("a unit that is too slow to total must be skipped with no error, got %+v", got)
	}
	sjRequireWholeBoundaries(t, path, "hl-a", rows)
	sjRequireWholeBoundaries(t, path, "hl-b", 0)
	sjRequireWholeBoundaries(t, path, "hl-c", 0)
	first := got.At
	clk.set("2026-06-01T01:00:00Z")
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if s := h.j.lastPrune(storageRolePrimary); !s.Running && s.At != first {
			if s.Error != "" || s.SkippedRuns == 0 {
				t.Fatalf("the next pass must meet and skip the same unit again, got %+v", s)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no second pass finished")
		}
	}
	sjRequireWholeBoundaries(t, path, "hl-a", rows)
}

func TestSettingsJournalRetentionEndsWhenTheSmallestBatchIsUnreadable(t *testing.T) {
	sjPruneLimits(t, func(l *settingsJournalPruneLimits) {
		l.startBatch, l.maxBatch, l.read, l.fastRead, l.hold = 64, 64, 800*time.Millisecond, 50*time.Millisecond, 5*time.Second
	})
	const rows = 200
	h, _ := sjSlowFixture(t, rows, nil, sjStrategy("hl-a", 1000, nil), sjStrategy("hl-b", 1000, nil))
	defer h.stop()
	path := h.j.files[storageRolePrimary].statePath
	var slow atomic.Bool
	var batches atomic.Int32
	sjSlowReads(t, h, func(string, int64) time.Duration {
		if slow.Load() {
			return 100 * time.Millisecond
		}
		return 0
	})
	prev := settingsJournalFault
	settingsJournalFault = func(point string, role storageRole) error {
		if point == "prune_batch" {
			slow.Store(batches.Add(1) == 3)
		}
		return nil
	}
	t.Cleanup(func() { settingsJournalFault = prev })
	var got settingsJournalPruneStatus
	log := sjStderr(t, func() { got = sjPrune(t, h, 30)[storageRolePrimary] })
	if got.Error == "" || got.Boundaries == 0 || strings.Count(log, "WARN") != 1 || !strings.Contains(log, "retention pass stopped") {
		t.Fatalf("a read past its limit at the smallest batch must end the pass with one warning, got %+v and\n%s", got, log)
	}
	sjRequireWholeBoundaries(t, path, "hl-a", rows-64)
	db := sjOpenJournal(t, path)
	for _, table := range sjGrowthTables[1:] {
		var odd int
		if err := db.QueryRow(`SELECT (SELECT COUNT(*) FROM settings_journal_boundaries) - COUNT(*) FROM ` + table + ` JOIN settings_journal_boundaries USING (owner_key, run_id, boundary_seq)`).Scan(&odd); err != nil || odd != 0 {
			t.Fatalf("each remaining boundary must keep its spans, %s misses %d (%v)", table, odd, err)
		}
	}
	sjRequireWholeBoundaries(t, path, "hl-b", rows)
}

func sjRequireCleanStop(t *testing.T, h *sjHarness, at time.Time, took time.Duration) {
	t.Helper()
	select {
	case <-h.j.stopped:
	default:
		t.Fatalf("the worker must finish its flush inside close, which took %s", took)
	}
	if took > time.Second {
		t.Fatalf("retention must not use the time of the shutdown flush, close took %s", took)
	}
	for _, sc := range h.cfg.Strategies {
		role := h.j.store.layout.roleForPartition(partitionFor(sc))
		db := sjOpenJournal(t, h.j.files[role].statePath)
		var last, reason string
		if err := db.QueryRow(`SELECT MAX(boundary_at) FROM settings_journal_boundaries WHERE run_id = ? AND owner_key LIKE ?`, h.j.runID, "%|"+sc.ID+"|%").Scan(&last); err != nil {
			t.Fatal(err)
		}
		if err := db.QueryRow(`SELECT reason FROM settings_journal_gaps WHERE run_id = ? AND owner_key LIKE ?`, h.j.runID, "%|"+sc.ID+"|%").Scan(&reason); err != nil {
			t.Fatalf("%s: read the shutdown gap: %v", sc.ID, err)
		}
		if last != formatTime(at) || reason != settingsJournalCauseShutdown {
			t.Fatalf("%s: a clean stop must write the held boundary and its shutdown gap, got %s (want %s) and %q", sc.ID, last, formatTime(at), reason)
		}
	}
}

func TestSettingsJournalShutdownDoesNotWaitForRetention(t *testing.T) {
	many := func(n int, extra map[string]interface{}) []map[string]interface{} {
		var out []map[string]interface{}
		for i := 0; i < n; i++ {
			out = append(out, sjStrategy(fmt.Sprintf("hl-%03d", i), 1000, extra))
		}
		return out
	}
	hold := func(h *sjHarness, clk *lvClock) time.Time {
		at := settingsJournalNow()
		for i := 0; i < 3; i++ {
			at = at.Add(time.Minute)
			clk.ns.Store(at.UnixNano())
			h.runCycle()
		}
		h.j.vmu.Lock()
		defer h.j.vmu.Unlock()
		for id, v := range h.j.view {
			if v.PendingTail == nil {
				t.Fatalf("%s: the fixture must hold an unwritten boundary", id)
			}
		}
		return at
	}
	stop := func(h *sjHarness) time.Duration {
		began := time.Now()
		h.j.close()
		return time.Since(began)
	}
	await := func(t *testing.T, ch chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(20 * time.Second):
			t.Fatal("retention did not reach the blocked step")
		}
	}
	const rows = 300

	t.Run("warm read", func(t *testing.T) {
		sjPruneLimits(t, func(l *settingsJournalPruneLimits) { l.startBatch, l.maxBatch, l.hold = 256, 256, 5*time.Second })
		h, clk := sjSlowFixture(t, rows, nil, many(70, nil)...)
		defer h.stop()
		at := hold(h, clk)
		blocked := make(chan struct{})
		var once sync.Once
		var slow atomic.Bool
		var batches atomic.Int32
		sjSlowReads(t, h, func(string, int64) time.Duration {
			if !slow.Load() {
				return 0
			}
			once.Do(func() { close(blocked) })
			return 40 * time.Millisecond
		})
		prev := settingsJournalFault
		settingsJournalFault = func(point string, role storageRole) error {
			if point == "prune_batch" && int(batches.Add(1)) == len(h.cfg.Strategies)+1 {
				slow.Store(true)
			}
			return nil
		}
		t.Cleanup(func() { settingsJournalFault = prev })
		h.j.startRetention(30)
		await(t, blocked)
		sjRequireCleanStop(t, h, at, stop(h))
		sjRequireWholeBoundaries(t, h.j.files[storageRolePrimary].statePath, h.cfg.Strategies[0].ID, rows-256)
	})

	t.Run("batch transaction", func(t *testing.T) {
		sjPruneLimits(t, func(l *settingsJournalPruneLimits) { l.startBatch, l.maxBatch = 64, 256 })
		h, clk := sjSlowFixture(t, rows, nil, many(70, nil)...)
		defer h.stop()
		at := hold(h, clk)
		entered := make(chan struct{})
		prev := settingsJournalFault
		settingsJournalFault = func(point string, role storageRole) error {
			if point == "prune_batch" {
				close(entered)
				<-h.j.life.Done()
			}
			return nil
		}
		t.Cleanup(func() { settingsJournalFault = prev })
		h.j.startRetention(30)
		await(t, entered)
		sjRequireCleanStop(t, h, at, stop(h))
		for i := range h.cfg.Strategies {
			sjRequireWholeBoundaries(t, h.j.files[storageRolePrimary].statePath, h.cfg.Strategies[i].ID, rows)
		}
		if got := h.j.lastPrune(storageRolePrimary); got == nil || got.Ended != settingsJournalPruneEndedShutdown || got.Error != "" {
			t.Fatalf("a stop is no retention failure, got %+v", got)
		}
	})

	t.Run("row totals in two files", func(t *testing.T) {
		sjPruneLimits(t, nil)
		scs := append(many(3, nil), sjStrategy("hl-alt", 1000, map[string]interface{}{"paper_source": "alt"}))
		h, clk := sjSlowFixture(t, rows, map[string]interface{}{"paper_sources": []map[string]interface{}{{"id": "alt"}}}, scs...)
		defer h.stop()
		if len(h.store.order) < 2 {
			t.Fatalf("the fixture must hold two state files, got %v", h.store.order)
		}
		at := hold(h, clk)
		blocked := make(chan struct{})
		var once sync.Once
		var before, inOrder int64
		sjSlowReads(t, h, func(_ string, seq int64) time.Duration {
			if seq == before+1 {
				inOrder++
			} else {
				inOrder = 0
			}
			before = seq
			if inOrder < 5 {
				return 0
			}
			once.Do(func() { close(blocked) })
			return 40 * time.Millisecond
		})
		h.j.startRetention(30)
		await(t, blocked)
		sjRequireCleanStop(t, h, at, stop(h))
		for _, sc := range h.cfg.Strategies {
			sjRequireWholeBoundaries(t, h.j.files[h.store.layout.roleForPartition(partitionFor(sc))].statePath, sc.ID, rows)
		}
	})
}
