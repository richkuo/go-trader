package main

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"math"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	optionDailyRows    = 90
	optionMomentumRows = 100
	optionMomentumMin  = 30
	optionDailyTF      = "1d"
	optionMomentumTF   = "4h"
	optionWindowTF     = "1m"
	optionWindowLength = 30 * time.Minute

	optionParallelReads = binanceUSParallelReads / 2
)

var optionQuoteSuffixes = []string{"/USDT", "/USD"}

var errOptionWaitEnded = errors.New("no reply before the options wait of this cycle ended")

func optionCandleSymbol(underlying string) string { return underlying + optionQuoteSuffixes[0] }

type optionWindowKey struct {
	underlying string
	startMs    int64
}

func optionWindowFor(underlying string, cutoff time.Time) optionWindowKey {
	return optionWindowKey{underlying, cutoff.Add(-optionWindowLength).UnixMilli()}
}

type optionRead struct {
	done   chan struct{}
	sealed bool
	value  float64
	ok     bool
	reason string
}

type optionReader struct {
	id          string
	underlyings []string
	momentum    string
	windows     []optionWindowKey
	bundle      regimeBundleKey
}

type optionBatchQuote struct {
	price float64
	err   error
}

type optionReadPlan struct {
	at      time.Time
	readers []optionReader
	batch   map[string]optionBatchQuote
	quotes  map[string]*optionRead
	windows map[optionWindowKey]*optionRead
	regimes map[regimeBundleKey]chan struct{}

	client       *binanceUSClient
	candles      *candleCycle
	cycle        *engineCycle
	stop         context.CancelCauseFunc
	finished     chan struct{}
	regimesReady <-chan struct{}

	mu     sync.Mutex
	failed []string
}

func newOptionReadPlan(at time.Time) *optionReadPlan {
	return &optionReadPlan{at: at.UTC(), batch: map[string]optionBatchQuote{}, quotes: map[string]*optionRead{}, windows: map[optionWindowKey]*optionRead{},
		regimes: map[regimeBundleKey]chan struct{}{}, finished: make(chan struct{})}
}

func (c *marketFeedContext) planOptionReads(due []StrategyConfig, state *AppState, mu *sync.RWMutex, prices map[string]float64, missing map[string]*binanceUSReadError) {
	plan := newOptionReadPlan(tradingNow())
	mu.RLock()
	for _, sc := range due {
		if strategyEngineIBKROptions(sc) && strategyEngineMode(sc) == strategyEngineGo {
			plan.add(sc, collectOptionLegRequests(state.Strategies[sc.ID], sc.Platform, plan.at))
		}
	}
	mu.RUnlock()
	if len(plan.readers) == 0 {
		return
	}
	for symbol, price := range prices {
		plan.batch[symbol] = optionBatchQuote{price: price}
	}
	for symbol, failure := range missing {
		plan.batch[symbol] = optionBatchQuote{err: failure}
	}
	c.options = plan
}

func (p *optionReadPlan) add(sc StrategyConfig, legs []optionLegRequest) {
	args, _ := parseIBKROptionsArgs(sc.Args)
	r := optionReader{id: sc.ID, underlyings: []string{args.underlying}}
	if args.momentum() {
		r.momentum = args.underlying
	}
	if req, ok := strategyRegimeBundleRequest(sc, nil); ok {
		r.bundle = req.Key
	}
	for _, leg := range legs {
		underlying := strings.ToUpper(leg.Underlying)
		switch {
		case leg.PreError != "":
		case leg.Op == optionLegOpMark:
			if !slices.Contains(r.underlyings, underlying) {
				r.underlyings = append(r.underlyings, underlying)
			}
		case !p.at.Before(leg.KnownReady):
			key := optionWindowFor(underlying, leg.KnownCutoff)
			if !slices.Contains(r.windows, key) {
				r.windows = append(r.windows, key)
			}
		}
	}
	for _, underlying := range r.underlyings {
		if p.quotes[underlying] == nil {
			p.quotes[underlying] = &optionRead{done: make(chan struct{})}
		}
	}
	for _, key := range r.windows {
		if p.windows[key] == nil {
			p.windows[key] = &optionRead{done: make(chan struct{})}
		}
	}
	p.readers = append(p.readers, r)
}

func (p *optionReadPlan) needs() []candleNeed {
	if p == nil {
		return nil
	}
	var out []candleNeed
	for _, r := range p.readers {
		for _, underlying := range r.underlyings {
			out = append(out, candleNeed{optionCandleSymbol(underlying), optionDailyTF, optionDailyRows, candleRankOptions})
		}
		if r.momentum != "" {
			out = append(out, candleNeed{optionCandleSymbol(r.momentum), optionMomentumTF, optionMomentumRows, candleRankOptions})
		}
	}
	return out
}

func (p *optionReadPlan) start(parent context.Context, client *binanceUSClient, candles *candleCycle) {
	p.client, p.candles, p.cycle = client, candles, newVenueEngineCycle(ibkrEngineMarket, candles)
	stoppable, stop := context.WithCancelCause(parent)
	ctx, cancel := context.WithTimeout(stoppable, client.batchTimeout)
	p.stop = stop
	context.AfterFunc(ctx, func() { p.seal(venueReadStopReason(context.Cause(ctx))) })
	slots := map[string]chan struct{}{}
	var jobs sync.WaitGroup
	run := func(underlying string, r *optionRead, read func() (float64, bool, string)) {
		if slots[underlying] == nil {
			slots[underlying] = make(chan struct{}, optionParallelReads)
		}
		own := slots[underlying]
		jobs.Go(func() {
			select {
			case own <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-own }()
			if value, ok, reason := read(); ctx.Err() == nil {
				p.store(r, value, ok, reason)
			}
		})
	}
	for _, underlying := range sortedStringKeys(p.quotes) {
		run(underlying, p.quotes[underlying], func() (float64, bool, string) { return p.readQuote(ctx, underlying) })
	}
	for key, r := range p.windows {
		run(key.underlying, r, func() (float64, bool, string) { return p.readWindow(ctx, key) })
	}
	go func() {
		defer close(p.finished)
		jobs.Wait()
		if cause := context.Cause(ctx); cause != nil {
			p.seal(venueReadStopReason(cause))
		}
		cancel()
		stop(nil)
	}()
}

func (p *optionReadPlan) store(r *optionRead, value float64, ok bool, reason string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if r.sealed {
		return
	}
	r.value, r.ok, r.reason, r.sealed = value, ok, reason, true
	close(r.done)
}

func (p *optionReadPlan) seal(cause error) {
	for _, r := range p.quotes {
		p.store(r, 0, false, cause.Error())
	}
	for _, r := range p.windows {
		p.store(r, 0, false, cause.Error())
	}
}

func (p *optionReadPlan) endWait(cause error) {
	p.candles.stop(cause)
	p.stop(cause)
}

func (p *optionReadPlan) logFailure(symbol, what string, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.failed = append(p.failed, fmt.Sprintf("[binanceus-options] WARN: %s %s: %v\n", symbol, what, err))
}

func (p *optionReadPlan) marketID(ctx context.Context, symbol string) (*binanceUSMarkets, string, error) {
	markets, err := p.client.currentMarkets(ctx, venueRequestCandle)
	if err != nil {
		return nil, "", venueReadCause(err)
	}
	id, ok := markets.resolve(symbol)
	if !ok {
		return nil, "", unlistedBinanceUSMarket(symbol)
	}
	return markets, id, nil
}

func (p *optionReadPlan) quote(ctx context.Context, symbol string) (float64, error) {
	markets, id, err := p.marketID(ctx, symbol)
	if err != nil {
		return 0, err
	}
	for name, read := range p.batch {
		if other, ok := markets.resolve(name); ok && other == id {
			return read.price, venueReadCause(read.err)
		}
	}
	price, failure := p.client.lastPrice(ctx, id, venueRequestCandle)
	if failure != nil {
		return 0, venueReadCause(failure)
	}
	return price, nil
}

func (p *optionReadPlan) readQuote(ctx context.Context, underlying string) (float64, bool, string) {
	var causes []string
	for _, suffix := range optionQuoteSuffixes {
		price, err := p.quote(ctx, underlying+suffix)
		if err == nil {
			return price, true, ""
		}
		if ctx.Err() != nil {
			break
		}
		p.logFailure(underlying+suffix, "quote", err)
		if cause := venueOnlyCause(err); cause != "" {
			causes = append(causes, cause)
		}
	}
	return 0, false, strings.Join(slices.Compact(causes), "; ")
}

func (p *optionReadPlan) readWindow(ctx context.Context, key optionWindowKey) (float64, bool, string) {
	var reasons []string
	for _, suffix := range optionQuoteSuffixes {
		symbol := key.underlying + suffix
		var rows []candleRow
		_, id, err := p.marketID(ctx, symbol)
		if err == nil {
			var failure *binanceUSReadError
			if rows, failure = p.client.klinesFrom(ctx, id, optionWindowTF, key.startMs, int(optionWindowLength/time.Minute)); failure != nil {
				err = venueReadCause(failure)
			}
		}
		if ctx.Err() != nil {
			break
		}
		if err != nil {
			p.logFailure(symbol, "settlement window", err)
			reasons = append(reasons, fmt.Sprintf("%s minute candle read failed: %s", symbol, settlementReadFailure(err)))
			continue
		}
		price, why := settlementWindowPrice(rows, key.startMs)
		if why == "" {
			return price, true, ""
		}
		reasons = append(reasons, symbol+" "+why)
	}
	return 0, false, strings.Join(reasons, "; ")
}

func settlementWindowPrice(rows []candleRow, first int64) (float64, string) {
	const refused = "settlement window unavailable: "
	minutes := int(optionWindowLength / time.Minute)
	end := first + optionWindowLength.Milliseconds()
	window := make(map[int64]candleRow, minutes)
	for _, row := range rows {
		at := row.OpenMs
		switch _, repeated := window[at]; {
		case row.Cells[0] == 0:
			return 0, refused + "malformed candle"
		case at < first || at >= end:
			continue
		case (at-first)%time.Minute.Milliseconds() != 0:
			return 0, fmt.Sprintf("%scandle timestamp %d is not on the minute grid", refused, at)
		case repeated:
			return 0, fmt.Sprintf("%sduplicate candle at %d", refused, at)
		}
		window[at] = row
	}
	if missing := minutes - len(window); missing > 0 {
		return 0, fmt.Sprintf("%s%d of %d minute candles missing", refused, missing, minutes)
	}
	weighted, volume := 0.0, 0.0
	for i := range minutes {
		at := first + int64(i)*time.Minute.Milliseconds()
		price, size := window[at].Cells[4], window[at].Cells[5]
		if !finitePositive(price) {
			return 0, fmt.Sprintf("%scandle close at %d is not a finite positive price", refused, at)
		}
		if !finiteAmount(size) || size < 0 {
			return 0, fmt.Sprintf("%scandle volume at %d is not a finite non-negative amount", refused, at)
		}
		weighted += float64(price * size)
		volume += size
	}
	if !finitePositive(volume) {
		return 0, refused + "total window volume is zero"
	}
	price := weighted / volume
	if !finitePositive(price) || math.IsInf(weighted, 0) {
		return 0, refused + "weighted close is not a finite positive price"
	}
	return price, ""
}

func (c *marketFeedContext) deferredRegimes() map[regimeBundleKey]chan struct{} {
	if c == nil || c.options == nil {
		return nil
	}
	return c.options.regimes
}

func (c *marketFeedContext) readsOptions(id string) bool {
	return c != nil && c.options != nil && slices.ContainsFunc(c.options.readers, func(r optionReader) bool { return r.id == id })
}

func (c *marketFeedContext) optionRefreshAt(id string) time.Time {
	if c.readsOptions(id) {
		return c.options.at
	}
	return time.Now().UTC()
}

func (p *optionReadPlan) wait(r optionReader) {
	for _, underlying := range r.underlyings {
		<-p.quotes[underlying].done
		p.candles.wait(optionCandleSymbol(underlying), optionDailyTF)
	}
	if r.momentum != "" {
		p.candles.wait(optionCandleSymbol(r.momentum), optionMomentumTF)
	}
	for _, key := range r.windows {
		<-p.windows[key].done
	}
	if ready := p.regimes[r.bundle]; ready != nil {
		<-ready
	}
}

func (p *optionReadPlan) inReadyOrder(until time.Time) iter.Seq[int] {
	return func(yield func(int) bool) {
		arrived := make(chan int, len(p.readers))
		for i, r := range p.readers {
			go func() {
				p.wait(r)
				arrived <- i
			}()
		}
		var bound <-chan time.Time
		if !until.IsZero() {
			timer := time.NewTimer(time.Until(until))
			defer timer.Stop()
			bound = timer.C
		}
		var ready []int
		for range p.readers {
			for more := true; more; {
				if len(ready) == 0 {
					select {
					case i := <-arrived:
						ready = append(ready, i)
					case <-bound:
						p.endWait(errOptionWaitEnded)
					}
					continue
				}
				select {
				case i := <-arrived:
					ready = append(ready, i)
				default:
					more = false
				}
			}
			slices.Sort(ready)
			next := ready[0]
			ready = ready[1:]
			if !yield(next) {
				return
			}
		}
	}
}

func (c *marketFeedContext) strategiesInReadOrder(due []StrategyConfig, waitUntil func() time.Time, ready func(id string)) iter.Seq[StrategyConfig] {
	return func(yield func(StrategyConfig) bool) {
		later := map[string]StrategyConfig{}
		for _, sc := range due {
			if c.readsOptions(sc.ID) {
				later[sc.ID] = sc
			} else if !yield(sc) {
				return
			}
		}
		if c == nil || c.options == nil {
			return
		}
		for i := range c.options.inReadyOrder(waitUntil()) {
			id := c.options.readers[i].id
			ready(id)
			if sc, ok := later[id]; ok && !yield(sc) {
				return
			}
		}
		if c.options.regimesReady != nil {
			<-c.options.regimesReady
		}
	}
}

func otherStrategiesNextPass(cfg *Config, feed *marketFeedContext, delay func(others *Config) time.Duration) (nextPass, waitUntil time.Time) {
	others := *cfg
	others.Strategies = slices.DeleteFunc(slices.Clone(cfg.Strategies), func(sc StrategyConfig) bool { return feed.readsOptions(sc.ID) })
	if len(others.Strategies) == 0 {
		return time.Time{}, time.Time{}
	}
	now, left := time.Now(), delay(&others)
	return now.Add(left), now.Add(left - min(left/2, time.Second))
}

func (p *optionReadPlan) report() {
	failed := 0
	for _, r := range p.quotes {
		if !r.ok {
			failed++
		}
	}
	for _, r := range p.windows {
		if !r.ok {
			failed++
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	slices.Sort(p.failed)
	fmt.Printf("[binanceus-options] quotes=%d windows=%d failed=%d\n%s", len(p.quotes), len(p.windows), failed, strings.Join(p.failed, ""))
}
