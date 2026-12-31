//go:build pyintegration

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

type poStatus struct {
	Prices     map[string]float64 `json:"prices"`
	Marks      []markStatusView   `json:"marks"`
	Incomplete map[string]string  `json:"valuation_incomplete_by_scope"`
	Strategies map[string]struct {
		Value      float64 `json:"portfolio_value"`
		Incomplete string  `json:"valuation_incomplete"`
	} `json:"strategies"`
}

func poGetStatus(t *testing.T, port int) poStatus {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/status", port), nil)
	req.Header.Set("Authorization", "Bearer fixture-status-token")
	resp, err := (&http.Client{Timeout: 60 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body poStatus
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	return body
}

func poFixture(t *testing.T) (*bnDaemonFixture, *rhYahooServer, *hlReadsVenue) {
	t.Helper()
	f, yahoo := rhYahooDaemon(t)
	hl := newHLReadsVenue(t)
	hl.set(func() {
		hl.fault = func(r hlReadsRequest, _ int, w http.ResponseWriter) bool {
			if r.Type != "candleSnapshot" {
				return false
			}
			rows := []any{}
			step := time.Hour.Milliseconds()
			last := time.Now().UnixMilli() / step * step
			for open := last - 220*step; open <= last; open += step {
				rows = append(rows, map[string]any{"t": open, "T": open + step - 1, "s": r.Coin, "i": "1h", "o": "2000", "h": "2002", "l": "1998", "c": "2000", "v": "5", "n": 3})
			}
			_ = json.NewEncoder(w).Encode(rows)
			return true
		}
	})
	f.env = append(f.env, manualRegimeTestHLInfoEnv+"="+hl.srv.URL, "HYPERLIQUID_TESTNET=")
	return f, yahoo, hl
}

func (f *bnDaemonFixture) editConfig(change func(doc map[string]any)) {
	f.t.Helper()
	blob, err := os.ReadFile(f.cfgPath)
	if err != nil {
		f.t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(blob, &doc); err != nil {
		f.t.Fatal(err)
	}
	change(doc)
	if blob, err = json.Marshal(doc); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(f.cfgPath, blob, 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *bnDaemonFixture) peerPartition(ids ...string) {
	f.t.Helper()
	f.editConfig(func(doc map[string]any) {
		doc["paper_sources"] = []any{map[string]any{"id": "peer", "db_file": filepath.Join(f.dir, "peer.db")}}
		for _, raw := range doc["strategies"].([]any) {
			if sc := raw.(map[string]any); slices.Contains(ids, sc["id"].(string)) {
				sc["paper_source"] = "peer"
			}
		}
	})
}

func poPerps(id, coin string) map[string]any {
	return map[string]any{"id": id, "type": "perps", "platform": "hyperliquid", "script": hyperliquidCheckScript, "args": []any{"hold", coin, "1h", "--mode=paper"},
		"capital": 1000, "leverage": 2, "max_drawdown_pct": 90, "allow_no_edge": true}
}

func (f *bnDaemonFixture) sellHyperliquid(h *hlReadsVenue) {
	f.t.Helper()
	f.env = append(f.env, "PYTHONPATH="+hlReadsPythonDir(f.t), "HL_READS_TEST_URL="+h.srv.URL, "HL_READS_TEST_LOG="+f.launches)
	h.set(func() {
		h.fault = func(r hlReadsRequest, _ int, w http.ResponseWriter) bool {
			if r.Type != "candleSnapshot" {
				return false
			}
			rows := []any{}
			step := time.Hour.Milliseconds()
			last := time.Now().UnixMilli() / step * step
			for open := last - 220*step; open <= last; open += step {
				closes := "2000"
				switch (last - open) / step {
				case 1:
					closes = "2010"
				case 0:
					closes = "1960"
				}
				rows = append(rows, map[string]any{"t": open, "T": open + step - 1, "s": r.Coin, "i": "1h", "o": "2000", "h": "2012", "l": "1955", "c": closes, "v": "5", "n": 3})
			}
			_ = json.NewEncoder(w).Encode(rows)
			return true
		}
	})
}

func poReversal(id, coin string) map[string]any {
	sc := poPerps(id, coin)
	sc["args"], sc["direction"] = []any{"sma_crossover", coin, "1h", "--mode=paper"}, "both"
	return sc
}

func (f *bnDaemonFixture) wantOneClose(cfg *Config, id, reopened string) {
	f.t.Helper()
	env := openEntryTestEnv(f.t, cfg)
	defer env.store.Close()
	s := env.strat(id)
	closes := 0
	for _, trade := range s.TradeHistory {
		if trade.IsClose && trade.PositionID == "seed-"+id && trade.Quantity == 1 {
			closes++
		}
	}
	side, trades := "", 2
	for _, pos := range s.Positions {
		side = pos.Side
	}
	if reopened != "" {
		trades++
	}
	if side != reopened || closes != 1 || len(s.TradeHistory) != trades {
		f.t.Errorf("%s: open side %q, %d closes of the long, %d trades, want the side %q, one close and %d trades", id, side, closes, len(s.TradeHistory), reopened, trades)
	}
}

func (f *bnDaemonFixture) binanceUSReads() []string {
	f.v.mu.Lock()
	defer f.v.mu.Unlock()
	var out []string
	for _, r := range f.v.requests {
		out = append(out, r.Path+"?"+r.Query)
	}
	return out
}

func poWheel(t *testing.T, change func(s *StrategyState), adjust func(series *rsSeries)) (*bnDaemonFixture, *Config) {
	t.Helper()
	f, _, hl := poFixture(t)
	f.sellHyperliquid(hl)
	stocks, now := newRSVenue(t), time.Now().UTC()
	series := rsDaily(t, now, rsWalk(11, 90, 450)...)
	if adjust != nil {
		adjust(series)
	}
	stocks.scene("live", &rsScene{now: now, series: map[yahooSeries]*rsSeries{{"SPY", "1d"}: series}})
	f.env = append(f.env, yahooTestURLEnv+"="+stocks.srv.URL+"/live", "ROBINHOOD_USERNAME=", "ROBINHOOD_PASSWORD=", "ROBINHOOD_TOTP_SECRET=")
	f.writeChecks("go", nil, map[string]any{"id": "rh-wheel", "type": "options", "platform": "robinhood", "script": optionsCheckScript, "args": []any{"wheel", "SPY", "--platform=robinhood", "--mode=paper"},
		"capital": 100000, "max_drawdown_pct": 90, "circuit_breaker": true}, poReversal("hl-peer", "BTC"))
	f.editConfig(func(doc map[string]any) { doc["portfolio_risk"] = map[string]any{"max_drawdown_pct": 60} })
	cfg, err := LoadConfig(f.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	env := openEntryTestEnv(t, cfg)
	defer env.store.Close()
	env.state.partitionRisk(defaultPaperPartition).PeakValue = 200000
	s := env.strat("rh-wheel")
	s.Cash = 56000
	s.Positions["SPY"] = &Position{Symbol: "SPY", TradePositionID: "assigned", Quantity: 100, InitialQuantity: 100, AvgCost: 440, Side: "long", OwnerStrategyID: s.ID, OpenedAt: now.AddDate(0, 0, -21).Truncate(time.Second)}
	if change != nil {
		change(s)
	}
	env.saveAll()
	return f, cfg
}

func poQuietShare(t *testing.T, clock, quoted time.Duration, sessionsBack int, reported bool) (*bnDaemonFixture, *Config) {
	t.Helper()
	sessions, err := robinhoodOptionSessions()
	if err != nil {
		t.Fatal(err)
	}
	days := rsSessionsUntil(t, time.Now(), 2)
	at := func(day time.Time, clock time.Duration) time.Time {
		return time.Date(day.Year(), day.Month(), day.Day(), 0, int(clock.Minutes()), 0, 0, sessions.zone)
	}
	f, cfg := poWheel(t, nil, func(series *rsSeries) {
		series.quoted = at(days[1-sessionsBack], quoted)
		if !reported {
			series.current = &yahooSpan{}
		}
	})
	f.env = append(f.env, stockQuoteTestClockEnv+"="+at(days[1], clock).Format(time.RFC3339))
	return f, cfg
}

func pvCaseVenueOwnedPrices(t *testing.T) {
	t.Parallel()
	for name, fixture := range map[string]func(t *testing.T) (*bnDaemonFixture, *Config){
		"assigned_shares": func(t *testing.T) (*bnDaemonFixture, *Config) { return poWheel(t, nil, nil) },
		"shares_last_traded_at_1020_at_1030": func(t *testing.T) (*bnDaemonFixture, *Config) {
			return poQuietShare(t, 630*time.Minute, 620*time.Minute, 0, true)
		},
		"shares_halted_until_the_close": func(t *testing.T) (*bnDaemonFixture, *Config) {
			return poQuietShare(t, 1050*time.Minute, 620*time.Minute, 0, true)
		},
	} {
		t.Run(name+"_keep_the_guards_and_the_entries_on", func(t *testing.T) {
			t.Parallel()
			f, cfg := fixture(t)
			out, code := f.once()
			env := openEntryTestEnv(t, cfg)
			defer env.store.Close()
			prs, wheel, peer := env.state.partitionRisk(defaultPaperPartition), env.strat("rh-wheel"), env.strat("hl-peer")
			if want := (200000.0 - 102000) / 200000 * 100; code != 0 || math.Abs(prs.CurrentDrawdownPct-want) > 1e-6 || prs.KillSwitchActive || prs.PeakValue != 200000 {
				t.Errorf("exit %d, drawdown %v, want %v from the SPY price 450: %+v", code, prs.CurrentDrawdownPct, want, prs)
			}
			calls := 0
			for _, leg := range wheel.OptionPositions {
				if leg.OptionType == "call" && leg.Action == "sell" && leg.Underlying == "SPY" {
					calls++
				}
			}
			if calls != 1 || len(wheel.OptionPositions) != 1 || wheel.Positions["SPY"] == nil || len(peer.Positions) != 1 || strings.Contains(out, "Price hold: ") {
				t.Errorf("%d covered calls in %d legs, %d peer positions, or a hold", calls, len(wheel.OptionPositions), len(peer.Positions))
			}
			t.Logf("drawdown %.2f%%, covered calls %d, peer positions %d", prs.CurrentDrawdownPct, calls, len(peer.Positions))
			if t.Failed() {
				t.Logf("%s", out)
			}
		})
	}

	t.Run("a_loss_streak_closes_assigned_shares_at_the_current_price", func(t *testing.T) {
		t.Parallel()
		f, cfg := poWheel(t, func(s *StrategyState) { s.RiskState.ConsecutiveLosses = 5 }, nil)
		out, code := f.once()
		env := openEntryTestEnv(t, cfg)
		defer env.store.Close()
		s := env.strat("rh-wheel")
		if code != 0 || len(s.Positions) != 0 || s.Cash != 101000 || hasUnpricedBook(s) || !s.RiskState.CircuitBreaker {
			t.Errorf("exit %d, positions %v, cash %v, want 101000 from 100 shares at 450, unpriced book %v, breaker %v", code, s.Positions, s.Cash, hasUnpricedBook(s), s.RiskState.CircuitBreaker)
		}
		t.Logf("cash %.0f, positions %d, unpriced book %v", s.Cash, len(s.Positions), hasUnpricedBook(s))
		if t.Failed() {
			t.Logf("%s", out)
		}
	})

	for name, bad := range map[string]struct {
		fixture func(t *testing.T) (*bnDaemonFixture, *Config)
		why     string
	}{
		"split": {func(t *testing.T) (*bnDaemonFixture, *Config) {
			return poWheel(t, nil, func(series *rsSeries) {
				series.events = append(series.events, rsEvent{series.rows[len(series.rows)-3].at, 10})
			})
		}, "SPY split 10 on "},
		"stale": {func(t *testing.T) (*bnDaemonFixture, *Config) {
			return poWheel(t, nil, func(series *rsSeries) { series.quoted = time.Unix(series.rows[len(series.rows)-4].at, 0) })
		}, "the quote is stale"},
		"no_trade_since_the_open": {func(t *testing.T) (*bnDaemonFixture, *Config) {
			return poQuietShare(t, 630*time.Minute, 960*time.Minute, 1, true)
		}, "before the session that opened at"},
		"session_not_reported": {func(t *testing.T) (*bnDaemonFixture, *Config) {
			return poQuietShare(t, 630*time.Minute, 620*time.Minute, 0, false)
		}, "does not report the current regular session"},
	} {
		t.Run("assigned_shares_with_no_sound_price_hold_entries_"+name, func(t *testing.T) {
			t.Parallel()
			f, cfg := bad.fixture(t)
			out, code := f.once()
			env := openEntryTestEnv(t, cfg)
			defer env.store.Close()
			if prs := env.state.partitionRisk(defaultPaperPartition); code != 0 || prs.CurrentDrawdownPct != 0 || prs.KillSwitchActive || len(env.strat("hl-peer").Positions) != 0 || !strings.Contains(out, bad.why) || !strings.Contains(out, "Price hold: ") {
				t.Errorf("exit %d, a price that is not sound was used, or its gap has no reason: %+v\n%s", code, prs, out)
			}
		})
	}

	t.Run("legacy_underlying_longs_of_cash_platforms_have_a_price", func(t *testing.T) {
		t.Parallel()
		f, _, _ := poFixture(t)
		deribit := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/public/get_index_price" || r.URL.Query().Get("index_name") != "btc_usd" {
				t.Errorf("Deribit received %s", r.URL)
			}
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","result":{"index_price":61000,"estimated_delivery_price":61000}}`)
		}))
		t.Cleanup(deribit.Close)
		okx := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, `{"code":"0","msg":"","data":[{"instId":"BTC-USDT","last":"62000","ts":"%d"}]}`, time.Now().UnixMilli())
		}))
		t.Cleanup(okx.Close)
		f.v.market("BTC", "USDT", "TRADING", `"63000"`)
		site := t.TempDir()
		blocked := bnPythonSite + `
def _offline(self, method, url, *args, **kwargs):
    if not url.startswith((_target, "https://api.binance.us")):
        raise requests.exceptions.ConnectionError("offline fixture")
    return _request(self, method, url, *args, **kwargs)
requests.Session.request = _offline
`
		if err := os.WriteFile(filepath.Join(site, "sitecustomize.py"), []byte(blocked), 0o600); err != nil {
			t.Fatal(err)
		}
		f.env = append(f.env, "PYTHONPATH="+site, deribitTestURLEnv+"="+deribit.URL, okxTestURLEnv+"="+okx.URL)
		var strategies []map[string]any
		held := map[string]string{}
		for _, platform := range []string{"deribit", "okx", "ibkr"} {
			sc := ibStrategy(platform+"-wheel", "wheel", "BTC", map[string]any{"platform": platform, "args": []any{"wheel", "BTC", "--platform=" + platform, "--mode=paper"}})
			if platform != "ibkr" {
				delete(sc, "strategy_engine")
			}
			strategies = append(strategies, sc)
			held[platform+"-wheel"] = "BTC"
		}
		f.writeChecks("go", nil, strategies...)
		f.editConfig(func(doc map[string]any) { doc["portfolio_risk"] = map[string]any{"max_drawdown_pct": 90} })
		cfg := f.seedLongs(held)
		out, code := f.once()
		if code != 0 || strings.Contains(out, "has no current mark") || strings.Contains(out, "Price hold: ") {
			t.Errorf("exit %d, or a gap in the first cycle", code)
		}
		d := f.start()
		d.waitLog("one cycle", 120*time.Second, func(out string) bool { return strings.Count(out, "=== Cycle ") >= 2 })
		s := poGetStatus(t, d.port)
		d.stop()
		for id, want := range map[string]float64{"deribit-wheel": 61900, "okx-wheel": 62900, "ibkr-wheel": 63900} {
			if got := s.Strategies[id]; math.Abs(got.Value-want) > 1e-6 || got.Incomplete != "" {
				t.Errorf("%s: value %v gap %q, want %v", id, got.Value, got.Incomplete, want)
			}
			t.Logf("%s: value %.0f", id, s.Strategies[id].Value)
		}
		if q := f.quantities(cfg); len(s.Incomplete) != 0 || q["deribit-wheel"] != 1 {
			t.Errorf("gaps %v, books %v", s.Incomplete, q)
		}
		if t.Failed() {
			t.Logf("%s\n%s", out, d.output())
		}
	})

	t.Run("robinhood_alone_trades_without_binance_us", func(t *testing.T) {
		t.Parallel()
		f, _, _ := poFixture(t)
		f.writeChecks("go", nil, rhYahooEntry("rh-buy", "sma_crossover", "BTC", "1h", nil), rhYahooEntry("rh-held", "hold", "ETH", "1h", bnTakeProfit(nil)))
		cfg := f.seedLongs(map[string]string{"rh-held": "ETH"})
		out, code := f.once()
		if q := f.quantities(cfg); code != 0 || q["rh-buy"] <= 0 || q["rh-held"] != 0.5 {
			t.Errorf("exit %d, books %v: a Robinhood entry or a take-profit close did not run", code, q)
		}
		if reads := f.binanceUSReads(); len(reads) != 0 || strings.Contains(out, bnSkipLine) {
			t.Errorf("Binance US received %v, skip line %v", reads, strings.Contains(out, bnSkipLine))
		}
		if t.Failed() {
			t.Logf("%s", out)
		}
	})

	for _, reversed := range []bool{false, true} {
		t.Run(fmt.Sprintf("each_strategy_uses_its_own_btc_price_reversed_%v", reversed), func(t *testing.T) {
			t.Parallel()
			f, _, _ := poFixture(t)
			f.v.market("BTC", "USDT", "TRADING", `"150"`)
			f.v.market("BTC", "USD", "TRADING", `"170"`)
			strategies := []map[string]any{rhYahooEntry("rh-btc", "hold", "BTC", "1h", nil), poPerps("hl-btc", "BTC"),
				bnStrategy("bn-usdt", "hold", "BTC/USDT", nil), bnStrategy("bn-usd", "hold", "BTC/USD", nil)}
			if reversed {
				slices.Reverse(strategies)
			}
			f.writeChecks("go", nil, strategies...)
			f.seedLongs(map[string]string{"rh-btc": "BTC", "hl-btc": "BTC", "bn-usdt": "BTC/USDT", "bn-usd": "BTC/USD"})
			d := f.start()
			d.waitLog("one cycle", 120*time.Second, func(out string) bool { return strings.Count(out, "=== Cycle ") >= 2 })
			s := poGetStatus(t, d.port)
			for id, want := range map[string]float64{"rh-btc": 1020, "hl-btc": 2800, "bn-usdt": 1050, "bn-usd": 1070} {
				if got := s.Strategies[id]; math.Abs(got.Value-want) > 1e-6 || got.Incomplete != "" {
					t.Errorf("%s: value %v gap %q, want %v", id, got.Value, got.Incomplete, want)
				}
			}
			if _, shared := s.Prices["BTC"]; shared || s.Prices["BTC/USDT"] != 150 || s.Prices["BTC/USD"] != 170 {
				t.Errorf("the legacy prices: %v", s.Prices)
			}
			seen := map[string]float64{}
			for _, m := range s.Marks {
				if m.Price != nil {
					seen[m.Venue+"/"+m.Market+"/"+m.Instrument+"/"+m.Quote] = *m.Price
				}
			}
			if len(seen) != 4 || len(s.Incomplete) != 0 {
				t.Errorf("the marks: %v, gaps %v", seen, s.Incomplete)
			}
			d.stop()
			if reads := strings.Join(f.binanceUSReads(), "\n"); strings.Contains(reads, "symbol=BTC\n") || strings.Contains(reads, "symbol=BTC&") {
				t.Errorf("a bare coin reached Binance US:\n%s", reads)
			}
			if t.Failed() {
				t.Logf("%s", d.output())
			}
		})
	}

	t.Run("a_missing_price_holds_only_its_partition", func(t *testing.T) {
		t.Parallel()
		f, yahoo, _ := poFixture(t)
		yahoo.scene("live", rhYahooScene{fixture: rhYahooBuyRows, fault: func(w http.ResponseWriter, r *http.Request) bool {
			if !strings.HasSuffix(r.URL.Path, "/ETH-USD") {
				return false
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			return true
		}})
		f.writeChecks("go", nil, rhYahooEntry("rh-held", "hold", "ETH", "1h", nil), rhYahooEntry("rh-buy", "sma_crossover", "BTC", "1h", nil),
			bnStrategy("bn-same", "sma_crossover", "A/USDT", nil), bnStrategy("bn-peer", "sma_crossover", "A/USDT", nil), rhYahooEntry("rh-peer", "sma_crossover", "BTC", "1h", nil))
		f.peerPartition("bn-peer", "rh-peer")
		f.editConfig(func(doc map[string]any) { doc["portfolio_risk"] = map[string]any{"max_drawdown_pct": 1} })
		cfg := f.seedLongs(map[string]string{"rh-held": "ETH"})
		env := openEntryTestEnv(t, cfg)
		env.state.partitionRisk(defaultPaperPartition).PeakValue = 1e6
		env.saveAll()
		env.store.Close()
		out, code := f.once()
		if q := f.quantities(cfg); code != 0 || q["rh-held"] != 1 || q["rh-buy"] != 0 || q["bn-same"] != 0 || q["bn-peer"] <= 0 || q["rh-peer"] <= 0 {
			t.Errorf("exit %d, books %v", code, q)
		}
		if n := strings.Count(out, "Price hold: "); n != 2 || !strings.Contains(out, "rh-held ETH has no current mark") {
			t.Errorf("%d held entries, or no line that names the missing price", n)
		}
		env = openEntryTestEnv(t, cfg)
		if prs := env.state.partitionRisk(defaultPaperPartition); prs.PeakValue != 1e6 || prs.KillSwitchActive || prs.CurrentDrawdownPct != 0 {
			t.Errorf("an incomplete value changed the risk row: %+v", prs)
		}
		env.store.Close()

		yahoo.scene("live", rhYahooScene{fixture: rhYahooBuyRows})
		again, code := f.once()
		env = openEntryTestEnv(t, cfg)
		defer env.store.Close()
		if prs := env.state.partitionRisk(defaultPaperPartition); code != 0 || !prs.KillSwitchActive && !strings.Contains(again, "kill switch") {
			t.Errorf("exit %d: the complete reading did not reach the guard: %+v", code, prs)
		}
		if s := env.strat("rh-held"); len(s.Positions) != 0 || math.Abs(s.Cash-1020) > 1 {
			t.Errorf("the kill switch did not close at the current price: cash %v positions %v", s.Cash, s.Positions)
		}
		if t.Failed() {
			t.Logf("%s\n%s", out, again)
		}
	})

	t.Run("a_missing_peer_price_keeps_the_close_of_a_reversal", func(t *testing.T) {
		t.Parallel()
		f, yahoo, hl := poFixture(t)
		f.sellHyperliquid(hl)
		yahoo.scene("live", rhYahooScene{fixture: rhYahooBuyRows, fault: func(w http.ResponseWriter, _ *http.Request) bool {
			w.WriteHeader(http.StatusServiceUnavailable)
			return true
		}})
		f.writeChecks("go", nil, rhYahooEntry("rh-held", "hold", "ETH", "1h", nil), poReversal("hl-flip", "BTC"))
		f.editConfig(func(doc map[string]any) { doc["portfolio_risk"] = map[string]any{"max_drawdown_pct": 25} })
		cfg := f.seedLongs(map[string]string{"rh-held": "ETH", "hl-flip": "BTC"})
		out, code := f.once()
		if q := f.quantities(cfg); code != 0 || q["rh-held"] != 1 || !strings.Contains(out, "Price hold: the SELL reversal only closes") {
			t.Errorf("exit %d, books %v, or no line for the reversal", code, q)
		}
		f.wantOneClose(cfg, "hl-flip", "")
		if t.Failed() {
			t.Logf("%s", out)
		}
	})

	t.Run("a_notional_cap_keeps_the_close_of_a_reversal", func(t *testing.T) {
		t.Parallel()
		f, _, hl := poFixture(t)
		f.sellHyperliquid(hl)
		f.writeChecks("go", nil, poReversal("hl-flip", "BTC"))
		f.editConfig(func(doc map[string]any) {
			doc["portfolio_risk"] = map[string]any{"max_drawdown_pct": 25, "max_notional_usd": 100}
		})
		cfg := f.seedLongs(map[string]string{"hl-flip": "BTC"})
		out, code := f.once()
		if code != 0 || !strings.Contains(out, "Notional cap: the SELL reversal only closes") {
			t.Errorf("exit %d, or no notional cap line for the reversal", code)
		}
		f.wantOneClose(cfg, "hl-flip", "")
		if t.Failed() {
			t.Logf("%s", out)
		}
	})

	t.Run("a_reversal_that_waits_for_a_slow_venue_closes_one_time", func(t *testing.T) {
		t.Parallel()
		f, yahoo, hl := poFixture(t)
		f.sellHyperliquid(hl)
		yahoo.scene("live", rhYahooScene{fixture: rhYahooBuyRows, fault: func(http.ResponseWriter, *http.Request) bool {
			time.Sleep(8 * time.Second)
			return false
		}})
		f.writeChecks("go", nil, rhYahooEntry("rh-held", "hold", "ETH", "1h", nil), poReversal("hl-flip", "BTC"), bnStrategy("bn-buy", "sma_crossover", "A/USDT", nil))
		cfg := f.seedLongs(map[string]string{"rh-held": "ETH", "hl-flip": "BTC"})
		out, code := f.once()
		closed, decided := strings.Index(out, "Price hold: the SELL reversal only closes"), strings.Index(out, "the portfolio risk decision is made")
		if q := f.quantities(cfg); code != 0 || q["rh-held"] != 1 || q["bn-buy"] <= 0 || closed < 0 || decided < closed {
			t.Errorf("exit %d, books %v, reversal at %d, second pass at %d", code, q, closed, decided)
		}
		f.wantOneClose(cfg, "hl-flip", "short")
		if t.Failed() {
			t.Logf("%s", out)
		}
	})

	t.Run("a_slow_venue_holds_no_other_partition", func(t *testing.T) {
		t.Parallel()
		f, yahoo, _ := poFixture(t)
		f.writeChecks("go", nil, rhYahooEntry("rh-held", "hold", "ETH", "1h", nil), rhYahooEntry("rh-buy", "sma_crossover", "BTC", "1h", nil),
			bnStrategy("bn-same", "sma_crossover", "A/USDT", nil), bnStrategy("bn-peer", "sma_crossover", "A/USDT", nil))
		f.peerPartition("bn-peer")
		cfg := f.seedLongs(map[string]string{"rh-held": "ETH"})
		release := make(chan struct{})
		yahoo.scene("live", rhYahooScene{fixture: rhYahooBuyRows, fault: func(http.ResponseWriter, *http.Request) bool {
			<-release
			return false
		}})
		d := f.start()
		d.waitLog("the peer entry", 60*time.Second, func(out string) bool {
			return strings.Contains(out, "[bn-peer]") && strings.Contains(out, "BUY A/USDT")
		})
		early := d.output()
		close(release)
		d.waitLog("the held entries", 60*time.Second, func(out string) bool { return strings.Count(out, "=== Cycle ") >= 2 })
		d.stop()
		if strings.Contains(early, "BUY BTC") {
			t.Errorf("the Robinhood entry ran before its price")
		}
		env := openEntryTestEnv(t, cfg)
		defer env.store.Close()
		for _, id := range []string{"rh-buy", "bn-same", "bn-peer"} {
			if s := env.strat(id); len(s.Positions) != 1 || len(s.TradeHistory) != 1 {
				t.Errorf("%s: %d positions, %d trades, want one entry", id, len(s.Positions), len(s.TradeHistory))
			}
		}
		if t.Failed() {
			t.Logf("%s", d.output())
		}
	})

	t.Run("a_binance_us_failure_holds_no_other_venue", func(t *testing.T) {
		t.Parallel()
		f, _, _ := poFixture(t)
		f.writeChecks("go", nil, bnStrategy("bn-held", "hold", "A/USDT", nil), rhYahooEntry("rh-buy", "sma_crossover", "BTC", "1h", nil), poPerps("hl-btc", "BTC"))
		f.peerPartition("rh-buy", "hl-btc")
		cfg := f.seedLongs(map[string]string{"bn-held": "A/USDT", "hl-btc": "BTC"})
		f.v.set(func() {
			f.v.fault = func(r bnRequest, w http.ResponseWriter) bool {
				if r.Path != "/api/v3/ticker/24hr" {
					return false
				}
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = io.WriteString(w, "{}")
				return true
			}
		})
		out, code := f.once()
		if q := f.quantities(cfg); code != 0 || q["rh-buy"] <= 0 || q["bn-held"] != 1 || strings.Contains(out, bnSkipLine) {
			t.Errorf("exit %d, books %v, skip line %v", code, q, strings.Contains(out, bnSkipLine))
		}
		if t.Failed() {
			t.Logf("%s", out)
		}
	})

	t.Run("a_manual_command_prices_the_held_options", func(t *testing.T) {
		t.Parallel()
		f, stocks := newBNDaemonFixture(t), newRSVenue(t)
		now := time.Now().UTC()
		stocks.scene("live", &rsScene{now: now, series: map[yahooSeries]*rsSeries{{"SPY", "1d"}: rsDaily(t, now, rsWalk(11, 90, 450)...)}})
		f.env = append(f.env, yahooTestURLEnv+"="+stocks.srv.URL+"/live", "ROBINHOOD_USERNAME=", "ROBINHOOD_PASSWORD=", "ROBINHOOD_TOTP_SECRET=")
		f.v.market("BTC", "USDT", "TRADING", `"60000"`)
		manual := poPerps("hl-manual", "ETH")
		maps.Copy(manual, map[string]any{"type": "manual", "symbol": "ETH", "timeframe": "1h", "direction": "both"})
		f.writeChecks("go", nil, manual, ibStrategy("ib-held", "covered_calls", "BTC", nil), map[string]any{"id": "rh-held", "type": "options", "platform": "robinhood", "script": optionsCheckScript,
			"args": []any{"covered_calls", "SPY", "--platform=robinhood", "--mode=paper"}, "capital": 100000, "max_drawdown_pct": 90})
		limit := func(usd float64) {
			f.editConfig(func(doc map[string]any) {
				doc["portfolio_risk"] = map[string]any{"max_drawdown_pct": 25, "max_same_direction_notional_usd": usd}
			})
		}
		open := func() (string, int) {
			return f.command("manual-open", "hl-manual", "--config", f.cfgPath, "--side", "long", "--size", "0.01", "--fill-price", "2000", "--record-only")
		}
		limit(10000)
		stock := rsLeg("SPY", "put", "sell", rsFridays(now.AddDate(0, 0, 20), 1)[0], 425)
		stock.ID, stock.TradePositionID = "held-spy", "p-spy"
		f.seedLegs(map[string][]*OptionPosition{"ib-held": {ibLiveLeg("held-btc", "BTC", 50000, -123)}, "rh-held": {stock}})
		over, code := open()
		if code == 0 || !strings.Contains(over, "exceeds cap $10000.00") || strings.Contains(over, "no verified underlying price") {
			t.Errorf("exit %d: the cap did not use the prices of the held legs:\n%s", code, over)
		}
		limit(100000)
		f.v.market("BTC", "USDT", "TRADING", `"0"`)
		if out, code := open(); code == 0 || !strings.Contains(out, "ib-held option held-btc has no verified underlying price (BTC/USD") || strings.Contains(out, "held-spy") {
			t.Errorf("exit %d: a missing price did not refuse and name its leg:\n%s", code, out)
		}
		f.v.market("BTC", "USDT", "TRADING", `"60000"`)
		if out, code := open(); code != 0 {
			t.Errorf("exit %d: the command is refused while its price sources work:\n%s", code, out)
		}
	})

	t.Run("inspect_names_the_source_of_each_strategy", func(t *testing.T) {
		t.Parallel()
		f, _, _ := poFixture(t)
		f.writeChecks("go", nil, rhYahooEntry("rh-btc", "hold", "BTC", "1h", nil), poPerps("hl-btc", "BTC"))
		f.seedLongs(map[string]string{"rh-btc": "BTC", "hl-btc": "BTC"})
		out, code := f.command("inspect", "--config", f.cfgPath, "--all")
		if code != 0 || strings.Count(out, "mark_source:") != 2 || !strings.Contains(out, "then Yahoo BTC-USD (fallback)") || !strings.Contains(out, "hyperliquid perps BTC: the market feed mid") {
			t.Errorf("inspect: exit %d\n%s", code, out)
		}
		if reads := f.binanceUSReads(); len(reads) != 0 {
			t.Errorf("Binance US received %v", reads)
		}
	})
}
