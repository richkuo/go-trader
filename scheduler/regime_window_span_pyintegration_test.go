//go:build pyintegration

package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const regimeSpanParityDriver = `import json, subprocess, sys
root = sys.argv[1]
sys.path[:0] = [root + "/backtest", root + "/shared_tools"]
from directional_certification import certified_states, directional_cert_identity, parse_certifications_strict
from regime import parse_regime_windows_spec_json, required_ohlcv_limit, resolve_regime_for_strategy

req = json.load(sys.stdin)
out = {"cases": [], "refusals": [], "certs": [], "bundles": [], "wire": ""}
for case in req["cases"]:
    resolved = resolve_regime_for_strategy(case["regime"], case["strategy"])
    windows = resolved.get("windows") or {}
    periods = {name: (spec if isinstance(spec, int) else spec["period"]) for name, spec in windows.items()}
    identity = directional_cert_identity(case["strategy"], case["regime"]) or {}
    out["cases"].append({"periods": periods,
                         "limit": required_ohlcv_limit(int(resolved.get("period") or 14), windows or None),
                         "require_window": bool(identity.get("require_window")),
                         "window": identity.get("window") or ""})
for case in req["refusals"]:
    try:
        resolve_regime_for_strategy(case["regime"], case["strategy"])
        out["refusals"].append("")
    except ValueError as exc:
        out["refusals"].append(str(exc))
table = parse_certifications_strict(req["artifact"])
for case in req["cert_cases"]:
    identity = directional_cert_identity(case["strategy"], case["regime"])
    states = certified_states(table, identity["asset"], identity["timeframe"], identity["classifier"],
                              window=identity["window"], require_window=identity["require_window"])
    out["certs"].append(states is not None)
rows = [[1700000000000 + i * 3600000, 100.0 + i * 0.5, 101.0 + i * 0.5, 99.0 + i * 0.5, 100.0 + i * 0.5, 1000.0]
        for i in range(400)]
for args in req["bundle_args"]:
    payload = {"v": 2, "market": {"version": 4, "snapshot_id": "span", "feed_complete": True, "mids": {},
               "frames": {"BTC|1h": {"rows": rows, "required": 400, "bars": 400, "ready": True,
                                     "source": "ws", "forming_bar_included": True}}}}
    proc = subprocess.run([sys.executable, root + "/shared_scripts/check_regime.py", *args, "--market-stdin"],
                          input=json.dumps(payload), capture_output=True, text=True, timeout=60)
    assert proc.returncode == 0, proc.stderr + proc.stdout
    out["bundles"].append(json.loads(proc.stdout)["regime"])
try:
    parse_regime_windows_spec_json(json.dumps({"slow": "7d"}))
except ValueError as exc:
    out["wire"] = str(exc)
json.dump(out, sys.stdout)
`

type regimeSpanParityOut struct {
	Cases []struct {
		Periods       map[string]int `json:"periods"`
		Limit         int            `json:"limit"`
		RequireWindow bool           `json:"require_window"`
		Window        string         `json:"window"`
	} `json:"cases"`
	Refusals []string                     `json:"refusals"`
	Certs    []bool                       `json:"certs"`
	Bundles  []map[string]json.RawMessage `json:"bundles"`
	Wire     string                       `json:"wire"`
}

func writeRegimeSpanConfig(t *testing.T, dir, name string, regime map[string]any, strategies ...map[string]any) string {
	t.Helper()
	db := name
	if strings.HasPrefix(name, "reload-") {
		db = "reload"
	}
	root := map[string]any{
		"config_version": CurrentConfigVersion, "interval_seconds": 300,
		"db_file": filepath.Join(dir, db+".db"), "log_dir": filepath.Join(dir, "logs"),
		"regime": regime, "strategies": strategies,
	}
	blob, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name+".json")
	if err := os.WriteFile(path, blob, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func regimeSpanStrategyJSON(id, tf string, extra map[string]any) map[string]any {
	out := map[string]any{
		"id": id, "type": "perps", "platform": "hyperliquid", "script": "shared_scripts/check_hyperliquid.py",
		"args": []string{"sma_crossover", "BTC", tf, "--mode=paper"}, "capital": 1000, "leverage": 1,
		"stop_loss_pct": 3.0, "allow_no_edge": true,
	}
	for k, v := range extra {
		out[k] = v
	}
	return out
}

func rawConfigRegime(t *testing.T, path string) (map[string]any, []map[string]any) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var root struct {
		Regime     map[string]any   `json:"regime"`
		Strategies []map[string]any `json:"strategies"`
	}
	if err := json.Unmarshal(data, &root); err != nil {
		t.Fatal(err)
	}
	return root.Regime, root.Strategies
}

func runRegimeSpanParityDriver(t *testing.T, req any) regimeSpanParityOut {
	t.Helper()
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	python := filepath.Join(root, ".venv", "bin", "python3")
	if _, err := os.Stat(python); err != nil {
		t.Skipf("repository virtualenv missing (%v); run uv sync", err)
	}
	dir := t.TempDir()
	driver := filepath.Join(dir, "regime_span_parity_driver.py")
	if err := os.WriteFile(driver, []byte(regimeSpanParityDriver), 0o600); err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(python, "-I", driver, root)
	cmd.Dir = dir
	cmd.Stdin = bytes.NewReader(body)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("span parity driver: %v\n%s", err, stderr.String())
	}
	var out regimeSpanParityOut
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("parse driver output: %v\n%s", err, stdout.String())
	}
	return out
}

func TestRegimeWindowSpanLoadDispatchAndOfflineParity(t *testing.T) {
	dir := t.TempDir()
	windows := map[string]any{
		"slow":   "7d",
		"medium": map[string]any{"classifier": "composite", "span": " 2d "},
		"odd":    map[string]any{"span": "100m"},
	}
	spanPath := writeRegimeSpanConfig(t, dir, "span", map[string]any{"enabled": true, "windows": windows},
		regimeSpanStrategyJSON("hl-5m", "5m", nil),
		regimeSpanStrategyJSON("hl-30m", "30m", nil),
		regimeSpanStrategyJSON("hl-1h", "1h", map[string]any{"regime_directional_window": "slow"}))
	overridePath := writeRegimeSpanConfig(t, dir, "override", map[string]any{"enabled": true, "timeframe": "1h", "windows": map[string]any{"slow": "7d"}},
		regimeSpanStrategyJSON("hl-5m-over", "5m", nil))
	periodPath := writeRegimeSpanConfig(t, dir, "period", map[string]any{"enabled": true, "windows": map[string]any{"slow": 168, "medium": map[string]any{"classifier": "composite", "period": 48}, "odd": map[string]any{"period": 2}}},
		regimeSpanStrategyJSON("hl-1h", "1h", map[string]any{"regime_directional_window": "slow"}))

	want := map[string]map[string]int{
		"hl-5m":      {"slow": 2016, "medium": 576, "odd": 20},
		"hl-30m":     {"slow": 336, "medium": 96, "odd": 4},
		"hl-1h":      {"slow": 168, "medium": 48, "odd": 2},
		"hl-5m-over": {"slow": 168},
	}
	type goCase struct {
		sc  StrategyConfig
		rc  *RegimeConfig
		req regimeBundleRequest
	}
	var goCases []goCase
	driverCases := []map[string]any{}
	for _, path := range []string{spanPath, overridePath, periodPath} {
		cfg, err := LoadConfig(path)
		if err != nil {
			t.Fatalf("LoadConfig %s: %v", path, err)
		}
		rawRegime, rawStrategies := rawConfigRegime(t, path)
		for i, sc := range cfg.Strategies {
			req, ok := strategyRegimeBundleRequest(sc, cfg.Regime)
			if !ok {
				t.Fatalf("%s %s: no bundle request", path, sc.ID)
			}
			var specs RegimeWindowsMap
			if err := json.Unmarshal([]byte(req.Key.SpecJSON), &specs); err != nil {
				t.Fatalf("%s %s spec: %v", path, sc.ID, err)
			}
			if path != periodPath {
				for name, period := range want[sc.ID] {
					if specs[name].Period != period {
						t.Fatalf("%s window %s: period %d, want %d (spec %s)", sc.ID, name, specs[name].Period, period, req.Key.SpecJSON)
					}
				}
				args := strings.Join(appendRegimeArgs(nil, sc, cfg.Regime), " ")
				if !strings.Contains(args, req.Key.SpecJSON) || !strings.Contains(args, "--ohlcv-limit "+itoa(req.OhlcvLimit)) {
					t.Fatalf("%s single-check args %q do not carry the bundle spec %s and limit %d", sc.ID, args, req.Key.SpecJSON, req.OhlcvLimit)
				}
				key, ok := hlBatchKeyForStrategy(sc, cfg)
				if !ok || key.OhlcvLimit != req.OhlcvLimit {
					t.Fatalf("%s batch key %+v, want limit %d", sc.ID, key, req.OhlcvLimit)
				}
				groupRC, uniform := hlBatchGroupRegimeConfig([]StrategyConfig{sc}, cfg.Regime, key.OhlcvLimit)
				if !uniform || regimeWindowsSpecJSON(groupRC) != req.Key.SpecJSON {
					t.Fatalf("%s batch spec differs from the bundle spec", sc.ID)
				}
			}
			goCases = append(goCases, goCase{sc: sc, rc: cfg.Regime, req: req})
			driverCases = append(driverCases, map[string]any{"regime": rawRegime, "strategy": rawStrategies[i]})
		}
	}

	spanCfg, _ := LoadConfig(spanPath)
	hlMixed := []StrategyConfig{spanCfg.Strategies[0], spanCfg.Strategies[2]}
	if _, uniform := hlBatchGroupRegimeConfig(hlMixed, spanCfg.Regime, 0); uniform {
		t.Fatal("a batch whose members resolve to different specs must fall back to per-strategy checks")
	}

	future := time.Now().UTC().Add(48 * time.Hour).Format(time.RFC3339)
	artifact := map[string]any{"schema_version": 1, "certified": []map[string]any{
		{"asset": "BTC", "timeframe": "1h", "classifier": "adx", "expires_at": future, "states": map[string]string{"trending_up": "long"}},
	}}
	qualified := map[string]any{"schema_version": 1, "certified": []map[string]any{
		{"asset": "BTC", "timeframe": "1h", "classifier": "adx", "expires_at": future, "states": map[string]string{"trending_up": "long"},
			"window": map[string]any{"classifier": "adx", "period": 168, "adx_threshold": 20}},
	}}
	mismatched := map[string]any{"schema_version": 1, "certified": []map[string]any{
		{"asset": "BTC", "timeframe": "1h", "classifier": "adx", "expires_at": future, "states": map[string]string{"trending_up": "long"},
			"window": map[string]any{"classifier": "adx", "period": 169, "adx_threshold": 20}},
	}}
	spanRaw, spanStrategies := rawConfigRegime(t, spanPath)
	periodRaw, periodStrategies := rawConfigRegime(t, periodPath)
	certCases := []map[string]any{
		{"regime": spanRaw, "strategy": spanStrategies[2]},
		{"regime": periodRaw, "strategy": periodStrategies[0]},
	}
	periodCfg, _ := LoadConfig(periodPath)
	goCertified := func(blob map[string]any, sc StrategyConfig, rc *RegimeConfig) bool {
		data, _ := json.Marshal(blob)
		set, err := parseDirectionalCertSet(data)
		if err != nil {
			t.Fatalf("Go certification parse: %v", err)
		}
		cell, ok := directionalCertCellFor(sc, rc)
		if !ok {
			t.Fatal("directional cell did not resolve")
		}
		_, certified := set.CellCertified(cell, time.Now().UTC())
		return certified
	}
	expectCerts := map[string][2]bool{
		"legacy":     {false, true},
		"qualified":  {true, true},
		"mismatched": {false, true},
	}
	bundleArgs := [][]string{}
	for _, c := range goCases {
		if c.sc.ID == "hl-1h" {
			bundleArgs = append(bundleArgs, regimeBundleCheckArgs(c.req))
		}
	}
	for name, blob := range map[string]map[string]any{"legacy": artifact, "qualified": qualified, "mismatched": mismatched} {
		goSpan := goCertified(blob, spanCfg.Strategies[2], spanCfg.Regime)
		goPeriod := goCertified(blob, periodCfg.Strategies[0], periodCfg.Regime)
		if goSpan != expectCerts[name][0] || goPeriod != expectCerts[name][1] {
			t.Fatalf("%s artifact: Go span certified=%v period certified=%v, want %v", name, goSpan, goPeriod, expectCerts[name])
		}
		out := runRegimeSpanParityDriver(t, map[string]any{
			"cases": driverCases, "refusals": []any{}, "artifact": blob, "cert_cases": certCases, "bundle_args": bundleArgs,
		})
		if out.Certs[0] != goSpan || out.Certs[1] != goPeriod {
			t.Fatalf("%s artifact: Python certified %v, Go span=%v period=%v", name, out.Certs, goSpan, goPeriod)
		}
		for i, c := range goCases {
			resolved := regimeConfigForStrategy(c.sc, c.rc)
			for wname, spec := range resolved.Windows {
				if out.Cases[i].Periods[wname] != spec.Period {
					t.Fatalf("%s window %s: Python period %d, Go %d", c.sc.ID, wname, out.Cases[i].Periods[wname], spec.Period)
				}
			}
			if out.Cases[i].Limit != c.req.OhlcvLimit {
				t.Fatalf("%s lookback: Python %d, Go %d", c.sc.ID, out.Cases[i].Limit, c.req.OhlcvLimit)
			}
			cell, _ := directionalCertCellFor(c.sc, c.rc)
			if out.Cases[i].RequireWindow != cell.RequireWindow {
				t.Fatalf("%s require_window: Python %v, Go %v", c.sc.ID, out.Cases[i].RequireWindow, cell.RequireWindow)
			}
		}
		if len(out.Bundles) != 2 || string(out.Bundles[0]["slow"]) != string(out.Bundles[1]["slow"]) || string(out.Bundles[0]["medium"]) != string(out.Bundles[1]["medium"]) {
			t.Fatalf("span and period configs gave different check_regime.py labels on the same candles: %v", out.Bundles)
		}
		if !strings.Contains(out.Wire, "must be int or object") {
			t.Fatalf("the check wire parser must stay period-only, got %q", out.Wire)
		}
	}

	refusalCases := []map[string]any{
		{"regime": map[string]any{"enabled": true, "windows": map[string]any{"slow": "1h"}}, "strategy": map[string]any{"args": []string{"x", "BTC", "1h"}}},
		{"regime": map[string]any{"enabled": true, "windows": map[string]any{"slow": "1M"}}, "strategy": map[string]any{"args": []string{"x", "BTC", "1h"}}},
		{"regime": map[string]any{"enabled": true, "windows": map[string]any{"slow": map[string]any{"span": "7d", "period": 3}}}, "strategy": map[string]any{"args": []string{"x", "BTC", "1h"}}},
		{"regime": map[string]any{"enabled": true, "windows": map[string]any{"slow": "7d"}}, "strategy": map[string]any{"args": []string{"x", "BTC", "1mo"}}},
	}
	out := runRegimeSpanParityDriver(t, map[string]any{
		"cases": []any{}, "refusals": refusalCases, "artifact": artifact, "cert_cases": []any{}, "bundle_args": [][]string{},
	})
	for i, msg := range out.Refusals {
		if msg == "" {
			t.Fatalf("Python accepted refusal case %d", i)
		}
	}
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func TestRegimeWindowSpanAdmissionAndReload(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name    string
		regime  map[string]any
		strat   []map[string]any
		feed    string
		wantErr string
	}{
		{"unknown-field", map[string]any{"enabled": true, "windows": map[string]any{"slow": map[string]any{"span": "7d", "lenght": 3}}}, []map[string]any{regimeSpanStrategyJSON("a", "1h", nil)}, "", `unknown field "lenght"`},
		{"both", map[string]any{"enabled": true, "windows": map[string]any{"slow": map[string]any{"span": "7d", "period": 3}}}, []map[string]any{regimeSpanStrategyJSON("a", "1h", nil)}, "", "exactly one of period or span"},
		{"null", map[string]any{"enabled": true, "windows": map[string]any{"slow": nil}}, []map[string]any{regimeSpanStrategyJSON("a", "1h", nil)}, "", "not null"},
		{"month", map[string]any{"enabled": true, "windows": map[string]any{"slow": "1M"}}, []map[string]any{regimeSpanStrategyJSON("a", "1h", nil)}, "", "calendar duration"},
		{"overflow", map[string]any{"enabled": true, "windows": map[string]any{"slow": "99999999999999999999d"}}, []map[string]any{regimeSpanStrategyJSON("a", "1h", nil)}, "", "too large"},
		{"one-bar", map[string]any{"enabled": true, "windows": map[string]any{"slow": "1h"}}, []map[string]any{regimeSpanStrategyJSON("a", "1h", nil)}, "", "at least 2 bars"},
		{"capacity-edge-rest", map[string]any{"enabled": true, "windows": map[string]any{"slow": "12340m"}}, []map[string]any{regimeSpanStrategyJSON("a", "5m", map[string]any{"closed_bar_decisions": true})}, "", ""},
		{"capacity-over-rest", map[string]any{"enabled": true, "windows": map[string]any{"slow": "12341m"}}, []map[string]any{regimeSpanStrategyJSON("a", "5m", nil)}, "", "check script candle request: regime frame 5m needs 4949 bars"},
		{"capacity-over-websocket", map[string]any{"enabled": true, "windows": map[string]any{"slow": "12341m"}}, []map[string]any{regimeSpanStrategyJSON("a", "5m", nil)}, "websocket", "embedded market feed history request"},
		{"capacity-over-signal", map[string]any{"enabled": true, "timeframe": "1m", "windows": map[string]any{"slow": "2469m"}}, []map[string]any{regimeSpanStrategyJSON("a", "5m", nil)}, "", "regime frame 1m needs 4949 bars"},
		{"unverified-source", map[string]any{"enabled": true, "windows": map[string]any{"slow": "7d"}}, []map[string]any{
			regimeSpanStrategyJSON("a", "1h", nil),
			{"id": "spot-btc", "type": "spot", "platform": "binanceus", "script": "shared_scripts/check_strategy.py", "args": []string{"sma_crossover", "BTC/USDT", "1h", "--mode=paper"}, "capital": 1000, "allow_no_edge": true},
		}, "", "source binanceus"},
	}
	for _, c := range cases {
		path := writeRegimeSpanConfig(t, dir, c.name, c.regime, c.strat...)
		if c.feed != "" {
			data, _ := os.ReadFile(path)
			var root map[string]any
			_ = json.Unmarshal(data, &root)
			root["market_feed"] = c.feed
			blob, _ := json.Marshal(root)
			_ = os.WriteFile(path, blob, 0o600)
		}
		_, err := LoadConfig(path)
		switch {
		case c.wantErr == "" && err != nil:
			t.Fatalf("%s: unexpected load error %v", c.name, err)
		case c.wantErr != "" && (err == nil || !strings.Contains(err.Error(), c.wantErr)):
			t.Fatalf("%s: load error %v, want %q", c.name, err, c.wantErr)
		}
	}

	periodPath := writeRegimeSpanConfig(t, dir, "reload-period", map[string]any{"enabled": true, "windows": map[string]any{"slow": 168}},
		regimeSpanStrategyJSON("r", "1h", nil))
	spanPath := writeRegimeSpanConfig(t, dir, "reload-span", map[string]any{"enabled": true, "windows": map[string]any{"slow": "7d"}},
		regimeSpanStrategyJSON("r", "1h", nil))
	changedPath := writeRegimeSpanConfig(t, dir, "reload-changed", map[string]any{"enabled": true, "windows": map[string]any{"slow": "8d"}},
		regimeSpanStrategyJSON("r", "1h", nil))
	tfPath := writeRegimeSpanConfig(t, dir, "reload-tf", map[string]any{"enabled": true, "timeframe": "30m", "windows": map[string]any{"slow": "7d"}},
		regimeSpanStrategyJSON("r", "1h", nil))
	load := func(path string) *Config {
		cfg, err := LoadConfig(path)
		if err != nil {
			t.Fatalf("LoadConfig %s: %v", path, err)
		}
		return cfg
	}
	openState := func() *AppState {
		return &AppState{Strategies: map[string]*StrategyState{"r": {ID: "r", Positions: map[string]*Position{
			"BTC": {Symbol: "BTC", Quantity: 1, AvgCost: 100, Side: "long", RegimeWindows: map[string]string{"slow": "trending_up"}},
		}}}}
	}

	cfg := load(periodPath)
	before, _ := strategyRegimeBundleRequest(cfg.Strategies[0], cfg.Regime)
	changes, err := applyHotReloadConfig(cfg, load(spanPath), openState(), nil, nil)
	if err != nil {
		t.Fatalf("equivalent period-to-span reload refused: %v", err)
	}
	after, _ := strategyRegimeBundleRequest(cfg.Strategies[0], cfg.Regime)
	if before.Key != after.Key || before.OhlcvLimit != after.OhlcvLimit {
		t.Fatalf("equivalent reload changed the bundle identity: %+v -> %+v", before.Key, after.Key)
	}
	if !cfg.Regime.Windows["slow"].hasSpan() || !strings.Contains(strings.Join(changes, "\n"), "regime.windows") {
		t.Fatalf("equivalent reload did not apply the span representation: %v", changes)
	}
	if view := formatRegimeWindowsInspectMapAt(cfg.Regime.Windows, cfg.Regime, "1h"); !strings.Contains(view, "span=7d period=168") {
		t.Fatalf("inspect after reload = %q", view)
	}

	for _, next := range []string{changedPath, tfPath} {
		cfg := load(spanPath)
		prior := cfg.Regime.Windows["slow"]
		if _, err := applyHotReloadConfig(cfg, load(next), openState(), nil, nil); err == nil || !strings.Contains(err.Error(), "restart required") {
			t.Fatalf("%s: reload error %v, want restart required", filepath.Base(next), err)
		}
		if !regimeWindowSpecsIdentical(cfg.Regime.Windows["slow"], prior) {
			t.Fatalf("%s: a refused reload changed the live window", filepath.Base(next))
		}
	}
}

func TestRegimeWindowSpanTransitionHistoryPerTimeframe(t *testing.T) {
	dir := t.TempDir()
	transitions := map[string]any{"enabled": true, "debounce_cycles": 1}
	spanPath := writeRegimeSpanConfig(t, dir, "reload-history-span", map[string]any{"enabled": true, "transitions": transitions,
		"windows": map[string]any{"slow": "7d", "fast": "2d"}},
		regimeSpanStrategyJSON("h-5m", "5m", nil), regimeSpanStrategyJSON("h-1h", "1h", nil))
	periodPath := writeRegimeSpanConfig(t, dir, "reload-history-period", map[string]any{"enabled": true, "transitions": transitions,
		"windows": map[string]any{"slow": 168, "fast": 48}},
		regimeSpanStrategyJSON("h-1h", "1h", nil))
	spanCfg, err := LoadConfig(spanPath)
	if err != nil {
		t.Fatal(err)
	}
	periodCfg, err := LoadConfig(periodPath)
	if err != nil {
		t.Fatal(err)
	}
	sdb, err := OpenStateDB(filepath.Join(dir, "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer sdb.Close()
	var sent []string
	resetRegimeAlertRuntime(t)
	regimeAlertSendFn = func(_ *MultiNotifier, msg string) { sent = append(sent, msg) }
	snap := func(label string) RegimeSnapshot {
		return RegimeSnapshot{Ready: true, Bars: 500, Need: 337, Regime: label, Available: true}
	}
	cycle := func(cfg *Config, i int, fast string) {
		store := &RegimeStore{}
		gen := store.resetForCycle(time.Now())
		at := time.Date(2026, 11, 29, i, 0, 0, 0, time.UTC)
		for _, req := range collectRegimeBundleRequests(cfg.Strategies, cfg.Regime) {
			store.set(&RegimeBundle{Key: req.Key, BarTime: at.Add(-time.Minute).Format(time.RFC3339),
				History: &regimeBundleHistory{Source: req.Key.Platform, CutoffMs: at.UnixMilli()},
				Payload: RegimePayload{MultiMode: true, Windows: map[string]RegimeSnapshot{"slow": snap("trending_up"), "fast": snap(fast)}}}, gen)
		}
		processRegimeTransitionAlerts(singleFileStore(sdb), store, cfg.Regime, nil, at)
	}
	cycle(spanCfg, 1, "trending_up")
	cycle(spanCfg, 2, "trending_down")
	reqs := collectRegimeBundleRequests(spanCfg.Strategies, spanCfg.Regime)
	if len(reqs) != 2 || reqs[0].Key == reqs[1].Key {
		t.Fatalf("two timeframes must keep distinct bundle keys: %+v", reqs)
	}
	joined := strings.Join(sent, "\n")
	for _, tf := range []string{"5m", "1h"} {
		if !strings.Contains(joined, "BTC/"+tf+" window fast: trending_up → trending_down") {
			t.Fatalf("no %s transition alert in %q", tf, joined)
		}
		if !strings.Contains(joined, "BTC/"+tf+": longest window slow=trending_up, opposing shorter windows: fast=trending_down") {
			t.Fatalf("no %s reversal alert in %q", tf, joined)
		}
	}
	for _, req := range reqs {
		if n := regimeStreamRowCount(t, sdb.db, "regime_window_history", req.Key, "fast", ""); n != 2 {
			t.Fatalf("%s history rows = %d, want 2", req.Key, n)
		}
	}
	periodReq, _ := strategyRegimeBundleRequest(periodCfg.Strategies[0], periodCfg.Regime)
	if periodReq.Key != reqs[0].Key && periodReq.Key != reqs[1].Key {
		t.Fatalf("an equivalent period definition must reuse the span history key, got %s", periodReq.Key)
	}
	cycle(periodCfg, 3, "trending_down")
	if n := regimeStreamRowCount(t, sdb.db, "regime_window_history", periodReq.Key, "fast", ""); n != 3 {
		t.Fatalf("equivalent definition history rows = %d, want 3", n)
	}
	if strings.Count(strings.Join(sent, "\n"), "Regime reversal pattern") != 2 {
		t.Fatalf("the equivalent definition must reuse the stored reversal signature: %q", sent)
	}
}
