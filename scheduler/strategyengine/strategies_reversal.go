package strategyengine

import (
	"fmt"
	"math"
)

func init() {
	for name, run := range map[string]func(*Frame, Params) *Result{
		"mean_reversion_pro":           meanReversionPro,
		"rsi_bb_combo":                 rsiBBCombo,
		"atr_band_revert":              atrBandRevert,
		"connors_rsi_reversion":        connorsRSI,
		"relative_vigor_index":         relativeVigor,
		"awesome_oscillator":           awesomeOscillator,
		"chande_momentum":              chandeMomentum,
		"williams_r_reversal":          williamsR,
		"money_flow_index_reversal":    moneyFlowIndex,
		"ultimate_oscillator":          ultimateOscillator,
		"fisher_reversal":              fisherReversal,
		"regression_channel_reversion": regressionChannel,
	} {
		registerOpen(name, openStrategy{run: run})
	}
}

func (p Params) confirmWindow() int {
	window := p.integer("confirm_window")
	if window < 0 {
		p.refuse("confirm_window", "0 or greater")
	}
	return window
}

func meanReversionPro(f *Frame, p Params) *Result {
	r, n := newResult(f.Len()), f.Len()
	lookback, adxPeriod, rsiPeriod, window := p.integer("lookback"), p.integer("adx_period"), p.span("rsi_period"), p.integer("confirm_window")
	if float64(n) < max(float64(lookback), float64(adxPeriod*2), rsiPeriod)+float64(window+2) {
		r.set("z_score", newSeries(n, nan))
		r.set("adx", make([]float64, n))
		r.set("rsi", newSeries(n, nan))
		return r
	}
	window = p.confirmWindow()
	_, _, z := zScore(f.Close, lookback)
	adx, rsi := computeADX(f, adxPeriod).adx, wilderRSI(f.Close, rsiPeriod)
	r.set("z_score", z)
	r.set("adx", adx)
	r.set("rsi", rsi)
	entry, ceiling, oversold, overbought := p.num("entry_std"), p.num("adx_max"), p.num("rsi_oversold"), p.num("rsi_overbought")
	touch, turn := p.num("touch_entry") != 0, p.num("turn_entry") != 0
	wasOversold := recentlyTrue(n, window, func(i int) bool { return rsi[i] < oversold })
	wasOverbought := recentlyTrue(n, window, func(i int) bool { return rsi[i] > overbought })
	return r.signals(
		func(i int) bool {
			if !(adx[i] < ceiling) {
				return false
			}
			evidence := rsi[i] < oversold || wasOversold[i]
			return wasOversold[i] && risesAbove(z, -entry, i) ||
				touch && evidence && z[i] <= -entry && at(z, i-1) > -entry ||
				turn && evidence && z[i] <= -entry && z[i] > at(z, i-1)
		},
		func(i int) bool {
			if !(adx[i] < ceiling) {
				return false
			}
			evidence := rsi[i] > overbought || wasOverbought[i]
			return wasOverbought[i] && fallsBelow(z, entry, i) ||
				touch && evidence && z[i] >= entry && at(z, i-1) < entry ||
				turn && evidence && z[i] >= entry && z[i] < at(z, i-1)
		})
}

func rsiBBCombo(f *Frame, p Params) *Result {
	r, n := newResult(f.Len()), f.Len()
	period, rsiPeriod, window := p.integer("bb_period"), p.span("rsi_period"), p.integer("confirm_window")
	if float64(n) < max(float64(period), rsiPeriod)+float64(window+2) {
		for _, name := range []string{"bb_middle", "bb_upper", "bb_lower", "rsi"} {
			r.set(name, newSeries(n, nan))
		}
		return r
	}
	window = p.confirmWindow()
	mid := sma(f.Close, period)
	upper, lower := band(mid, rollStd(f.Close, period, period), p.num("bb_std"))
	rsi := wilderRSI(f.Close, rsiPeriod)
	r.set("bb_middle", mid)
	r.set("bb_upper", upper)
	r.set("bb_lower", lower)
	r.set("rsi", rsi)
	oversold, overbought := p.num("rsi_oversold"), p.num("rsi_overbought")
	wasOversold := recentlyTrue(n, window, func(i int) bool { return rsi[i] < oversold })
	wasOverbought := recentlyTrue(n, window, func(i int) bool { return rsi[i] > overbought })
	return r.signals(
		func(i int) bool { return wasOversold[i] && crossesAbove(f.Close, lower, i) },
		func(i int) bool { return wasOverbought[i] && crossesBelow(f.Close, upper, i) })
}

func atrBandRevert(f *Frame, p Params) *Result {
	r := newResult(f.Len())
	mid, atr := sma(f.Close, p.integer("period")), atrSeries(f, p.integer("atr_period"), atrOptions{})
	upper, lower := band(mid, atr, p.num("k_entry"))
	r.set("atr", atr)
	r.set("band_mid", mid)
	r.set("band_lower", lower)
	r.set("band_upper", upper)
	allowShort := p.flag("allow_short")
	return r.signals(
		func(i int) bool { return f.Close[i] <= lower[i] },
		func(i int) bool { return allowShort && f.Close[i] >= upper[i] })
}

func outOfOrder(f *Frame, i int) bool { return i > 0 && f.TimeMS[i] <= f.TimeMS[i-1] }

const (
	connorsSpan      = 50
	connorsStreakCap = 20
)

// connorsBoundedRSI reads a fixed span of changes, so an old bar cannot move it.
func connorsBoundedRSI(change []float64, clean badCounts, period int) []float64 {
	alpha := 1 / float64(period)
	decay := 1 - alpha
	weights := make([]float64, connorsSpan)
	recursive := connorsSpan - period
	for k := range weights {
		if k < recursive {
			weights[k] = alpha * math.Pow(decay, float64(k))
		} else {
			weights[k] = math.Pow(decay, float64(recursive)) / float64(period)
		}
	}
	out := newSeries(len(change), nan)
	for i := range out {
		if !clean.clear(i, connorsSpan) {
			continue
		}
		gain, loss := 0.0, 0.0
		for k, w := range weights {
			v := change[i-k]
			gain += float64(w * math.Max(v, 0))
			loss += float64(w * math.Max(-v, 0))
		}
		if total := gain + loss; total > 0 {
			out[i] = 100 * gain / total
		} else {
			out[i] = 50
		}
	}
	return out
}

func connorsRSI(f *Frame, p Params) *Result {
	r, n := newResult(f.Len()), f.Len()
	pricePeriod, streakPeriod, rankWindow := p.integer("price_period"), p.integer("streak_period"), p.integer("rank_window")
	oversold, overbought := p.num("oversold"), p.num("overbought")
	rows := reasonSeries(n, func(i int) string {
		switch {
		case f.Close[i] <= 0:
			return "nonpositive_close"
		case outOfOrder(f, i):
			return "timestamp_order"
		}
		return ""
	})
	changeBad := func(i int) bool { return i == 0 || rows[i] != "" || rows[i-1] != "" }
	changes := countBad(n, changeBad)
	delta, returns := make([]float64, n), make([]float64, n)
	for i := range delta {
		if !changeBad(i) {
			delta[i], returns[i] = f.Close[i]-f.Close[i-1], f.Close[i]/f.Close[i-1]-1
		}
	}
	streak := newSeries(n, nan)
	up, down := 0, 0
	for i, d := range delta {
		up, down = cappedRun(d > 0, up, connorsStreakCap), cappedRun(d < 0, down, connorsStreakCap)
		if changes.clear(i, connorsStreakCap) {
			streak[i] = float64(up - down)
		}
	}
	streakChange := make([]float64, n)
	streakBad := func(i int) bool { return i == 0 || isNaN(streak[i]) || isNaN(streak[i-1]) }
	for i := range streakChange {
		if !streakBad(i) {
			streakChange[i] = streak[i] - streak[i-1]
		}
	}
	priceRSI, streakRSI := connorsBoundedRSI(delta, changes, pricePeriod), connorsBoundedRSI(streakChange, countBad(n, streakBad), streakPeriod)
	rank, value := newSeries(n, nan), newSeries(n, nan)
	valid, reasons := make([]bool, n), make([]string, n)
	need := max(connorsSpan+connorsStreakCap+1, rankWindow+2) + 1
	for i := range reasons {
		if changes.clear(i, rankWindow+1) {
			below, equal := 0, 0
			for _, v := range returns[i-rankWindow : i] {
				if v < returns[i] {
					below++
				} else if v == returns[i] {
					equal++
				}
			}
			rank[i] = 100 * (float64(below) + 0.5*float64(equal)) / float64(rankWindow)
		}
		value[i] = (priceRSI[i] + streakRSI[i] + rank[i]) / 3
		prev := at(value, i-1)
		if valid[i] = !isNaN(value[i]) && !isNaN(prev); !valid[i] {
			if reasons[i] = firstReason(rows, i, need); reasons[i] == "" {
				reasons[i] = "insufficient_history"
			}
			continue
		}
		switch {
		case prev > overbought && value[i] <= overbought:
			r.Signal[i], reasons[i] = -1, "entry_short"
		case prev < oversold && value[i] >= oversold:
			r.Signal[i], reasons[i] = 1, "entry_long"
		case value[i] > overbought:
			reasons[i] = "above_overbought"
		case value[i] < oversold:
			reasons[i] = "below_oversold"
		default:
			reasons[i] = "no_cross"
		}
	}
	r.set("crsi_price_rsi", priceRSI)
	r.set("crsi_streak", streak)
	r.set("crsi_streak_rsi", streakRSI)
	r.set("crsi_rank", rank)
	r.set("crsi", value)
	r.set("crsi_prev", shift(value, 1))
	r.constant("crsi_oversold", oversold)
	r.constant("crsi_overbought", overbought)
	r.set("crsi_eval_ts_ms", f.rawTimes())
	return r.finish("crsi_", valid, reasons, map[string]float64{"entry_long": 1, "entry_short": -1, "no_cross": 0, "below_oversold": 2, "above_overbought": 3,
		"insufficient_history": 10, "nonpositive_close": 12, "timestamp_order": 14})
}

// paceChanges counts the rows where the time step differs from the step before.
func paceChanges(f *Frame) badCounts {
	return countBad(f.Len(), func(i int) bool { return i > 1 && f.TimeMS[i]-f.TimeMS[i-1] != f.TimeMS[i-1]-f.TimeMS[i-2] })
}

func weighted4(s []float64) []float64 {
	out := newSeries(len(s), nan)
	for i := 3; i < len(s); i++ {
		out[i] = (s[i] + float64(2*s[i-1]) + float64(2*s[i-2]) + s[i-3]) / 6
	}
	return out
}

func relativeVigor(f *Frame, p Params) *Result {
	r, n := newResult(f.Len()), f.Len()
	period, zeroFilter := p.integer("period"), p.boolean("zero_line_filter")
	rows := reasonSeries(n, func(i int) string {
		switch {
		case badOHLC(f, i):
			return "inconsistent_ohlc"
		case outOfOrder(f, i):
			return "timestamp_order"
		}
		return ""
	})
	clean, pace := countReasons(rows), paceChanges(f)
	uniform := func(i, bars int) bool { return i >= bars-1 && pace.clear(i, bars-2) }
	indexBars := period + 3
	signalBars, need := indexBars+3, indexBars+4
	num, den := make([]float64, n), make([]float64, n)
	for i := range num {
		if rows[i] == "" {
			num[i], den[i] = f.Close[i]-f.Open[i], f.High[i]-f.Low[i]
		}
	}
	num, den = fillNaN(weighted4(num), 0), fillNaN(weighted4(den), 0)
	c := r.empty("rvi", "", "_signal", "_diff", "_prev_diff", "_num_mean", "_den_mean")
	index, line, gap, prevGap, numMean, denMean := c[0], c[1], c[2], c[3], c[4], c[5]
	zeroRange, filled := make([]bool, n), make([]float64, n)
	valid, reasons := make([]bool, n), make([]string, n)
	for i := range reasons {
		if clean.clear(i, indexBars) && uniform(i, indexBars) {
			denMean[i] = pairwiseSum(window(den, i, period)) / float64(period)
			if zeroRange[i] = !(denMean[i] > 0); !zeroRange[i] {
				numMean[i] = pairwiseSum(window(num, i, period)) / float64(period)
				index[i] = numMean[i] / denMean[i]
				filled[i] = index[i]
			}
		}
		if i >= 3 && finite(index[i-3:i+1]...) && uniform(i, signalBars) {
			line[i] = (filled[i] + float64(2*filled[i-1]) + float64(2*filled[i-2]) + filled[i-3]) / 6
			gap[i] = index[i] - line[i]
		}
		if valid[i] = !isNaN(gap[i]) && !isNaN(at(gap, i-1)); !valid[i] {
			reasons[i] = firstReason(rows, i, need)
			switch {
			case reasons[i] != "":
			case i+1 >= need && !uniform(i, need), i+1 < need && i >= 1 && !pace.clear(i, i-1):
				reasons[i] = "cadence_gap"
			case i+1 >= need && anyTrue(zeroRange, i-4, i):
				reasons[i] = "zero_range_window"
			default:
				reasons[i] = "insufficient_history"
			}
			continue
		}
		prevGap[i] = gap[i-1]
		up, down := prevGap[i] <= 0 && gap[i] > 0, prevGap[i] >= 0 && gap[i] < 0
		switch {
		case up && (!zeroFilter || index[i] > 0):
			r.Signal[i], reasons[i] = 1, "entry_long"
		case down && (!zeroFilter || index[i] < 0):
			r.Signal[i], reasons[i] = -1, "entry_short"
		case up || down:
			reasons[i] = "zero_line_filter"
		default:
			reasons[i] = "no_cross"
		}
	}
	r.constant("rvi_zero_line_filter", flag01(zeroFilter))
	r.set("rvi_eval_ts_ms", f.rawTimes())
	return r.finish("rvi_", valid, reasons, map[string]float64{"entry_long": 1, "entry_short": -1, "no_cross": 0, "zero_line_filter": 2,
		"insufficient_history": 10, "inconsistent_ohlc": 13, "timestamp_order": 14, "cadence_gap": 15, "zero_range_window": 16})
}

func anyTrue(flags []bool, lo, hi int) bool {
	for i := max(lo, 0); i <= hi; i++ {
		if flags[i] {
			return true
		}
	}
	return false
}

const awesomeLookback = 8

func awesomeOscillator(f *Frame, p Params) *Result {
	r, n := newResult(f.Len()), f.Len()
	fast, slow := p.integer("fast_period"), p.integer("slow_period")
	rows := reasonSeries(n, func(i int) string {
		switch {
		case f.High[i] < f.Low[i]:
			return "inconsistent_hl"
		case outOfOrder(f, i):
			return "timestamp_order"
		}
		return ""
	})
	clean := countReasons(rows)
	mid := make([]float64, n)
	for i := range mid {
		if rows[i] == "" {
			mid[i] = (f.High[i] + f.Low[i]) / 2
		}
	}
	c := r.empty("ao", "", "_fast_mean", "_slow_mean", "_prev_nonzero", "_prev_lag")
	ao, fastMean, slowMean, prevValue, prevLag := c[0], c[1], c[2], c[3], c[4]
	valid, reasons := make([]bool, n), make([]string, n)
	need := slow + awesomeLookback
	for i := range reasons {
		if clean.clear(i, slow) {
			fastMean[i] = orderedSum(window(mid, i, fast)) / float64(fast)
			slowMean[i] = orderedSum(window(mid, i, slow)) / float64(slow)
			ao[i] = fastMean[i] - slowMean[i]
		}
		if valid[i] = clean.clear(i, need); !valid[i] {
			if reasons[i] = firstReason(rows, i, need); reasons[i] == "" {
				reasons[i] = "insufficient_history"
			}
			continue
		}
		prev := 0.0
		for lag := 1; lag <= awesomeLookback; lag++ {
			if v := ao[i-lag]; v > 0 || v < 0 {
				prev, prevValue[i], prevLag[i] = v, v, float64(lag)
				break
			}
		}
		switch {
		case ao[i] > 0 && prev < 0:
			r.Signal[i], reasons[i] = 1, "entry_long"
		case ao[i] < 0 && prev > 0:
			r.Signal[i], reasons[i] = -1, "entry_short"
		case !(ao[i] > 0) && !(ao[i] < 0):
			reasons[i] = "zero_oscillator"
		case prev == 0:
			reasons[i] = "zero_run_exceeded"
		default:
			reasons[i] = "no_cross"
		}
	}
	r.set("ao_eval_ts_ms", f.rawTimes())
	return r.finish("ao_", valid, reasons, map[string]float64{"entry_long": 1, "entry_short": -1, "no_cross": 0, "zero_oscillator": 2, "zero_run_exceeded": 3,
		"insufficient_history": 10, "inconsistent_hl": 13, "timestamp_order": 14})
}

func chandeMomentum(f *Frame, p Params) *Result {
	r, n := newResult(f.Len()), f.Len()
	period, threshold, interval := p.integer("period"), p.num("threshold"), int64(p.integer("expected_interval_ms"))
	rows := reasonSeries(n, func(i int) string {
		if f.Close[i] <= 0 {
			return "nonpositive_close"
		}
		return ""
	})
	steps := reasonSeries(n, func(i int) string {
		switch {
		case i == 0 || f.TimeMS[i]-f.TimeMS[i-1] == interval:
			return ""
		case f.TimeMS[i] == f.TimeMS[i-1]:
			return "duplicate_timestamp"
		}
		return "cadence_gap"
	})
	rowClean, stepClean := countReasons(rows), countReasons(steps)
	c := r.empty("cmo", "_gain_sum", "_loss_sum", "")
	gains, losses, cmo := c[0], c[1], c[2]
	broken := make([]bool, n)
	valid, reasons := make([]bool, n), make([]string, n)
	for i := range reasons {
		if rowClean.clear(i, period+1) && stepClean.clear(i, period) {
			gain, loss := 0.0, 0.0
			for k := i - period + 1; k <= i; k++ {
				d := f.Close[k] - f.Close[k-1]
				gain += math.Max(d, 0)
				loss += math.Max(-d, 0)
			}
			gains[i], losses[i] = gain, loss
			value := 0.0
			if total := gain + loss; total != 0 {
				value = 100 * (gain - loss) / total
			}
			if broken[i] = !finite(value); !broken[i] {
				cmo[i] = value
			}
		}
		prev := at(cmo, i-1)
		if valid[i] = !isNaN(cmo[i]) && !isNaN(prev); !valid[i] {
			reasons[i] = newestReason(reasonWindow{rows, i - period - 1, i}, reasonWindow{steps, i - period, i})
			if reasons[i] == "" {
				reasons[i] = "insufficient_history"
				if i >= 1 && (broken[i] || broken[i-1]) {
					reasons[i] = "nonfinite_oscillator"
				}
			}
			continue
		}
		switch {
		case cmo[i] > threshold && prev <= threshold:
			r.Signal[i], reasons[i] = 1, "entry_long"
		case cmo[i] < -threshold && prev >= -threshold:
			r.Signal[i], reasons[i] = -1, "entry_short"
		case cmo[i] == threshold || cmo[i] == -threshold:
			reasons[i] = "threshold_boundary"
		case gains[i]+losses[i] == 0:
			reasons[i] = "flat_price"
		default:
			reasons[i] = "no_cross"
		}
	}
	r.set("cmo_close", f.Close)
	r.set("cmo_eval_ts_ms", f.rawTimes())
	r.set("cmo_prev", shift(cmo, 1))
	return r.finish("cmo_", valid, reasons, map[string]float64{"entry_long": 1, "entry_short": -1, "no_cross": 0, "threshold_boundary": 2, "flat_price": 3,
		"insufficient_history": 10, "nonpositive_close": 12, "duplicate_timestamp": 14, "cadence_gap": 16, "nonfinite_oscillator": 17})
}

func pricedHLCReasons(f *Frame, negativeVolume string) []string {
	return reasonSeries(f.Len(), func(i int) string {
		switch {
		case f.High[i] <= 0 || f.Low[i] <= 0 || f.Close[i] <= 0:
			return "nonpositive_price"
		case badHLC(f, i):
			return "inconsistent_hlc"
		case negativeVolume != "" && f.Volume[i] < 0:
			return negativeVolume
		case outOfOrder(f, i):
			return "timestamp_order"
		}
		return ""
	})
}

func williamsR(f *Frame, p Params) *Result {
	r, n := newResult(f.Len()), f.Len()
	lookback, oversold, overbought := p.integer("lookback"), p.num("oversold"), p.num("overbought")
	rows := pricedHLCReasons(f, "")
	clean := countReasons(rows)
	c := r.empty("wr", "_highest_high", "_lowest_low", "", "_prev")
	high, low, value, prev := c[0], c[1], c[2], c[3]
	valid, reasons := make([]bool, n), make([]string, n)
	for i := range reasons {
		if clean.clear(i, lookback) {
			high[i], low[i] = highest(window(f.High, i, lookback)), lowest(window(f.Low, i, lookback))
			if span := high[i] - low[i]; span > 0 {
				value[i] = -100 * (high[i] - f.Close[i]) / span
			}
		}
		if valid[i] = !isNaN(value[i]) && !isNaN(at(value, i-1)); !valid[i] {
			if reasons[i] = firstReason(rows, i, lookback+1); reasons[i] == "" {
				reasons[i] = "zero_range_window"
				if i < lookback {
					reasons[i] = "insufficient_history"
				}
			}
			continue
		}
		prev[i] = value[i-1]
		switch {
		case prev[i] >= overbought && value[i] < overbought:
			r.Signal[i], reasons[i] = -1, "entry_short"
		case prev[i] <= oversold && value[i] > oversold:
			r.Signal[i], reasons[i] = 1, "entry_long"
		default:
			reasons[i] = "no_cross"
		}
	}
	r.constant("wr_lookback", float64(lookback))
	r.constant("wr_oversold", oversold)
	r.constant("wr_overbought", overbought)
	r.set("wr_eval_ts_ms", f.rawTimes())
	return r.finish("wr_", valid, reasons, map[string]float64{"entry_long": 1, "entry_short": -1, "no_cross": 0, "insufficient_history": 10,
		"nonpositive_price": 12, "inconsistent_hlc": 13, "timestamp_order": 14, "zero_range_window": 16})
}

func moneyFlowIndex(f *Frame, p Params) *Result {
	r, n := newResult(f.Len()), f.Len()
	lookback, oversold, overbought := p.integer("lookback"), p.num("oversold"), p.num("overbought")
	rows := pricedHLCReasons(f, "negative_volume")
	pairs := countBad(n, func(i int) bool { return i == 0 || rows[i] != "" || rows[i-1] != "" })
	for name, s := range map[string][]float64{"high": f.High, "low": f.Low, "close": f.Close, "volume": f.Volume} {
		r.set("mfi_"+name, maskNaN(s, rows))
	}
	c := r.empty("mfi_", "typical", "raw_flow", "positive_flow", "negative_flow", "positive_total", "negative_total", "value")
	typical, flow, positive, negative, up, down, value := c[0], c[1], c[2], c[3], c[4], c[5], c[6]
	overflows := make(badCounts, n+1)
	overflow, zero, ready := make([]bool, n), make([]bool, n), make([]bool, n)
	valid, reasons := make([]bool, n), make([]string, n)
	for i := range reasons {
		overflows[i+1] = overflows[i]
		if rows[i] == "" {
			typical[i] = f.High[i]/3 + f.Low[i]/3 + f.Close[i]/3
			if v := typical[i] * f.Volume[i]; finite(v) {
				flow[i] = v
			} else {
				overflows[i+1]++
			}
		}
		if pairs.clear(i, 1) {
			positive[i], negative[i] = 0, 0
			raw := typical[i] * f.Volume[i]
			if typical[i] > typical[i-1] {
				positive[i] = raw
			} else if typical[i] < typical[i-1] {
				negative[i] = raw
			}
		}
		if pairs.clear(i, lookback) {
			a, b := math.Inf(1), 0.0
			if overflows.clear(i, lookback) {
				a, b = exactSum(window(positive, i, lookback)), exactSum(window(negative, i, lookback))
			}
			switch {
			case !finite(a, b):
				overflow[i] = true
			case a == 0 && b == 0:
				up[i], down[i], value[i], zero[i] = a, b, 50, true
			default:
				up[i], down[i], value[i], ready[i] = a, b, 0, true
				if a > 0 {
					value[i] = 100 / (1 + b/a)
				}
			}
		}
		if valid[i] = ready[i] && after(ready, i); !valid[i] {
			windowOK := pairs.clear(i, lookback)
			if reasons[i] = firstReason(rows, i, lookback+2); reasons[i] == "" {
				switch {
				case overflow[i] || windowOK && after(overflow, i):
					reasons[i] = "arithmetic_overflow"
				case zero[i] || windowOK && after(zero, i):
					reasons[i] = "zero_total_flow"
				default:
					reasons[i] = "insufficient_history"
				}
			}
			continue
		}
		prev := value[i-1]
		switch {
		case prev >= overbought && value[i] < overbought:
			r.Signal[i], reasons[i] = -1, "entry_short"
		case prev <= oversold && value[i] > oversold:
			r.Signal[i], reasons[i] = 1, "entry_long"
		default:
			reasons[i] = "no_cross"
		}
	}
	r.set("mfi_prev_positive_total", shift(up, 1))
	r.set("mfi_prev_negative_total", shift(down, 1))
	r.set("mfi_prev_value", shift(value, 1))
	r.set("mfi_eval_ts_ms", f.rawTimes())
	r.constant("mfi_lookback", float64(lookback))
	r.constant("mfi_oversold", oversold)
	r.constant("mfi_overbought", overbought)
	return r.finish("mfi_", valid, reasons, map[string]float64{"entry_long": 1, "entry_short": -1, "no_cross": 0, "insufficient_history": 10,
		"nonpositive_price": 12, "inconsistent_hlc": 13, "timestamp_order": 14, "negative_volume": 15, "zero_total_flow": 17, "arithmetic_overflow": 18})
}

func ultimateOscillator(f *Frame, p Params) *Result {
	r, n := newResult(f.Len()), f.Len()
	windows := [3]int{p.integer("short_window"), p.integer("mid_window"), p.integer("long_window")}
	bullish, bearish, lookback := p.num("bullish_threshold"), p.num("bearish_threshold"), p.integer("breakout_lookback")
	need := max(windows[2]+1, lookback+2)
	rows := reasonSeries(n, func(i int) string {
		switch {
		case f.High[i] <= 0 || f.Low[i] <= 0 || f.Close[i] <= 0:
			return "nonpositive_input"
		case f.Low[i] > f.Close[i] || f.Close[i] > f.High[i]:
			return "inconsistent_candle"
		}
		return ""
	})
	clean, pace := countReasons(rows), paceChanges(f)
	order := countBad(n, func(i int) bool { return outOfOrder(f, i) })
	masked := &Frame{High: maskNaN(f.High, rows), Low: maskNaN(f.Low, rows), Close: maskNaN(f.Close, rows)}
	channel := donchianBreakout(masked, Params{"entry_period": float64(lookback), "exit_period": float64(lookback)})
	c := r.empty("uo", "", "_buying_pressure", "_true_range", "_bp_sum_short", "_tr_sum_short", "_avg_short", "_bp_sum_mid", "_tr_sum_mid", "_avg_mid",
		"_bp_sum_long", "_tr_sum_long", "_avg_long")
	uo, pressure, width := c[0], c[1], c[2]
	bands := r.empty("donchian_", "upper", "lower")
	event := make([]float64, n)
	valid, reasons := make([]bool, n), make([]string, n)
	for i := range reasons {
		if i > 0 && rows[i] == "" && rows[i-1] == "" {
			floor := math.Min(f.Low[i], f.Close[i-1])
			pressure[i], width[i] = f.Close[i]-floor, math.Max(f.High[i], f.Close[i-1])-floor
		}
		zero := false
		if clean.clear(i, need) && order.clear(i, need-1) && pace.clear(i, need-2) {
			event[i], bands[0][i], bands[1][i] = channel.Signal[i], channel.Columns[0].Values[i], channel.Columns[1].Values[i]
			var average [3]float64
			good := true
			for k, w := range windows {
				a, b := orderedSum(window(pressure, i, w)), orderedSum(window(width, i, w))
				c[3+3*k][i], c[4+3*k][i], average[k] = a, b, a/b
				zero = zero || finite(a, b) && b == 0
				good = good && finite(a, b, average[k])
			}
			value := 100 * (4*average[0] + 2*average[1] + average[2]) / 7
			if valid[i] = good && !zero && finite(value); valid[i] {
				uo[i] = value
				for k, v := range average {
					c[5+3*k][i] = v
				}
			}
		}
		if !valid[i] {
			_, row := lastReason(rows, i-need+1, i)
			switch {
			case row != "":
				reasons[i] = row
			case i+1 < need:
				reasons[i] = "insufficient_history"
			case !order.clear(i, need-1):
				reasons[i] = "timestamp_order"
			case !pace.clear(i, need-2):
				reasons[i] = "cadence_gap"
			case zero:
				reasons[i] = "zero_range"
			default:
				reasons[i] = "nonfinite_computed"
			}
			continue
		}
		switch {
		case event[i] == 1 && uo[i] > bullish:
			r.Signal[i], reasons[i] = 1, "entry_long"
		case event[i] == -1 && uo[i] < bearish:
			r.Signal[i], reasons[i] = -1, "entry_short"
		case event[i] == 1:
			reasons[i] = "unconfirmed_long"
		case event[i] == -1:
			reasons[i] = "unconfirmed_short"
		default:
			reasons[i] = "no_breakout"
		}
	}
	r.constant("uo_bullish_threshold", bullish)
	r.constant("uo_bearish_threshold", bearish)
	r.set("uo_raw_event", event)
	r.set("uo_eval_ts_ms", f.rawTimes())
	return r.finish("uo_", valid, reasons, map[string]float64{"entry_long": 1, "entry_short": -1, "no_breakout": 0, "unconfirmed_long": 2, "unconfirmed_short": 3,
		"insufficient_history": 10, "nonpositive_input": 12, "inconsistent_candle": 13, "timestamp_order": 14, "cadence_gap": 15, "zero_range": 16, "nonfinite_computed": 19})
}

const (
	fisherHorizon = 64
	fisherClamp   = 1 - 0.000001
)

func fisherReversal(f *Frame, p Params) *Result {
	r, n := newResult(f.Len()), f.Len()
	lookback, extreme := p.integer("lookback"), p.num("extreme")
	rows := candleReasons(f, "negative_volume")
	for i := range rows {
		if !finite(f.High[i] + f.Low[i]) {
			rows[i] = "nonfinite_input"
		}
	}
	clean, pace := countReasons(rows), paceChanges(f)
	order := countBad(n, func(i int) bool { return outOfOrder(f, i) })
	cols := map[string][]float64{}
	for _, name := range []string{"value", "trigger", "prev_trigger", "normalized", "smoothed", "midpoint", "range_low", "range_high",
		"value_valid", "trigger_valid", "prev_trigger_valid", "normalized_valid"} {
		cols[name] = make([]float64, n)
		r.set("fisher_"+name, cols[name])
	}
	r.set("fisher_eval_ts_ms", f.rawTimes())
	mid, normalized, value := cols["midpoint"], cols["normalized"], cols["value"]
	unusable := make(badCounts, n+1)
	ready := make([]bool, n)
	valid, reasons := make([]bool, n), make([]string, n)
	span, need := lookback+fisherHorizon-1, lookback+fisherHorizon+1
	for i := range reasons {
		if rows[i] == "" {
			mid[i] = (f.High[i] + f.Low[i]) / 2
		}
		unusable[i+1] = unusable[i] + 1
		if clean.clear(i, lookback) {
			w := window(mid, i, lookback)
			low, high := lowest(w), highest(w)
			cols["range_low"][i], cols["range_high"][i] = low, high
			if width := high - low; width > 0 {
				normalized[i] = 2*(mid[i]-low)/width - 1
				cols["normalized_valid"][i] = 1
				unusable[i+1]--
			}
		}
		if ready[i] = clean.clear(i, span) && order.clear(i, span-1) && pace.clear(i, span-2) && unusable.clear(i, fisherHorizon); ready[i] {
			x, fisher := 0.0, 0.0
			for _, v := range window(normalized, i, fisherHorizon) {
				x = math.Min(math.Max(float64(0.33*v)+float64(0.67*x), -fisherClamp), fisherClamp)
				fisher = float64(0.5*math.Log((1+x)/(1-x))) + float64(0.5*fisher)
			}
			value[i], cols["smoothed"][i], cols["value_valid"][i] = fisher, x, 1
		}
		if after(ready, i) {
			cols["trigger"][i], cols["trigger_valid"][i] = value[i-1], 1
		}
		if i > 1 && ready[i-2] {
			cols["prev_trigger"][i], cols["prev_trigger_valid"][i] = value[i-2], 1
		}
		if valid[i] = ready[i] && i > 1 && ready[i-1] && ready[i-2]; !valid[i] {
			lo := max(0, i-need+1)
			_, reasons[i] = lastReason(rows, lo, i)
			switch {
			case reasons[i] != "":
			case order[i+1] != order[lo+1]:
				reasons[i] = "timestamp_order"
			case i > lo && pace[i+1] != pace[lo+2]:
				reasons[i] = "irregular_cadence"
			case i < need-1:
				reasons[i] = "insufficient_history"
			default:
				reasons[i] = "flat_range"
			}
			continue
		}
		trigger, prev := value[i-1], value[i-2]
		switch {
		case value[i] > trigger && trigger <= prev && trigger < -extreme:
			r.Signal[i], reasons[i] = 1, "entry_long"
		case value[i] < trigger && trigger >= prev && trigger > extreme:
			r.Signal[i], reasons[i] = -1, "entry_short"
		default:
			reasons[i] = "no_cross"
		}
	}
	r.constant("fisher_lookback", float64(lookback))
	r.constant("fisher_extreme", extreme)
	r.constant("fisher_horizon", fisherHorizon)
	r.constant("fisher_required_history", float64(need))
	return r.finish("fisher_", valid, reasons, map[string]float64{"entry_long": 1, "entry_short": -1, "no_cross": 0, "insufficient_history": 10, "nonfinite_input": 13,
		"nonpositive_price": 14, "invalid_candle_geometry": 15, "negative_volume": 16, "timestamp_order": 17, "irregular_cadence": 18, "flat_range": 19})
}

var regressionFields = []string{"slope", "intercept", "fit_mean", "resid_std", "slope_norm", "forecast", "lower", "upper"}

var regressionCodes = map[string]float64{"entry_long": 1, "entry_short": -1, "no_reentry": 0, "slope_gate": 2, "deviation_gate": 3, "insufficient_history": 10,
	"missing_cadence": 11, "cadence_gap": 12, "timestamp_order": 13, "nonpositive_price": 16, "degenerate_fit": 17, "nonfinite_derived": 18}

func regressionChannel(f *Frame, p Params) *Result {
	r, n := newResult(f.Len()), f.Len()
	size, mult, ceiling, floor := p.integer("fit_window"), p.num("band_multiplier"), p.num("slope_ceiling"), p.num("min_residual_std")
	c := r.empty("rcr_", "row_ts_ms", "eval_ts_ms", "prev_eval_ts_ms", "interval_ms", "close", "prev_close")
	cur, prev := r.empty("rcr_", regressionFields...), r.empty("rcr_prev_", regressionFields...)
	r.constant("rcr_fit_window", float64(size))
	r.constant("rcr_band_multiplier", mult)
	r.constant("rcr_slope_ceiling", ceiling)
	r.constant("rcr_min_residual_std", floor)
	if f.IntervalMS == 0 {
		return r.holdAll("rcr_", "missing_cadence", regressionCodes)
	}
	rows, steps := reasonSeries(n, func(i int) string {
		if f.Close[i] <= 0 {
			return "nonpositive_price"
		}
		return ""
	}), stepReasons(f)
	rowClean, stepClean := countReasons(rows), countReasons(steps)
	copy(c[0], f.rawTimes())
	copy(c[1], f.evalTimes())
	copy(c[3], newSeries(n, float64(f.IntervalMS)))
	copy(c[4], maskNaN(f.Close, rows))
	x, sxx := make([]float64, size), make([]float64, size)
	for k := range x {
		x[k] = float64(k) - float64(size-1)/2
		sxx[k] = x[k] * x[k]
	}
	spread := pairwiseSum(sxx)
	products, squares := make([]float64, size), make([]float64, size)
	derived, ready := make([]string, n), make([]bool, n)
	valid, reasons := make([]bool, n), make([]string, n)
	for i := range reasons {
		if i >= size && rowClean.clear(i-1, size) && stepClean.clear(i-1, size-1) {
			w := f.Close[i-size : i]
			mean := npMean(w)
			for k, v := range w {
				products[k] = (v - mean) * x[k]
			}
			slope := pairwiseSum(products) / spread
			for k, v := range w {
				residual := v - mean - float64(slope*x[k])
				squares[k] = residual * residual
			}
			std := math.Sqrt(pairwiseSum(squares) / float64(size))
			forecast := mean + float64(slope*(float64(size+1)/2))
			fit := []float64{slope, mean - float64(slope*(float64(size-1)/2)), mean, std, math.Abs(slope) * float64(size-1) / mean, forecast,
				forecast - float64(mult*std), forecast + float64(mult*std)}
			switch {
			case !finite(fit...):
				derived[i] = "nonfinite_derived"
			case !(std > 1e-10*mean):
				derived[i] = "degenerate_fit"
			case rows[i] == "" && steps[i] == "":
				ready[i] = true
				for k, v := range fit {
					cur[k][i] = v
				}
			}
		}
		if valid[i] = ready[i] && after(ready, i); !valid[i] {
			lo := i - size - 1
			reasons[i] = newestReason(reasonWindow{rows, lo, i}, reasonWindow{steps, lo + 1, i})
			switch {
			case reasons[i] != "":
			case lo < 0:
				reasons[i] = "insufficient_history"
			case derived[i] == "nonfinite_derived" || derived[i-1] == "nonfinite_derived":
				reasons[i] = "nonfinite_derived"
			case derived[i] != "" || derived[i-1] != "":
				reasons[i] = "degenerate_fit"
			default:
				reasons[i] = "insufficient_history"
			}
			continue
		}
		c[2][i], c[5][i] = c[1][i-1], f.Close[i-1]
		for k := range prev {
			prev[k][i] = cur[k][i-1]
		}
		price, before, lower, upper := f.Close[i], f.Close[i-1], cur[6][i], cur[7][i]
		long := before <= prev[6][i] && price > lower && price <= upper
		short := before >= prev[7][i] && price < upper && price >= lower
		switch {
		case !long && !short:
			reasons[i] = "no_reentry"
		case !(cur[4][i] <= ceiling):
			reasons[i] = "slope_gate"
		case !(cur[3][i] >= floor):
			reasons[i] = "deviation_gate"
		case short:
			r.Signal[i], reasons[i] = -1, "entry_short"
		default:
			r.Signal[i], reasons[i] = 1, "entry_long"
		}
	}
	return r.finish("rcr_", valid, reasons, regressionCodes)
}

func atMost(what string, got, limit int) error {
	if got > limit {
		return fmt.Errorf("%s = %d rows exceeds %d", what, got, limit)
	}
	return nil
}
