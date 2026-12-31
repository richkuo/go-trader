package main

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"trading-scheduler/strategyengine"
)

const (
	spotCheckScript         = "shared_scripts/check_strategy.py"
	pairsSpreadStrategyName = "pairs_spread"
	regimePlatformBinanceUS = "binanceus"
	engineErrorPrefix       = "strategy engine: "
	pairColumn              = "close_b"
)

var spotEngineMarket = &engineMarket{
	platform:      "spot",
	closureRule:   strategyengine.RuleOpeningTime,
	textColumns:   []string{"vsb_reason", "invfvg_reason"},
	fullPrecision: []string{"vsb_", "invfvg_"},
	currentTiming: func(timeframe string, closedBar bool) strategyengine.Timing {
		interval := strategyengine.FixedDurationMS(timeframe)
		if closedBar || interval == 0 {
			return strategyengine.Timing{NoTimeZone: true}
		}
		return strategyengine.Timing{IntervalMS: interval, TimestampKind: strategyengine.TimestampOpen, NoTimeZone: true}
	},
	closedFrame: func(selection *strategyengine.ClosedSelection) (*strategyengine.Frame, error) {
		return strategyengine.NewFrame(selection.Rows, nil, strategyengine.Timing{NoTimeZone: true})
	},
	checkTiming:   func([][]float64, *strategyengine.SealedTiming, string) error { return nil },
	barTime:       func(ms int64) string { return strings.TrimSuffix(pythonISOTime(ms), "+00:00") },
	historySource: regimePlatformBinanceUS,
}

func strategyEngineSpot(sc StrategyConfig) bool {
	return sc.Type == "spot" && sc.Platform == regimePlatformBinanceUS
}

type spotCheckArgs struct {
	strategy, symbol, timeframe, pair string
}

func parseSpotCheckArgs(args []string) (spotCheckArgs, bool) {
	var words []string
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--mode" && i+1 < len(args) && len(words) >= 3:
			i++
		case strings.HasPrefix(args[i], "--mode=") && len(words) >= 3:
		case args[i] == "" || strings.HasPrefix(args[i], "-") || strings.TrimSpace(args[i]) != args[i]:
			return spotCheckArgs{}, false
		default:
			words = append(words, args[i])
		}
	}
	if len(words) != 3 && len(words) != 4 {
		return spotCheckArgs{}, false
	}
	out := spotCheckArgs{strategy: words[0], symbol: words[1], timeframe: words[2]}
	if len(words) == 4 {
		out.pair = words[3]
	}
	return out, true
}

func strategyEngineSpotUnsupported(sc StrategyConfig, rc *RegimeConfig) string {
	args, ok := parseSpotCheckArgs(sc.Args)
	regimeTF := closedBarDecisionRegimeTimeframe(sc, rc)
	switch {
	case portfolioScopeFor(sc) != ScopePaper || edgeGateModeForStrategy(sc).Kind != edgeGateModePaper:
		return "the Go engine runs paper checks only on Binance US spot"
	case strings.TrimSpace(sc.Script) != spotCheckScript:
		return fmt.Sprintf("script %q is not the built-in check", sc.Script)
	case !ok:
		return "args must be a strategy, a symbol, a timeframe, an optional second symbol and an optional --mode"
	case !candleLengthKnown(args.timeframe):
		return fmt.Sprintf("timeframe %q has no known length", args.timeframe)
	case regimeTF != "" && !candleLengthKnown(regimeTF):
		return fmt.Sprintf("regime timeframe %q has no known length", regimeTF)
	case rc != nil && rc.Enabled && regimeConfigHasSpans(regimeConfigForStrategy(sc, rc)):
		return "a regime window span is not resolved"
	}
	return strategyEngineNamesUnsupported(sc, rc)
}

func strategyEngineSpotConfigError(sc StrategyConfig, cfg *Config) string {
	mode := normalizeStrategyEngine(sc.StrategyEngine)
	if mode != strategyEngineGo {
		return fmt.Sprintf(`%q is refused for Binance US spot; use "python" or "go"`, mode)
	}
	if binanceUSClientReads(cfg) != binanceUSReadsGo {
		return hlHeldText(`"go" needs binanceus_client.reads "go"`, binanceUSClientDefaultHold(cfg))
	}
	if why := strategyEngineSpotUnsupported(sc, regimeConfigOf(cfg)); why != "" {
		return `"go" is refused: ` + why
	}
	return ""
}

type spotCandlePlan struct {
	args           spotCheckArgs
	limit          int
	signal         candleNeed
	pair           *candleNeed
	decisionRegime *candleNeed
	htf            *candleNeed
}

func spotCandleNeeds(sc StrategyConfig, rc *RegimeConfig) spotCandlePlan {
	args, _ := parseSpotCheckArgs(sc.Args)
	p := spotCandlePlan{args: args, limit: engineCandleLimit(sc, rc)}
	extra := 0
	if sc.ClosedBarDecisions {
		extra = 1
	}
	p.signal = candleNeed{args.symbol, args.timeframe, p.limit + extra, candleRankSignal}
	open := effectiveOpenStrategy(sc)
	if open == pairsSpreadStrategyName && args.pair != "" {
		p.pair = &candleNeed{args.pair, args.timeframe, p.limit + extra, candleRankSignal}
	}
	if tf := closedBarDecisionRegimeTimeframe(sc, rc); sc.ClosedBarDecisions && tf != "" && tf != args.timeframe {
		p.decisionRegime = &candleNeed{args.symbol, tf, p.limit + extra, candleRankDecision}
	}
	if sc.HTFFilter && !slices.Contains(engineHTFExcluded, open) {
		p.htf = &candleNeed{args.symbol, strategyengine.HigherTimeframe(args.timeframe), strategyengine.HTFLimit + extra, candleRankDecision}
	}
	return p
}

func (p spotCandlePlan) needs() []candleNeed {
	out := []candleNeed{p.signal}
	for _, need := range []*candleNeed{p.pair, p.decisionRegime, p.htf} {
		if need != nil {
			out = append(out, *need)
		}
	}
	return out
}

func spotBundleNeed(req regimeBundleRequest) candleNeed {
	if req.Key.Platform == regimePlatformIBKR {
		return candleNeed{optionCandleSymbol(req.Key.Symbol), req.Key.Timeframe, req.OhlcvLimit, candleRankOptions}
	}
	return candleNeed{req.Key.Symbol, req.Key.Timeframe, req.OhlcvLimit, candleRankBundle}
}

func newVenueEngineCycle(market *engineMarket, candles *candleCycle) *engineCycle {
	c := newEngineCycle(nil)
	c.market, c.candles = market, candles
	return c
}

func (c *marketFeedContext) startSpotCandles(due []StrategyConfig, cfg *Config) {
	var needs []candleNeed
	for _, sc := range due {
		if strategyEngineSpot(sc) && strategyEngineVenueInGo(sc, cfg.Regime) {
			needs = append(needs, spotCandleNeeds(sc, cfg.Regime).needs()...)
		}
	}
	if needs = append(needs, c.options.needs()...); len(needs) == 0 {
		return
	}
	for _, req := range collectRegimeBundleRequests(due, cfg.Regime) {
		if venueRegimePlatform(req.Key) && req.Key.Platform != regimePlatformRobinhood && regimeBundleEngine(req, due, cfg.Regime, c) == strategyEngineGo {
			needs = append(needs, spotBundleNeed(req))
		}
	}
	priced := len(configuredPriceSymbols(cfg.Strategies, laneBinanceUS))
	if c.prices != nil {
		priced = len(c.prices.plan.symbols(laneBinanceUS))
	}
	c.readSpotCandles(needs, priced)
	c.joinSpotTail(due, cfg)
	report, candles, budget, options := make(chan struct{}), c.spot.candles, binanceUSVenue.budget, c.options
	if options != nil {
		options.start(shutdownReadOnlyCtx, binanceUSVenue, candles)
	}
	c.spotReport = report
	go func() {
		defer close(report)
		candles.finish()
		printSpotCandles(candles, budget.view(), time.Since(candles.started))
		if options != nil {
			<-options.finished
			options.report()
		}
	}()
}

func (c *marketFeedContext) readSpotCandles(needs []candleNeed, pricedSymbols int) {
	client := binanceUSVenue
	client.budget.setReserve(binanceUSMarketsWeight + 2*binanceUSTickerWeight*pricedSymbols)
	source := binanceUSCandles{client}
	if c.prices == nil || c.prices.batchEnded() {
		c.spot = newVenueEngineCycle(spotEngineMarket, startCandleCycle(shutdownReadOnlyCtx, source, needs, client.budget.now(), client.batchTimeout))
		return
	}
	c.spot = newVenueEngineCycle(spotEngineMarket, startCandleCycleAfter(shutdownReadOnlyCtx, c.prices.binanceUS.ended, source, needs, client.budget.now, client.batchTimeout))
}

func (c *marketFeedContext) finishSpotCandles() {
	if c == nil {
		return
	}
	for _, report := range []chan struct{}{c.spotReport, c.yahooReport, c.stockReport} {
		if report != nil {
			<-report
		}
	}
}

func printSpotCandles(candles *candleCycle, budget venueRequestBudgetView, took time.Duration) {
	failed, reasons := 0, ""
	for _, e := range candles.entries {
		if e.err != nil {
			failed++
			reasons += fmt.Sprintf("[binanceus-candles] WARN: %s %s: %v\n", e.symbol, e.key.Timeframe, e.err)
		}
	}
	fmt.Printf("[binanceus-candles] keys=%d failed=%d used_weight=%d/%d seconds=%.1f\n%s", len(candles.entries), failed, budget.Used, budget.Limit, took.Seconds(), reasons)
}

func runSpotEngineCheck(sc StrategyConfig, posCtx PositionCtx, rc *RegimeConfig, atrMethod string, feed *marketFeedContext) (*SpotResult, string, error) {
	in, notes, err := prepareSpotEngineCheck(sc, posCtx, rc, atrMethod, strategyEngineSpotUnsupported)
	if err != nil {
		return nil, notes, err
	}
	if feed == nil || feed.spot == nil {
		return nil, "", fmt.Errorf("no candle was read for this check")
	}
	result, notes, err := in.decide(feed.spot, hlLotLookup{}, nil)
	if err != nil {
		return nil, notes, err
	}
	return &SpotResult{StrategyDecisionFields: result.StrategyDecisionFields, Strategy: result.Strategy, Symbol: result.Symbol, Timeframe: result.Timeframe, Signal: result.Signal,
		Price: result.Price, Indicators: result.Indicators, IndicatorLabels: result.IndicatorLabels, Timestamp: result.Timestamp, raw: result.raw}, notes, nil
}

func prepareSpotEngineCheck(sc StrategyConfig, posCtx PositionCtx, rc *RegimeConfig, atrMethod string, unsupported func(StrategyConfig, *RegimeConfig) string) (in *engineCheckInput, notes string, err error) {
	defer recoverStrategyEngine(&notes, &err)
	if why := unsupported(sc, rc); why != "" {
		return nil, "", fmt.Errorf("%s", why)
	}
	plan := spotCandleNeeds(sc, rc)
	in = &engineCheckInput{id: sc.ID, pos: posCtx, symbol: plan.args.symbol, tf: plan.args.timeframe, limit: plan.limit, atr: atrMethod,
		decisionTF: closedBarDecisionRegimeTimeframe(sc, rc), spot: &plan}
	in.pos.RestingTP, in.pos.StopATR = nil, nil
	in.slot = hlBatchSlot{ID: sc.ID, Strategy: plan.args.strategy, Mode: string(portfolioScopeFor(sc)), HTFFilter: sc.HTFFilter, RegimeATRWindow: hlBatchRegimeATRWindow(sc, rc), ClosedBar: sc.ClosedBarDecisions}
	refs, err := buildStrategyRefsArg(sc, "", false)
	if err != nil {
		return nil, "", fmt.Errorf("strategy refs: %w", err)
	}
	if len(refs) == 2 {
		in.slot.StrategyRefs = json.RawMessage(refs[1])
	}
	in.slot.setPosition(sc, posCtx)
	if err = in.ownPosition(); err != nil {
		return nil, "", err
	}
	if rc != nil && rc.Enabled {
		in.regimeEnabled, in.regimeWindows = true, regimeWindowsSpecJSON(regimeConfigForStrategy(sc, rc))
	}
	if raw, injected := globalRegimeStore.InjectionJSONForStrategy(sc, rc); injected {
		in.injectedRegime = &raw
	}
	return in, "", nil
}

func (e *engineCheck) spotSignal() (*engineSignalState, error) {
	plan := e.spot
	frame, err := e.cycle.candleFrame(plan.signal)
	if err != nil {
		return nil, err
	}
	key := engineSignalKey{Key: frame.key, Limit: e.limit, Rows: len(frame.rows), Timed: e.slot.ClosedBar}
	var pair *engineFrame
	if plan.pair != nil {
		if pair, err = e.cycle.candleFrame(*plan.pair); err != nil {
			return nil, fmt.Errorf("secondary symbol %s: %w", plan.pair.Symbol, err)
		}
		if len(pair.rows) == 0 {
			return nil, fmt.Errorf("No data returned for secondary symbol %s", plan.pair.Symbol)
		}
		key.Pair = pair.key
	} else if e.openName() == pairsSpreadStrategyName && e.cycle.market == spotEngineMarket {
		e.note("Warning: pairs_spread requires a secondary symbol (symbol_b); degrading to self-mean-reversion. Pass a 4th argument to enable proper stat-arb (e.g. ETH/USDT for a BTC/USDT primary).")
	}
	return e.cycle.signal(frame, pair, plan.args.pair, key), nil
}

func joinPairCloses(rows, pair [][]float64) ([][]float64, map[string][]float64) {
	closes := make(map[float64]float64, len(pair))
	for _, row := range pair {
		closes[row[0]] = row[4]
	}
	var joined [][]float64
	var column []float64
	for _, row := range rows {
		if v, ok := closes[row[0]]; ok {
			joined, column = append(joined, row), append(column, v)
		}
	}
	return joined, map[string][]float64{pairColumn: column}
}

func (c *engineCycle) closedPair(own *strategyengine.ClosedSelection, pair *engineFrame, key engineSignalKey, symbol string) (*strategyengine.Frame, error) {
	other, err := c.selectClosed(pair, key.Key.Timeframe, own.CutoffMS, key.Limit, strategyengine.MinClosedRows)
	if err != nil {
		return nil, err
	}
	if other.BoundaryMS != own.BoundaryMS {
		return nil, fmt.Errorf("paired frame %s closes at %d, primary closes at %d", symbol, other.BoundaryMS, own.BoundaryMS)
	}
	rows, extra := joinPairCloses(own.Rows, other.Rows)
	if len(rows) < strategyengine.MinClosedRows || int64(rows[len(rows)-1][0]) != own.BarOpenMS {
		return nil, fmt.Errorf("paired frames do not align on the selected closed bar")
	}
	return strategyengine.NewFrame(rows, extra, strategyengine.Timing{NoTimeZone: true})
}
