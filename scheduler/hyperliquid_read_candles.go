package main

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"time"

	"trading-scheduler/strategyengine"
)

const (
	hlATRCandleLimit         = 200
	hlDiagnosticsMaxPages    = 16
	hlDiagnosticsRangeSource = "hyperliquid:adapter:range"
)

func decodeHLReadCandles(reply any, coin, interval string) ([]hlCandleRaw, error) {
	rows, ok := reply.([]any)
	if !ok {
		return nil, fmt.Errorf("candleSnapshot returned no list: %s", hlReplyText(reply))
	}
	out := make([]hlCandleRaw, 0, len(rows))
	opens := make(map[int64]bool, len(rows))
	for _, v := range rows {
		row, _ := v.(map[string]any)
		bad := func(what string) ([]hlCandleRaw, error) {
			return nil, fmt.Errorf("candleSnapshot returned a row with %s: %s", what, hlReplyText(v))
		}
		if row == nil {
			return bad("no fields")
		}
		if s := row["s"]; s != nil && s != coin {
			return bad("another coin")
		}
		if i := row["i"]; i != nil && i != interval {
			return bad("another interval")
		}
		var c hlCandleRaw
		if c.OpenMs, ok = hlExactInt(row["t"]); !ok {
			return bad("no exact open time")
		}
		if opens[c.OpenMs] {
			return bad("an open time that another row has")
		}
		opens[c.OpenMs] = true
		if raw := row["T"]; raw != nil {
			if c.CloseMs, c.HasClose = hlExactInt(raw); !c.HasClose {
				return bad("no exact close time")
			}
		}
		for _, field := range []struct {
			key string
			to  *float64
		}{{"o", &c.Open}, {"h", &c.High}, {"l", &c.Low}, {"c", &c.Close}, {"v", &c.Volume}} {
			n, err := hlFloatNumber(row[field.key], field.key)
			if err != nil {
				return bad("no usable " + field.key)
			}
			*field.to = n
		}
		if min(c.Open, c.High, c.Low, c.Close) <= 0 || c.Volume < 0 || c.High < max(c.Open, c.Close, c.Low) || c.Low > min(c.Open, c.Close) {
			return bad("prices or a volume that cannot be true")
		}
		out = append(out, c)
	}
	return out, nil
}

func (op hlReadOp) candles(coin, interval string, startMs, endMs int64) ([]hlCandleRaw, error) {
	bound, err := hlCandleRowBound(interval, startMs, endMs)
	if err != nil {
		return nil, err
	}
	var out []hlCandleRaw
	err = op.post("candleSnapshot", map[string]any{"req": map[string]any{"coin": coin, "interval": interval, "startTime": startMs, "endTime": endMs}},
		bound, func(reply any) (int, error) {
			rows, derr := decodeHLReadCandles(reply, coin, interval)
			out = rows
			return len(rows), derr
		})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func goHyperliquidFetchATR(sel hlReadSelection, reason feedRestReason, symbol, timeframe string, period int, atrMethod string) *HyperliquidFetchATRResult {
	op, cancel, err := beginHLReadOp(shutdownReadOnlyCtx, sel, string(reason), false, scriptTimeout)
	defer cancel()
	if err != nil {
		return &HyperliquidFetchATRResult{Error: err.Error()}
	}
	hist, err := hlFetchCandleHistoryWith(symbol, timeframe, hlATRCandleLimit, hlReadNow(), op.candles)
	if err != nil {
		return &HyperliquidFetchATRResult{Error: err.Error()}
	}
	rows := hlCandleRowsFromRaws(hist.Raws)
	res := &HyperliquidFetchATRResult{Candles: len(rows)}
	if len(rows) < period+1 {
		res.Error = fmt.Sprintf("insufficient candles: got %d, need %d", len(rows), period+1)
		return res
	}
	if res.ATR, err = hlLatestATR(rows, period, atrMethod); err != nil {
		res.Error = err.Error()
	}
	return res
}

func hlLatestATR(rows []hlCandleRow, period int, atrMethod string) (float64, error) {
	method, err := strategyengine.NormalizeATRMethod(atrMethod)
	if err != nil {
		return 0, err
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].TimestampMs < rows[j].TimestampMs })
	table := make([][]float64, len(rows))
	for i, r := range rows {
		table[i] = []float64{float64(r.TimestampMs), r.Open, r.High, r.Low, r.Close, r.Volume}
	}
	frame, err := strategyengine.NewFrame(table, nil, strategyengine.Timing{})
	if err != nil {
		return 0, err
	}
	atr := strategyengine.LatestATRPeriod(frame, period, method)
	if atr <= 0 || math.IsInf(atr, 0) {
		return 0, errors.New("latest ATR is not positive")
	}
	return atr, nil
}

func goHyperliquidCandleRange(sel hlReadSelection, symbol, timeframe string, from, to time.Time) ([]UICandle, string, error) {
	op, cancel, err := beginHLReadOp(shutdownReadOnlyCtx, sel, string(feedRestHLDiagnosticsCandles), false, scriptTimeout)
	defer cancel()
	if err != nil {
		return nil, "", err
	}
	if to.IsZero() {
		to = hlReadNow()
	}
	candles, err := op.candleRange(symbol, timeframe, from.Unix()*1000, to.Unix()*1000)
	if err != nil {
		return nil, "", err
	}
	return candles, hlDiagnosticsRangeSource, nil
}

func (op hlReadOp) candleRange(symbol, timeframe string, fromMs, toMs int64) ([]UICandle, error) {
	intervalMs, ok := hlCandleIntervalMs(timeframe)
	if !ok {
		return nil, fmt.Errorf("unsupported Hyperliquid candle interval %q", timeframe)
	}
	maxBars, err := hlCandleMaxSpanBars(timeframe)
	if err != nil {
		return nil, err
	}
	if fromMs < 0 || toMs < fromMs {
		return nil, fmt.Errorf("the candle range [%d, %d] is empty or negative", fromMs, toMs)
	}
	out := []UICandle{}
	lastMs := toMs + intervalMs - 1
	for cursor, pages := fromMs, 0; cursor <= toMs; pages++ {
		if pages >= hlDiagnosticsMaxPages {
			return nil, fmt.Errorf("the candle range needs more than %d pages, so it is truncated", hlDiagnosticsMaxPages)
		}
		pageEnd := min(lastMs, cursor+maxBars*intervalMs-1)
		page, err := op.candles(symbol, timeframe, cursor, pageEnd)
		if err != nil {
			return nil, err
		}
		if len(page) == 0 {
			if pageEnd >= lastMs {
				break
			}
			cursor = pageEnd + 1
			continue
		}
		newest := page[0].OpenMs
		for _, c := range page {
			newest = max(newest, c.OpenMs)
			if c.OpenMs >= cursor && c.OpenMs <= toMs {
				out = append(out, UICandle{Time: c.OpenMs / 1000, Open: c.Open, High: c.High, Low: c.Low, Close: c.Close, Volume: c.Volume})
			}
		}
		if newest < cursor {
			return nil, errors.New("the candle range stalled: a page did not advance in time")
		}
		cursor = newest + intervalMs
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Time < out[j].Time })
	return out, nil
}
