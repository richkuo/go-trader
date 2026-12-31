package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"
)

const (
	yahooCryptoKind      = "CRYPTOCURRENCY"
	robinhoodViewReuse   = 30 * time.Second
	robinhoodViewRequest = 1
)

func (c *yahooChart) riskMark(ticker string, now time.Time) mark {
	m := mark{Price: c.Market.Price, Source: "yahoo " + ticker, Fallback: true, AsOf: c.Market.At, ReceivedAt: now}
	switch {
	case c.Market.Symbol != ticker:
		m.Reason = fmt.Sprintf("the Yahoo chart names %q, and %s was requested", c.Market.Symbol, ticker)
	case c.Market.Currency != "USD":
		m.Reason = fmt.Sprintf("the Yahoo chart is in the currency %q, and only USD is accepted", c.Market.Currency)
	case c.Market.Kind != yahooCryptoKind:
		m.Reason = fmt.Sprintf("the Yahoo chart is for the instrument type %q, and only %s is accepted", c.Market.Kind, yahooCryptoKind)
	case !finitePositive(m.Price):
		m.Reason = "the Yahoo market price is not a finite positive number"
	default:
		m.Reason = markTimeProblem(m.AsOf, now)
	}
	return m
}

type robinhoodMarkCache struct {
	mu    sync.Mutex
	marks map[string]mark
}

var robinhoodSeenMarks = &robinhoodMarkCache{marks: map[string]mark{}}

func (c *robinhoodMarkCache) keep(coin string, m mark) {
	if m.unusable() != "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.marks[coin] = m
}

func (c *robinhoodMarkCache) seen(coin string, within time.Duration, now time.Time) (mark, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	m, ok := c.marks[coin]
	return m, ok && now.Sub(m.ReceivedAt) < within && markTimeProblem(m.AsOf, now) == ""
}

type robinhoodMarkSources struct {
	quotes  *rhQuotes
	candles *candleCycle
	yahoo   *yahooClient
	class   venueRequestClass
}

func (r *priceReads) startRobinhood(quotes *rhQuotes, candles *candleCycle) {
	src := robinhoodMarkSources{quotes: quotes, candles: candles, yahoo: yahooVenue, class: r.class()}
	r.start(laneRobinhood, func(ctx context.Context, coins []string) map[string]mark {
		defer context.AfterFunc(ctx, quotes.stop)()
		var mu sync.Mutex
		var running sync.WaitGroup
		slots := make(chan struct{}, yahooParallelReads)
		out := make(map[string]mark, len(coins))
		for _, coin := range coins {
			running.Go(func() {
				m := src.read(ctx, coin, slots)
				mu.Lock()
				out[coin] = m
				mu.Unlock()
				r.arrived(laneRobinhood, coin, m)
			})
		}
		running.Wait()
		return out
	})
}

func (src robinhoodMarkSources) read(ctx context.Context, coin string, slots chan struct{}) mark {
	if src.class == venueRequestView {
		if m, ok := robinhoodSeenMarks.seen(coin, robinhoodViewReuse, time.Now().UTC()); ok {
			return m
		}
	}
	m, err := src.fetch(ctx, coin, slots)
	var refused *venueBudgetError
	if errors.As(err, &refused) {
		if seen, ok := robinhoodSeenMarks.seen(coin, markFreshLimit, time.Now().UTC()); ok {
			return seen
		}
	}
	robinhoodSeenMarks.keep(coin, m)
	return m
}

func (src robinhoodMarkSources) fetch(ctx context.Context, coin string, slots chan struct{}) (mark, error) {
	quote := src.quotes.riskMark(coin)
	if quote.unusable() == "" {
		return quote, nil
	}
	fallback, err := src.yahooMark(ctx, coin, slots)
	if fallback.Reason != "" {
		fallback.Reason = fmt.Sprintf("%s; %s: %s", quote.unusable(), fallback.Source, fallback.Reason)
	} else if src.quotes != nil {
		logOnChangef("robinhood-quote|"+string(src.class)+"|"+coin, quote.unusable(), "[prices] WARN: the Robinhood quote for %s is not used in a %s read: %s\n", coin, src.class, quote.unusable())
	}
	return fallback, err
}

func (src robinhoodMarkSources) yahooMark(ctx context.Context, coin string, slots chan struct{}) (mark, error) {
	ticker, ok := robinhoodYahooCryptoMap[coin]
	if !ok {
		return failedMark("yahoo", "the verified Yahoo table has no ticker for %s", coin), nil
	}
	chart, planned, err := src.plannedChart(ctx, ticker)
	if !planned {
		select {
		case slots <- struct{}{}:
			chart, err = src.yahoo.markChart(ctx, ticker, src.class)
			<-slots
		case <-ctx.Done():
			err = ctx.Err()
		}
	}
	if err != nil {
		return failedMark("yahoo "+ticker, "%v", err), err
	}
	return chart.riskMark(ticker, time.Now().UTC()), nil
}

func (src robinhoodMarkSources) plannedChart(ctx context.Context, ticker string) (*yahooChart, bool, error) {
	if src.candles == nil {
		return nil, false, nil
	}
	source, ok := src.candles.source.(*yahooCandles)
	if !ok {
		return nil, false, nil
	}
	var planned []yahooSeries
	for series := range maps.Keys(source.reads) {
		if series.ticker == ticker {
			planned = append(planned, series)
		}
	}
	slices.SortFunc(planned, func(a, b yahooSeries) int {
		return int(yahooIntervalMs[a.interval]/1000 - yahooIntervalMs[b.interval]/1000)
	})
	var err error
	for _, series := range planned {
		read := source.reads[series]
		select {
		case <-read.done:
		case <-src.candles.sealed:
		case <-ctx.Done():
			return nil, true, ctx.Err()
		}
		select {
		case <-read.done:
			if read.err == nil {
				return read.chart, true, nil
			}
			err = read.err
		default:
			err = errCandleDeadline
		}
	}
	return nil, len(planned) > 0, err
}

func (c *yahooClient) markChart(ctx context.Context, ticker string, class venueRequestClass) (*yahooChart, error) {
	if class == venueRequestView {
		if _, err := c.budget.admit(robinhoodViewRequest, class); err != nil {
			return nil, err
		}
	}
	return c.chart(ctx, yahooAsk{Ticker: ticker, Interval: yahooIntervalDay, Range: yahooRanges[0].name})
}

func startRHViewQuotes(session *rhSession, coins []string) *rhQuotes {
	now := time.Now().UTC()
	coins = slices.DeleteFunc(slices.Clone(coins), func(coin string) bool {
		_, ok := robinhoodSeenMarks.seen(coin, robinhoodViewReuse, now)
		return ok
	})
	if len(coins) == 0 || session.current() == nil {
		return nil
	}
	if _, err := session.client.budget.admit(robinhoodViewRequest*(len(coins)+1), venueRequestView); err != nil {
		return refusedRHQuotes(coins, err)
	}
	return startRHQuotes(session, nil, coins...)
}

func refusedRHQuotes(coins []string, err error) *rhQuotes {
	q := &rhQuotes{opened: make(chan struct{}), err: errors.New("the quote read was refused"), marks: map[string]*rhCoinPrice{}, cancel: func() {}}
	close(q.opened)
	for _, coin := range coins {
		refused := &rhCoinPrice{done: make(chan struct{}), err: err}
		close(refused.done)
		q.marks[coin] = refused
	}
	return q
}
