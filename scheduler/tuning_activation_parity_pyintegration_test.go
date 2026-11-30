//go:build pyintegration

package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func pythonCaptureEvidence(t *testing.T, root, cfgPath, sid, schema string) map[string]any {
	t.Helper()
	script := `import json, sys
sys.path.insert(0, "backtest")
import tune_live_exit as tx
raw = json.load(open(sys.argv[1]))
print(json.dumps(tx.capture_evidence_baseline(raw, sys.argv[2], 1000.0, schema=sys.argv[3])))`
	cmd := exec.Command(filepath.Join(root, ".venv", "bin", "python3"), "-c", script, cfgPath, sid, schema)
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("capture_evidence_baseline: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

func writeParityConfig(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func requireParity(t *testing.T, label string, artifact map[string]any, dimension string, raw []byte, want bool) {
	t.Helper()
	ev, err := tuningEvidenceFromArtifact(artifact, dimension, "hl-a")
	if err != nil {
		t.Fatalf("%s: decode the worker's evidence: %v", label, err)
	}
	proj, err := tuningEvidenceProjectionOf(raw, "hl-a")
	if err != nil {
		t.Fatalf("%s: Go projection: %v", label, err)
	}
	if got := tuningEvidenceEqual(ev, proj); got != want {
		t.Fatalf("%s: parity = %v, want %v", label, got, want)
	}
}

const parityConfigA = `{
  "config_version": 17,
  "default_stop_loss_atr_mult": 1.5,
  "regime": {"enabled": true, "windows": {"slow": {"span": " 2d ", "period": 3}}},
  "user_defaults": {"close": {"tiered_tp_atr": {"tp_tiers": [{"atr_multiple": 2, "close_fraction": 1}]}},
                    "close_profiles": [{"close_name": "tiered_tp_atr", "name": "p1", "match": {"styles": ["trend"]}}]},
  "platforms": {"hyperliquid": {"risk": {"max_drawdown_pct": 30}}, "okx": {}},
  "strategies": [
    {"id": "hl-a", "type": "perps", "platform": "hyperliquid", "args": ["sma_crossover", "BTC", "1h", "--mode=paper"],
     "capital": 1000, "hedge": null, "allowed_regimes": ["ranging", "trending_up"], "paused": true,
     "close_strategy": {"name": "tiered_tp_atr", "params": {"tp_tiers": [{"atr_multiple": 1.5, "close_fraction": 1}]}},
     "stop_loss_atr_mult": 2},
    {"id": "hl-b", "type": "perps", "platform": "hyperliquid", "args": ["sma_crossover", "ETH", "1h", "--mode=paper"],
     "capital": 500, "margin_per_trade_usd": 25}
  ]
}`

const parityConfigAKeyOrder = `{
  "strategies": [
    {"stop_loss_atr_mult": 2.0, "close_strategy": {"params": {"tp_tiers": [{"close_fraction": 1, "atr_multiple": 1.5}]}, "name": "tiered_tp_atr"},
     "paused": true, "allowed_regimes": ["ranging", "trending_up"], "hedge": null, "capital": 1000.0,
     "args": ["sma_crossover", "BTC", "1h", "--mode=paper"], "platform": "hyperliquid", "type": "perps", "id": "hl-a"},
    {"margin_per_trade_usd": 25, "capital": 500, "args": ["sma_crossover", "ETH", "1h", "--mode=paper"],
     "platform": "hyperliquid", "type": "perps", "id": "hl-b"}
  ],
  "platforms": {"okx": {}, "hyperliquid": {"risk": {"max_drawdown_pct": 30}}},
  "user_defaults": {"close_profiles": [{"match": {"styles": ["trend"]}, "name": "p1", "close_name": "tiered_tp_atr"}],
                    "close": {"tiered_tp_atr": {"tp_tiers": [{"close_fraction": 1, "atr_multiple": 2}]}}},
  "regime": {"windows": {"slow": {"period": 3, "span": " 2d "}}, "enabled": true},
  "default_stop_loss_atr_mult": 1.5,
  "config_version": 17
}`

func TestTuningEvidenceProjectionMatchesPythonWorker(t *testing.T) {
	root := pyRepoRoot(t)
	dir := t.TempDir()
	base := writeParityConfig(t, dir, "a.json", parityConfigA)
	for _, dim := range []string{tuningDimensionExit, tuningDimensionGate} {
		art := pythonCaptureEvidence(t, root, base, "hl-a", tuningBaselineSchemaFor(dim))
		requireParity(t, dim+" same bytes", art, dim, []byte(parityConfigA), true)
		requireParity(t, dim+" reordered keys and int/float spelling", art, dim, []byte(parityConfigAKeyOrder), true)
		edits := []struct {
			label string
			from  string
			to    string
			want  bool
		}{
			{"pause-only edit", `"paused": true,`, `"paused": false,`, true},
			{"explicit null becomes missing", `"hedge": null, `, ``, false},
			{"ordered array reversed", `["ranging", "trending_up"]`, `["trending_up", "ranging"]`, false},
			{"span window before conversion", `" 2d "`, `"2d"`, false},
			{"root default stop", `"default_stop_loss_atr_mult": 1.5`, `"default_stop_loss_atr_mult": 1.6`, false},
			{"selected close profile", `"name": "p1"`, `"name": "p2"`, false},
			{"platform risk", `"max_drawdown_pct": 30`, `"max_drawdown_pct": 31`, false},
			{"peer sizing", `"margin_per_trade_usd": 25`, `"margin_per_trade_usd": 26`, false},
		}
		for _, e := range edits {
			if !strings.Contains(parityConfigA, e.from) {
				t.Fatalf("edit %q does not apply", e.label)
			}
			requireParity(t, dim+" "+e.label, art, dim, []byte(strings.Replace(parityConfigA, e.from, e.to, 1)), e.want)
		}
		missing := map[string]any{}
		for k, v := range art {
			missing[k] = v
		}
		strategy := map[string]any{}
		for k, v := range art["strategy"].(map[string]any) {
			if k != "close_strategies" {
				strategy[k] = v
			}
		}
		missing["strategy"] = strategy
		if _, err := tuningEvidenceFromArtifact(missing, dim, "hl-a"); err == nil {
			t.Fatalf("%s: an evidence baseline missing a field wrapper decoded", dim)
		}
	}
	art := pythonCaptureEvidence(t, root, base, "hl-a", tuningExitBaselineSchema)
	if _, err := tuningEvidenceFromArtifact(art, tuningDimensionGate, "hl-a"); err == nil {
		t.Fatal("an exit baseline decoded as gate evidence")
	}
}

func TestTuningActivationAppliesRealWorkerExitArtifact(t *testing.T) {
	root := pyRepoRoot(t)
	bin := pyintegrationBinary(t)
	prev := tuningActivationHandlerWaitFor
	tuningActivationHandlerWaitFor = 10 * time.Second
	defer func() { tuningActivationHandlerWaitFor = prev }()
	h := newActivationHarness(t, activationTargetStrategy(nil), nil)

	outDir := filepath.Join(h.dir, "worker")
	artifactPath := filepath.Join(h.dir, "artifact.json")
	cmd := exec.Command(filepath.Join(root, ".venv", "bin", "python3"), "backtest/tune_live.py",
		"--config", h.configPath, "--strategy", actTarget, "--dimension", "exit", "--dry-run",
		"--out-dir", outDir, "--json", artifactPath)
	cmd.Dir = root
	cmd.Env = append(os.Environ(), tuningValidatorEnv+"="+bin)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("tune_live exit dry run: %v\n%s", err, out)
	}
	raw, err := os.ReadFile(artifactPath)
	if err != nil {
		t.Fatal(err)
	}
	var art map[string]any
	if err := json.Unmarshal(raw, &art); err != nil {
		t.Fatal(err)
	}
	entry := art["strategies"].([]any)[0].(map[string]any)
	if entry["status"] != "dry_run" {
		t.Fatalf("worker status = %v (%v)", entry["status"], entry["error"])
	}
	evidence := entry["evidence_baseline"].(map[string]any)
	ev, err := tuningEvidenceFromArtifact(evidence, tuningDimensionExit, actTarget)
	if err != nil {
		t.Fatalf("decode the worker's evidence baseline: %v", err)
	}
	proj, _ := tuningEvidenceProjectionOf(h.configBytes(), actTarget)
	if !tuningEvidenceEqual(ev, proj) {
		t.Fatal("the real worker's evidence baseline does not match the Go projection of the same config")
	}
	var payload map[string]any
	for _, c := range entry["candidates"].([]any) {
		row := c.(map[string]any)
		if row["status"] == "valid" {
			payload = row["spec"].(map[string]any)
			break
		}
	}
	if payload == nil {
		t.Fatal("the worker produced no valid exit candidate")
	}
	key := h.seedRun("20261130T000000000000000Z-realworker1", tuningDimensionExit, payload, evidence)
	rr := h.postWithBoundary(key)
	if rr.Code != 200 {
		t.Fatalf("apply of the worker's candidate = %d %s", rr.Code, rr.Body.String())
	}
	got := tuningValidateReportFor(h.cfg, actTarget)
	if !jsonEqual(got.CloseStrategy, payload["close_strategy"]) {
		t.Fatalf("effective close = %v, want the worker's %v", got.CloseStrategy, payload["close_strategy"])
	}
}

func TestTuningDashboardWorkerInvokesInstalledValidator(t *testing.T) {
	root := pyRepoRoot(t)
	bin := pyintegrationBinary(t)
	dir := t.TempDir()
	path := writeActivationConfig(t, dir, activationTargetStrategy(nil), nil)
	prevExe := tuningSchedulerExecutable
	defer func() { tuningSchedulerExecutable = prevExe }()
	prevWD, _ := os.Getwd()
	if err := os.Chdir(root); err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(prevWD)

	run := func(exe string) map[string]any {
		tuningSchedulerExecutable = func() (string, error) { return exe, nil }
		runDir := filepath.Join(dir, "run-"+filepath.Base(exe))
		if err := os.MkdirAll(runDir, 0o700); err != nil {
			t.Fatal(err)
		}
		spec := tuningRunSpec{StrategyIDs: []string{actTarget}, Overrides: map[string]tuningStrategyOverrides{actTarget: {Dimension: tuningDimensionExit}}}
		if err := writeTuningJSON(filepath.Join(runDir, tuningRunOverridesFile), spec.Overrides); err != nil {
			t.Fatal(err)
		}
		job := tuningRunJob{ID: "x", RunDir: runDir, ConfigPath: path, CacheDBPath: filepath.Join(dir, "cache.sqlite3"), Spec: spec}
		prevSpawn := tuningProcessSpawner
		tuningProcessSpawner = func(ctx context.Context, script string, args []string, env map[string]string) ([]byte, []byte, error) {
			return prevSpawn(ctx, script, append(args, "--dry-run"), env)
		}
		defer func() { tuningProcessSpawner = prevSpawn }()
		_ = runTuningProcess(context.Background(), job)
		results, err := readTuningResults(filepath.Join(runDir, tuningRunResultsFile))
		if err != nil {
			t.Fatalf("worker results: %v", err)
		}
		return results["strategies"].([]any)[0].(map[string]any)
	}

	ok := run(bin)
	if ok["status"] != "dry_run" {
		t.Fatalf("worker with the installed validator = %v %v", ok["status"], ok["error"])
	}
	fake := filepath.Join(dir, "go-trader-old")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\necho '{\"capabilities\":[]}'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	refused := run(fake)
	if refused["status"] != "preflight_failed" || !strings.Contains(refused["error"].(string), "validator_unavailable") {
		t.Fatalf("worker with a validator missing the capability = %v %v", refused["status"], refused["error"])
	}
}
