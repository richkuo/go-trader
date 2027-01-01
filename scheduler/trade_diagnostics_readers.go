package main

import (
	"context"
	"errors"
	"fmt"
	"math"
)

const (
	binanceUSDiagnosticsSource = "binanceus:go:range"
	robinhoodDiagnosticsSource = "robinhood:go:yahoo"
)

func (c *binanceUSClient) diagnosticsMarkets(ctx context.Context) (*binanceUSMarkets, error) {
	c.mu.Lock()
	markets, load := c.markets, c.loading
	c.mu.Unlock()
	if markets != nil {
		return markets, nil
	}
	if load != nil {
		select {
		case <-load.done:
			return load.markets, load.err
		case <-ctx.Done():
			return nil, binanceUSTransportFailure(binanceUSMarketsPath, ctx.Err())
		}
	}
	markets, err := c.loadMarkets(ctx, venueRequestDiagnostics)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.markets == nil {
		c.markets, c.refreshAt = markets, markets.at.Add(binanceUSMarketsLifetime)
	}
	return c.markets, nil
}

func goBinanceUSCandleRange(client *binanceUSClient, symbol, timeframe string, w diagnosticsWindow) ([]UICandle, string, error) {
	ctx, cancel := context.WithTimeout(shutdownReadOnlyCtx, client.batchTimeout)
	defer cancel()
	markets, err := client.diagnosticsMarkets(ctx)
	if err != nil {
		return nil, "", venueReadCause(err)
	}
	id, ok := markets.resolve(symbol)
	if !ok {
		return nil, "", unlistedBinanceUSMarket(symbol)
	}
	var out []UICandle
	for cursor, pages := w.opens[0], 0; cursor <= w.last(); pages++ {
		if pages >= hlDiagnosticsMaxPages {
			return nil, "", fmt.Errorf("the candle range needs more than %d pages, so it is truncated", hlDiagnosticsMaxPages)
		}
		rows := 0
		for open := cursor; open <= w.last() && rows < binanceUSKlinesMaxRows; open = w.grid.next(open) {
			rows++
		}
		page, failure := client.klinesFrom(ctx, id, timeframe, cursor, rows, venueRequestDiagnostics)
		if failure != nil {
			return nil, "", venueReadCause(failure)
		}
		if len(page) == 0 {
			break
		}
		newest, latest := int64(0), client.budget.now().Add(candleMaxClockSkew).UnixMilli()
		for _, row := range page {
			if row.Cells[0] == 0 {
				return nil, "", errors.New("a Binance US candle has no usable opening time")
			}
			if row.OpenMs <= latest {
				newest = max(newest, row.OpenMs)
			}
			candle, err := diagnosticsCandle(row)
			if err != nil {
				return nil, "", err
			}
			out = append(out, candle)
		}
		if newest < cursor {
			return nil, "", errors.New("the candle range stalled: a page did not advance in time")
		}
		cursor = w.grid.next(newest)
	}
	return out, binanceUSDiagnosticsSource, nil
}

func diagnosticsCandle(row candleRow) (UICandle, error) {
	if row.OpenMs%1000 != 0 {
		return UICandle{}, candleCoverage("a candle opens at %d ms, off the candle boundaries", row.OpenMs)
	}
	c := UICandle{Time: row.OpenMs / 1000, Open: row.Cells[1], High: row.Cells[2], Low: row.Cells[3], Close: row.Cells[4], Volume: row.Cells[5]}
	if row.Defect != "" {
		c.Close = math.NaN()
	}
	return c, nil
}

func diagnosticsCandles(rows []candleRow) ([]UICandle, error) {
	out := make([]UICandle, 0, len(rows))
	for _, row := range rows {
		candle, err := diagnosticsCandle(row)
		if err != nil {
			return nil, err
		}
		out = append(out, candle)
	}
	return out, nil
}

func goRobinhoodCandleRange(client *yahooClient, symbol, timeframe string, w diagnosticsWindow) ([]UICandle, string, error) {
	ctx, cancel := context.WithTimeout(shutdownReadOnlyCtx, client.batchTimeout)
	defer cancel()
	now := client.budget.now().UnixMilli()
	rows := len(w.opens)
	for open := w.grid.next(w.last()); open <= now; open = w.grid.next(open) {
		rows++
	}
	source := newYahooCandles(client, []candleNeed{{Symbol: symbol, Timeframe: timeframe, Rows: rows}})
	if _, err := source.Key(symbol, timeframe); err != nil {
		return nil, "", err
	}
	if _, err := client.budget.admit(1, venueRequestDiagnostics); err != nil {
		return nil, "", err
	}
	read, err := source.read(ctx, source.series(symbol, timeframe))
	if err != nil {
		return nil, "", err
	}
	if len(read.chart.Rows) == 0 {
		if limit, capped := yahooRangeCaps[read.ask.Interval]; capped && now-w.opens[0] > int64(yahooRanges[yahooRangeRank(limit)].days)*yahooDayMs {
			return nil, "", candleCoverage("Yahoo serves %s candles for the last %s only, and the window opens at %s", read.ask.Interval, limit, candleTimeText(w.opens[0]))
		}
		return nil, robinhoodDiagnosticsSource, nil
	}
	target, err := yahooDiagnosticsRows(read, timeframe, w)
	if err != nil {
		return nil, "", err
	}
	out, err := diagnosticsCandles(target)
	return out, robinhoodDiagnosticsSource, err
}

func yahooDiagnosticsRows(read *yahooRead, timeframe string, w diagnosticsWindow) ([]candleRow, error) {
	chart, ask, interval := read.chart, read.ask, robinhoodTimeframes[timeframe].Yahoo
	rows, err := yahooCryptoRows(chart, ask, ask.Interval)
	if err != nil {
		return nil, err
	}
	grid, known := yahooCandleGrid(ask.Interval)
	if !known {
		return nil, fmt.Errorf("the candle boundaries of the Yahoo interval %q are not verified", ask.Interval)
	}
	end := w.grid.next(w.last())
	for i, row := range chart.Rows[1:] {
		before, at := chart.Rows[i].At*1000, row.At*1000
		live := i+2 == len(chart.Rows) && at > before
		if slot := grid.open(at); slot == grid.open(before) && slot >= w.opens[0] && slot < end && !live {
			return nil, candleCoverage("Yahoo repeats the %s candle at %s", ask.Interval, candleTimeText(slot))
		}
	}
	needed := grid.open(w.toMs)
	for open := grid.next(needed); open < end && grid.next(open) <= chart.ReceivedAt.UnixMilli(); open = grid.next(open) {
		needed = open
	}
	var source []candleRow
	for _, row := range rows {
		if row.OpenMs >= w.opens[0] && row.OpenMs < end {
			source = append(source, row)
		}
	}
	candles, err := diagnosticsCandles(source)
	if err != nil {
		return nil, err
	}
	if err := verifyCandleRows(grid, candles, w.opens[0], needed); err != nil {
		return nil, candleCoverage("Yahoo %s source: %v", ask.Interval, err)
	}
	if interval != ask.Interval {
		if rows, err = yahooCryptoRows(chart, ask, interval); err != nil {
			return nil, err
		}
	}
	if hours := yahooResampledHours[timeframe]; hours > 0 {
		rows, _ = resampleYahooHours(rows, hours, chart.ReceivedAt.UnixMilli())
	}
	return rows, nil
}
