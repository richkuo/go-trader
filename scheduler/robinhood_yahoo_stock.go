package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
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
	zone  *time.Location
	mu    sync.Mutex
	daily map[string]yahooEventSpan
}

type yahooEventSpan struct {
	from   int64
	events []yahooEvent
}

func newYahooStockCandles(client *yahooClient) (*yahooStockCandles, error) {
	zone, err := time.LoadLocation(robinhoodStockZone)
	return &yahooStockCandles{yahooLane: newYahooLane(client), zone: zone, daily: map[string]yahooEventSpan{}}, err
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
	s.mu.Lock()
	s.daily[key.Symbol] = yahooEventSpan{rows[0].At, chart.Events}
	s.mu.Unlock()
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

func (s *yahooStockCandles) dailyEvents(ticker string) yahooEventSpan {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.daily[ticker]
}

func (s *yahooStockCandles) window(from, to time.Time) yahooAsk {
	return yahooAsk{Interval: yahooIntervalDay, From: midnightIn(from, s.zone).Unix(), To: midnightIn(to.AddDate(0, 0, 1), s.zone).Unix()}
}

func (s *yahooStockCandles) splitsSince(ctx context.Context, ticker string, from, at time.Time) ([]yahooEvent, error) {
	ask := s.window(from, civilDate(at.UTC()))
	ask.Ticker = ticker
	chart, _, err := s.series(ctx, ask)
	if err != nil {
		return nil, err
	}
	return chart.Events, chart.EventsErr
}

func (s *yahooStockCandles) splitReason(ticker string, events []yahooEvent, opened, session time.Time) (string, error) {
	for _, event := range events {
		day := s.day(event.At)
		expired, held := day.After(session), !opened.IsZero() && event.At > opened.Unix()
		switch {
		case !event.Split || !expired && !held:
		case !finiteAmount(event.Ratio):
			return "", errors.New("malformed split field")
		case event.Ratio != 0 && event.Ratio != 1:
			split := fmt.Sprintf("%s split %s on %s", ticker, strconv.FormatFloat(event.Ratio, 'g', 6, 64), day.Format(time.DateOnly))
			if expired {
				return "split after expiry: " + split + " changes the close basis", nil
			}
			return "split since entry: " + split + " changes the price basis, and the leg keeps its old strike", nil
		}
	}
	return "", nil
}

type stockSettlement struct {
	events   []yahooEvent
	price    float64
	pending  string
	closeErr error
}

func (s *yahooStockCandles) settlementClose(ctx context.Context, ticker string, session, from, at time.Time) (stockSettlement, error) {
	end := civilDate(at.UTC())
	if session.After(end) {
		end = session
	}
	ask := s.window(from, end)
	ask.Ticker = ticker
	chart, rows, err := s.series(ctx, ask)
	if err == nil {
		err = chart.EventsErr
	}
	if err != nil {
		return stockSettlement{}, err
	}
	out := stockSettlement{events: chart.Events}
	date := session.Format(time.DateOnly)
	for _, row := range rows {
		if !s.day(row.At).Equal(session) {
			continue
		}
		if !finitePositive(row.Close) {
			out.closeErr = fmt.Errorf("close %v on %s is not positive", row.Close, date)
		}
		out.price = row.Close
		return out, nil
	}
	out.pending = fmt.Sprintf("no daily bar for %s on expected session %s", ticker, date)
	if len(rows) == 0 {
		out.pending += fmt.Sprintf(" (no rows in %s..%s)", s.day(ask.From).Format(time.DateOnly), s.day(ask.To).Format(time.DateOnly))
	}
	return out, nil
}
