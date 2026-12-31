package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	yahooParallelReads = 4
	yahooSlotTime      = time.Second
	yahooRangeMargin   = 1.25
	yahooIntervalHour  = "1h"
	yahooIntervalHalf  = "30m"
	yahooIntervalFour  = "4h"
	yahooIntervalDay   = "1d"
	yahooIntervalWeek  = "1wk"
	yahooIntervalMonth = "1mo"
	yahooHourMs        = int64(time.Hour / time.Millisecond)
	yahooDayMs         = 24 * yahooHourMs
)

var errYahooWaitEnded = errors.New("no Yahoo reply before the wait of this cycle ended")

var yahooIntervalMs = map[string]int64{"1m": 60_000, "2m": 120_000, "5m": 300_000, "15m": 900_000, yahooIntervalHalf: 1_800_000, "90m": 5_400_000,
	yahooIntervalHour: yahooHourMs, yahooIntervalFour: 4 * yahooHourMs, yahooIntervalDay: yahooDayMs, yahooIntervalWeek: 7 * yahooDayMs, yahooIntervalMonth: 31 * yahooDayMs}

var yahooResampledHours = map[string]int64{"2h": 2, "4h": 4, "6h": 6, "8h": 8, "12h": 12}

var yahooRanges = []struct {
	name string
	days float64
}{{"1d", 1}, {"5d", 5}, {"1mo", 28}, {"3mo", 89}, {"6mo", 181}, {"1y", 365}, {"2y", 730}, {"5y", 1826}, {"10y", 3652}, {yahooRangeMax, math.Inf(1)}}

var yahooRangeCaps = map[string]string{"1m": "5d", "2m": "1mo", "5m": "1mo", "15m": "1mo", yahooIntervalHalf: "1mo", "90m": "1mo", yahooIntervalHour: "1y", yahooIntervalFour: "1y"}

func yahooRangeRank(name string) int {
	for i, r := range yahooRanges {
		if r.name == name {
			return i
		}
	}
	return len(yahooRanges) - 1
}

func yahooCryptoRange(timeframe string, rows int) string {
	interval := robinhoodTimeframes[timeframe].Yahoo
	bars := int64(rows) + 2
	if hours := yahooResampledHours[timeframe]; hours > 0 {
		bars = (bars + 1) * hours
	}
	days := float64(yahooIntervalMs[interval]*max(bars, 1))/float64(yahooDayMs)*yahooRangeMargin + 1
	rank := 0
	for yahooRanges[rank].days < days {
		rank++
	}
	if limit, ok := yahooRangeCaps[interval]; ok {
		rank = min(rank, yahooRangeRank(limit))
	}
	return yahooRanges[rank].name
}

func yahooRequestInterval(interval string) string {
	if interval == yahooIntervalHalf {
		return "15m"
	}
	return interval
}

type yahooSeries struct{ ticker, interval string }

type yahooRead struct {
	start sync.Once
	done  chan struct{}
	ask   yahooAsk
	chart *yahooChart
	err   error
}

type yahooLane struct {
	client *yahooClient
	slots  chan struct{}
}

func newYahooLane(client *yahooClient) yahooLane {
	return yahooLane{client, make(chan struct{}, yahooParallelReads)}
}

func (l yahooLane) hold(ctx context.Context) (func(), error) {
	select {
	case l.slots <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	release := sync.OnceFunc(func() { <-l.slots })
	timer := time.AfterFunc(yahooSlotTime, release)
	return func() {
		timer.Stop()
		release()
	}, nil
}

func (l yahooLane) chart(ctx context.Context, ask yahooAsk) (*yahooChart, error) {
	release, err := l.hold(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	return l.client.chart(ctx, ask)
}

type yahooCandles struct {
	yahooLane
	reads map[yahooSeries]*yahooRead
}

func newYahooCandles(client *yahooClient, needs []candleNeed) *yahooCandles {
	s := &yahooCandles{yahooLane: newYahooLane(client), reads: map[yahooSeries]*yahooRead{}}
	for _, need := range needs {
		if _, err := s.Key(need.Symbol, need.Timeframe); err != nil {
			continue
		}
		series := s.series(need.Symbol, need.Timeframe)
		read := s.reads[series]
		if read == nil {
			read = &yahooRead{done: make(chan struct{}), ask: yahooAsk{Ticker: series.ticker, Interval: series.interval, Range: yahooRanges[0].name}}
			s.reads[series] = read
		}
		if want := yahooCryptoRange(need.Timeframe, need.Rows); yahooRangeRank(want) > yahooRangeRank(read.ask.Range) {
			read.ask.Range = want
		}
	}
	return s
}

func (s *yahooCandles) series(symbol, timeframe string) yahooSeries {
	return yahooSeries{robinhoodYahooCryptoMap[symbol], yahooRequestInterval(robinhoodTimeframes[timeframe].Yahoo)}
}

func (s *yahooCandles) MaxRows() int { return math.MaxInt }

func (s *yahooCandles) Parallel(keys int) int { return max(1, keys) }

func (s *yahooCandles) Prepare(context.Context) error { return nil }

func (s *yahooCandles) BoundaryMs(openMs int64, timeframe string, bars int) int64 {
	switch timeframe {
	case "2m", "90m":
		return openMs + int64(bars)*yahooIntervalMs[timeframe]
	case "60m":
		timeframe = "1h"
	case "1mo":
		timeframe = "1M"
	}
	return candleBoundaryMs(openMs, timeframe, bars)
}

func (s *yahooCandles) Key(symbol, timeframe string) (marketFeedKey, error) {
	ticker, ok := robinhoodYahooCryptoMap[symbol]
	if !ok {
		return marketFeedKey{}, fmt.Errorf("unsupported Robinhood crypto coin '%s': write one bare upper-case coin code from the verified table (%s); a stock or ETF underlying runs only as a Robinhood type \"options\" strategy", symbol, robinhoodSupportedCryptoCoins())
	}
	if !robinhoodTimeframeSupported(timeframe) {
		return marketFeedKey{}, fmt.Errorf("unsupported Robinhood timeframe '%s': Yahoo candles serve only %s", timeframe, robinhoodSupportedTimeframes())
	}
	return marketFeedKey{Host: s.client.base, Namespace: robinhoodAssetClassCrypto, Symbol: ticker, Timeframe: timeframe}, nil
}

func (s *yahooCandles) read(ctx context.Context, series yahooSeries) (*yahooRead, error) {
	r := s.reads[series]
	if r == nil {
		return nil, fmt.Errorf("the %s %s candles are outside the read plan of this cycle", series.ticker, series.interval)
	}
	r.start.Do(func() {
		go func() {
			defer close(r.done)
			release, err := s.hold(ctx)
			if err != nil {
				r.err = err
				return
			}
			defer release()
			if r.ask.Range == yahooRangeMax {
				r.ask.To = s.client.budget.now().Unix()
				r.ask.From = r.ask.To - yahooMaxSpanSeconds
			}
			r.chart, r.err = s.client.chart(ctx, r.ask)
		}()
	})
	select {
	case <-r.done:
		return r, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *yahooCandles) Fetch(ctx context.Context, key marketFeedKey, rows int) ([]candleRow, error) {
	interval := robinhoodTimeframes[key.Timeframe].Yahoo
	read, err := s.read(ctx, yahooSeries{key.Symbol, yahooRequestInterval(interval)})
	if err != nil {
		return nil, err
	}
	out, err := yahooCryptoRows(read.chart, read.ask, interval)
	if err != nil {
		return nil, err
	}
	if hours := yahooResampledHours[key.Timeframe]; hours > 0 {
		var dropped []int64
		out, dropped = resampleYahooHours(out, hours, read.chart.ReceivedAt.UnixMilli())
		first := int64(0)
		if len(out) > rows {
			first = out[len(out)-rows].OpenMs
		}
		dropped = slices.DeleteFunc(dropped, func(open int64) bool { return open < first })
		logKey, text := "yahoo-buckets\x00"+key.String(), ""
		if len(dropped) > 0 {
			text = strconv.Itoa(len(dropped))
		}
		if logChanges.changed(logKey, text) && text != "" {
			fmt.Fprintf(os.Stderr, "[yahoo-candles] WARN: dropped %s incomplete %s buckets for %s (missing Yahoo 1h rows)\n", text, key.Timeframe, key.Symbol)
		}
	}
	return out[max(0, len(out)-rows):], nil
}

func (s *yahooCandles) price(symbol, timeframe string) float64 {
	read := s.reads[s.series(symbol, timeframe)]
	if read == nil {
		return 0
	}
	select {
	case <-read.done:
	default:
		return 0
	}
	if read.err != nil {
		return 0
	}
	return read.chart.quote()
}

func yahooCryptoRows(chart *yahooChart, ask yahooAsk, interval string) ([]candleRow, error) {
	rows, err := yahooSeriesRows(chart, ask, interval, "UTC")
	if err != nil {
		return nil, err
	}
	out := yahooCandleRows(rows)
	if yahooGridInterval(interval) {
		if err := alignYahooRows(out, yahooIntervalMs[interval], ask.Ticker, interval, chart.ReceivedAt.UnixMilli()); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func yahooSeriesRows(chart *yahooChart, ask yahooAsk, interval, dayZone string) ([]yahooRow, error) {
	rows := slices.Clone(chart.Rows)
	end := ask.To
	if end == 0 && !slices.Contains(chart.ValidRanges, ask.Range) {
		end = chart.ReceivedAt.Unix()
	}
	if n := len(rows); end > 0 && n > 0 && rows[n-1].At >= end {
		rows = rows[:n-1]
	}
	if len(rows) == 0 {
		return nil, nil
	}
	if interval == yahooIntervalHalf {
		rows = joinYahooRows(rows, yahooIntervalMs[interval]/1000)
	}
	switch interval {
	case yahooIntervalDay, yahooIntervalWeek, yahooIntervalMonth:
		if chart.Zone != dayZone {
			return nil, fmt.Errorf("Yahoo %s %s rows follow the time zone %q, and only %s is supported", ask.Ticker, interval, chart.Zone, dayZone)
		}
		zone, err := time.LoadLocation(dayZone)
		if err != nil {
			return nil, err
		}
		for i := range rows {
			rows[i].At = midnightIn(civilDate(time.Unix(rows[i].At, 0).In(zone)), zone).Unix()
		}
	default:
		var err error
		if rows, err = dropYahooRowsOutsidePeriods(rows, chart, ask.Ticker, interval); err != nil {
			return nil, err
		}
	}
	rows = mergeYahooLiveRow(rows, ask.Interval)
	rows = slices.CompactFunc(rows, func(a, b yahooRow) bool { return a.At == b.At })
	for len(rows) > 0 && rows[0].Close == 0 {
		rows = rows[1:]
	}
	return rows, nil
}

func midnightIn(day time.Time, zone *time.Location) time.Time {
	return time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, zone)
}

func yahooCandleRows(rows []yahooRow) []candleRow {
	out := make([]candleRow, 0, len(rows))
	for _, row := range rows {
		if candle, empty := row.candle(); !empty {
			out = append(out, candle)
		}
	}
	return out
}

func yahooGridInterval(interval string) bool {
	return interval != yahooIntervalWeek && interval != yahooIntervalMonth
}

func (r yahooRow) candle() (out candleRow, empty bool) {
	ratio := r.Adjust / r.Close
	volume := r.Volume
	if math.IsNaN(volume) {
		volume = 0
	}
	out = candleRow{OpenMs: r.At * 1000, Cells: [candleFields]float64{float64(r.At * 1000), r.Open * ratio, r.High * ratio, r.Low * ratio, r.Adjust, math.Trunc(volume)}}
	empty = true
	for i, v := range out.Cells[1:] {
		empty = empty && (v == 0 || math.IsNaN(v))
		if math.IsNaN(v) || math.IsInf(v, 0) {
			out.Defect = cmp.Or(out.Defect, fmt.Sprintf("has a %s value that is not a finite number", candleFieldNames[i+1]))
			out.Broken = out.Defect
		}
	}
	return out, empty
}

func joinYahooRows(rows []yahooRow, seconds int64) []yahooRow {
	firstNumber := func(a, b float64) float64 {
		if math.IsNaN(a) {
			return b
		}
		return a
	}
	var out []yahooRow
	for _, row := range rows {
		at := row.At - row.At%seconds
		if n := len(out); n == 0 || out[n-1].At != at {
			nan := math.NaN()
			out = append(out, yahooRow{at, nan, nan, nan, nan, nan, 0})
		}
		bin := &out[len(out)-1]
		bin.Open = firstNumber(bin.Open, row.Open)
		bin.High, bin.Low = yahooExtreme(bin.High, row.High, math.Max), yahooExtreme(bin.Low, row.Low, math.Min)
		bin.Close, bin.Adjust = firstNumber(row.Close, bin.Close), firstNumber(row.Adjust, bin.Adjust)
		bin.Volume += firstNumber(row.Volume, 0)
	}
	return out
}

func yahooExtreme(a, b float64, pick func(a, b float64) float64) float64 {
	switch {
	case math.IsNaN(a):
		return b
	case math.IsNaN(b):
		return a
	}
	return pick(a, b)
}

func dropYahooRowsOutsidePeriods(rows []yahooRow, chart *yahooChart, ticker, interval string) ([]yahooRow, error) {
	if len(chart.Periods) == 0 {
		return nil, fmt.Errorf("malformed reply: the Yahoo %s %s chart names no trading period", ticker, interval)
	}
	zone, err := time.LoadLocation(chart.Zone)
	if err != nil {
		return nil, fmt.Errorf("malformed reply: the Yahoo %s %s chart names an unknown time zone %q", ticker, interval, chart.Zone)
	}
	day := func(at int64) string { return time.Unix(at, 0).In(zone).Format(time.DateOnly) }
	periods := make(map[string]yahooSpan, len(chart.Periods))
	for _, span := range chart.Periods {
		if _, repeated := periods[day(span.Start)]; repeated {
			return nil, fmt.Errorf("malformed reply: the Yahoo %s %s chart names two trading periods on %s", ticker, interval, day(span.Start))
		}
		periods[day(span.Start)] = span
	}
	length := yahooIntervalMs[interval] / 1000
	return slices.DeleteFunc(rows, func(row yahooRow) bool {
		span, ok := periods[day(row.At)]
		return ok && (row.At >= span.End || row.At+length <= span.Start)
	}), nil
}

func mergeYahooLiveRow(rows []yahooRow, interval string) []yahooRow {
	n := len(rows)
	if n < 2 {
		return rows
	}
	live, last := rows[n-1], &rows[n-2]
	switch {
	case interval == yahooIntervalDay:
		if live.At == last.At {
			return append(rows[:n-2], live)
		}
		return rows
	case live.At == last.At:
		return rows
	case interval == yahooIntervalMonth:
		a, b := time.Unix(last.At, 0).UTC(), time.Unix(live.At, 0).UTC()
		if a.Year() != b.Year() || a.Month() != b.Month() {
			return rows
		}
	case live.At-last.At >= yahooIntervalMs[interval]/1000:
		return rows
	}
	if math.IsNaN(last.Open) {
		last.Open = live.Open
	}
	last.High, last.Low = yahooExtreme(last.High, live.High, math.Max), yahooExtreme(last.Low, live.Low, math.Min)
	last.Close, last.Adjust = live.Close, live.Adjust
	last.Volume += live.Volume
	return rows[:n-1]
}

func alignYahooRows(rows []candleRow, step int64, ticker, interval string, nowMs int64) error {
	n := len(rows)
	if n == 0 {
		return nil
	}
	if last := &rows[n-1]; last.OpenMs%step != 0 {
		open := last.OpenMs - last.OpenMs%step
		if n > 1 && open <= rows[n-2].OpenMs || open > nowMs || nowMs >= open+step {
			return fmt.Errorf("Yahoo %s %s final row opens at %d, off the %s grid and not inside the current interval", ticker, interval, last.OpenMs, interval)
		}
		last.OpenMs, last.Cells[0] = open, float64(open)
	}
	for i, row := range rows {
		if row.OpenMs%step != 0 {
			return fmt.Errorf("Yahoo %s %s row %d opens at %d, off the %s grid", ticker, interval, i, row.OpenMs, interval)
		}
		if i > 0 && row.OpenMs <= rows[i-1].OpenMs {
			return fmt.Errorf("Yahoo %s %s row %d opens at %d, not after row %d (%d)", ticker, interval, i, row.OpenMs, i-1, rows[i-1].OpenMs)
		}
	}
	return nil
}

func resampleYahooHours(rows []candleRow, hours, nowMs int64) (out []candleRow, dropped []int64) {
	span := hours * yahooHourMs
	for from := 0; from < len(rows); {
		open := rows[from].OpenMs - rows[from].OpenMs%span
		to := from
		for to < len(rows) && rows[to].OpenMs < open+span {
			to++
		}
		members, first := rows[from:to], from == 0
		from = to
		good := slices.DeleteFunc(slices.Clone(members), func(row candleRow) bool { return row.Defect != "" })
		whole := len(good) > 0 && open <= nowMs && good[len(good)-1].OpenMs <= nowMs && (open+span > nowMs || int64(len(good)) == hours)
		for i, row := range good {
			whole = whole && row.OpenMs == open+int64(i)*yahooHourMs
		}
		if !whole {
			if !first {
				dropped = append(dropped, open)
			}
			continue
		}
		bucket := good[0]
		bucket.OpenMs, bucket.Cells[0] = open, float64(open)
		for _, row := range good[1:] {
			bucket.Cells[2], bucket.Cells[3] = max(bucket.Cells[2], row.Cells[2]), min(bucket.Cells[3], row.Cells[3])
			bucket.Cells[4] = row.Cells[4]
			bucket.Cells[5] += row.Cells[5]
		}
		out = append(out, bucket)
	}
	return out, dropped
}

func yahooCandleReport(candles *candleCycle, source *yahooCandles, took time.Duration) string {
	failed, reasons := 0, ""
	for _, e := range candles.entries {
		if e.err != nil {
			failed++
			reasons += fmt.Sprintf("[yahoo-candles] WARN: %s %s: %v\n", e.symbol, e.key.Timeframe, e.err)
		}
	}
	line := fmt.Sprintf("[yahoo-candles] series=%d keys=%d failed=%d seconds=%.1f", len(source.reads), len(candles.entries), failed, took.Seconds())
	if until := source.client.budget.view().PausedUntil; until != "" {
		line += " paused_until=" + until
	}
	return strings.Join([]string{line, reasons}, "\n")
}
