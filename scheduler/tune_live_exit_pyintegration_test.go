//go:build pyintegration

package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func tuneLiveExitStrategy(id, symbol string) map[string]interface{} {
	return map[string]interface{}{
		"id": id, "type": "perps", "platform": "hyperliquid", "script": "shared_scripts/check_hyperliquid.py",
		"args": []interface{}{"sma_crossover", symbol, "1d", "--mode=paper"}, "capital": 1000, "leverage": 2,
		"max_drawdown_pct": 40, "interval_seconds": 3600,
		"open_strategy":      map[string]interface{}{"name": "sma_crossover", "params": map[string]interface{}{"fast_period": 3, "slow_period": 8}},
		"close_strategy":     map[string]interface{}{"name": "tiered_tp_atr", "params": map[string]interface{}{"use_defaults": true}},
		"stop_loss_atr_mult": 2.0,
	}
}

func runTuneLiveExitDryRun(t *testing.T, root, bin string, cfg map[string]interface{}) map[string]interface{} {
	t.Helper()
	dir := t.TempDir()
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "config.json")
	if err := os.WriteFile(cfgPath, raw, 0o444); err != nil {
		t.Fatal(err)
	}
	artifact := filepath.Join(dir, "artifact.json")
	cmd := exec.Command(filepath.Join(root, ".venv", "bin", "python3"), "backtest/tune_live.py",
		"--config", cfgPath, "--strategy", "hl-sma-btc", "--dimension", "exit", "--dry-run",
		"--scheduler-bin", bin, "--out-dir", filepath.Join(dir, "out"), "--json", artifact)
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("tune_live exit dry run: %v\n%s", err, out)
	}
	after, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(raw) {
		t.Fatal("tune_live must leave the input config byte-identical")
	}
	var art map[string]interface{}
	data, err := os.ReadFile(artifact)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &art); err != nil {
		t.Fatal(err)
	}
	return art["strategies"].([]interface{})[0].(map[string]interface{})
}

func TestCloseProfileTuneLiveExitPatchesThatOrphanAProfileAreIneligible(t *testing.T) {
	root := pyRepoRoot(t)
	bin := pyintegrationBinary(t)
	profile := map[string]interface{}{
		"close_name": "tiered_tp_atr", "name": "all-styles",
		"match": map[string]interface{}{"styles": []interface{}{"trend", "mean_reversion", "other"}},
		"tp_tiers": []interface{}{
			map[string]interface{}{"atr_multiple": 1.0, "close_fraction": 0.5},
			map[string]interface{}{"atr_multiple": 2.0, "close_fraction": 1.0},
		},
	}
	userDefaults := map[string]interface{}{"close_profiles": []interface{}{profile}}

	alone := runTuneLiveExitDryRun(t, root, bin, map[string]interface{}{
		"config_version": 17, "user_defaults": userDefaults,
		"strategies": []interface{}{tuneLiveExitStrategy("hl-sma-btc", "BTC/USDT")},
	})
	if alone["status"] != "no_viable_alternatives" {
		t.Fatalf("lone profile strategy status = %v, want no_viable_alternatives", alone["status"])
	}
	for _, raw := range alone["candidates"].([]interface{}) {
		c := raw.(map[string]interface{})
		if c["status"] == "incumbent_equivalent" {
			continue
		}
		if c["promotion_eligible"] == true {
			t.Fatalf("candidate %v that orphans the profile is promotion-eligible", c["key"])
		}
		reasons, _ := json.Marshal(c["reasons"])
		if !strings.Contains(string(reasons), "matches no eligible strategy") {
			t.Fatalf("candidate %v reasons = %s, want the Go loader's orphaned-profile error", c["key"], reasons)
		}
	}

	withPeer := runTuneLiveExitDryRun(t, root, bin, map[string]interface{}{
		"config_version": 17, "user_defaults": userDefaults,
		"strategies": []interface{}{tuneLiveExitStrategy("hl-sma-btc", "BTC/USDT"), tuneLiveExitStrategy("hl-sma-eth", "ETH/USDT")},
	})
	if withPeer["status"] != "dry_run" {
		t.Fatalf("profile with an eligible peer status = %v, want dry_run", withPeer["status"])
	}
	family := withPeer["family"].(map[string]interface{})
	if family["distinct_valid_alternatives"] != 15.0 || family["size"] != 30.0 {
		t.Fatalf("family = %v, want 15 alternatives and size 30", family)
	}
}
