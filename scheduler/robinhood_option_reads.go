package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"trading-scheduler/optionengine"
)

const (
	optionBasisQuote = "quote"
	optionBasisModel = "model"

	stockOptionQuoteReads = 4
)

var (
	errStockReadUnplanned  = errors.New("the read is outside the read plan of this cycle")
	errStockSessionRefused = errors.New("the Robinhood session of this cycle was refused; no login is started")
	errStockSessionMissing = errors.New("no Robinhood session is open, and this config prices options from Robinhood quotes; no model price is used and no login is started")
)

type stockOptionRead struct {
	start sync.Once
	done  chan struct{}
	value any
	err   error
}

type stockOptionReader struct {
	sc        StrategyConfig
	inGo      bool
	args      optionsEngineArgs
	positions string
	legs      []optionLegRequest
	bundle    regimeBundleKey
	done      chan struct{}
}

type stockOptionPlan struct {
	at      time.Time
	readers []*stockOptionReader
	venue   *rhReader
	token   func() *rhToken
	yahoo   *yahooStockCandles
	candles *candleCycle
	cycle   *engineCycle

	ctx     context.Context
	end     context.CancelCauseFunc
	slots   chan struct{}
	started time.Time

	mu     sync.Mutex
	reads  map[string]*stockOptionRead
	sent   int
	failed []string
}

func robinhoodSessionExpected(strategies []StrategyConfig) bool {
	return robinhoodCredentials().complete() && slices.ContainsFunc(strategies, func(sc StrategyConfig) bool {
		return sc.Platform == regimePlatformRobinhood && (sc.CapitalPct > 0 || robinhoodCandleCheckStrategy(sc) && robinhoodIsLive(sc.Args))
	})
}

func newStockOptionPlan(at time.Time, session *rhSession, expected bool, quotes *rhQuotes) *stockOptionPlan {
	p := &stockOptionPlan{at: at.UTC(), reads: map[string]*stockOptionRead{}, slots: make(chan struct{}, stockOptionQuoteReads)}
	if !expected {
		return p
	}
	token := session.current()
	p.venue = &rhReader{session: session, client: session.client, renewed: true}
	p.token = sync.OnceValue(func() *rhToken {
		if token == nil && quotes != nil {
			select {
			case <-quotes.opened:
			case <-p.ctx.Done():
			}
			return session.current()
		}
		return token
	})
	return p
}

func (p *stockOptionPlan) basis() string {
	if p.venue != nil {
		return optionBasisQuote
	}
	return optionBasisModel
}

func (p *stockOptionPlan) entrySource() string {
	if p == nil {
		return ""
	}
	if p.venue != nil {
		return robinhoodMarkSourceQuote
	}
	return robinhoodMarkSourceModel
}

func (p *stockOptionPlan) reader(id string) *stockOptionReader {
	if p == nil {
		return nil
	}
	for _, r := range p.readers {
		if r.sc.ID == id {
			return r
		}
	}
	return nil
}

func (p *stockOptionPlan) add(sc StrategyConfig, state *StrategyState) error {
	r := &stockOptionReader{sc: sc, inGo: sc.Type == "options" && robinhoodDecidesInGo(sc, nil), legs: collectOptionLegRequests(state, sc.Platform, p.at), done: make(chan struct{})}
	if sc.Type != "options" && len(r.legs) == 0 {
		return nil
	}
	var err error
	if r.inGo {
		r.args, _ = parseRobinhoodOptionsArgs(sc.Args)
		if state != nil {
			r.positions, err = EncodeAllPositionsJSON(state.Platform, state.OptionPositions, state.Positions)
		}
	}
	if sc.Type == "options" {
		if req, ok := strategyRegimeBundleRequest(sc, nil); ok {
			r.bundle = req.Key
		}
	}
	p.readers = append(p.readers, r)
	return err
}

func (p *stockOptionPlan) needs() []candleNeed {
	var out []candleNeed
	add := func(ticker, timeframe string, rows int) {
		if ticker != "" && robinhoodStockUnderlyingError(ticker) == "" {
			out = append(out, candleNeed{strings.ToUpper(strings.TrimSpace(ticker)), timeframe, rows, candleRankOptions})
		}
	}
	for _, r := range p.readers {
		if r.sc.Type == "options" {
			add(optionsConfigUnderlying(r.sc.Args), optionDailyTF, robinhoodStockDailyRows)
		}
		if r.inGo && r.args.momentum() {
			add(r.args.underlying, optionMomentumTF, optionMomentumRows)
		}
		for _, leg := range r.legs {
			if session, _, err := robinhoodLegSession(leg); leg.PreError == "" && err == nil && p.at.Before(session.Cutoff) {
				add(leg.Underlying, optionDailyTF, robinhoodStockDailyRows)
			}
		}
	}
	return out
}

func (c *marketFeedContext) startStockOptionReads(due []StrategyConfig, cfg *Config, state *AppState, mu *sync.RWMutex) {
	var strategies []StrategyConfig
	for _, sc := range due {
		if sc.Platform == regimePlatformRobinhood {
			strategies = append(strategies, sc)
		}
	}
	if len(strategies) == 0 {
		return
	}
	plan := newStockOptionPlan(tradingNow(), robinhoodSession, robinhoodSessionExpected(cfg.Strategies), c.robinhood)
	mu.RLock()
	for _, sc := range strategies {
		if err := plan.add(sc, state.Strategies[sc.ID]); err != nil {
			fmt.Fprintf(os.Stderr, "[robinhood-options] WARN: %s: %v\n", sc.ID, err)
		}
	}
	mu.RUnlock()
	if len(plan.readers) == 0 {
		return
	}
	needs := plan.needs()
	for _, req := range collectRegimeBundleRequests(due, cfg.Regime) {
		if req.Key.Platform == regimePlatformRobinhood && req.Key.AssetClass == robinhoodAssetClassStock && regimeBundleEngine(req, due, cfg.Regime, c) == strategyEngineGo {
			needs = append(needs, spotBundleNeed(req))
		}
	}
	if err := plan.start(shutdownReadOnlyCtx, yahooVenue, needs); err != nil {
		fmt.Fprintf(os.Stderr, "[robinhood-options] WARN: no read was started: %v\n", err)
		return
	}
	c.stocks = plan
	for _, r := range plan.readers {
		if r.sc.Type == "options" {
			c.joinTail(tailReader{id: r.sc.ID, bundle: r.bundle, wait: func() { <-r.done }, stop: func() { plan.stop(errOptionWaitEnded) }})
		}
	}
	report := make(chan struct{})
	c.stockReport = report
	go func() {
		defer close(report)
		fmt.Print(plan.report())
	}()
}

func (p *stockOptionPlan) start(parent context.Context, client *yahooClient, needs []candleNeed) error {
	source, err := newYahooStockCandles(client)
	if err != nil {
		return err
	}
	p.yahoo, p.started = source, time.Now()
	p.candles = startCandleCycle(parent, source, needs, client.budget.now(), client.batchTimeout)
	p.cycle = newVenueEngineCycle(robinhoodStockEngineMarket, p.candles)
	stoppable, end := context.WithCancelCause(parent)
	ctx, cancel := context.WithTimeout(stoppable, rhReadBudget)
	p.ctx, p.end = ctx, end
	var running sync.WaitGroup
	for _, r := range p.readers {
		running.Go(func() { p.discover(r) })
	}
	go func() {
		running.Wait()
		cancel()
		end(nil)
	}()
	return nil
}

func (p *stockOptionPlan) stop(cause error) {
	p.candles.stop(cause)
	p.end(cause)
}

func (p *stockOptionPlan) guard(what string) {
	if r := recover(); r != nil {
		p.note(fmt.Sprintf("%s: panic: %v", what, r))
		fmt.Fprintf(os.Stderr, "[ERROR] [robinhood-options] %s: panic: %v\n%s\n", what, r, debug.Stack())
	}
}

func (p *stockOptionPlan) discover(r *stockOptionReader) {
	defer close(r.done)
	view := stockOptionView{plan: p, fetch: true}
	var work sync.WaitGroup
	run := func(what string, do func()) {
		work.Go(func() {
			defer p.guard(r.sc.ID + " " + what)
			do()
		})
	}
	if r.inGo && r.positions != "" {
		run("check", func() {
			optionengine.Check(optionengine.Request{Strategy: r.args.strategy, Underlying: r.args.underlying, Positions: r.positions},
				stockOptionPlatform{view, r.args.underlying}, stockOptionMarket{view, r.args.underlying})
		})
	}
	for _, leg := range r.legs {
		if leg.PreError == "" {
			run("mark", func() { view.forLeg(leg).markLeg(leg, p.at) })
		}
	}
	work.Wait()
}

func (p *stockOptionPlan) note(text string) {
	if p.venue != nil {
		text = p.venue.session.redact(text)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.failed = append(p.failed, "[robinhood-options] WARN: "+text+"\n")
}

func (p *stockOptionPlan) finished(what string, err error) error {
	p.mu.Lock()
	p.sent++
	p.mu.Unlock()
	if err == nil {
		return nil
	}
	if cause := context.Cause(p.ctx); cause != nil {
		err = venueReadStopReason(cause)
	}
	p.note(what + ": " + err.Error())
	return err
}

func (p *stockOptionPlan) ask(what string, read func(r *rhReader) error) error {
	return p.finished(what, func() error {
		select {
		case p.slots <- struct{}{}:
		case <-p.ctx.Done():
			return p.ctx.Err()
		}
		defer func() { <-p.slots }()
		own := *p.venue
		opened := p.token()
		if opened == nil {
			return errStockSessionMissing
		}
		own.token = *opened
		if token := own.session.current(); token == nil || token.Access != own.token.Access {
			return errStockSessionRefused
		}
		if err := own.client.paused(); err != nil {
			return &upstreamStatusError{429, "rate limited: " + err.Error()}
		}
		return read(&own)
	}())
}

func (p *stockOptionPlan) report() string {
	for _, r := range p.readers {
		<-r.done
	}
	p.candles.finish()
	legs, failed := 0, 0
	for _, r := range p.readers {
		legs += len(r.legs)
	}
	var lines []string
	for _, e := range p.candles.entries {
		if e.err != nil {
			failed++
			lines = append(lines, fmt.Sprintf("[robinhood-options] WARN: %s %s candles: %v\n", e.symbol, e.key.Timeframe, e.err))
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	failed += len(p.failed)
	lines = append(lines, p.failed...)
	slices.Sort(lines)
	return fmt.Sprintf("[robinhood-options] basis=%s legs=%d reads=%d failed=%d seconds=%.1f\n%s", p.basis(), legs, len(p.candles.entries)+p.sent, failed,
		time.Since(p.started).Seconds(), strings.Join(lines, ""))
}

type stockOptionView struct {
	plan  *stockOptionPlan
	fetch bool
	model bool
}

func (v stockOptionView) forLeg(req optionLegRequest) stockOptionView {
	v.model = req.MarkSource != robinhoodMarkSourceQuote
	return v
}

func stockOptionValue[T any](v stockOptionView, key string, read func() (T, error)) (T, error) {
	var none T
	p := v.plan
	p.mu.Lock()
	r := p.reads[key]
	if r == nil && v.fetch {
		r = &stockOptionRead{done: make(chan struct{}), err: errors.New("the read did not end")}
		p.reads[key] = r
	}
	p.mu.Unlock()
	if r == nil {
		return none, errStockReadUnplanned
	}
	if v.fetch {
		r.start.Do(func() {
			defer close(r.done)
			value, err := read()
			r.value, r.err = value, err
		})
	}
	<-r.done
	if r.err != nil {
		return none, r.err
	}
	return r.value.(T), nil
}

func (v stockOptionView) quoted() bool { return v.plan.venue != nil && !v.model }

func askStockOption[T any](v stockOptionView, key, what string, read func(ctx context.Context, r *rhReader) (T, error)) (T, error) {
	return stockOptionValue(v, key, func() (T, error) {
		var out T
		err := v.plan.ask(what, func(r *rhReader) (err error) {
			out, err = read(v.plan.ctx, r)
			return err
		})
		return out, err
	})
}

func (v stockOptionView) venuePrice(ticker string) (float64, error) {
	return askStockOption(v, "price "+ticker, ticker+" stock quote", func(ctx context.Context, r *rhReader) (float64, error) {
		return r.stockPrice(ctx, ticker)
	})
}

func (v stockOptionView) chain(ticker string) (string, error) {
	return askStockOption(v, "chain "+ticker, ticker+" option chain id", func(ctx context.Context, r *rhReader) (string, error) {
		return r.optionChain(ctx, ticker)
	})
}

func (v stockOptionView) expiries(ticker string) ([]time.Time, error) {
	chain, err := v.chain(ticker)
	if err != nil {
		return nil, err
	}
	return askStockOption(v, "expiries "+ticker, ticker+" option expiries", func(ctx context.Context, r *rhReader) ([]time.Time, error) {
		return r.optionExpiries(ctx, ticker, chain)
	})
}

func (v stockOptionView) strikes(ticker, optionType, expiry string) ([]float64, error) {
	chain, err := v.chain(ticker)
	if err != nil {
		return nil, err
	}
	want := rhOptionContract{underlying: ticker, optionType: optionType, expiry: expiry}
	return askStockOption(v, "strikes "+want.text(), fmt.Sprintf("%s %s %s strikes", ticker, expiry, optionType), func(ctx context.Context, r *rhReader) ([]float64, error) {
		return r.optionStrikes(ctx, chain, want)
	})
}

func (v stockOptionView) quote(want rhOptionContract) (rhOptionQuote, error) {
	chain, err := v.chain(want.underlying)
	if err != nil {
		return rhOptionQuote{}, err
	}
	link, err := askStockOption(v, "contract "+want.text(), want.text()+" contract", func(ctx context.Context, r *rhReader) (string, error) {
		return r.optionLink(ctx, chain, want)
	})
	if err != nil {
		return rhOptionQuote{}, err
	}
	return askStockOption(v, "quote "+want.text(), want.text()+" quote", func(ctx context.Context, r *rhReader) (rhOptionQuote, error) {
		return r.optionQuote(ctx, link)
	})
}

func (v stockOptionView) settlement(ticker string, session, opened time.Time) (price float64, pending string, err error) {
	p := v.plan
	date, from := session.Format(time.DateOnly), session.AddDate(0, 0, -robinhoodSettlementDays)
	if day := civilDate(opened.In(p.yahoo.zone)); !opened.IsZero() && day.Before(from) {
		from = day
	}
	what := ticker + " settlement close " + date
	settled, err := stockOptionValue(v, what+" from "+from.Format(time.DateOnly), func() (stockSettlement, error) {
		out, err := p.yahoo.settlementClose(p.ctx, ticker, session, from, p.at)
		if err == nil {
			out.closeErr = p.finished(what, out.closeErr)
			return out, nil
		}
		return out, p.finished(what, err)
	})
	if err != nil {
		return 0, "", err
	}
	if split, err := p.yahoo.splitReason(ticker, settled.events, opened, session); split != "" || err != nil {
		return 0, split, err
	}
	return settled.price, settled.pending, settled.closeErr
}

func (v stockOptionView) entrySplit(ticker string, opened, cutoff time.Time) (string, error) {
	if opened.IsZero() {
		return "", nil
	}
	if _, err := v.closes(ticker, optionDailyTF, robinhoodStockDailyRows); err != nil {
		return "", err
	}
	p := v.plan
	span := p.yahoo.dailyEvents(ticker)
	if span.from > opened.Unix() {
		day := civilDate(opened.In(p.yahoo.zone))
		what := ticker + " splits since " + day.Format(time.DateOnly)
		events, err := stockOptionValue(v, what, func() ([]yahooEvent, error) {
			events, err := p.yahoo.splitsSince(p.ctx, ticker, day, p.at)
			return events, p.finished(what, err)
		})
		if err != nil {
			return "", err
		}
		span.events = events
	}
	return p.yahoo.splitReason(ticker, span.events, opened, civilDate(cutoff.In(p.yahoo.zone)))
}

func (v stockOptionView) closes(ticker, timeframe string, rows int) ([]float64, error) {
	return v.plan.candles.closes(ticker, timeframe, rows)
}
