package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRegimeSpanManualResolvesOnDefaultHour(t *testing.T) {
	var rc RegimeConfig
	if err := json.Unmarshal([]byte(`{"enabled":true,"windows":{"slow":"7d"}}`), &rc); err != nil {
		t.Fatal(err)
	}
	resolved := regimeConfigForStrategy(StrategyConfig{ID: "manual-btc", Type: "manual", Symbol: "BTC"}, &rc)
	spec := resolved.Windows["slow"]
	if spec.hasSpan() || spec.Period != 168 {
		t.Fatalf("manual slow window = %+v, want period 168 on the default 1h frame", spec)
	}
}

func TestRegimeSpanOptionsStayUnresolved(t *testing.T) {
	var rc RegimeConfig
	if err := json.Unmarshal([]byte(`{"enabled":true,"windows":{"slow":"7d"}}`), &rc); err != nil {
		t.Fatal(err)
	}
	got := regimeConfigForStrategy(StrategyConfig{
		ID: "opt", Type: "options",
		Args: []string{"vol_mean_reversion", "BTC", "--platform=deribit"},
	}, &rc)
	if !got.Windows["slow"].hasSpan() || got.Windows["slow"].Span != "7d" {
		t.Fatalf("options window = %+v, want the configured span 7d", got.Windows["slow"])
	}
}

func TestRegimeSpanDisabledWindowsAreRefused(t *testing.T) {
	dir := t.TempDir()
	root := map[string]any{
		"config_version": CurrentConfigVersion, "interval_seconds": 300,
		"db_file": filepath.Join(dir, "disabled.db"), "log_dir": filepath.Join(dir, "logs"),
		"regime": map[string]any{"enabled": false, "windows": map[string]any{"fast": "1h"}},
		"strategies": []map[string]any{{
			"id": "a", "type": "perps", "platform": "hyperliquid",
			"script":  "shared_scripts/check_hyperliquid.py",
			"args":    []string{"sma_crossover", "BTC", "1h", "--mode=paper"},
			"capital": 1000, "leverage": 1, "stop_loss_pct": 3.0, "allow_no_edge": true,
		}},
	}
	blob, err := json.Marshal(root)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "disabled.json")
	if err := os.WriteFile(path, blob, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = LoadConfig(path)
	if err == nil || !strings.Contains(err.Error(), "regime.windows requires regime.enabled=true") {
		t.Fatalf("disabled windows: load error %v, want regime.windows requires regime.enabled=true", err)
	}
}
