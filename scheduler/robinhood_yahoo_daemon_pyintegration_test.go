//go:build pyintegration

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func rhYahooBuyRows(_, interval string) [][]any {
	step, count := yahooIntervalMs[interval], 900
	last := time.Now().UnixMilli()
	last -= last % step
	rows := make([][]any, 0, count)
	for i := range count {
		px := 112 - 0.01*float64(i)
		if i == count-1 {
			px = 120
		}
		rows = append(rows, []any{last - int64(count-1-i)*step, px, px + 0.2, px - 0.2, px, 10.0})
	}
	return rows
}

func rhYahooReadFaults(t *testing.T) {
	server := newRHYahooServer(t)
	hour := func(change ...func(*StrategyConfig)) StrategyConfig {
		return rhYahooStrategy("rsi", "BTC", "1h", change...)
	}
	answer := func(code int, body string) func(http.ResponseWriter, *http.Request) bool {
		return func(w http.ResponseWriter, _ *http.Request) bool {
			w.WriteHeader(code)
			fmt.Fprint(w, body)
			return true
		}
	}
	for _, tc := range []struct {
		name, edit string
		sc         StrategyConfig
		fault      func(http.ResponseWriter, *http.Request) bool
		want       string
	}{
		{"not_found", "", hour(), answer(404, `{"chart":{"result":null,"error":{"code":"Not Found","description":"No data found,\n symbol may be delisted"}}}`), "/v8/finance/chart/BTC-USD: status 404: No data found,  symbol may be delisted"},
		{"server_error", "", hour(), answer(500, "<html>"), "/v8/finance/chart/BTC-USD: status 500"},
		{"redirect", "", hour(), func(w http.ResponseWriter, r *http.Request) bool {
			http.Redirect(w, r, server.srv.URL+"/redirected"+yahooChartPath+"BTC-USD", http.StatusFound)
			return true
		}, "status 302"},
		{"malformed_body", "", hour(), answer(200, `{"chart":{"result":[{"meta":`), "malformed reply"},
		{"error_beside_status_200", "", hour(), answer(200, `{"chart":{"result":null,"error":{"code":"x","description":"no such range"}}}`), `malformed reply: Yahoo reports "no such range"`},
		{"body_over_the_limit", "", hour(), answer(200, strings.Repeat(" ", yahooMaxBody+1)), "the reply is larger than"},
		{"null_price", "null_price", hour(), nil, "the BTC 1h candle at 2026-12-30T05:00:00Z has a open value that is not a finite number"},
		{"stale_row", "old_rows", hour(), nil, "stale candles: the newest BTC 1h candle opened at 2026-12-31T08:00:00Z"},
		{"other_time_zone", "other_zone", rhYahooStrategy("rsi", "BTC", "1d"), nil, `rows follow the time zone "Europe/London", and only UTC is supported`},
		{"no_trading_periods", "no_periods", hour(), nil, "names no trading period"},
	} {
		c := rhYahooCase{id: "fault-" + tc.name, edit: tc.edit, now: rhYahooCapturedAt, sc: tc.sc, atr: ATRMethodSimple}
		d := &rhYahooDecision{c: c}
		d.decide(t, server.scene(c.id, rhYahooScene{edit: tc.edit, now: c.now, fault: tc.fault}))
		if d.err == nil || !strings.Contains(d.err.Error(), tc.want) || d.result != nil {
			t.Errorf("%s: result %v, error %v, want %q", tc.name, d.result, d.err, tc.want)
		}
		if n := server.seen(func(h rhYahooHit) bool { return h.Case == c.id }); n != 1 {
			t.Errorf("%s: %d requests, want one with no retry", tc.name, n)
		}
	}

	read := func(client *yahooClient, needs ...candleNeed) *candleCycle {
		cycle := startCandleCycle(shutdownReadOnlyCtx, newYahooCandles(client, needs), needs, client.budget.now(), client.batchTimeout)
		cycle.finish()
		return cycle
	}
	client := func(name string, scene rhYahooScene) *yahooClient {
		scene.now = rhYahooCapturedAt
		c := newYahooClient(server.scene(name, scene))
		c.budget.now = func() time.Time { return rhYahooCapturedAt }
		return c
	}
	need := candleNeed{Symbol: "BTC", Timeframe: "1h", Rows: 200}
	requests := func(name string) int { return server.seen(func(h rhYahooHit) bool { return h.Case == name }) }

	for name, tc := range map[string]struct {
		header string
		pause  time.Duration
	}{"limit-with-header": {"90", 90 * time.Second}, "limit-without-header": {"", yahooLimitPause}} {
		limited := true
		c := client(name, rhYahooScene{fault: func(w http.ResponseWriter, _ *http.Request) bool {
			if limited {
				if tc.header != "" {
					w.Header().Set("Retry-After", tc.header)
				}
				w.WriteHeader(http.StatusTooManyRequests)
			}
			return limited
		}})
		if _, _, err := read(c, need).rows("BTC", "1h", 200); err == nil || !strings.HasPrefix(err.Error(), "rate limited: ") || !strings.Contains(err.Error(), "status 429") {
			t.Errorf("%s: %v", name, err)
		}
		limited = false
		now := rhYahooCapturedAt.Add(tc.pause - time.Second)
		c.budget.now = func() time.Time { return now }
		if _, _, err := read(c, need).rows("BTC", "1h", 200); err == nil || !strings.HasPrefix(err.Error(), "rate limited: ") || requests(name) != 1 {
			t.Errorf("%s during the pause: %v after %d requests", name, err, requests(name))
		}
		now = rhYahooCapturedAt.Add(tc.pause + time.Second)
		if _, rows, err := read(c, need).rows("BTC", "1h", 200); err != nil || len(rows) != 200 || requests(name) != 2 {
			t.Errorf("%s after the pause: %d rows, %v after %d requests", name, len(rows), err, requests(name))
		}
	}

	release := make(chan struct{})
	defer close(release)
	wait := func(_ http.ResponseWriter, r *http.Request) bool {
		select {
		case <-release:
		case <-r.Context().Done():
		}
		return true
	}
	slow := client("request-timeout", rhYahooScene{fault: wait})
	slow.requestTimeout = 200 * time.Millisecond
	if _, _, err := read(slow, need).rows("BTC", "1h", 200); err == nil || !strings.Contains(err.Error(), "Client.Timeout") && !strings.Contains(err.Error(), "deadline exceeded") {
		t.Errorf("a slow reply: %v", err)
	}
	slow = client("cycle-timeout", rhYahooScene{fault: wait})
	slow.batchTimeout = 200 * time.Millisecond
	if _, _, err := read(slow, need).rows("BTC", "1h", 200); !errors.Is(err, errCandleDeadline) {
		t.Errorf("a slow cycle: %v", err)
	}

	coins := []string{"AAVE", "ADA", "ALGO", "ATOM", "AVAX"}
	blocked := client("four-slow-coins", rhYahooScene{fault: func(w http.ResponseWriter, r *http.Request) bool {
		return !strings.HasSuffix(r.URL.Path, "/AVAX-USD") && wait(w, r)
	}, fixture: rhYahooBuyRows})
	blocked.budget.now = time.Now
	var needs []candleNeed
	for _, coin := range coins {
		needs = append(needs, candleNeed{Symbol: coin, Timeframe: "1h", Rows: 200})
	}
	started := time.Now()
	cycle := startCandleCycle(shutdownReadOnlyCtx, newYahooCandles(blocked, needs), needs, time.Now(), blocked.batchTimeout)
	if _, rows, err := cycle.rows("AVAX", "1h", 200); err != nil || len(rows) != 200 || time.Since(started) > 8*time.Second {
		t.Errorf("a coin beside four slow coins: %d rows, %v after %s", len(rows), err, time.Since(started))
	}
	cycle.stop(errYahooWaitEnded)
	if _, _, err := cycle.rows("AAVE", "1h", 200); !errors.Is(err, errYahooWaitEnded) {
		t.Errorf("an open read when the wait ends: %v", err)
	}

	needs = nil
	for tf, entry := range robinhoodTimeframes {
		if entry.Yahoo == yahooIntervalHour || entry.Yahoo == yahooIntervalHalf || entry.Yahoo == "15m" {
			needs = append(needs, candleNeed{Symbol: "BTC", Timeframe: tf, Rows: 60})
		}
	}
	shared := read(client("shared-series", rhYahooScene{}), needs...)
	for _, n := range needs {
		if _, rows, err := shared.rows("BTC", n.Timeframe, 60); err != nil || len(rows) != 60 {
			t.Errorf("shared %s: %d rows, %v", n.Timeframe, len(rows), err)
		}
	}
	if n := requests("shared-series"); n != 2 || len(needs) != 9 {
		t.Errorf("%d timeframes sent %d requests, want 9 timeframes over the 1h and the 15m series", len(needs), n)
	}
	read(client("monthly", rhYahooScene{}), candleNeed{Symbol: "BTC", Timeframe: "1mo", Rows: 200})
	for _, h := range server.hits {
		q, spanned := h.Query, h.Query.Get("period2") != ""
		if h.Agent != "Mozilla/5.0" || q.Get("includePrePost") != "False" || q.Get("events") != "div,splits,capitalGains" || q.Get("interval") == "" || spanned == (q.Get("range") != "") || spanned != (h.Case == "monthly") {
			t.Errorf("a request with agent %q and %v", h.Agent, q)
		}
	}
	if n := requests("redirected"); n != 0 {
		t.Errorf("the client followed a redirect %d times", n)
	}
}

func rhYahooDaemon(t *testing.T) (*bnDaemonFixture, *rhYahooServer) {
	t.Helper()
	f, server := newBNDaemonFixture(t), newRHYahooServer(t)
	server.scene("live", rhYahooScene{fixture: rhYahooBuyRows})
	f.env = append(f.env, yahooTestURLEnv+"="+server.srv.URL+"/live", "ROBINHOOD_USERNAME=", "ROBINHOOD_PASSWORD=", "ROBINHOOD_TOTP_SECRET=")
	f.buyMarket("A")
	return f, server
}

func rhYahooEntry(id, name, coin, timeframe string, extra map[string]any) map[string]any {
	sc := map[string]any{"id": id, "type": "spot", "platform": "robinhood", "script": robinhoodCheckScript, "args": []any{name, coin, timeframe, "--mode=paper"}, "capital": 1000, "max_drawdown_pct": 90}
	maps.Copy(sc, extra)
	return sc
}

func rhYahooChildren(t *testing.T, f *bnDaemonFixture) (startup, others []string) {
	t.Helper()
	blob, err := os.ReadFile(f.launches)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(blob)), "\n") {
		if strings.Contains(line, "--probe-only") || strings.Contains(line, "strategy_catalog.py") && strings.Contains(line, "--list-json") {
			startup = append(startup, line)
		} else {
			others = append(others, line)
		}
	}
	return startup, others
}

func rhYahooProcessTrace(t *testing.T) {
	regime := map[string]any{"enabled": true, "timeframe": "4h", "period": 14, "adx_threshold": 20, "transition_alerts": map[string]any{"enabled": true}}
	t.Run("paper_checks_start_no_python_child", func(t *testing.T) {
		f, server := rhYahooDaemon(t)
		if early := yahooClosedSettleMs + 5_000 - time.Now().UnixMilli()%(4*yahooHourMs); early > 0 {
			time.Sleep(time.Duration(early) * time.Millisecond)
		}
		f.writeChecks("go", regime, rhYahooEntry("rh-buy", "sma_crossover", "BTC", "1h", map[string]any{"htf_filter": true}),
			rhYahooEntry("rh-long", "hold", "ETH", "30m", bnTakeProfit(nil)), bnStrategy("bn-buy", "sma_crossover", "A/USDT", nil))
		cfg := f.seedLongs(map[string]string{"rh-long": "ETH"})
		out, code := f.once()
		startup, others := rhYahooChildren(t, f)
		if code != 0 || len(startup) == 0 || len(others) != 0 {
			t.Errorf("exit %d, %d startup probes and catalog reads, other Python children %v", code, len(startup), others)
		}
		if q := f.quantities(cfg); q["rh-buy"] <= 0 || q["rh-long"] != 0.5 || q["bn-buy"] <= 0 {
			t.Errorf("the saved books: %v", q)
		}
		for _, line := range []string{"[yahoo-candles] series=3 keys=4 failed=0 seconds=", "robinhood:crypto/BTC/4h", "robinhood:crypto/ETH/4h"} {
			if !strings.Contains(out, line) {
				t.Errorf("the log lacks %q", line)
			}
		}
		if n := server.seen(func(h rhYahooHit) bool { return h.Go }); n != 3 || len(server.hits) != n {
			t.Errorf("%d requests reached the Yahoo server, %d from Go, want 3", len(server.hits), n)
		}
		env := openEntryTestEnv(t, cfg)
		defer env.store.Close()
		var series int
		if err := env.fileFor("rh-buy").db.QueryRow(`SELECT COUNT(DISTINCT symbol) FROM regime_history_cursors WHERE platform LIKE 'robinhood%'`).Scan(&series); err != nil || series != 2 {
			t.Errorf("%d Robinhood regime history series, want 2: %v", series, err)
		}
		if t.Failed() {
			t.Logf("%s", out)
		}
		t.Logf("Python children at startup for probes and the catalog: %d, other Python children: %d", len(startup), len(others))
	})

	t.Run("a_custom_script_reader_keeps_one_python_bundle", func(t *testing.T) {
		root, dir := htfITRoot(t), t.TempDir()
		now := htfITNow()
		log := filepath.Join(dir, "yahoo.log")
		var falling [][]any
		for i := range 900 {
			px := 1000 - float64(i)
			falling = append(falling, []any{now - int64(899-i)*htfITHour, px + 1, px + 1.2, px - 0.2, px, 10.0})
		}
		blob, err := json.Marshal(map[string]any{"yahoo": map[string]any{"BTC-USD|1h": falling}, "yahoo_log": log})
		if err != nil {
			t.Fatal(err)
		}
		fixture := filepath.Join(dir, "fixture.json")
		if err := os.WriteFile(fixture, blob, 0o600); err != nil {
			t.Fatal(err)
		}
		t.Chdir(root)
		htfITUseFixture(t, root, fixture)
		t.Setenv("ROBINHOOD_USERNAME", "")
		server := newRHYahooServer(t)
		previousVenue, previousStore := yahooVenue, globalRegimeStore
		yahooVenue, globalRegimeStore = newYahooClient(server.scene("mixed", rhYahooScene{fixture: rhYahooBuyRows})), &RegimeStore{}
		t.Cleanup(func() { yahooVenue, globalRegimeStore = previousVenue, previousStore })
		paper := rhYahooStrategy("rsi", "BTC", "1h")
		custom := rhYahooStrategy("rsi", "BTC", "1h", func(sc *StrategyConfig) { sc.ID, sc.Script = "rh-custom", "shared_scripts/custom_robinhood_check.py" })
		cfg := &Config{Strategies: []StrategyConfig{custom, paper}, Regime: &RegimeConfig{Enabled: true, Timeframe: "4h", Period: 14, ADXThreshold: 20}}
		for _, tc := range []struct {
			due   []StrategyConfig
			reads int
			label string
		}{{cfg.Strategies, 1, "trending_down"}, {[]StrategyConfig{paper}, 1, "trending_up"}} {
			feed := &marketFeedContext{}
			feed.startYahooCandles(tc.due, cfg)
			startRegimeStorePopulation(globalRegimeStore, tc.due, cfg.Regime, nil, feed)()
			if feed.tail.regimesReady != nil {
				<-feed.tail.regimesReady
			}
			result, _, err := runRobinhoodEngineCheck(paper, PositionCtx{}, cfg.Regime, ATRMethodSimple, feed)
			feed.finishSpotCandles()
			raw, _ := os.ReadFile(log)
			if n := strings.Count(string(raw), "\n"); n != tc.reads {
				t.Errorf("%d due: Python read Yahoo %d times, want %d", len(tc.due), n, tc.reads)
			}
			if err != nil || !strings.Contains(string(result.raw.Regimes["regime"]), `"regime":"`+tc.label+`"`) {
				t.Errorf("%d due: the paper check used %s, want %s: %v", len(tc.due), result.raw.Regimes, tc.label, err)
			}
		}
	})
}

func rhYahooSlowReadHoldsOnlyItsReaders(t *testing.T) {
	t.Run("a_stop_update_and_the_other_strategies_come_first", func(t *testing.T) {
		f, server := rhYahooDaemon(t)
		stopSent := make(chan struct{})
		server.scene("live", rhYahooScene{fixture: rhYahooBuyRows, fault: func(http.ResponseWriter, *http.Request) bool {
			select {
			case <-stopSent:
			case <-time.After(yahooBatchTimeout):
			}
			return false
		}})
		v, cfg := f.liveStop(stopSent, map[string]any{"enabled": true, "timeframe": "1h", "period": 14, "adx_threshold": 20},
			[]map[string]any{rhYahooEntry("rh-btc", "sma_crossover", "BTC", "1h", nil), rhYahooEntry("rh-eth", "sma_crossover", "ETH", "4h", nil)}, bnStrategy("bn-buy", "sma_crossover", "A/USDT", nil))
		out, code := f.once()
		select {
		case <-stopSent:
		default:
			t.Errorf("no stop update reached the venue, sent %v", v.sentTypes())
		}
		if q := f.quantities(cfg); code != 0 || !strings.Contains(out, "[yahoo-candles] series=2 keys=3 failed=0") || q["bn-buy"] <= 0 || q["rh-btc"] <= 0 {
			t.Errorf("exit %d, books %v: the stop update did not come before the Yahoo reply, or a check did not use its reply", code, q)
		}
		env := openEntryTestEnv(t, cfg)
		defer env.store.Close()
		if p := env.strat("hl-live").Positions["ETH"]; p == nil || p.StopLossTriggerPx != 1940 || !slices.Contains(v.restingStops(), p.StopLossOID) {
			t.Errorf("the book holds %+v, the venue rests %v", p, v.restingStops())
		}
		if t.Failed() {
			t.Logf("%s", out)
		}
	})

	t.Run("the_next_cycle_starts_on_time", func(t *testing.T) {
		f, server := rhYahooDaemon(t)
		release := make(chan struct{})
		t.Cleanup(func() { close(release) })
		server.scene("live", rhYahooScene{fixture: rhYahooBuyRows, fault: func(_ http.ResponseWriter, r *http.Request) bool {
			if strings.HasSuffix(r.URL.Path, "/BTC-USD") {
				<-release
			}
			return false
		}})
		f.writeChecks("go", map[string]any{"enabled": true, "timeframe": "1h", "period": 14, "adx_threshold": 20}, rhYahooEntry("rh-slow", "hold", "BTC", "1h", bnTakeProfit(nil)), rhYahooEntry("rh-fast", "sma_crossover", "ETH", "1h", nil), bnStrategy("bn-hold", "hold", "A/USDT", nil))
		f.peerPartition("rh-fast")
		cfg := f.seedLongs(map[string]string{"rh-slow": "BTC"})
		d := f.start()
		d.waitLog("five cycles", 120*time.Second, func(out string) bool { return strings.Count(out, "=== Cycle ") >= 5 })
		out := d.output()
		var starts []time.Time
		for _, line := range strings.Split(out, "\n") {
			if _, rest, ok := strings.Cut(line, " starting at "); ok && strings.HasPrefix(line, "=== Cycle ") {
				at, err := time.Parse("2006-01-02 15:04:05 UTC", rest[:23])
				if err != nil {
					t.Fatal(err)
				}
				starts = append(starts, at)
			}
		}
		for i := 1; i < len(starts); i++ {
			if gap := starts[i].Sub(starts[i-1]); gap > 8*time.Second {
				t.Errorf("cycle %d started %s after the one before it, at an interval of 5s", i+1, gap)
			}
		}
		if !strings.Contains(out, "strategy engine: "+errYahooWaitEnded.Error()) {
			t.Errorf("the slow check does not name the ended wait")
		}
		d.stop()
		if q := f.quantities(cfg); q["rh-slow"] != 1 || q["rh-fast"] <= 0 {
			t.Errorf("the saved books: %v", q)
		}
		if t.Failed() {
			t.Logf("%s", out)
		}
	})
}

func rhYahooSelectionAndReporting(t *testing.T) {
	f, server := rhYahooDaemon(t)
	clean := slices.Clone(f.env)
	f.env = append(f.env, "ROBINHOOD_USERNAME=fixture", "ROBINHOOD_PASSWORD=fixture", "ROBINHOOD_TOTP_SECRET=fixture")
	args := func(words ...any) map[string]any { return map[string]any{"args": words, "allow_no_edge": true} }
	const setting = "Robinhood has no engine setting"
	for _, tc := range []struct {
		name, root     string
		extra          map[string]any
		engine, reason string
		refused        string
	}{
		{"no value", "", nil, "go", "", ""},
		{"no mode", "", args("rsi", "BTC", "1h"), "go", "", ""},
		{"own python", "", map[string]any{"strategy_engine": "python"}, "go", "", ""},
		{"root python", "python", nil, "go", "", ""},
		{"root go", "go", nil, "go", "", ""},
		{"live", "", args("rsi", "BTC", "1h", "--mode=live"), "go", "", ""},
		{"options", "", map[string]any{"type": "options", "script": optionsCheckScript, "args": []any{"vol_mean_reversion", "SPY", "--platform=robinhood", "--mode=paper"}}, "go", "", ""},
		{"options with a custom script", "", map[string]any{"type": "options", "script": "shared_scripts/check_price.py", "args": []any{"wheel", "SPY", "--platform=robinhood", "--mode=paper"}}, "python", `script "shared_scripts/check_price.py" is not the built-in check`, ""},
		{"options with another argument", "", map[string]any{"type": "options", "script": optionsCheckScript, "args": []any{"wheel", "SPY", "--platform=robinhood", "--mode=paper", "--verbose"}}, "python", `argument "--verbose" is not supported`, ""},
		{"options with no platform", "", map[string]any{"type": "options", "script": optionsCheckScript, "args": []any{"wheel", "SPY", "--mode=paper"}}, "python", "args must carry --platform=robinhood", ""},
		{"custom script", "", map[string]any{"script": "shared_scripts/check_price.py"}, "python", `script "shared_scripts/check_price.py" is not the built-in check`, ""},
		{"fourth word", "", args("rsi", "BTC", "1h", "ETH", "--mode=paper"), "python", "args must be a strategy, a coin, a timeframe and an optional --mode", ""},
		{"other flag", "", args("rsi", "BTC", "1h", "--mode=paper", "--ohlcv-limit=300"), "python", "args must be a strategy, a coin, a timeframe and an optional --mode", ""},
		{"own go", "", map[string]any{"strategy_engine": "go"}, "", "", setting},
		{"own shadow", "", map[string]any{"strategy_engine": "shadow"}, "", "", setting},
		{"own rust", "", map[string]any{"strategy_engine": "rust"}, "", "", `must be`},
		{"root shadow", "shadow", nil, "", "", "shadow"},
	} {
		f.writeChecks("go", nil, rhYahooEntry("rh-one", "rsi", "BTC", "1h", tc.extra))
		blob, err := os.ReadFile(f.cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		if tc.root != "" {
			blob = []byte(strings.Replace(string(blob), "{", `{"strategy_engine":"`+tc.root+`",`, 1))
			if err := os.WriteFile(f.cfgPath, blob, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		text, code := f.command("inspect", "--config", f.cfgPath, "rh-one")
		if tc.refused != "" {
			if code == 0 || !strings.Contains(text, tc.refused) {
				t.Errorf("%s: exit %d, want the refusal %q\n%s", tc.name, code, tc.refused, text)
			}
			continue
		}
		doc, _ := f.command("inspect", "--config", f.cfgPath, "--json", "rh-one")
		list, _ := f.command("strategy-eval", "--engines", f.cfgPath)
		doc, list = strings.ReplaceAll(doc, " ", ""), strings.ReplaceAll(list, " ", "")
		if code != 0 || !strings.Contains(doc, `"strategy_engine_effective":"`+tc.engine+`"`) || !strings.Contains(list, `"rh-one":"`+tc.engine+`"`) || !strings.Contains(text, robinhoodNoEngineSetting) || !strings.Contains(text, tc.reason) {
			t.Errorf("%s: exit %d, want %s with %q\n%s\n%s\n%s", tc.name, code, tc.engine, tc.reason, text, doc, list)
		}
	}
	f.env = clean
	f.writeChecks("go", nil, rhYahooEntry("rh-one", "rsi", "BTC", "1h", map[string]any{"strategy_engine": "python"}), bnStrategy("bn-one", "hold", "A/USDT", nil))
	out, code := f.once()
	if code != 0 || strings.Count(out, `[strategy-engine] WARN: rh-one: strategy_engine "python" has no effect`) != 1 || !strings.Contains(out, "[yahoo-candles] series=1 keys=1 failed=0") {
		t.Errorf("exit %d, own python at startup\n%s", code, out)
	}
	if n := server.seen(func(h rhYahooHit) bool { return h.Go }); n != 1 {
		t.Errorf("%d Yahoo requests, want the one of the last config", n)
	}
}
