//go:build pyintegration

package main

import (
	"compress/gzip"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"strconv"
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

	sealed   time.Time
	recorded []feedBar
}

// engineTestSnapshot seals generated candles for each required key. The newest bar is the forming one, as in a real seal.
func engineTestSnapshot(req feedRequirements, signal marketFeedKey, shape engineMarketShape, seed int64) *marketSnapshot {
	sealed := time.UnixMilli(1_790_000_000_000 / 86_400_000 * 86_400_000).UTC().Add(shape.offset)
	if shape.recorded != nil {
		sealed = shape.sealed
	}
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
		if shape.recorded != nil {
			entry.Bars, count = mergeEngineCandles(shape.recorded, step), 0
			price = entry.Bars[len(entry.Bars)-1].Close
		}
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
	live string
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

const engineChildSite = `import importlib.abc, importlib.machinery, json, os, runpy, sys
_next = os.environ.get("ENGINE_NEXT_SITE", "")
if _next:
    runpy.run_path(_next)
_log = os.environ.get("ENGINE_CHILD_LOG", "")
if _log:
    with open(_log, "a") as fh:
        fh.write(json.dumps(sys.orig_argv[1:]) + "\n")


def _trade(kind):
    def send(self, symbol, *args, **kwargs):
        state = json.load(open(os.environ["LATR_FAKE_STATE"]))
        with open(os.environ["ENGINE_VENUE_LOG"], "a") as fh:
            fh.write(json.dumps([kind, symbol, [str(a) for a in args], sorted(map(str, kwargs.items())), sys.orig_argv[2:]]) + "\n")
        size = args[1] if kind != "market_close" else state["position"]
        oid = 9000 + sum(1 for _ in open(os.environ["ENGINE_VENUE_LOG"]))
        return {"status": "ok", "response": {"type": "order", "data": {"statuses": [{"filled": {"totalSz": str(size), "avgPx": str(state["px"]), "oid": oid}}]}}}
    return send


def _extend(cls):
    cls.market_open, cls.market_close_sized, cls.market_close = _trade("market_open"), _trade("market_close_sized"), _trade("market_close")
    cls.sized_close_price = lambda self, symbol, is_buy: 0.0
    cls.get_position_leverage = lambda self, symbol: None
    cls.update_leverage = lambda self, *args, **kwargs: None
    cls.set_order_expiry = lambda self, *args, **kwargs: None


class _LotFile(importlib.abc.MetaPathFinder):
    def find_spec(self, name, path, target=None):
        if name != "platforms.hyperliquid.adapter":
            return None
        for finder in sys.meta_path:
            spec = None if finder is self else finder.find_spec(name, path, target)
            if spec is not None:
                break
        else:
            return None
        original = spec.loader.exec_module

        def exec_module(module):
            original(module)
            module.META_CACHE_PATH = os.environ["ENGINE_HL_META"]
            module.sz_decimals_from_meta_cache.__defaults__ = (os.environ["ENGINE_HL_META"],)
            if module.HyperliquidExchangeAdapter.__name__ == "FakeHyperliquidExchangeAdapter":
                _extend(module.HyperliquidExchangeAdapter)

        spec.loader.exec_module = exec_module
        return spec


sys.meta_path.insert(0, _LotFile())
`

type engineChildren struct{ dir, meta, log, venue string }

func useEngineChildren(t *testing.T, lots map[string]int) *engineChildren {
	t.Helper()
	dir := t.TempDir()
	c := &engineChildren{dir: dir, meta: filepath.Join(dir, "hl_meta.json"), log: filepath.Join(dir, "children.jsonl"), venue: filepath.Join(dir, "venue.jsonl")}
	if err := os.WriteFile(filepath.Join(dir, "sitecustomize.py"), []byte(engineChildSite), 0o600); err != nil {
		t.Fatal(err)
	}
	c.setLots(t, lots)
	if previous := os.Getenv("PYTHONPATH"); previous != "" {
		t.Setenv("ENGINE_NEXT_SITE", filepath.Join(previous, "sitecustomize.py"))
	}
	t.Setenv("ENGINE_HL_META", c.meta)
	t.Setenv("ENGINE_CHILD_LOG", c.log)
	t.Setenv("ENGINE_VENUE_LOG", c.venue)
	t.Setenv("PYTHONPATH", dir)
	return c
}

func (c *engineChildren) setLots(t *testing.T, lots map[string]int) {
	t.Helper()
	universe := []map[string]any{{"name": "UNUSED", "szDecimals": 1}}
	for _, coin := range sortedStringKeys(lots) {
		universe = append(universe, map[string]any{"name": coin, "szDecimals": lots[coin]})
	}
	raw, err := json.Marshal(map[string]any{"ts": time.Now().Unix(), "meta": map[string]any{"universe": universe}, "spot_meta": map[string]any{"universe": []any{1}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(c.meta, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func (c *engineChildren) started(t *testing.T) []string { return engineLogLines(t, c.log) }

func (c *engineChildren) orders(t *testing.T) []string { return engineLogLines(t, c.venue) }

func engineLogLines(t *testing.T, path string) []string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if line != "" {
			out = append(out, line)
		}
	}
	return out
}

const engineLiveMark = 103.0

var engineLiveKinds = []struct {
	name     string
	side     string
	quantity float64
	close    string
	owner    bool
}{
	{"below lot", "long", 0.01, "tiered_tp_pct", false},
	{"below value", "short", 0.18, "tiered_tp_pct", false},
	{"exact threshold", "long", 0.2, "tiered_tp_pct", false},
	{"above threshold", "short", 0.22, "tiered_tp_pct", false},
	{"full close", "long", 0.01, "tiered_tp_pct", false},
	{"on-chain owner", "short", 0.01, "tiered_tp_atr", true},
	{"evaluator fallback", "long", 0.01, "tiered_tp_atr", false},
}

func engineLiveCases(cases []engineTestCase, seed int, last float64) []engineTestCase {
	out := make([]engineTestCase, 0, len(cases))
	for i, c := range cases {
		kind := engineLiveKinds[(i+seed)%len(engineLiveKinds)]
		sc := c.sc
		sc.Args = append(append([]string{}, sc.Args[:len(sc.Args)-1]...), "--mode=live")
		acknowledged := true
		sc.AllowNoEdge, sc.InvertSignal, sc.ClosedBarDecisions = &acknowledged, false, sc.ClosedBarDecisions && i%2 == 0
		if sc.Args[0] == "hold" {
			sc.Args[0] = sc.OpenStrategy.Name
		}
		first := 0.5
		if kind.name == "full close" {
			first = 1
		}
		tiers := []interface{}{map[string]interface{}{"profit_pct": 0.01, "close_fraction": first}, map[string]interface{}{"profit_pct": 9.0, "close_fraction": 1.0}}
		if kind.close == "tiered_tp_atr" {
			tiers = []interface{}{map[string]interface{}{"atr_multiple": 1.0, "close_fraction": first}, map[string]interface{}{"atr_multiple": 900.0, "close_fraction": 1.0}}
		}
		if strategyEngineNamesUnsupported(sc, nil) != "" {
			continue
		}
		sc.CloseStrategy = &StrategyRef{Name: kind.close, Params: map[string]interface{}{"tp_tiers": tiers}}
		cost := last / 1.05
		if kind.side == "short" {
			cost = last / 0.95
		}
		pos := PositionCtx{Side: kind.side, AvgCost: cost, Quantity: kind.quantity, InitialQuantity: kind.quantity, EntryATR: 1, RiskAnchorPrice: cost, Regime: "ranging"}
		if kind.owner {
			pos.OnChainTPResting = true
		} else if kind.close == "tiered_tp_atr" {
			pos.OnChainTPBlocked = hlOnChainTPBlockedTiersUnplaced
		}
		if i%3 == 0 {
			pos.StopATR = &stopATRRequest{V: liveATRStopRequestVersion, Timeframe: hyperliquidTimeframe(sc.Args), Period: liveATRStopATRPeriod, Method: ATRMethodSimple}
		}
		out = append(out, engineTestCase{sc: sc, pos: pos, live: kind.name})
	}
	return out
}

func TestStrategyEngineCheckMatchesPythonCheck(t *testing.T) {
	root := pyRepoRoot(t)
	t.Chdir(root)
	t.Run("binance_us_spot", bnCaseChecksMatchPython)
	t.Run("ibkr_options", ibCaseChecksMatchPython)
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
	lots := map[string]int{"ETH": 2}
	useEngineChildren(t, lots)
	useHLLotMetadataForTest(t, lots)
	liveKinds := map[string]int{"flip": 0, "stop observation": 0, "text label": 0, "unknown precision": 0, "gate detail": 0}
	for _, kind := range engineLiveKinds {
		liveKinds[kind.name] = 0
	}
	tally := &engineParity{signals: map[int]int{}}
	type marketRun struct {
		shape int
		coin  string
		live  bool
	}
	runs := []marketRun{{0, "ETH", false}, {1, "ETH", false}, {2, "ETH", false}, {3, "ETH", false}, {0, "ETH", true}, {1, "ETH", true}, {0, "BTC", true}}
	for i, run := range runs {
		shape := shapes[run.shape]
		for j, timeframe := range []string{"1h", "15m"} {
			rc := regimes[(i+j)%len(regimes)]
			label := fmt.Sprintf("%s %s %s live=%t regime=%d", shape.name, run.coin, timeframe, run.live, (i+j)%len(regimes))
			generate := func(last float64, sealed time.Time) []engineTestCase {
				out := engineTestCases(run.coin, timeframe, fmt.Sprintf("m%d%d", i, j), rc, i*7+j*3, last, sealed)
				if run.live {
					out = engineLiveCases(out, i*2+j, last)
				}
				return out
			}
			cases := generate(0, time.Time{})
			cfg := &Config{IntervalSeconds: 300, MarketFeed: marketFeedWebsocket, Regime: rc, ATRMethod: []string{ATRMethodSimple, ATRMethodWilder}[j]}
			for _, c := range cases {
				cfg.Strategies = append(cfg.Strategies, c.sc)
			}
			req, err := deriveFeedRequirements(cfg)
			if err != nil {
				t.Fatalf("%s: %v", label, err)
			}
			key := feedKeyFor(run.coin, timeframe)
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
			cases = generate(bars[len(bars)-1].Close, snap.SealedAt)
			feed := &marketFeedContext{Enabled: true, Requirements: req, Snapshot: snap, Interval: 300}

			raw, has := "", false
			if bundle, ok := strategyRegimeBundleRequest(cases[0].sc, rc); ok {
				bundle.ClosedHistory = true
				stdin, err := feed.regimeBundlePayload(bundle)
				if err != nil {
					t.Fatalf("%s: %v", label, err)
				}
				python, perr := runRegimeBundleCheck(context.Background(), bundle, stdin)
				if perr != nil {
					t.Fatalf("%s: regime bundle: Python %v", label, perr)
				}
				engine, gerr := runRegimeBundleEngine(bundle, feed.engineCycle(), python.At)
				if gerr != nil {
					t.Fatalf("%s: regime bundle: Go %v", label, gerr)
				}
				differences, err := engineDocumentDifferences(comparableRegimeBundle(python), comparableRegimeBundle(engine))
				if err != nil {
					t.Fatalf("%s: regime bundle: %v", label, err)
				}
				for _, d := range differences {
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
			if run.live {
				mark = engineLiveMark
			}
			lot := feed.lotReading(run.coin)
			tally.compare(t, label, cases, cfg, feed, batchKey, raw, has, mark, lot, func(c engineTestCase, python *HyperliquidResult) {
				countLiveKinds(t, label, c, python, lot.Known, liveKinds)
			})
		}
	}
	t.Logf("compared=%d held=%d closes=%d tier fills=%d signals=%v", tally.compared, tally.held, tally.closes, tally.fills, tally.signals)
	t.Logf("live kinds=%v", liveKinds)
	for kind, n := range liveKinds {
		if n == 0 {
			t.Errorf("no live case covers %s", kind)
		}
	}
	if tally.compared == 0 || tally.held == 0 || tally.closes == 0 || tally.fills == 0 || tally.signals[1] == 0 || tally.signals[-1] == 0 {
		t.Error("a kind of result has no case, so its parity is not proven")
	}
}

type engineParity struct {
	compared, held, closes, fills, partial, gated int
	signals                                       map[int]int
}

func (p *engineParity) compare(t *testing.T, label string, cases []engineTestCase, cfg *Config, feed *marketFeedContext, batchKey hlBatchKey, injected string, has bool, mark float64, lot hlLotLookup,
	visit func(c engineTestCase, python *HyperliquidResult)) {
	t.Helper()
	rc := cfg.Regime
	members := make([]StrategyConfig, len(cases))
	request := hlBatchRequest{Version: hlBatchProtocolVersionMarket}
	for n, c := range cases {
		members[n] = c.sc
		if got := strategyEngineSelect(c.sc, rc, feed); got.Engine != strategyEngineGo {
			t.Fatalf("%s %s: runs %+v", label, c.sc.ID, got)
		}
		slot, err := buildHyperliquidBatchSlotWithSide(c.sc, c.pos, rc, c.side)
		if err != nil {
			t.Fatal(err)
		}
		request.Slots = append(request.Slots, slot)
	}
	var err error
	if request.Market, err = feed.batchPayload(batchKey, members); err != nil {
		t.Fatalf("%s: %v", label, err)
	}
	decisionTF, _ := hlBatchDecisionRegimeTimeframe(members, rc)
	stdin, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	batch, stderr, err := runHyperliquidBatchCheck(pythonPriorityDefault, hyperliquidCheckScript, hlBatchSharedArgs(batchKey, rc, injected, has, mark, true, decisionTF), stdin)
	if err != nil {
		t.Fatalf("%s: %v", label, err)
	}
	if shared := batch.Error; shared != "" {
		_, _, err := runStrategyEngineCheck(cases[0].sc, cases[0].pos, rc, batchKey.ATRMethod, mark, cases[0].side, feed, lot)
		if err == nil || err.Error() != shared {
			t.Errorf("%s: Python shared error %q, Go %v", label, shared, err)
		}
		return
	}
	if len(batch.Results) != len(cases) {
		t.Fatalf("%s: %d results for %d cases\n%s", label, len(batch.Results), len(cases), stderr)
	}
	for n, c := range cases {
		python := batch.Results[n].HyperliquidResult
		engine, _, err := runStrategyEngineCheck(c.sc, c.pos, rc, batchKey.ATRMethod, mark, c.side, feed, lot)
		if (err != nil) != (python.Error != "") {
			t.Errorf("%s %s: Python error %q, Go error %v", label, c.sc.ID, python.Error, err)
			continue
		}
		if err != nil {
			continue
		}
		p.compared++
		p.signals[python.Signal]++
		if python.ClosedBar != nil && python.ClosedBar.Held {
			p.held++
		}
		if python.CloseFraction > 0 {
			p.closes++
		}
		if python.CloseTierFillPrice > 0 {
			p.fills++
		}
		if python.CloseGate != "" {
			p.gated++
		} else if python.CloseGateInput != nil {
			p.partial++
		}
		raw, err := engineRawOutput{Stdout: batch.stdout, SlotID: c.sc.ID}.document()
		if err != nil {
			t.Fatalf("%s %s: %v", label, c.sc.ID, err)
		}
		differences, err := compareEngineResults(raw, engine)
		if err != nil {
			t.Fatalf("%s %s: %v", label, c.sc.ID, err)
		}
		for _, d := range differences {
			t.Errorf("%s %s: %s: Python %s, Go %s", label, c.sc.ID, d.Field, d.Python, d.Go)
		}
		if p, g := engineValueText(python.CloseGateInput), engineValueText(engine.CloseGateInput); p != g {
			t.Errorf("%s %s: close_gate_input: Python %s, Go %s", label, c.sc.ID, p, g)
		}
		visit(c, &python)
	}
}

func recordedEngineCandles(t *testing.T, path string, intervalMs int64) []feedBar {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	zipped, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := csv.NewReader(zipped).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	var out []feedBar
	for _, row := range rows[1:] {
		v := make([]float64, len(row))
		for i, cell := range row {
			if v[i], err = strconv.ParseFloat(cell, 64); err != nil {
				t.Fatal(err)
			}
		}
		out = append(out, feedBar{OpenMs: int64(v[0]), CloseMs: int64(v[0]) + intervalMs - 1, HasClose: true, Open: v[2], High: v[3], Low: v[4], Close: v[5], Volume: v[6]})
	}
	return out
}

func mergeEngineCandles(bars []feedBar, intervalMs int64) []feedBar {
	var out []feedBar
	for _, b := range bars {
		open := b.OpenMs / intervalMs * intervalMs
		if len(out) == 0 || out[len(out)-1].OpenMs != open {
			b.OpenMs, b.CloseMs = open, open+intervalMs-1
			out = append(out, b)
			continue
		}
		last := &out[len(out)-1]
		last.High, last.Low, last.Close, last.Volume = math.Max(last.High, b.High), math.Min(last.Low, b.Low), b.Close, last.Volume+b.Volume
	}
	return out
}

func TestStrategyEngineReplaysRecordedCandles(t *testing.T) {
	root := pyRepoRoot(t)
	recorded := recordedEngineCandles(t, filepath.Join(root, "backtest", "testdata", "di_momentum_reach", "hl_eth_5m.csv.gz"), 300_000)
	meta, err := os.ReadFile(filepath.Join("testdata", "strategy_engine", "hl_meta_mainnet.json"))
	if err != nil {
		t.Fatal(err)
	}
	srv := newHLMetaServer(t, string(meta))
	useHLInfoURLs(t, srv.srv.URL, "http://127.0.0.1:1")
	previous := hlLotMetadata
	t.Cleanup(func() { hlLotMetadata = previous })
	hlLotMetadata = newHLLotMetadataCache(nil)
	refreshHLLotsForTest(t, hlLotMetadata)
	children := useEngineChildren(t, nil)
	file, err := json.Marshal(map[string]any{"ts": 1, "meta": json.RawMessage(meta), "spot_meta": map[string]any{"universe": []any{1}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(children.meta, file, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	tally, checks := &engineParity{signals: map[int]int{}}, 0
	for n, end := range []int{60, 95, 130, 165, 199} {
		window := recorded[:end]
		last := window[end-1]
		sealed := time.UnixMilli(last.OpenMs + 170_000).UTC()
		generate := func() []engineTestCase {
			out := engineLiveCases(engineTestCases("ETH", "5m", fmt.Sprintf("r%d", n), nil, n*5, last.Close, sealed), n, last.Close)
			for i := range out {
				out[i].pos.Quantity, out[i].pos.InitialQuantity = out[i].pos.Quantity/10, out[i].pos.InitialQuantity/10
			}
			return out
		}
		cases := generate()
		cfg := &Config{IntervalSeconds: 300, MarketFeed: marketFeedWebsocket, ATRMethod: ATRMethodSimple}
		for _, c := range cases {
			cfg.Strategies = append(cfg.Strategies, c.sc)
		}
		req, err := deriveFeedRequirements(cfg)
		if err != nil {
			t.Fatal(err)
		}
		key := feedKeyFor("ETH", "5m")
		for id, entry := range req.Strategies {
			entry.Timed = true
			req.Strategies[id] = entry
		}
		snap := engineTestSnapshot(req, key, engineMarketShape{name: "recorded", sealed: sealed, recorded: window}, int64(n+1))
		feed := &marketFeedContext{Enabled: true, Requirements: req, Snapshot: snap, Interval: 300}
		globalRegimeStore.resetForCycle(time.Now())
		lot := feed.lotReading("ETH")
		if !lot.Known || lot.SzDecimals != 4 {
			t.Fatalf("recorded metadata gives %+v", lot)
		}
		batchKey, _ := hlBatchKeyForStrategy(cases[0].sc, cfg)
		tally.compare(t, "candle "+time.UnixMilli(last.OpenMs).UTC().Format(time.RFC3339), cases, cfg, feed, batchKey, "", false, last.Close, lot, func(engineTestCase, *HyperliquidResult) {})
		checks += len(cases)
	}
	t.Logf("recorded candles: checks=%d compared=%d signals=%v closes=%d passing partial closes=%d gated partial closes=%d", checks, tally.compared, tally.signals, tally.closes, tally.partial, tally.gated)
	if tally.compared == 0 || tally.partial == 0 || tally.gated == 0 {
		t.Error("the replay must hold a passing and a gated partial close")
	}
}

func countLiveKinds(t *testing.T, label string, c engineTestCase, python *HyperliquidResult, known bool, kinds map[string]int) {
	t.Helper()
	if c.live == "" {
		if python.CloseGateInput != nil || python.CloseGate != "" {
			t.Errorf("%s %s: a paper check reports the live gate", label, c.sc.ID)
		}
		return
	}
	if python.StopATR != nil {
		kinds["stop observation"]++
	}
	if len(python.IndicatorLabels) > 0 {
		kinds["text label"]++
	}
	gated := python.CloseGate == venueCloseGateBelowMinimum
	switch c.live {
	case "full close":
		if python.CloseFraction != 1 || python.CloseGateInput != nil || gated {
			t.Errorf("%s %s: a full close must pass with no gate report, got fraction %g input %v", label, c.sc.ID, python.CloseFraction, python.CloseGateInput)
		}
	case "on-chain owner":
		if python.CloseOwner != hlCloseOwnerOnChainTP || python.CloseFraction != 0 || python.CloseGateInput != nil {
			t.Errorf("%s %s: the on-chain owner must suppress the evaluator, got owner %q fraction %g", label, c.sc.ID, python.CloseOwner, python.CloseFraction)
		}
	default:
		want := known && (c.live == "below lot" || c.live == "below value" || c.live == "evaluator fallback")
		if gated != want || python.CloseGateInput == nil || (python.CloseGateInput.LotDecimals != nil) != known || gated == (python.CloseFraction > 0) {
			t.Errorf("%s %s (%s): gated=%t want %t, fraction %g, input %s", label, c.sc.ID, c.live, gated, want, python.CloseFraction, engineValueText(python.CloseGateInput))
		}
		if gated && python.CloseGateDetail != nil {
			kinds["gate detail"]++
		}
		if !known {
			kinds["unknown precision"]++
		}
		if opposite := map[string]string{"long": "short", "short": "long"}[c.pos.Side]; python.OpenAction == opposite {
			kinds["flip"]++
		}
	}
	kinds[c.live]++
}
