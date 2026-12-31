package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

const (
	robinhoodStockZone       = "America/New_York"
	robinhoodStockDailyRows  = 1000
	robinhoodStockClosedGap  = "Robinhood stock bars follow exchange sessions and have no closed-bar timing rule"
	robinhoodSettlementDays  = 7
	robinhoodStockOldRowDays = 7
	yahooStockDailyRange     = "90d"
)

var yahooStockRanges = map[string]string{yahooIntervalDay: yahooStockDailyRange, yahooIntervalFour: yahooRangeCaps[yahooIntervalFour]}

var robinhoodStockEngineMarket = &engineMarket{
	platform:      spotEngineMarket.platform,
	closureRule:   robinhoodEngineMarket.closureRule,
	currentTiming: robinhoodEngineMarket.currentTiming,
	closedFrame:   robinhoodEngineMarket.closedFrame,
	checkTiming:   spotEngineMarket.checkTiming,
	barTime:       pythonISOTime,
	historySource: regimePlatformRobinhood,
	closedGap:     robinhoodStockClosedGap,
}

type yahooStockCandles struct {
	yahooLane
	zone *time.Location
}

func newYahooStockCandles(client *yahooClient) (*yahooStockCandles, error) {
	zone, err := time.LoadLocation(robinhoodStockZone)
	return &yahooStockCandles{newYahooLane(client), zone}, err
}

func (s *yahooStockCandles) Prepare(context.Context) error { return nil }

func (s *yahooStockCandles) MaxRows() int { return math.MaxInt }

func (s *yahooStockCandles) Parallel(keys int) int { return max(1, keys) }

func (s *yahooStockCandles) Key(symbol, timeframe string) (marketFeedKey, error) {
	if why := robinhoodStockUnderlyingError(symbol); why != "" {
		return marketFeedKey{}, errors.New(why)
	}
	if yahooStockRanges[timeframe] == "" {
		return marketFeedKey{}, fmt.Errorf("unsupported Robinhood stock timeframe '%s'", timeframe)
	}
	return marketFeedKey{Host: s.client.base, Namespace: robinhoodAssetClassStock, Symbol: strings.ToUpper(symbol), Timeframe: timeframe}, nil
}

func (s *yahooStockCandles) BoundaryMs(openMs int64, _ string, _ int) int64 {
	day := civilDate(time.UnixMilli(openMs).In(s.zone))
	if sessions, err := robinhoodOptionSessions(); err == nil {
		if next, ok := sessions.nextAfter(day); ok {
			return sessions.closing(next).Add(optionSessionReadDelay).UnixMilli()
		}
	}
	return time.UnixMilli(openMs).AddDate(0, 0, robinhoodStockOldRowDays).UnixMilli()
}

func (s *yahooStockCandles) Fetch(ctx context.Context, key marketFeedKey, _ int) ([]candleRow, error) {
	ask := yahooAsk{Ticker: key.Symbol, Interval: key.Timeframe, Range: yahooStockRanges[key.Timeframe]}
	chart, rows, err := s.series(ctx, ask)
	if err != nil {
		return nil, err
	}
	out := yahooCandleRows(rows)
	if key.Timeframe != yahooIntervalDay || len(out) == 0 {
		return out, nil
	}
	if chart.EventsErr != nil {
		return nil, fmt.Errorf("%s: %w", ask.path(), chart.EventsErr)
	}
	dated := []int64{rows[len(rows)-1].At}
	for _, event := range chart.Events {
		if event.At < chart.ReceivedAt.Unix() {
			dated = append(dated, event.At)
		}
	}
	last := s.day(out[len(out)-1].OpenMs / 1000)
	for _, at := range dated {
		if s.day(at).After(last) {
			empty := candleRow{OpenMs: midnightIn(s.day(at), s.zone).UnixMilli()}
			for i := range empty.Cells {
				empty.Cells[i] = math.NaN()
			}
			return append(out, empty), nil
		}
	}
	return out, nil
}

func (s *yahooStockCandles) day(at int64) time.Time { return civilDate(time.Unix(at, 0).In(s.zone)) }

func (s *yahooStockCandles) series(ctx context.Context, ask yahooAsk) (*yahooChart, []yahooRow, error) {
	chart, err := s.chart(ctx, ask)
	if err != nil {
		return nil, nil, err
	}
	if chart.Zone != robinhoodStockZone {
		return nil, nil, fmt.Errorf("Yahoo %s %s rows follow the time zone %q, and only %s is supported", ask.Ticker, ask.Interval, chart.Zone, robinhoodStockZone)
	}
	rows, err := yahooSeriesRows(chart, ask, ask.Interval, robinhoodStockZone)
	return chart, rows, err
}

func (s *yahooStockCandles) settlementAsk(ticker string, session, at time.Time) yahooAsk {
	end := civilDate(at.UTC())
	if session.After(end) {
		end = session
	}
	return yahooAsk{Ticker: ticker, Interval: yahooIntervalDay, From: midnightIn(session.AddDate(0, 0, -robinhoodSettlementDays), s.zone).Unix(),
		To: midnightIn(end.AddDate(0, 0, 1), s.zone).Unix()}
}

func (s *yahooStockCandles) settlementClose(ctx context.Context, ticker string, session, at time.Time) (price float64, pending string, err error) {
	ask := s.settlementAsk(ticker, session, at)
	chart, rows, err := s.series(ctx, ask)
	if err == nil {
		err = chart.EventsErr
	}
	if err != nil {
		return 0, "", err
	}
	date := session.Format(time.DateOnly)
	for _, event := range chart.Events {
		day := s.day(event.At)
		switch {
		case !event.Split || !day.After(session):
		case !finiteAmount(event.Ratio):
			return 0, "", errors.New("malformed split field")
		case event.Ratio != 0 && event.Ratio != 1:
			return 0, fmt.Sprintf("split after expiry: %s split %s on %s changes the close basis", ticker, strconv.FormatFloat(event.Ratio, 'g', 6, 64), day.Format(time.DateOnly)), nil
		}
	}
	for _, row := range rows {
		if !s.day(row.At).Equal(session) {
			continue
		}
		if !finitePositive(row.Close) {
			return 0, "", fmt.Errorf("close %v on %s is not positive", row.Close, date)
		}
		return row.Close, "", nil
	}
	if len(rows) == 0 {
		return 0, fmt.Sprintf("no daily bar for %s on expected session %s (no rows in %s..%s)", ticker, date, s.day(ask.From).Format(time.DateOnly), s.day(ask.To).Format(time.DateOnly)), nil
	}
	return 0, fmt.Sprintf("no daily bar for %s on expected session %s", ticker, date), nil
}
