package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func writeTuningValidateConfig(t *testing.T, strategies []map[string]any) string {
	t.Helper()
	list := make([]any, len(strategies))
	for i := range strategies {
		list[i] = strategies[i]
	}
	raw, err := json.Marshal(map[string]any{"config_version": 17, "strategies": list})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func hlTuningValidateStrategy(id string, closeRef map[string]any, extra map[string]any) map[string]any {
	sc := map[string]any{
		"id": id, "type": "perps", "platform": "hyperliquid", "script": "shared_scripts/check_hyperliquid.py",
		"args": []any{"sma_crossover", "BTC", "1h", "--mode=paper"}, "capital": 1000, "leverage": 2,
		"max_drawdown_pct": 40, "interval_seconds": 3600,
		"open_strategy":  map[string]any{"name": "sma_crossover", "params": map[string]any{}},
		"close_strategy": closeRef,
	}
	for k, v := range extra {
		sc[k] = v
	}
	return sc
}

func TestTuningValidateReportsEffectiveCloseAndStop(t *testing.T) {
	ladder := []any{
		map[string]any{"atr_multiple": 1.5, "close_fraction": 0.4},
		map[string]any{"atr_multiple": 3.0, "close_fraction": 1.0},
	}
	cases := []struct {
		name       string
		sc         map[string]any
		strategyID string
		wantCode   int
		check      func(t *testing.T, rep tuningValidateReport)
	}{
		{
			name: "explicit ladder and stop",
			sc: hlTuningValidateStrategy("hl-a", map[string]any{"name": "tiered_tp_atr", "params": map[string]any{"tp_tiers": ladder}},
				map[string]any{"stop_loss_atr_mult": 2.5}),
			strategyID: "hl-a", wantCode: 0,
			check: func(t *testing.T, rep tuningValidateReport) {
				if rep.CloseStrategy == nil || rep.CloseStrategy.Name != "tiered_tp_atr" {
					t.Fatalf("close = %#v", rep.CloseStrategy)
				}
				if rep.Stop == nil || rep.Stop.StopLossATRMult == nil || *rep.Stop.StopLossATRMult != 2.5 || rep.Stop.TrailingStopATRMult != nil {
					t.Fatalf("stop = %#v", rep.Stop)
				}
			},
		},
		{
			name:       "default scalar stop is effective",
			sc:         hlTuningValidateStrategy("hl-b", map[string]any{"name": "tiered_tp_atr", "params": map[string]any{"use_defaults": true}}, nil),
			strategyID: "hl-b", wantCode: 0,
			check: func(t *testing.T, rep tuningValidateReport) {
				if rep.Stop == nil || rep.Stop.StopLossATRMult == nil || *rep.Stop.StopLossATRMult != DefaultStopLossATRMult {
					t.Fatalf("stop = %#v, want the default stop_loss_atr_mult", rep.Stop)
				}
			},
		},
		{
			name:       "missing strategy",
			sc:         hlTuningValidateStrategy("hl-c", map[string]any{"name": "tiered_tp_atr", "params": map[string]any{"use_defaults": true}}, nil),
			strategyID: "hl-missing", wantCode: 1,
			check: func(t *testing.T, rep tuningValidateReport) {
				if rep.OK || rep.Error == "" {
					t.Fatalf("missing strategy report = %#v", rep)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeTuningValidateConfig(t, []map[string]any{tc.sc})
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var stdout, stderr bytes.Buffer
			code := runTuningValidateTo([]string{"--config", path, "--strategy", tc.strategyID}, &stdout, &stderr)
			if code != tc.wantCode {
				t.Fatalf("exit = %d, want %d (stdout %s stderr %s)", code, tc.wantCode, stdout.String(), stderr.String())
			}
			var rep tuningValidateReport
			if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &rep); err != nil {
				t.Fatalf("stdout is not one JSON report: %v: %q", err, stdout.String())
			}
			if rep.Schema != tuningValidateSchema {
				t.Fatalf("schema = %q", rep.Schema)
			}
			tc.check(t, rep)
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(before, after) {
				t.Fatal("tuning-validate must not write the config")
			}
		})
	}
	t.Run("usage errors exit 2", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		if code := runTuningValidateTo([]string{"--config", "x.json"}, &stdout, &stderr); code != 2 {
			t.Fatalf("missing --strategy exit = %d", code)
		}
	})
}

func TestTuningValidateReportsTheResolvedGate(t *testing.T) {
	sc := hlTuningValidateStrategy("hl-g", map[string]any{"name": "tiered_tp_atr", "params": map[string]any{"use_defaults": true}},
		map[string]any{"stop_loss_atr_mult": 2.0, "allowed_regimes": []any{"trending_up", "ranging"}, "regime_gate_on_failure": "closed"})
	list := []any{sc}
	raw, err := json.Marshal(map[string]any{"config_version": 17, "strategies": list,
		"regime": map[string]any{"enabled": true, "period": 14, "adx_threshold": 20}})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := runTuningValidateTo([]string{"--config", path, "--strategy", "hl-g"}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit = %d (stdout %s stderr %s)", code, stdout.String(), stderr.String())
	}
	var rep tuningValidateReport
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &rep); err != nil {
		t.Fatal(err)
	}
	g := rep.Gate
	if g == nil || !g.RegimeEnabled || g.GateOnFailure != RegimeGateOnFailureClosed || g.GateClassifier != regimeClassifierADX {
		t.Fatalf("gate = %#v", g)
	}
	if len(g.AllowedRegimes) != 2 || g.AllowedRegimes[0] != "trending_up" || g.AllowedRegimes[1] != "ranging" {
		t.Fatalf("allowed_regimes = %v, want the authored order", g.AllowedRegimes)
	}
	want := []string{"ranging", "trending_down", "trending_up"}
	if len(g.GateVocabulary) != len(want) {
		t.Fatalf("vocabulary = %v", g.GateVocabulary)
	}
	for i := range want {
		if g.GateVocabulary[i] != want[i] {
			t.Fatalf("vocabulary = %v, want %v", g.GateVocabulary, want)
		}
	}
}
