//go:build pyintegration

package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"math/rand"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"trading-scheduler/optionengine"
)

var ibTestPrices = map[string]float64{"BTC": 60000, "ETH": 2400}

func ibVenue(t *testing.T, at time.Time) (*bnVenue, *binanceUSClient) {
	t.Helper()
	v := newBNVenue(t)
	bnPythonEnv(t, v)
	client := useBinanceUSReads(t, binanceUSReadsGo, v.srv.URL)
	client.budget.now = func() time.Time { return at }
	v.optionMarkets(at)
	return v, client
}

func (v *bnVenue) optionMarkets(at time.Time) {
	for i, underlying := range []string{"BTC", "ETH"} {
		price := ibTestPrices[underlying]
		text := strconv.FormatFloat(price, 'f', 2, 64)
		v.market(underlying, "USDT", "TRADING", `"`+text+`"`)
		v.market(underlying, "USD", "TRADING", `"`+strconv.FormatFloat(price*1.001, 'f', 2, 64)+`"`)
		v.series(underlying+"USDT", "1d", ibDaily(int64(31+i), at, 95, price))
		v.series(underlying+"USDT", "4h", bnSeries(int64(41+i), "4h", at, 120, price))
	}
}

func ibCloses(interval string, at time.Time, closes ...float64) [][]any {
	step := candleBoundaryMs(0, interval, 1)
	last := at.UnixMilli() / step * step
	rows := make([][]any, 0, len(closes))
	for i, px := range closes {
		text := strconv.FormatFloat(px, 'f', 2, 64)
		rows = append(rows, []any{last - int64(len(closes)-1-i)*step, text, text, text, text, "5.0"})
	}
	return rows
}

func ibDaily(seed int64, at time.Time, count int, price float64) [][]any {
	rng := rand.New(rand.NewSource(seed))
	closes := make([]float64, count)
	for i := range closes {
		price *= math.Exp(rng.NormFloat64() * (0.02 + 0.015*math.Sin(float64(i)/9)))
		closes[i] = price
	}
	return ibCloses("1d", at, closes...)
}

func ibRankedDaily(t *testing.T, at time.Time, price, rank float64) [][]any {
	t.Helper()
	for seed := range int64(200000) {
		rows := ibDaily(seed, at, optionDailyRows, price)
		closes := make([]float64, len(rows))
		for i, row := range rows {
			closes[i], _ = strconv.ParseFloat(row[4].(string), 64)
		}
		if vol := optionengine.MeasuredVolatility(closes, ibkrVolatilityPeriods); vol.HasRank && vol.Rank == rank {
			return rows
		}
	}
	t.Fatalf("no daily series has the rank %v", rank)
	return nil
}

func ibCross(count int, direction float64) []float64 {
	out := make([]float64, count)
	for i := range out {
		out[i] = 60000 - direction*20*float64(i)
	}
	out[count-1] += direction * 6000
	return out
}

func ibVenueFault(path, symbol, interval string, code int) func(bnRequest, http.ResponseWriter) bool {
	return func(r bnRequest, w http.ResponseWriter) bool {
		if r.Path != path || symbol != "" && r.Symbol != symbol || interval != "" && !strings.Contains(r.Query, "interval="+interval+"&") {
			return false
		}
		w.WriteHeader(code)
		return true
	}
}

func ibAnyFault(faults ...func(bnRequest, http.ResponseWriter) bool) func(bnRequest, http.ResponseWriter) bool {
	return func(r bnRequest, w http.ResponseWriter) bool {
		return slices.ContainsFunc(faults, func(f func(bnRequest, http.ResponseWriter) bool) bool { return f(r, w) })
	}
}

func ibPlan(at time.Time, client *binanceUSClient, strategies []StrategyConfig, legs func(StrategyConfig) []optionLegRequest, bundles []regimeBundleRequest) *marketFeedContext {
	feed := &marketFeedContext{options: newOptionReadPlan(at)}
	for _, sc := range strategies {
		feed.options.add(sc, legs(sc))
	}
	needs := feed.options.needs()
	for _, req := range bundles {
		needs = append(needs, spotBundleNeed(req))
	}
	feed.readSpotCandles(needs, 0)
	feed.options.start(shutdownReadOnlyCtx, client, feed.spot.candles)
	return feed
}

func ibLegs(legs []optionLegRequest) func(StrategyConfig) []optionLegRequest {
	return func(StrategyConfig) []optionLegRequest { return legs }
}

func (c *marketFeedContext) ibFinish() {
	c.spot.candles.finish()
	<-c.options.finished
}

func ibCaseChecksMatchPython(t *testing.T) {
	const klines, ticker = "/api/v3/klines", "/api/v3/ticker/24hr"
	ordinary := time.Date(2026, 11, 4, 13, 25, 0, 0, time.UTC)
	scenes := []struct {
		name  string
		at    time.Time
		setup func(v *bnVenue, at time.Time)
		mixed bool
	}{
		{name: "ordinary", at: ordinary},
		{name: "buy cross on a cutoff", at: time.Date(2026, 10, 30, 16, 0, 0, 0, time.UTC), setup: func(v *bnVenue, at time.Time) {
			v.series("BTCUSDT", "4h", ibCloses("4h", at, ibCross(100, 1)...))
			v.series("ETHUSDT", "4h", ibCloses("4h", at, ibCross(30, 1)...))
		}},
		{name: "sell cross on a rollover day", at: time.Date(2027, 3, 24, 15, 59, 59, 0, time.UTC), setup: func(v *bnVenue, at time.Time) {
			v.series("BTCUSDT", "4h", ibCloses("4h", at, ibCross(100, -1)...))
			v.series("ETHUSDT", "4h", ibCloses("4h", at, ibCross(29, -1)...))
		}},
		{name: "flat rank and missing volatility", at: time.Date(2026, 12, 25, 15, 0, 0, 0, time.UTC), setup: func(v *bnVenue, at time.Time) {
			v.series("BTCUSDT", "1d", ibDaily(5, at, 15, 60000))
			v.series("BTCUSDT", "4h", ibCloses("4h", at, ibCross(100, 1)...))
			v.series("ETHUSDT", "1d", ibDaily(6, at, 9, 2400))
			v.series("ETHUSDT", "4h", ibCloses("4h", at, ibCross(100, 1)...))
		}},
		{name: "second quote and failed history", at: ordinary, setup: func(v *bnVenue, at time.Time) {
			v.series("ETHUSDT", "4h", ibCloses("4h", at, ibCross(100, 1)...))
			v.set(func() {
				v.fault = ibAnyFault(ibVenueFault(ticker, "BTCUSDT", "", 503), ibVenueFault(klines, "BTCUSDT", "4h", 503), ibVenueFault(klines, "ETHUSDT", "1d", 502))
			})
		}},
		{name: "no quote", at: ordinary, setup: func(v *bnVenue, _ time.Time) {
			v.set(func() {
				v.last["BTCUSDT"] = `"0.0"`
				v.fault = ibAnyFault(ibVenueFault(ticker, "BTCUSD", "", 500), ibVenueFault(ticker, "ETHUSDT", "", 503), ibVenueFault(ticker, "ETHUSD", "", 503))
			})
		}},
		{name: "ranks 25 and 30 with half-way strikes", at: ordinary, setup: func(v *bnVenue, at time.Time) {
			v.market("BTC", "USDT", "TRADING", `"60500.00"`)
			v.market("ETH", "USDT", "TRADING", `"2425.00"`)
			v.series("BTCUSDT", "1d", ibRankedDaily(t, at, 60500, 25))
			v.series("ETHUSDT", "1d", ibRankedDaily(t, at, 2425, 30))
		}},
		{name: "ranks 70 and 75 with half-way strikes", at: ordinary, setup: func(v *bnVenue, at time.Time) {
			v.market("BTC", "USDT", "TRADING", `"61500.00"`)
			v.market("ETH", "USDT", "TRADING", `"2475.00"`)
			v.series("BTCUSDT", "1d", ibRankedDaily(t, at, 61500, 70))
			v.series("ETHUSDT", "1d", ibRankedDaily(t, at, 2475, 75))
		}},
		{name: "limited history", at: ordinary, mixed: true, setup: func(v *bnVenue, _ time.Time) {
			btc, eth, limited := make(chan struct{}), make(chan struct{}), ibVenueFault(klines, "", "4h", 429)
			quoted := map[string]func(){"BTCUSDT": sync.OnceFunc(func() { close(btc) }), "ETHUSDT": sync.OnceFunc(func() { close(eth) })}
			v.set(func() {
				v.fault = func(r bnRequest, w http.ResponseWriter) bool {
					if arrived := quoted[r.Symbol]; r.Path == ticker && arrived != nil {
						arrived()
					}
					if r.Path == klines && strings.Contains(r.Query, "interval=4h&") {
						for _, first := range []chan struct{}{btc, eth} {
							select {
							case <-first:
							case <-time.After(10 * time.Second):
								t.Error("limited history: a quote request did not reach the venue")
							}
						}
					}
					return limited(r, w)
				}
			})
		}},
	}
	seen := map[string]int{}
	rc := &RegimeConfig{Enabled: true, Period: 14, ADXThreshold: 20}
	cfg := &Config{Strategies: []StrategyConfig{ocSC("cfg-btc", "ibkr", "BTC"), ocSC("cfg-eth", "ibkr", "ETH")}, Regime: rc}
	strategies := optionCompareStrategies(cfg)
	if len(strategies) != 14 {
		t.Fatalf("%d strategies to compare, want 14", len(strategies))
	}
	for _, scene := range scenes {
		v, client := ibVenue(t, scene.at)
		var ready []ibWindow
		for _, leg := range optionCompareLegs("BTC", 1, scene.at) {
			if leg.Op != optionLegOpMark {
				ready = append(ready, ibWindow{leg.Expiry, "USDT", nil})
			}
		}
		if len(ready) != 2 {
			t.Fatalf("%s: settled expiries %v, want 2", scene.name, ready)
		}
		v.windows("BTC", ready...)
		v.windows("ETH", ready[1])
		if scene.setup != nil {
			scene.setup(v, scene.at)
		}
		bundles := collectRegimeBundleRequests(strategies, rc)
		runnable := map[regimeBundleKey]bool{}
		for i := range bundles {
			bundles[i].ClosedHistory, runnable[bundles[i].Key] = true, true
			if got := regimeBundleEngine(bundles[i], strategies, rc, nil); got != strategyEngineGo {
				t.Fatalf("%s: the bundle %s runs on %s", scene.name, bundles[i].Key, got)
			}
		}
		feed := ibPlan(scene.at, client, strategies, func(sc StrategyConfig) []optionLegRequest {
			args, _ := parseIBKROptionsArgs(sc.Args)
			return optionCompareLegs(args.underlying, 1, scene.at)
		}, bundles)
		feed.ibFinish()
		plan := feed.options
		var replays []spotReplayCase
		gen := globalRegimeStore.beginPopulation(scene.at, nil, bundles, runnable)
		engineBundles, engineErrs := make([]*RegimeBundle, len(bundles)), make([]error, len(bundles))
		for i, req := range bundles {
			if engineBundles[i], engineErrs[i] = runRegimeBundleEngine(req, feed.regimeCycle(req.Key.Platform), scene.at); engineErrs[i] != nil {
				globalRegimeStore.set(&RegimeBundle{Key: req.Key, Err: engineErrs[i].Error(), At: scene.at}, gen)
			} else {
				globalRegimeStore.set(engineBundles[i], gen)
			}
			replays = append(replays, spotReplayCase{ID: "regime:" + req.Key.String(), Script: spotReplayRegime, Args: regimeBundleCheckArgs(req)})
		}
		globalRegimeStore.finish(gen)
		cases, err := optionCompareCases(strategies, plan)
		if err != nil {
			t.Fatal(err)
		}
		stdin := map[string]string{}
		for _, c := range cases {
			replays, stdin[c.replay.ID] = append(replays, c.replay), c.stdin
		}
		python, err := runVenueReplay(scene.at.UnixMilli(), nil, replays, stdin)
		if err != nil {
			t.Fatalf("%s: %v", scene.name, err)
		}
		for i, req := range bundles {
			reply := python[replays[i].ID]
			if engineErrs[i] != nil {
				if reply.failure() == "" {
					t.Errorf("%s: the Go bundle %s failed alone: %v", scene.name, req.Key, engineErrs[i])
				}
				seen["bundle failure"]++
				continue
			}
			if got := compareSpotBundle(req, engineBundles[i], nil, reply, scene.at); got.verdict != compareVerdictEqual {
				t.Errorf("%s: bundle %s: %+v", scene.name, req.Key, got)
			}
			seen["bundle"]++
		}
		for _, c := range cases {
			reply := python[c.replay.ID]
			raw, err := c.document(plan)
			if err != nil {
				t.Fatal(err)
			}
			if c.legs != nil {
				if scene.mixed {
					continue
				}
				if differences, _, err := optionDocumentDifferences([]byte(reply.Stdout), raw); err != nil || len(differences) > 0 {
					t.Errorf("%s %s: %v %v", scene.name, c.replay.ID, differences, err)
				}
				seen["marks"]++
				continue
			}
			var fromPython, fromGo OptionsResult
			if err := json.Unmarshal([]byte(reply.Stdout), &fromPython); err != nil {
				t.Fatalf("%s %s: %v\n%s", scene.name, c.replay.ID, err, reply.Stderr)
			}
			if err := json.Unmarshal(raw, &fromGo); err != nil {
				t.Fatal(err)
			}
			if scene.mixed && strings.HasPrefix(fromPython.Error, optionMomentumEmpty) {
				if fromPython.Error != "momentum bars unavailable (upstream status 429)" || !strings.HasPrefix(fromGo.Error, fromPython.Error) {
					t.Errorf("%s %s: Python %q, Go %q", scene.name, c.replay.ID, fromPython.Error, fromGo.Error)
				}
				seen["limited"]++
				continue
			}
			if differences, _, err := optionDocumentDifferences([]byte(reply.Stdout), raw); !scene.mixed && (err != nil || len(differences) > 0) {
				t.Errorf("%s %s: %v %v\n%s", scene.name, c.replay.ID, differences, err, reply.Stderr)
				continue
			}
			books := [2]map[string]any{ibBooked(t, c, fromPython), ibBooked(t, c, fromGo)}
			if a, b := fmt.Sprint(books[0]), fmt.Sprint(books[1]); !scene.mixed && a != b {
				t.Errorf("%s %s: booked %s by Python and %s by Go", scene.name, c.replay.ID, a, b)
			}
			args, _ := parseIBKROptionsArgs(c.sc.Args)
			switch {
			case fromGo.Error != "":
				seen[strings.SplitN(fromGo.Error, ":", 2)[0]]++
			case len(fromGo.Actions) > 0:
				seen["entry "+args.strategy]++
			}
			if strings.Contains(string(raw), `"skip_reason"`) {
				seen["skip"]++
			}
			if strings.Contains(string(raw), `"vol_metrics_error"`) {
				seen["entry without volatility"]++
			}
			if strings.Contains(string(raw), `"regime":"`) {
				seen["label"]++
			}
			if fromGo.IVRank != nil && slices.Contains([]float64{25, 30, 70, 75}, *fromGo.IVRank) {
				seen[fmt.Sprintf("rank %v", *fromGo.IVRank)]++
			}
			if args.strategy == "momentum_options" && fromGo.Signal != 0 {
				seen[fmt.Sprintf("momentum %d", fromGo.Signal)]++
			}
		}
	}
	t.Logf("compared: %v", seen)
	for _, kind := range []string{"bundle", "bundle failure", "marks", "limited", "skip", "label", "momentum 1", "momentum -1", "entry momentum_options", "entry vol_mean_reversion", "entry protective_puts",
		"entry covered_calls", "entry wheel", "entry butterfly", optionQuoteFailure, optionMomentumEmpty, "butterfly needs iv rank", "vol_mean_reversion needs iv rank", "rank 25", "rank 30", "rank 70", "rank 75"} {
		if seen[kind] == 0 {
			t.Errorf("no compared case covers %s", kind)
		}
	}
}

func ibBooked(t *testing.T, c optionCompareCase, result OptionsResult) map[string]any {
	t.Helper()
	s := NewStrategyState(c.sc)
	s.Cash = 100000
	logger, _ := ocLogger(c.sc.ID)
	trades := 0
	if result.Error == "" {
		var err error
		if trades, err = ExecuteOptionsSignal(s, &result, logger); err != nil {
			t.Errorf("%s: %v", c.replay.ID, err)
		}
	}
	legs := map[string]string{}
	for id, p := range s.OptionPositions {
		legs[id] = fmt.Sprint(p.OptionType, p.Action, p.Strike, p.Expiry, p.Quantity, p.ContractMultiplier, p.EntryPremiumUSD, p.CurrentValueUSD, p.Greeks)
	}
	return map[string]any{"trades": trades, "cash": s.Cash, "legs": legs}
}

func ibRequests(v *bnVenue, path string) []string {
	var out []string
	for _, r := range v.goRequests() {
		if r.Path == path {
			out = append(out, r.Query)
		}
	}
	slices.Sort(out)
	return out
}

func ibCaseMarksMatchPython(t *testing.T) {
	at := time.Date(2026, 11, 4, 12, 0, 0, 0, time.UTC)
	const klines, ticker = "/api/v3/klines", "/api/v3/ticker/24hr"
	for name, fault := range map[string]func(bnRequest, http.ResponseWriter) bool{
		"marks": nil, "no quote": ibAnyFault(ibVenueFault(ticker, "BTCUSDT", "", 503), ibVenueFault(ticker, "BTCUSD", "", 500)), "no history": ibVenueFault(klines, "BTCUSDT", "1d", 503)} {
		v, client := ibVenue(t, at)
		v.set(func() { v.fault = fault })
		sc := ocSC("ib-go-marks", "ibkr", "BTC")
		sc.StrategyEngine = strategyEngineGo
		s := NewStrategyState(sc)
		s.OptionPositions["put"] = ibPyLeg("put", "put", "sell", "2026-11-27", 60000, 0.1, -123)
		s.OptionPositions["call"] = ibPyLeg("call", "call", "buy", "2026-11-05", 61500, 0.1, 50)
		s.OptionPositions["other"] = ibPyLeg("other", "call", "sell", "2027-03-26", 2600, 0.1, -10)
		s.OptionPositions["other"].Underlying = "ETH"
		reqs := collectOptionLegRequests(s, "ibkr", at)
		feed := ibPlan(at, client, []StrategyConfig{sc}, ibLegs(reqs), nil)
		python, engine := NewIBKROptionPricer().Refresh(reqs, at), optionPricerFor(sc, optionPricers{}, feed).Refresh(reqs, at)
		if len(python) != 3 || len(engine) != 3 {
			t.Fatalf("%s: %d Python and %d Go replies", name, len(python), len(engine))
		}
		failed := 0
		for i := range python {
			p, g := python[i], engine[i]
			if p.Err != "" {
				failed++
			}
			if a, b := ibReplyText(p, p), ibReplyText(g, p); a != b {
				t.Errorf("%s:\nPython %s\nGo     %s", name, a, b)
			}
		}
		if want := map[bool]int{true: 0, false: 2}[fault == nil]; failed != want {
			t.Errorf("%s: %d legs failed, want %d", name, failed, want)
		}
	}
}

func ibReplyText(reply, peer optionLegReply) string {
	near := func(a, b, scale float64) bool { return math.Abs(a-b) <= optionCompareSpread*scale }
	if reply.Mark != nil && peer.Mark != nil && near(reply.Mark.PerUnitUSD, peer.Mark.PerUnitUSD, peer.Mark.Spot) {
		mark := *reply.Mark
		mark.PerUnitUSD, reply.Mark = peer.Mark.PerUnitUSD, &mark
	}
	if reply.Settlement != nil && peer.Settlement != nil && near(reply.Settlement.Price, peer.Settlement.Price, peer.Settlement.Price) {
		settlement := *reply.Settlement
		settlement.Price, reply.Settlement = peer.Settlement.Price, &settlement
	}
	raw, _ := json.Marshal(reply)
	return string(raw)
}

type ibWindow struct {
	expiry string
	suffix string
	spoil  func(rows [][]any) [][]any
}

func (v *bnVenue) windows(underlying string, windows ...ibWindow) {
	series := map[string][][]any{"USDT": {}, "USD": {}}
	for i, w := range windows {
		cutoff, _, _, _ := optionGoExpirySchedule("ibkr", w.expiry)
		rows := make([][]any, 0, 45)
		for minute := -40; minute < 5; minute++ {
			px, volume := 58000+float64(37*i)+float64(minute*minute%17)*1.37, 0.1+float64((minute+40)%7)*0.313
			text := strconv.FormatFloat(px, 'f', 2, 64)
			rows = append(rows, []any{cutoff.Add(time.Duration(minute) * time.Minute).UnixMilli(), text, text, text, text, strconv.FormatFloat(volume, 'f', 5, 64)})
		}
		if w.spoil != nil {
			rows = w.spoil(rows)
		}
		series[w.suffix] = append(series[w.suffix], rows...)
	}
	for _, suffix := range []string{"USDT", "USD"} {
		v.series(underlying+suffix, "1m", series[suffix])
	}
}

func ibCaseSettlementMatchesPython(t *testing.T) {
	v, client := ibVenue(t, time.Date(2026, 11, 20, 16, 5, 0, 0, time.UTC))
	drop := func(rows [][]any) [][]any { return slices.Delete(rows, 20, 21) }
	repeat := func(rows [][]any) [][]any { return slices.Insert(rows, 20, slices.Clone(rows[20])) }
	shift := func(rows [][]any) [][]any { rows[20][0] = rows[20][0].(int64) + 1000; return rows }
	oneZero := func(rows [][]any) [][]any { rows[20][5] = "0.0"; return rows }
	allZero := func(rows [][]any) [][]any {
		for _, row := range rows {
			row[5] = "0.0"
		}
		return rows
	}
	badClose := func(rows [][]any) [][]any { rows[20][4] = "0.0"; return rows }
	const settled, waiting, pending, marked = "settled", "waiting", "pending", "marked"
	type step struct {
		at      time.Time
		want    string
		windows []ibWindow
		fault   func(bnRequest, http.ResponseWriter) bool
	}
	london := func(expiry string, hour, minute int) time.Time {
		day, _ := time.Parse(time.DateOnly, expiry)
		cutoff, _, _, _ := optionGoExpirySchedule("ibkr", expiry)
		return time.Date(day.Year(), day.Month(), day.Day(), hour, minute, 0, 0, cutoff.In(optionTestZone(t)).Location()).UTC()
	}
	good := func(expiry string) []ibWindow { return []ibWindow{{expiry, "USDT", nil}} }
	const day = "2026-11-20"
	ready := london(day, 16, 5)
	bad := func(spoil func([][]any) [][]any) []step {
		return []step{{at: ready, want: pending, windows: []ibWindow{{day, "USDT", spoil}}}, {at: ready.Add(time.Hour), want: settled, windows: good(day)}, {at: ready.Add(2 * time.Hour), want: settled, windows: good(day)}}
	}
	cases := []struct {
		name   string
		expiry string
		steps  []step
	}{
		{"missing minute", day, bad(drop)},
		{"repeated minute", day, bad(repeat)},
		{"minute off the grid", day, bad(shift)},
		{"no volume", day, bad(allZero)},
		{"bad close", day, bad(badClose)},
		{"one minute with no volume", day, []step{{at: ready, want: settled, windows: []ibWindow{{day, "USDT", oneZero}}}}},
		{"second symbol", day, []step{{at: ready, want: settled, windows: []ibWindow{{day, "USDT", drop}, {day, "USD", nil}}}}},
		{"two incomplete symbols", day, []step{{at: ready, want: pending, windows: []ibWindow{{day, "USDT", drop}, {day, "USD", func(rows [][]any) [][]any { return rows[:12] }}}}, {at: ready.Add(time.Hour), want: settled, windows: good(day)}}},
		{"two failed symbols", day, []step{{at: ready, want: pending, windows: good(day), fault: ibAnyFault(ibVenueFault("/api/v3/klines", "BTCUSDT", "1m", 503), ibVenueFault("/api/v3/klines", "BTCUSD", "1m", 504))}, {at: ready.Add(24 * 9 * time.Hour), want: settled, windows: good(day)}}},
	}
	for _, expiry := range []string{"2026-10-23", "2026-10-30", "2027-03-26", "2027-04-02"} {
		cases = append(cases, struct {
			name   string
			expiry string
			steps  []step
		}{"clock change " + expiry, expiry, []step{{at: london(expiry, 15, 59), want: marked, windows: good(expiry)}, {at: london(expiry, 16, 0), want: waiting, windows: good(expiry)}, {at: london(expiry, 16, 4), want: waiting, windows: good(expiry)},
			{at: london(expiry, 16, 5), want: settled, windows: good(expiry)}}})
	}
	seen := map[string]int{}
	for _, tc := range cases {
		v.set(func() { v.requests, v.fault = nil, nil })
		sc := ocSC("ib-go-settle", "ibkr", "BTC")
		sc.StrategyEngine = strategyEngineGo
		var envs [2]*entryTestEnv
		for i := range envs {
			envs[i] = ocEnv(t, sc)
			s := envs[i].strat(sc.ID)
			s.Cash = 100000
			s.OptionPositions["put"] = ibPyLeg("put", "put", "sell", tc.expiry, 60000, 0.1, -50)
			envs[i].saveAll()
		}
		for n, st := range tc.steps {
			v.windows("BTC", st.windows...)
			v.series("BTCUSDT", "1d", ibDaily(31, st.at, 95, 60000))
			v.set(func() { v.fault = st.fault })
			client.budget.now = func() time.Time { return st.at }
			var texts [2]string
			for i, env := range envs {
				useEntryTradeRecorder(t, env.store)
				s := env.strat(sc.ID)
				if i == 1 {
					feed := ibPlan(st.at, client, []StrategyConfig{sc}, ibLegs(collectOptionLegRequests(s, "ibkr", st.at)), nil)
					feed.ibFinish()
					minutes := strings.Count(strings.Join(ibRequests(v, "/api/v3/klines"), "\n"), "interval=1m")
					if (st.want == marked || st.want == waiting) && minutes != 0 {
						t.Errorf("%s step %d: %d settlement reads before the read boundary", tc.name, n, minutes)
					}
					res := lcRefresh(env, sc, optionPricerFor(sc, optionPricers{}, feed), nil, newOptionSettlementAlertThrottle(), st.at)
					texts[i] = ibRefreshText(res, s)
				} else {
					texts[i] = ibRefreshText(lcRefresh(env, sc, NewIBKROptionPricer(), nil, newOptionSettlementAlertThrottle(), st.at), s)
				}
				env.saveAll()
				envs[i] = env.restart()
			}
			if texts[0] != texts[1] {
				t.Errorf("%s step %d:\nPython %s\nGo     %s", tc.name, n, texts[0], texts[1])
			}
			for i, env := range envs {
				s := env.strat(sc.ID)
				_, closed, legs := lcRows(t, env, sc.ID)
				done := st.want == settled
				if (closed == 1) != done || (legs == 0) != done || (s.Cash != 100000) != done && done || !done && s.Cash != 100000 || len(esTrades(t, env, sc.ID)) != closed {
					t.Errorf("%s step %d engine %d: want %s, closed=%d legs=%d cash=%v\n%s", tc.name, n, i, st.want, closed, legs, s.Cash, texts[i])
				}
			}
			seen[st.want]++
		}
		if a, b := esTrades(t, envs[0], sc.ID), esTrades(t, envs[1], sc.ID); len(a) != 1 || len(b) != 1 || a[0].details != b[0].details || !ocNear(envs[0].strat(sc.ID).Cash, envs[1].strat(sc.ID).Cash) {
			t.Errorf("%s: the booked settlements differ\n%+v\n%+v", tc.name, a, b)
		}
	}
	t.Logf("settlement steps: %v", seen)

	v.set(func() { v.requests, v.fault = nil, nil })
	first, second := "2026-11-13", "2026-11-20"
	v.windows("BTC", ibWindow{first, "USDT", nil}, ibWindow{second, "USDT", nil})
	client.budget.now = func() time.Time { return ready }
	sc := ocSC("ib-go-two", "ibkr", "BTC")
	sc.StrategyEngine = strategyEngineGo
	s := NewStrategyState(sc)
	for _, expiry := range []string{first, second} {
		s.OptionPositions["put-"+expiry] = ibPyLeg("put-"+expiry, "put", "sell", expiry, 60000, 0.1, -50)
		s.OptionPositions["call-"+expiry] = ibPyLeg("call-"+expiry, "call", "buy", expiry, 57000, 0.1, 50)
	}
	reqs := collectOptionLegRequests(s, "ibkr", ready)
	feed := ibPlan(ready, client, []StrategyConfig{sc}, ibLegs(reqs), nil)
	engine, python := ibkrEnginePricer{feed.options}.Refresh(reqs, ready), NewIBKROptionPricer().Refresh(reqs, ready)
	for i := range reqs {
		if a, b := ibReplyText(python[i], python[i]), ibReplyText(engine[i], python[i]); a != b || engine[i].Settlement == nil {
			t.Errorf("two expiries in one refresh:\nPython %s\nGo     %s", a, b)
		}
	}
	dated := slices.DeleteFunc(ibRequests(v, "/api/v3/klines"), func(q string) bool { return !strings.Contains(q, "interval=1m") })
	if len(dated) != 2 || dated[0] == dated[1] || !strings.Contains(dated[0], "limit=30&startTime=") {
		t.Errorf("dated requests for two expiries: %v", dated)
	}
}

func optionTestZone(t *testing.T) *time.Location {
	t.Helper()
	zone, err := time.LoadLocation("Europe/London")
	if err != nil {
		t.Fatal(err)
	}
	return zone
}

func ibRefreshText(res optionLegApplyResult, s *StrategyState) string {
	legs := map[string]string{}
	for id, p := range s.OptionPositions {
		legs[id] = fmt.Sprintf("%.9g %s %s %s dte=%v cutoff=%s", p.CurrentValueUSD, p.MarkSource, p.MarkError, p.MarkUpdatedAt, p.DTE, p.ExpiryCutoffAt)
	}
	return fmt.Sprintf("marked=%d settled=%d waiting=%d failures=%v alerts=%d cash=%.8f legs=%v", res.Marked, res.Settled, res.Waiting, res.Failures, len(res.Alerts), s.Cash, legs)
}

func ibCaseOptionReads(t *testing.T) {
	const klines, ticker, markets = "/api/v3/klines", "/api/v3/ticker/24hr", "/api/v3/exchangeInfo"
	at := time.Date(2026, 11, 20, 18, 30, 0, 0, time.UTC)
	sc := ocSC("ib-reads", "ibkr", "BTC")
	sc.StrategyEngine, sc.Args[0] = strategyEngineGo, "momentum_options"
	cfg := &Config{Strategies: []StrategyConfig{sc}}
	state := func() *AppState {
		s := NewStrategyState(sc)
		s.OptionPositions["eth"] = ibPyLeg("eth", "put", "sell", "2026-11-27", 2300, 0.1, -9)
		s.OptionPositions["eth"].Underlying = "ETH"
		s.OptionPositions["one"] = ibPyLeg("one", "put", "sell", "2026-11-19", 60000, 0.1, -50)
		s.OptionPositions["two"] = ibPyLeg("two", "call", "sell", "2026-11-20", 60000, 0.1, -50)
		s.OptionPositions["three"] = ibPyLeg("three", "call", "sell", "2026-11-18", 60000, 0.1, -50)
		return &AppState{Strategies: map[string]*StrategyState{sc.ID: s}}
	}
	start := func(cfg *Config, prices map[string]float64, missing map[string]*binanceUSReadError) *marketFeedContext {
		feed := &marketFeedContext{}
		var mu sync.RWMutex
		if err := bindTradingClock("ib-reads", func() time.Time { return at }); err != nil {
			t.Fatal(err)
		}
		defer unbindTradingClock("ib-reads")
		batch := &binanceUSBatch{ended: make(chan struct{}), prices: prices, missing: missing}
		close(batch.ended)
		feed.planOptionReads(cfg.Strategies, state(), &mu, batch)
		feed.startSpotCandles(cfg.Strategies, cfg)
		return feed
	}
	setup := func(t *testing.T) (*bnVenue, *binanceUSClient) {
		v, client := ibVenue(t, at)
		v.windows("BTC", ibWindow{"2026-11-18", "USDT", nil}, ibWindow{"2026-11-19", "USDT", nil}, ibWindow{"2026-11-20", "USDT", nil})
		return v, client
	}

	t.Run("a_cold_start_reads_each_key_once", func(t *testing.T) {
		v, client := setup(t)
		feed := start(cfg, nil, nil)
		feed.finishSpotCandles()
		if n := len(ibRequests(v, markets)); n != 1 {
			t.Errorf("%d market list requests, want 1", n)
		}
		if got, want := ibRequests(v, ticker), []string{"symbol=BTCUSDT", "symbol=ETHUSDT"}; !slices.Equal(got, want) {
			t.Errorf("quotes %v, want %v", got, want)
		}
		want := []string{"interval=1d&limit=90&symbol=BTCUSDT", "interval=1d&limit=90&symbol=ETHUSDT", "interval=1m&limit=30&startTime=1795015800000&symbol=BTCUSDT", "interval=1m&limit=30&startTime=1795102200000&symbol=BTCUSDT",
			"interval=1m&limit=30&startTime=1795188600000&symbol=BTCUSDT", "interval=4h&limit=100&symbol=BTCUSDT"}
		if got := ibRequests(v, klines); !slices.Equal(got, want) {
			t.Errorf("candles %v, want %v", got, want)
		}
		if used := client.budget.view().Used; used != 28 {
			t.Errorf("used weight %d, want 28", used)
		}
	})

	t.Run("a_spot_strategy_shares_the_key_and_the_price", func(t *testing.T) {
		v, _ := setup(t)
		spot := StrategyConfig{ID: "bn", Type: "spot", Platform: "binanceus", Script: spotCheckScript, Args: []string{"sma_crossover", "BTC/USDT", "4h", "--mode=paper"}, StrategyEngine: strategyEngineGo}
		feed := start(&Config{Strategies: []StrategyConfig{spot, sc}}, map[string]float64{"BTC/USDT": 61234}, map[string]*binanceUSReadError{"ETH/USDT": binanceUSFailure("status 503", "status 503")})
		feed.finishSpotCandles()
		if got, want := ibRequests(v, ticker), []string{"symbol=ETHUSD"}; !slices.Equal(got, want) {
			t.Errorf("quotes %v, want %v", got, want)
		}
		four := slices.DeleteFunc(ibRequests(v, klines), func(q string) bool { return !strings.Contains(q, "interval=4h") })
		if !slices.Equal(four, []string{"interval=4h&limit=200&symbol=BTCUSDT"}) {
			t.Errorf("shared candle requests %v", four)
		}
		market := ibkrOptionMarket{feed.options, "BTC"}
		if price, err := market.Spot(); err != nil || price != 61234 {
			t.Errorf("the price of the risk batch: %v %v", price, err)
		}
		if closes, err := market.MomentumCloses(); err != nil || len(closes) != optionMomentumRows {
			t.Errorf("the momentum tail: %d rows, %v", len(closes), err)
		}
	})

	t.Run("the_reads_leave_two_price_batches", func(t *testing.T) {
		v, client := setup(t)
		v.set(func() { v.limit = 45 })
		client.budget.setLimit(45)
		feed := start(cfg, nil, nil)
		feed.finishSpotCandles()
		refused := 0
		for _, r := range feed.options.quotes {
			if strings.Contains(r.reason, "budget is used up for candle reads") {
				refused++
			}
		}
		for _, e := range feed.spot.candles.entries {
			if e.err != nil && strings.Contains(e.err.Error(), "budget is used up for candle reads") {
				refused++
			}
		}
		for _, line := range feed.options.failed {
			if strings.Contains(line, "budget is used up for candle reads") {
				refused++
			}
		}
		if refused == 0 || client.budget.view().Used > 25 {
			t.Errorf("%d options reads were refused at used weight %d", refused, client.budget.view().Used)
		}
		if got, err := currentBinanceUSReadSelection().FetchPrices([]string{"BTC/USDT", "ETH/USDT"}, venueRequestTrading); err != nil || len(got) != 2 {
			t.Errorf("a price batch after the options reads: %v %v", got, err)
		}
	})

	t.Run("a_required_proxy_carries_every_request", func(t *testing.T) {
		v, client := setup(t)
		client.base = "http://venue.binanceus.test"
		proxy := startEgressTestProxy(t, "http", "", "", strings.TrimPrefix(v.srv.URL, "http://"), nil)
		installTestEgress(t, proxy.url("127.0.0.1"), nil, nil)
		feed := start(cfg, nil, nil)
		feed.finishSpotCandles()
		if r := feed.options.quotes["BTC"]; !r.ok || len(v.goRequests()) != 9 {
			t.Errorf("through the proxy: %+v after %d requests", r, len(v.goRequests()))
		}
		installTestEgress(t, "http://127.0.0.1:1", nil, nil)
		feed = start(cfg, nil, nil)
		feed.finishSpotCandles()
		if r := feed.options.quotes["BTC"]; r.ok || len(v.goRequests()) != 9 {
			t.Errorf("with a failed proxy: %+v after %d requests", r, len(v.goRequests()))
		}
	})

	t.Run("a_reply_after_the_wait_changes_nothing", func(t *testing.T) {
		v, _ := setup(t)
		held, release := make(chan struct{}, 8), make(chan struct{})
		v.set(func() {
			v.fault = func(r bnRequest, _ http.ResponseWriter) bool {
				if r.Symbol == "BTCUSDT" && !strings.Contains(r.Query, "interval=1d") {
					held <- struct{}{}
					<-release
				}
				return false
			}
		})
		feed := start(cfg, nil, nil)
		for range 1 + optionParallelReads {
			<-held
		}
		<-feed.options.quotes["ETH"].done
		feed.options.endWait(errOptionWaitEnded)
		feed.finishSpotCandles()
		close(release)
		market := ibkrOptionMarket{feed.options, "BTC"}
		_, spotErr := market.Spot()
		_, momentumErr := market.MomentumCloses()
		_, window := feed.options.settlement("BTC", time.Date(2026, 11, 20, 16, 0, 0, 0, time.UTC))
		for _, got := range []string{fmt.Sprint(spotErr), fmt.Sprint(momentumErr), window} {
			if !strings.Contains(got, errOptionWaitEnded.Error()) {
				t.Errorf("a sealed read gives %q", got)
			}
		}
		if r := feed.options.quotes["ETH"]; !r.ok {
			t.Errorf("the quote beside the slow one: %+v", r)
		}
		feed.options.store(feed.options.quotes["BTC"], 1, true, "")
		if _, err := market.Spot(); err == nil {
			t.Error("a sealed quote took a late reply")
		}
	})
}

func ibStrategy(id, name, underlying string, extra map[string]any) map[string]any {
	sc := map[string]any{"id": id, "type": "options", "platform": "ibkr", "script": optionsCheckScript, "args": []any{name, underlying, "--platform=ibkr", "--mode=paper"},
		"capital": 100000, "max_drawdown_pct": 90, "strategy_engine": "go"}
	maps.Copy(sc, extra)
	return sc
}

func (f *bnDaemonFixture) seedLegs(legs map[string][]*OptionPosition) *Config {
	f.t.Helper()
	cfg, err := LoadConfig(f.cfgPath)
	if err != nil {
		f.t.Fatal(err)
	}
	env := openEntryTestEnv(f.t, cfg)
	defer env.store.Close()
	for id, positions := range legs {
		s := env.strat(id)
		s.Cash = 100000
		for _, p := range positions {
			p.OpenedAt = time.Now().UTC().Add(-240 * time.Hour).Truncate(time.Second)
			s.OptionPositions[p.ID] = p
		}
	}
	env.saveAll()
	return cfg
}

func (f *bnDaemonFixture) optionBook(cfg *Config, id string, read func(s *StrategyState, trades []esTrade)) {
	f.t.Helper()
	env := openEntryTestEnv(f.t, cfg)
	defer env.store.Close()
	read(env.strat(id), esTrades(f.t, env, id))
}

func (f *bnDaemonFixture) noOptionChildren() {
	f.t.Helper()
	runs := f.childRuns()
	probes := runs["probe"]
	delete(runs, "probe")
	if probes == 0 || len(runs) != 0 {
		f.t.Errorf("Python runs beside the Go checks: %v after %d probes", runs, probes)
	}
}

func ibLiveLeg(id, underlying string, strike, value float64) *OptionPosition {
	leg := ibPyLeg(id, "put", "sell", time.Now().UTC().AddDate(0, 0, 20).Format(time.DateOnly), strike, 0.1, value)
	leg.Underlying = underlying
	return leg
}

func ibCaseOptionFaults(t *testing.T) {
	const klines, ticker = "/api/v3/klines", "/api/v3/ticker/24hr"
	t.Run("each_fault_reaches_only_its_readers", func(t *testing.T) {
		t.Parallel()
		f := newBNDaemonFixture(t)
		f.buyMarket("GOOD")
		f.v.optionMarkets(time.Now())
		f.v.set(func() {
			f.v.fault = func(r bnRequest, w http.ResponseWriter) bool {
				bad := r.Path == klines && r.Symbol == "ETHUSDT" && strings.Contains(r.Query, "interval=1d")
				if bad {
					fmt.Fprint(w, `{"code":-1}`)
				}
				return bad
			}
		})
		f.writeChecks("go", nil, ibStrategy("ib-btc", "wheel", "BTC", nil), ibStrategy("ib-eth", "wheel", "ETH", nil), bnStrategy("bn-good", "sma_crossover", "GOOD/USDT", nil))
		f.peerPartition("bn-good")
		cfg := f.seedLegs(map[string][]*OptionPosition{"ib-btc": {ibLiveLeg("held-btc", "BTC", 50000, -123), ibLiveLeg("held-eth", "ETH", 2000, -45)}, "ib-eth": {}})
		out, code := f.once()
		if code != 0 || !strings.Contains(out, "volatility unavailable: daily history read failed: /api/v3/klines: malformed reply") || !strings.Contains(out, "[binanceus-options] quotes=2 windows=0 failed=0") {
			t.Fatalf("--once: exit %d\n%s", code, out)
		}
		f.optionBook(cfg, "ib-btc", func(s *StrategyState, _ []esTrade) {
			btc, eth := s.OptionPositions["held-btc"], s.OptionPositions["held-eth"]
			if btc == nil || eth == nil || btc.MarkError != "" || btc.CurrentValueUSD == -123 || eth.CurrentValueUSD != -45 || !strings.Contains(eth.MarkError, "malformed reply") || len(s.OptionPositions) != 2 {
				t.Errorf("the BTC book: %v\n%s", ocBookSnapshot(s), out)
			}
		})
		f.optionBook(cfg, "ib-eth", func(s *StrategyState, _ []esTrade) {
			if len(s.OptionPositions) != 0 || s.Cash != 100000 {
				t.Errorf("a check without volatility booked %v", ocBookSnapshot(s))
			}
		})
		if f.quantities(cfg)["bn-good"] <= 0 {
			t.Error("the spot strategy did not trade")
		}
		f.noOptionChildren()
	})

	for _, tc := range []struct {
		name  string
		setup func(v *bnVenue)
		line  string
		soft  bool
	}{
		{"a_limit_reply_between_the_quotes_is_transient", func(v *bnVenue) { v.fault = ibVenueFault(ticker, "BTCUSDT", "", 429) }, "[binanceus-options] WARN: BTC/USDT quote: rate limited: /api/v3/ticker/24hr: status 429", true},
		{"a_ban_reply_between_the_quotes_is_transient", func(v *bnVenue) { v.fault = ibVenueFault(ticker, "BTCUSDT", "", 418) }, "[binanceus-options] WARN: BTC/USDT quote: rate limited: /api/v3/ticker/24hr: status 418", true},
		{"a_used_up_budget_is_a_hard_failure", func(v *bnVenue) { v.limit, v.used = 100, "85" }, "Could not fetch spot price: the request weight budget is used up for candle reads", false},
		{"a_server_error_is_the_python_text", func(v *bnVenue) { v.fault = ibVenueFault(ticker, "", "", 500) }, "Script returned error: Could not fetch spot price\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newBNDaemonFixture(t)
			f.v.optionMarkets(time.Now())
			f.v.set(func() { tc.setup(f.v) })
			f.writeChecks("go", nil, ibStrategy("ib-one", "wheel", "BTC", nil))
			cfg := f.seedLegs(map[string][]*OptionPosition{"ib-one": {ibLiveLeg("held", "BTC", 50000, -123)}})
			out, code := f.once()
			if code != 0 || !strings.Contains(out, tc.line) || strings.Contains(out, "transient script failure [ib-one]") != tc.soft {
				t.Errorf("exit %d, want the line %q and transient=%v\n%s", code, tc.line, tc.soft, out)
			}
			second := slices.Contains(ibRequests(f.v, ticker), "symbol=BTCUSD")
			if want := strings.HasPrefix(tc.name, "a_server"); second != want {
				t.Errorf("the second quote was sent=%v, want %v", second, want)
			}
			f.optionBook(cfg, "ib-one", func(s *StrategyState, _ []esTrade) {
				leg := s.OptionPositions["held"]
				if len(s.OptionPositions) != 1 || leg == nil || leg.CurrentValueUSD != -123 || !strings.Contains(leg.MarkError, "spot unavailable: BTC spot price is not positive") || s.Cash != 100000 {
					t.Errorf("the saved book changed: %v", ocBookSnapshot(s))
				}
			})
			f.noOptionChildren()
		})
	}

	t.Run("a_pause_ends_and_a_slow_quote_fails_alone", func(t *testing.T) {
		resetFailureTrackers(t)
		at := time.Date(2026, 11, 4, 13, 25, 0, 0, time.UTC)
		v, client := ibVenue(t, at)
		sc := ocSC("ib-pause", "ibkr", "BTC")
		sc.StrategyEngine = strategyEngineGo
		check := func(now time.Time) (bool, string) {
			client.budget.now = func() time.Time { return now }
			feed := ibPlan(now, client, []StrategyConfig{sc}, ibLegs(nil), nil)
			logger, buf := ocLogger(sc.ID)
			_, _, ok := runOptionsDecision(sc, "[]", nil, logger, feed)
			feed.ibFinish()
			return ok, buf.String()
		}
		v.set(func() { v.fault = ibVenueFault(ticker, "BTCUSDT", "", 429) })
		if ok, out := check(at); ok || !strings.Contains(out, "Could not fetch spot price: rate limited: the venue asked for a pause") {
			t.Errorf("a limited check: ok=%v\n%s", ok, out)
		}
		sent := len(v.goRequests())
		v.set(func() { v.fault = nil })
		if ok, out := check(at.Add(time.Second)); ok || !strings.Contains(out, "rate limited") || len(v.goRequests()) != sent {
			t.Errorf("a check in the pause: ok=%v after %d requests\n%s", ok, len(v.goRequests())-sent, out)
		}
		if ok, out := check(at.Add(5 * time.Minute)); !ok {
			t.Errorf("a check after the pause failed\n%s", out)
		}
		client.requestTimeout = 300 * time.Millisecond
		v.set(func() {
			v.fault = func(r bnRequest, _ http.ResponseWriter) bool {
				if r.Path == ticker {
					time.Sleep(600 * time.Millisecond)
				}
				return false
			}
		})
		if ok, out := check(at.Add(10 * time.Minute)); ok || !strings.Contains(out, "Script returned error: Could not fetch spot price\n") {
			t.Errorf("a check with slow quotes: ok=%v\n%s", ok, out)
		}
	})
}

func ibCaseSlowReadsHoldNothing(t *testing.T) {
	t.Run("a_stop_update_and_the_other_strategies_come_first", func(t *testing.T) {
		f := newBNDaemonFixture(t)
		f.buyMarket("A")
		f.v.optionMarkets(time.Now())
		stopSent := make(chan struct{})
		f.v.set(func() {
			f.v.fault = func(r bnRequest, _ http.ResponseWriter) bool {
				if strings.HasPrefix(r.Symbol, "BTC") || strings.HasPrefix(r.Symbol, "ETH") {
					select {
					case <-stopSent:
					case <-time.After(binanceUSBatchTimeout):
					}
				}
				return false
			}
		})
		v, cfg := f.liveStop(stopSent, nil, []map[string]any{ibStrategy("ib-btc", "wheel", "BTC", nil), ibStrategy("ib-eth", "wheel", "ETH", nil)}, bnStrategy("bn-buy", "sma_crossover", "A/USDT", nil))
		out, code := f.once()
		select {
		case <-stopSent:
		default:
			t.Errorf("no stop update reached the venue, sent %v", v.sentTypes())
		}
		if code != 0 || !strings.Contains(out, "[binanceus-options] quotes=2 windows=0 failed=0") || f.quantities(cfg)["bn-buy"] <= 0 {
			t.Errorf("exit %d, the stop update did not come before the options replies", code)
		}
		for _, id := range []string{"ib-btc", "ib-eth"} {
			f.optionBook(cfg, id, func(s *StrategyState, _ []esTrade) {
				if len(s.OptionPositions) != 1 {
					t.Errorf("%s did not use the replies: %v", id, ocBookSnapshot(s))
				}
			})
		}
		if t.Failed() {
			t.Logf("%s", out)
		}
	})

	t.Run("the_next_cycle_starts_on_time", func(t *testing.T) {
		f := newBNDaemonFixture(t)
		f.buyMarket("A")
		f.v.optionMarkets(time.Now())
		release := make(chan struct{})
		t.Cleanup(func() { close(release) })
		f.v.set(func() {
			f.v.fault = func(r bnRequest, _ http.ResponseWriter) bool {
				if strings.HasPrefix(r.Symbol, "BTC") {
					<-release
				}
				return false
			}
		})
		f.writeChecks("go", nil, ibStrategy("ib-slow", "wheel", "BTC", nil), ibStrategy("ib-fast", "wheel", "ETH", nil), bnStrategy("bn-hold", "hold", "A/USDT", nil))
		f.peerPartition("ib-fast")
		cfg := f.seedLegs(map[string][]*OptionPosition{"ib-slow": {ibLiveLeg("held", "BTC", 50000, -123)}, "ib-fast": {}})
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
		slow, fast := strings.Index(out, "[ib-slow]"), strings.Index(out, "[ib-fast]")
		if !strings.Contains(out, "Could not fetch spot price: "+errOptionWaitEnded.Error()) || fast < 0 || slow < fast {
			t.Errorf("the slow check did not fail alone and last (positions %d and %d)", slow, fast)
		}
		d.stop()
		f.optionBook(cfg, "ib-slow", func(s *StrategyState, _ []esTrade) {
			if leg := s.OptionPositions["held"]; len(s.OptionPositions) != 1 || leg.CurrentValueUSD != -123 || !strings.Contains(leg.MarkError, "spot unavailable: BTC spot price is not positive: ") {
				t.Errorf("the slow book: %v", ocBookSnapshot(s))
			}
		})
		f.optionBook(cfg, "ib-fast", func(s *StrategyState, _ []esTrade) {
			if len(s.OptionPositions) == 0 {
				t.Error("the fast strategy did not trade")
			}
		})
		if t.Failed() {
			t.Logf("%s", out)
		}
	})
}

func ibCaseOptionsSharedBundle(t *testing.T) {
	t.Parallel()
	f := newBNDaemonFixture(t)
	f.v.optionMarkets(time.Now())
	f.writeChecks("go", nil, ibStrategy("ib-go", "wheel", "BTC", nil), ibStrategy("ib-py", "wheel", "BTC", map[string]any{"strategy_engine": "python"}))
	cfg := f.seedLegs(map[string][]*OptionPosition{"ib-go": {ibLiveLeg("held-go", "BTC", 50000, -123)}, "ib-py": {ibLiveLeg("held-py", "BTC", 50000, -123)}})
	out, code := f.once()
	runs := f.childRuns()
	delete(runs, "probe")
	if want := map[string]int{"check_options.py": 1, "fetch_option_marks.py": 1, "check_regime.py": 1}; code != 0 || !maps.Equal(runs, want) {
		t.Errorf("exit %d, Python runs %v, want %v\n%s", code, runs, want, out)
	}
	for id, leg := range map[string]string{"ib-go": "held-go", "ib-py": "held-py"} {
		f.optionBook(cfg, id, func(s *StrategyState, _ []esTrade) {
			if p := s.OptionPositions[leg]; p == nil || p.MarkError != "" || p.CurrentValueUSD == -123 {
				t.Errorf("%s: book %v\n%s", id, ocBookSnapshot(s), out)
			}
		})
		if !slices.ContainsFunc(strings.Split(out, "\n"), func(line string) bool {
			return strings.Contains(line, "["+id+"]") && strings.Contains(line, "| regime=trending_")
		}) {
			t.Errorf("%s has no regime label\n%s", id, out)
		}
	}
}

func ibCaseOptionsProcessTrace(t *testing.T) {
	t.Parallel()
	f := newBNDaemonFixture(t)
	f.buyMarket("A")
	now := time.Now()
	f.v.optionMarkets(now)
	expired := ""
	for _, leg := range optionCompareLegs("BTC", 1, now.UTC()) {
		if leg.Op != optionLegOpMark {
			expired = leg.Expiry
		}
	}
	f.v.windows("BTC", ibWindow{expired, "USDT", nil})
	write := func(reads, engine string) {
		f.writeChecks(reads, nil, ibStrategy("ib-tr", "covered_calls", "BTC", map[string]any{"strategy_engine": engine, "theta_harvest": map[string]any{"enabled": false}}), ibStrategy("ib-py", "covered_calls", "ETH", map[string]any{"strategy_engine": "python"}))
	}
	write("go", "go")
	cfg := f.seedLegs(map[string][]*OptionPosition{"ib-tr": {ibLiveLeg("held", "BTC", 50000, -123), ibPyLeg("gone", "put", "sell", expired, 60000, 0.1, -50)}, "ib-py": {ibLiveLeg("held-py", "ETH", 2000, -10)}})
	d := f.start()
	cycles := func(out string) int { return strings.Count(out, "=== Cycle ") }
	next := func(what string) {
		t.Helper()
		n := cycles(d.output())
		d.waitLog(what, 90*time.Second, func(out string) bool { return cycles(out) >= n+2 })
	}
	reload := func(reads, engine string) {
		t.Helper()
		write(reads, engine)
		if err := d.cmd.Process.Signal(syscall.SIGHUP); err != nil {
			t.Fatal(err)
		}
	}
	engine := func(configured, running string) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/status", d.port), nil)
		req.Header.Set("Authorization", "Bearer fixture-status-token")
		resp, err := (&http.Client{Timeout: 60 * time.Second}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var body struct {
			Strategies map[string]struct {
				Engine *strategyEngineView `json:"strategy_engine"`
			} `json:"strategies"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if v := body.Strategies["ib-tr"].Engine; v == nil || v.Configured != configured || v.Running != running || v.GoErrors != 0 {
			t.Errorf("/status engine %+v, want %s running %s", v, configured, running)
		}
	}
	runs := func(underlying string) (checks, marks int) {
		for _, line := range strings.Split(f.launchLog(), "\n") {
			if strings.Contains(line, "--probe-only") {
				continue
			}
			if strings.Contains(line, "check_options.py") && strings.Contains(line, `"`+underlying+`"`) {
				checks++
			}
			if strings.Contains(line, "fetch_option_marks.py") {
				marks++
			}
		}
		return checks, marks
	}
	d.waitLog("two mixed cycles", 180*time.Second, func(out string) bool { return cycles(out) >= 3 })
	goChecks, goMarks := runs("BTC")
	pyChecks, _ := runs("ETH")
	if goChecks != 0 || pyChecks < 1 || goMarks > pyChecks {
		t.Fatalf("Python runs beside a Go strategy: BTC checks %d, ETH checks %d, marks %d\n%s", goChecks, pyChecks, goMarks, d.output())
	}
	engine("go", "go")

	reload("python", "go")
	d.waitLog("the refused reload", 30*time.Second, func(out string) bool { return strings.Contains(out, `"go" needs binanceus_client.reads "go"`) })
	next("a cycle after the refused reload")
	engine("go", "go")
	if checks, _ := runs("BTC"); checks != 0 {
		t.Fatalf("a refused reload started %d Python checks", checks)
	}

	reload("go", "python")
	d.waitLog("Python checks", 90*time.Second, func(string) bool { checks, _ := runs("BTC"); return checks >= 2 })
	engine("python", "python")
	reload("go", "go")
	next("the first Go cycles")
	before, _ := runs("BTC")
	next("later Go cycles")
	if after, _ := runs("BTC"); after != before {
		t.Fatalf("Python checks after the return to Go: %d, then %d", before, after)
	}
	engine("go", "go")
	d.stop()
	f.optionBook(cfg, "ib-tr", func(s *StrategyState, trades []esTrade) {
		held := s.OptionPositions["held"]
		settled := 0
		for _, tr := range trades {
			if strings.Contains(tr.details, "binanceus_spot_vwap_1530_1600_london spot_candle_close_vwap "+expired) {
				settled++
			}
		}
		if s.OptionPositions["gone"] != nil || settled != 1 || held == nil || held.Quantity != 1 || held.Strike != 50000 || held.EntryPremiumUSD != 123 || held.MarkError != "" || held.CurrentValueUSD == -123 {
			t.Errorf("after both reloads: settled %d times, book %v\n%s", settled, ocBookSnapshot(s), d.output())
		}
	})
}

func (f *bnDaemonFixture) launchLog() string {
	f.t.Helper()
	blob, err := os.ReadFile(f.launches)
	if err != nil && !os.IsNotExist(err) {
		f.t.Fatal(err)
	}
	return string(blob)
}

func ibCaseOptionsInspect(t *testing.T) {
	t.Parallel()
	f := newBNDaemonFixture(t)
	args := func(a ...any) map[string]any { return map[string]any{"args": a} }
	for _, tc := range []struct {
		name    string
		reads   string
		extra   map[string]any
		engine  string
		refused string
	}{
		{"no value", "go", map[string]any{"strategy_engine": nil}, "go", ""},
		{"no value with python prices", "python", map[string]any{"strategy_engine": nil}, "python", ""},
		{"no value with an unsupported argument", "go", map[string]any{"strategy_engine": nil, "args": []any{"wheel", "BTC", "[]", "--platform=ibkr"}}, "python", ""},
		{"go", "go", nil, "go", ""},
		{"split mode", "go", args("butterfly", "ETH", "--platform=ibkr", "--mode", "paper"), "go", ""},
		{"no mode", "go", args("butterfly", "ETH", "--platform=ibkr"), "go", ""},
		{"python prices", "python", nil, "", `"go" needs binanceus_client.reads "go"`},
		{"live", "go", args("wheel", "BTC", "--platform=ibkr", "--mode=live"), "", "live"},
		{"shadow", "go", map[string]any{"strategy_engine": "shadow"}, "", `"shadow" is refused for IBKR options`},
		{"unknown", "go", map[string]any{"strategy_engine": "rust"}, "", `"rust" is refused for IBKR options`},
		{"other script", "go", map[string]any{"script": "shared_scripts/check_price.py"}, "", "is not the built-in check"},
		{"third argument", "go", args("wheel", "BTC", "[]", "--platform=ibkr"), "", `argument "[]" is not supported`},
		{"other underlying", "go", args("wheel", "SOL", "--platform=ibkr"), "", `underlying "SOL" is not BTC or ETH`},
		{"deribit", "go", map[string]any{"platform": "deribit", "args": []any{"wheel", "BTC", "--platform=deribit"}}, "", "IBKR options and Binance US spot paper strategies only"},
	} {
		f.writeChecks(tc.reads, nil, ibStrategy("in-one", "wheel", "BTC", tc.extra))
		text, code := f.command("inspect", "--config", f.cfgPath, "in-one")
		doc, _ := f.command("inspect", "--config", f.cfgPath, "--json", "in-one")
		list, _ := f.command("strategy-eval", "--engines", f.cfgPath)
		doc, list = strings.ReplaceAll(doc, " ", ""), strings.ReplaceAll(list, " ", "")
		if tc.refused != "" {
			if code == 0 || !strings.Contains(text, tc.refused) {
				t.Errorf("%s: exit %d, want the refusal %q\n%s\n%s", tc.name, code, tc.refused, text, list)
			}
			continue
		}
		if code != 0 || !strings.Contains(doc, `"strategy_engine_effective":"`+tc.engine+`"`) || !strings.Contains(list, `"in-one":"`+tc.engine+`"`) || strings.Contains(text, "binanceus_reads:") != (tc.engine == "go") {
			t.Errorf("%s: exit %d, want %s\n%s\n%s\n%s", tc.name, code, tc.engine, text, doc, list)
		}
	}
}

func ibCaseCompareAndReplay(t *testing.T) {
	f := newBNDaemonFixture(t)
	now := time.Now()
	f.v.optionMarkets(now)
	f.v.series("BTCUSDT", "4h", ibCloses("4h", now, ibCross(100, 1)...))
	var ready []ibWindow
	for _, leg := range optionCompareLegs("BTC", 1, now.UTC()) {
		if leg.Op != optionLegOpMark {
			ready = append(ready, ibWindow{leg.Expiry, "USDT", nil})
		}
	}
	f.v.windows("BTC", ready...)
	f.writeChecks("python", nil, ibStrategy("cmp-ib", "wheel", "BTC", map[string]any{"strategy_engine": "python"}))
	capture := filepath.Join(f.dir, "capture.json")
	compare := []string{"binanceus-read-compare", "--config", f.cfgPath, "--checks"}
	summary := "equal=30 different=0 failed=0"
	out, code := f.command(append(slices.Clone(compare), "--capture", capture)...)
	for _, want := range []string{"EQUAL     regime:ibkr/BTC/4h", "EQUAL     cmp-ib:empty", "EQUAL     cmp-ib:spot", "EQUAL     all:butterfly:BTC:holding", "EQUAL     all:momentum_options:BTC:full", "EQUAL     marks:BTC",
		"quote BTC price=60000", "window BTC ", "largest_relative_difference=", summary} {
		if code != 0 || !strings.Contains(out, want) {
			t.Fatalf("equal options checks: exit %d, want %q\n%s", code, want, out)
		}
	}
	sent := func() int {
		f.v.mu.Lock()
		defer f.v.mu.Unlock()
		return len(f.v.requests)
	}
	before := sent()
	f.v.set(func() { f.v.last["BTCUSDT"] = `"1"` })
	if out, code = f.command(append(slices.Clone(compare), "--replay", capture)...); code != 0 || !strings.Contains(out, summary) || !strings.Contains(out, "quote BTC price=60000") || sent() != before {
		t.Fatalf("the replay: exit %d after %d venue requests\n%s", code, sent()-before, out)
	}
	f.v.set(func() { f.v.last["BTCUSDT"] = `"60000.00"` })
	env := f.env
	f.env = append(slices.Clone(env), "BN_TEST_CHANGE=1")
	if out, code = f.command(append(slices.Clone(compare), "--replay", capture)...); code != 1 || !strings.Contains(out, "DIFFERENT marks:BTC") {
		t.Fatalf("one changed candle: exit %d\n%s", code, out)
	}
	f.env = env
	f.v.set(func() { f.v.fault = ibVenueFault("/api/v3/ticker/24hr", "", "", 503) })
	if out, code = f.command(append(slices.Clone(compare), "--capture", capture)...); code != 1 || !strings.Contains(out, "FAILED    cmp-ib:empty both engines refuse: Could not fetch spot price") || strings.Contains(out, "DIFFERENT") {
		t.Fatalf("a failed quote: exit %d\n%s", code, out)
	}
	if out, code = f.command("binanceus-read-compare", "--config", f.cfgPath, "--replay", capture); code != 2 {
		t.Fatalf("--replay alone: exit %d\n%s", code, out)
	}
	f.writeChecks("python", nil, ibStrategy("cmp-dr", "wheel", "BTC", map[string]any{"strategy_engine": "python", "platform": "deribit", "args": []any{"wheel", "BTC", "--platform=deribit"}}))
	if out, code = f.command(compare...); code != 2 {
		t.Fatalf("a config with nothing to compare: exit %d\n%s", code, out)
	}
}
