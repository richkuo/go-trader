//go:build pyintegration

package main

import (
	"database/sql"
	"encoding/json"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

type regimeHistoryITRow struct {
	Window, Basis, Label, Metrics, BarTime string
	BarMs                                  int64
	Score                                  sql.NullFloat64
}

func regimeHistoryITRows(t *testing.T, dbPath string) []regimeHistoryITRow {
	t.Helper()
	db, err := openStateDBReadOnly(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.db.Query(`SELECT window, observation_basis, label, metrics_json, bar_time, bar_ms, score FROM regime_window_history ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []regimeHistoryITRow
	for rows.Next() {
		var r regimeHistoryITRow
		if err := rows.Scan(&r.Window, &r.Basis, &r.Label, &r.Metrics, &r.BarTime, &r.BarMs, &r.Score); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

func regimeHistoryITWriteFixture(t *testing.T, path string, rows [][]any) string {
	t.Helper()
	blob, err := json.Marshal(map[string]any{
		"ccxt":    map[string]any{"BTC/USDT|1h": rows},
		"tickers": map[string]any{"BTC/USDT": htfITLastClose(rows)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, blob, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRegimeHistorySchedulerOnceRecordsVerifiedClosedBars(t *testing.T) {
	root := htfITRoot(t)
	dir := t.TempDir()
	bin := pyintegrationBinary(t)
	regime := map[string]any{
		"enabled": true, "period": 14, "adx_threshold": 20,
		"windows": map[string]any{
			"fast": map[string]any{"classifier": "adx", "period": 14, "adx_threshold": 20},
			"huge": map[string]any{"classifier": "adx", "period": 150, "adx_threshold": 20},
		},
	}
	dbPath := filepath.Join(dir, "state.db")
	cfgPath := filepath.Join(dir, "config.json")
	blob, err := json.MarshalIndent(map[string]any{
		"config_version": CurrentConfigVersion, "interval_seconds": 60,
		"db_file": dbPath, "log_dir": filepath.Join(dir, "logs"), "regime": regime,
		"strategies": []any{map[string]any{
			"id": "bus-sma-btc", "type": "spot", "platform": "binanceus", "script": "shared_scripts/check_strategy.py",
			"args": []string{"sma_crossover", "BTC/USDT", "1h"}, "capital": 1000, "max_drawdown_pct": 90, "interval_seconds": 60,
		}},
	}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, blob, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	limit := regimeRequiredOhlcvLimit(cfg.Regime)

	ref := time.Now().UTC().UnixMilli()
	if m := ref % htfITHour; m < 3*60_000 || m > 57*60_000 {
		ref -= 5 * 60_000
	}
	forming := ref - ref%htfITHour
	port := strconv.Itoa(htfITFreePort(t))
	run := func(name string, rows [][]any, clockMs int64) string {
		t.Helper()
		fixture := regimeHistoryITWriteFixture(t, filepath.Join(dir, name+".json"), rows)
		cmd := exec.Command(bin, "--config", cfgPath, "--once", "--status-port", port)
		cmd.Dir = root
		cmd.Env = append(os.Environ(),
			"PYTHONPATH="+filepath.Join(root, "shared_scripts", "testdata", "htf_offline"),
			"HTF_OFFLINE_FIXTURE="+fixture,
			"HTF_OFFLINE_START_MS="+strconv.FormatInt(clockMs, 10),
			"DISCORD_BOT_TOKEN=", "TELEGRAM_BOT_TOKEN=")
		out, err := cmd.CombinedOutput()
		log := string(out)
		if err != nil {
			t.Fatalf("%s: scheduler --once failed: %v\n%s", name, err, log)
		}
		if strings.Contains(log, "network blocked by the htf offline fixture") {
			t.Fatalf("%s: a worker made an uncontrolled network call\n%s", name, log)
		}
		return log
	}
	rowsEndingAt := func(lastOpen int64) [][]any { return htfITBars(200, htfITHour, lastOpen, "") }

	firstRows := rowsEndingAt(forming - htfITHour)
	run("first", firstRows, ref-htfITHour)
	secondRows := rowsEndingAt(forming)
	run("second", secondRows, ref)
	afterSecond := regimeHistoryITRows(t, dbPath)
	run("repeat", secondRows, ref)
	stale := run("stale", rowsEndingAt(forming-2*htfITHour), ref)
	final := regimeHistoryITRows(t, dbPath)
	if len(final) != len(afterSecond) {
		t.Fatalf("a repeated or older bar added rows: %d -> %d", len(afterSecond), len(final))
	}
	if !strings.Contains(stale, "no closed-bar row this cycle") || !strings.Contains(stale, "stale") {
		t.Fatalf("a stale input must log a closed-bar gap\n%s", stale)
	}

	var closed, worker []regimeHistoryITRow
	for _, r := range final {
		switch r.Basis {
		case regimeBasisClosed:
			closed = append(closed, r)
		case regimeBasisWorker:
			worker = append(worker, r)
		default:
			t.Fatalf("unexpected basis %q", r.Basis)
		}
		if r.Window != "fast" {
			t.Fatalf("the warming window %s recorded a row", r.Window)
		}
	}
	if len(closed) != 2 || closed[0].BarMs != forming-2*htfITHour || closed[1].BarMs != forming-htfITHour {
		t.Fatalf("closed rows = %+v, want the verified bars opening at %d and %d", closed, forming-2*htfITHour, forming-htfITHour)
	}
	if len(worker) != 2 || worker[0].BarMs != forming-htfITHour || worker[1].BarMs != forming {
		t.Fatalf("worker rows = %+v", worker)
	}

	spec := regimeWindowsSpecJSON(cfg.Regime)
	for i, want := range []struct {
		rows   [][]any
		closed regimeHistoryITRow
	}{{firstRows, closed[0]}, {secondRows, closed[1]}} {
		prefix := want.rows[:len(want.rows)-1]
		if len(prefix) > limit-1 {
			prefix = prefix[len(prefix)-(limit-1):]
		}
		fixture := regimeHistoryITWriteFixture(t, filepath.Join(dir, "expect-"+strconv.Itoa(i)+".json"), prefix)
		cmd := exec.Command(filepath.Join(root, ".venv", "bin", "python3"), "shared_scripts/check_regime.py",
			"--platform", "binanceus", "--symbol", "BTC/USDT", "--timeframe", "1h",
			"--regime-windows-spec-json", spec, "--ohlcv-limit", strconv.Itoa(limit), "--min-bars", "1")
		cmd.Dir = root
		cmd.Env = append(os.Environ(),
			"PYTHONPATH="+filepath.Join(root, "shared_scripts", "testdata", "htf_offline"),
			"HTF_OFFLINE_FIXTURE="+fixture)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("expected classification: %v\n%s", err, out)
		}
		var doc struct {
			Regime map[string]struct {
				Regime  string             `json:"regime"`
				Score   float64            `json:"score"`
				Metrics map[string]float64 `json:"metrics"`
			} `json:"regime"`
		}
		if err := json.Unmarshal(out, &doc); err != nil {
			t.Fatalf("expected classification output: %v\n%s", err, out)
		}
		exp := doc.Regime["fast"]
		var got map[string]float64
		if err := json.Unmarshal([]byte(want.closed.Metrics), &got); err != nil {
			t.Fatal(err)
		}
		close := func(a, b float64) bool { return math.Abs(a-b) <= 1e-9*math.Max(1, math.Abs(b)) }
		if want.closed.Label != exp.Regime || !want.closed.Score.Valid || !close(want.closed.Score.Float64, exp.Score) || len(got) != len(exp.Metrics) {
			t.Fatalf("closed row %d = %+v, want label %q score %v metrics %v", i, want.closed, exp.Regime, exp.Score, exp.Metrics)
		}
		for k, v := range exp.Metrics {
			if !close(got[k], v) {
				t.Fatalf("closed row %d metric %s = %v, want %v", i, k, got[k], v)
			}
		}
	}
}
