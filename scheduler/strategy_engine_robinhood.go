package main

import (
	"fmt"
	"os"
	"time"

	"trading-scheduler/strategyengine"
)

const (
	regimePlatformRobinhood    = "robinhood"
	yahooClosedSettleMs        = 20_000
	robinhoodLiveEngineReason  = "live Robinhood checks run in Python until Part 2 of #2321"
	robinhoodNoEngineSetting   = "no engine setting for Robinhood"
	robinhoodOptionsEngineText = "Robinhood options have no Go check yet"
)

var robinhoodEngineMarket = &engineMarket{
	platform:      spotEngineMarket.platform,
	closureRule:   strategyengine.RuleOpeningTime,
	textColumns:   spotEngineMarket.textColumns,
	fullPrecision: spotEngineMarket.fullPrecision,
	currentTiming: func(timeframe string, closedBar bool) strategyengine.Timing {
		if interval := strategyengine.FixedDurationMS(timeframe); closedBar && interval > 0 {
			return strategyengine.Timing{IntervalMS: interval, TimestampKind: strategyengine.TimestampOpen}
		}
		return strategyengine.Timing{}
	},
	closedFrame: func(selection *strategyengine.ClosedSelection) (*strategyengine.Frame, error) {
		return strategyengine.NewFrame(selection.Rows, nil, strategyengine.Timing{IntervalMS: selection.IntervalMS, TimestampKind: strategyengine.TimestampOpen})
	},
	checkTiming:   spotEngineMarket.checkTiming,
	barTime:       pythonISOTime,
	historySource: regimePlatformRobinhood,
	closedRefused: robinhoodClosedBarRefusedTimeframes,
	freshClosed:   yahooNewestClosed,
}

func yahooNewestClosed(selection *strategyengine.ClosedSelection, timeframe string, atMs, cutoffMs int64) error {
	newest := atMs - atMs%selection.IntervalMS
	switch {
	case selection.BoundaryMS != newest:
		return fmt.Errorf("the newest completed %s bar (closed %s) is missing from the Yahoo rows; the newest closed row ends %s", timeframe, candleTimeText(newest), candleTimeText(selection.BoundaryMS))
	case selection.FormingRows < 1:
		return fmt.Errorf("Yahoo has not started the %s bar that opens %s, so the %s bar that closed then can still change", timeframe, candleTimeText(newest), timeframe)
	case newest+yahooClosedSettleMs > cutoffMs:
		return fmt.Errorf("the newest %s bar closed %s is inside the %ds Yahoo settle window at the cutoff %s", timeframe, candleTimeText(newest), yahooClosedSettleMs/1000, candleTimeText(cutoffMs))
	}
	return nil
}

func strategyEngineRobinhood(sc StrategyConfig) bool {
	return sc.Platform == regimePlatformRobinhood && (sc.Type == "spot" || sc.Type == "options")
}

func strategyEngineRobinhoodUnsupported(sc StrategyConfig, rc *RegimeConfig) string {
	args, ok := parseSpotCheckArgs(sc.Args)
	switch {
	case sc.Type != "spot":
		return robinhoodOptionsEngineText
	case portfolioScopeFor(sc) != ScopePaper:
		return robinhoodLiveEngineReason
	case !robinhoodCandleCheckStrategy(sc):
		return fmt.Sprintf("script %q is not the built-in check", sc.Script)
	case !ok || args.pair != "" || edgeGateModeForStrategy(sc).Kind == edgeGateModeInvalid:
		return "args must be a strategy, a coin, a timeframe and an optional --mode"
	case rc != nil && rc.Enabled && regimeConfigHasSpans(regimeConfigForStrategy(sc, rc)):
		return "a regime window span is not resolved"
	}
	return strategyEngineNamesUnsupported(sc, rc)
}

func robinhoodDecidesInGo(sc StrategyConfig, rc *RegimeConfig) bool {
	return strategyEngineRobinhood(sc) && strategyEngineVenueInGo(sc, rc)
}

func strategyEngineRobinhoodStartupLines(cfg *Config) []string {
	var out []string
	readers := false
	for _, sc := range cfg.Strategies {
		if !strategyEngineRobinhood(sc) {
			continue
		}
		readers = true
		if normalizeStrategyEngine(sc.StrategyEngine) != "" {
			out = append(out, fmt.Sprintf("[strategy-engine] WARN: %s: strategy_engine %q has no effect, because Robinhood has no engine setting; remove it", sc.ID, sc.StrategyEngine))
		}
	}
	if readers && normalizeStrategyEngine(cfg.StrategyEngine) == strategyEnginePython {
		out = append(out, `[strategy-engine] the root strategy_engine "python" has no effect on Robinhood strategies`)
	}
	return out
}

func (c *marketFeedContext) startYahooCandles(due []StrategyConfig, cfg *Config) {
	var needs []candleNeed
	plans := map[string][]candleNeed{}
	for _, sc := range due {
		if robinhoodDecidesInGo(sc, cfg.Regime) {
			plans[sc.ID] = spotCandleNeeds(sc, cfg.Regime).needs()
			needs = append(needs, plans[sc.ID]...)
		}
	}
	if len(needs) == 0 {
		return
	}
	for _, req := range collectRegimeBundleRequests(due, cfg.Regime) {
		if req.Key.Platform == regimePlatformRobinhood && venueRegimePlatform(req.Key) && regimeBundleEngine(req, due, cfg.Regime, c) == strategyEngineGo {
			needs = append(needs, spotBundleNeed(req))
		}
	}
	c.readYahooCandles(needs)
	candles := c.yahoo.candles
	source := candles.source.(*yahooCandles)
	for _, sc := range due {
		plan, ok := plans[sc.ID]
		if !ok {
			continue
		}
		reader := tailReader{id: sc.ID, stop: func() { candles.stop(errYahooWaitEnded) }, wait: func() {
			for _, need := range plan {
				candles.wait(need.Symbol, need.Timeframe)
			}
		}}
		if req, ok := strategyRegimeBundleRequest(sc, cfg.Regime); ok {
			reader.bundle = req.Key
		}
		c.joinTail(reader)
	}
	report := make(chan struct{})
	c.yahooReport = report
	go func() {
		defer close(report)
		candles.finish()
		text := yahooCandleReport(candles, source, time.Since(candles.started))
		fmt.Fprint(os.Stdout, text)
	}()
}

func (c *marketFeedContext) readYahooCandles(needs []candleNeed) {
	client := yahooVenue
	c.yahoo = newVenueEngineCycle(robinhoodEngineMarket, startCandleCycle(shutdownReadOnlyCtx, newYahooCandles(client, needs), needs, client.budget.now(), client.batchTimeout))
}

func runRobinhoodEngineCheck(sc StrategyConfig, posCtx PositionCtx, rc *RegimeConfig, atrMethod string, feed *marketFeedContext) (*HyperliquidResult, string, error) {
	in, notes, err := prepareSpotEngineCheck(sc, posCtx, rc, atrMethod, strategyEngineRobinhoodUnsupported)
	if err != nil {
		return nil, notes, err
	}
	if feed == nil || feed.yahoo == nil {
		return nil, "", fmt.Errorf("no candle was read for this check")
	}
	candles := feed.yahoo.candles
	candles.wait(in.symbol, in.tf)
	in.mark = candles.source.(*yahooCandles).price(in.symbol, in.tf)
	result, notes, err := in.decide(feed.yahoo, hlLotLookup{}, nil)
	if err != nil {
		return nil, notes, err
	}
	result.Platform = regimePlatformRobinhood
	return result, notes, nil
}

func runRobinhoodDecision(sc StrategyConfig, prices map[string]float64, posCtx PositionCtx, regime *RegimeConfig, atrMethod string, notifier *MultiNotifier, logger *StrategyLogger, feed *marketFeedContext) (*RobinhoodResult, string, float64, bool) {
	if observeStrategyEngine(sc, regime, feed, logger).Engine != strategyEngineGo {
		return runRobinhoodCheck(sc, prices, posCtx, regime, atrMethod, notifier, logger)
	}
	decided, notes, err := runRobinhoodEngineCheck(sc, posCtx, regime, atrMethod, feed)
	strategyEngineStatus.checked(sc.ID, err != nil)
	result := &RobinhoodResult{}
	if err != nil {
		result.Error = engineErrorPrefix + err.Error()
	} else {
		result = &RobinhoodResult{StrategyDecisionFields: decided.StrategyDecisionFields, Strategy: decided.Strategy, Symbol: decided.Symbol, Timeframe: decided.Timeframe, Signal: decided.Signal,
			Price: decided.Price, Indicators: decided.Indicators, Mode: decided.Mode, Platform: decided.Platform, Timestamp: decided.Timestamp}
	}
	return finishRobinhoodCheck(sc, prices, notifier, logger, result, notes, func() {})
}
