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

const lvProjectionParityScript = `
import json, sys
sys.path.insert(0, "backtest")
import ledger_compare as lc
import ledger_evidence as le
raw_path, projection_path, sid = sys.argv[1], sys.argv[2], sys.argv[3]
raw = json.load(open(raw_path))
projection = json.load(open(projection_path))
strategy = next(s for s in raw["strategies"] if s["id"] == sid)
src = "pyintegration raw configuration"
raw_fields = {k: {"status": "verified", "source": src, "present": k in strategy, "value": strategy.get(k)}
              for k in lc.STOP_EVIDENCE_FIELDS}
defaults = {"default_stop_loss_atr_mult": ("default_stop_loss_atr_mult" in raw, raw.get("default_stop_loss_atr_mult")),
            "user_close_defaults": (False, None), "user_regime_atr_defaults": (False, None),
            "platform_max_drawdown_pct": (False, None)}
raw_seg = {"effective_from": "2026-01-01T00:00:00Z", "effective_to": None, "strategy": strategy,
           "regime": raw.get("regime") or {}, "portfolio_risk": raw.get("portfolio_risk") or {},
           "status": "verified", "rule": "attested", "evidence": src, "basis": "raw_config",
           "stop_defaults": {k: {"status": "verified", "source": src, "present": p, "value": v if p else None}
                             for k, (p, v) in defaults.items()},
           "stop_evidence": {"raw_fields": raw_fields,
                             "leverage_origin": {"status": "verified", "source": src,
                                                 "value": "config" if (strategy.get("leverage") or 0) > 0 else "default"},
                             "regime_atr_window": {"status": "verified", "source": src,
                                                   "present": "regime_atr_window" in strategy,
                                                   "value": strategy.get("regime_atr_window")}}}
t0 = le.parse_instant("2026-01-01T00:00:00Z", "t0")
seg = {"run_id": "r", "start_seq": 1, "first_seq": 1, "last_seq": 1, "first_at": t0, "last_at": t0,
       "digest": "d", "revision_seq": 1, "source_commit": "c"}
loader_seg = le.projection_segment(projection, {"revision_seq": 1, "owner_key": "o"}, seg, True)
out = {}
for name, s, version in (("raw", raw_seg, 4), ("projection", loader_seg, 5)):
    v = lc.resolve_historical_stops(s, version, "strict")
    out[name] = {"owner": v["owner"], "inputs": lc._jsonable_stop_inputs(v["kwargs"]) if v.get("kwargs") else None,
                 "invalid": [r for r in v["refusals"] if r["reason"] in ("stop_configuration_invalid", "stop_evidence_contradictory")]}
print(json.dumps(out, sort_keys=True))
`

func lvPython(t *testing.T, root string, args ...string) []byte {
	t.Helper()
	cmd := exec.Command(filepath.Join(root, ".venv", "bin", "python3"), args...)
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		stderr := ""
		if ee, ok := err.(*exec.ExitError); ok {
			stderr = string(ee.Stderr)
		}
		t.Fatalf("python %v: %v\n%s\n%s", args, err, out, stderr)
	}
	return out
}

func TestLedgerInProcessProjectionMatchesRawConfigStops(t *testing.T) {
	root := htfITRoot(t)
	cases := map[string]map[string]interface{}{
		"fixed_pct":      {"stop_loss_pct": 3.0},
		"fixed_atr":      {"stop_loss_atr_mult": 2.0, "stop_loss_pct": nil},
		"default_atr":    {"stop_loss_pct": nil},
		"trailing_pct":   {"trailing_stop_pct": 2.0, "stop_loss_pct": nil},
		"margin_percent": {"stop_loss_margin_pct": 20.0, "stop_loss_pct": nil, "leverage": 3.0},
	}
	for name, extra := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			sc := sjStrategy("hl-p", 1000, nil)
			for k, v := range extra {
				if v == nil {
					delete(sc, k)
				} else {
					sc[k] = v
				}
			}
			cfgPath := filepath.Join(dir, "config.json")
			sjWriteConfig(t, cfgPath, dir, nil, sc)
			cfg := sjLoad(t, cfgPath)
			raw, _, err := settingsProjectionCanonical(buildSettingsProjection(cfg, cfg.Strategies[0]))
			if err != nil {
				t.Fatal(err)
			}
			projPath := filepath.Join(dir, "projection.json")
			if err := os.WriteFile(projPath, raw, 0o600); err != nil {
				t.Fatal(err)
			}
			var got map[string]struct {
				Owner   *string                `json:"owner"`
				Inputs  map[string]interface{} `json:"inputs"`
				Invalid []interface{}          `json:"invalid"`
			}
			if err := json.Unmarshal(lvPython(t, root, "-c", lvProjectionParityScript, cfgPath, projPath, "hl-p"), &got); err != nil {
				t.Fatal(err)
			}
			r, p := got["raw"], got["projection"]
			if r.Owner == nil || p.Owner == nil || *r.Owner != *p.Owner {
				t.Fatalf("the projection segment resolves stop owner %v, the raw configuration %v", p.Owner, r.Owner)
			}
			rb, _ := json.Marshal(r.Inputs)
			pb, _ := json.Marshal(p.Inputs)
			if string(rb) != string(pb) {
				t.Fatalf("stop engine inputs differ:\nraw        %s\nprojection %s", rb, pb)
			}
			if len(p.Invalid) != 0 {
				t.Fatalf("the projection segment must resolve without contradiction, got %v", p.Invalid)
			}
		})
	}
}

func TestLedgerInProcessGoToPythonChain(t *testing.T) {
	root := htfITRoot(t)
	sc := lvScenarios()[0]
	sjSetSource(t, sjTestCommit)
	clk := lvUseClock(t, "2026-01-04T00:00:00Z")
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	sjWriteConfig(t, cfgPath, dir, nil, sjStrategy("hl-ev", 1000, nil))
	h := sjStart(t, dir, cfgPath)
	defer h.stop()
	sc.run(t, h, clk, filepath.Join(dir, "state.db"))
	work := t.TempDir()
	if out, err := exec.Command("cp", "-R", filepath.Join(root, "backtest", "testdata", "ledger_export", "market"), work).CombinedOutput(); err != nil {
		t.Fatalf("copy market fixture: %v %s", err, out)
	}
	res, err := exportLedgerInProcess(context.Background(), ledgerInProcessRequest{
		Store: h.store, Journal: h.j, Config: h.cfg, ConfigPath: cfgPath, Partition: partitionFor(h.cfg.Strategies[0]),
		StrategyID: "hl-ev", OutputPath: filepath.Join(work, "export.json"), Clock: func() time.Time { return lvAt("2026-01-07T00:00:00Z") },
	})
	if err != nil {
		t.Fatal(err)
	}
	input := filepath.Join(work, "input.json")
	lvPython(t, root, "backtest/ledger_evidence.py", "--export", res.Path, "--market-manifest", filepath.Join(work, "market", "manifest.json"),
		"--dataset", "BTC 1h", "--window", "comparison", "--output", input)
	report := filepath.Join(work, "report.json")
	cmd := exec.Command(filepath.Join(root, ".venv", "bin", "python3"), "backtest/ledger_compare.py", "--export", res.Path, "--comparison-input", input, "--output", report)
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 1 {
		t.Fatalf("the comparison must finish not-strict (exit 1), got %v\n%s", err, out)
	}
	data, err := os.ReadFile(report)
	if err != nil {
		t.Fatal(err)
	}
	var rep struct {
		Outcome    string `json:"outcome"`
		Provenance struct {
			InputBinding    map[string]bool `json:"input_binding"`
			AdoptedEvidence struct {
				Bound bool `json:"bound"`
				Match bool `json:"derived_sections_match"`
			} `json:"adopted_evidence"`
		} `json:"provenance"`
		StartingState map[string]struct {
			Status string `json:"status"`
		} `json:"starting_state"`
		Eligibility struct {
			Refusals []struct {
				Reason string `json:"reason"`
			} `json:"refusals"`
		} `json:"eligibility"`
	}
	if err := json.Unmarshal(data, &rep); err != nil {
		t.Fatal(err)
	}
	for k, ok := range rep.Provenance.InputBinding {
		if !ok {
			t.Fatalf("binding %s failed on a fresh Go export", k)
		}
	}
	if !rep.Provenance.AdoptedEvidence.Bound || !rep.Provenance.AdoptedEvidence.Match {
		t.Fatalf("the derived sections must re-derive from the bound export, got %+v", rep.Provenance.AdoptedEvidence)
	}
	if rep.StartingState["cash_usd"].Status != "verified" || rep.StartingState["inventory"].Status != "verified" {
		t.Fatalf("clean coverage must verify the starting state, got %+v", rep.StartingState)
	}
	controls := false
	for _, r := range rep.Eligibility.Refusals {
		if r.Reason == "control_span_incomplete" {
			controls = true
		}
	}
	if rep.Outcome != "refused" || !controls || strings.Contains(string(data), `"label": "consistent"`) {
		t.Fatalf("spans with no observed scheduler pass must refuse the comparison with control_span_incomplete, got outcome %s %+v", rep.Outcome, rep.Eligibility.Refusals)
	}
}
