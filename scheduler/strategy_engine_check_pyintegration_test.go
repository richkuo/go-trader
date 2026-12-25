//go:build pyintegration

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"os"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"trading-scheduler/strategyengine"
)

type strategyEngineDifference struct{ Field, Python, Go string }

const strategyEngineTolerance = 1e-9

func strategyEngineSameNumber(a, b float64) bool {
	return a == b || math.Abs(a-b) <= strategyEngineTolerance*math.Max(math.Abs(a), math.Abs(b))
}

func strategyEngineNumberText(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	if len(raw) > 200 {
		raw = append(raw[:200:200], "..."...)
	}
	return string(raw)
}

// strategyEngineFieldDifferences lists the fields where two JSON values differ. A number may differ in its last digits only.
func strategyEngineFieldDifferences(path string, python, engine any, add func(field string, python, engine any)) {
	switch p := python.(type) {
	case map[string]any:
		if g, ok := engine.(map[string]any); ok {
			keys := make(map[string]bool, len(p))
			for k := range p {
				keys[k] = true
			}
			for k := range g {
				keys[k] = true
			}
			for _, k := range sortedStringKeys(keys) {
				strategyEngineFieldDifferences(strings.TrimPrefix(path+"."+k, "."), p[k], g[k], add)
			}
			return
		}
	case []any:
		if g, ok := engine.([]any); ok && len(g) == len(p) {
			for i := range p {
				strategyEngineFieldDifferences(fmt.Sprintf("%s[%d]", path, i), p[i], g[i], add)
			}
			return
		}
	case float64:
		if g, ok := engine.(float64); ok && strategyEngineSameNumber(p, g) {
			return
		}
	}
	if !reflect.DeepEqual(python, engine) {
		add(path, python, engine)
	}
}

func strategyEngineDocument(v any) (map[string]any, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	err = json.Unmarshal(raw, &out)
	delete(out, "timestamp")
	return out, err
}

func strategyEngineDifferences(python, engine any) []strategyEngineDifference {
	var out []strategyEngineDifference
	add := func(field string, p, g any) {
		out = append(out, strategyEngineDifference{Field: field, Python: strategyEngineNumberText(p), Go: strategyEngineNumberText(g)})
	}
	p, perr := strategyEngineDocument(python)
	g, gerr := strategyEngineDocument(engine)
	if perr != nil || gerr != nil {
		add("result", fmt.Sprint(perr), fmt.Sprint(gerr))
		return out
	}
	strategyEngineFieldDifferences("", p, g, add)
	return out
}

type regimeBundleComparison struct {
	Regime  json.RawMessage
	Views   map[string]RegimeBundleViews
	BarTime string
	History *regimeBundleHistory
}

var regimeInputAge = regexp.MustCompile(`cutoff is \d+ ms old`)

// comparableRegimeBundle leaves out the input age, because each engine measures it at its own instant.
func comparableRegimeBundle(b *RegimeBundle) regimeBundleComparison {
	history := b.History
	if history != nil {
		h := *history
		h.Gap = regimeInputAge.ReplaceAllString(h.Gap, "cutoff is old")
		history = &h
	}
	return regimeBundleComparison{json.RawMessage(b.RawRegimeJSON), b.Views, b.BarTime, history}
}

type engineMarketShape struct {
	name    string
	offset  time.Duration
	bars    map[string]int
	missing int
	midAge  time.Duration
}

// engineTestSnapshot seals generated candles for each required key. The newest bar is the forming one, as in a real seal.
func engineTestSnapshot(req feedRequirements, signal marketFeedKey, shape engineMarketShape, seed int64) *marketSnapshot {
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
		entry := &marketSnapshotKey{Key: key, IntervalMs: step, Readiness: feedKeyReadiness{Key: key, Ready: true, Required: math.MaxInt32,
			Source: "test", LastRecvAt: sealed.Add(-time.Second)}}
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
	fillEngineTestSections(snap, signal, rand.New(rand.NewSource(seed)))
	return snap
}

var engineTestCalendar, engineTestQuotes = strings.Repeat("c", 64), strings.Repeat("d", 64)

// fillEngineTestSections seals funding and one market section of each kind around the signal candles.
func fillEngineTestSections(snap *marketSnapshot, signal marketFeedKey, rng *rand.Rand) {
	const minute, hour, day = int64(60_000), int64(3_600_000), int64(86_400_000)
	coin, cutoff, bars := signal.Symbol, snap.SealedAt.UnixMilli(), snap.keys[signal].Bars
	first, last := bars[0], bars[len(bars)-1]
	text := func(v float64, digits int) string {
		out := strconv.FormatFloat(v, 'f', digits, 64)
		return strings.TrimRight(strings.TrimRight(out, "0"), ".")
	}
	funding := feedFunding{Current: 0.0001, Avg7d: 0.0002, HasScalar: true, HasRecords: true, RecordsContract: engineFundingContract, RecordsFromMs: first.OpenMs - 9*hour,
		RecordsToMs: cutoff - 1, RecordsThroughMs: cutoff}
	for at := first.OpenMs - 9*hour; at < cutoff; at += hour {
		funding.Records = append(funding.Records, feedFundingRecord{Rate: rng.NormFloat64() * 0.00005, TimeMs: at + 3})
	}
	snap.funding = map[string]feedFunding{coin: funding}

	interest := &marketSnapshotObservation{Source: feedObservationSourceHLWS, Units: feedObservationUnitsBase, TimeBasis: feedObservationTimeReceipt, CadenceMs: feedObservationCadenceMs,
		WindowMs: 90 * day, CutoffMs: cutoff}
	flow := &marketSnapshotTradeFlow{WindowMs: 90 * day, CutoffMs: cutoff}
	premium := &marketSnapshotPremium{WindowMs: 90 * day, CutoffMs: cutoff}
	interestValue, level := 5000.0, 0.0
	for i := range bars {
		bar := &bars[i]
		units := int64(0)
		for at := bar.OpenMs; at <= bar.CloseMs && at < cutoff; at += minute {
			seq := uint64(at / minute)
			interestValue *= 1 + rng.NormFloat64()*0.001 + 0.0003
			interest.Samples = append(interest.Samples, feedObservationSample{RecvAtMs: at - 1000, Value: interestValue, Session: 1, Seq: seq})
			buy, sell := rng.Int63n(4e8), rng.Int63n(4e8)
			units += buy + sell
			if at+minute+feedTradeReorderGraceMs <= cutoff {
				flow.Intervals = append(flow.Intervals, marketSnapshotTradeInterval{StartMs: at, BuyUnits: buy, SellUnits: sell, Trades: 3, Hash: "x", FinalizedMs: at + minute + feedTradeReorderGraceMs, Status: "complete"})
			}
			level = level*0.5 + rng.NormFloat64()*0.0005
			mid := bar.Open * (1 + level)
			premium.Samples = append(premium.Samples, feedPremiumSample{T: at, Status: feedPremiumStatusSampled, FinalizedMs: at + 1,
				Quote:   &feedPremiumQuote{BidPx: text(mid*0.9999, 5), BidSz: "1", BidN: 1, AskPx: text(mid*1.0001, 5), AskSz: "1", AskN: 1, EventMs: at - 900, RecvMs: at - 800, Session: 1, Seq: seq},
				Context: &feedPremiumContext{OraclePx: text(bar.Open, 3), MarkPx: text(mid, 4), RecvMs: at - 500, Session: 1, Seq: seq}})
		}
		bar.Volume = float64(units) / 1e8
	}
	snap.observations = map[feedObservationKey]*marketSnapshotObservation{openInterestKeyFor(coin): interest}
	snap.tradeFlows = map[feedObservationKey]*marketSnapshotTradeFlow{tradeFlowKeyFor(coin): flow}
	snap.premiums = map[feedObservationKey]*marketSnapshotPremium{premiumKeyFor(coin): premium}

	today := cutoff / day * day
	artifact := &feedProfileArtifact{Coin: coin, SessionStartMs: today - day, SessionEndMs: today, Trades: 9, Units: 9e8, TradesHash: engineTestCalendar, FirstEventMs: today - day,
		LastEventMs: today - 1, CompleteMinutes: 1440, AvailableMs: today + feedTradeReorderGraceMs, Pairs: []feedProfilePair{
			{text(last.Close*0.98, 2), 2e8}, {text(last.Close*0.995, 2), 4e8}, {text(last.Close*1.02, 2), 3e8}}}
	artifact.SHA256 = feedProfileHash(feedProfileCanonicalText(coin, today-day, today, 9, "9", artifact.TradesHash, today-day, today-1, artifact.prices()))
	snap.profiles = map[feedObservationKey]*marketSnapshotProfile{volumeProfileKeyFor(coin): {WindowMs: 90 * day, CutoffMs: cutoff,
		Sessions: []feedProfileSessionSnapshot{{SessionStartMs: today - day, Status: feedProfileStatusAvailable, Artifact: artifact}}}}

	book := &marketSnapshotBook{CutoffMs: cutoff, CoverageFromMs: 1, Need: feedBookNeed{Source: feedBookSource, Contract: feedBookContract, TimeSemantics: feedBookTimeSemantics,
		IdentitySemantics: feedBookIdentitySemantics, WindowMs: 90 * day, Capacity: 4096, Depth: 5}}
	for i := range 6 {
		at := cutoff - 3000 + int64(i)*500
		o := feedBookObservation{Seq: uint64(i + 2), EventMs: at - 20, RecvMs: at, Session: 1, Identity: fmt.Sprintf("%064x", i+1), BidDepth: 5, AskDepth: 5}
		for k := range 5 {
			size := "900"
			if i < 3 {
				size = "300"
			}
			o.Bids = append(o.Bids, feedBookLevel{text(last.Close*(1-0.0001*float64(k+1)), 4), size, 2})
			o.Asks = append(o.Asks, feedBookLevel{text(last.Close*(1+0.0001*float64(k+1)), 4), "300", 2})
		}
		book.Obs = append(book.Obs, o)
	}
	snap.books = map[feedObservationKey]*marketSnapshotBook{l2BookKeyFor(coin): book}

	known, release := first.OpenMs-day, today+9*hour
	event := macroCalendarRecord{EventID: "a", EventType: "us_fomc_rate_statement", Revision: 1, Status: "scheduled", ScheduledLocal: time.UnixMilli(release).UTC().Format("2006-01-02T15:04:05"),
		SourceTimezone: "UTC", ScheduledUTCMs: release, KnownMs: &known, PublicationEvidence: "page", SourceID: "s"}
	event.RecordSHA256 = event.hash()
	quotes := &marketSnapshotMacro{Available: true, Schema: "macro_event_quotes/v1", ArtifactKind: "fixture", CutoffMs: cutoff, WindowMs: 90 * day}
	for _, bar := range bars {
		if bar.CloseMs < cutoff {
			quote := macroQuoteRecord{EventMs: bar.CloseMs - 500, RecvMs: bar.CloseMs - 400, Bid: text(bar.Close*0.9999, 4), Ask: text(bar.Close*1.0001, 4), SourceID: "q"}
			quote.RecordSHA256 = quote.hash()
			quotes.Quotes = append(quotes.Quotes, quote)
		}
	}
	snap.macro = map[feedMacroKey]*marketSnapshotMacro{macroQuoteKeyFor(coin, engineTestQuotes): quotes,
		macroCalendarKeyFor(engineTestCalendar): {Available: true, Schema: "macro_event_calendar/v1", ArtifactKind: "fixture", EventTypes: []string{event.EventType}, CutoffMs: cutoff,
			Coverage: []macroCoverage{{EventType: event.EventType, StartMs: 1, EndMs: cutoff + day}}, Calendar: []macroCalendarRecord{event}}}
}

// engineTestParams makes the strategies with sealed sections fit the test timeframe and history.
func engineTestParams(name, timeframe string) map[string]interface{} {
	interval, _ := hlCandleIntervalMs(timeframe)
	params := map[string]interface{}{}
	if catalog, err := strategyengine.DefaultCatalog(); err == nil {
		if entry, err := catalog.Entry(strategyengine.KindOpen, name); err == nil {
			// A strategy whose default interval fits keeps its bare and missing refs.
			if want, ok := strategyengine.PythonFloat(entry.DefaultParams[fixedIntervalParam]); ok && want != float64(interval) {
				params[fixedIntervalParam] = float64(interval)
			}
		}
	}
	more := map[string]map[string]interface{}{
		fundingRecordsStrategyName:        {"funding_window": 40.0, "z_entry": 1.0},
		cumulativeVolumeDeltaStrategyName: {"left_span": 1.0, "right_span": 1.0, "min_separation": 1.0, "delta_threshold": 0.0, "session_hours": 24.0},
		sweepAbsorptionStrategyName:       {"gap_window": 2.0, "sweep_window": 4.0, "max_sweep_bars": 2.0, "confirm_window": 2.0, "setup_expiry": 2.0, "sweep_atr_mult": 0.0},
		bitcoinLeadLagStrategyName:        {"training_bars": 48.0, "max_data_age_ms": 3_600_000.0},
		perpetualPremiumStrategyName:      {"entry_z": 0.5, "lookback_samples": 10.0},
		orderBookImbalanceStrategyName:    {"max_spread_bps": 50.0},
		openInterestBreakoutStrategyName:  {"price_lookback": 3.0, "oi_change_threshold": 0.0},
		macroEventBreakoutStrategyName: {"calendar_path": "/x", "calendar_sha256": engineTestCalendar, "quote_path": "/y", "quote_sha256": engineTestQuotes, "range_bars": 1.0,
			"cooldown_bars": 1.0},
	}
	for key, v := range more[name] {
		params[key] = v
	}
	if len(params) == 0 {
		return nil
	}
	return params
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
			Args: []string{name, coin, timeframe, "--mode=paper"}, StrategyEngine: strategyEngineGo, HTFFilter: n%2 == 0, ClosedBarDecisions: n%3 == 0,
			CloseStrategy: closes[n%len(closes)], InvertSignal: n%7 == 1, RegimeOverrideAllowed: rc != nil && n%4 == 1}
		if _, refused := closedBarUnsupportedOpenStrategies[name]; refused {
			sc.ClosedBarDecisions = false
		}
		params := engineTestParams(name, timeframe)
		if n%5 != 0 || params != nil {
			sc.OpenStrategy = StrategyRef{Name: name, Params: params}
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
			cases := engineTestCases("ETH", timeframe, fmt.Sprintf("m%d%d", i, j), rc, i*7+j*3, 0, time.Time{})
			cfg := &Config{IntervalSeconds: 300, MarketFeed: marketFeedWebsocket, Regime: rc, ATRMethod: []string{ATRMethodSimple, ATRMethodWilder}[j]}
			for _, c := range cases {
				cfg.Strategies = append(cfg.Strategies, c.sc)
			}
			req, err := deriveFeedRequirements(cfg)
			if err != nil {
				t.Fatalf("%s: %v", label, err)
			}
			key := feedKeyFor("ETH", timeframe)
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
			snap := engineTestSnapshot(req, key, shape, int64(i*10+j+1))
			bars := snap.keys[key].Bars
			cases = engineTestCases("ETH", timeframe, fmt.Sprintf("m%d%d", i, j), rc, i*7+j*3, bars[len(bars)-1].Close, snap.SealedAt)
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
				for _, d := range strategyEngineDifferences(comparableRegimeBundle(python), comparableRegimeBundle(engine)) {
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
				if got, why := strategyEngineRuns(c.sc, rc, feed); got != strategyEngineGo {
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
				for _, d := range strategyEngineDifferences(python, engine) {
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
