package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const histSpec = `{"fast":{"classifier":"adx","period":14,"adx_threshold":20}}`

var histBase = time.Date(2026, 11, 4, 0, 0, 0, 0, time.UTC)

func histHour(i int) time.Time { return histBase.Add(time.Duration(i) * time.Hour) }

func histAt(i int) time.Time { return histHour(i).Add(5 * time.Minute) }

type histHarness struct {
	t    *testing.T
	path string
	sdb  *StateDB
	st   *StateStore
	sent []string
}

func newHistHarness(t *testing.T) *histHarness {
	t.Helper()
	resetRegimeAlertRuntime(t)
	h := &histHarness{t: t, path: filepath.Join(t.TempDir(), "state.db")}
	h.open()
	regimeAlertSendFn = func(_ *MultiNotifier, msg string) { h.sent = append(h.sent, msg) }
	t.Cleanup(func() { h.sdb.Close() })
	return h
}

func (h *histHarness) open() {
	h.t.Helper()
	sdb, err := OpenStateDB(h.path)
	if err != nil {
		h.t.Fatal(err)
	}
	h.sdb, h.st = sdb, singleFileStore(sdb)
}

func (h *histHarness) restart() {
	h.t.Helper()
	h.sdb.Close()
	regimeAlertPeriodCurrent = regimeAlertPeriodState{}
	resetRegimeReversalState()
	h.open()
}

func (h *histHarness) exec(stmt string, args ...any) {
	h.t.Helper()
	if _, err := h.sdb.db.Exec(stmt, args...); err != nil {
		h.t.Fatalf("%s: %v", stmt, err)
	}
}

func (h *histHarness) count(query string, args ...any) int {
	h.t.Helper()
	var n int
	if err := h.sdb.db.QueryRow(query, args...).Scan(&n); err != nil {
		h.t.Fatalf("%s: %v", query, err)
	}
	return n
}

func (h *histHarness) cycle(rc *RegimeConfig, at time.Time, bundles ...*RegimeBundle) {
	h.t.Helper()
	store := &RegimeStore{}
	gen := store.resetForCycle(at)
	for _, b := range bundles {
		store.set(b, gen)
	}
	processRegimeTransitionAlerts(h.st, store, rc, nil, at)
}

func (h *histHarness) statuses(key regimeBundleKey, window string) []string {
	h.t.Helper()
	rows, err := h.sdb.db.Query(`SELECT old_label, new_label, alert_status FROM regime_window_transitions WHERE `+regimeStreamWhere+` ORDER BY id`, regimeStreamArgs(key, window)...)
	if err != nil {
		h.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var o, n, s string
		if err := rows.Scan(&o, &n, &s); err != nil {
			h.t.Fatal(err)
		}
		out = append(out, o+">"+n+":"+s)
	}
	return out
}

func (h *histHarness) sentWith(substr string) int {
	n := 0
	for _, msg := range h.sent {
		if strings.Contains(msg, substr) {
			n++
		}
	}
	return n
}

func histKey(platform, class, spec string) regimeBundleKey {
	return regimeBundleKey{Platform: platform, AssetClass: class, Symbol: "BTC", Timeframe: "1h", SpecJSON: spec}
}

func histBundle(key regimeBundleKey, bar int, labels map[string]string, cutoff time.Time, proved bool) *RegimeBundle {
	open := histHour(bar)
	windows := map[string]RegimeSnapshot{}
	for w, l := range labels {
		windows[w] = RegimeSnapshot{Ready: true, Bars: 200, Need: 29, Regime: l, Available: true}
	}
	hist := &regimeBundleHistory{Source: key.Platform, CutoffMs: cutoff.UnixMilli()}
	if proved {
		hist.LastOpenMs = open.UnixMilli()
	}
	return &RegimeBundle{Key: key, BarTime: open.Format(time.RFC3339), History: hist, Payload: RegimePayload{MultiMode: true, Windows: windows}}
}

func histFast(label string) map[string]string { return map[string]string{"fast": label} }

func TestRegimeHistoryAlertPeriodsAcrossReloadAndRestart(t *testing.T) {
	h := newHistHarness(t)
	key := histKey("hyperliquid", "", histSpec)
	h.exec(`INSERT INTO regime_window_history (platform, asset_class, symbol, timeframe, spec_json, window, label, bar_time, ts)
		VALUES (?, ?, ?, ?, ?, 'fast', 'ranging', ?, '2026-11-03T22:00:00Z')`, key.Platform, key.AssetClass, key.Symbol, key.Timeframe, key.SpecJSON, histHour(-1).Format("2006-01-02T15:04:05.000000-07:00"))
	h.exec(`INSERT INTO regime_window_transitions (platform, asset_class, symbol, timeframe, spec_json, window, old_label, new_label, bar_time, ts, alerted_at)
		VALUES (?, ?, ?, ?, ?, 'fast', 'trending_down', 'ranging', 'bar-legacy', '2026-11-03T22:00:00Z', '')`, key.Platform, key.AssetClass, key.Symbol, key.Timeframe, key.SpecJSON)

	on := &RegimeConfig{Enabled: true, Transitions: &RegimeTransitionAlertsConfig{Enabled: true, DebounceCycles: 2}}
	off := &RegimeConfig{Enabled: true}
	up, down := "trending_up", "trending_down"
	obs := func(rc *RegimeConfig, bar int, label string, proved bool) {
		h.cycle(rc, histAt(bar), histBundle(key, bar, histFast(label), histAt(bar), proved))
	}

	obs(on, 0, up, false)
	obs(on, 1, up, false)
	obs(on, 2, down, false)
	obs(on, 2, down, false)
	if n := h.count(`SELECT COUNT(*) FROM regime_window_history WHERE observation_basis = ?`, regimeBasisWorker); n != 3 {
		t.Fatalf("a repeated bar must add no row, worker rows = %d", n)
	}
	obs(on, 3, down, false)
	obs(on, 4, up, false)
	obs(on, 5, down, false)
	obs(on, 6, down, false)
	obs(on, 7, up, false)

	syncRegimeAlertPeriod(h.st, off, histAt(7).Add(10*time.Minute))
	obs(off, 8, down, false)
	obs(off, 9, down, false)
	syncRegimeAlertPeriod(h.st, on, histAt(9).Add(10*time.Minute))
	obs(on, 10, up, false)
	obs(on, 11, up, false)
	obs(on, 12, down, false)
	obs(on, 13, down, false)
	obs(on, 14, up, false)

	h.restart()
	h.cycle(on, histAt(15))
	obs(on, 16, down, true)
	obs(on, 17, down, false)

	h.exec(`CREATE TRIGGER fail_period BEFORE UPDATE ON regime_alert_period BEGIN SELECT RAISE(ABORT, 'period write blocked'); END`)
	syncRegimeAlertPeriod(h.st, off, histAt(17).Add(10*time.Minute))
	if regimeAlertPeriodCurrent.Established {
		t.Fatal("a failed boundary write must leave alert evaluation off")
	}
	obs(on, 18, up, false)
	obs(on, 19, up, false)
	h.exec(`DROP TRIGGER fail_period`)
	obs(on, 20, down, false)
	obs(on, 21, down, false)
	obs(on, 22, up, false)
	obs(on, 23, up, false)

	want := []string{
		"trending_down>ranging:expired",
		"ranging>trending_up:baseline",
		"trending_up>trending_down:sent",
		"trending_down>trending_up:absorbed",
		"trending_up>trending_down:absorbed",
		"trending_down>trending_up:expired",
		"trending_up>trending_down:suppressed",
		"trending_down>trending_up:baseline",
		"trending_up>trending_down:sent",
		"trending_down>trending_up:expired",
		"trending_up>trending_down:sent",
		"trending_down>trending_up:suppressed",
		"trending_up>trending_down:baseline",
		"trending_down>trending_up:sent",
	}
	if got := h.statuses(key, "fast"); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("transition statuses:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	wantSent := []string{
		"window fast: trending_up → trending_down (bar " + histHour(3).Format(time.RFC3339) + ")",
		"window fast: trending_up → trending_down (bar " + histHour(13).Format(time.RFC3339) + ")",
		"window fast: trending_up → trending_down (bar " + histHour(17).Format(time.RFC3339) + ")",
		"window fast: trending_down → trending_up (bar " + histHour(23).Format(time.RFC3339) + ")",
	}
	if len(h.sent) != len(wantSent) {
		t.Fatalf("messages = %q", h.sent)
	}
	for i, w := range wantSent {
		if !strings.Contains(h.sent[i], w) {
			t.Fatalf("message %d = %q, want %q", i, h.sent[i], w)
		}
	}
	if n := h.count(`SELECT COUNT(*) FROM regime_alert_period WHERE enabled = 1 AND period_id = ?`, regimeAlertPeriodCurrent.ID); n != 1 {
		t.Fatalf("the stored alert period does not match the running period %q", regimeAlertPeriodCurrent.ID)
	}
	if n := h.count(`SELECT COUNT(*) FROM regime_window_transitions WHERE alert_status <> ? AND alerted_at = ''`, regimeAlertStatusPending); n != 0 {
		t.Fatalf("%d decided rows lost the legacy alerted_at marker", n)
	}
}

func TestRegimeHistoryOptionsBundleAlertsWithGlobalRegimeOff(t *testing.T) {
	h := newHistHarness(t)
	key := regimeBundleKey{Platform: "deribit", Symbol: "BTC", Timeframe: optionsRegimeTimeframe, SpecJSON: optionsRegimeWindowsSpecJSON}
	rc := &RegimeConfig{Enabled: false, Transitions: &RegimeTransitionAlertsConfig{Enabled: true, DebounceCycles: 1}}
	mk := func(bar int, label string) *RegimeBundle {
		b := histBundle(key, bar, map[string]string{"default": label}, histAt(bar), false)
		b.History.Closed = &regimeClosedBar{Source: "deribit", BarOpenMs: histHour(bar - 1).UnixMilli(),
			Windows: map[string]regimeClosedWindow{"default": {Label: label, MetricsJSON: "{}"}}}
		return b
	}
	h.cycle(rc, histAt(0), mk(0, "ranging"))
	h.cycle(rc, histAt(1), mk(1, "trending_up"))
	if h.sentWith("deribit/BTC/4h window default: ranging → trending_up") != 1 {
		t.Fatalf("the independent options bundle must keep its alert, sent %q", h.sent)
	}
	if n := h.count(`SELECT COUNT(*) FROM regime_window_history WHERE observation_basis = ?`, regimeBasisClosed); n != 0 {
		t.Fatalf("closed-bar history needs global regime processing, got %d rows", n)
	}
	off := &RegimeConfig{Enabled: false}
	h.cycle(off, histAt(2), mk(2, "trending_down"))
	if n := h.count(`SELECT COUNT(*) FROM regime_window_history`); n != 2 {
		t.Fatalf("with regime processing and alerts off nothing is recorded, rows = %d", n)
	}
}

func TestRegimeHistoryReversalBaselineAcrossPeriods(t *testing.T) {
	h := newHistHarness(t)
	rc := &RegimeConfig{Enabled: true, Windows: RegimeWindowsMap{
		"slow": {Classifier: "adx", Period: 50, ADXThreshold: 20},
		"fast": {Classifier: "adx", Period: 14, ADXThreshold: 20},
	}, Transitions: &RegimeTransitionAlertsConfig{Enabled: true, DebounceCycles: 2}}
	off := &RegimeConfig{Enabled: true, Windows: rc.Windows}
	key := histKey("hyperliquid", "", regimeWindowsSpecJSON(rc))
	active := map[string]string{"slow": "trending_up", "fast": "trending_down"}
	inactive := map[string]string{"slow": "trending_up", "fast": "trending_up"}
	reversals := func() int { return h.sentWith("Regime reversal pattern") }
	step := func(cfg *RegimeConfig, bar int, labels map[string]string) {
		h.cycle(cfg, histAt(bar), histBundle(key, bar, labels, histAt(bar), false))
	}

	step(rc, 0, active)
	step(rc, 1, active)
	syncRegimeAlertPeriod(h.st, off, histAt(1).Add(10*time.Minute))
	step(off, 2, active)
	syncRegimeAlertPeriod(h.st, rc, histAt(2).Add(10*time.Minute))
	step(rc, 3, active)
	step(rc, 4, inactive)
	step(rc, 5, active)
	h.restart()
	step(rc, 6, active)
	step(rc, 7, active)
	if n := reversals(); n != 0 {
		t.Fatalf("an already-active pattern or incomplete debounce sent across a boundary: %q", h.sent)
	}
	step(rc, 8, inactive)
	step(rc, 9, inactive)
	step(rc, 10, active)
	step(rc, 11, active)
	if n := reversals(); n != 1 {
		t.Fatalf("a fresh pattern must send once on its confirmation bar, got %d: %q", n, h.sent)
	}
	step(rc, 11, active)
	step(rc, 12, active)
	if n := reversals(); n != 1 {
		t.Fatalf("a repeated bar or the stored signature sent again: %q", h.sent)
	}

	step(rc, 13, inactive)
	step(rc, 14, inactive)
	step(rc, 15, active)
	h.exec(`CREATE TRIGGER fail_obs BEFORE INSERT ON regime_window_history BEGIN SELECT RAISE(ABORT, 'observation blocked'); END`)
	step(rc, 16, active)
	h.exec(`DROP TRIGGER fail_obs`)
	if n := reversals(); n != 1 {
		t.Fatalf("a failed observation advanced the reversal processor: %q", h.sent)
	}
	step(rc, 17, active)
	if n := reversals(); n != 2 {
		t.Fatalf("the pattern must confirm on the next committed bar, got %d", n)
	}

	step(rc, 18, inactive)
	step(rc, 19, inactive)
	step(rc, 20, active)
	h.exec(`CREATE TRIGGER fail_sig BEFORE INSERT ON regime_reversal_alerts BEGIN SELECT RAISE(ABORT, 'signature blocked'); END`)
	step(rc, 21, active)
	h.exec(`DROP TRIGGER fail_sig`)
	if n := reversals(); n != 2 {
		t.Fatalf("a failed signature write sent a message: %q", h.sent)
	}
	step(rc, 22, active)
	if n := reversals(); n != 3 {
		t.Fatalf("the signature write must retry on the next bar, got %d", n)
	}
}

func TestRegimeHistoryObservationAndTransitionAreOneTransaction(t *testing.T) {
	h := newHistHarness(t)
	key := histKey("hyperliquid", "", histSpec)
	rc := &RegimeConfig{Enabled: true, Transitions: &RegimeTransitionAlertsConfig{Enabled: true, DebounceCycles: 1}}
	h.cycle(rc, histAt(0), histBundle(key, 0, histFast("trending_up"), histAt(0), false))
	h.exec(`CREATE TRIGGER fail_transition BEFORE INSERT ON regime_window_transitions BEGIN SELECT RAISE(ABORT, 'transition blocked'); END`)
	h.cycle(rc, histAt(1), histBundle(key, 1, histFast("trending_down"), histAt(1), false))
	if n := h.count(`SELECT COUNT(*) FROM regime_window_history WHERE bar_ms = ?`, histHour(1).UnixMilli()); n != 0 {
		t.Fatalf("a failed transition insert kept its observation row (%d)", n)
	}
	if n := h.count(`SELECT COUNT(*) FROM regime_history_cursors WHERE last_bar_ms = ?`, histHour(0).UnixMilli()); n != 1 {
		t.Fatal("a failed transaction advanced the cursor")
	}
	if len(h.sent) != 0 {
		t.Fatalf("failed evidence sent %q", h.sent)
	}
	h.exec(`DROP TRIGGER fail_transition`)
	for i := 0; i < 2; i++ {
		h.cycle(rc, histAt(1).Add(time.Duration(i)*time.Minute), histBundle(key, 1, histFast("trending_down"), histAt(1), false))
	}
	if n := h.count(`SELECT COUNT(*) FROM regime_window_history WHERE bar_ms = ?`, histHour(1).UnixMilli()); n != 1 {
		t.Fatalf("retry and replay wrote %d rows for one bar", n)
	}
	if got := h.statuses(key, "fast"); len(got) != 1 || got[0] != "trending_up>trending_down:sent" {
		t.Fatalf("transitions after retry = %v", got)
	}
	if len(h.sent) != 1 {
		t.Fatalf("retry and replay sent %q", h.sent)
	}
}

func histClosedStdout(t *testing.T, source, rule string, intervalMs, cutoffMs, openMs, boundaryMs int64, windows map[string]any) []byte {
	t.Helper()
	doc := map[string]any{"closed_history": map[string]any{
		"version": 1, "source": source, "cutoff_ms": cutoffMs, "last_open_ms": openMs + intervalMs, "last_bar_ms": openMs + intervalMs,
		"closed": map[string]any{"rule": rule, "interval_ms": intervalMs, "cutoff_ms": cutoffMs, "bar_open_ms": openMs,
			"boundary_ms": boundaryMs, "forming_rows_dropped": 1, "rows": 100, "windows": windows},
		"gap": "",
	}}
	blob, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return blob
}

func histWindow(label string, ready bool, score any) map[string]any {
	w := map[string]any{"ready": ready, "bars": 100, "need": 29, "regime": label, "score": score,
		"metrics": map[string]any{"adx": 31.5, "plus_di": 22.25, "minus_di": 9.5}}
	if !ready {
		w["regime"], w["bars"] = "", 10
	}
	return w
}

func TestRegimeHistoryClosedBarValidationAndIdentity(t *testing.T) {
	h := newHistHarness(t)
	open := histHour(4).UnixMilli()
	cutoff := histHour(5).Add(30 * time.Second).UnixMilli()
	now := time.UnixMilli(cutoff).Add(time.Minute)
	req := regimeBundleRequest{Key: histKey("hyperliquid", "", `{"fast":{"classifier":"adx","period":14,"adx_threshold":20},"slow":{"classifier":"adx","period":50,"adx_threshold":20}}`)}
	good := map[string]any{"fast": histWindow("trending_up", true, 0.315), "slow": histWindow("", false, 0.0)}
	barTime := time.UnixMilli(open + 3_600_000).UTC().Format(time.RFC3339)
	gaps := map[string][]byte{
		"wrong source":   histClosedStdout(t, "binanceus", regimeClosureRuleOpeningTime, 3_600_000, cutoff, open, open+3_600_000, good),
		"wrong rule":     histClosedStdout(t, "hyperliquid", regimeClosureRuleOpeningTime, 3_600_000, cutoff, open, open+3_600_000, good),
		"wrong interval": histClosedStdout(t, "hyperliquid", regimeClosureRuleHyperliquid, 900_000, cutoff, open, open+900_000, good),
		"bad boundary":   histClosedStdout(t, "hyperliquid", regimeClosureRuleHyperliquid, 3_600_000, cutoff, open, open+3_599_999, good),
		"not closed":     histClosedStdout(t, "hyperliquid", regimeClosureRuleHyperliquid, 3_600_000, open+60_000, open, open+3_600_000, good),
		"stale bar":      histClosedStdout(t, "hyperliquid", regimeClosureRuleHyperliquid, 3_600_000, cutoff+3_600_000, open, open+3_600_000, good),
		"no ready":       histClosedStdout(t, "hyperliquid", regimeClosureRuleHyperliquid, 3_600_000, cutoff, open, open+3_600_000, map[string]any{"fast": histWindow("", false, nil)}),
		"no block":       []byte(`{"bar_time":"x"}`),
		"bad version":    []byte(`{"closed_history":{"version":2,"source":"hyperliquid"}}`),
		"nan score":      []byte(`{"closed_history":{"version":1,"source":"hyperliquid","cutoff_ms":1,"closed":{"windows":{"fast":{"score":NaN}}}}}`),
	}
	for name, stdout := range gaps {
		got := parseRegimeBundleHistory(req, stdout, barTime, now)
		if got == nil || got.Closed != nil || got.Gap == "" {
			t.Fatalf("%s: want a gap, got %+v", name, got)
		}
	}
	if got := parseRegimeBundleHistory(req, histClosedStdout(t, "hyperliquid", regimeClosureRuleHyperliquid, 3_600_000, cutoff, open, open+3_600_000, good), barTime, now.Add(3*time.Hour)); got.Closed != nil || !strings.Contains(got.Gap, "stale") {
		t.Fatalf("an old input cutoff must be a stale gap, got %+v", got)
	}
	if got := parseRegimeBundleHistory(req, histClosedStdout(t, "hyperliquid", regimeClosureRuleHyperliquid, 3_600_000, cutoff, open, open+3_600_000, good), barTime, time.UnixMilli(cutoff).Add(-5*time.Minute)); got.Closed != nil || got.CutoffMs != 0 {
		t.Fatalf("a future cutoff must be refused, got %+v", got)
	}
	fallback := regimeBundleRequest{Key: regimeBundleKey{Platform: "deribit", Symbol: "BTC", Timeframe: "1h", SpecJSON: req.Key.SpecJSON}, AllowSpotFallback: true}
	if got := parseRegimeBundleHistory(fallback, histClosedStdout(t, "binanceus", regimeClosureRuleOpeningTime, 3_600_000, cutoff, open, open+3_600_000, good), barTime, now); got.Closed == nil || got.Closed.Source != "binanceus" {
		t.Fatalf("a named spot fallback must be accepted with its source, got %+v", got)
	}

	hist := parseRegimeBundleHistory(req, histClosedStdout(t, "hyperliquid", regimeClosureRuleHyperliquid, 3_600_000, cutoff, open, open+3_600_000, good), barTime, now)
	if hist.Closed == nil || len(hist.Closed.Windows) != 1 || hist.LastOpenMs != open+3_600_000 {
		t.Fatalf("valid closed history = %+v", hist)
	}
	rc := &RegimeConfig{Enabled: true}
	mk := func(key regimeBundleKey, worker string, closed *regimeClosedBar) *RegimeBundle {
		return &RegimeBundle{Key: key, BarTime: worker, History: &regimeBundleHistory{Source: key.Platform, CutoffMs: cutoff, Closed: closed},
			Payload: RegimePayload{MultiMode: true, Windows: map[string]RegimeSnapshot{"fast": {Ready: true, Bars: 100, Need: 29, Regime: "trending_up", Available: true}}}}
	}
	h.cycle(rc, now, mk(req.Key, barTime, hist.Closed))
	var basis, metrics, source, rowBar string
	var score sql.NullFloat64
	var barMs int64
	if err := h.sdb.db.QueryRow(`SELECT observation_basis, metrics_json, data_source, bar_time, score, bar_ms FROM regime_window_history WHERE observation_basis = ?`, regimeBasisClosed).
		Scan(&basis, &metrics, &source, &rowBar, &score, &barMs); err != nil {
		t.Fatal(err)
	}
	if metrics != `{"adx":31.5,"minus_di":9.5,"plus_di":22.25}` || source != "hyperliquid" || !score.Valid || score.Float64 != 0.315 || barMs != open || rowBar != regimeInstantText(open) {
		t.Fatalf("closed row = %s %s %s %v %d", metrics, source, rowBar, score, barMs)
	}
	sameInstant := time.UnixMilli(open + 3_600_000).In(time.FixedZone("plus1", 3600)).Format(time.RFC3339)
	older := *hist.Closed
	older.BarOpenMs = open - 3_600_000
	h.cycle(rc, now.Add(time.Minute), mk(req.Key, sameInstant, hist.Closed))
	h.cycle(rc, now.Add(2*time.Minute), mk(req.Key, sameInstant, &older))
	if n := h.count(`SELECT COUNT(*) FROM regime_window_history`); n != 2 {
		t.Fatalf("an equal instant with another offset or an older closed bar added rows: %d", n)
	}

	others := []regimeBundleKey{
		histKey("binanceus", "", req.Key.SpecJSON),
		histKey("robinhood", robinhoodAssetClassCrypto, req.Key.SpecJSON),
		histKey("robinhood", robinhoodAssetClassStock, req.Key.SpecJSON),
		histKey("hyperliquid", "", histSpec),
	}
	for _, k := range others {
		h.cycle(rc, now.Add(3*time.Minute), mk(k, barTime, hist.Closed))
	}
	if n := h.count(`SELECT COUNT(DISTINCT platform || '/' || asset_class || '/' || spec_json) FROM regime_window_history WHERE symbol = 'BTC' AND observation_basis = ?`, regimeBasisClosed); n != 5 {
		t.Fatalf("one symbol across platforms, classes and specs must keep 5 streams, got %d", n)
	}
}

func histPaperLegacyStore(t *testing.T, primary *StateDB) (*StateStore, *StateDB) {
	t.Helper()
	paperPath := filepath.Join(t.TempDir(), "paper.db")
	seedLegacyRegimeFile(t, paperPath, "")
	raw, err := sql.Open("sqlite", paperPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		fmt.Sprintf(`INSERT INTO regime_window_history (platform, symbol, timeframe, spec_json, window, label, bar_time, ts) VALUES ('binanceus', 'BTC', '1h', '%s', 'fast', 'ranging', '2026-11-04T01:00:00', '2026-11-04T01:05:00Z')`, histSpec),
		fmt.Sprintf(`INSERT INTO regime_window_history (platform, symbol, timeframe, spec_json, window, label, bar_time, ts) VALUES ('hyperliquid', 'BTC', '1h', '%s', 'fast', 'trending_up', '2026-11-04T03:59:59.999000+00:00', '2026-11-04T04:05:00Z')`, histSpec),
		fmt.Sprintf(`INSERT INTO regime_window_history (platform, symbol, timeframe, spec_json, window, label, bar_time, ts) VALUES ('hyperliquid', 'BTC', '1h', '%s', 'fast', 'ranging', 'not-a-time', '2026-11-04T04:05:00Z')`, histSpec),
		fmt.Sprintf(`INSERT INTO regime_window_history (platform, symbol, timeframe, spec_json, window, label, bar_time, ts) VALUES ('hyperliquid', 'BTC', '1h', '%s', 'fast', 'ranging', '2026-11-04T02:00:00', '2026-11-04T02:05:00Z')`, histSpec),
	} {
		if _, err := raw.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	raw.Close()
	paper, err := openStateDBWithRole(paperPath, storageRolePaper, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { paper.Close() })
	st := newStateStore(storageLayout{Split: true, Files: []storageFileSpec{
		{Role: storageRolePrimary, Path: primary.path, Partitions: []RiskPartition{livePartition}},
		{Role: storageRolePaper, Path: paperPath, Partitions: []RiskPartition{defaultPaperPartition}},
	}}, storageIdentityMap{})
	st.files[storageRolePrimary] = primary
	st.files[storageRolePaper] = paper
	st.order = []storageRole{storageRolePrimary, storageRolePaper}
	return st, paper
}

func TestRegimeHistoryRetentionPrunesOnlyPrimaryRowsWithAlertsOff(t *testing.T) {
	h := newHistHarness(t)
	days := 1
	rc := &RegimeConfig{Enabled: true, HistoryRetention: &days}
	key := histKey("hyperliquid", "", histSpec)
	oldAt := histAt(0)
	h.cycle(rc, oldAt, histBundle(key, 0, histFast("trending_up"), oldAt, false))
	h.cycle(rc, oldAt.Add(time.Hour), histBundle(key, 1, histFast("trending_down"), oldAt.Add(time.Hour), false))
	newAt := oldAt.Add(48 * time.Hour)
	h.cycle(rc, newAt, histBundle(key, 48, histFast("trending_up"), newAt, false))
	if err := h.sdb.SetRegimeReversalSignature(key, "kept-sig", oldAt.Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	st, paper := histPaperLegacyStore(t, h.sdb)
	paperRows := func() int {
		var n int
		if err := paper.db.QueryRow(`SELECT COUNT(*) FROM regime_window_history`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	paperBefore := paperRows()

	h.exec(`CREATE TRIGGER fail_prune BEFORE DELETE ON regime_window_history BEGIN SELECT RAISE(ABORT, 'prune blocked'); END`)
	maybePruneRegimeHistory(st, rc, newAt.Add(time.Minute))
	if n := h.count(`SELECT COUNT(*) FROM regime_window_history`); n != 3 {
		t.Fatalf("a failed prune changed rows: %d", n)
	}
	h.exec(`DROP TRIGGER fail_prune`)
	maybePruneRegimeHistory(st, rc, newAt.Add(2*time.Minute))
	if n := h.count(`SELECT COUNT(*) FROM regime_window_history`); n != 3 {
		t.Fatal("the prune must wait for the next hourly pass after a failure")
	}
	maybePruneRegimeHistory(st, rc, newAt.Add(62*time.Minute))
	if n := h.count(`SELECT COUNT(*) FROM regime_window_history`); n != 1 {
		t.Fatalf("rows recorded before the retention window must go, %d left", n)
	}
	if n := h.count(`SELECT COUNT(*) FROM regime_window_transitions`); n != 1 {
		t.Fatalf("transitions inside the window must stay, %d left", n)
	}
	if sig, err := h.sdb.RegimeReversalSignature(key); err != nil || sig != "kept-sig" {
		t.Fatalf("the prune touched reversal signatures: %q %v", sig, err)
	}
	if paperRows() != paperBefore {
		t.Fatal("the prune touched the paper file")
	}
	h.cycle(rc, newAt.Add(2*time.Hour), histBundle(key, 1, histFast("ranging"), newAt.Add(2*time.Hour), false))
	if n := h.count(`SELECT COUNT(*) FROM regime_window_history`); n != 1 {
		t.Fatal("an older bar replayed after the prune was admitted")
	}
	if n := h.count(`SELECT COUNT(*) FROM regime_history_cursors WHERE last_bar_ms = ?`, histHour(48).UnixMilli()); n != 1 {
		t.Fatal("the prune removed the stream cursor")
	}
}

func TestRegimeHistoryRetentionConfigLoaderAndReload(t *testing.T) {
	load := func(regime map[string]any) (*Config, error) {
		path := writeNoEdgeConfigRoot(t, CurrentConfigVersion, map[string]any{"regime": regime},
			paperCBPolicyStrategy("hist-paper", "paper", nil))
		return loadConfig(path, true, false)
	}
	cases := []struct {
		name   string
		regime map[string]any
		want   int
	}{
		{"positive", map[string]any{"enabled": true, "history_retention_days": 7}, 7},
		{"absent", map[string]any{"enabled": true}, 30},
		{"legacy fallback", map[string]any{"enabled": true, "transitions": map[string]any{"retention_days": 12}}, 12},
		{"explicit zero", map[string]any{"enabled": true, "history_retention_days": 0, "transitions": map[string]any{"retention_days": 12}}, 30},
		{"no alert block", map[string]any{"enabled": false, "history_retention_days": 3}, 3},
		{"very large", map[string]any{"enabled": true, "history_retention_days": 2000000000}, 2000000000},
	}
	for _, c := range cases {
		cfg, err := load(c.regime)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got := cfg.Regime.historyRetentionDays(); got != c.want {
			t.Fatalf("%s: retention = %d, want %d", c.name, got, c.want)
		}
		if cutoff := regimeHistoryPruneCutoff(cfg.Regime, histBase); cutoff == "" || cutoff > histBase.Format(time.RFC3339) {
			t.Fatalf("%s: cutoff %q", c.name, cutoff)
		}
	}
	for _, regime := range []map[string]any{
		{"enabled": true, "history_retention_days": -1},
		{"enabled": false, "history_retention_days": -5},
	} {
		if _, err := load(regime); err == nil || !strings.Contains(err.Error(), "regime.history_retention_days must be >= 0") {
			t.Fatalf("negative retention must be refused, got %v", err)
		}
	}

	active, err := load(map[string]any{"enabled": true, "history_retention_days": 7})
	if err != nil {
		t.Fatal(err)
	}
	next, err := load(map[string]any{"enabled": true, "history_retention_days": 8})
	if err != nil {
		t.Fatal(err)
	}
	next.DBFile = active.DBFile
	if err := validateHotReloadCompatible(active, next); err == nil || !strings.Contains(err.Error(), "regime.history_retention_days changed (7 -> 8; restart required)") {
		t.Fatalf("reload of the new key = %v", err)
	}
	legacyActive, err := load(map[string]any{"enabled": true, "transitions": map[string]any{"retention_days": 12}})
	if err != nil {
		t.Fatal(err)
	}
	legacyNext, err := load(map[string]any{"enabled": true, "transitions": map[string]any{"retention_days": 20}})
	if err != nil {
		t.Fatal(err)
	}
	legacyNext.DBFile = legacyActive.DBFile
	if _, err := applyHotReloadConfig(legacyActive, legacyNext, &AppState{Strategies: map[string]*StrategyState{}}, nil, nil); err != nil {
		t.Fatalf("the legacy fallback must stay reloadable: %v", err)
	}
	if got := legacyActive.Regime.historyRetentionDays(); got != 20 {
		t.Fatalf("reloaded legacy retention = %d, want 20", got)
	}
}

func histAPIServe(t *testing.T, ss *StatusServer, network string) (string, bool) {
	t.Helper()
	l, err := net.Listen("tcp", network)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	registered := ss.registerLoopbackOnlyRoutes(mux, l.Addr())
	srv := &http.Server{Handler: mux}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	port := l.Addr().(*net.TCPAddr).Port
	return fmt.Sprintf("http://127.0.0.1:%d", port), registered
}

func histAPIGet(t *testing.T, base, token string, q url.Values) (int, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, base+regimeHistoryRoute+"?"+q.Encode(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&body)
	return resp.StatusCode, body
}

func TestRegimeHistoryAPIExposureBoundsAndSources(t *testing.T) {
	h := newHistHarness(t)
	rc := &RegimeConfig{Enabled: true}
	key := histKey("hyperliquid", "", histSpec)
	for i, label := range []string{"trending_up", "trending_down", "trending_down", "ranging"} {
		b := histBundle(key, i, histFast(label), histAt(i), false)
		b.History.Closed = &regimeClosedBar{Source: "hyperliquid", BarOpenMs: histHour(i - 1).UnixMilli(),
			Windows: map[string]regimeClosedWindow{"fast": {Label: label, MetricsJSON: `{"adx":30}`}}}
		h.cycle(rc, histAt(i), b)
	}
	other := histKey("hyperliquid", "", `{"slow":{"classifier":"adx","period":50,"adx_threshold":20}}`)
	h.cycle(rc, histAt(5), histBundle(other, 5, map[string]string{"slow": "ranging"}, histAt(5), false))
	st, paper := histPaperLegacyStore(t, h.sdb)

	token := "history-token"
	ss := &StatusServer{stateDB: st, statusToken: token}
	base, ok := histAPIServe(t, ss, "127.0.0.1:0")
	if !ok {
		t.Fatal("the loopback listener must serve the route")
	}
	wildBase, wildOK := histAPIServe(t, ss, "0.0.0.0:0")
	if wildOK {
		t.Fatal("a wildcard listener must not serve the route")
	}
	q := url.Values{"symbol": {"BTC"}, "from": {"2026-11-03T00:00:00Z"}, "to": {"2026-11-05T00:00:00Z"}}
	if code, _ := histAPIGet(t, wildBase, token, q); code != http.StatusNotFound {
		t.Fatalf("a loopback client on the wildcard listener got %d", code)
	}
	if code, _ := histAPIGet(t, base, "", q); code != http.StatusUnauthorized {
		t.Fatalf("no token: %d", code)
	}
	if code, _ := histAPIGet(t, base, "wrong", q); code != http.StatusUnauthorized {
		t.Fatalf("wrong token: %d", code)
	}
	noToken := &StatusServer{stateDB: st}
	noTokenBase, _ := histAPIServe(t, noToken, "127.0.0.1:0")
	if code, _ := histAPIGet(t, noTokenBase, "", q); code != http.StatusForbidden {
		t.Fatalf("a server with no status token must deny the route, got %d", code)
	}
	for name, bad := range map[string]url.Values{
		"no symbol":    {"from": q["from"], "to": q["to"]},
		"no from":      {"symbol": {"BTC"}, "to": q["to"]},
		"naive time":   {"symbol": {"BTC"}, "from": {"2026-11-03T00:00:00"}, "to": q["to"]},
		"reversed":     {"symbol": {"BTC"}, "from": q["to"], "to": q["from"]},
		"equal":        {"symbol": {"BTC"}, "from": q["from"], "to": q["from"]},
		"zero limit":   {"symbol": {"BTC"}, "from": q["from"], "to": q["to"], "limit": {"0"}},
		"over limit":   {"symbol": {"BTC"}, "from": q["from"], "to": q["to"], "limit": {"501"}},
		"text limit":   {"symbol": {"BTC"}, "from": q["from"], "to": q["to"], "limit": {"ten"}},
		"offset naive": {"symbol": {"BTC"}, "from": {"2026-11-03 00:00:00+00:00"}, "to": q["to"]},
	} {
		if code, body := histAPIGet(t, base, token, bad); code != http.StatusBadRequest {
			t.Fatalf("%s: %d %v", name, code, body)
		}
	}

	code, body := histAPIGet(t, base, token, q)
	if code != http.StatusOK {
		t.Fatalf("history: %d %v", code, body)
	}
	rows := body["rows"].([]any)
	var keys []string
	for _, r := range rows {
		m := r.(map[string]any)
		keys = append(keys, fmt.Sprintf("%s|%s|%s|%s|%v", m["bar_instant"], m["source"], m["observation_basis"], m["label"], m["score"]))
	}
	want := []string{
		"2026-11-03T23:00:00Z|primary|closed_bar|trending_up|<nil>",
		"2026-11-04T00:00:00Z|primary|worker_bar|trending_up|<nil>",
		"2026-11-04T00:00:00Z|primary|closed_bar|trending_down|<nil>",
		"2026-11-04T01:00:00Z|primary|worker_bar|trending_down|<nil>",
		"2026-11-04T01:00:00Z|primary|closed_bar|trending_down|<nil>",
		"2026-11-04T01:00:00Z|paper|unverified|ranging|<nil>",
		"2026-11-04T02:00:00Z|primary|worker_bar|trending_down|<nil>",
		"2026-11-04T02:00:00Z|primary|closed_bar|ranging|<nil>",
		"2026-11-04T03:00:00Z|primary|worker_bar|ranging|<nil>",
		"2026-11-04T03:59:59.999Z|paper|unverified|trending_up|<nil>",
		"2026-11-04T05:00:00Z|primary|worker_bar|ranging|<nil>",
	}
	if strings.Join(keys, "\n") != strings.Join(want, "\n") || body["truncated"] != false {
		t.Fatalf("rows:\n%s\nwant:\n%s\ntruncated=%v", strings.Join(keys, "\n"), strings.Join(want, "\n"), body["truncated"])
	}
	first := rows[0].(map[string]any)
	if first["bar_open_time"] != "2026-11-03T23:00:00Z" || first["data_source"] != "hyperliquid" || first["spec_json"] != histSpec {
		t.Fatalf("closed row fields = %v", first)
	}
	if m := rows[5].(map[string]any); m["bar_time"] != "2026-11-04T01:00:00" || fmt.Sprint(m["metrics"]) != "map[]" || m["platform"] != "binanceus" {
		t.Fatalf("legacy naive Binance.US row = %v", m)
	}

	bounded := url.Values{"symbol": {"BTC"}, "from": {"2026-11-04T02:00:00+01:00"}, "to": {"2026-11-04T02:00:00Z"}, "timeframe": {"1h"}, "window": {"fast"}, "limit": {"3"}}
	code, body = histAPIGet(t, base, token, bounded)
	if code != http.StatusOK {
		t.Fatalf("bounded: %d %v", code, body)
	}
	rows = body["rows"].([]any)
	keys = nil
	for _, r := range rows {
		m := r.(map[string]any)
		keys = append(keys, fmt.Sprintf("%s|%s", m["bar_instant"], m["observation_basis"]))
	}
	if strings.Join(keys, ",") != "2026-11-04T01:00:00Z|worker_bar,2026-11-04T01:00:00Z|closed_bar,2026-11-04T01:00:00Z|unverified" || body["truncated"] != false {
		t.Fatalf("inclusive from and exclusive to = %v truncated=%v", keys, body["truncated"])
	}
	bounded.Set("limit", "2")
	code, body = histAPIGet(t, base, token, bounded)
	if code != http.StatusOK || len(body["rows"].([]any)) != 2 || body["truncated"] != true {
		t.Fatalf("truncation: %d %v", code, body)
	}

	paper.Close()
	if code, body := histAPIGet(t, base, token, q); code != http.StatusInternalServerError || body["rows"] != nil {
		t.Fatalf("an unreadable source file must fail the whole read, got %d %v", code, body)
	}
}

func TestRegimeHistorySuppressedStatusInAPIAndNote(t *testing.T) {
	h := newHistHarness(t)
	rc := &RegimeConfig{Enabled: true}
	key := histKey("hyperliquid", "", histSpec)
	h.cycle(rc, histAt(0), histBundle(key, 0, histFast("trending_up"), histAt(0), false))
	h.cycle(rc, histAt(1), histBundle(key, 1, histFast("trending_down"), histAt(1), false))
	server := &StatusServer{stateDB: h.st, statusToken: "t"}
	req := httptest.NewRequest(http.MethodGet, "/api/regime/transitions", nil)
	req.Header.Set("Authorization", "Bearer t")
	rec := httptest.NewRecorder()
	server.handleAPIRegimeTransitions(rec, req)
	var body struct {
		Transitions []map[string]any `json:"transitions"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || len(body.Transitions) != 1 || body.Transitions[0]["alert_status"] != regimeAlertStatusSuppressed {
		t.Fatalf("transitions API = %s (%v)", rec.Body.String(), err)
	}
	note := recentRegimeTransitionsNote(h.st, rc, histAt(2))
	if !strings.Contains(note, "hyperliquid/BTC/1h fast: trending_up → trending_down") || !strings.Contains(note, "[alerts off, not sent]") {
		t.Fatalf("status note with alerts off = %q", note)
	}
	if len(h.sent) != 0 {
		t.Fatalf("a suppressed change sent %q", h.sent)
	}
}
