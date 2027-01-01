package main

import (
	"errors"
	"fmt"
	"slices"
	"time"
)

const diagMondayOffsetMs = 4 * yahooDayMs

var errDiagnosticsWindowReversed = errors.New("the trade closed before the candle that holds its entry")

type candleCoverageError struct{ reason string }

func (e *candleCoverageError) Error() string { return e.reason }

func candleCoverage(format string, a ...any) error {
	return &candleCoverageError{fmt.Sprintf(format, a...)}
}

type candleGrid struct {
	lengthMs int64
	monday   bool
	month    bool
}

func (g candleGrid) open(ms int64) int64 {
	if g.month {
		at := time.UnixMilli(ms).UTC()
		return time.Date(at.Year(), at.Month(), 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	}
	if g.monday {
		return ms - (ms-diagMondayOffsetMs)%g.lengthMs
	}
	return ms - ms%g.lengthMs
}

func (g candleGrid) next(openMs int64) int64 {
	if g.month {
		return time.UnixMilli(openMs).UTC().AddDate(0, 1, 0).UnixMilli()
	}
	return openMs + g.lengthMs
}

func yahooCandleGrid(interval string) (candleGrid, bool) {
	switch interval {
	case yahooIntervalMonth:
		return candleGrid{month: true}, true
	case yahooIntervalWeek:
		return candleGrid{lengthMs: 7 * yahooDayMs, monday: true}, true
	}
	length := yahooIntervalMs[interval]
	return candleGrid{lengthMs: length}, length > 0
}

func diagnosticsCandleGrid(platform, timeframe string) (candleGrid, bool) {
	if platform == regimePlatformRobinhood {
		if hours := yahooResampledHours[timeframe]; hours > 0 {
			return candleGrid{lengthMs: hours * yahooHourMs}, true
		}
		return yahooCandleGrid(robinhoodTimeframes[timeframe].Yahoo)
	}
	switch timeframe {
	case "1M":
		return candleGrid{month: true}, true
	case "1w":
		return candleGrid{lengthMs: 7 * yahooDayMs, monday: true}, true
	}
	length := closedBarDecisionIntervalsMs[timeframe]
	return candleGrid{lengthMs: length}, length > 0
}

type diagnosticsWindow struct {
	grid  candleGrid
	opens []int64
	toMs  int64
}

func newDiagnosticsWindow(platform, timeframe string, from, to time.Time) (diagnosticsWindow, error) {
	grid, known := diagnosticsCandleGrid(platform, timeframe)
	if !known {
		return diagnosticsWindow{}, candleCoverage("the candle boundaries of timeframe %q are not verified on %s", timeframe, platform)
	}
	w := diagnosticsWindow{grid: grid, toMs: to.UnixMilli()}
	for open := grid.open(from.UnixMilli()); open <= w.toMs; open = grid.next(open) {
		if w.opens = append(w.opens, open); len(w.opens)+2 > diagMaxFetchBars {
			return diagnosticsWindow{}, candleCoverage("the window needs more than %d %s candles", diagMaxFetchBars-2, timeframe)
		}
	}
	if len(w.opens) == 0 {
		return diagnosticsWindow{}, errDiagnosticsWindowReversed
	}
	return w, nil
}

func (w diagnosticsWindow) from() time.Time { return time.UnixMilli(w.opens[0]).UTC() }

func (w diagnosticsWindow) last() int64 { return w.opens[len(w.opens)-1] }

func (w diagnosticsWindow) verify(candles []UICandle) ([]UICandle, error) {
	rows := slices.DeleteFunc(slices.Clone(candles), func(c UICandle) bool {
		at := c.Time * 1000
		return at < w.opens[0] || at > w.toMs
	})
	return rows, verifyCandleRows(w.grid, rows, w.opens[0], w.last())
}

func verifyCandleRows(grid candleGrid, rows []UICandle, first, last int64) error {
	slices.SortStableFunc(rows, func(a, b UICandle) int { return int(a.Time - b.Time) })
	want := first
	for i, row := range rows {
		switch at := row.Time * 1000; {
		case i > 0 && row.Time == rows[i-1].Time:
			return candleCoverage("two candles open at %s", candleTimeText(at))
		case at > want:
			return candleCoverage("no candle opens at %s", candleTimeText(want))
		case at < want:
			return candleCoverage("a candle opens at %s, off the candle boundaries", candleTimeText(at))
		case !tradeReviewCandleValid(row):
			return candleCoverage("the candle at %s has an invalid price or volume", candleTimeText(at))
		}
		want = grid.next(want)
	}
	if want <= last {
		return candleCoverage("no candle opens at %s", candleTimeText(want))
	}
	return nil
}
