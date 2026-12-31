package main

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	priceViewWait     = 15 * time.Second
	priceTailReaderID = "price-reads"

	priceReadTimedOut = "no reply before the price wait of this operation ended"
)

type priceLane struct {
	done   chan struct{}
	sealed bool
	stop   context.CancelFunc
	early  map[string]mark
}

type priceReads struct {
	plan *pricePlan
	view bool

	mu    sync.Mutex
	marks map[markInstrument]mark
	lanes map[markLane]*priceLane

	binanceUS binanceUSBatch
}

type binanceUSBatch struct {
	ended   chan struct{}
	prices  map[string]float64
	missing map[string]*binanceUSReadError
	err     error
}

func newPriceReads(plan *pricePlan, view bool) *priceReads {
	r := &priceReads{plan: plan, view: view, marks: map[markInstrument]mark{}, lanes: map[markLane]*priceLane{}, binanceUS: binanceUSBatch{ended: make(chan struct{})}}
	for _, lane := range plan.lanes() {
		r.lanes[lane] = &priceLane{done: make(chan struct{}), early: map[string]mark{}}
	}
	if r.lanes[laneBinanceUS] == nil {
		close(r.binanceUS.ended)
	}
	return r
}

func (r *priceReads) class() venueRequestClass {
	if r.view {
		return venueRequestView
	}
	return venueRequestTrading
}

func (r *priceReads) store(lane markLane, marks map[string]mark) {
	r.mu.Lock()
	defer r.mu.Unlock()
	l := r.lanes[lane]
	if l == nil || l.sealed {
		return
	}
	l.sealed = true
	for _, i := range r.plan.instruments {
		if i.lane() != lane {
			continue
		}
		m, ok := marks[i.Symbol]
		if !ok {
			m = failedMark(lane.Venue, "the source returned no price")
		}
		m.Reason = priceReason(m.Reason)
		r.marks[i] = m
		r.logMark(i, m)
	}
	close(l.done)
}

func (r *priceReads) arrived(lane markLane, symbol string, m mark) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if l := r.lanes[lane]; l != nil && !l.sealed {
		l.early[symbol] = m
	}
}

func (r *priceReads) logMark(i markInstrument, m mark) {
	key := "price-mark|" + string(r.class()) + "|" + i.String()
	why := m.unusable()
	if why == "" {
		if m.Fallback {
			logOnChangef(key, "fallback", "[prices] %s: the mark comes from %s\n", i, m.label())
		} else {
			logChanges.changed(key, "")
		}
		return
	}
	if m.logged {
		return
	}
	logOnChangef(key, "unavailable", "[prices] WARN: no usable mark for %s in a %s read: %s\n", i, r.class(), why)
}

func (r *priceReads) start(lane markLane, read func(ctx context.Context, symbols []string) map[string]mark) {
	l := r.lanes[lane]
	if l == nil {
		return
	}
	ctx, cancel := context.WithCancel(shutdownReadOnlyCtx)
	r.mu.Lock()
	l.stop = cancel
	r.mu.Unlock()
	symbols := r.plan.symbols(lane)
	go func() {
		defer cancel()
		r.store(lane, read(ctx, symbols))
	}()
}

func (r *priceReads) startEach(lane markLane, read func(ctx context.Context, i markInstrument) mark) {
	r.start(lane, func(ctx context.Context, symbols []string) map[string]mark {
		var mu sync.Mutex
		var running sync.WaitGroup
		out := make(map[string]mark, len(symbols))
		for _, i := range r.plan.instruments {
			if i.lane() != lane {
				continue
			}
			running.Go(func() {
				m := read(ctx, i)
				mu.Lock()
				out[i.Symbol] = m
				mu.Unlock()
				r.arrived(lane, i.Symbol, m)
			})
		}
		running.Wait()
		return out
	})
}

func (r *priceReads) stop(lanes ...markLane) {
	for _, lane := range lanes {
		r.mu.Lock()
		l := r.lanes[lane]
		if l == nil || l.sealed {
			r.mu.Unlock()
			continue
		}
		cancel, marks := l.stop, maps.Clone(l.early)
		r.mu.Unlock()
		for _, symbol := range r.plan.symbols(lane) {
			if _, ok := marks[symbol]; !ok {
				marks[symbol] = failedMark(lane.Venue, priceReadTimedOut)
			}
		}
		r.store(lane, marks)
		if cancel != nil {
			cancel()
		}
	}
}

func (r *priceReads) wait(lanes ...markLane) {
	for _, lane := range lanes {
		if l := r.lanes[lane]; l != nil {
			<-l.done
		}
	}
}

func (r *priceReads) ready(lanes ...markLane) bool {
	for _, lane := range lanes {
		if l := r.lanes[lane]; l != nil {
			select {
			case <-l.done:
			default:
				return false
			}
		}
	}
	return true
}

func (r *priceReads) unfinished() []markLane {
	return slices.DeleteFunc(r.plan.lanes(), func(lane markLane) bool { return r.ready(lane) })
}

func (r *priceReads) waitWithin(limit time.Duration, lanes ...markLane) {
	timer := time.AfterFunc(limit, func() { r.stop(lanes...) })
	defer timer.Stop()
	r.wait(lanes...)
}

func (r *priceReads) book() *markBook {
	r.mu.Lock()
	defer r.mu.Unlock()
	b := &markBook{plan: r.plan, marks: maps.Clone(r.marks), pending: map[markLane]bool{}}
	for lane, l := range r.lanes {
		if !l.sealed {
			b.pending[lane] = true
		}
	}
	return b
}

func (r *priceReads) startBinanceUS() {
	r.start(laneBinanceUS, func(_ context.Context, symbols []string) map[string]mark {
		defer close(r.binanceUS.ended)
		b := &r.binanceUS
		b.prices, b.missing, b.err = r.plan.binanceUS.FetchPricesWithReasons(symbols, r.class())
		now := time.Now().UTC()
		out := make(map[string]mark, len(symbols))
		for _, symbol := range symbols {
			switch price, ok := b.prices[symbol]; {
			case b.err != nil:
				out[symbol] = failedMark(markVenueBinanceUS, "%v", b.err)
			case b.missing[symbol] != nil:
				out[symbol] = mark{Source: markVenueBinanceUS, Reason: b.missing[symbol].Error(), logged: true}
			case ok:
				out[symbol] = mark{Price: price, Source: markVenueBinanceUS, ReceivedAt: now}
			}
		}
		return out
	})
}

func (r *priceReads) batchEnded() bool {
	select {
	case <-r.binanceUS.ended:
		return true
	default:
		return false
	}
}

func (r *priceReads) binanceUSFailure() string {
	<-r.binanceUS.ended
	r.wait(laneBinanceUS)
	if err := r.binanceUS.err; err != nil {
		return fmt.Sprintf("Price fetch failed: %v", err)
	}
	if len(r.book().lanePrices(laneBinanceUS)) == 0 {
		return "All prices are zero/missing"
	}
	return ""
}

func (r *priceReads) startOKX() {
	for lane, instType := range map[markLane]string{laneOKXSwap: "SWAP", laneOKXSpot: "SPOT"} {
		r.start(lane, func(ctx context.Context, symbols []string) map[string]mark {
			tickers, err := fetchOKXTickers(ctx, instType)
			now := time.Now().UTC()
			out := make(map[string]mark, len(symbols))
			for _, i := range r.plan.instruments {
				if i.lane() != lane {
					continue
				}
				if err != nil {
					out[i.Symbol] = failedMark(markVenueOKX, "%v", err)
					continue
				}
				out[i.Symbol] = tickers[i.name()].mark(i.name(), now)
			}
			return out
		})
	}
}

func (r *priceReads) startDeribit() {
	venue := NewDeribitPricer()
	r.startEach(laneDeribit, func(ctx context.Context, i markInstrument) mark {
		price, err := venue.indexPrice(ctx, i.Symbol)
		if err != nil {
			return failedMark(markVenueDeribit, "%v", err)
		}
		return mark{Price: price, Source: "deribit index " + i.name(), ReceivedAt: time.Now().UTC()}
	})
}

func (r *priceReads) startFutures() {
	r.start(laneFutures, func(_ context.Context, symbols []string) map[string]mark {
		prices, mode, err := FetchFuturesMarks(symbols)
		now := time.Now().UTC()
		out := make(map[string]mark, len(symbols))
		for _, symbol := range symbols {
			if err != nil {
				out[symbol] = failedMark(markVenueTopStep, "the TopStep price helper failed; the scheduler log has the cause")
			} else if price, ok := prices[symbol]; ok {
				out[symbol] = mark{Price: price, Source: markVenueTopStep, ReceivedAt: now}
				if mode == FuturesMarkModePaperFallback {
					out[symbol] = mark{Price: price, Source: "yfinance futures", Fallback: true, Degraded: true, ReceivedAt: now}
				}
			}
		}
		if err != nil {
			why := priceReason(err.Error())
			logOnChangef("price-mark|futures-error|"+string(r.class()), why, "[WARN] TopStep price helper: %s\n", why)
		} else {
			logChanges.changed("price-mark|futures-error|"+string(r.class()), "")
		}
		if mode == FuturesMarkModePaperFallback {
			logOnChangef("price-mark|futures-mode|"+string(r.class()), mode, "[WARN] fetch_futures_marks: live mode init failed, degraded to paper (yfinance); these prices are shown and are not used for risk — check TopStepX creds and network\n")
		} else if err == nil {
			logChanges.changed("price-mark|futures-mode|"+string(r.class()), "")
		}
		return out
	})
}

func (r *priceReads) startHyperliquid() {
	r.start(laneHyperliquid, func(ctx context.Context, symbols []string) map[string]mark {
		return hyperliquidMarks(ctx, symbols, nil)
	})
}

func (r *priceReads) readHyperliquid(feed *marketFeedContext) {
	symbols := r.plan.symbols(laneHyperliquid)
	if len(symbols) == 0 {
		return
	}
	var sealed map[string]float64
	if feed.active() {
		sealed = feed.Snapshot.freshMids()
	}
	marks := hyperliquidMarks(shutdownReadOnlyCtx, symbols, sealed)
	r.store(laneHyperliquid, marks)
	if feed != nil && feed.SharedKey != 0 {
		feed.SharedPrices = r.book().lanePrices(laneHyperliquid)
		var missing []string
		for _, coin := range symbols {
			if !finitePositive(sealed[coin]) {
				missing = append(missing, coin)
			}
		}
		if len(missing) > 0 {
			fmt.Println(sharedFeedMarkFallbackLine(feed.SharedKey, missing, feed.SharedPrices))
		}
	}
}

func hyperliquidMarks(ctx context.Context, coins []string, sealed map[string]float64) map[string]mark {
	out := make(map[string]mark, len(coins))
	var missing []string
	now := time.Now().UTC()
	for _, coin := range coins {
		if price := sealed[coin]; finitePositive(price) {
			out[coin] = mark{Price: price, Source: "hyperliquid feed", ReceivedAt: now}
		} else {
			missing = append(missing, coin)
		}
	}
	if len(missing) == 0 {
		return out
	}
	mids, err := fetchHyperliquidMidsCtx(ctx, missing)
	now = time.Now().UTC()
	for _, coin := range missing {
		if err != nil {
			out[coin] = failedMark(markVenueHyperliquid, "%v", err)
		} else if price, ok := mids[coin]; ok {
			out[coin] = mark{Price: price, Source: "hyperliquid allMids", ReceivedAt: now}
		}
	}
	return out
}

func laneNames(lanes []markLane) string {
	names := make([]string, len(lanes))
	for i, lane := range lanes {
		names[i] = lane.String()
	}
	slices.Sort(names)
	return strings.Join(names, ", ")
}

func startPriceViews(plan *pricePlan) *priceReads {
	r := newPriceReads(plan, true)
	r.startBinanceUS()
	r.startOKX()
	r.startDeribit()
	r.startFutures()
	r.startHyperliquid()
	r.startRobinhood(startRHViewQuotes(robinhoodSession, plan.symbols(laneRobinhood)), nil)
	r.startRobinhoodStocks(nil)
	return r
}

func readPriceViews(plan *pricePlan) *markBook {
	return readPriceViewsWithin(plan, priceViewWait)
}

func readPriceViewsWithin(plan *pricePlan, limit time.Duration) *markBook {
	r := startPriceViews(plan)
	r.waitWithin(limit, plan.lanes()...)
	return r.book()
}

func planPricesFor(strategies []StrategyConfig, state *AppState) *pricePlan {
	return buildPricePlan(strategies, state, currentBinanceUSReadSelection())
}
