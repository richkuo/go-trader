//go:build pyintegration

package main

import (
	"database/sql"
	"encoding/json"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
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
		"binanceus_client": map[string]any{"reads": "python"},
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

func regimeHistoryITFeedSnapshot(formingOpen int64, cutoff time.Time, trend string) *marketSnapshot {
	key := feedKeyFor("BTC", "1h")
	snap := &marketSnapshot{
		Version:      marketSnapshotVersion,
		EvaluationID: "rh-it/" + strconv.FormatInt(formingOpen, 10),
		SealedAt:     cutoff,
		keys:         make(map[marketFeedKey]*marketSnapshotKey),
		mids:         make(map[string]feedMid),
		funding:      make(map[string]feedFunding),
		observations: make(map[feedObservationKey]*marketSnapshotObservation),
	}
	const total = 260
	entry := &marketSnapshotKey{Key: key, IntervalMs: htfITHour}
	start := formingOpen - int64(total-1)*htfITHour
	p := 100.0
	for i := 0; i < total; i++ {
		switch {
		case trend == "up":
			p += 0.5
		case i%2 == 0:
			p += 0.4
		default:
			p -= 0.35
		}
		open := start + int64(i)*htfITHour
		entry.Bars = append(entry.Bars, feedBar{OpenMs: open, CloseMs: open + htfITHour - 1, HasClose: i < total-1,
			Open: p - 0.1, High: p + 0.5, Low: p - 0.5, Close: p, Volume: 1000 + float64(i), RecvAt: cutoff})
	}
	entry.Readiness = feedKeyReadiness{Key: key, Bars: total, Required: total, Ready: true, Status: feedStatusReady, Source: "test", LastRecvAt: cutoff}
	snap.keys[key] = entry
	return snap
}

func TestRegimeHistoryFeedOwnedHyperliquidBundleAlertsAndRecordsClosedBars(t *testing.T) {
	root := htfITRoot(t)
	fixture := filepath.Join(t.TempDir(), "offline.json")
	if err := os.WriteFile(fixture, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	htfITUseFixture(t, root, fixture)
	h := newHistHarness(t)
	t.Chdir(root)

	rc := &RegimeConfig{Enabled: true, Windows: RegimeWindowsMap{
		"fast": {Classifier: "adx", Period: 14, ADXThreshold: 20},
	}, Transitions: &RegimeTransitionAlertsConfig{Enabled: true, DebounceCycles: 1}}
	due := []StrategyConfig{{ID: "hl-btc", Type: "perps", Platform: "hyperliquid", Args: []string{"sma_crossover", "BTC", "1h"}}}
	reqs := collectRegimeBundleRequests(due, rc)
	if len(reqs) != 1 || reqs[0].Key.Platform != "hyperliquid" {
		t.Fatalf("regime requests = %+v, want one Hyperliquid bundle", reqs)
	}
	key := reqs[0].Key
	feedKey := feedKeyFor(key.Symbol, key.Timeframe)
	feedFor := func(snap *marketSnapshot) *marketFeedContext {
		return &marketFeedContext{Enabled: true, Requirements: feedRequirements{Keys: map[marketFeedKey]int{feedKey: 260}}, Snapshot: snap}
	}

	now := time.Now().UTC()
	hour := now.UnixMilli() - now.UnixMilli()%htfITHour
	firstCutoff := time.UnixMilli(hour - 60_000).UTC()
	firstFeed := feedFor(regimeHistoryITFeedSnapshot(hour-htfITHour, firstCutoff, ""))
	if !firstFeed.ownsRegimeBundle(reqs[0]) {
		t.Fatal("the active market feed must own the Hyperliquid regime bundle")
	}

	plain, timed := reqs[0], reqs[0]
	timed.ClosedHistory = true
	plainBlob, err := firstFeed.regimeBundlePayload(plain)
	if err != nil {
		t.Fatal(err)
	}
	timedBlob, err := firstFeed.regimeBundlePayload(timed)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(plainBlob), "decision_cutoff_ms") || strings.Contains(string(plainBlob), "\"timing\"") {
		t.Fatalf("a bundle with no history request must keep the untimed regime payload: %s", plainBlob)
	}
	if !strings.Contains(string(timedBlob), "\"decision_cutoff_ms\":"+strconv.FormatInt(firstCutoff.UnixMilli(), 10)) || !strings.Contains(string(timedBlob), "\"timing\"") {
		t.Fatal("a history request must carry the sealed cutoff and the per-bar timing sidecar")
	}
	plainBundle, err := runRegimeBundleCheck(t.Context(), plain, plainBlob)
	if err != nil {
		t.Fatal(err)
	}
	timedBundle, err := runRegimeBundleCheck(t.Context(), timed, timedBlob)
	if err != nil {
		t.Fatal(err)
	}
	if plainBundle.RawRegimeJSON != timedBundle.RawRegimeJSON || plainBundle.BarTime != timedBundle.BarTime ||
		!reflect.DeepEqual(plainBundle.Payload, timedBundle.Payload) || !reflect.DeepEqual(plainBundle.Views, timedBundle.Views) {
		t.Fatalf("timing changed the standard regime payload:\nplain=%s %s\ntimed=%s %s", plainBundle.RawRegimeJSON, plainBundle.BarTime, timedBundle.RawRegimeJSON, timedBundle.BarTime)
	}
	if plainBundle.History != nil {
		t.Fatal("a bundle with no history request parsed a history block")
	}

	cycle := func(feed *marketFeedContext, at time.Time) *RegimeBundle {
		t.Helper()
		store := &RegimeStore{}
		populateRegimeStore(store, due, rc, nil, feed)
		bundles, _ := store.Snapshot()
		if len(bundles) != 1 || bundles[0].Err != "" {
			t.Fatalf("regime store bundles = %+v", bundles)
		}
		processRegimeTransitionAlerts(h.st, store, rc, nil, at)
		return bundles[0]
	}

	first := cycle(firstFeed, firstCutoff)
	if first.History == nil || first.History.CutoffMs != firstCutoff.UnixMilli() || first.History.Gap != "" {
		t.Fatalf("feed-owned history = %+v, want the sealed cutoff %d and no gap", first.History, firstCutoff.UnixMilli())
	}
	if c := first.History.Closed; c == nil || c.Rule != marketFrameTimingRuleHyperliquid || c.Source != "hyperliquid" || c.BarOpenMs != hour-2*htfITHour {
		t.Fatalf("closed bar = %+v, want the hyperliquid_native_close bar opening at %d", first.History.Closed, hour-2*htfITHour)
	}
	type closedRow struct {
		Window, Source string
		BarMs          int64
	}
	closedRows := func() []closedRow {
		rows, err := h.sdb.db.Query(`SELECT window, data_source, bar_ms FROM regime_window_history WHERE observation_basis = ? ORDER BY id`, regimeBasisClosed)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []closedRow
		for rows.Next() {
			var r closedRow
			if err := rows.Scan(&r.Window, &r.Source, &r.BarMs); err != nil {
				t.Fatal(err)
			}
			out = append(out, r)
		}
		return out
	}
	if got := closedRows(); len(got) != 1 || got[0] != (closedRow{"fast", "hyperliquid", hour - 2*htfITHour}) {
		t.Fatalf("closed rows after the first cycle = %+v, want one fast hyperliquid row for the bar opening at %d", got, hour-2*htfITHour)
	}

	secondCutoff := time.Now().UTC()
	if secondCutoff.UnixMilli() < hour {
		secondCutoff = time.UnixMilli(hour).UTC()
	}
	second := cycle(feedFor(regimeHistoryITFeedSnapshot(hour, secondCutoff, "up")), secondCutoff)
	firstLabel := first.Payload.WindowLabels()["fast"]
	secondLabel := second.Payload.WindowLabels()["fast"]
	if firstLabel == "" || secondLabel == "" || firstLabel == secondLabel {
		t.Fatalf("fixture labels %q then %q, want two different labels", firstLabel, secondLabel)
	}
	want := firstLabel + ">" + secondLabel + ":" + regimeAlertStatusSent
	if got := h.statuses(key, "fast"); len(got) != 1 || got[0] != want {
		t.Fatalf("transition statuses = %q, want [%s]", got, want)
	}
	if len(h.sent) != 1 || !strings.Contains(h.sent[0], "window fast: "+firstLabel+" → "+secondLabel) {
		t.Fatalf("messages = %q, want one %s → %s alert", h.sent, firstLabel, secondLabel)
	}
	if got := closedRows(); len(got) != 2 || got[1] != (closedRow{"fast", "hyperliquid", hour - htfITHour}) {
		t.Fatalf("closed rows after the second cycle = %+v", got)
	}
}
