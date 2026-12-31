//go:build pyintegration

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"trading-scheduler/strategyengine"
)

var rhYahooCapturedAt = time.Date(2026, 12, 31, 10, 38, 45, 0, time.UTC)

type rhYahooCase struct {
	id      string
	edit    string
	now     time.Time
	sc      StrategyConfig
	pos     PositionCtx
	rc      *RegimeConfig
	atr     string
	measure bool
	want    string
	refused string
}

type rhYahooDecision struct {
	c       rhYahooCase
	result  *HyperliquidResult
	err     error
	rows    [][]float64
	rowsErr error
	symbol  string
	tf      string
	limit   int
	bundles []regimeBundleRequest
	regimes []*RegimeBundle
	errs    []error
}

func rhYahooStrategy(name, coin, timeframe string, change ...func(*StrategyConfig)) StrategyConfig {
	sc := StrategyConfig{ID: "rh-" + coin + "-" + timeframe, Type: "spot", Platform: "robinhood", Script: robinhoodCheckScript, Args: []string{name, coin, timeframe, "--mode=paper"}}
	for _, f := range change {
		f(&sc)
	}
	return sc
}

func rhYahooCases(t *testing.T) []rhYahooCase {
	t.Helper()
	htf := func(sc *StrategyConfig) { sc.HTFFilter = true }
	closed := func(sc *StrategyConfig) { sc.ClosedBarDecisions = true }
	closes := func(name string, params map[string]interface{}) func(*StrategyConfig) {
		return func(sc *StrategyConfig) { sc.CloseStrategy = &StrategyRef{Name: name, Params: params} }
	}
	adx := &RegimeConfig{Enabled: true, Period: 14, ADXThreshold: 22}
	hourly := &RegimeConfig{Enabled: true, Timeframe: "1h", Period: 14, ADXThreshold: 22}
	fourHour := &RegimeConfig{Enabled: true, Timeframe: "4h", Windows: RegimeWindowsMap{"medium": {Classifier: "composite", Period: 30}, "short": {Classifier: "adx", Period: 10, ADXThreshold: 25}}}
	minute := &RegimeConfig{Enabled: true, Timeframe: "1m", Period: 14, ADXThreshold: 22}
	long := func(price, atr float64) PositionCtx {
		return PositionCtx{Side: "long", AvgCost: price, Quantity: 1.25, InitialQuantity: 2, EntryATR: atr, RiskAnchorPrice: price, Regime: "trending_up"}
	}
	const decided, held = `"held":false`, `"held":true`
	var out []rhYahooCase
	add := func(c rhYahooCase) {
		c.id = fmt.Sprintf("c%03d", len(out))
		if c.now.IsZero() {
			c.now = rhYahooCapturedAt
		}
		if c.atr == "" {
			c.atr = []string{ATRMethodSimple, ATRMethodWilder}[len(out)%2]
		}
		out = append(out, c)
	}
	for _, tf := range sortedStringKeys(robinhoodTimeframes) {
		add(rhYahooCase{sc: rhYahooStrategy("atr_breakout", "BTC", tf, htf)})
		add(rhYahooCase{sc: rhYahooStrategy("rsi", "BTC", tf, closes("tiered_tp_atr", nil)), pos: long(48000, 500), rc: adx, want: `"close_fraction"`})
		if !slices.Contains([]string{"6h", "8h", "12h", "4h"}, tf) {
			add(rhYahooCase{edit: map[string]string{"1M": "priced_months", "1mo": "priced_months"}[tf], sc: rhYahooStrategy("sma_crossover", "SHIB", tf, htf), rc: adx, measure: true, want: `"regime"`})
		}
		if tf != "1m" && closedBarDecisionIntervalsMs[tf] > 0 {
			sc := rhYahooStrategy("atr_breakout", "BTC", tf, closed, closes("tiered_tp_pct", nil))
			add(rhYahooCase{sc: sc, rc: adx, want: decided})
			add(rhYahooCase{sc: sc, pos: long(50000, 400), want: decided})
			add(rhYahooCase{sc: rhYahooStrategy("rsi", "BTC", tf, closed, htf), rc: hourly, want: `"closed_bar_decision"`})
		}
	}
	five := rhYahooStrategy("atr_breakout", "BTC", "5m", closed)
	add(rhYahooCase{edit: "settling_5m", now: time.Date(2026, 12, 31, 10, 35, 10, 0, time.UTC), sc: five, rc: adx, want: "Yahoo settle window at the cutoff"})
	add(rhYahooCase{edit: "not_started_5m", now: time.Date(2026, 12, 31, 10, 35, 30, 0, time.UTC), sc: five, rc: adx, want: "Yahoo has not started the 5m bar"})
	add(rhYahooCase{edit: "missing_closed_5m", now: time.Date(2026, 12, 31, 10, 35, 30, 0, time.UTC), sc: five, rc: adx, want: "is missing from the Yahoo rows"})
	add(rhYahooCase{edit: "missing_closed_5m", now: time.Date(2026, 12, 31, 10, 35, 30, 0, time.UTC), sc: rhYahooStrategy("rsi", "BTC", "5m", closed, closes("tiered_tp_pct", nil)), pos: long(40000, 300), want: held})
	add(rhYahooCase{sc: rhYahooStrategy("atr_breakout", "BTC", "1h", closed), rc: fourHour, want: `"decision_regime"`})
	add(rhYahooCase{sc: rhYahooStrategy("atr_breakout", "BTC", "15m", closed), rc: fourHour, measure: true, want: `"decision_regime"`})
	add(rhYahooCase{sc: rhYahooStrategy("atr_breakout", "BTC", "5m", closed), rc: minute, want: "closed_bar_decisions does not support 1m on robinhood"})
	add(rhYahooCase{sc: rhYahooStrategy("atr_breakout", "BTC", "1h"), rc: fourHour, want: `"medium"`})
	add(rhYahooCase{sc: rhYahooStrategy("rsi", "NOSUCHCOIN", "1h"), refused: "unsupported Robinhood crypto coin 'NOSUCHCOIN'"})
	add(rhYahooCase{edit: "minute_after_midnight", now: time.Date(2026, 12, 31, 0, 5, 30, 0, time.UTC), sc: rhYahooStrategy("rsi", "BTC", "1m")})
	add(rhYahooCase{edit: "live_row_alone", sc: rhYahooStrategy("rsi", "BTC", "1h"), rc: adx})
	add(rhYahooCase{edit: "live_row_alone", sc: rhYahooStrategy("rsi", "BTC", "4h"), rc: adx})
	add(rhYahooCase{edit: "off_grid_inner", sc: rhYahooStrategy("rsi", "BTC", "1h"), rc: adx, refused: "off the 1h grid"})
	add(rhYahooCase{edit: "off_grid_inner", sc: rhYahooStrategy("rsi", "BTC", "4h"), refused: "off the 1h grid"})
	add(rhYahooCase{edit: "off_grid_final", sc: rhYahooStrategy("rsi", "BTC", "1h"), refused: "not inside the current interval"})
	add(rhYahooCase{edit: "twenty_nine_rows", sc: rhYahooStrategy("rsi", "BTC", "1h"), refused: "Insufficient data: 29 candles"})
	add(rhYahooCase{edit: "no_rows", sc: rhYahooStrategy("rsi", "BTC", "1h"), refused: "Insufficient data: 0 candles"})
	add(rhYahooCase{edit: "no_rows", sc: rhYahooStrategy("rsi", "BTC", "30m", htf), want: "no 4h candle frame was returned for BTC"})
	add(rhYahooCase{edit: "no_rows", sc: rhYahooStrategy("rsi", "BTC", "30m", htf, closed), rc: hourly, want: held})
	add(rhYahooCase{edit: "missing_hour", sc: rhYahooStrategy("rsi", "BTC", "4h", closed), rc: adx, want: decided})
	add(rhYahooCase{edit: "price_jump", sc: rhYahooStrategy("atr_breakout", "BTC", "1h"), rc: adx, want: `"signal":1`})
	add(rhYahooCase{edit: "closed_price_jump", sc: rhYahooStrategy("atr_breakout", "BTC", "1h", closed), rc: adx, want: `"signal":1`})
	add(rhYahooCase{edit: "null_hour", sc: rhYahooStrategy("rsi", "BTC", "4h"), rc: adx})
	add(rhYahooCase{edit: "null_volume", sc: rhYahooStrategy("rsi", "BTC", "1h")})
	add(rhYahooCase{edit: "repeated_row", sc: rhYahooStrategy("rsi", "BTC", "1h", closed), want: decided})
	add(rhYahooCase{edit: "live_row_on_monday", sc: rhYahooStrategy("rsi", "BTC", "1w")})
	add(rhYahooCase{edit: "live_row_on_first", sc: rhYahooStrategy("rsi", "BTC", "1mo")})
	add(rhYahooCase{sc: rhYahooStrategy("hold", "BTC", "1h", closes("avwap_stop", nil), func(sc *StrategyConfig) {
		sc.OpenStrategy = StrategyRef{Name: "rsi", Params: map[string]interface{}{"period": 9.0}}
	}), pos: long(51000, 0)})
	catalog, err := strategyengine.DefaultCatalog()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range catalog.Names(strategyengine.KindOpen) {
		if entry, err := catalog.Entry(strategyengine.KindOpen, name); err == nil && entry.SupportsPlatform(robinhoodEngineMarket.platform) {
			add(rhYahooCase{sc: rhYahooStrategy(name, "BTC", "1h", htf)})
		}
	}
	return out
}

func (d *rhYahooDecision) decide(t *testing.T, base string) {
	t.Helper()
	c := &d.c
	client := newYahooClient(base)
	client.budget.now = func() time.Time { return c.now }
	previous := yahooVenue
	yahooVenue = client
	defer func() { yahooVenue = previous }()
	plan := spotCandleNeeds(c.sc, c.rc)
	needs := plan.needs()
	d.symbol, d.tf, d.limit = plan.signal.Symbol, plan.signal.Timeframe, plan.signal.Rows
	d.bundles = collectRegimeBundleRequests([]StrategyConfig{c.sc}, c.rc)
	runnable := map[regimeBundleKey]bool{}
	for i := range d.bundles {
		d.bundles[i].ClosedHistory = true
		runnable[d.bundles[i].Key], needs = true, append(needs, spotBundleNeed(d.bundles[i]))
		if engine := regimeBundleEngine(d.bundles[i], []StrategyConfig{c.sc}, c.rc, nil); engine != strategyEngineGo {
			t.Fatalf("%s: the bundle runs on %s", c.id, engine)
		}
	}
	feed := &marketFeedContext{}
	feed.readYahooCandles(needs)
	feed.yahoo.candles.finish()
	gen := globalRegimeStore.beginPopulation(c.now, nil, d.bundles, runnable)
	for _, req := range d.bundles {
		bundle, err := runRegimeBundleEngine(req, feed.regimeCycle(req.Key.Platform), c.now)
		d.regimes, d.errs = append(d.regimes, bundle), append(d.errs, err)
		if err == nil && !c.measure {
			globalRegimeStore.set(bundle, gen)
		} else {
			globalRegimeStore.set(&RegimeBundle{Key: req.Key, Err: "outage", At: c.now}, gen)
		}
	}
	globalRegimeStore.finish(gen)
	if frame, err := feed.yahoo.candleFrame(plan.signal); err != nil {
		d.rowsErr = err
	} else {
		d.rows = frame.rows
	}
	d.result, _, d.err = runRobinhoodEngineCheck(c.sc, c.pos, c.rc, c.atr, feed)
}

type rhYahooReplay struct {
	ID     string   `json:"id"`
	Path   string   `json:"path"`
	Script string   `json:"script"`
	Args   []string `json:"args"`
	NowMs  int64    `json:"now_ms"`
}

func rhYahooPython(t *testing.T, server string, cases []rhYahooReplay) map[string]spotReplayResult {
	t.Helper()
	root := htfITRoot(t)
	request, err := json.Marshal(map[string]any{"server": server, "cases": cases})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(filepath.Join(root, ".venv", "bin", "python3"), filepath.Join("shared_scripts", "testdata", "robinhood_yahoo", "reference.py"))
	cmd.Dir, cmd.Stdin = root, bytes.NewReader(request)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "YF_DISABLE_CURL_CFFI=1", "PYTHONDONTWRITEBYTECODE=1"}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	raw, err := cmd.Output()
	if err != nil {
		t.Fatalf("reference program: %v\n%s", err, stderr.String())
	}
	var got struct {
		Results []spotReplayResult `json:"results"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("reference output: %v", err)
	}
	out := map[string]spotReplayResult{}
	for _, r := range got.Results {
		out[r.ID] = r
	}
	return out
}

func rhYahooChecksMatchPython(t *testing.T) {
	htfITRoot(t)
	server := newRHYahooServer(t)
	var decisions []*rhYahooDecision
	var replays []rhYahooReplay
	for _, c := range rhYahooCases(t) {
		if why := strategyEngineRobinhoodUnsupported(c.sc, c.rc); why != "" {
			t.Fatalf("%s %v: %s", c.id, c.sc.Args, why)
		}
		base := server.scene(c.id, rhYahooScene{edit: c.edit, now: c.now, interval: yahooRequestInterval(robinhoodTimeframes[c.sc.Args[2]].Yahoo)})
		d := &rhYahooDecision{c: c}
		d.decide(t, base)
		decisions = append(decisions, d)
		args, err := robinhoodCheckScriptArgs(c.sc, c.pos, c.rc, c.atr)
		if err != nil {
			t.Fatal(err)
		}
		now := c.now.UnixMilli()
		replays = append(replays, rhYahooReplay{c.id, c.id, "check_robinhood", args, now},
			rhYahooReplay{c.id + "/rows", c.id, "candles", []string{d.symbol, d.tf, fmt.Sprint(d.limit)}, now})
		for i, req := range d.bundles {
			replays = append(replays, rhYahooReplay{fmt.Sprintf("%s/regime%d", c.id, i), c.id, "check_regime", regimeBundleCheckArgs(req), now})
		}
	}
	python := rhYahooPython(t, server.srv.URL, replays)
	seen := map[string]int{}
	for _, d := range decisions {
		c := d.c
		label := fmt.Sprintf("%s %s %v htf=%v closed=%v", c.id, c.edit, c.sc.Args, c.sc.HTFFilter, c.sc.ClosedBarDecisions)
		reply := python[c.id]
		switch failure := reply.failure(); {
		case failure != "" || d.err != nil:
			if d.err == nil || d.err.Error() != failure || c.refused == "" || !strings.Contains(failure, c.refused) {
				t.Errorf("%s: Python error %q, Go error %v, want %q\n%s", label, failure, d.err, c.refused, reply.Stderr)
			}
			seen["refused"]++
		case c.refused != "":
			t.Errorf("%s: no refusal, want %q", label, c.refused)
		default:
			if differences, err := compareEngineResults(json.RawMessage(reply.Stdout), d.result); err != nil || len(differences) > 0 {
				t.Errorf("%s: %v %+v", label, err, differences)
			}
			text, err := json.Marshal(d.result)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(text), c.want) {
				t.Errorf("%s: the decision does not hold %s: %.1500s", label, c.want, text)
			}
			seen["decided"]++
			seen[fmt.Sprintf("signal %d", d.result.Signal)]++
		}
		rows := python[c.id+"/rows"]
		var candles struct {
			Rows [][]float64 `json:"rows"`
		}
		if json.Unmarshal([]byte(rows.Stdout), &candles) != nil {
			if d.rowsErr == nil || !strings.Contains(rows.Stderr, d.rowsErr.Error()) {
				t.Errorf("%s: Python rows failed with %s, Go with %v", label, rows.Stderr, d.rowsErr)
			}
		} else if d.rowsErr != nil || !slices.EqualFunc(candles.Rows, d.rows, slices.Equal[[]float64]) {
			t.Errorf("%s: the candle rows differ: Python %d, Go %d %v\n%s", label, len(candles.Rows), len(d.rows), d.rowsErr, rhYahooRowDifference(candles.Rows, d.rows))
		}
		for i, req := range d.bundles {
			reply := python[fmt.Sprintf("%s/regime%d", c.id, i)]
			failure := reply.failure()
			if failure != "" || d.errs[i] != nil {
				if d.errs[i] == nil || !strings.Contains(d.errs[i].Error(), failure) {
					t.Errorf("%s: regime bundle: Python error %q, Go error %v", label, failure, d.errs[i])
				}
				seen["regime error"]++
				continue
			}
			if got := compareSpotBundle(req, d.regimes[i], nil, reply, c.now); got.verdict != compareVerdictEqual {
				t.Errorf("%s: regime bundle %s: %+v", label, req.Key, got)
			}
			if d.regimes[i].History.Closed != nil {
				seen["regime history"]++
			} else {
				seen["regime gap"]++
			}
		}
	}
	for _, name := range []string{"refused", "decided", "regime history", "regime gap", "regime error", "signal 0", "signal 1", "signal -1"} {
		if seen[name] == 0 {
			t.Errorf("no case covers %q: %v", name, seen)
		}
	}
	t.Logf("compared %d cases: %v; yfinance sent %d chart requests, Go sent %d", len(decisions), seen,
		server.seen(func(h rhYahooHit) bool { return !h.Go }), server.seen(func(h rhYahooHit) bool { return h.Go }))
	if n := server.seen(func(h rhYahooHit) bool { return !h.Go && h.Query.Get("crumb") == "crumb" }); n < len(decisions) {
		t.Errorf("yfinance sent only %d chart requests", n)
	}
}

func rhYahooRowDifference(python, engine [][]float64) string {
	for i := range min(len(python), len(engine)) {
		if !slices.Equal(python[i], engine[i]) {
			return fmt.Sprintf("row %d of %d and %d: Python %v, Go %v", i, len(python), len(engine), python[i], engine[i])
		}
	}
	return ""
}
