package main

import (
	"cmp"
	"errors"
	"slices"
)

var errPriceWaitEnded = errors.New("no Binance US reply before the wait of this cycle ended")

func holdIncrease(signal *int, closeFraction *float64, posQty float64, posSide string, allowsLong, allowsShort bool) (held, closes bool) {
	if !pausedBlocksSignal(*signal, *closeFraction, posQty, posSide, allowsLong, allowsShort) {
		return false, false
	}
	if reversesPosition(*signal, posQty, posSide) {
		*closeFraction = 1
		return true, true
	}
	*signal = 0
	return true, false
}

func reversesPosition(signal int, posQty float64, posSide string) bool {
	return posQty > 0 && signal > 0 == (posSide == "short")
}

func (sr *scopeCycleRisk) holdNotional(signal *int, closeFraction *float64, posQty float64, posSide string, allowsLong, allowsShort bool) (held, closes bool) {
	if !sr.NotionalBlocked {
		return false, false
	}
	return holdIncrease(signal, closeFraction, posQty, posSide, allowsLong, allowsShort)
}

func (sr *scopeCycleRisk) holdEntry(sc StrategyConfig, signal *int, closeFraction *float64, posQty float64, posSide string, allowsLong, allowsShort bool) (why string, closes bool) {
	if sr == nil || !pausedBlocksSignal(*signal, *closeFraction, posQty, posSide, allowsLong, allowsShort) {
		return "", false
	}
	why = sr.entryHoldFor(sc.ID)
	if why == "" && reversesPosition(*signal, posQty, posSide) && sc.Type != "futures" && len(sr.ExposureCapStatus.Gaps) > 0 {
		why = exposureCapGapDetail(sr.ExposureCapStatus)
	}
	if why == "" {
		return "", false
	}
	_, closes = holdIncrease(signal, closeFraction, posQty, posSide, allowsLong, allowsShort)
	switch {
	case sr.Pending == "":
	case closes:
		sr.reversedByPending = append(sr.reversedByPending, sc.ID)
	case posQty <= 0 || sc.AllowScaleIn || sc.ScaleIn != nil:
		sr.heldByPending = append(sr.heldByPending, sc.ID)
	}
	return why, closes
}

func (sr *scopeCycleRisk) runsAgain(sc StrategyConfig, s *StrategyState) bool {
	return slices.Contains(sr.heldByPending, sc.ID) || slices.Contains(sr.reversedByPending, sc.ID) && !strategyHasOpenPositions(s)
}

func logNotionalHold(logger *StrategyLogger, signalStr string, closes bool) string {
	if closes {
		logger.Warn("Notional cap: the %s reversal only closes the open position — new opens blocked, exits continue (#1344)", signalStr)
		return "notional cap: " + signalStr + " reversal only closes the open position"
	}
	logger.Warn("Notional cap: %s signal suppressed — new opens blocked, exits continue (#1344)", signalStr)
	return "notional cap: " + signalStr + " signal suppressed"
}

func logPriceHold(logger *StrategyLogger, signalStr, why string, closes bool) {
	if closes {
		logger.Warn("Price hold: the %s reversal only closes the open position, and the new entry waits — %s (#2329)", signalStr, why)
		return
	}
	logger.Warn("Price hold: %s signal suppressed — %s; closes, stops, ratchet and protection continue (#2329)", signalStr, why)
}

type partitionDecisions struct {
	reads   *priceReads
	lanes   map[RiskPartition][]markLane
	waiting []RiskPartition
	kept    []RiskPartition
}

func newPartitionDecisions(reads *priceReads, parts []RiskPartition, cfgs []StrategyConfig) *partitionDecisions {
	d := &partitionDecisions{reads: reads, lanes: map[RiskPartition][]markLane{}, waiting: slices.Clone(parts)}
	for _, part := range parts {
		var ids []string
		for _, sc := range strategiesInPartition(cfgs, part) {
			ids = append(ids, sc.ID)
		}
		d.lanes[part] = reads.plan.heldLanes(ids...)
	}
	return d
}

func (d *partitionDecisions) take(now func(part RiskPartition) bool) []RiskPartition {
	var out []RiskPartition
	d.waiting = slices.DeleteFunc(d.waiting, func(part RiskPartition) bool {
		if !d.reads.ready(d.lanes[part]...) && (now == nil || !now(part)) {
			return false
		}
		out = append(out, part)
		return true
	})
	return out
}

func (d *partitionDecisions) keepBooks(part RiskPartition) {
	if !d.reads.ready(d.lanes[part]...) && !slices.Contains(d.kept, part) {
		d.kept = append(d.kept, part)
	}
}

func (d *partitionDecisions) takeKept() []RiskPartition {
	var out []RiskPartition
	d.kept = slices.DeleteFunc(d.kept, func(part RiskPartition) bool {
		if !d.reads.ready(d.lanes[part]...) {
			return false
		}
		out = append(out, part)
		return true
	})
	return out
}

func (d *partitionDecisions) pendingText(part RiskPartition) string {
	var open []markLane
	for _, lane := range d.lanes[part] {
		if !d.reads.ready(lane) {
			open = append(open, lane)
		}
	}
	return laneNames(open)
}

func (c *marketFeedContext) awaitPrices(sc StrategyConfig, rc *RegimeConfig, lanes []markLane) {
	reads := c.prices
	if c.tail != nil {
		for i, r := range c.tail.readers {
			if r.id != sc.ID {
				continue
			}
			c.tail.readers[i].wait = func() {
				r.wait()
				reads.wait(lanes...)
			}
			c.tail.readers[i].stop = func() {
				r.stop()
				reads.stop(lanes...)
			}
			return
		}
	}
	reader := tailReader{id: sc.ID, prices: true, wait: func() { reads.wait(lanes...) }, stop: func() { reads.stop(lanes...) }}
	if req, ok := strategyRegimeBundleRequest(sc, rc); ok {
		reader.bundle = req.Key
	}
	c.joinTail(reader)
}

func (c *marketFeedContext) joinPriceTail(due []StrategyConfig, rc *RegimeConfig, state *AppState, d *partitionDecisions) {
	pending := map[RiskPartition]bool{}
	for _, part := range append(slices.Clone(d.waiting), d.kept...) {
		pending[part] = true
		lanes := d.lanes[part]
		c.joinTail(tailReader{id: priceTailReaderID + "|" + part.String(), wait: func() { d.reads.wait(lanes...) }, stop: func() { d.reads.stop(lanes...) }})
	}
	for _, sc := range due {
		part, lanes := partitionFor(sc), d.reads.plan.heldLanes(sc.ID)
		s := state.Strategies[sc.ID]
		if slices.Contains(d.waiting, part) && (sc.Type == "options" || s == nil || !strategyHasOpenPositions(s)) {
			lanes = append(lanes, d.lanes[part]...)
		}
		if !d.reads.ready(lanes...) {
			c.awaitPrices(sc, rc, lanes)
		}
	}
	for _, sc := range due {
		source := replayMirrorSourceID(sc)
		if source == "" || source == sc.ID || c.readsInTail(sc.ID) || !c.readsInTail(source) {
			continue
		}
		ran := c.tail.finished(source)
		c.joinTail(tailReader{id: sc.ID, wait: func() { <-ran }, stop: func() {}})
	}
}

func (t *marketTail) finished(id string) chan struct{} {
	if t.ran == nil {
		t.ran = map[string]chan struct{}{}
	}
	if t.ran[id] == nil {
		t.ran[id] = make(chan struct{})
	}
	return t.ran[id]
}

func (c *marketFeedContext) joinSpotTail(due []StrategyConfig, cfg *Config) {
	if c.prices == nil || c.prices.plan.binanceUSOnly(cfg.Strategies) {
		return
	}
	candles, reads := c.spot.candles, c.prices
	for _, sc := range due {
		if !strategyEngineSpot(sc) || !strategyEngineVenueInGo(sc, cfg.Regime) {
			continue
		}
		needs := spotCandleNeeds(sc, cfg.Regime).needs()
		reader := tailReader{id: sc.ID, prices: true, stop: func() {
			reads.stop(laneBinanceUS)
			candles.stop(errPriceWaitEnded)
		}, wait: func() {
			reads.wait(laneBinanceUS)
			for _, need := range needs {
				candles.wait(need.Symbol, need.Timeframe)
			}
		}}
		if req, ok := strategyRegimeBundleRequest(sc, cfg.Regime); ok {
			reader.bundle = req.Key
		}
		c.joinTail(reader)
	}
}

func (c *marketFeedContext) regimeReadsInTail(key regimeBundleKey, due []StrategyConfig, rc *RegimeConfig) bool {
	if !venueRegimePlatform(key) {
		return false
	}
	if key.Platform != regimePlatformBinanceUS {
		return true
	}
	return !slices.ContainsFunc(due, func(sc StrategyConfig) bool {
		req, ok := strategyRegimeBundleRequest(sc, rc)
		return ok && req.Key == key && !c.readsInTail(sc.ID)
	})
}

func hyperliquidFirst(due []StrategyConfig, plan *pricePlan, all []StrategyConfig) []StrategyConfig {
	if plan.binanceUSOnly(all) {
		return due
	}
	out := slices.Clone(due)
	slices.SortStableFunc(out, func(a, b StrategyConfig) int {
		return cmp.Compare(venueOrder(a), venueOrder(b))
	})
	return out
}

func venueOrder(sc StrategyConfig) int {
	if sc.Platform == markVenueHyperliquid {
		return 0
	}
	return 1
}

func (r *priceReads) skipReason(all []StrategyConfig) string {
	if !r.plan.binanceUSOnly(all) {
		return ""
	}
	return r.binanceUSFailure()
}
