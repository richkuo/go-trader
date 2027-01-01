package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"trading-scheduler/optionengine"
	"trading-scheduler/strategyengine"
)

const (
	entryReviewBars          = 100
	entryReviewMinBars       = 5
	entryReviewFundingDays   = 3
	entryReviewMarketTimeout = 30 * time.Second
)

var entryReviewDecimalText = regexp.MustCompile(`^-?[0-9]+(\.[0-9]+)?([eE][-+]?[0-9]+)?$`)

func readEntryMarket(ctx context.Context, job llmEntryAnalysisJob) llmEntryMarket {
	ctx, cancel := context.WithTimeout(ctx, min(entryReviewMarketTimeout, job.Params.Timeout/2))
	defer cancel()
	coin, _, _ := strings.Cut(job.Symbol, "/")
	switch job.Platform {
	case markVenueHyperliquid:
		return readHLEntryMarket(ctx, job.HLReads, coin, job.Timeframe)
	case markVenueRobinhood:
		read := readRobinhoodEntryCandles
		if job.StratType == "options" {
			read = readRobinhoodStockEntryCandles
		}
		if rows, err := read(ctx, yahooVenue, coin, job.Timeframe); err == nil {
			return llmEntryMarket{Candles: entryCandleStats(rows)}
		}
	}
	return llmEntryMarket{}
}

func readHLEntryMarket(ctx context.Context, sel hlReadSelection, coin, timeframe string) (out llmEntryMarket) {
	op, cancel, err := beginHLReadOp(ctx, sel, string(feedRestHLEntryReview), false, entryReviewMarketTimeout)
	defer cancel()
	if err != nil {
		return out
	}
	now := hlReadNow()
	if hist, err := hlFetchCandleHistoryWith(coin, timeframe, entryReviewBars, now, op.candles); err == nil {
		out.Candles = entryCandleStats(hlEntryCandleRows(hist.Raws, timeframe, now))
	}
	out.Funding = op.entryFunding(coin, now)
	return out
}

func hlEntryCandleRows(raws []hlCandleRaw, timeframe string, now time.Time) []candleRow {
	intervalMs, known := hlCandleIntervalMs(timeframe)
	n := len(raws)
	if !known || n == 0 || now.UnixMilli()-raws[n-1].OpenMs >= 2*intervalMs {
		return nil
	}
	rows := make([]candleRow, n)
	for i, r := range raws {
		if i > 0 && r.OpenMs <= raws[i-1].OpenMs {
			return nil
		}
		rows[i] = candleRow{OpenMs: r.OpenMs, Cells: [candleFields]float64{float64(r.OpenMs), r.Open, r.High, r.Low, r.Close, r.Volume}}
	}
	return rows
}

func (op hlReadOp) entryFunding(coin string, now time.Time) any {
	var rate float64
	err := op.post("metaAndAssetCtxs", map[string]any{}, 0, func(reply any) (int, error) {
		var err error
		rate, err = entryFundingRate(reply, coin)
		return 0, err
	})
	if err != nil {
		return nil
	}
	out := strategyengine.OrderedObject{{Name: "current_rate", Value: rate}}
	endMs := now.UTC().UnixMilli()
	startMs := endMs - entryReviewFundingDays*86_400_000
	bound, err := hlFundingRowBound(startMs, endMs)
	if err != nil {
		return out
	}
	var rates []float64
	err = op.post("fundingHistory", map[string]any{"coin": coin, "startTime": startMs, "endTime": endMs}, bound, func(reply any) (int, error) {
		var err error
		rates, err = entryFundingHistory(reply, startMs, endMs)
		return len(rates), err
	})
	if err != nil || len(rates) == 0 {
		return out
	}
	return append(out, strategyengine.OrderedField{Name: "avg_rate_3d", Value: optionengine.PythonSum(rates) / float64(len(rates))},
		strategyengine.OrderedField{Name: "samples_3d", Value: len(rates)})
}

func entryReviewNumber(v any) (float64, bool) {
	var text string
	switch x := v.(type) {
	case json.Number:
		if text = string(x); text == "-0" {
			return 0, true
		}
	case string:
		text = x
	}
	if !entryReviewDecimalText.MatchString(text) {
		return 0, false
	}
	n, err := strconv.ParseFloat(text, 64)
	return n, err == nil
}

func entryFundingRate(reply any, coin string) (float64, error) {
	parts, _ := reply.([]any)
	if len(parts) < 2 {
		return 0, errors.New("metaAndAssetCtxs has no universe and contexts")
	}
	meta, _ := parts[0].(map[string]any)
	universe, _ := meta["universe"].([]any)
	contexts, _ := parts[1].([]any)
	for i, raw := range universe {
		asset, _ := raw.(map[string]any)
		if asset["name"] != coin {
			continue
		}
		if i < len(contexts) {
			fields, _ := contexts[i].(map[string]any)
			if rate, ok := entryReviewNumber(fields["funding"]); ok {
				return rate, nil
			}
		}
		break
	}
	return 0, fmt.Errorf("metaAndAssetCtxs has no finite funding rate for %s", coin)
}

func entryFundingHistory(reply any, startMs, endMs int64) ([]float64, error) {
	rows, ok := reply.([]any)
	if !ok {
		return nil, errors.New("fundingHistory returned no list")
	}
	rates := make([]float64, 0, len(rows))
	for i, raw := range rows {
		row, _ := raw.(map[string]any)
		stamp, _ := row["time"].(json.Number)
		at, timed := hlExactInt(stamp)
		rate, rated := entryReviewNumber(row["fundingRate"])
		if !timed || !rated || at < startMs || at > endMs {
			return nil, fmt.Errorf("fundingHistory row %d has no usable rate and time", i)
		}
		rates = append(rates, rate)
	}
	return rates, nil
}

func readRobinhoodEntryCandles(ctx context.Context, client *yahooClient, coin, timeframe string) ([]candleRow, error) {
	needs := []candleNeed{{Symbol: coin, Timeframe: timeframe, Rows: entryReviewBars}}
	source := newYahooCandles(client, needs)
	if _, err := source.Key(coin, timeframe); err != nil {
		return nil, err
	}
	if _, err := client.budget.admit(1, venueRequestDiagnostics); err != nil {
		return nil, err
	}
	cycle := startCandleCycle(ctx, source, needs, client.budget.now(), client.batchTimeout)
	_, rows, err := cycle.rows(coin, timeframe, entryReviewBars)
	return rows, err
}

func readRobinhoodStockEntryCandles(ctx context.Context, client *yahooClient, symbol, timeframe string) ([]candleRow, error) {
	source, err := newYahooStockCandles(client)
	if err != nil {
		return nil, err
	}
	if why := robinhoodStockUnderlyingError(symbol); why != "" {
		return nil, errors.New(why)
	}
	span := yahooStockRanges[timeframe]
	if timeframe == yahooIntervalHour {
		span = yahooRangeCaps[yahooIntervalHour]
	}
	if span == "" {
		return nil, fmt.Errorf("the entry review reads no %s stock candles", timeframe)
	}
	if _, err := client.budget.admit(1, venueRequestDiagnostics); err != nil {
		return nil, err
	}
	_, series, err := source.series(ctx, yahooAsk{Ticker: strings.ToUpper(symbol), Interval: timeframe, Range: span})
	if err != nil {
		return nil, err
	}
	rows := yahooCandleRows(series)
	rows = rows[max(0, len(rows)-entryReviewBars):]
	for _, row := range rows {
		if row.Defect != "" {
			return nil, fmt.Errorf("the %s %s candle %s", symbol, timeframe, row.Defect)
		}
	}
	return rows, nil
}

func entryCandleStats(rows []candleRow) any {
	if len(rows) < entryReviewMinBars {
		return nil
	}
	n := len(rows)
	last, high, low := rows[n-1].Cells[4], math.Inf(-1), math.Inf(1)
	for _, row := range rows {
		high, low = max(high, row.Cells[2]), min(low, row.Cells[3])
	}
	change := func(back int) any {
		if n <= back || rows[n-1-back].Cells[4] == 0 {
			return nil
		}
		return strategyengine.RoundDigits((last/rows[n-1-back].Cells[4]-1)*100, 2)
	}
	distance := func(gap, base float64) any {
		if base == 0 {
			return nil
		}
		return strategyengine.RoundDigits(gap/base*100, 2)
	}
	return strategyengine.OrderedObject{{Name: "last_close", Value: last}, {Name: "bars", Value: n}, {Name: "change_pct_5", Value: change(5)},
		{Name: "change_pct_20", Value: change(20)}, {Name: "change_pct_50", Value: change(50)},
		{Name: "pct_below_high", Value: distance(high-last, high)}, {Name: "pct_above_low", Value: distance(last-low, low)}}
}
