package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"trading-scheduler/strategyengine"
)

const candleNamespaceSpot = "spot"

const (
	candleRankSignal = iota
	candleRankDecision
	candleRankBundle
	candleRankOptions
)

type candleRow struct {
	OpenMs int64
	Cells  [candleFields]float64
	Defect string
	Broken string
}

type candleSource interface {
	Prepare(ctx context.Context) error
	Key(symbol, timeframe string) (marketFeedKey, error)
	Fetch(ctx context.Context, key marketFeedKey, rows int) ([]candleRow, error)
	MaxRows() int
	Parallel(keys int) int
	BoundaryMs(openMs int64, timeframe string, bars int) int64
}

type candleNeed struct {
	Symbol, Timeframe string
	Rows, Rank        int
}

type candleName struct{ symbol, timeframe string }

type candleEntry struct {
	key    marketFeedKey
	symbol string
	rows   int
	rank   int
	done   chan struct{}
	sealed bool
	reply  []candleRow
	err    error
}

type candleCycle struct {
	source  candleSource
	cutoff  time.Time
	started time.Time
	needs   []candleNeed
	names   map[candleName]*candleEntry
	entries []*candleEntry
	planned chan struct{}
	sealed  chan struct{}
	stop    context.CancelCauseFunc

	mu sync.Mutex
}

var (
	errCandleDeadline   = errors.New("no reply before the cycle deadline")
	errVenueReadStopped = errors.New("the scheduler stopped the read")
)

func startCandleCycle(parent context.Context, source candleSource, needs []candleNeed, cutoff time.Time, timeout time.Duration) *candleCycle {
	started := make(chan struct{})
	close(started)
	return startCandleCycleAfter(parent, started, source, needs, func() time.Time { return cutoff }, timeout)
}

func startCandleCycleAfter(parent context.Context, after <-chan struct{}, source candleSource, needs []candleNeed, clock func() time.Time, timeout time.Duration) *candleCycle {
	stoppable, stop := context.WithCancelCause(parent)
	c := &candleCycle{source: source, needs: needs, names: map[candleName]*candleEntry{}, planned: make(chan struct{}), sealed: make(chan struct{}), stop: stop}
	go func() {
		defer close(c.sealed)
		defer stop(nil)
		select {
		case <-after:
		case <-stoppable.Done():
		}
		c.cutoff, c.started = clock(), time.Now()
		ctx, cancel := context.WithTimeout(stoppable, timeout)
		defer cancel()
		err := source.Prepare(ctx)
		if err != nil && ctx.Err() != nil {
			err = venueReadStopReason(context.Cause(ctx))
		}
		c.plan(err)
		go c.read(ctx)
		for _, e := range c.entries {
			select {
			case <-e.done:
			case <-ctx.Done():
				c.seal(context.Cause(ctx))
				return
			}
		}
	}()
	return c
}

func (c *candleCycle) plan(unprepared error) {
	defer close(c.planned)
	byKey := map[marketFeedKey]*candleEntry{}
	for _, need := range c.needs {
		name := candleName{need.Symbol, need.Timeframe}
		e := c.names[name]
		if e == nil {
			key, err := marketFeedKey{Symbol: need.Symbol, Timeframe: need.Timeframe}, unprepared
			if err == nil {
				key, err = c.source.Key(need.Symbol, need.Timeframe)
			}
			if e = byKey[key]; e == nil || err != nil {
				e = &candleEntry{key: key, symbol: need.Symbol, rank: need.Rank, done: make(chan struct{})}
				if err != nil {
					e.err, e.sealed = err, true
					close(e.done)
				} else {
					byKey[key] = e
				}
				c.entries = append(c.entries, e)
			}
			c.names[name] = e
		}
		e.rows, e.rank = max(e.rows, min(need.Rows, c.source.MaxRows())), min(e.rank, need.Rank)
	}
	slices.SortFunc(c.entries, func(a, b *candleEntry) int {
		return cmp.Or(cmp.Compare(a.rank, b.rank), cmp.Compare(a.key.String(), b.key.String()), cmp.Compare(a.symbol, b.symbol))
	})
}

func (c *candleCycle) read(ctx context.Context) {
	slots := make(chan struct{}, c.source.Parallel(len(c.entries)))
	for _, e := range c.entries {
		select {
		case <-e.done:
			continue
		default:
		}
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			return
		}
		go func() {
			defer func() { <-slots }()
			reply, err := c.source.Fetch(ctx, e.key, e.rows)
			if ctx.Err() == nil {
				c.store(e, reply, err)
			}
		}()
	}
}

func (c *candleCycle) store(e *candleEntry, reply []candleRow, err error) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e.sealed {
		return false
	}
	e.reply, e.err, e.sealed = reply, err, true
	close(e.done)
	return true
}

func venueReadStopReason(cause error) error {
	switch {
	case errors.Is(cause, context.DeadlineExceeded):
		return errCandleDeadline
	case errors.Is(cause, context.Canceled):
		return errVenueReadStopped
	}
	return cause
}

func (c *candleCycle) seal(cause error) {
	err := venueReadStopReason(cause)
	for _, e := range c.entries {
		c.store(e, nil, err)
	}
}

func (c *candleCycle) finish() { <-c.sealed }

func (c *candleCycle) rows(symbol, timeframe string, rows int) (marketFeedKey, []candleRow, error) {
	return c.tail(symbol, timeframe, rows, func(row candleRow) string { return row.Defect })
}

func (c *candleCycle) closes(symbol, timeframe string, rows int) ([]float64, error) {
	_, tail, err := c.tail(symbol, timeframe, rows, func(row candleRow) string { return row.Broken })
	out := make([]float64, len(tail))
	for i, row := range tail {
		out[i] = row.Cells[4]
	}
	return out, err
}

func (c *candleCycle) wait(symbol, timeframe string) {
	<-c.planned
	if e := c.names[candleName{symbol, timeframe}]; e != nil {
		<-e.done
	}
}

func (c *candleCycle) tail(symbol, timeframe string, rows int, defect func(candleRow) string) (marketFeedKey, []candleRow, error) {
	<-c.planned
	e := c.names[candleName{symbol, timeframe}]
	rows = min(rows, c.source.MaxRows())
	if e == nil || rows > e.rows {
		return marketFeedKey{}, nil, fmt.Errorf("%d %s %s candles are outside the read plan of this cycle", rows, symbol, timeframe)
	}
	<-e.done
	if e.err != nil {
		return e.key, nil, e.err
	}
	tail := e.reply[max(0, len(e.reply)-rows):]
	for _, row := range tail {
		if why := defect(row); why != "" {
			return e.key, nil, fmt.Errorf("the %s %s candle at %s %s", symbol, timeframe, candleTimeText(row.OpenMs), why)
		}
	}
	if n := len(tail); n > 0 && c.cutoff.UnixMilli() >= c.source.BoundaryMs(tail[n-1].OpenMs, timeframe, 2) {
		return e.key, nil, fmt.Errorf("stale candles: the newest %s %s candle opened at %s, and the cutoff is %s", symbol, timeframe, candleTimeText(tail[n-1].OpenMs), candleTimeText(c.cutoff.UnixMilli()))
	}
	return e.key, tail, nil
}

func candleTimeText(ms int64) string { return time.UnixMilli(ms).UTC().Format(time.RFC3339) }

var candleLongDurationsMs = map[string]int64{"3d": 3 * 86_400_000, "1w": 7 * 86_400_000}

func candleLengthKnown(timeframe string) bool { return candleBoundaryMs(0, timeframe, 1) > 0 }

func candleBoundaryMs(openMs int64, timeframe string, bars int) int64 {
	if timeframe == "1M" {
		return time.UnixMilli(openMs).UTC().AddDate(0, bars, 0).UnixMilli()
	}
	length := closedBarDecisionIntervalsMs[timeframe]
	if length == 0 {
		length = candleLongDurationsMs[timeframe]
	}
	if length == 0 {
		return 0
	}
	return openMs + int64(bars)*length
}

type binanceUSCandles struct{ client *binanceUSClient }

func (s binanceUSCandles) MaxRows() int { return binanceUSKlinesMaxRows }

func (s binanceUSCandles) Parallel(int) int { return binanceUSParallelReads }

func (s binanceUSCandles) BoundaryMs(openMs int64, timeframe string, bars int) int64 {
	return candleBoundaryMs(openMs, timeframe, bars)
}

func (s binanceUSCandles) Prepare(ctx context.Context) error {
	if _, err := s.client.currentMarkets(ctx, venueRequestCandle); err != nil {
		return venueReadCause(err)
	}
	s.client.refreshMarketsWhenDue(venueRequestCandle)
	return nil
}

func (s binanceUSCandles) Key(symbol, timeframe string) (marketFeedKey, error) {
	s.client.mu.Lock()
	markets := s.client.markets
	s.client.mu.Unlock()
	if markets == nil {
		return marketFeedKey{}, errors.New("the Binance US market list is not loaded")
	}
	id, ok := markets.resolve(symbol)
	if !ok {
		return marketFeedKey{}, unlistedBinanceUSMarket(symbol)
	}
	return marketFeedKey{Host: s.client.base, Namespace: candleNamespaceSpot, Symbol: id, Timeframe: timeframe}, nil
}

func (s binanceUSCandles) Fetch(ctx context.Context, key marketFeedKey, rows int) ([]candleRow, error) {
	reply, failure := s.client.klines(ctx, key.Symbol, key.Timeframe, rows)
	if failure == nil {
		return reply, nil
	}
	return nil, venueReadCause(failure)
}

func venueReadCause(err error) error {
	var failure *binanceUSReadError
	if errors.As(err, &failure) {
		switch failure.kind {
		case "paused", "status 429", "status 418":
			return fmt.Errorf("rate limited: %w", failure)
		}
	}
	return err
}

func unlistedBinanceUSMarket(symbol string) error {
	return binanceUSFailure("unknown symbol", "Binance US lists no market %s", symbol)
}

func (c *engineCycle) candleFrame(need candleNeed) (*engineFrame, error) {
	key, reply, err := c.candles.rows(need.Symbol, need.Timeframe, need.Rows)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	id := engineFrameKey{marketPayloadFrameSpec{Key: key, Required: need.Rows, Timing: true}}
	if f := c.frames[id]; f != nil {
		return f, nil
	}
	f := &engineFrame{id: key.PayloadID(), key: key, rows: make([][]float64, len(reply)),
		timing: &strategyengine.SealedTiming{Rule: strategyengine.RuleOpeningTime, IntervalMS: strategyengine.FixedDurationMS(need.Timeframe), Bars: make([]strategyengine.BarTiming, len(reply))}}
	for i := range reply {
		f.rows[i] = reply[i].Cells[:]
		f.timing.Bars[i] = strategyengine.BarTiming{OpenMS: reply[i].OpenMs}
	}
	c.frames[id] = f
	return f, nil
}
