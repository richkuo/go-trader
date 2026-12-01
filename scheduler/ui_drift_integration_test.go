package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestBacktestDriftConfig(t *testing.T) {
	writeCfg := func(t *testing.T, extra string) string {
		t.Helper()
		dir := t.TempDir()
		p := filepath.Join(dir, "config.json")
		body := `{
  "config_version": 20,
  "interval_seconds": 60,
  "log_dir": "` + filepath.ToSlash(filepath.Join(dir, "logs")) + `",
  "db_file": "` + filepath.ToSlash(filepath.Join(dir, "state.db")) + `",
  "strategies": [
    {
      "id": "hl-btc-paper",
      "type": "perps",
      "platform": "hyperliquid",
      "script": "shared_scripts/check_hyperliquid.py",
      "args": ["sma_crossover", "BTC", "1h", "--mode=paper"],
      "capital": 1000,
      "max_drawdown_pct": 10,
      "allow_no_edge": true
    }
  ]` + extra + `
}`
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}
		return p
	}

	t.Run("DefaultsWhenOmitted", func(t *testing.T) {
		p := writeCfg(t, "")
		cfg, err := LoadConfigReadOnly(p)
		if err != nil {
			t.Fatalf("LoadConfigReadOnly: %v", err)
		}
		if cfg.backtestDriftMaxRetainedRuns() != backtestDriftDefaultRetained {
			t.Fatalf("max_retained_runs = %d, want %d", cfg.backtestDriftMaxRetainedRuns(), backtestDriftDefaultRetained)
		}
		if cfg.backtestDriftWarmupBars() != backtestDriftDefaultWarmupBars {
			t.Fatalf("warmup_bars = %d, want %d", cfg.backtestDriftWarmupBars(), backtestDriftDefaultWarmupBars)
		}
		if cfg.backtestDriftFrozenInputsDir() != "" {
			t.Fatalf("frozen_inputs_dir = %q, want empty", cfg.backtestDriftFrozenInputsDir())
		}
		if cfg.backtestDriftTolerances() != nil {
			t.Fatalf("tolerances = %+v, want nil", cfg.backtestDriftTolerances())
		}
	})

	t.Run("RejectsUnknownField", func(t *testing.T) {
		p := writeCfg(t, `, "backtest_drift": {"bogus": 1}`)
		if _, err := LoadConfigReadOnly(p); err == nil || !strings.Contains(err.Error(), `unknown field "bogus"`) {
			t.Fatalf("err = %v, want unknown field bogus", err)
		}
	})

	t.Run("RejectsUnknownToleranceField", func(t *testing.T) {
		p := writeCfg(t, `, "backtest_drift": {"tolerances": {"extra_tol": 0.1}}`)
		if _, err := LoadConfigReadOnly(p); err == nil || !strings.Contains(err.Error(), `unknown field "extra_tol"`) {
			t.Fatalf("err = %v, want unknown tolerance field", err)
		}
	})

	t.Run("RejectsOutOfRange", func(t *testing.T) {
		cases := []struct {
			name string
			raw  string
			want string
		}{
			{"RetainedZero", `, "backtest_drift": {"max_retained_runs": 0}`, "max_retained_runs"},
			{"RetainedTooHigh", `, "backtest_drift": {"max_retained_runs": 501}`, "max_retained_runs"},
			{"WarmupNeg", `, "backtest_drift": {"warmup_bars": -1}`, "warmup_bars"},
			{"WarmupTooHigh", `, "backtest_drift": {"warmup_bars": 5001}`, "warmup_bars"},
			{"NegTolerance", `, "backtest_drift": {"tolerances": {"price_relative": -0.001}}`, "price_relative"},
			{"RelativeFrozenDir", `, "backtest_drift": {"frozen_inputs_dir": "relative/path"}`, "frozen_inputs_dir"},
			{"UncleanFrozenDir", `, "backtest_drift": {"frozen_inputs_dir": "/tmp/a/../b"}`, "frozen_inputs_dir"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				p := writeCfg(t, tc.raw)
				if _, err := LoadConfigReadOnly(p); err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("err = %v, want %q", err, tc.want)
				}
			})
		}
	})

	t.Run("ValidAndHotReload", func(t *testing.T) {
		frozenDir := t.TempDir()
		p := writeCfg(t, `, "backtest_drift": {"max_retained_runs": 10, "warmup_bars": 0, "frozen_inputs_dir": "`+filepath.ToSlash(frozenDir)+`", "tolerances": {"time_seconds": 60, "price_relative": 0.001, "quantity_absolute": 0.0001, "money_absolute": 0.5}}`)
		cfg, err := LoadConfigReadOnly(p)
		if err != nil {
			t.Fatalf("LoadConfigReadOnly: %v", err)
		}
		if cfg.backtestDriftMaxRetainedRuns() != 10 || cfg.backtestDriftWarmupBars() != 0 {
			t.Fatalf("got retained=%d warmup=%d", cfg.backtestDriftMaxRetainedRuns(), cfg.backtestDriftWarmupBars())
		}
		nextRetained := 5
		next := *cfg
		next.Strategies = append([]StrategyConfig(nil), cfg.Strategies...)
		next.BacktestDrift = &BacktestDriftConfig{MaxRetainedRuns: &nextRetained}
		state := NewAppState()
		changes, err := applyHotReloadConfig(cfg, &next, state, nil, nil)
		if err != nil {
			t.Fatalf("applyHotReloadConfig: %v", err)
		}
		if !strings.Contains(strings.Join(changes, "\n"), "backtest_drift:") {
			t.Fatalf("changes = %v, want backtest_drift change", changes)
		}
		if cfg.backtestDriftMaxRetainedRuns() != 5 {
			t.Fatalf("after reload max_retained_runs = %d, want 5", cfg.backtestDriftMaxRetainedRuns())
		}
	})
}

func TestBacktestDriftQueue(t *testing.T) {
	makeCfg := func(t *testing.T) (string, string) {
		t.Helper()
		realDir := filepath.Join(t.TempDir(), "state")
		if err := os.MkdirAll(realDir, 0o700); err != nil {
			t.Fatalf("mkdir state: %v", err)
		}
		realCfg := filepath.Join(realDir, "config.json")
		if err := os.WriteFile(realCfg, []byte("{}\n"), 0o600); err != nil {
			t.Fatalf("write real cfg: %v", err)
		}
		linkDir := filepath.Join(t.TempDir(), "link")
		if err := os.MkdirAll(linkDir, 0o700); err != nil {
			t.Fatalf("mkdir link: %v", err)
		}
		linkCfg := filepath.Join(linkDir, "config.json")
		if err := os.Symlink(realCfg, linkCfg); err != nil {
			t.Fatalf("symlink cfg: %v", err)
		}
		return linkCfg, realDir
	}

	makeSpec := func(ids ...string) driftRunSpec {
		targets := make([]driftStrategyTarget, len(ids))
		for i, id := range ids {
			targets[i] = classifyDriftStrategyTarget(i, StrategyConfig{
				ID:       id,
				Platform: "hyperliquid",
				Type:     "perps",
			}, "paper")
		}
		return driftRunSpec{
			Partition:   "paper",
			Scope:       ScopePaper,
			StrategyIDs: ids,
			Targets:     targets,
			Mode:        "strict",
		}
	}

	t.Run("ResolvesSymlinkAndRefusesSymlinkDriftRuns", func(t *testing.T) {
		linkCfg, realDir := makeCfg(t)
		rootDir, _, err := resolveDriftPaths(linkCfg)
		if err != nil {
			t.Fatalf("resolveDriftPaths: %v", err)
		}
		resolvedReal, _ := filepath.EvalSymlinks(realDir)
		want := filepath.Join(resolvedReal, "drift_runs")
		if rootDir != want {
			t.Fatalf("rootDir = %q, want %q", rootDir, want)
		}
		// Symlinked drift_runs must be refused.
		decoy := t.TempDir()
		if err := os.Symlink(decoy, want); err != nil {
			t.Fatalf("symlink drift_runs: %v", err)
		}
		if _, err := newDriftRunManager(linkCfg, backtestDriftSettings{MaxRetainedRuns: 5}, nil); err == nil {
			t.Fatal("expected symlinked drift_runs to fail")
		}
	})

	t.Run("QueueCapAndMaxStrategiesAndUnsupportedClassification", func(t *testing.T) {
		linkCfg, _ := makeCfg(t)
		mgr, err := newDriftRunManager(linkCfg, backtestDriftSettings{MaxRetainedRuns: 10}, nil)
		if err != nil {
			t.Fatalf("newDriftRunManager: %v", err)
		}
		defer mgr.closeRoot()

		// 17 strategies refused.
		tooMany := make([]string, driftMaxStrategiesPerRun+1)
		for i := range tooMany {
			tooMany[i] = fmt.Sprintf("s-%02d", i)
		}
		if _, err := mgr.enqueue(makeSpec(tooMany...)); !errors.Is(err, errDriftTooManyStrategies) {
			t.Fatalf("17 strategies err = %v, want errDriftTooManyStrategies", err)
		}

		// Unsupported classification at enqueue.
		mixed := driftRunSpec{
			Partition:   "paper",
			Scope:       ScopePaper,
			StrategyIDs: []string{"hl-ok", "hl-man", "rh-spot", "hl-opt"},
			Targets: []driftStrategyTarget{
				classifyDriftStrategyTarget(0, StrategyConfig{ID: "hl-ok", Platform: "hyperliquid", Type: "perps"}, "paper"),
				classifyDriftStrategyTarget(1, StrategyConfig{ID: "hl-man", Platform: "hyperliquid", Type: "manual"}, "paper"),
				classifyDriftStrategyTarget(2, StrategyConfig{ID: "rh-spot", Platform: "robinhood", Type: "spot"}, "paper"),
				classifyDriftStrategyTarget(3, StrategyConfig{ID: "hl-opt", Platform: "hyperliquid", Type: "options"}, "paper"),
			},
			Mode: "strict",
		}
		rec, err := mgr.enqueue(mixed)
		if err != nil {
			t.Fatalf("enqueue mixed: %v", err)
		}
		if rec.StrategySummaries[0].Verdict != "queued" ||
			rec.StrategySummaries[1].Verdict != "unsupported" || rec.StrategySummaries[1].ReasonCodes[0] != "unsupported_owner_manual" ||
			rec.StrategySummaries[2].Verdict != "unsupported" || rec.StrategySummaries[2].ReasonCodes[0] != "unsupported_platform" ||
			rec.StrategySummaries[3].Verdict != "unsupported" || rec.StrategySummaries[3].ReasonCodes[0] != "unsupported_strategy_type" {
			t.Fatalf("unexpected mixed headlines: %+v", rec.StrategySummaries)
		}

		// Fill remaining 7 slots -> 9th enqueue hits errDriftQueueFull.
		for i := 1; i < driftRunQueueCap; i++ {
			if _, err := mgr.enqueue(makeSpec(fmt.Sprintf("hl-%d", i))); err != nil {
				t.Fatalf("enqueue %d: %v", i, err)
			}
		}
		if _, err := mgr.enqueue(makeSpec("hl-overflow")); !errors.Is(err, errDriftQueueFull) {
			t.Fatalf("overflow err = %v, want errDriftQueueFull", err)
		}
	})

	t.Run("SingleWorkerCancelQueuedAndRunningAndShutdown", func(t *testing.T) {
		linkCfg, _ := makeCfg(t)
		var concurrent atomic.Int32
		var maxConcurrent atomic.Int32
		startedRun1 := make(chan struct{})
		releaseRun1 := make(chan struct{})
		startedRun3 := make(chan struct{})

		runner := func(ctx context.Context, job driftRunJob) (*driftRunSummary, error) {
			cur := concurrent.Add(1)
			defer concurrent.Add(-1)
			for {
				prev := maxConcurrent.Load()
				if cur <= prev || maxConcurrent.CompareAndSwap(prev, cur) {
					break
				}
			}
			switch job.Spec.StrategyIDs[0] {
			case "s-run1":
				close(startedRun1)
				select {
				case <-releaseRun1:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			case "s-run3":
				close(startedRun3)
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return &driftRunSummary{
				Strategies: []driftStrategyResult{{
					Index:      0,
					StrategyID: job.Spec.StrategyIDs[0],
					Partition:  "paper",
					Status:     "completed",
					Verdict:    "consistent",
					Mode:       "strict",
				}},
			}, nil
		}

		mgr, err := newDriftRunManager(linkCfg, backtestDriftSettings{MaxRetainedRuns: 10}, runner)
		if err != nil {
			t.Fatalf("newDriftRunManager: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		mgr.start(ctx)

		r1, err := mgr.enqueue(makeSpec("s-run1"))
		if err != nil {
			t.Fatalf("enqueue r1: %v", err)
		}
		<-startedRun1

		r2, err := mgr.enqueue(makeSpec("s-run2"))
		if err != nil {
			t.Fatalf("enqueue r2: %v", err)
		}
		r3, err := mgr.enqueue(makeSpec("s-run3"))
		if err != nil {
			t.Fatalf("enqueue r3: %v", err)
		}

		// Cancel r2 while still queued.
		if c2, err := mgr.cancel(r2.ID); err != nil || c2.Status != driftRunCancelled {
			t.Fatalf("cancel queued r2 = (%+v, %v), want cancelled", c2, err)
		}
		// Release r1 -> completes, r2 skipped, r3 starts.
		close(releaseRun1)
		<-startedRun3

		// Cancel r3 while running.
		if _, err := mgr.cancel(r3.ID); err != nil {
			t.Fatalf("cancel running r3: %v", err)
		}

		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			rec1, _ := mgr.record(r1.ID)
			rec3, _ := mgr.record(r3.ID)
			if rec1.Status == driftRunCompleted && rec3.Status == driftRunCancelled {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		rec1, _ := mgr.record(r1.ID)
		rec2, _ := mgr.record(r2.ID)
		rec3, _ := mgr.record(r3.ID)
		if rec1.Status != driftRunCompleted || rec2.Status != driftRunCancelled || rec3.Status != driftRunCancelled {
			t.Fatalf("statuses = (%s, %s, %s), want (completed, cancelled, cancelled)", rec1.Status, rec2.Status, rec3.Status)
		}
		if maxConcurrent.Load() != 1 {
			t.Fatalf("maxConcurrent = %d, want 1", maxConcurrent.Load())
		}
		stopStart := time.Now()
		mgr.stop()
		if time.Since(stopStart) > 2*time.Second {
			t.Fatalf("stop() took too long: %s", time.Since(stopStart))
		}
	})

	t.Run("RestartRecoveryCleansWorkAndMarksInterrupted", func(t *testing.T) {
		linkCfg, _ := makeCfg(t)
		mgr1, err := newDriftRunManager(linkCfg, backtestDriftSettings{MaxRetainedRuns: 10}, nil)
		if err != nil {
			t.Fatalf("newDriftRunManager 1: %v", err)
		}
		rec, err := mgr1.enqueue(makeSpec("s-crash"))
		if err != nil {
			t.Fatalf("enqueue: %v", err)
		}
		workFile := filepath.Join(mgr1.rootDir, rec.ID, driftRunWorkDir, "temp.txt")
		if err := os.MkdirAll(filepath.Dir(workFile), 0o700); err != nil {
			t.Fatalf("mkdir work: %v", err)
		}
		if err := os.WriteFile(workFile, []byte("stale"), 0o600); err != nil {
			t.Fatalf("write work: %v", err)
		}
		mgr1.closeRoot()

		// Simulate restart.
		mgr2, err := newDriftRunManager(linkCfg, backtestDriftSettings{MaxRetainedRuns: 10}, nil)
		if err != nil {
			t.Fatalf("newDriftRunManager 2: %v", err)
		}
		defer mgr2.closeRoot()
		got, ok := mgr2.record(rec.ID)
		if !ok || got.Status != driftRunInterrupted {
			t.Fatalf("reloaded status = (%v, %s), want interrupted", ok, got.Status)
		}
		if _, err := os.Stat(filepath.Join(mgr2.rootDir, rec.ID, driftRunWorkDir)); !os.IsNotExist(err) {
			t.Fatalf("expected work/ cleaned on restart, stat err = %v", err)
		}
	})

	t.Run("RetentionKeepsNewestNAndLatestPerRosterStrategy", func(t *testing.T) {
		linkCfg, _ := makeCfg(t)
		var mu sync.Mutex
		tick := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
		mgr, err := newDriftRunManager(linkCfg, backtestDriftSettings{MaxRetainedRuns: 2}, func(ctx context.Context, job driftRunJob) (*driftRunSummary, error) {
			return &driftRunSummary{
				Strategies: []driftStrategyResult{{
					Index:      0,
					StrategyID: job.Spec.StrategyIDs[0],
					Partition:  "paper",
					Status:     "completed",
					Verdict:    "consistent",
					Mode:       "strict",
				}},
			}, nil
		})
		if err != nil {
			t.Fatalf("newDriftRunManager: %v", err)
		}
		defer mgr.stop()
		mgr.now = func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			tick = tick.Add(time.Minute)
			return tick
		}
		mgr.setRosterProvider(func() []string { return []string{"s-keep-old", "s-new"} })
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		mgr.start(ctx)

		order := []string{"s-keep-old", "s-drop", "s-new", "s-new"}
		ids := make([]string, len(order))
		for i, sid := range order {
			rec, err := mgr.enqueue(makeSpec(sid))
			if err != nil {
				t.Fatalf("enqueue %d: %v", i, err)
			}
			ids[i] = rec.ID
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				cur, _ := mgr.record(rec.ID)
				if cur.Status == driftRunCompleted {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if _, ok := mgr.record(ids[1]); !ok {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if _, ok := mgr.record(ids[0]); !ok {
			t.Fatalf("expected oldest roster-pinned run %s (s-keep-old) to be retained", ids[0])
		}
		if _, ok := mgr.record(ids[1]); ok {
			t.Fatalf("expected non-roster old run %s (s-drop) to be pruned", ids[1])
		}
		if _, ok := mgr.record(ids[2]); !ok {
			t.Fatalf("expected second newest run %s to be retained", ids[2])
		}
		if _, ok := mgr.record(ids[3]); !ok {
			t.Fatalf("expected newest run %s to be retained", ids[3])
		}
	})

	t.Run("CancelledQueuedRunsFreeSlots", func(t *testing.T) {
		cfgPath, _ := makeCfg(t)
		activeStarted := make(chan struct{}, 1)
		releaseActive := make(chan struct{})
		ran := make(chan string, 16)
		mgr, err := newDriftRunManager(cfgPath, backtestDriftSettings{MaxRetainedRuns: 20, WarmupBars: 10}, func(ctx context.Context, job driftRunJob) (*driftRunSummary, error) {
			if job.Spec.StrategyIDs[0] == "s-active" {
				select {
				case activeStarted <- struct{}{}:
				default:
				}
				select {
				case <-releaseActive:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			ran <- job.Spec.StrategyIDs[0]
			return &driftRunSummary{
				Strategies: []driftStrategyResult{{Index: 0, StrategyID: job.Spec.StrategyIDs[0], Partition: "paper", Status: "completed", Verdict: "consistent"}},
			}, nil
		})
		if err != nil {
			t.Fatalf("newDriftRunManager: %v", err)
		}
		defer mgr.stop()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		mgr.start(ctx)

		if _, err := mgr.enqueue(makeSpec("s-active")); err != nil {
			t.Fatalf("enqueue active: %v", err)
		}
		<-activeStarted

		queuedIDs := make([]string, driftRunQueueCap)
		for i := 0; i < driftRunQueueCap; i++ {
			rec, err := mgr.enqueue(makeSpec("s-q"))
			if err != nil {
				t.Fatalf("enqueue %d: %v", i, err)
			}
			queuedIDs[i] = rec.ID
		}
		if _, err := mgr.enqueue(makeSpec("s-overflow")); !errors.Is(err, errDriftQueueFull) {
			t.Fatalf("9th enqueue while full err = %v, want errDriftQueueFull", err)
		}
		for _, id := range queuedIDs {
			if _, err := mgr.cancel(id); err != nil {
				t.Fatalf("cancel %s: %v", id, err)
			}
		}
		if got := mgr.statusSnapshot()["queued"]; got != 0 {
			t.Fatalf("statusSnapshot queued after cancelling all 8 = %v, want 0", got)
		}
		fresh, err := mgr.enqueue(makeSpec("s-fresh"))
		if err != nil {
			t.Fatalf("enqueue after cancelling all 8 queued runs failed: %v", err)
		}
		close(releaseActive)
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			cur, _ := mgr.record(fresh.ID)
			if cur.Status == driftRunCompleted {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatalf("fresh run %s did not complete after active run finished", fresh.ID)
	})

	t.Run("ReloadLoweringRetentionPrunesOffReloadCall", func(t *testing.T) {
		cfgPath, _ := makeCfg(t)
		mgr, err := newDriftRunManager(cfgPath, backtestDriftSettings{MaxRetainedRuns: 500, WarmupBars: 10}, nil)
		if err != nil {
			t.Fatalf("newDriftRunManager: %v", err)
		}
		defer mgr.stop()

		// Seed 500 completed retained runs on disk and in the manager index.
		baseTime := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
		mgr.mu.Lock()
		for i := 0; i < 500; i++ {
			ts := baseTime.Add(time.Duration(i) * time.Minute)
			id := fmt.Sprintf("20260701T%06d000000000Z-%012x", i, i)
			rec := driftRunRecord{
				ID:          id,
				Status:      driftRunCompleted,
				Partition:   "paper",
				Mode:        "strict",
				StrategyIDs: []string{"hl-btc-paper"},
				CreatedAt:   ts,
				CompletedAt: &ts,
			}
			if err := mgr.root.Mkdir(id, 0o700); err != nil {
				mgr.mu.Unlock()
				t.Fatalf("mkdir %s: %v", id, err)
			}
			if err := mgr.writeRunRecord(rec); err != nil {
				mgr.mu.Unlock()
				t.Fatalf("write record %s: %v", id, err)
			}
			mgr.runs[id] = rec
		}
		mgr.mu.Unlock()

		releasePrune := make(chan struct{})
		removeStarted := make(chan struct{}, 1)
		var removeCount int64
		mgr.mu.Lock()
		mgr.beforeRemoveRun = func(string) {
			select {
			case removeStarted <- struct{}{}:
			default:
			}
			<-releasePrune
			atomic.AddInt64(&removeCount, 1)
		}
		mgr.mu.Unlock()

		var stateMu sync.RWMutex
		state := NewAppState()
		sc := StrategyConfig{ID: "hl-btc-paper", Platform: "hyperliquid", Type: "perps", Args: []string{"sma", "BTC", "1h", "--mode=paper"}}
		ss := NewStatusServer(state, &stateMu, "tok", []StrategyConfig{sc}, nil)
		ss.drift = mgr

		max500 := 500
		max1 := 1
		curCfg := &Config{
			ConfigVersion: CurrentConfigVersion,
			BacktestDrift: &BacktestDriftConfig{MaxRetainedRuns: &max500},
			Strategies:    []StrategyConfig{sc},
		}
		nextCfg := &Config{
			ConfigVersion: CurrentConfigVersion,
			BacktestDrift: &BacktestDriftConfig{MaxRetainedRuns: &max1},
			Strategies:    []StrategyConfig{sc},
		}

		// applyHotReloadConfig must return WITHOUT calling RemoveAll synchronously
		// (if it did, beforeRemoveRun would block forever on releasePrune).
		doneReload := make(chan error, 1)
		go func() {
			_, rerr := applyHotReloadConfig(curCfg, nextCfg, state, nil, ss)
			doneReload <- rerr
		}()
		select {
		case rerr := <-doneReload:
			if rerr != nil {
				t.Fatalf("applyHotReloadConfig: %v", rerr)
			}
		case <-time.After(2 * time.Second):
			close(releasePrune)
			t.Fatal("applyHotReloadConfig blocked on RemoveAll while holding scheduler state lock")
		}
		if got := atomic.LoadInt64(&removeCount); got != 0 {
			t.Fatalf("RemoveAll ran %d times before releasePrune", got)
		}

		// Unblock async prune and confirm 499 folders are removed, leaving 1.
		close(releasePrune)
		if !mgr.waitForScheduledPrune(10 * time.Second) {
			t.Fatal("scheduled retention prune did not finish")
		}
		if got := len(mgr.list("")); got != 1 {
			t.Fatalf("retained runs after prune = %d, want 1", got)
		}
		if got := atomic.LoadInt64(&removeCount); got != 499 {
			t.Fatalf("RemoveAll count = %d, want 499", got)
		}
	})
}

func TestBacktestDriftAPI(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	if err := os.WriteFile(cfgPath, []byte("{}\n"), 0o600); err != nil {
		t.Fatalf("write cfg: %v", err)
	}

	strategies := []StrategyConfig{
		{ID: "hl-btc-paper", Platform: "hyperliquid", Type: "perps", Args: []string{"sma", "BTC", "1h", "--mode=paper"}},
		{ID: "hl-eth-live", Platform: "hyperliquid", Type: "perps", Args: []string{"sma", "ETH", "1h", "--mode=live"}},
	}

	var stateMu sync.RWMutex
	state := NewAppState()
	token := "drift-secret-token"
	ss := NewStatusServer(state, &stateMu, token, strategies, nil)

	reportPayload := []byte(`{"outcome":"refused","strict_success":false,"drift_summary":{"label":"refused"}}` + "\n")
	reportSum := sha256.Sum256(reportPayload)
	reportSHA := hex.EncodeToString(reportSum[:])

	holdRun := make(chan struct{})
	runStarted := make(chan struct{}, 1)
	var mgr *driftRunManager
	var err error
	mgr, err = newDriftRunManager(cfgPath, backtestDriftSettings{MaxRetainedRuns: 5, WarmupBars: 48}, func(ctx context.Context, job driftRunJob) (*driftRunSummary, error) {
		if job.Spec.Mode == "approximate" {
			select {
			case runStarted <- struct{}{}:
			default:
			}
			select {
			case <-holdRun:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		stratRel := filepath.Join(job.ID, driftStrategyDirName(0))
		if werr := writeDriftBytesAtomic(mgr.root, filepath.Join(stratRel, "report_1.json"), reportPayload); werr != nil {
			return nil, werr
		}
		bps := 12.5
		return &driftRunSummary{
			Strategies: []driftStrategyResult{{
				Index:       0,
				StrategyID:  job.Spec.StrategyIDs[0],
				Partition:   job.Spec.Partition,
				Status:      "completed",
				Verdict:     "drift",
				Mode:        job.Spec.Mode,
				Approximate: job.Spec.Mode == "approximate",
				ReasonCodes: []string{"entry_price_drift"},
				Summary:     &driftComparisonSummary{ComparisonOutcome: "mismatch", Label: "drift", SummaryComplete: true, NetDriftBpsOfNotional: &bps},
				Report:      &driftReportRef{Index: 1, File: "report_1.json", SHA256: reportSHA, Bytes: int64(len(reportPayload))},
			}},
		}, nil
	})
	if err != nil {
		t.Fatalf("newDriftRunManager: %v", err)
	}
	mgr.setVenueBudget(newDriftVenueBudget(mgr.rootDir, "shared"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mgr.start(ctx)
	defer mgr.stop()

	mux := http.NewServeMux()
	mux.HandleFunc("/status", ss.handleStatus)
	mux.HandleFunc("/api/drift/runs", ss.handleAPIDriftRuns)
	mux.HandleFunc("/api/drift/runs/", ss.handleAPIDriftRun)
	mux.HandleFunc("/api/strategies/", ss.handleAPIStrategy)

	doReq := func(method, target, body string, withAuth, withOrigin, withJSON bool) *httptest.ResponseRecorder {
		var rdr *bytes.Reader
		if body != "" {
			rdr = bytes.NewReader([]byte(body))
		} else {
			rdr = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, target, rdr)
		req.Host = "127.0.0.1:8099"
		if withAuth {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if withOrigin {
			req.Header.Set("Origin", "http://127.0.0.1:8099")
		}
		if withJSON {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// Disabled (ss.drift == nil) -> 503.
	if rec := doReq(http.MethodGet, "/api/drift/runs", "", true, false, false); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("disabled GET /api/drift/runs = %d, want 503", rec.Code)
	}
	if rec := doReq(http.MethodGet, "/api/strategies/hl-btc-paper/drift", "", true, false, false); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("disabled GET /api/strategies/hl-btc-paper/drift = %d, want 503", rec.Code)
	}

	ss.drift = mgr

	// Auth / origin / content-type guards.
	if rec := doReq(http.MethodGet, "/api/drift/runs", "", false, false, false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth GET = %d, want 401", rec.Code)
	}
	if rec := doReq(http.MethodPost, "/api/drift/runs", `{"partition":"paper"}`, true, true, false); rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("missing json content-type = %d, want 415", rec.Code)
	}
	crossReq := httptest.NewRequest(http.MethodPost, "/api/drift/runs", strings.NewReader(`{"partition":"paper"}`))
	crossReq.Host = "127.0.0.1:8099"
	crossReq.Header.Set("Authorization", "Bearer "+token)
	crossReq.Header.Set("Content-Type", "application/json")
	crossReq.Header.Set("Origin", "https://evil.example")
	crossRec := httptest.NewRecorder()
	mux.ServeHTTP(crossRec, crossReq)
	if crossRec.Code != http.StatusForbidden {
		t.Fatalf("cross-origin POST = %d, want 403", crossRec.Code)
	}

	// Partition & input validation.
	if rec := doReq(http.MethodGet, "/api/drift/runs?partition=bad::part", "", true, false, false); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad partition GET = %d, want 400", rec.Code)
	}
	if rec := doReq(http.MethodGet, "/api/drift/runs?partition=paper:other", "", true, false, false); rec.Code != http.StatusNotFound {
		t.Fatalf("unowned partition GET = %d, want 404", rec.Code)
	}
	if rec := doReq(http.MethodPost, "/api/drift/runs", `{"partition":"paper","unknown":1}`, true, true, true); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown field POST = %d, want 400", rec.Code)
	}
	if rec := doReq(http.MethodPost, "/api/drift/runs", `{"partition":"paper:other"}`, true, true, true); rec.Code != http.StatusNotFound {
		t.Fatalf("unowned partition POST = %d, want 404", rec.Code)
	}
	if rec := doReq(http.MethodPost, "/api/drift/runs", `{"partition":"paper","strategy_ids":["hl-eth-live"]}`, true, true, true); rec.Code != http.StatusBadRequest {
		t.Fatalf("cross-partition strategy POST = %d, want 400", rec.Code)
	}

	// Enqueue strict run -> 202, wait for completion, verify detail, report, latest, /status.
	rec := doReq(http.MethodPost, "/api/drift/runs", `{"partition":"paper","strategy_ids":["hl-btc-paper"],"mode":"strict"}`, true, true, true)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("valid POST = %d (%s), want 202", rec.Code, rec.Body.String())
	}
	var created driftRunRecord
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created: %v", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		r, _ := mgr.record(created.ID)
		if r.Status == driftRunCompleted {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	detRec := doReq(http.MethodGet, "/api/drift/runs/"+created.ID, "", true, false, false)
	if detRec.Code != http.StatusOK {
		t.Fatalf("GET detail = %d (%s)", detRec.Code, detRec.Body.String())
	}
	var det driftRunDetail
	if err := json.Unmarshal(detRec.Body.Bytes(), &det); err != nil {
		t.Fatalf("decode detail: %v", err)
	}
	if det.Run.Status != driftRunCompleted || det.Summary == nil || len(det.Summary.Strategies) != 1 || det.Summary.Strategies[0].Verdict != "drift" {
		t.Fatalf("unexpected detail: %+v", det)
	}

	repRec := doReq(http.MethodGet, "/api/drift/runs/"+created.ID+"/reports/0", "", true, false, false)
	if repRec.Code != http.StatusOK || repRec.Header().Get("X-Report-SHA256") != reportSHA || !bytes.Equal(repRec.Body.Bytes(), reportPayload) {
		t.Fatalf("GET report = %d sha=%q body=%q", repRec.Code, repRec.Header().Get("X-Report-SHA256"), repRec.Body.String())
	}
	if cc := repRec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("GET report Cache-Control = %q, want no-store", cc)
	}
	if cc := detRec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("GET detail Cache-Control = %q, want no-store", cc)
	}
	if badRep := doReq(http.MethodGet, "/api/drift/runs/"+created.ID+"/reports/99", "", true, false, false); badRep.Code != http.StatusNotFound {
		t.Fatalf("bad report index = %d, want 404", badRep.Code)
	}

	// Cancel terminal run -> 409 Conflict.
	if cancelDone := doReq(http.MethodPost, "/api/drift/runs/"+created.ID+"/cancel", "", true, true, false); cancelDone.Code != http.StatusConflict {
		t.Fatalf("cancel completed = %d, want 409", cancelDone.Code)
	}

	// Strategy latest endpoint + ?partition= resolution + Cache-Control: no-store.
	latRec := doReq(http.MethodGet, "/api/strategies/hl-btc-paper/drift", "", true, false, false)
	if latRec.Code != http.StatusOK || !strings.Contains(latRec.Body.String(), created.ID) {
		t.Fatalf("GET strategy drift = %d (%s)", latRec.Code, latRec.Body.String())
	}
	if cc := latRec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("GET strategy drift Cache-Control = %q, want no-store", cc)
	}
	if rec := doReq(http.MethodGet, "/api/strategies/hl-btc-paper/drift?partition=paper:unowned", "", true, false, false); rec.Code != http.StatusNotFound {
		t.Fatalf("GET strategy drift unowned partition = %d, want 404", rec.Code)
	}
	if rec := doReq(http.MethodGet, "/api/strategies/hl-btc-paper/drift?partition=bad::part", "", true, false, false); rec.Code != http.StatusBadRequest {
		t.Fatalf("GET strategy drift bad partition = %d, want 400", rec.Code)
	}
	if rec := doReq(http.MethodGet, "/api/strategies/hl-btc-paper/drift?partition=live", "", true, false, false); rec.Code != http.StatusNotFound {
		t.Fatalf("GET strategy drift wrong owned partition = %d, want 404", rec.Code)
	}
	if rec := doReq(http.MethodGet, "/api/strategies/hl-btc-paper/drift?partition=paper", "", true, false, false); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), created.ID) {
		t.Fatalf("GET strategy drift matching partition = %d (%s), want 200", rec.Code, rec.Body.String())
	}

	// /status reports backtest_drift.venue_mode.
	stRec := doReq(http.MethodGet, "/status", "", true, false, false)
	if stRec.Code != http.StatusOK || !strings.Contains(stRec.Body.String(), `"venue_mode":"frozen_only"`) {
		t.Fatalf("GET /status = %d (%s)", stRec.Code, stRec.Body.String())
	}

	// Cancel active running job -> 200.
	runRec := doReq(http.MethodPost, "/api/drift/runs", `{"partition":"paper","strategy_ids":["hl-btc-paper"],"mode":"approximate"}`, true, true, true)
	if runRec.Code != http.StatusAccepted {
		t.Fatalf("enqueue active = %d", runRec.Code)
	}
	var active driftRunRecord
	_ = json.Unmarshal(runRec.Body.Bytes(), &active)
	<-runStarted
	if cRec := doReq(http.MethodPost, "/api/drift/runs/"+active.ID+"/cancel", "", true, true, false); cRec.Code != http.StatusOK {
		t.Fatalf("cancel running = %d (%s), want 200", cRec.Code, cRec.Body.String())
	}
	close(holdRun)
}
