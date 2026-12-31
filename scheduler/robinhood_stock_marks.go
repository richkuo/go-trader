package main

import (
	"context"
	"fmt"
	"time"
)

type stockMarkSource struct {
	stocks *stockOptionPlan
	yahoo  *yahooClient
	class  venueRequestClass
	slots  chan struct{}
}

func (r *priceReads) startRobinhoodStocks(stocks *stockOptionPlan) {
	src := stockMarkSource{stocks: stocks, yahoo: yahooVenue, class: r.class(), slots: make(chan struct{}, yahooParallelReads)}
	r.startEach(laneRobinhoodStock, func(ctx context.Context, i markInstrument) mark {
		since := r.plan.heldSince(i)
		key := fmt.Sprintf("%s since %d", i, since.Unix())
		return robinhoodSeenMarks.read(key, src.class, stockTimeProblem, func() (mark, error) { return src.fetch(ctx, i.Symbol, since) })
	})
}

func (src stockMarkSource) fetch(ctx context.Context, ticker string, since time.Time) (mark, error) {
	chart, err := src.chart(ctx, ticker, since)
	if err == nil {
		err = chart.EventsErr
	}
	if err != nil {
		return failedMark("yahoo "+ticker, "%v", err), err
	}
	m := chart.riskMark(ticker, time.Now().UTC(), stockTimeProblem, yahooStockKind, yahooFundKind)
	m.splits = chart.Events
	return m, nil
}

func (src stockMarkSource) chart(ctx context.Context, ticker string, since time.Time) (*yahooChart, error) {
	if span, planned, err := src.stocks.dailyChart(ctx, ticker); err != nil || planned && (since.IsZero() || span.from <= since.Unix()) {
		return span.chart, err
	}
	candles, err := newYahooStockCandles(src.yahoo)
	if err != nil {
		return nil, err
	}
	today := civilDate(time.Now().UTC())
	from := today.AddDate(0, 0, -robinhoodSettlementDays)
	if day := civilDate(since.In(candles.zone)); !since.IsZero() && day.Before(from) {
		from = day
	}
	ask := candles.window(from, today)
	ask.Ticker = ticker
	select {
	case src.slots <- struct{}{}:
		defer func() { <-src.slots }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if src.class == venueRequestView {
		if _, err := src.yahoo.budget.admit(robinhoodViewRequest, src.class); err != nil {
			return nil, err
		}
	}
	return src.yahoo.chart(ctx, ask)
}

func (p *stockOptionPlan) dailyChart(ctx context.Context, ticker string) (span yahooEventSpan, planned bool, err error) {
	if p == nil {
		return span, false, nil
	}
	select {
	case <-p.candles.planned:
	case <-ctx.Done():
		return span, true, ctx.Err()
	}
	read := p.candles.names[candleName{ticker, optionDailyTF}]
	if read == nil {
		return span, false, nil
	}
	select {
	case <-read.done:
	case <-ctx.Done():
		return span, true, ctx.Err()
	}
	if span = p.yahoo.dailyEvents(ticker); read.err != nil || span.chart == nil {
		return span, read.err != nil, read.err
	}
	return span, true, nil
}

func stockTimeProblem(asOf, now time.Time) string {
	why := markTimeProblem(asOf, now)
	if why == "" || asOf.IsZero() || asOf.After(now) {
		return why
	}
	sessions, err := robinhoodOptionSessions()
	if err != nil {
		return err.Error()
	}
	due := now.Add(-markFreshLimit)
	traded, ok := sessions.lastTraded(due)
	switch {
	case !ok:
		return fmt.Sprintf("the %s calendar has no session near %s", sessions.table.Calendar, now.UTC().Format(time.DateOnly))
	case traded.Before(due):
		traded = traded.Add(-markFreshLimit)
	}
	if asOf.Before(traded) {
		return why
	}
	return ""
}
