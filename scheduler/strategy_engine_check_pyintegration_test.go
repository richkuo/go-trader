//go:build pyintegration

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"os"
	"strings"
	"testing"
	"time"

	"trading-scheduler/strategyengine"
)

type engineMarketShape struct {
	name    string
	offset  time.Duration
	bars    map[string]int
	missing int
	midAge  time.Duration
}

// engineTestSnapshot seals generated candles for each required key. The newest bar is the forming one, as in a real seal.
func engineTestSnapshot(req feedRequirements, shape engineMarketShape, seed int64) *marketSnapshot {
	sealed := time.UnixMilli(1_790_000_000_000 / 86_400_000 * 86_400_000).UTC().Add(shape.offset)
	snap := &marketSnapshot{Version: marketSnapshotVersion, EvaluationID: "engine-check", ConfigGeneration: 1, SealedAt: sealed,
		keys: map[marketFeedKey]*marketSnapshotKey{}, mids: map[string]feedMid{}}
	for n, key := range req.Order {
		step, _ := hlCandleIntervalMs(key.Timeframe)
		rng := rand.New(rand.NewSource(seed*100 + int64(n)))
		count := req.Keys[key] + 3
		if limit, ok := shape.bars[key.Timeframe]; ok {
			count = limit
		}
		last := sealed.UnixMilli() / step * step
		price, drift := 100.0, rng.Float64()*0.002-0.001
		entry := &marketSnapshotKey{Key: key, IntervalMs: step, Readiness: feedKeyReadiness{Key: key, Ready: true, Required: math.MaxInt32, Source: "test"}}
		for i := range count {
			open := price
			price *= math.Exp(drift + rng.NormFloat64()*0.008 + 0.01*math.Sin(float64(i)/17))
			high, low := math.Max(open, price)*(1+rng.Float64()*0.004), math.Min(open, price)*(1-rng.Float64()*0.004)
			at := last - int64(count-1-i)*step
			if shape.missing > 0 && i == count-shape.missing {
				continue
			}
			round := func(v float64) float64 { return strategyengine.RoundDigits(v, 3) }
			entry.Bars = append(entry.Bars, feedBar{OpenMs: at, CloseMs: at + step - 1, HasClose: true, Open: round(open), High: round(high), Low: round(low),
				Close: round(price), Volume: round(math.Exp(rng.NormFloat64()+5) + 0.001)})
		}
		snap.keys[key] = entry
		snap.mids[key.Symbol] = feedMid{Px: strategyengine.RoundDigits(price*1.002, 4), RecvAt: sealed.Add(-shape.midAge), Source: "test"}
	}
	return snap
}

type engineTestCase struct {
	sc   StrategyConfig
	pos  PositionCtx
	side regimeSideResolution
}

// engineTestCases gives every ported strategy a different mix of options, exits and positions.
func engineTestCases(coin, timeframe, seedText string, rc *RegimeConfig, seed int, last float64, sealed time.Time) []engineTestCase {
	refs := func(name string, params map[string]interface{}) *StrategyRef {
		return &StrategyRef{Name: name, Params: params}
	}
	tiers := []interface{}{map[string]interface{}{"atr_multiple": 0.5, "close_fraction": 0.4}, map[string]interface{}{"atr_multiple": 1.5, "close_fraction": 1.0}}
	closes := []*StrategyRef{nil, refs("tiered_tp_atr", nil), refs("tiered_tp_atr_live", map[string]interface{}{"tp_tiers": tiers, "atr_source": "live"}), refs("avwap_stop", nil),
		refs("rsi", map[string]interface{}{"period": 9.0}), refs("atr_stop", map[string]interface{}{"atr_mult": 0.6, "atr_source": "live"}), refs("tiered_tp_atr_regime", map[string]interface{}{"use_defaults": true}),
		refs("trailing_tp_ratchet", nil), refs("tiered_tp_atr_live_regime", map[string]interface{}{"use_defaults": true}), refs("tiered_tp_pct", nil)}
	var out []engineTestCase
	for i, name := range strategyengine.Ported() {
		n := i + seed
		sc := StrategyConfig{ID: fmt.Sprintf("%s-%s-%d", seedText, name, n), Type: "perps", Platform: "hyperliquid", Script: hyperliquidCheckScript,
			Args: []string{name, coin, timeframe, "--mode=paper"}, StrategyEngine: strategyEngineShadow, HTFFilter: n%2 == 0, ClosedBarDecisions: n%3 == 0,
			CloseStrategy: closes[n%len(closes)], InvertSignal: n%7 == 1, RegimeOverrideAllowed: rc != nil && n%4 == 1}
		if n%5 != 0 {
			sc.OpenStrategy = StrategyRef{Name: name}
		} else if sc.CloseStrategy == nil && n%2 == 0 {
			sc.Args[0], sc.OpenStrategy = "hold", StrategyRef{Name: name}
		}
		if strategyEngineNamesUnsupported(sc, rc) != "" {
			continue
		}
		c := engineTestCase{sc: sc}
		if n%4 != 0 {
			side, sign := "long", 1.0
			if n%4 == 2 {
				side, sign = "short", -1.0
			}
			c.pos = PositionCtx{Side: side, AvgCost: last * (1 - sign*0.01*float64(n%5-1)), Quantity: 1.25, InitialQuantity: 1.25 + float64(n%3), EntryATR: last * 0.01,
				RiskAnchorPrice: last * (1 - sign*0.009*float64(n%5-1)), Regime: []string{"trending_up", "ranging", "trending_down_clean"}[n%3]}
			if n%11 == 0 {
				c.pos.EntryATR = 0
			}
			if closeName := closeStrategySummaryName(sc); strings.HasPrefix(closeName, "tiered_tp_atr") {
				decimals := n % 6
				c.pos.RestingTP = &restingTPRuleRequest{V: restingTPRuleVersion, KTicks: restingTPTradeThroughTicks, SzDecimals: &decimals,
					EntryTimeMs: sealed.Add(-time.Duration(n%60) * time.Hour).UnixMilli(), StopTriggerPx: last * (1 - sign*0.2)}
				if n%2 == 1 {
					reach := last * (1 + sign*0.001)
					c.pos.RestingTP.ScannedThroughMs, c.pos.RestingTP.PriorReachPx = sealed.Add(-9*time.Hour).Truncate(time.Hour).UnixMilli(), &reach
				}
				if n%13 == 0 {
					c.pos.RestingTP.HoldReason = restingTPHoldStopUnarmed
				}
			}
			if n%3 == 1 {
				c.pos.StopATR = &stopATRRequest{V: liveATRStopRequestVersion, Timeframe: timeframe, Period: liveATRStopATRPeriod, Method: []string{ATRMethodSimple, ATRMethodWilder}[n%2]}
			}
		} else if !c.sc.ClosedBarDecisions && !c.sc.InvertSignal {
			c.side = regimeSideResolution{Enabled: true, Side: []string{regimeSideLong, regimeSideShort, regimeSideNone}[n%3]}
		}
		out = append(out, c)
	}
	return out
}

func TestStrategyEngineCheckMatchesPythonCheck(t *testing.T) {
	root := pyRepoRoot(t)
	t.Chdir(root)
	_ = os.TempDir() // Go keys its test cache on this read, so each CI lane runs the test.
	composite := RegimeWindowSpec{Classifier: "composite", Period: 30}
	regimes := []*RegimeConfig{nil,
		{Enabled: true, Period: 14, ADXThreshold: 22},
		{Enabled: true, Timeframe: "4h", Windows: RegimeWindowsMap{"medium": composite, "short": {Classifier: "adx", Period: 10, ADXThreshold: 25}}}}
	shapes := []engineMarketShape{
		{name: "ordinary", offset: 13*time.Hour + 25*time.Minute, midAge: time.Second},
		{name: "on a boundary", offset: 16 * time.Hour, missing: 40, midAge: time.Second},
		{name: "short higher timeframe", offset: 9*time.Hour + time.Minute, bars: map[string]int{"4h": 40}, midAge: time.Hour},
		{name: "short history", offset: 5*time.Hour + 30*time.Minute, bars: map[string]int{"1h": 31, "15m": 29}},
	}
	compared, held, signals, closes, fills := 0, 0, map[int]int{}, 0, 0
	for i, shape := range shapes {
		for j, timeframe := range []string{"1h", "15m"} {
			rc := regimes[(i+j)%len(regimes)]
			label := fmt.Sprintf("%s %s regime=%d", shape.name, timeframe, (i+j)%len(regimes))
			cases := engineTestCases("BTC", timeframe, fmt.Sprintf("m%d%d", i, j), rc, i*7+j*3, 0, time.Time{})
			cfg := &Config{IntervalSeconds: 300, MarketFeed: marketFeedWebsocket, Regime: rc, ATRMethod: []string{ATRMethodSimple, ATRMethodWilder}[j]}
			for _, c := range cases {
				cfg.Strategies = append(cfg.Strategies, c.sc)
			}
			req, err := deriveFeedRequirements(cfg)
			if err != nil {
				t.Fatalf("%s: %v", label, err)
			}
			key := feedKeyFor("BTC", timeframe)
			overrides := map[string]regimeOverrideView{}
			for n, c := range cases {
				if c.sc.RegimeOverrideAllowed {
					overrides[c.sc.ID] = regimeOverrideView{StrategyID: c.sc.ID, Status: regimeOverrideViewActive, Label: "trending_down", Revision: int64(n + 1), Windows: []string{"default", "medium"}}
				}
			}
			globalRegimeOverrides.publish(overrides, time.Now())
			t.Cleanup(func() { globalRegimeOverrides.publish(nil, time.Now()) })
			for id, entry := range req.Strategies {
				entry.Timed = true
				entry.SignalLookback = max(entry.SignalLookback, req.Keys[key]) + 1
				req.Strategies[id] = entry
			}
			req.Keys[key]++
			snap := engineTestSnapshot(req, shape, int64(i*10+j+1))
			bars := snap.keys[key].Bars
			cases = engineTestCases("BTC", timeframe, fmt.Sprintf("m%d%d", i, j), rc, i*7+j*3, bars[len(bars)-1].Close, snap.SealedAt)
			feed := &marketFeedContext{Enabled: true, Requirements: req, Snapshot: snap, Interval: 300}

			raw, has := "", false
			if bundle, ok := strategyRegimeBundleRequest(cases[0].sc, rc); ok {
				bundle.ClosedHistory = true
				stdin, err := feed.regimeBundlePayload(bundle)
				if err != nil {
					t.Fatalf("%s: %v", label, err)
				}
				python, perr := runRegimeBundleCheck(context.Background(), bundle, stdin)
				engine, gerr := runRegimeBundleEngine(bundle, feed)
				if perr != nil || gerr != nil {
					t.Fatalf("%s: regime bundle: Python %v, Go %v", label, perr, gerr)
				}
				for _, d := range strategyEngineDifferences(label, comparableRegimeBundle(python), comparableRegimeBundle(engine)) {
					t.Errorf("%s: regime bundle %s: Python %s, Go %s", label, d.Field, d.Python, d.Go)
				}
				if i%2 == 0 {
					raw, has = python.RawRegimeJSON, true
				}
				gen := globalRegimeStore.beginPopulation(time.Now(), nil, []regimeBundleRequest{bundle}, map[regimeBundleKey]bool{bundle.Key: true})
				if has {
					globalRegimeStore.set(python, gen)
				}
				globalRegimeStore.finish(gen)
				if !has {
					raw, has = "", true
				}
			} else {
				globalRegimeStore.resetForCycle(time.Now())
			}

			batchKey, _ := hlBatchKeyForStrategy(cases[0].sc, cfg)
			mark := 0.0
			if i%2 == 0 {
				mark = strategyengine.RoundDigits(bars[len(bars)-1].Close*1.0007, 5)
			}
			members := make([]StrategyConfig, len(cases))
			request := hlBatchRequest{Version: hlBatchProtocolVersionMarket}
			for n, c := range cases {
				members[n] = c.sc
				if got, why := strategyEngineRuns(c.sc, rc, feed); got != strategyEngineShadow {
					t.Fatalf("%s %s: runs %s: %s", label, c.sc.ID, got, why)
				}
				slot, err := buildHyperliquidBatchSlotWithSide(c.sc, c.pos, rc, c.side)
				if err != nil {
					t.Fatal(err)
				}
				request.Slots = append(request.Slots, slot)
			}
			if request.Market, err = feed.batchPayload(batchKey, members); err != nil {
				t.Fatalf("%s: %v", label, err)
			}
			decisionTF, _ := hlBatchDecisionRegimeTimeframe(members, rc)
			stdin, err := json.Marshal(request)
			if err != nil {
				t.Fatal(err)
			}
			batch, stderr, err := runHyperliquidBatchCheck(pythonPriorityDefault, hyperliquidCheckScript, hlBatchSharedArgs(batchKey, rc, raw, has, mark, true, decisionTF), stdin)
			if err != nil {
				t.Fatalf("%s: %v", label, err)
			}
			if shared := batch.Error; shared != "" {
				_, _, err := runStrategyEngineCheck(cases[0].sc, cases[0].pos, rc, batchKey.ATRMethod, mark, cases[0].side, feed)
				if err == nil || err.Error() != shared {
					t.Errorf("%s: Python shared error %q, Go %v", label, shared, err)
				}
				continue
			}
			if len(batch.Results) != len(cases) {
				t.Fatalf("%s: %d results for %d cases\n%s", label, len(batch.Results), len(cases), stderr)
			}
			for n, c := range cases {
				python := batch.Results[n].HyperliquidResult
				engine, _, err := runStrategyEngineCheck(c.sc, c.pos, rc, batchKey.ATRMethod, mark, c.side, feed)
				if (err != nil) != (python.Error != "") {
					t.Errorf("%s %s: Python error %q, Go error %v", label, c.sc.ID, python.Error, err)
					continue
				}
				if err != nil {
					continue
				}
				compared++
				signals[python.Signal]++
				if python.ClosedBar != nil && python.ClosedBar.Held {
					held++
				}
				if python.CloseFraction > 0 {
					closes++
				}
				if python.CloseTierFillPrice > 0 {
					fills++
				}
				for _, d := range strategyEngineDifferences(label, python, engine) {
					t.Errorf("%s %s: %s: Python %s, Go %s", label, c.sc.ID, d.Field, d.Python, d.Go)
				}
			}
		}
	}
	t.Logf("compared=%d held=%d closes=%d tier fills=%d signals=%v", compared, held, closes, fills, signals)
	if compared == 0 || held == 0 || closes == 0 || fills == 0 || signals[1] == 0 || signals[-1] == 0 {
		t.Error("a kind of result has no case, so its parity is not proven")
	}
}
