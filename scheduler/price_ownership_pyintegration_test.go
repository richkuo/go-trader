//go:build pyintegration

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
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

func pvCaseVenueOwnedPrices(t *testing.T) {
	t.Parallel()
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
