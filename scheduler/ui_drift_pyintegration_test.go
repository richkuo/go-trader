//go:build pyintegration

package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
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

func driftRealChildFixture(t *testing.T, sc lvScenario, check func(t *testing.T, mgr *driftRunManager, part RiskPartition, runAndWait func(*testing.T, string) driftRunDetail)) {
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
	mgr.runner = makeDriftWorkerRunner(deps)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mgr.start(ctx)
	defer mgr.stop()

	part := partitionFor(h.cfg.Strategies[0])
	runAndWait := func(t *testing.T, mode string) driftRunDetail {
		t.Helper()
		rec, err := mgr.enqueue(driftRunSpec{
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
		})
		if err != nil {
			t.Fatalf("enqueue(%s): %v", mode, err)
		}
		deadline := time.Now().Add(45 * time.Second)
		for time.Now().Before(deadline) {
			cur, _ := mgr.record(rec.ID)
			if driftRunStatusIsTerminal(cur.Status) {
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

func TestBacktestDriftRealChildFixtureRun(t *testing.T) {
	driftRealChildFixture(t, driftScenario(t, "clean"), func(t *testing.T, mgr *driftRunManager, part RiskPartition, runAndWait func(*testing.T, string) driftRunDetail) {
		t.Run("StrictRefusesWithConcreteReasons", func(t *testing.T) {
			det := runAndWait(t, "strict")
			if det.Summary == nil || len(det.Summary.Strategies) != 1 {
				t.Fatalf("unexpected summary: %+v", det.Summary)
			}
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
	driftRealChildFixture(t, driftScenario(t, "control_acted"), func(t *testing.T, mgr *driftRunManager, part RiskPartition, runAndWait func(*testing.T, string) driftRunDetail) {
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
