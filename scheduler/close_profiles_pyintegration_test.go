//go:build pyintegration

package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const closeProfileParityDriver = `
import json, sys
root = sys.argv[1]
sys.path[:0] = [root, root + "/shared_tools", root + "/shared_strategies/close"]
from tiered_tp_atr import ladder_for
from tiered_tp_atr_regime import regime_ladder_for
from post_tp_sl import parse_strategy_tp_sl_after_rules
cases = json.load(sys.stdin)
out = []
for case in cases:
    params, label = case["params"], case["label"]
    if case["legacy"]:
        ladder = regime_ladder_for(params, label, True).get("tiers") or []
    else:
        ladder = ladder_for(params, True)
    rules, errs = parse_strategy_tp_sl_after_rules([{"name": case["name"], "params": params}], regime=label or None)
    out.append({"tiers": [[float(m), float(f)] for m, f in ladder],
                "sl_after": [r.kind for r in rules.per_tier], "errors": list(errs)})
print(json.dumps(out))
`

func closeProfileTestConfig(profiles []map[string]interface{}, mutate func(strategies []map[string]interface{})) map[string]interface{} {
	strategy := func(id, open, tf, closeName string, params map[string]interface{}) map[string]interface{} {
		return map[string]interface{}{
			"id": id, "type": "perps", "platform": "hyperliquid", "script": "shared_scripts/check_hyperliquid.py",
			"args": []interface{}{open, "BTC", tf, "--mode=paper"}, "capital": 1000, "leverage": 2,
			"max_drawdown_pct": 40, "interval_seconds": 3600,
			"close_strategy": map[string]interface{}{"name": closeName, "params": params},
		}
	}
	ud := func() map[string]interface{} { return map[string]interface{}{"use_defaults": true} }
	strategies := []map[string]interface{}{
		strategy("hl-trend-1h", "donchian_breakout", "1h", "tiered_tp_atr_live", ud()),
		strategy("hl-trend-30m", "donchian_breakout", "30m", "tiered_tp_atr_live", ud()),
		strategy("hl-mr-15m", "rsi", "15m", "tiered_tp_atr", ud()),
		strategy("hl-legacy-4h", "ema_crossover", "4h", "tiered_tp_atr_regime", ud()),
		strategy("hl-ratchet-1h", "rsi", "1h", "trailing_tp_ratchet_regime", ud()),
	}
	if mutate != nil {
		mutate(strategies)
	}
	list := make([]interface{}, len(strategies))
	for i := range strategies {
		list[i] = strategies[i]
	}
	cfg := map[string]interface{}{
		"config_version": 20, "interval_seconds": 3600, "log_dir": "logs", "db_file": "state.db",
		"regime":     map[string]interface{}{"enabled": true, "timeframe": "4h"},
		"strategies": list,
	}
	if profiles != nil {
		items := make([]interface{}, len(profiles))
		for i := range profiles {
			items[i] = profiles[i]
		}
		cfg["user_defaults"] = map[string]interface{}{"close_profiles": items}
	}
	return cfg
}

func closeProfileTestProfiles() []map[string]interface{} {
	tier := func(m, f float64) map[string]interface{} {
		return map[string]interface{}{"atr_multiple": m, "close_fraction": f}
	}
	regimeTier := func(trend, ranging, f float64) map[string]interface{} {
		return map[string]interface{}{"close_fraction": f, "trend_regime": map[string]interface{}{
			"trending_up": map[string]interface{}{"atr_multiple": trend}, "trending_down": map[string]interface{}{"atr_multiple": trend},
			"ranging": map[string]interface{}{"atr_multiple": ranging}}}
	}
	ratchet := func() []interface{} {
		return []interface{}{
			map[string]interface{}{"atr_multiple": 1.0, "close_fraction": 0.3, "trailing_mult_after": 1.0},
			map[string]interface{}{"atr_multiple": 2.0, "close_fraction": 0.6, "trailing_mult_after": 0.8},
		}
	}
	legacyFirst := regimeTier(2, 1, 0.5)
	legacyFirst["sl_after"] = "breakeven"
	trendFirst := tier(2, 0.3)
	trendFirst["sl_after"] = "breakeven"
	return []map[string]interface{}{
		{"name": "trend-1h", "close_name": "tiered_tp_atr_live", "match": map[string]interface{}{"styles": []interface{}{"trend"}, "timeframes": []interface{}{"1h"}},
			"tp_tiers": []interface{}{trendFirst, tier(4, 0.6), tier(6, 1)}},
		{"name": "trend-any", "close_name": "tiered_tp_atr_live", "match": map[string]interface{}{"styles": []interface{}{"trend"}},
			"tp_tiers": []interface{}{tier(3, 0.5), tier(5, 1)}},
		{"name": "mr-short", "close_name": "tiered_tp_atr", "match": map[string]interface{}{"styles": []interface{}{"mean_reversion"}, "timeframes": []interface{}{"5m", "15m"}},
			"tp_tiers": []interface{}{tier(0.8, 0.5), tier(1.6, 1)}},
		{"name": "legacy-trend", "close_name": "tiered_tp_atr_regime", "match": map[string]interface{}{"styles": []interface{}{"trend"}, "timeframes": []interface{}{"4h"}},
			"tp_tiers": []interface{}{legacyFirst, regimeTier(4, 2, 1)}},
		{"name": "ratchet-mr", "close_name": "trailing_tp_ratchet_regime", "match": map[string]interface{}{"styles": []interface{}{"mean_reversion"}},
			"tp_tiers": map[string]interface{}{"trending_up": ratchet(), "trending_down": ratchet(), "ranging": ratchet()},
			"trailing_stop_atr_mult_regime": map[string]interface{}{"trend_regime": map[string]interface{}{
				"trending_up": map[string]interface{}{"atr_multiple": 2.0}, "trending_down": map[string]interface{}{"atr_multiple": 2.0},
				"ranging": map[string]interface{}{"atr_multiple": 1.2}}}},
	}
}

func writeCloseProfileTestConfig(t *testing.T, dir, name string, cfg map[string]interface{}) string {
	t.Helper()
	blob, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, blob, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func closeProfileTestStrategy(t *testing.T, cfg *Config, id string) StrategyConfig {
	t.Helper()
	for _, sc := range cfg.Strategies {
		if sc.ID == id {
			return sc
		}
	}
	t.Fatalf("strategy %s not loaded", id)
	return StrategyConfig{}
}

func TestCloseProfilesResolveThroughRealCatalogAndMatchPythonLadders(t *testing.T) {
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path := writeCloseProfileTestConfig(t, dir, "profiles.json", closeProfileTestConfig(closeProfileTestProfiles(), nil))
	t.Chdir(root)
	cfg, err := LoadConfigReadOnly(path)
	if err != nil {
		t.Fatalf("LoadConfigReadOnly: %v", err)
	}
	want := map[string]string{
		"hl-trend-1h":   "trend-1h",
		"hl-trend-30m":  "trend-any",
		"hl-mr-15m":     "mr-short",
		"hl-legacy-4h":  "legacy-trend",
		"hl-ratchet-1h": "ratchet-mr",
	}
	for id, profile := range want {
		if got := closeProfileAppliedName(closeProfileTestStrategy(t, cfg, id)); got != profile {
			t.Fatalf("%s: applied profile %q, want %q", id, got, profile)
		}
	}
	ratchet := closeProfileTestStrategy(t, cfg, "hl-ratchet-1h")
	if !ratchet.TrailingStopATRMultRegime.IsConfigured() || ratchet.StopLossATRMult != nil {
		t.Fatalf("ratchet opening trail must come from the profile without a scalar default stop: %+v", ratchet.StopLossATRMult)
	}
	if hyperliquidPlacesOnChainTPs(ratchet) || len(strategyTPTiersForRegime(ratchet, "ranging")) != 0 {
		t.Fatal("the regime ratchet must not acquire exchange take-profit ownership from a profile")
	}

	type parityCase struct {
		Name   string                 `json:"name"`
		Params map[string]interface{} `json:"params"`
		Label  string                 `json:"label"`
		Legacy bool                   `json:"legacy"`
	}
	var cases []parityCase
	var goTiers [][]hlProtectionTier
	var goSLAfter [][]string
	for _, id := range []string{"hl-trend-1h", "hl-mr-15m", "hl-legacy-4h"} {
		sc := closeProfileTestStrategy(t, cfg, id)
		legacy := sc.CloseStrategy.Name == "tiered_tp_atr_regime"
		labels := []string{""}
		if legacy {
			labels = canonicalTrendRegimeLabels
			if _, ok := sc.CloseStrategy.Params["use_defaults"]; ok {
				t.Fatalf("%s: the resolved legacy close must consume the use_defaults selector", id)
			}
		}
		for _, label := range labels {
			cases = append(cases, parityCase{Name: sc.CloseStrategy.Name, Params: sc.CloseStrategy.Params, Label: label, Legacy: legacy})
			goTiers = append(goTiers, strategyTPTiersForRegime(sc, label))
			rules, errs := parseStrategyTPSLAfterRulesForRegime(sc, canonicalTrendRegimeLabels, label)
			if len(errs) > 0 {
				t.Fatalf("%s: sl_after rules: %v", id, errs)
			}
			kinds := make([]string, len(rules.PerTier))
			for i, r := range rules.PerTier {
				kinds[i] = r.Kind
			}
			goSLAfter = append(goSLAfter, kinds)
		}
	}
	stdin, err := json.Marshal(cases)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(filepath.Join(root, ".venv", "bin", "python3"), "-I", "-c", closeProfileParityDriver, root)
	cmd.Stdin = strings.NewReader(string(stdin))
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("python parity driver: %v: %s", err, stderr.String())
	}
	var py []struct {
		Tiers   [][2]float64 `json:"tiers"`
		SLAfter []string     `json:"sl_after"`
		Errors  []string     `json:"errors"`
	}
	if err := json.Unmarshal(out, &py); err != nil {
		t.Fatalf("decode python parity output %s: %v", out, err)
	}
	for i, c := range cases {
		if len(py[i].Errors) > 0 {
			t.Fatalf("%s %q: python errors %v", c.Name, c.Label, py[i].Errors)
		}
		got := make([][2]float64, len(goTiers[i]))
		for j, tier := range goTiers[i] {
			got[j] = [2]float64{tier.Multiple, tier.Fraction}
		}
		if len(got) < 2 || !reflect.DeepEqual(got, py[i].Tiers) {
			t.Fatalf("%s %q: Go protection tiers %v, Python resting ladder %v", c.Name, c.Label, got, py[i].Tiers)
		}
		wantFirst := "breakeven"
		if c.Name == "tiered_tp_atr" {
			wantFirst = ""
		}
		if !reflect.DeepEqual(goSLAfter[i], py[i].SLAfter) || len(goSLAfter[i]) == 0 || goSLAfter[i][0] != wantFirst {
			t.Fatalf("%s %q: Go tier sl_after %v, Python %v", c.Name, c.Label, goSLAfter[i], py[i].SLAfter)
		}
	}
}

func TestCloseProfileReloadKeepsOpenExitsAndAppliesFlatChanges(t *testing.T) {
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	basePath := writeCloseProfileTestConfig(t, dir, "base.json", closeProfileTestConfig(closeProfileTestProfiles(), nil))
	t.Chdir(root)
	load := func(name string, cfg map[string]interface{}) *Config {
		t.Helper()
		next, err := LoadConfigReadOnly(writeCloseProfileTestConfig(t, dir, name, cfg))
		if err != nil {
			t.Fatalf("load %s: %v", name, err)
		}
		return next
	}
	openState := func(cfg *Config, id string) *AppState {
		state := NewAppState()
		for _, sc := range cfg.Strategies {
			ss := NewStrategyState(sc)
			if sc.ID == id {
				ss.Positions["BTC"] = &Position{Symbol: "BTC", Quantity: 1, InitialQuantity: 1, AvgCost: 100, EntryATR: 2, Side: "long", Regime: "ranging"}
			}
			state.Strategies[sc.ID] = ss
		}
		return state
	}
	editTiers := func() []map[string]interface{} {
		p := closeProfileTestProfiles()
		p[0]["tp_tiers"] = []interface{}{
			map[string]interface{}{"atr_multiple": 2.5, "close_fraction": 0.3, "sl_after": "breakeven"},
			map[string]interface{}{"atr_multiple": 4.0, "close_fraction": 0.6},
			map[string]interface{}{"atr_multiple": 6.0, "close_fraction": 1.0},
		}
		return p
	}
	reorder := func() []map[string]interface{} {
		p := closeProfileTestProfiles()
		p[0], p[1] = p[1], p[0]
		return p
	}
	cases := []struct {
		name   string
		next   map[string]interface{}
		openID string
		reject bool
	}{
		{"edit_open", closeProfileTestConfig(editTiers(), nil), "hl-trend-1h", true},
		{"reorder_open", closeProfileTestConfig(reorder(), nil), "hl-trend-1h", true},
		{"removal_open", closeProfileTestConfig(nil, func(s []map[string]interface{}) {
			s[4]["trailing_stop_atr_mult_regime"] = closeProfileTestProfiles()[4]["trailing_stop_atr_mult_regime"]
		}), "hl-mr-15m", true},
		{"edit_flat", closeProfileTestConfig(editTiers(), nil), "hl-mr-15m", false},
		{"source_only_open", closeProfileTestConfig(closeProfileTestProfiles(), func(s []map[string]interface{}) {
			params := s[1]["close_strategy"].(map[string]interface{})["params"].(map[string]interface{})
			params["tp_tiers"] = closeProfileTestProfiles()[1]["tp_tiers"]
		}), "hl-trend-30m", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := LoadConfigReadOnly(basePath)
			if err != nil {
				t.Fatal(err)
			}
			state := openState(cfg, tc.openID)
			before := closeProfileTestStrategy(t, cfg, tc.openID)
			beforePlan, ok := buildHyperliquidProtectionPlan(before, state.Strategies[tc.openID].Positions["BTC"], 0)
			if !ok {
				t.Fatal("expected a protection plan for the open position")
			}
			beforeProfile := closeProfileAppliedName(before)
			beforeUserDefaults := cloneUserDefaults(cfg.UserDefaults)
			beforeTiers := map[string][]hlProtectionTier{}
			for _, sc := range cfg.Strategies {
				beforeTiers[sc.ID] = strategyTPTiers(sc)
			}
			next := load(tc.name+".json", tc.next)
			_, err = applyHotReloadConfig(cfg, next, state, nil, nil)
			after := closeProfileTestStrategy(t, cfg, tc.openID)
			afterPlan, _ := buildHyperliquidProtectionPlan(after, state.Strategies[tc.openID].Positions["BTC"], 0)
			if tc.reject {
				if err == nil || !strings.Contains(err.Error(), "close_profiles change alters the effective exit") {
					t.Fatalf("reload error = %v, want an open-position close profile rejection", err)
				}
				if !reflect.DeepEqual(beforePlan.Tiers, afterPlan.Tiers) || closeProfileAppliedName(after) != beforeProfile {
					t.Fatalf("a rejected reload changed the active exit: %v -> %v (%q -> %q)", beforePlan.Tiers, afterPlan.Tiers, beforeProfile, closeProfileAppliedName(after))
				}
				if !reflect.DeepEqual(cfg.UserDefaults, beforeUserDefaults) {
					t.Fatal("a rejected reload changed user_defaults")
				}
				for _, sc := range cfg.Strategies {
					if !reflect.DeepEqual(strategyTPTiers(sc), beforeTiers[sc.ID]) {
						t.Fatalf("a rejected reload changed %s, a strategy outside the open position", sc.ID)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("reload rejected: %v", err)
			}
			if tc.name == "edit_flat" {
				flat := closeProfileTestStrategy(t, cfg, "hl-trend-1h")
				if got := strategyTPTiers(flat); len(got) != 3 || got[0].Multiple != 2.5 {
					t.Fatalf("flat strategy did not take the edited profile: %v", got)
				}
			}
		})
	}
}

func TestCloseProfileReloadAppliesNonProfileExitEdits(t *testing.T) {
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	for _, field := range []string{"explicit_stop", "default_stop", "explicit_tiers"} {
		t.Run(field, func(t *testing.T) {
			const id = "hl-trend-1h"
			dir := t.TempDir()
			load := func(name string, stop, firstTier float64) *Config {
				t.Helper()
				config := closeProfileTestConfig(closeProfileTestProfiles(), func(s []map[string]interface{}) {
					switch field {
					case "explicit_stop":
						s[0]["stop_loss_atr_mult"] = stop
					case "explicit_tiers":
						params := s[0]["close_strategy"].(map[string]interface{})["params"].(map[string]interface{})
						params["tp_tiers"] = []interface{}{
							map[string]interface{}{"atr_multiple": firstTier, "close_fraction": 0.5},
							map[string]interface{}{"atr_multiple": 4.0, "close_fraction": 1.0},
						}
					}
				})
				if field == "default_stop" {
					config["default_stop_loss_atr_mult"] = stop
				}
				cfg, err := LoadConfigReadOnly(writeCloseProfileTestConfig(t, dir, name, config))
				if err != nil {
					t.Fatal(err)
				}
				return cfg
			}
			active, next := load("active.json", 2, 2), load("next.json", 1.5, 2.5)
			strategy := closeProfileTestStrategy(t, active, id)
			if closeProfileAppliedName(strategy) != "trend-1h" {
				t.Fatal("expected the strategy to match the trend-1h profile")
			}
			wantSource := closeProfileSourceProfile
			wantStop, wantTier := 1.5, 2.0
			if field == "explicit_tiers" {
				wantSource = closeProfileSourceExplicit
				wantStop, wantTier = DefaultStopLossATRMult, 2.5
			}
			if got := strategy.closeProfile.Fields[closeProfileFieldTPTiers].Source; got != wantSource {
				t.Fatalf("tier source = %q, want %q", got, wantSource)
			}
			position := &Position{Symbol: "BTC", Quantity: 1, InitialQuantity: 1, AvgCost: 100, EntryATR: 2, Side: "long", Regime: "ranging"}
			state := NewAppState()
			ss := NewStrategyState(strategy)
			ss.Positions["BTC"] = position
			state.Strategies[id] = ss
			if _, err := applyHotReloadConfig(active, next, state, nil, nil); err != nil {
				t.Fatalf("reload rejected: %v", err)
			}
			applied := closeProfileTestStrategy(t, active, id)
			plan, ok := buildHyperliquidProtectionPlan(applied, position, 0)
			if !ok || plan.StopLossATRMult != wantStop || len(plan.Tiers) == 0 || plan.Tiers[0].Multiple != wantTier {
				t.Fatalf("protection plan after reload = %+v, want stop %g and first tier %g", plan, wantStop, wantTier)
			}
		})
	}
}

const closeProfileLoaderParityDriver = `
import json, sys
from pathlib import Path
root, path = sys.argv[1:]
sys.path[:0] = [root + "/backtest", root]
from run_backtest import load_strategy_config, resolve_raw_config_stops

cfg = json.loads(Path(path).read_text())
out = {}
for strategy in cfg["strategies"]:
    sid = strategy["id"]
    resolved = resolve_raw_config_stops(cfg, sid, path)
    try:
        loaded = load_strategy_config(path, sid, inject_user_defaults=True)
    except ValueError as exc:
        out[sid] = {
            "profile": resolved["close_profile"],
            "trail": resolved["stop_kwargs"]["trailing_stop_atr_mult_regime"],
            "error": str(exc),
        }
    else:
        out[sid] = {
            "profile": resolved["close_profile"],
            "tiers": loaded["close_strategies"][0]["params"]["tp_tiers"],
            "trail": loaded["trailing_stop_atr_mult_regime"],
        }
print(json.dumps(out))
`

func TestCloseProfileLoaderParity(t *testing.T) {
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	dir := t.TempDir()
	config := func(disableStop bool) map[string]interface{} {
		return closeProfileTestConfig(closeProfileTestProfiles(), func(s []map[string]interface{}) {
			s[0]["args"].([]interface{})[0] = "rsi"
			s[0]["open_strategy"] = map[string]interface{}{"name": "donchian_breakout"}
			if disableStop {
				s[4]["stop_loss_atr_mult"] = 0
			}
		})
	}
	pythonLoad := func(t *testing.T, path string) map[string]map[string]interface{} {
		t.Helper()
		cmd := exec.Command(filepath.Join(root, ".venv", "bin", "python3"), "-I", "-c", closeProfileLoaderParityDriver, root, path)
		var stderr strings.Builder
		cmd.Stderr = &stderr
		stdout, err := cmd.Output()
		if err != nil {
			t.Fatalf("Python loader: %v: %s", err, stderr.String())
		}
		var actual map[string]map[string]interface{}
		if err := json.Unmarshal(stdout, &actual); err != nil {
			t.Fatalf("decode Python loader output: %v: %s", err, stdout)
		}
		return actual
	}
	assertJSON := func(t *testing.T, got, want interface{}) {
		t.Helper()
		expected, err := json.Marshal(want)
		if err != nil {
			t.Fatal(err)
		}
		var decoded interface{}
		if err := json.Unmarshal(expected, &decoded); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, decoded) {
			t.Fatalf("Python = %v, Go = %s", got, expected)
		}
	}

	path := writeCloseProfileTestConfig(t, dir, "parity.json", config(false))
	goCfg, err := LoadConfigReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	actual := pythonLoad(t, path)
	for _, sc := range goCfg.Strategies {
		t.Run(sc.ID, func(t *testing.T) {
			if sc.ID == "hl-trend-1h" && closeProfileAppliedName(sc) != "trend-1h" {
				t.Fatal("expected the explicit Donchian entry to select the one-hour trend profile")
			}
			assertJSON(t, actual[sc.ID], map[string]interface{}{
				"profile": closeProfileInspectJSON(sc),
				"tiers":   sc.CloseStrategy.Params["tp_tiers"],
				"trail":   sc.TrailingStopATRMultRegime,
			})
		})
	}
	t.Run("explicit_zero_without_opening_trail", func(t *testing.T) {
		path := writeCloseProfileTestConfig(t, dir, "zero.json", config(true))
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var raw Config
		if err := json.Unmarshal(data, &raw); err != nil {
			t.Fatal(err)
		}
		profiles, errs := parseCloseProfilesConfigData(data)
		if len(errs) != 0 {
			t.Fatal(errs)
		}
		raw.closeProfiles = profiles
		if errs := applyCloseProfiles(&raw, fetchFuturesOpenStyles); len(errs) != 0 {
			t.Fatal(errs)
		}
		sc := closeProfileTestStrategy(t, &raw, "hl-ratchet-1h")
		if sc.closeProfile.Fields[closeProfileFieldTrail].Source != closeProfileSourceExplicit ||
			sc.TrailingStopATRMultRegime != nil {
			t.Fatal("the explicit zero must suppress the profile trail before validation")
		}
		py := pythonLoad(t, path)[sc.ID]
		assertJSON(t, py["profile"], closeProfileInspectJSON(sc))
		assertJSON(t, py["trail"], sc.TrailingStopATRMultRegime)
		const required = "trailing_tp_ratchet_regime requires trailing_stop_atr_mult_regime"
		if _, err := LoadConfigReadOnly(path); err == nil || !strings.Contains(err.Error(), required) {
			t.Fatalf("Go loader error = %v, want %s", err, required)
		}
		if why, _ := py["error"].(string); !strings.Contains(why, required) {
			t.Fatalf("Python loader error = %q, want %s", why, required)
		}
	})
}
