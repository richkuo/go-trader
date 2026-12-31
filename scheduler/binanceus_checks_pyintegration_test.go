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
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"trading-scheduler/strategyengine"
)

type bnCheckScene struct {
	name      string
	timeframe string
	offset    time.Duration
	rc        *RegimeConfig
	bars      map[string]int
	pairGap   int
	outage    bool
	seed      int
}

const (
	bnPrimary = "BTC/USDT"
	bnPairA   = "ETH/USDT"
	bnPairB   = "SOL/USDT"
)

func bnSpotCases(t *testing.T, scene bnCheckScene, last float64) []spotCheckCase {
	t.Helper()
	ref := func(name string, params map[string]interface{}) *StrategyRef {
		return &StrategyRef{Name: name, Params: params}
	}
	tiers := []interface{}{map[string]interface{}{"atr_multiple": 0.5, "close_fraction": 0.4}, map[string]interface{}{"atr_multiple": 1.5, "close_fraction": 1.0}}
	closes := []*StrategyRef{nil, ref("tiered_tp_atr", nil), ref("tiered_tp_atr_live", map[string]interface{}{"tp_tiers": tiers, "atr_source": "live"}), ref("avwap_stop", nil),
		ref("rsi", map[string]interface{}{"period": 9.0}), ref("atr_stop", map[string]interface{}{"atr_mult": 0.6, "atr_source": "live"}),
		ref("tiered_tp_atr_regime", map[string]interface{}{"use_defaults": true}), ref("tiered_tp_atr_live_regime", map[string]interface{}{"use_defaults": true}), ref("tiered_tp_pct", nil)}
	catalog, err := strategyengine.DefaultCatalog()
	if err != nil {
		t.Fatal(err)
	}
	var out []spotCheckCase
	n := scene.seed
	add := func(name string, extra ...string) {
		for _, side := range []string{"", "long"} {
			n++
			sc := StrategyConfig{ID: fmt.Sprintf("s%d-%s-%d", scene.seed, name, n), Type: "spot", Platform: "binanceus", Script: spotCheckScript, StrategyEngine: strategyEngineGo,
				Args: append([]string{name, bnPrimary, scene.timeframe}, extra...), HTFFilter: n%2 == 0, ClosedBarDecisions: n%3 == 0, CloseStrategy: closes[n%len(closes)],
				RegimeOverrideAllowed: scene.rc != nil && n%4 == 1}
			if n%5 < 3 {
				sc.Args = append(sc.Args, "--mode=paper")
			}
			if n%7 == 0 {
				sc.Args[0], sc.OpenStrategy = "hold", StrategyRef{Name: name}
			}
			c := spotCheckCase{id: sc.ID, sc: sc, atr: []string{ATRMethodSimple, ATRMethodWilder}[n%2]}
			if side != "" {
				cost := last * (1 - 0.01*float64(n%5-1))
				c.pos = PositionCtx{Side: side, AvgCost: cost, Quantity: 1.25, InitialQuantity: 1.25 + float64(n%3), EntryATR: last * 0.01 * float64(min(1, n%11)), RiskAnchorPrice: cost,
					Regime: []string{"trending_up", "ranging", "trending_down_clean"}[n%3]}
			}
			if why := strategyEngineSpotUnsupported(sc, scene.rc); why != "" {
				t.Fatalf("%s: %s", sc.ID, why)
			}
			out = append(out, c)
		}
	}
	for _, name := range catalog.Names(strategyengine.KindOpen) {
		if entry, err := catalog.Entry(strategyengine.KindOpen, name); err != nil || !entry.SupportsPlatform("spot") {
			continue
		}
		add(name)
		if name == pairsSpreadStrategyName {
			for range 3 {
				add(name, bnPairA)
				add(name, bnPairB)
			}
		}
	}
	return out
}

type bnBook struct {
	Trades    int
	Cash      float64
	Positions map[string]map[string]any
	History   []map[string]any
}

func bnBookResult(t *testing.T, c spotCheckCase, rc *RegimeConfig, result SpotResult) bnBook {
	t.Helper()
	s := NewStrategyState(c.sc)
	s.Cash = 1000
	if c.pos.Side != "" {
		s.Positions[bnPrimary] = &Position{Symbol: bnPrimary, TradePositionID: "seed", Quantity: c.pos.Quantity, InitialQuantity: c.pos.InitialQuantity, AvgCost: c.pos.AvgCost, Side: c.pos.Side,
			OwnerStrategyID: c.sc.ID, EntryATR: c.pos.EntryATR, RiskAnchorPrice: c.pos.RiskAnchorPrice, Regime: c.pos.Regime, OpenedAt: time.Now().UTC().Add(-time.Hour)}
	}
	regime := globalRegimeStore.PayloadForStrategy(c.sc, rc)
	result.Regime = &regime
	trades, _ := executeSpotResult(c.sc, s, nil, &result, "", result.Price, rc, &Config{Regime: rc, ATRMethod: c.atr}, HurstGateDecision{}, silentStrategyLogger(c.sc.ID))
	out := bnBook{Trades: trades, Cash: s.Cash, Positions: map[string]map[string]any{}}
	for symbol, p := range s.Positions {
		out.Positions[symbol] = map[string]any{"qty": p.Quantity, "initial": p.InitialQuantity, "cost": p.AvgCost, "side": p.Side, "atr": p.EntryATR, "anchor": p.RiskAnchorPrice, "regime": p.Regime, "windows": p.RegimeWindows}
	}
	for _, tr := range s.TradeHistory {
		out.History = append(out.History, map[string]any{"side": tr.Side, "qty": tr.Quantity, "px": tr.Price, "value": tr.Value, "close": tr.IsClose, "pnl": tr.RealizedPnL, "fee": tr.ExchangeFee})
	}
	return out
}

func bnCaseChecksMatchPython(t *testing.T) {
	composite := RegimeWindowSpec{Classifier: "composite", Period: 30}
	adx := &RegimeConfig{Enabled: true, Period: 14, ADXThreshold: 22}
	windows := &RegimeConfig{Enabled: true, Timeframe: "4h", Windows: RegimeWindowsMap{"medium": composite, "short": {Classifier: "adx", Period: 10, ADXThreshold: 25}}}
	scenes := []bnCheckScene{
		{name: "ordinary", timeframe: "1h", offset: 13*time.Hour + 25*time.Minute},
		{name: "on a boundary", timeframe: "15m", offset: 16 * time.Hour, rc: adx},
		{name: "separate regime timeframe", timeframe: "1h", offset: 9*time.Hour + time.Minute, rc: windows},
		{name: "regime outage", timeframe: "1h", offset: 7*time.Hour + 40*time.Minute, rc: windows, bars: map[string]int{"4h": 40}, outage: true},
		{name: "short closed history", timeframe: "1h", offset: 5*time.Hour + 30*time.Minute, rc: adx, bars: map[string]int{"1h": 30}},
		{name: "short current history", timeframe: "1h", offset: 5*time.Hour + 30*time.Minute, bars: map[string]int{"1h": 29}},
		{name: "pair gap", timeframe: "4h", offset: 3 * time.Hour, pairGap: 2},
		{name: "five minutes", timeframe: "5m", offset: 11*time.Hour + 2*time.Minute, rc: adx},
		{name: "older pair gap", timeframe: "30m", offset: 22 * time.Hour, pairGap: 60},
	}
	v := newBNVenue(t)
	for _, base := range []string{"BTC", "ETH", "SOL"} {
		v.market(base, "USDT", "TRADING", `"100"`)
	}
	bnPythonEnv(t, v)
	client := useBinanceUSReads(t, binanceUSReadsGo, v.srv.URL)
	if _, _, err := client.fetchPrices(t.Context(), []string{bnPrimary}, venueRequestTrading); err != nil {
		t.Fatal(err)
	}
	compared, seen := map[string]int{}, map[string]int{}
	for i, scene := range scenes {
		scene.seed = 1000*i + 5*i
		now := time.UnixMilli(1_790_000_000_000 / 86_400_000 * 86_400_000).UTC().Add(scene.offset)
		client.budget.now = func() time.Time { return now }
		var last float64
		for k, id := range []string{"BTCUSDT", "ETHUSDT", "SOLUSDT"} {
			for j, interval := range []string{"5m", "15m", "30m", "1h", "4h", "1d"} {
				count := 260
				if n, ok := scene.bars[interval]; ok {
					count = n
				}
				rows := bnSeries(int64(100*i+10*k+j+1), interval, now, count, 100*float64(k+1))
				if interval == scene.timeframe && k == 0 {
					fmt.Sscan(rows[count-1][4].(string), &last)
				}
				if interval == scene.timeframe && k > 0 && scene.pairGap > 0 {
					rows = slices.Delete(rows, count-scene.pairGap, count-scene.pairGap+1)
				}
				v.series(id, interval, rows)
			}
		}
		cases := bnSpotCases(t, scene, last)
		overrides := map[string]regimeOverrideView{}
		var scs []StrategyConfig
		var needs []candleNeed
		for n, c := range cases {
			scs, needs = append(scs, c.sc), append(needs, spotCandleNeeds(c.sc, scene.rc).needs()...)
			if c.sc.RegimeOverrideAllowed {
				overrides[c.sc.ID] = regimeOverrideView{StrategyID: c.sc.ID, Status: regimeOverrideViewActive, Label: "trending_down", Revision: int64(n + 1), Windows: []string{"default", "medium"}}
			}
		}
		globalRegimeOverrides.publish(overrides, time.Now())
		t.Cleanup(func() { globalRegimeOverrides.publish(nil, time.Now()) })
		bundles := collectRegimeBundleRequests(scs, scene.rc)
		runnable := map[regimeBundleKey]bool{}
		for k := range bundles {
			bundles[k].ClosedHistory = true
			runnable[bundles[k].Key], needs = true, append(needs, spotBundleNeed(bundles[k]))
			if got := regimeBundleEngine(bundles[k], scs, scene.rc, nil); got != strategyEngineGo {
				t.Fatalf("%s: the bundle runs on %s", scene.name, got)
			}
		}
		feed := &marketFeedContext{}
		feed.readSpotCandles(needs, 1)
		feed.spot.candles.finish()

		var replays []spotReplayCase
		engineBundles := make([]*RegimeBundle, len(bundles))
		gen := globalRegimeStore.beginPopulation(now, nil, bundles, runnable)
		for k, req := range bundles {
			var err error
			if engineBundles[k], err = runRegimeBundleEngine(req, feed.spot, now); err != nil {
				t.Fatalf("%s: %v", scene.name, err)
			}
			stored := engineBundles[k]
			if scene.outage {
				stored = &RegimeBundle{Key: req.Key, Err: "outage", At: now}
			}
			globalRegimeStore.set(stored, gen)
			replays = append(replays, spotReplayCase{"regime:" + req.Key.String(), spotReplayRegime, regimeBundleCheckArgs(req)})
		}
		globalRegimeStore.finish(gen)
		for _, c := range cases {
			replay, err := c.replay(scene.rc)
			if err != nil {
				t.Fatal(err)
			}
			replays = append(replays, replay)
		}
		python, err := runSpotReplay(now.UnixMilli(), nil, replays)
		if err != nil {
			t.Fatalf("%s: %v", scene.name, err)
		}
		for k, req := range bundles {
			if engineBundles[k].History == nil || engineBundles[k].History.Closed == nil {
				t.Errorf("%s: the Go bundle proves no closed bar: %+v", scene.name, engineBundles[k].History)
			}
			if got := compareSpotBundle(req, engineBundles[k], nil, python[replays[k].ID], now); got.verdict != compareVerdictEqual {
				t.Errorf("%s: regime bundle: %+v", scene.name, got)
			}
			seen["bundle"]++
		}
		for _, c := range cases {
			name := effectiveOpenStrategy(c.sc)
			reply := python[c.id]
			got, engine := c.compare(scene.rc, feed, reply)
			if failure := reply.failure(); failure != "" {
				if _, _, err := runSpotEngineCheck(c.sc, c.pos, scene.rc, c.atr, feed); err == nil || err.Error() != failure {
					t.Errorf("%s %s: Python error %q, Go %v\n%s", scene.name, c.id, failure, err, reply.Stderr)
				}
				seen["error"]++
				continue
			}
			if got.verdict != compareVerdictEqual {
				t.Errorf("%s %s %v: %+v", scene.name, c.id, c.sc.Args, got)
				continue
			}
			var decoded SpotResult
			if err := json.Unmarshal([]byte(reply.Stdout), &decoded); err != nil {
				t.Fatal(err)
			}
			compared[name]++
			books := [2]bnBook{bnBookResult(t, c, scene.rc, decoded), bnBookResult(t, c, scene.rc, *engine)}
			if differences, err := engineDocumentDifferences(books[0], books[1]); err != nil || len(differences) > 0 {
				t.Errorf("%s %s: the booked results differ: %v %v", scene.name, c.id, differences, err)
			}
			bnCountKinds(seen, c, scene, decoded, books[0])
		}
	}
	catalog, _ := strategyengine.DefaultCatalog()
	for _, name := range catalog.Names(strategyengine.KindOpen) {
		if entry, _ := catalog.Entry(strategyengine.KindOpen, name); entry.SupportsPlatform("spot") && compared[name] == 0 {
			t.Errorf("no result of %s was compared", name)
		}
	}
	t.Logf("strategies=%d kinds=%v", len(compared), seen)
	for _, kind := range []string{"bundle", "error", "closed", "held", "boundary", "partial close", "full close", "buy", "sell", "booked open", "booked close", "override", "decision regime",
		"htf ok", "htf unavailable", "htf not_evaluated", "wilder", "simple", "implicit mode no_edge", "label", "pair ETH/USDT", "pair SOL/USDT", "pair closed", "pair omitted", "pair held", "empty injection", "strategy as close"} {
		if seen[kind] == 0 {
			t.Errorf("no compared case covers %s", kind)
		}
	}
}

func bnCountKinds(seen map[string]int, c spotCheckCase, scene bnCheckScene, r SpotResult, book bnBook) {
	add := func(ok bool, kind string) {
		if ok {
			seen[kind]++
		}
	}
	args, _ := parseSpotCheckArgs(c.sc.Args)
	name := effectiveOpenStrategy(c.sc)
	entry, _ := func() (*strategyengine.Entry, error) {
		catalog, _ := strategyengine.DefaultCatalog()
		return catalog.Entry(strategyengine.KindOpen, name)
	}()
	held := r.ClosedBar != nil && r.ClosedBar.Held
	add(r.ClosedBar != nil && !held, "closed")
	add(held, "held")
	add(held && name == pairsSpreadStrategyName && strings.Contains(r.ClosedBar.HoldReason, "paired frame"), "pair held")
	add(r.ClosedBar != nil && !held && r.ClosedBar.CutoffMs == r.ClosedBar.DecisionBoundaryMs, "boundary")
	add(r.CloseFraction > 0 && r.CloseFraction < 1, "partial close")
	add(r.CloseFraction == 1, "full close")
	add(r.Signal > 0, "buy")
	add(r.Signal < 0, "sell")
	add(book.Trades > 0 && c.pos.Side == "", "booked open")
	add(book.Trades > 0 && c.pos.Side != "" && r.CloseFraction > 0, "booked close")
	add(r.RegimeOverride != nil && len(r.RegimeOverride.Applied) > 0, "override")
	add(r.DecisionRegime != nil, "decision regime")
	if r.HTFFilter != nil {
		seen["htf "+r.HTFFilter.Status]++
	}
	seen[c.atr]++
	add(len(c.sc.Args) == 3 && entry != nil && entry.EdgeStatus == edgeStatusNoEdge, "implicit mode no_edge")
	add(len(r.IndicatorLabels) > 0, "label")
	add(name == pairsSpreadStrategyName && args.pair == "", "pair omitted")
	add(name == pairsSpreadStrategyName && args.pair != "" && r.ClosedBar != nil && !held, "pair closed")
	add(name == pairsSpreadStrategyName && args.pair != "", "pair "+args.pair)
	add(scene.outage, "empty injection")
	add(c.sc.CloseStrategy != nil && c.sc.CloseStrategy.Name == "rsi", "strategy as close")
}

func bnCandleRequests(v *bnVenue) []string {
	var out []string
	for _, r := range v.goRequests() {
		if r.Path == "/api/v3/klines" {
			out = append(out, r.Query)
		}
	}
	slices.Sort(out)
	return out
}

func bnCaseCandleReads(t *testing.T) {
	setup := func(t *testing.T) (*bnVenue, *binanceUSClient, time.Time) {
		v := newBNVenue(t)
		for _, base := range []string{"BTC", "ETH", "SOL"} {
			v.market(base, "USDT", "TRADING", `"100"`)
		}
		c := useBinanceUSReads(t, binanceUSReadsGo, v.srv.URL)
		now := time.Now().UTC()
		for i, id := range []string{"BTCUSDT", "ETHUSDT", "SOLUSDT"} {
			for j, interval := range []string{"1h", "4h"} {
				v.series(id, interval, bnSeries(int64(10*i+j+1), interval, now, 1100, 100))
			}
		}
		if got, err := currentBinanceUSReadSelection().FetchPrices([]string{"BTC/USDT"}, venueRequestTrading); err != nil || len(got) != 1 {
			t.Fatalf("the first price batch: %v %v", got, err)
		}
		return v, c, now
	}
	cycle := func(c *binanceUSClient, needs ...candleNeed) *candleCycle {
		feed := &marketFeedContext{}
		feed.readSpotCandles(needs, 1)
		return feed.spot.candles
	}
	need := func(symbol, timeframe string, rows, rank int) candleNeed {
		return candleNeed{symbol, timeframe, rows, rank}
	}

	t.Run("one_request_per_key_serves_every_length", func(t *testing.T) {
		v, c, _ := setup(t)
		cy := cycle(c, need("BTC/USDT", "1h", 200, 0), need("BTCUSDT", "1h", 261, 2), need("BTC/USDT", "4h", 60, 1), need("ETH/USDT", "1h", 1500, 0), need("NONE/USDT", "1h", 200, 0))
		var readers sync.WaitGroup
		for range 8 {
			readers.Go(func() {
				for _, want := range []struct {
					symbol, id, timeframe string
					ask, get              int
				}{{"BTC/USDT", "BTCUSDT", "1h", 200, 200}, {"BTCUSDT", "BTCUSDT", "1h", 261, 261}, {"BTC/USDT", "BTCUSDT", "4h", 60, 60}, {"ETH/USDT", "ETHUSDT", "1h", 1500, 1000}} {
					key, rows, err := cy.rows(want.symbol, want.timeframe, want.ask)
					sent := v.candles[want.id+"|"+want.timeframe]
					if err != nil || len(rows) != want.get || key.Symbol != want.id || key.Timeframe != want.timeframe || key.Namespace != candleNamespaceSpot {
						t.Errorf("%+v: key %+v, %d rows, %v", want, key, len(rows), err)
						continue
					}
					for i, row := range rows {
						if raw := sent[len(sent)-want.get+i]; row.OpenMs != raw[0].(int64) || strconv.FormatFloat(row.Cells[4], 'f', 5, 64) != raw[4].(string) {
							t.Errorf("%+v: row %d is %+v, the venue sent %v", want, i, row, raw)
							return
						}
					}
				}
			})
		}
		readers.Wait()
		for _, ask := range []candleNeed{need("SOL/USDT", "1h", 10, 0), need("BTC/USDT", "1d", 10, 0), need("BTC/USDT", "4h", 61, 0)} {
			if _, _, err := cy.rows(ask.Symbol, ask.Timeframe, ask.Rows); err == nil || !strings.Contains(err.Error(), "outside the read plan") {
				t.Errorf("an unplanned read %+v: %v", ask, err)
			}
		}
		if _, _, err := cy.rows("NONE/USDT", "1h", 200); err == nil || !strings.Contains(err.Error(), "lists no market NONE/USDT") {
			t.Errorf("a market that is not listed: %v", err)
		}
		cy.finish()
		want := []string{"interval=1h&limit=1000&symbol=ETHUSDT", "interval=1h&limit=261&symbol=BTCUSDT", "interval=4h&limit=60&symbol=BTCUSDT"}
		if got := bnCandleRequests(v); !slices.Equal(got, want) {
			t.Fatalf("candle requests %v, want %v", got, want)
		}
	})

	t.Run("defects_reach_only_the_readers_of_those_rows", func(t *testing.T) {
		v, c, now := setup(t)
		for name, tc := range map[string]struct {
			spoil func(rows [][]any)
			want  string
		}{
			"shape":     {func(rows [][]any) { rows[100] = rows[100][:4] }, "another shape"},
			"no number": {func(rows [][]any) { rows[100][2] = "NaN" }, "high value that is not a finite number"},
			"null":      {func(rows [][]any) { rows[100][5] = nil }, "volume value that is not a finite number"},
			"repeated":  {func(rows [][]any) { rows[100][0] = rows[99][0] }, "repeats an opening time"},
			"no time":   {func(rows [][]any) { rows[100][0] = "soon" }, "no usable opening time"},
		} {
			rows := bnSeries(7, "1h", now, 261, 100)
			tc.spoil(rows)
			v.series("BTCUSDT", "1h", rows)
			cy := cycle(c, need("BTC/USDT", "1h", 261, 0))
			if _, got, err := cy.rows("BTC/USDT", "1h", 150); err != nil || len(got) != 150 {
				t.Errorf("%s: a reader of newer rows failed: %d rows, %v", name, len(got), err)
			}
			if _, _, err := cy.rows("BTC/USDT", "1h", 261); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("%s: a reader of the bad row: %v, want %q", name, err, tc.want)
			}
		}
		future := bnSeries(7, "1h", now.Add(3*time.Hour), 100, 100)
		v.series("BTCUSDT", "1h", future)
		if _, _, err := cycle(c, need("BTC/USDT", "1h", 100, 0)).rows("BTC/USDT", "1h", 100); err == nil || !strings.Contains(err.Error(), "opens after the reply arrived") {
			t.Errorf("a candle from the future: %v", err)
		}
		v.series("BTCUSDT", "1h", [][]any{})
		if _, got, err := cycle(c, need("BTC/USDT", "1h", 100, 0)).rows("BTC/USDT", "1h", 100); err != nil || len(got) != 0 {
			t.Errorf("an empty reply: %v %v", got, err)
		}
		for _, bad := range []string{`{"code":0}`, `null`, `[[1,2`} {
			v.set(func() {
				v.fault = func(r bnRequest, w http.ResponseWriter) bool { fmt.Fprint(w, bad); return true }
			})
			if _, _, err := cycle(c, need("BTC/USDT", "1h", 100, 0)).rows("BTC/USDT", "1h", 100); err == nil || !strings.Contains(err.Error(), "malformed reply") {
				t.Errorf("the reply %s: %v", bad, err)
			}
		}
	})

	t.Run("one_missing_interval_is_fresh_and_two_are_stale", func(t *testing.T) {
		v, c, now := setup(t)
		open := now.Truncate(time.Hour)
		for missing, fresh := range map[int]bool{0: true, 1: true, 2: false} {
			v.series("BTCUSDT", "1h", bnSeries(3, "1h", open.Add(-time.Duration(missing)*time.Hour), 50, 100))
			c.budget.now = func() time.Time { return open.Add(time.Minute) }
			_, _, err := cycle(c, need("BTC/USDT", "1h", 50, 0)).rows("BTC/USDT", "1h", 50)
			if (err == nil) != fresh || err != nil && !strings.Contains(err.Error(), "stale candles") {
				t.Errorf("%d missing intervals: %v", missing, err)
			}
		}
	})

	t.Run("a_reply_after_the_seal_changes_nothing", func(t *testing.T) {
		v, c, now := setup(t)
		c.batchTimeout = 400 * time.Millisecond
		held, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		v.set(func() {
			v.fault = func(r bnRequest, w http.ResponseWriter) bool {
				if r.Symbol == "BTCUSDT" && r.Path == "/api/v3/klines" {
					first := false
					once.Do(func() { first = true })
					if first {
						close(held)
						<-release
					}
				}
				return false
			}
		})
		started := time.Now()
		late := cycle(c, need("BTC/USDT", "1h", 200, 0), need("ETH/USDT", "1h", 200, 0))
		<-held
		if _, got, err := late.rows("ETH/USDT", "1h", 200); err != nil || len(got) != 200 {
			t.Fatalf("a key beside the late one: %d rows, %v", len(got), err)
		}
		_, _, err := late.rows("BTC/USDT", "1h", 200)
		if !errors.Is(err, errCandleDeadline) || time.Since(started) > 5*time.Second {
			t.Fatalf("a late reply after %s: %v", time.Since(started), err)
		}
		late.finish()
		fresh := bnSeries(77, "1h", now, 200, 500)
		v.series("BTCUSDT", "1h", fresh)
		c.batchTimeout = binanceUSBatchTimeout
		next := cycle(c, need("BTC/USDT", "1h", 200, 0))
		close(release)
		if late.store(late.names[candleName{"BTC/USDT", "1h"}], []candleRow{{OpenMs: 1}}, nil) {
			t.Fatal("a sealed key took a reply")
		}
		if _, rows, err := late.rows("BTC/USDT", "1h", 200); !errors.Is(err, errCandleDeadline) {
			t.Fatalf("the sealed key changed: %d rows, %v", len(rows), err)
		}
		if _, rows, err := next.rows("BTC/USDT", "1h", 200); err != nil || len(rows) != 200 || strconv.FormatFloat(rows[199].Cells[4], 'f', 5, 64) != fresh[199][4].(string) {
			t.Fatalf("the next cycle: %d rows, %v", len(rows), err)
		}
	})

	t.Run("candles_leave_two_price_batches", func(t *testing.T) {
		v, c, _ := setup(t)
		prices := []string{"BTC/USDT", "ETH/USDT", "SOL/USDT"}
		v.set(func() { v.limit = 60 })
		c.budget.setLimit(60)
		var needs []candleNeed
		for i, tf := range []string{"1h", "4h", "1m", "3m", "5m", "15m", "30m", "2h", "6h", "8h", "12h", "1d"} {
			for _, symbol := range prices {
				needs = append(needs, need(symbol, tf, 50, min(i, 2)))
			}
		}
		feed := &marketFeedContext{}
		feed.readSpotCandles(needs, len(prices))
		cy := feed.spot.candles
		cy.finish()
		ok, refused := 0, 0
		for _, e := range cy.entries {
			switch {
			case e.err == nil:
				ok++
			case strings.Contains(e.err.Error(), "budget is used up for candle reads"):
				refused++
				if e.rank == candleRankSignal {
					t.Errorf("a signal key failed before a bundle key: %s", e.key.String())
				}
			default:
				t.Errorf("%s: %v", e.key.String(), e.err)
			}
		}
		if want := 60 - (20 + 2*len(prices)) - 21; ok != want || refused != len(needs)-want {
			t.Fatalf("%d keys were read and %d refused, want %d read", ok, refused, want)
		}
		for range 2 {
			if got, err := currentBinanceUSReadSelection().FetchPrices(prices, venueRequestTrading); err != nil || len(got) != len(prices) {
				t.Fatalf("a full price batch after the candles: %v %v", got, err)
			}
		}
	})

	t.Run("a_required_proxy_carries_every_request", func(t *testing.T) {
		v, c, _ := setup(t)
		c.base = "http://venue.binanceus.test"
		proxy := startEgressTestProxy(t, "http", "", "", strings.TrimPrefix(v.srv.URL, "http://"), nil)
		installTestEgress(t, proxy.url("127.0.0.1"), nil, nil)
		before := len(v.goRequests())
		cy := cycle(c, need("BTC/USDT", "1h", 200, 0), need("ETH/USDT", "4h", 200, 1))
		cy.finish()
		if _, _, err := cy.rows("BTC/USDT", "1h", 200); err != nil {
			t.Fatalf("through the proxy: %v", err)
		}
		if n := len(v.goRequests()) - before; n != 2 {
			t.Fatalf("%d requests reached the venue, want 2", n)
		}
		installTestEgress(t, "http://127.0.0.1:1", nil, nil)
		before = len(v.goRequests())
		if _, _, err := cycle(c, need("BTC/USDT", "1h", 200, 0)).rows("BTC/USDT", "1h", 200); err == nil || !strings.Contains(err.Error(), "proxy") || len(v.goRequests()) != before {
			t.Fatalf("a read with a failed proxy: %v after %d venue requests", err, len(v.goRequests())-before)
		}
	})

	t.Run("options_join_the_cycle", ibCaseOptionReads)
}

func bnStrategy(id, name, symbol string, extra map[string]any) map[string]any {
	sc := map[string]any{"id": id, "type": "spot", "platform": "binanceus", "script": spotCheckScript, "args": []any{name, symbol, "1h", "--mode=paper"},
		"capital": 1000, "max_drawdown_pct": 90, "strategy_engine": "go"}
	maps.Copy(sc, extra)
	return sc
}

func (f *bnDaemonFixture) writeChecks(reads string, regime any, strategies ...map[string]any) {
	f.t.Helper()
	doc := map[string]any{"config_version": CurrentConfigVersion, "interval_seconds": 5, "db_file": filepath.Join(f.dir, "state.db"),
		"log_dir": filepath.Join(f.dir, "logs"), "log_level": "debug", "auto_update": "off", "status_token": "fixture-status-token", "strategies": strategies,
		"binanceus_client": map[string]any{"reads": reads}}
	if regime != nil {
		doc["regime"] = regime
	}
	blob, err := json.Marshal(doc)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(f.cfgPath, blob, 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *bnDaemonFixture) once() (string, int) {
	return f.command("--config", f.cfgPath, "--once", "--status-port", strconv.Itoa(htfITFreePort(f.t)))
}

func (f *bnDaemonFixture) childRuns() map[string]int {
	f.t.Helper()
	blob, err := os.ReadFile(f.launches)
	if err != nil && !os.IsNotExist(err) {
		f.t.Fatal(err)
	}
	out := map[string]int{}
	for _, line := range strings.Split(string(blob), "\n") {
		if strings.Contains(line, "--probe-only") {
			out["probe"]++
			continue
		}
		for _, script := range []string{"check_strategy.py", "check_price.py", "check_regime.py", "check_options.py", "fetch_option_marks.py"} {
			if strings.Contains(line, script) {
				out[script]++
			}
		}
	}
	return out
}

func bnBuyRows(interval string, now time.Time, count int) [][]any {
	step := candleBoundaryMs(0, interval, 1)
	last := now.UnixMilli() / step * step
	text := func(v float64) string { return strconv.FormatFloat(v, 'f', 5, 64) }
	rows := make([][]any, 0, count)
	for i := range count {
		px := 103 - 0.01*float64(i)
		if i == count-1 {
			px = 120
		}
		at := last - int64(count-1-i)*step
		rows = append(rows, []any{at, text(px), text(px + 0.2), text(px - 0.2), text(px), "10.0", at + step - 1, "1.0", 9, "0.5", "0.5", "0"})
	}
	return rows
}

func (f *bnDaemonFixture) buyMarket(base string) {
	f.v.market(base, "USDT", "TRADING", `"120"`)
	for _, interval := range []string{"1h", "4h", "1d"} {
		f.v.series(base+"USDT", interval, bnBuyRows(interval, time.Now(), 300))
	}
}

func bnTakeProfit(extra map[string]any) map[string]any {
	out := map[string]any{"close_strategy": map[string]any{"name": "tiered_tp_pct", "params": map[string]any{
		"tp_tiers": []any{map[string]any{"profit_pct": 0.05, "close_fraction": 0.5}, map[string]any{"profit_pct": 0.9, "close_fraction": 1.0}}}}}
	maps.Copy(out, extra)
	return out
}

func (f *bnDaemonFixture) seedLongs(symbols map[string]string) *Config {
	f.t.Helper()
	cfg, err := LoadConfig(f.cfgPath)
	if err != nil {
		f.t.Fatal(err)
	}
	env := openEntryTestEnv(f.t, cfg)
	opened := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	for id, symbol := range symbols {
		s := env.strat(id)
		s.Cash = 900
		s.Positions[symbol] = &Position{Symbol: symbol, TradePositionID: "seed-" + id, Quantity: 1, InitialQuantity: 1, AvgCost: 100, Side: "long", OwnerStrategyID: id, StopLossTriggerPx: 80, EntryATR: 2, RiskAnchorPrice: 100, OpenedAt: opened}
		s.TradeHistory = append(s.TradeHistory, Trade{Timestamp: opened, StrategyID: id, Symbol: symbol, PositionID: "seed-" + id, Side: "buy", Quantity: 1, Price: 100, Value: 100, TradeType: "spot"})
	}
	env.saveAll()
	env.store.Close()
	return cfg
}

func (f *bnDaemonFixture) quantities(cfg *Config) map[string]float64 {
	f.t.Helper()
	env := openEntryTestEnv(f.t, cfg)
	defer env.store.Close()
	out := map[string]float64{}
	for _, sc := range cfg.Strategies {
		out[sc.ID] = 0
		for _, p := range env.strat(sc.ID).Positions {
			out[sc.ID] += p.Quantity
		}
	}
	return out
}

func bnCaseCheckFaults(t *testing.T) {
	fault := func(symbol, interval string, reply func(http.ResponseWriter)) func(bnRequest, http.ResponseWriter) bool {
		return func(r bnRequest, w http.ResponseWriter) bool {
			if r.Path != "/api/v3/klines" || r.Symbol != symbol || !strings.Contains(r.Query, "interval="+interval+"&") {
				return false
			}
			reply(w)
			return true
		}
	}
	status := func(code int) func(http.ResponseWriter) { return func(w http.ResponseWriter) { w.WriteHeader(code) } }
	noChildren := func(t *testing.T, f *bnDaemonFixture) {
		t.Helper()
		if runs := f.childRuns(); runs["probe"] == 0 || runs["check_strategy.py"]+runs["check_price.py"]+runs["check_regime.py"] != 0 {
			t.Errorf("Python runs beside the Go checks: %v", runs)
		}
	}
	const (
		untouched = "untouched"
		bought    = "bought"
		halved    = "halved"
	)
	compare := func(t *testing.T, f *bnDaemonFixture, cfg *Config, want map[string]string, long map[string]string, out string) {
		t.Helper()
		got := f.quantities(cfg)
		for id, expect := range want {
			_, seeded := long[id]
			state := untouched
			switch q := got[id]; {
			case seeded && q == 0.5:
				state = halved
			case !seeded && q > 0:
				state = bought
			case seeded && q != 1:
				state = fmt.Sprintf("quantity %v", q)
			}
			if state != expect {
				t.Errorf("%s: the saved book is %s, want %s", id, state, expect)
			}
		}
		if t.Failed() {
			t.Logf("%s", out)
		}
	}

	t.Run("each_fault_reaches_only_its_readers", func(t *testing.T) {
		t.Parallel()
		f := newBNDaemonFixture(t)
		for _, base := range []string{"GOOD", "ERR", "BAD", "OLD", "FEW", "HTF", "REG"} {
			f.buyMarket(base)
		}
		f.v.series("OLDUSDT", "1h", bnBuyRows("1h", time.Now().Add(-2*time.Hour), 300))
		f.v.series("FEWUSDT", "1h", bnBuyRows("1h", time.Now(), 25))
		faults := []func(bnRequest, http.ResponseWriter) bool{fault("ERRUSDT", "1h", status(500)), fault("HTFUSDT", "4h", status(500)), fault("REGUSDT", "1d", status(500)),
			fault("BADUSDT", "1h", func(w http.ResponseWriter) { fmt.Fprint(w, `{"code":-1}`) })}
		f.v.set(func() {
			f.v.fault = func(r bnRequest, w http.ResponseWriter) bool {
				return slices.ContainsFunc(faults, func(f func(bnRequest, http.ResponseWriter) bool) bool { return f(r, w) })
			}
		})
		gate := func(policy string) map[string]any {
			return map[string]any{"allowed_regimes": []any{"trending_up", "trending_down", "ranging"}, "regime_gate_on_failure": policy}
		}
		want, long := map[string]string{}, map[string]string{}
		var strategies []map[string]any
		add := func(id, base, flat, held string, extra map[string]any) {
			symbol := base + "/USDT"
			strategies = append(strategies, bnStrategy(id+"-flat", "sma_crossover", symbol, extra), bnStrategy(id+"-long", "hold", symbol, bnTakeProfit(extra)))
			want[id+"-flat"], want[id+"-long"], long[id+"-long"] = flat, held, symbol
		}
		add("good", "GOOD", bought, halved, nil)
		add("good-htf", "GOOD", bought, halved, map[string]any{"htf_filter": true})
		add("good-gate", "GOOD", bought, halved, gate("closed"))
		add("err", "ERR", untouched, untouched, nil)
		add("bad", "BAD", untouched, untouched, nil)
		add("old", "OLD", untouched, untouched, nil)
		add("few", "FEW", untouched, untouched, nil)
		add("htf", "HTF", untouched, halved, map[string]any{"htf_filter": true})
		add("reg-open", "REG", bought, halved, gate("open"))
		add("reg-closed", "REG", untouched, halved, gate("closed"))
		f.writeChecks("go", map[string]any{"enabled": true, "timeframe": "1d", "period": 14, "adx_threshold": 20}, strategies...)
		cfg := f.seedLongs(long)
		out, code := f.once()
		if code != 0 {
			t.Fatalf("--once: exit %d\n%s", code, out)
		}
		for _, line := range []string{"strategy engine: /api/v3/klines: status 500", "strategy engine: /api/v3/klines: malformed reply", "strategy engine: stale candles: the newest OLD/USDT 1h candle",
			"strategy engine: Insufficient data: 25 candles", "fetching HTF/USDT 4h candles failed: /api/v3/klines: status 500", "transient script failure [err-flat]", "transient script failure [regime[",
			"[binanceus-candles] keys="} {
			if !strings.Contains(out, line) {
				t.Errorf("the log lacks %q", line)
			}
		}
		compare(t, f, cfg, want, long, out)
		noChildren(t, f)
	})

	for _, tc := range []struct {
		name  string
		setup func(v *bnVenue)
		line  string
		soft  bool
	}{
		{"a_limit_reply_pauses_and_is_transient", func(v *bnVenue) {
			v.fault = fault("GOODUSDT", "1h", func(w http.ResponseWriter) { w.Header().Set("Retry-After", "3600"); w.WriteHeader(429) })
		}, "strategy engine: rate limited: /api/v3/klines: status 429", true},
		{"a_ban_reply_pauses_and_is_transient", func(v *bnVenue) { v.fault = fault("GOODUSDT", "1h", status(418)) }, "strategy engine: rate limited: /api/v3/klines: status 418", true},
		{"a_used_up_budget_is_a_hard_failure", func(v *bnVenue) { v.limit, v.used = 100, "78" }, "strategy engine: the request weight budget is used up for candle reads", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newBNDaemonFixture(t)
			f.buyMarket("GOOD")
			f.v.set(func() { tc.setup(f.v) })
			f.writeChecks("go", nil, bnStrategy("one-flat", "sma_crossover", "GOOD/USDT", nil), bnStrategy("one-long", "hold", "GOOD/USDT", bnTakeProfit(nil)))
			long := map[string]string{"one-long": "GOOD/USDT"}
			cfg := f.seedLongs(long)
			out, code := f.once()
			if code != 0 || !strings.Contains(out, tc.line) || strings.Contains(out, "transient script failure [one-flat]") != tc.soft {
				t.Fatalf("exit %d, want the line %q and transient=%v\n%s", code, tc.line, tc.soft, out)
			}
			compare(t, f, cfg, map[string]string{"one-flat": untouched, "one-long": untouched}, long, out)
			noChildren(t, f)
		})
	}

	t.Run("each_alert_tracker_alone", func(t *testing.T) {
		resetFailureTrackers(t)
		resetHTFFilterTrackersForTest(t)
		v := newBNVenue(t)
		v.market("BTC", "USDT", "TRADING", `"120"`)
		for _, interval := range []string{"1h", "4h", "1d"} {
			v.series("BTCUSDT", interval, bnBuyRows(interval, time.Now(), 300))
		}
		c := useBinanceUSReads(t, binanceUSReadsGo, v.srv.URL)
		if _, err := currentBinanceUSReadSelection().FetchPrices([]string{"BTC/USDT"}, venueRequestTrading); err != nil {
			t.Fatal(err)
		}
		c.requestTimeout = 300 * time.Millisecond
		sc := StrategyConfig{ID: "alert", Type: "spot", Platform: "binanceus", Script: spotCheckScript, Args: []string{"sma_crossover", "BTC/USDT", "1h", "--mode=paper"},
			StrategyEngine: strategyEngineGo, HTFFilter: true}
		cfg := &Config{Strategies: []StrategyConfig{sc}, Regime: &RegimeConfig{Enabled: true, Timeframe: "1d", Period: 14, ADXThreshold: 20}}
		bundle := regimeBundleAlertConfig(collectRegimeBundleRequests(cfg.Strategies, cfg.Regime)[0].Key).ID
		trackers := []struct {
			name    string
			tracker **ScriptFailureTracker
			id      string
		}{{"check", &scriptFailureTracker, sc.ID}, {"check transient", &scriptFailureTransientTracker, sc.ID}, {"regime", &scriptFailureTracker, bundle}, {"regime transient", &scriptFailureTransientTracker, bundle},
			{"htf", &htfFilterTracker, sc.ID}, {"htf transient", &htfFilterTransientTracker, sc.ID}}
		slow := func(http.ResponseWriter) { time.Sleep(600 * time.Millisecond) }
		for _, tc := range []struct {
			interval string
			reply    func(http.ResponseWriter)
			tracker  string
			alerted  bool
		}{{"1h", slow, "check", true}, {"1h", status(500), "check transient", false}, {"1d", slow, "regime", true}, {"1d", status(500), "regime transient", false}, {"4h", slow, "htf", true}, {"4h", status(500), "htf transient", false}} {
			v.set(func() { v.fault = fault("BTCUSDT", tc.interval, tc.reply) })
			for range scriptFailureAlertThreshold {
				feed := &marketFeedContext{}
				feed.startSpotCandles(cfg.Strategies, cfg)
				startRegimeStorePopulationWithExports(globalRegimeStore, cfg.Strategies, cfg.Regime, nil, feed, nil)()
				feed.finishSpotCandles()
				runSpotDecision(sc, map[string]float64{"BTC/USDT": 120}, PositionCtx{}, cfg.Regime, ATRMethodSimple, nil, silentStrategyLogger(sc.ID), feed)
			}
			for _, tr := range trackers {
				alerted, count := (*tr.tracker).Clear(tr.id)
				if want := tr.name == tc.tracker; (count == scriptFailureAlertThreshold) != want || !want && count != 0 || want && alerted != tc.alerted {
					t.Errorf("a %s fault for %s: tracker %s has %d failures, alerted=%v", tc.interval, tc.tracker, tr.name, count, alerted)
				}
			}
		}
	})

	t.Run("options", ibCaseOptionFaults)
}

func bnCaseChecksProcessTrace(t *testing.T) {
	t.Parallel()
	regime := map[string]any{"enabled": true, "period": 14, "adx_threshold": 20, "transition_alerts": map[string]any{"enabled": true}}

	t.Run("reload_moves_candles_checks_and_labels_together", func(t *testing.T) {
		t.Parallel()
		f := newBNDaemonFixture(t)
		f.buyMarket("A")
		write := func(reads, engine string) {
			f.writeChecks(reads, regime, bnStrategy("tr-long", "hold", "A/USDT", map[string]any{"strategy_engine": engine}), bnStrategy("tr-flat", "hold", "A/USDT", map[string]any{"strategy_engine": engine}))
		}
		write("go", "go")
		outside := startEgressTestProxy(t, "http", "", "", "127.0.0.1:1", nil)
		f.env = append(f.env, "HTTP_PROXY="+outside.url("127.0.0.1"), "HTTPS_PROXY="+outside.url("127.0.0.1"))
		cfg := f.seedLongs(map[string]string{"tr-long": "A/USDT"})
		book := func() string {
			env := openEntryTestEnv(t, cfg)
			defer env.store.Close()
			s := env.strat("tr-long")
			blob, err := json.Marshal([]any{s.Positions, s.TradeHistory, s.Cash})
			if err != nil {
				t.Fatal(err)
			}
			return string(blob)
		}
		before := book()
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
			if v := body.Strategies["tr-long"].Engine; v == nil || v.Configured != configured || v.Running != running || v.GoErrors != 0 {
				t.Errorf("/status engine %+v, want %s running %s", v, configured, running)
			}
		}
		d.waitLog("two Go cycles", 180*time.Second, func(out string) bool { return cycles(out) >= 3 })
		if runs := f.childRuns(); runs["probe"] == 0 || runs["check_strategy.py"]+runs["check_price.py"]+runs["check_regime.py"] != 0 {
			t.Fatalf("Python runs in Go cycles: %v", runs)
		}
		if out := d.output(); !strings.Contains(out, "Strategy engine: go") || strings.Contains(out, "strategy engine: ") {
			t.Fatalf("Go cycles:\n%s", out)
		}
		engine("go", "go")
		if hlPaperNeedsLots(cfg) || strategyEngineNeedsLiveLots(cfg) {
			t.Error("a Binance US config asks for Hyperliquid lot sizes")
		}
		for _, r := range outside.records() {
			if strings.Contains(r.Target, "hyperliquid") {
				t.Errorf("a Go cycle asked Hyperliquid: %+v", r)
			}
		}

		reload("python", "go")
		d.waitLog("the refused reload", 30*time.Second, func(out string) bool { return strings.Contains(out, `"go" needs binanceus_client.reads "go"`) })
		next("a cycle after the refused reload")
		if st := bnGetStatus(t, d.port); st.Client.Configured != "go" || st.Client.Generation != 1 {
			t.Fatalf("a refused reload changed the reader: %+v", st.Client)
		}
		engine("go", "go")

		reload("python", "python")
		d.waitLog("Python checks", 90*time.Second, func(string) bool {
			runs := f.childRuns()
			return runs["check_strategy.py"] >= 2 && runs["check_regime.py"] >= 1 && runs["check_price.py"] >= 1
		})
		next("a full Python cycle")
		engine("python", "python")
		reload("go", "go")
		d.waitLog("the Go reader", 60*time.Second, func(string) bool { return bnGetStatus(t, d.port).Client.Generation == 3 })
		next("the first Go cycles")
		runs := f.childRuns()
		next("later Go cycles")
		if later := f.childRuns(); !maps.Equal(runs, later) {
			t.Fatalf("Python runs after the return to Go: %v, then %v", runs, later)
		}
		engine("go", "go")

		var limited sync.Once
		f.v.set(func() {
			f.v.fault = func(r bnRequest, w http.ResponseWriter) bool {
				hit := false
				if r.fromGo() && r.Path == "/api/v3/klines" {
					limited.Do(func() {
						w.Header().Set("Retry-After", "12")
						w.WriteHeader(http.StatusTooManyRequests)
						hit = true
					})
				}
				return hit
			}
		})
		skips := strings.Count(d.output(), bnSkipLine)
		d.waitLog("a paused cycle that is skipped", 90*time.Second, func(out string) bool { return strings.Count(out, bnSkipLine) > skips })
		at := len(d.output())
		d.waitLog("candles after the pause", 90*time.Second, func(out string) bool { return strings.Contains(out[at:], "[binanceus-candles] keys=1 failed=0") })
		d.stop()
		if after := book(); after != before {
			t.Fatalf("the saved book changed\nbefore %s\nafter  %s", before, after)
		}
		env := openEntryTestEnv(t, cfg)
		defer env.store.Close()
		var cursors, series int
		if err := env.fileFor("tr-long").db.QueryRow(`SELECT COUNT(*), COUNT(DISTINCT platform || symbol || timeframe || spec_json || window) FROM regime_history_cursors`).Scan(&cursors, &series); err != nil || cursors == 0 || series != 1 {
			t.Fatalf("%d regime history cursors for %d series, want the one series that both engines continue: %v", cursors, series, err)
		}
	})

	t.Run("a_bundle_that_luno_reads_is_one_python_job", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name       string
			strategies []map[string]any
			strategy   int
			candles    bool
		}{
			{"mixed", []map[string]any{bnStrategy("bn-one", "hold", "A/USDT", nil), bnStrategy("luno-one", "hold", "A/USDT", map[string]any{"platform": "luno", "strategy_engine": ""})}, 1, true},
			{"luno alone", []map[string]any{bnStrategy("luno-one", "hold", "A/USDT", map[string]any{"platform": "luno", "strategy_engine": ""})}, 1, false},
		} {
			f := newBNDaemonFixture(t)
			f.buyMarket("A")
			f.writeChecks("go", regime, tc.strategies...)
			out, code := f.once()
			if runs := f.childRuns(); code != 0 || runs["check_regime.py"] != 1 || runs["check_strategy.py"] != tc.strategy || strings.Contains(out, "[binanceus-candles] keys=1 failed=0") != tc.candles {
				t.Errorf("%s: exit %d, runs %v\n%s", tc.name, code, runs, out)
			}
		}
	})

	t.Run("inspect_and_listing_name_the_engine", func(t *testing.T) {
		t.Parallel()
		f := newBNDaemonFixture(t)
		for _, tc := range []struct {
			name    string
			reads   string
			extra   map[string]any
			engine  string
			refused string
		}{
			{"no value", "go", map[string]any{"strategy_engine": nil}, "go", ""},
			{"no value with python prices", "python", map[string]any{"strategy_engine": nil}, "python", ""},
			{"no value with an unsupported argument", "go", map[string]any{"strategy_engine": nil, "args": []any{"hold", "A/USDT", "1h", "--ohlcv-limit=300"}}, "python", ""},
			{"python with Go prices", "go", map[string]any{"strategy_engine": "python"}, "python", ""},
			{"go", "go", nil, "go", ""},
			{"no mode", "go", map[string]any{"args": []any{"sma_crossover", "A/USDT", "1h"}}, "go", ""},
			{"second symbol", "go", map[string]any{"args": []any{"pairs_spread", "A/USDT", "1h", "B/USDT", "--mode=paper"}}, "go", ""},
			{"python prices", "python", nil, "", `"go" needs binanceus_client.reads "go"`},
			{"live", "go", map[string]any{"args": []any{"sma_crossover", "A/USDT", "1h", "--mode=live"}}, "", "the Go engine runs paper checks only on Binance US spot"},
			{"shadow", "go", map[string]any{"strategy_engine": "shadow"}, "", `"shadow" is refused for Binance US spot`},
			{"unknown", "go", map[string]any{"strategy_engine": "rust"}, "", `"rust" is refused for Binance US spot`},
			{"other script", "go", map[string]any{"script": "shared_scripts/check_price.py"}, "", "is not the built-in check"},
			{"extra argument", "go", map[string]any{"args": []any{"hold", "A/USDT", "1h", "B/USDT", "C/USDT"}}, "", "args must be"},
			{"unknown flag", "go", map[string]any{"args": []any{"hold", "A/USDT", "1h", "--ohlcv-limit=300"}}, "", "args must be"},
			{"unknown timeframe", "go", map[string]any{"args": []any{"hold", "A/USDT", "7h", "--mode=paper"}}, "", `timeframe "7h" has no known length`},
			{"futures close", "go", map[string]any{"close_strategy": map[string]any{"name": "funding_skew"}}, "", "close strategy"},
			{"luno", "go", map[string]any{"platform": "luno"}, "", "Binance US spot paper strategies only"},
		} {
			f.writeChecks(tc.reads, nil, bnStrategy("in-one", "hold", "A/USDT", tc.extra))
			text, code := f.command("inspect", "--config", f.cfgPath, "in-one")
			doc, _ := f.command("inspect", "--config", f.cfgPath, "--json", "in-one")
			list, _ := f.command("strategy-eval", "--engines", f.cfgPath)
			doc, list = strings.ReplaceAll(doc, " ", ""), strings.ReplaceAll(list, " ", "")
			if tc.refused != "" {
				if code == 0 || !strings.Contains(text, tc.refused) || !strings.Contains(list, strings.ReplaceAll(tc.refused, " ", "")) {
					t.Errorf("%s: exit %d, want the refusal %q\n%s\n%s", tc.name, code, tc.refused, text, list)
				}
				continue
			}
			if code != 0 || !strings.Contains(doc, `"strategy_engine_effective":"`+tc.engine+`"`) || !strings.Contains(list, `"in-one":"`+tc.engine+`"`) || !strings.Contains(strings.ToLower(text), tc.engine) {
				t.Errorf("%s: exit %d, want %s\n%s\n%s\n%s", tc.name, code, tc.engine, text, doc, list)
			}
		}
	})

	t.Run("options_engine_follows_the_config", ibCaseOptionsProcessTrace)
	t.Run("options_inspect_and_listing", ibCaseOptionsInspect)
	t.Run("options_on_two_engines_share_one_regime_job", ibCaseOptionsSharedBundle)
}

func bnCaseSlowCandlesHoldNoStop(t *testing.T) {
	f := newBNDaemonFixture(t)
	f.buyMarket("A")
	stopSent := make(chan struct{})
	f.v.set(func() {
		f.v.fault = func(r bnRequest, _ http.ResponseWriter) bool {
			if r.Path == "/api/v3/klines" {
				select {
				case <-stopSent:
				case <-time.After(binanceUSBatchTimeout):
				}
			}
			return false
		}
	})
	v, cfg := f.liveStop(stopSent, nil, nil, bnStrategy("bn-buy", "sma_crossover", "A/USDT", nil))
	out, code := f.once()
	select {
	case <-stopSent:
	default:
		t.Errorf("no stop update reached the venue, sent %v", v.sentTypes())
	}
	if code != 0 || strings.Count(out, "[binanceus-candles] ") != 1 || !strings.Contains(out, "[binanceus-candles] keys=1 failed=0") || f.quantities(cfg)["bn-buy"] <= 0 {
		t.Errorf("exit %d, the stop update did not come before the candle reply, or the spot check did not use that reply", code)
	}
	env := openEntryTestEnv(t, cfg)
	defer env.store.Close()
	if p := env.strat("hl-live").Positions["ETH"]; p == nil || p.StopLossTriggerPx != 1940 || !slices.Contains(v.restingStops(), p.StopLossOID) {
		t.Errorf("the book holds %+v, the venue rests %v", p, v.restingStops())
	}
	if t.Failed() {
		t.Logf("%s", out)
	}
	t.Run("options_reads", ibCaseSlowReadsHoldNothing)
}

func (f *bnDaemonFixture) liveStop(stopSent chan struct{}, regime any, before []map[string]any, after ...map[string]any) (*hlOrdersVenue, *Config) {
	t := f.t
	t.Helper()
	t.Setenv("HYPERLIQUID_ACCOUNT_ADDRESS", hlReadsAccount)
	t.Setenv("HYPERLIQUID_SECRET_KEY", hlOrdersTestKey)
	f.env = append(f.env, "HYPERLIQUID_ACCOUNT_ADDRESS="+hlReadsAccount, "HYPERLIQUID_SECRET_KEY="+hlOrdersTestKey)
	v := newHLOrdersVenue(t, true)
	var sent sync.Once
	v.position = hlReadsPosition("ETH", "0.5")
	v.stop(4401, "ETH", "A", "0.5", "1800")
	v.set(func() {
		v.fault = func(r hlReadsRequest, _ int, w http.ResponseWriter) bool {
			if r.Type == "userRole" {
				_ = json.NewEncoder(w).Encode(map[string]any{"role": "agent", "data": map[string]any{"user": hlReadsAccount}})
			}
			return r.Type == "userRole"
		}
		v.script = func(a hlSentAction, _ int, _ http.ResponseWriter) bool {
			if o := a.order(); o != nil && o["r"] == true {
				sent.Do(func() { close(stopSent) })
			}
			return false
		}
	})
	live := map[string]any{"id": "hl-live", "type": "perps", "platform": "hyperliquid", "script": hyperliquidCheckScript, "args": []any{"hold", "ETH", "1h", "--mode=live"},
		"capital": 10000, "leverage": 5, "max_drawdown_pct": 90, "trailing_stop_pct": 3}
	f.writeChecks("go", regime, append(append(before, live), after...)...)
	blob, err := os.ReadFile(f.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(blob, &doc); err != nil {
		t.Fatal(err)
	}
	doc["hyperliquid_client"] = map[string]any{"reads": hlReadsGo, "orders": hlReadsGo}
	if blob, err = json.Marshal(doc); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.cfgPath, blob, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(f.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	env := openEntryTestEnv(t, cfg)
	opened := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	s := env.strat("hl-live")
	s.Positions["ETH"] = &Position{Symbol: "ETH", TradePositionID: "seed-hl", Quantity: 0.5, InitialQuantity: 0.5, AvgCost: 2000, Side: "long", Multiplier: 1, Leverage: 5, OwnerStrategyID: "hl-live",
		EntryATR: 40, RiskAnchorPrice: 2000, StopLossOID: 4401, StopLossTriggerPx: 1800, StopLossHighWaterPx: 2000, OpenedAt: opened}
	s.TradeHistory = append(s.TradeHistory, Trade{Timestamp: opened, StrategyID: "hl-live", Symbol: "ETH", PositionID: "seed-hl", Side: "buy", Quantity: 0.5, Price: 2000, Value: 1000, TradeType: "perps"})
	env.saveAll()
	env.store.Close()

	f.env = append(f.env, "PYTHONPATH="+hlReadsPythonDir(t), "HL_READS_TEST_URL="+v.srv.URL, "HL_READS_TEST_LOG="+f.launches, manualRegimeTestHLInfoEnv+"="+v.srv.URL,
		"HYPERLIQUID_TESTNET=")
	return v, cfg
}

func bnCompareChecks(t *testing.T) {
	f := newBNDaemonFixture(t)
	f.buyMarket("A")
	f.buyMarket("B")
	python := map[string]any{"strategy_engine": "python"}
	with := func(extra map[string]any) map[string]any {
		maps.Copy(extra, python)
		return extra
	}
	f.writeChecks("python", map[string]any{"enabled": true, "timeframe": "4h", "period": 14, "adx_threshold": 20},
		bnStrategy("cmp-plain", "sma_crossover", "A/USDT", with(bnTakeProfit(nil))), bnStrategy("cmp-htf", "sma_crossover", "A/USDT", with(map[string]any{"htf_filter": true})),
		bnStrategy("cmp-closed", "macd", "B/USDT", with(map[string]any{"closed_bar_decisions": true})), bnStrategy("cmp-other", "hold", "A/USDT", with(map[string]any{"platform": "luno"})))
	compare := []string{"binanceus-read-compare", "--config", f.cfgPath, "--checks"}
	venuePython := func() int {
		f.v.mu.Lock()
		defer f.v.mu.Unlock()
		n := 0
		for _, r := range f.v.requests {
			if !r.fromGo() {
				n++
			}
		}
		return n
	}
	out, code := f.command(compare...)
	for _, want := range []string{"EQUAL     regime:binanceus/A/USDT/4h", "EQUAL     regime:binanceus/B/USDT/4h", "EQUAL     cmp-plain:flat", "EQUAL     cmp-plain:long", "EQUAL     cmp-htf:flat", "EQUAL     cmp-closed:long",
		"candles A/USDT 1h rows=200 newest_age_seconds=", "weight_limit=6000 limit_source=venue used_weight=24", "equal=8 different=0 failed=0"} {
		if code != 0 || !strings.Contains(out, want) {
			t.Fatalf("equal checks: exit %d, want %q\n%s", code, want, out)
		}
	}
	if strings.Contains(out, "cmp-other") {
		t.Errorf("a Luno strategy was compared:\n%s", out)
	}
	if out, code = f.command(append(slices.Clone(compare), "--catalog")...); code != 0 || !strings.Contains(out, "EQUAL     catalog:pairs_spread:A/USDT:1h:long") || !strings.Contains(out, "different=0 failed=0") {
		t.Fatalf("the catalog comparison: exit %d\n%s", code, out)
	}
	f.env = append(f.env, "BN_TEST_CHANGE=1")
	if out, code = f.command(compare...); code != 1 || !strings.Contains(out, "DIFFERENT cmp-plain:flat") || !strings.Contains(out, "price python=119.5 go=120") {
		t.Fatalf("one changed candle: exit %d\n%s", code, out)
	}
	f.v.set(func() {
		f.v.fault = func(r bnRequest, w http.ResponseWriter) bool {
			if r.Path == "/api/v3/klines" && r.Symbol == "AUSDT" {
				w.WriteHeader(http.StatusInternalServerError)
				return true
			}
			return false
		}
	})
	if out, code = f.command(compare...); code != 1 || !strings.Contains(out, "FAILED    cmp-plain:flat") || !strings.Contains(out, "candles A/USDT 1h rows=0 error=/api/v3/klines: status 500") {
		t.Fatalf("a failed read: exit %d\n%s", code, out)
	}
	if n := venuePython(); n != 0 {
		t.Fatalf("the replay sent %d venue requests", n)
	}
	if out, code = f.command("binanceus-read-compare", "--config", f.cfgPath, "--catalog"); code != 2 {
		t.Fatalf("--catalog alone: exit %d\n%s", code, out)
	}
	t.Run("options", ibCaseCompareAndReplay)
}
