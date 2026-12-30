//go:build pyintegration

package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestBacktestDriftRealChildEnvIsolation(t *testing.T) {
	egressPythonRepoRoot(t)

	sentinelSecret := "SENTINEL_HL_PRIVATE_KEY_9f8e7d6c"
	sentinelToken := "SENTINEL_DISCORD_BOT_TOKEN_1a2b3c4d"
	t.Setenv("HYPERLIQUID_PRIVATE_KEY", sentinelSecret)
	t.Setenv("DISCORD_BOT_TOKEN", sentinelToken)
	t.Setenv("ROBINHOOD_PASSWORD", "SENTINEL_RH_PASS_5566")

	probeScript := filepath.Join(t.TempDir(), "probe_env.py")
	if err := os.WriteFile(probeScript, []byte(`import json, os, sys, tempfile
from pathlib import Path
repo_root = Path.cwd()
sys.path.insert(0, str(repo_root / "shared_tools"))
import storage
print(json.dumps({
    "env": dict(os.environ),
    "tempdir": tempfile.gettempdir(),
    "pycache_prefix": sys.pycache_prefix,
    "storage_db_path": str(storage.DB_PATH),
}))
`), 0o644); err != nil {
		t.Fatalf("write probe script: %v", err)
	}

	makeWork := func(t *testing.T) string {
		t.Helper()
		work := t.TempDir()
		for _, sub := range []string{"tmp", "pycache", "cache", "home"} {
			if err := os.MkdirAll(filepath.Join(work, sub), 0o700); err != nil {
				t.Fatalf("mkdir %s: %v", sub, err)
			}
		}
		return work
	}

	expectedBaseKeys := []string{
		"GO_TRADER_OHLCV_CACHE_DB",
		"HOME",
		"LANG",
		"OMP_NUM_THREADS",
		"OPENBLAS_NUM_THREADS",
		"PATH",
		"PYTHONHASHSEED",
		"PYTHONNOUSERSITE",
		"PYTHONPYCACHEPREFIX",
		"PYTHONUTF8",
		"TEMP",
		"TMP",
		"TMPDIR",
	}
	sort.Strings(expectedBaseKeys)

	runProbe := func(t *testing.T, work string, wantKeys []string) {
		t.Helper()
		allowEnv := pythonAllowlistEnv{WorkDir: work}
		envList := allowEnv.list()
		envListKeys := make([]string, 0, len(envList))
		for _, entry := range envList {
			k, _, _ := strings.Cut(entry, "=")
			envListKeys = append(envListKeys, k)
		}
		if !reflect.DeepEqual(envListKeys, wantKeys) {
			t.Fatalf("allowEnv.list() keys =\n  %v\nwant\n  %v", envListKeys, wantKeys)
		}
		stdout, stderr, err := spawnPythonProcessAllowlisted(
			context.Background(),
			probeScript,
			nil,
			nil,
			30*time.Second,
			allowEnv,
			pythonOutputLimits{Stdout: 64 << 10, Stderr: 256 << 10},
		)
		if err != nil {
			t.Fatalf("spawnPythonProcessAllowlisted: %v (stderr=%s)", err, string(stderr))
		}
		var out struct {
			Env           map[string]string `json:"env"`
			Tempdir       string            `json:"tempdir"`
			PycachePrefix string            `json:"pycache_prefix"`
			StorageDBPath string            `json:"storage_db_path"`
		}
		if err := json.Unmarshal(stdout, &out); err != nil {
			t.Fatalf("unmarshal probe stdout: %v (raw=%s)", err, string(stdout))
		}
		gotKeys := make([]string, 0, len(out.Env))
		for k, v := range out.Env {
			for _, bad := range []string{sentinelSecret, sentinelToken, "SENTINEL_RH_PASS_5566"} {
				if strings.Contains(v, bad) {
					t.Fatalf("sentinel secret %q leaked into child env key %s", bad, k)
				}
			}
			// macOS CoreFoundation injects __CF_USER_TEXT_ENCODING inside the child process
			// after execve even when envp omits it.
			if runtime.GOOS == "darwin" && k == "__CF_USER_TEXT_ENCODING" {
				continue
			}
			gotKeys = append(gotKeys, k)
		}
		sort.Strings(gotKeys)
		if !reflect.DeepEqual(gotKeys, wantKeys) {
			t.Fatalf("child env keys =\n  %v\nwant\n  %v", gotKeys, wantKeys)
		}
		resolvedWork, err := filepath.EvalSymlinks(work)
		if err != nil {
			resolvedWork = filepath.Clean(work)
		}
		checkInside := func(label, got string) {
			t.Helper()
			resolvedGot, err := filepath.EvalSymlinks(got)
			if err != nil {
				if parent, perr := filepath.EvalSymlinks(filepath.Dir(got)); perr == nil {
					resolvedGot = filepath.Join(parent, filepath.Base(got))
				} else {
					resolvedGot = filepath.Clean(got)
				}
			}
			if !isPathWithin(resolvedGot, resolvedWork) {
				t.Fatalf("%s = %q (resolved %q), want inside %q", label, got, resolvedGot, resolvedWork)
			}
		}
		checkInside("tempdir", out.Tempdir)
		checkInside("pycache_prefix", out.PycachePrefix)
		checkInside("storage_db_path", out.StorageDBPath)
	}

	t.Run("EgressOff", func(t *testing.T) {
		work := makeWork(t)
		runProbe(t, work, expectedBaseKeys)
	})

	t.Run("EgressOn", func(t *testing.T) {
		ca := newEgressTestCA(t)
		proxySentinel := egressSentinel(t)
		installTestEgress(t, "http://"+egressTestUser+":"+proxySentinel+"@localhost:1", ca.pool, nil)
		policy := processEgress.childPolicyEnv()
		wantKeySet := make(map[string]bool, len(expectedBaseKeys)+len(policy))
		for _, k := range expectedBaseKeys {
			wantKeySet[k] = true
		}
		for k := range policy {
			wantKeySet[k] = true
		}
		wantKeys := make([]string, 0, len(wantKeySet))
		for k := range wantKeySet {
			wantKeys = append(wantKeys, k)
		}
		sort.Strings(wantKeys)
		work := makeWork(t)
		runProbe(t, work, wantKeys)
	})
}

func driftScenario(t *testing.T, name string) lvScenario {
	t.Helper()
	for _, c := range lvScenarios() {
		if c.name == name {
			return c
		}
	}
	t.Fatalf("no adopted scenario %q", name)
	return lvScenario{}
}

type driftRunFn func(t *testing.T, mode string, edits ...func(*driftRunSpec, *driftWorkerDeps)) driftRunDetail

func driftRealChildFixture(t *testing.T, sc lvScenario, check func(t *testing.T, mgr *driftRunManager, part RiskPartition, runAndWait driftRunFn)) {
	t.Helper()
	egressPythonRepoRoot(t)
	root, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	sjSetSource(t, sjTestCommit)
	clk := lvUseClock(t, "2026-01-04T00:00:00Z")
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	sjWriteConfig(t, cfgPath, dir, nil, sjStrategy("hl-ev", 1000, nil))
	h := sjStart(t, dir, cfgPath)
	defer h.stop()
	h.observe = true
	sc.run(t, h, clk, filepath.Join(dir, "state.db"))

	// Provision frozen manifest directory with the real BTC 1h fixture.
	frozenDir := t.TempDir()
	dstFrozen := filepath.Join(frozenDir, "btc_1h_fixture")
	if out, err := exec.Command("cp", "-R", filepath.Join(root, "backtest", "testdata", "ledger_export", "market"), dstFrozen).CombinedOutput(); err != nil {
		t.Fatalf("copy market fixture: %v %s", err, out)
	}

	var stateMu, strategiesMu sync.RWMutex
	mgr, err := newDriftRunManager(cfgPath, backtestDriftSettings{
		MaxRetainedRuns: 10,
		WarmupBars:      48,
		FrozenInputsDir: frozenDir,
	}, nil)
	if err != nil {
		t.Fatalf("newDriftRunManager: %v", err)
	}
	deps := driftWorkerDeps{
		StateMu:      &stateMu,
		StrategiesMu: &strategiesMu,
		Config:       func() *Config { return h.cfg },
		Store:        h.store,
		Journal:      h.j,
		Manager:      mgr,
		Clock:        func() time.Time { return lvAt("2026-01-09T00:00:00Z") },
		ScriptPath:   filepath.Join(root, "backtest", "ledger_drift_run.py"),
		ChildTimeout: 60 * time.Second,
		SchedulerBin: pyintegrationBinary(t),
	}
	runDeps := deps
	mgr.runner = func(ctx context.Context, job driftRunJob) (*driftRunSummary, error) {
		return makeDriftWorkerRunner(runDeps)(ctx, job)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mgr.start(ctx)
	defer mgr.stop()

	part := partitionFor(h.cfg.Strategies[0])
	runAndWait := func(t *testing.T, mode string, edits ...func(*driftRunSpec, *driftWorkerDeps)) driftRunDetail {
		t.Helper()
		spec := driftRunSpec{
			Partition:       part.String(),
			Scope:           part.Scope,
			PaperSource:     part.Source,
			StrategyIDs:     []string{"hl-ev"},
			Targets:         []driftStrategyTarget{classifyDriftStrategyTarget(0, h.cfg.Strategies[0], part.String())},
			Mode:            mode,
			MarketSource:    "frozen",
			Interval:        driftIntervalSpec{Kind: "auto"},
			Cutoff:          lvAt("2026-01-09T00:00:00Z"),
			WarmupBars:      48,
			FrozenInputsDir: frozenDir,
		}
		runDeps = deps
		for _, edit := range edits {
			edit(&spec, &runDeps)
		}
		rec, err := mgr.enqueue(spec)
		if err != nil {
			t.Fatalf("enqueue(%s): %v", mode, err)
		}
		deadline := time.Now().Add(45 * time.Second)
		for time.Now().Before(deadline) {
			cur, _ := mgr.record(rec.ID)
			if _, err := os.Stat(filepath.Join(mgr.rootDir, rec.ID, driftRunWorkDir)); driftRunStatusIsTerminal(cur.Status) && os.IsNotExist(err) {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		det, err := mgr.detail(rec.ID)
		if err != nil {
			t.Fatalf("detail(%s): %v", mode, err)
		}
		if det.Run.Status != driftRunCompleted {
			t.Fatalf("mode=%s status=%s err=%q summary=%+v", mode, det.Run.Status, det.Run.Error, det.Summary)
		}
		if _, err := os.Stat(filepath.Join(mgr.rootDir, rec.ID, driftRunWorkDir)); !os.IsNotExist(err) {
			t.Fatalf("expected work/ cleaned after completion, stat err=%v", err)
		}
		return det
	}
	check(t, mgr, part, runAndWait)
}

func driftRequireReplay(t *testing.T, mgr *driftRunManager, det driftRunDetail, want string) {
	t.Helper()
	sr := det.Summary.Strategies[0]
	for _, code := range []string{"strategy_engine_mismatch", "strategy_engine_unproven", "strategy_engine_unavailable"} {
		if containsString(sr.ReasonCodes, code) {
			t.Fatalf("the drift run must replay on the recorded engine, got %v", sr.Reasons)
		}
	}
	raw, _, err := mgr.readReport(det.Run.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	var rep struct {
		Engine struct {
			Engine string `json:"engine"`
			SHA    string `json:"binary_sha256"`
		} `json:"strategy_engine"`
		Decisions struct {
			Replay   string `json:"replay"`
			Match    bool   `json:"match"`
			Recorded struct {
				Status  string   `json:"status"`
				Engines []string `json:"engines"`
			} `json:"recorded"`
		} `json:"decision_engines"`
	}
	if err := json.Unmarshal(raw, &rep); err != nil {
		t.Fatal(err)
	}
	d := rep.Decisions
	if rep.Engine.Engine != want || d.Replay != want || !d.Match || d.Recorded.Status != "verified" || len(d.Recorded.Engines) != 1 || d.Recorded.Engines[0] != want || (rep.Engine.SHA != "") != (want == strategyEngineGo) {
		t.Fatalf("want recorded and replayed %s, got %+v", want, rep)
	}
}

func TestBacktestDriftRealChildFixtureRun(t *testing.T) {
	driftRealChildFixture(t, driftScenario(t, "clean"), func(t *testing.T, mgr *driftRunManager, part RiskPartition, runAndWait driftRunFn) {
		t.Run("StrictRefusesWithConcreteReasons", func(t *testing.T) {
			det := runAndWait(t, "strict")
			if det.Summary == nil || len(det.Summary.Strategies) != 1 {
				t.Fatalf("unexpected summary: %+v", det.Summary)
			}
			driftRequireReplay(t, mgr, det, strategyEnginePython)
			sr := det.Summary.Strategies[0]
			if sr.Verdict != "refused" || sr.Approximate {
				t.Fatalf("strict strategy result = verdict:%q approx:%v reasons:%+v err:%q", sr.Verdict, sr.Approximate, sr.Reasons, sr.Error)
			}
			if sr.Summary == nil || sr.Summary.NetDriftBpsOfNotional != nil {
				t.Fatalf("strict summary = %+v, want nil net_drift_bps_of_notional", sr.Summary)
			}
			if containsString(sr.ReasonCodes, "capability_portfolio_controls") || !containsString(sr.ReasonCodes, "stop_inputs_unverified") {
				t.Fatalf("reason_codes = %v: version 6 control proof clears the portfolio-control refusal and the stop-input refusal stays", sr.ReasonCodes)
			}
			for _, code := range sr.ReasonCodes {
				if strings.HasPrefix(code, "control_") {
					t.Fatalf("a clean span must report no control reason, got %v", sr.ReasonCodes)
				}
			}
			repBytes, repSHA, err := mgr.readReport(det.Run.ID, 0)
			if err != nil || len(repBytes) == 0 || repSHA == "" {
				t.Fatalf("readReport = (%d bytes, %q, %v)", len(repBytes), repSHA, err)
			}
		})

		t.Run("ApproximateSimulatesAndComputesNetDriftBps", func(t *testing.T) {
			det := runAndWait(t, "approximate")
			driftRequireReplay(t, mgr, det, strategyEnginePython)
			sr := det.Summary.Strategies[0]
			if !sr.Approximate || sr.Verdict == "refused" || sr.Verdict == "failed" {
				t.Fatalf("approx strategy result = verdict:%q approx:%v reasons:%+v err:%q", sr.Verdict, sr.Approximate, sr.Reasons, sr.Error)
			}
			if sr.Summary == nil || sr.Summary.NetDriftBpsOfNotional == nil {
				t.Fatalf("approx summary = %+v, want non-nil net_drift_bps_of_notional", sr.Summary)
			}
			if sr.Market == nil || sr.Market.Source != "frozen" || sr.Market.Requests != 0 {
				t.Fatalf("approx market = %+v, want frozen with 0 requests", sr.Market)
			}
			// Verify latestForStrategy finds this newest completed run.
			latest, err := mgr.latestForStrategy("hl-ev", part.String())
			if err != nil || latest == nil || latest.RunID != det.Run.ID || latest.Result == nil {
				t.Fatalf("latestForStrategy = (%+v, %v), want run %s", latest, err, det.Run.ID)
			}
		})
	})
}

func TestBacktestDriftRealChildReportsControlProofReasons(t *testing.T) {
	driftRealChildFixture(t, driftScenario(t, "control_acted"), func(t *testing.T, mgr *driftRunManager, part RiskPartition, runAndWait driftRunFn) {
		det := runAndWait(t, "strict")
		sr := det.Summary.Strategies[0]
		if sr.Verdict != "refused" || !containsString(sr.ReasonCodes, "control_acted") {
			t.Fatalf("a latched kill switch inside the interval must refuse with control_acted, got verdict %q codes %v", sr.Verdict, sr.ReasonCodes)
		}
		approx := runAndWait(t, "approximate")
		ar := approx.Summary.Strategies[0]
		if !ar.Approximate || !containsString(ar.ReasonCodes, "control_acted") {
			t.Fatalf("an approximate run keeps its label and reports control_acted, got approx=%v codes %v", ar.Approximate, ar.ReasonCodes)
		}
	})
}

func driftSwitchBackScenario(at, opened, closed string) lvScenario {
	return lvScenario{run: func(t *testing.T, h *sjHarness, clk *lvClock, db string) {
		h.engine = strategyEngineGo
		lvBaseline(h, clk, nil, false)
		h.engine = strategyEnginePython
		lvCycle(h, clk, "2026-01-05T02:00:00Z")
		h.engine = strategyEngineGo
		book := func() {
			if opened != "" {
				lvOpen(h, opened, "p3", 61500)
			}
			if closed != "" {
				lvClose(h, closed, "p3", 61800, 3)
			}
		}
		if opened < at {
			book()
		}
		lvCycle(h, clk, at)
		if opened >= at {
			book()
		}
		lvCycle(h, clk, "2026-01-06T21:00:00Z")
	}}
}

func TestBacktestDriftRealAutomaticStartAfterAnEngineSwitch(t *testing.T) {
	const (
		note    = "engine_switch_moved_start"
		noFlat  = "no_provable_flat_boundary"
		first   = "2026-01-04T04:00:00Z"
		end     = "2026-01-06T21:00:00Z"
		python2 = "2026-01-05T02:00:00Z"
	)
	crash := func(t *testing.T, root string) func(*driftRunSpec, *driftWorkerDeps) {
		script := filepath.Join(t.TempDir(), "drift_run.py")
		body := "import runpy, sys\nif sys.argv[1] == 'compare':\n    sys.exit('injected compare failure')\nrunpy.run_path(" +
			strconv.Quote(filepath.Join(root, "backtest", "ledger_drift_run.py")) + ", run_name='__main__')\n"
		if err := os.WriteFile(script, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return func(_ *driftRunSpec, deps *driftWorkerDeps) { deps.ScriptPath = script }
	}
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	maxWindow := func(bars int) func(*driftRunSpec, *driftWorkerDeps) {
		return func(spec *driftRunSpec, _ *driftWorkerDeps) { spec.MaxWindowBars = bars }
	}

	type run struct {
		mode    string
		edit    func(*driftRunSpec, *driftWorkerDeps)
		verdict string
		codes   []string
		absent  []string
		starts  []string
		end     string
		start   string
		tried   []string
		moved   bool
		at      string
		detail  string
		replay  string
	}
	for _, c := range []struct {
		name string
		sc   lvScenario
		runs []run
	}{
		{"the committed scenario", driftScenario(t, "engine_switch"), []run{
			{verdict: "incomplete", starts: []string{"2026-01-05T11:00:00Z"}, start: "2026-01-05T11:00:00Z", tried: []string{"2026-01-05T11:00:00Z"}, moved: true, at: "2026-01-05T10:00:00Z", replay: strategyEngineGo},
			{mode: "strict", verdict: "refused", codes: []string{"capability_exit_model", "stop_inputs_unverified"}, starts: []string{"2026-01-05T11:00:00Z"}, start: "2026-01-05T11:00:00Z", tried: []string{"2026-01-05T11:00:00Z"}, moved: true, at: "2026-01-05T10:00:00Z"},
			{edit: maxWindow(35), verdict: "incomplete", starts: []string{"2026-01-05T11:00:00Z"}, start: "2026-01-05T11:00:00Z", tried: []string{"2026-01-05T11:00:00Z"}, moved: true, at: "2026-01-05T10:00:00Z"},
			{edit: maxWindow(34), verdict: "refused", codes: []string{noFlat}},
			{edit: func(spec *driftRunSpec, _ *driftWorkerDeps) { spec.MarketSource = "venue" }, verdict: "refused", codes: []string{"no_enforced_weight_policy"}, starts: []string{"2026-01-05T11:00:00Z"}, start: "2026-01-05T11:00:00Z", moved: true, at: "2026-01-05T10:00:00Z"},
			{edit: func(spec *driftRunSpec, _ *driftWorkerDeps) { spec.WarmupBars = 100 }, verdict: "refused", codes: []string{"frozen_inputs_uncovered"}, starts: []string{"2026-01-05T11:00:00Z"}, start: "2026-01-05T11:00:00Z", moved: true, at: "2026-01-05T10:00:00Z"},
			{edit: func(_ *driftRunSpec, deps *driftWorkerDeps) { deps.SchedulerBin = filepath.Join(t.TempDir(), "absent") }, verdict: "refused", codes: []string{"strategy_engine_unavailable"}, starts: []string{"2026-01-05T11:00:00Z"}, start: "2026-01-05T11:00:00Z", moved: true, at: "2026-01-05T10:00:00Z"},
			{edit: crash(t, root), verdict: "failed", codes: []string{"compare_failed"}, starts: []string{"2026-01-05T11:00:00Z"}, start: "2026-01-05T11:00:00Z", moved: true, at: "2026-01-05T10:00:00Z", detail: "injected compare failure"},
		}},
		{"one nanosecond after the bar boundary", driftSwitchBackScenario("2026-01-05T10:00:00.000000001Z", "", ""), []run{
			{verdict: "incomplete", starts: []string{"2026-01-05T12:00:00Z"}, start: "2026-01-05T12:00:00Z", tried: []string{"2026-01-05T12:00:00Z"}, moved: true, at: "2026-01-05T10:00:00.000000001Z"},
		}},
		{"a switch at the exclusive end", lvScenario{run: func(t *testing.T, h *sjHarness, clk *lvClock, db string) {
			h.engine = strategyEngineGo
			lvBaseline(h, clk, nil, false)
			lvCycle(h, clk, python2)
			h.engine = strategyEnginePython
			lvCycle(h, clk, end)
		}}, []run{{verdict: "incomplete", starts: []string{first, "2026-01-04T22:00:00Z"}, start: first, tried: []string{first}}}},
		{"24 bars", driftSwitchBackScenario("2026-01-05T20:00:00Z", "2026-01-05T21:00:41Z", "2026-01-05T22:00:41Z"), []run{{verdict: "incomplete", starts: []string{"2026-01-05T21:00:00Z"}, start: "2026-01-05T21:00:00Z", tried: []string{"2026-01-05T21:00:00Z"}, moved: true, at: "2026-01-05T20:00:00Z"}}},
		{"23 bars", driftSwitchBackScenario("2026-01-05T20:30:00Z", "", ""), []run{
			{verdict: "refused", codes: []string{"strategy_engine_mismatch"}, moved: true, at: "2026-01-05T20:30:00Z", detail: "23 scored bars are available after the strategy engine switch at 2026-01-05T20:30:00Z; an automatic interval after a switch requires 24"},
		}},
		{"a position that closes too late", driftSwitchBackScenario("2026-01-05T10:00:00Z", "2026-01-05T05:00:41Z", "2026-01-05T22:00:41Z"), []run{
			{verdict: "refused", codes: []string{"strategy_engine_mismatch"}, moved: true, at: "2026-01-05T10:00:00Z", detail: "22 scored bars are available"},
		}},
		{"zero bars", driftSwitchBackScenario("2026-01-06T20:00:00Z", "", ""), []run{
			{verdict: "refused", codes: []string{"strategy_engine_mismatch"}, moved: true, at: "2026-01-06T20:00:00Z", detail: "0 scored bars are available"},
		}},
		{"a pending decision moves to the next flat start", driftSwitchBackScenario("2026-01-05T05:00:00Z", "2026-01-05T07:00:41Z", "2026-01-05T09:00:41Z"), []run{
			{verdict: "incomplete", absent: []string{"boundary_pending_decision_unmodeled"}, starts: []string{"2026-01-05T06:00:00Z", "2026-01-05T10:00:00Z"}, start: "2026-01-05T10:00:00Z", tried: []string{"2026-01-05T06:00:00Z", "2026-01-05T10:00:00Z"}, moved: true, at: "2026-01-05T05:00:00Z"},
		}},
		{"a pending decision with only a short interval left", driftSwitchBackScenario("2026-01-05T05:00:00Z", "2026-01-05T20:30:41Z", "2026-01-05T22:00:41Z"), []run{
			{verdict: "refused", codes: []string{"boundary_pending_decision_unmodeled", "interval_attempts_exhausted"}, starts: []string{"2026-01-05T06:00:00Z"}, start: "2026-01-05T06:00:00Z", tried: []string{"2026-01-05T06:00:00Z"}, moved: true, at: "2026-01-05T05:00:00Z"},
		}},
		{"an open position after the switch", driftSwitchBackScenario("2026-01-05T10:00:00Z", "2026-01-05T05:00:41Z", ""), []run{
			{verdict: "refused", codes: []string{noFlat}, moved: true, at: "2026-01-05T10:00:00Z", detail: "non_flat_position_at_boundary"},
		}},
		{"more than 64 starts before the switch", lvScenario{run: func(t *testing.T, h *sjHarness, clk *lvClock, db string) {
			h.engine = strategyEngineGo
			lvCycle(h, clk, "2026-01-04T03:00:00Z")
			for i := 0; i < 72; i++ {
				at := lvAt("2026-01-04T03:30:00Z").Add(time.Duration(i) * time.Hour)
				pos := "e" + strconv.Itoa(i)
				lvOpen(h, at.Format(time.RFC3339), pos, 61000)
				lvClose(h, at.Add(time.Minute).Format(time.RFC3339), pos, 61000, 0)
			}
			lvCycle(h, clk, "2026-01-07T06:00:00Z")
			lvOpen(h, "2026-01-07T07:30:41Z", "p4", 61000)
			h.engine = strategyEnginePython
			lvCycle(h, clk, "2026-01-07T08:00:00Z")
			lvClose(h, "2026-01-07T11:00:41Z", "p4", 61000, 0)
			lvCycle(h, clk, "2026-01-08T21:00:00Z")
		}}, []run{{verdict: "incomplete", starts: []string{"2026-01-07T12:00:00Z"}, end: "2026-01-08T21:00:00Z", start: "2026-01-07T12:00:00Z", tried: []string{"2026-01-07T12:00:00Z"}, moved: true, at: "2026-01-07T08:00:00Z"}}},
		{"a change inside a failed save", lvScenario{run: func(t *testing.T, h *sjHarness, clk *lvClock, db string) {
			h.engine = strategyEngineGo
			lvBaseline(h, clk, nil, false)
			h.engine = strategyEnginePython
			storeCommitHook = func(storageRole) error { return errors.New("injected commit failure") }
			lvCycle(h, clk, python2)
			storeCommitHook = nil
			lvFinish(h, clk, false)
		}}, []run{{verdict: "incomplete", starts: []string{"2026-01-05T11:00:00Z"}, start: "2026-01-05T11:00:00Z", tried: []string{"2026-01-05T11:00:00Z"}}}},
		{"a change across a restart", lvScenario{run: func(t *testing.T, h *sjHarness, clk *lvClock, db string) {
			h.engine = strategyEngineGo
			lvBaseline(h, clk, nil, false)
			h.engine = strategyEnginePython
			lvCycle(h, clk, python2)
			h.engine = strategyEngineGo
			h.j.close()
			h.j = startSettingsJournal(h.store, newSettingsJournalRunID())
			h.j.adoptStartup(h.cfg, map[string]bool{"hl-ev": true})
			h.settle()
			lvFinish(h, clk, false)
		}}, []run{{verdict: "incomplete", starts: []string{"2026-01-05T11:00:00Z"}, start: "2026-01-05T11:00:00Z", tried: []string{"2026-01-05T11:00:00Z"}}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			driftRealChildFixture(t, c.sc, func(t *testing.T, mgr *driftRunManager, part RiskPartition, runAndWait driftRunFn) {
				for i, r := range c.runs {
					mode := r.mode
					if mode == "" {
						mode = "approximate"
					}
					var edits []func(*driftRunSpec, *driftWorkerDeps)
					if r.edit != nil {
						edits = append(edits, r.edit)
					}
					det := runAndWait(t, mode, edits...)
					sr := det.Summary.Strategies[0]
					data, err := os.ReadFile(filepath.Join(mgr.rootDir, det.Run.ID, driftStrategyDirName(0), driftStrategyPlanFile))
					if err != nil {
						t.Fatal(err)
					}
					var plan driftPlanOutput
					if err := json.Unmarshal(data, &plan); err != nil {
						t.Fatal(err)
					}
					fail := func(why string) {
						t.Helper()
						t.Fatalf("run %d: %s: verdict=%q error=%q codes=%v reasons=%+v interval=%+v plan=%+v %v", i, why, sr.Verdict, sr.Error, sr.ReasonCodes, sr.Reasons, sr.Interval, plan.Candidates, plan.Reasons)
					}
					wantEnd := r.end
					if wantEnd == "" {
						wantEnd = end
					}
					var starts []string
					for _, cand := range plan.Candidates {
						starts = append(starts, cand.Start)
						if cand.End != wantEnd {
							fail("candidate end")
						}
					}
					if !reflect.DeepEqual(starts, r.starts) {
						fail("candidate starts")
					}
					for _, got := range []struct {
						codes   []string
						reasons []driftReason
					}{{plan.ReasonCodes, plan.Reasons}, {sr.ReasonCodes, sr.Reasons}} {
						codes, notes := 0, 0
						for _, code := range got.codes {
							if code == note {
								codes++
							}
						}
						for _, reason := range got.reasons {
							if reason.Code == note {
								notes++
								if !strings.Contains(reason.Detail, " at "+r.at+";") {
									fail("switch time")
								}
							}
						}
						if want := map[bool]int{true: 1}[r.moved]; codes != want || notes != want {
							fail("the switch reason must appear once when it moved the start")
						}
					}
					detail := ""
					for _, reason := range sr.Reasons {
						detail += reason.Detail + "\n"
					}
					if sr.Verdict != r.verdict || !strings.Contains(detail, r.detail) {
						fail("verdict or detail")
					}
					for _, code := range r.codes {
						if !containsString(sr.ReasonCodes, code) {
							fail("missing " + code)
						}
					}
					for _, code := range r.absent {
						if containsString(sr.ReasonCodes, code) {
							fail("unexpected " + code)
						}
					}
					var tried []string
					for _, a := range sr.Interval.Attempts {
						tried = append(tried, a.Start)
					}
					if sr.Interval.Start != r.start || (r.start != "" && sr.Interval.End != wantEnd) || !reflect.DeepEqual(tried, r.tried) {
						fail("interval or attempts")
					}
					if (plan.MarketRequest != nil) != (r.starts != nil) {
						fail("a refused plan must stop before the market request")
					}
					if r.replay != "" {
						driftRequireReplay(t, mgr, det, r.replay)
					}
				}
			})
		})
	}
}
