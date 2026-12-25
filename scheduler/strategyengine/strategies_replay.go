package strategyengine

import (
	"fmt"
	"math"
)

func init() {
	registerOpen("schaff_trend_cycle", openStrategy{run: schaffTrendCycle})
	registerOpen("stochastic_momentum_index", openStrategy{run: stochasticMomentum, validate: func(p Params) error {
		length, size := p.integer("recursion_length"), p.integer("range_period")
		if least := 8 * max(p.integer("smoothing_period"), p.integer("signal_period")); length < least {
			return fmt.Errorf("recursion_length must be at least 8 times the larger of smoothing_period and signal_period (%d), got %d", least, length)
		}
		return atMost("recursion_length + range_period", length+size, 198)
	}})
	registerOpen("true_strength_index", openStrategy{run: trueStrength, validate: func(p Params) error {
		if length, least := p.integer("recursion_length"), 6*p.integer("slow_period"); length < least {
			return fmt.Errorf("recursion_length must be at least 6 * slow_period = %d, got %d", least, length)
		}
		return nil
	}})
	registerOpen("mass_index_reversal", openStrategy{run: massIndex, validate: func(p Params) error {
		if length, least := p.integer("recursion_length"), 8*p.integer("ema_period"); length < least {
			return fmt.Errorf("recursion_length must be at least 8 * ema_period = %d, got %d", least, length)
		}
		p.integer("bulge_filter")
		return atMost("required history", massIndexHistory(p), maxClosedRows)
	}})
	registerOpen("on_balance_volume_divergence", openStrategy{run: volumeDivergence, validate: func(p Params) error {
		return atMost("left_span + max_separation + right_span + setup_expiry + 1", volumeDivergenceHistory(p), 200)
	}})
	registerOpen("klinger_divergence", openStrategy{run: klingerDivergence, validate: func(p Params) error {
		return atMost("replay_bars + left_span + max_separation + right_span + setup_expiry + 2", volumeDivergenceHistory(p)+p.integer("replay_bars")+1, 200)
	}})
}

// inputDefects holds the reasons that stop a decision whose candles must be complete and evenly spaced.
type inputDefects struct {
	rows, steps          []string
	rowClean, stepClean  badCounts
	nonfinite, zeroRange []bool
}

func newInputDefects(f *Frame, negativeVolume string) *inputDefects {
	d := &inputDefects{rows: f.receivedReasons(candleReasons(f, negativeVolume)), steps: stepReasons(f), nonfinite: make([]bool, f.Len()), zeroRange: make([]bool, f.Len())}
	d.rowClean, d.stepClean = countReasons(d.rows), countReasons(d.steps)
	return d
}

func (d *inputDefects) clear(i, rows int) bool {
	return d.rowClean.clear(i, rows) && d.stepClean.clear(i, rows-1)
}

// reason explains a row that cannot decide. need is the count of rows that a decision reads.
func (d *inputDefects) reason(i, need int) string {
	lo := i - need + 1
	if reason := newestReason(reasonWindow{d.rows, lo, i}, reasonWindow{d.steps, lo + 1, i}); reason != "" {
		return reason
	}
	switch {
	case lo < 0:
		return "insufficient_history"
	case anyTrue(d.nonfinite, i-1, i):
		return "nonfinite_derived"
	}
	return "zero_range"
}

func (r *Result) settings(prefix string, values map[string]float64) {
	for name, v := range values {
		r.constant(prefix+name, v)
	}
}

func intervalOrNaN(f *Frame) float64 { return okValue(f.IntervalMS != 0, float64(f.IntervalMS)) }

const schaffReplay = 192

var schaffCodes = map[string]float64{"entry_long": 1, "entry_short": -1, "no_cross": 0, "slope_disagrees": 2, "insufficient_history": 10, "missing_cadence": 12,
	"nonpositive_price": 15, "invalid_candle_geometry": 16, "negative_volume": 17, "timestamp_order": 18, "cadence_gap": 19, "zero_range": 20, "nonfinite_derived": 21,
	"decision_time_missing": 22, "decision_bar_stale": 23, "decision_bar_future": 24, "decision_boundary_mismatch": 25}

// position places the last value of s in the range of s, from 0 to 100. A flat range is not usable.
func position(s []float64) (float64, bool) {
	low := lowest(s)
	width := highest(s) - low
	if !(width > 0) {
		return 0, false
	}
	return 100 * (s[len(s)-1] - low) / width, true
}

func schaffTrendCycle(f *Frame, p Params) *Result {
	r, n := newResult(f.Len()), f.Len()
	fast, slow, cycle, smooth := p.integer("fast_period"), p.integer("slow_period"), p.integer("cycle_length"), p.num("smoothing")
	lower, upper := p.num("lower_threshold"), p.num("upper_threshold")
	c := r.empty("stc_", "eval_ts_ms", "value", "macd", "stoch1_raw", "stoch1", "stoch2_raw", "prev_value", "prev_macd", "macd_slope")
	value, macd := c[1], c[2]
	r.settings("stc_", map[string]float64{"interval_ms": intervalOrNaN(f), "fast_period": float64(fast), "slow_period": float64(slow), "cycle_length": float64(cycle),
		"smoothing": smooth, "lower_threshold": lower, "upper_threshold": upper, "replay_bars": schaffReplay, "required_history": schaffReplay + 1})
	ready := make([]bool, n)
	if f.IntervalMS == 0 {
		r.empty("stc_", "decision_cutoff_ms", "decision_boundary_ms")
		r.constant("stc_value_valid", 0)
		r.constant("stc_prev_valid", 0)
		return r.holdAll("stc_", "missing_cadence", schaffCodes)
	}
	copy(c[0], f.evalTimes())
	d := newInputDefects(f, "negative_volume")
	alphaFast, alphaSlow := 2/float64(fast+1), 2/float64(slow+1)
	keepFast, keepSlow := 1-alphaFast, 1-alphaSlow
	first := slow - 1 + cycle - 1
	second := first + cycle - 1
	line, stage := make([]float64, schaffReplay), make([]float64, schaffReplay)
	valid, reasons := make([]bool, n), make([]string, n)
	for i := range reasons {
		if d.clear(i, schaffReplay) {
			w := window(f.Close, i, schaffReplay)
			a, b := w[0], w[0]
			line[0] = 0
			raw1, raw2, final, usable := 0.0, 0.0, 0.0, true
			for j := 1; j < schaffReplay; j++ {
				a = float64(alphaFast*w[j]) + float64(keepFast*a)
				b = float64(alphaSlow*w[j]) + float64(keepSlow*b)
				line[j] = a - b
				if j < first {
					continue
				}
				var ok bool
				raw1, ok = position(window(line, j, cycle))
				usable = usable && ok
				if j == first {
					stage[j] = raw1
				} else {
					stage[j] = stage[j-1] + float64(smooth*(raw1-stage[j-1]))
				}
				if j < second {
					continue
				}
				raw2, ok = position(window(stage, j, cycle))
				usable = usable && ok
				if j == second {
					final = raw2
				} else {
					final += float64(smooth * (raw2 - final))
				}
			}
			last := stage[schaffReplay-1]
			d.zeroRange[i] = !usable
			d.nonfinite[i] = usable && !finite(final, line[schaffReplay-1], raw1, last, raw2)
			if ready[i] = usable && !d.nonfinite[i]; ready[i] {
				value[i], macd[i], c[3][i], c[4][i], c[5][i] = final, line[schaffReplay-1], raw1, last, raw2
			}
		}
		if after(ready, i) {
			c[6][i], c[7][i] = value[i-1], macd[i-1]
		}
		c[8][i] = macd[i] - c[7][i]
		if valid[i] = ready[i] && after(ready, i); !valid[i] {
			reasons[i] = d.reason(i, schaffReplay+1)
			continue
		}
		up := c[6][i] <= lower && value[i] > lower
		down := c[6][i] >= upper && value[i] < upper
		switch {
		case down && macd[i] < c[7][i]:
			r.Signal[i], reasons[i] = -1, "entry_short"
		case up && macd[i] > c[7][i]:
			r.Signal[i], reasons[i] = 1, "entry_long"
		case up || down:
			reasons[i] = "slope_disagrees"
		default:
			reasons[i] = "no_cross"
		}
	}
	r.decisionHold("stc_", f, valid, reasons)
	r.set("stc_value_valid", boolSeries(n, func(i int) bool { return ready[i] }))
	r.set("stc_prev_valid", boolSeries(n, func(i int) bool { return after(ready, i) }))
	return r.finish("stc_", valid, reasons, schaffCodes)
}

var stochasticMomentumCodes = map[string]float64{"entry_long": 1, "entry_short": -1, "no_cross": 0, "level_cross_only": 2, "signal_cross_only": 3, "insufficient_history": 10,
	"missing_cadence": 12, "nonpositive_price": 15, "invalid_candle_geometry": 16, "timestamp_order": 18, "cadence_gap": 19, "zero_range": 20, "nonfinite_derived": 21,
	"decision_time_missing": 22, "decision_bar_stale": 23, "decision_bar_future": 24, "decision_boundary_mismatch": 25}

func stochasticMomentum(f *Frame, p Params) *Result {
	r, n := newResult(f.Len()), f.Len()
	size, smooth, signalPeriod, length := p.integer("range_period"), p.integer("smoothing_period"), p.integer("signal_period"), p.integer("recursion_length")
	low, high := p.num("oversold"), p.num("overbought")
	c := r.empty("smi_", "eval_ts_ms", "value", "signal_line", "diff", "seed_relative", "seed_range", "relative_smoothed", "range_smoothed")
	prev := r.empty("smi_prev_", "value", "signal_line", "diff", "seed_relative", "seed_range")
	r.settings("smi_", map[string]float64{"interval_ms": intervalOrNaN(f), "range_period": float64(size), "smoothing_period": float64(smooth), "signal_period": float64(signalPeriod),
		"recursion_length": float64(length), "oversold": low, "overbought": high, "endpoint_bars": float64(length + size), "required_history": float64(length + size + 1)})
	ready := make([]bool, n)
	if f.IntervalMS == 0 {
		r.empty("smi_", "decision_cutoff_ms", "decision_boundary_ms")
		r.constant("smi_value_valid", 0)
		r.constant("smi_prev_valid", 0)
		return r.holdAll("smi_", "missing_cadence", stochasticMomentumCodes)
	}
	copy(c[0], f.evalTimes())
	d := newInputDefects(f, "")
	alpha, beta := 2/float64(smooth+1), 2/float64(signalPeriod+1)
	keepAlpha, keepBeta := 1-alpha, 1-beta
	relative, width := make([]float64, n), make([]float64, n)
	valid, reasons := make([]bool, n), make([]string, n)
	for i := range reasons {
		if i >= size-1 {
			top, bottom := highest(window(f.High, i, size)), lowest(window(f.Low, i, size))
			relative[i], width[i] = f.Close[i]-(top+bottom)/2, top-bottom
		}
		if d.clear(i, length+size) {
			rel, span := window(relative, i, length+1), window(width, i, length+1)
			a1, a2, b1, b2 := rel[0], rel[0], span[0], span[0]
			value := 200 * a2 / b2
			line, positive, good := value, b2 > 0, finite(a2, b2, value)
			for j := 1; j <= length; j++ {
				a1 = float64(alpha*rel[j]) + float64(keepAlpha*a1)
				a2 = float64(alpha*a1) + float64(keepAlpha*a2)
				b1 = float64(alpha*span[j]) + float64(keepAlpha*b1)
				b2 = float64(alpha*b1) + float64(keepAlpha*b2)
				value = 200 * a2 / b2
				line = float64(beta*value) + float64(keepBeta*line)
				positive = positive && b2 > 0
				good = good && finite(a2, b2, value, line)
			}
			d.nonfinite[i] = positive && !good
			if ready[i] = positive && good; ready[i] {
				for k, v := range []float64{value, line, value - line, rel[0], span[0], a2, b2} {
					c[k+1][i] = v
				}
			}
		}
		if after(ready, i) {
			for k := range prev {
				prev[k][i] = c[k+1][i-1]
			}
		}
		if valid[i] = ready[i] && after(ready, i); !valid[i] {
			reasons[i] = d.reason(i, length+size+1)
			continue
		}
		levelUp, levelDown := prev[0][i] <= low && c[1][i] > low, prev[0][i] >= high && c[1][i] < high
		lineUp, lineDown := prev[2][i] <= 0 && c[3][i] > 0, prev[2][i] >= 0 && c[3][i] < 0
		switch {
		case levelDown && lineDown:
			r.Signal[i], reasons[i] = -1, "entry_short"
		case levelUp && lineUp:
			r.Signal[i], reasons[i] = 1, "entry_long"
		case levelUp || levelDown:
			reasons[i] = "level_cross_only"
		case lineUp || lineDown:
			reasons[i] = "signal_cross_only"
		default:
			reasons[i] = "no_cross"
		}
	}
	r.decisionHold("smi_", f, valid, reasons)
	r.set("smi_value_valid", boolSeries(n, func(i int) bool { return ready[i] }))
	r.set("smi_prev_valid", boolSeries(n, func(i int) bool { return after(ready, i) }))
	return r.finish("smi_", valid, reasons, stochasticMomentumCodes)
}

var trueStrengthFields = []string{"close", "seed_close", "first_change", "slow_change", "double_change", "slow_abs", "double_abs", "signal_seed_change", "value", "signal_line", "diff"}

var trueStrengthCodes = map[string]float64{"entry_long": 1, "entry_short": -1, "no_cross": 0, "centerline_disagrees": 2, "insufficient_history": 10, "missing_cadence": 12,
	"nonpositive_price": 15, "invalid_candle_geometry": 16, "timestamp_order": 17, "cadence_gap": 18, "invalid_denominator": 19, "nonfinite_derived": 20}

func trueStrength(f *Frame, p Params) *Result {
	r, n := newResult(f.Len()), f.Len()
	slowPeriod, fastPeriod, signalPeriod, length := p.integer("slow_period"), p.integer("fast_period"), p.integer("signal_period"), p.integer("recursion_length")
	eval := r.empty("tsi_", "eval_ts_ms")[0]
	cur, prev := r.empty("tsi_", trueStrengthFields...), r.empty("tsi_prev_", trueStrengthFields...)
	r.settings("tsi_", map[string]float64{"interval_ms": intervalOrNaN(f), "slow_period": float64(slowPeriod), "fast_period": float64(fastPeriod),
		"signal_period": float64(signalPeriod), "recursion_length": float64(length), "required_history": float64(length + 1)})
	ready := make([]bool, n)
	if f.IntervalMS == 0 {
		r.constant("tsi_value_valid", 0)
		return r.holdAll("tsi_", "missing_cadence", trueStrengthCodes)
	}
	copy(eval, f.evalTimes())
	d := newInputDefects(f, "")
	alphaSlow, alphaFast, alphaLine := 2/(float64(slowPeriod)+1), 2/(float64(fastPeriod)+1), 2/(float64(signalPeriod)+1)
	derived := make([]string, n)
	valid, reasons := make([]bool, n), make([]string, n)
	for i := range reasons {
		if d.clear(i, length) {
			w := window(f.Close, i, length)
			first := w[1] - w[0]
			slow, fast, slowAbs, fastAbs := first, first, math.Abs(first), math.Abs(first)
			line, seed, value, broken, usable := nan, nan, nan, false, false
			for j := 0; j < length-1; j++ {
				if j > 0 {
					change := w[j+1] - w[j]
					slow += float64(alphaSlow * (change - slow))
					fast += float64(alphaFast * (slow - fast))
					slowAbs += float64(alphaSlow * (math.Abs(change) - slowAbs))
					fastAbs += float64(alphaFast * (slowAbs - fastAbs))
				}
				value = nan
				if usable = finite(fastAbs) && fastAbs > 0; usable {
					value = 100 * (fast / fastAbs)
				}
				if !isNaN(seed) {
					line += float64(alphaLine * (value - line))
				} else if finite(value) {
					line, seed = value, float64(j)
				}
				broken = broken || !finite(slow, fast, slowAbs, fastAbs)
			}
			switch {
			case !usable:
				derived[i] = "invalid_denominator"
			case broken || !finite(value, line):
				derived[i] = "nonfinite_derived"
			default:
				ready[i] = true
				for k, v := range []float64{f.Close[i], w[0], first, slow, fast, slowAbs, fastAbs, seed, value, line, value - line} {
					cur[k][i] = v
				}
			}
		}
		if after(ready, i) {
			for k := range prev {
				prev[k][i] = cur[k][i-1]
			}
		}
		if valid[i] = ready[i] && after(ready, i); !valid[i] {
			if reasons[i] = d.reason(i, length+1); reasons[i] == "zero_range" {
				if _, reasons[i] = lastReason(derived, i-1, i); reasons[i] == "" {
					reasons[i] = "nonfinite_derived"
				}
			}
			continue
		}
		value, gap, before := cur[8][i], cur[10][i], prev[10][i]
		up, down := gap > 0 && before <= 0, gap < 0 && before >= 0
		switch {
		case up && value > 0:
			r.Signal[i], reasons[i] = 1, "entry_long"
		case down && value < 0:
			r.Signal[i], reasons[i] = -1, "entry_short"
		case up || down:
			reasons[i] = "centerline_disagrees"
		default:
			reasons[i] = "no_cross"
		}
	}
	r.set("tsi_value_valid", boolSeries(n, func(i int) bool { return ready[i] }))
	return r.finish("tsi_", valid, reasons, trueStrengthCodes)
}

func massIndexHistory(p Params) int {
	age := p.integer("max_bulge_age")
	return max(age+p.integer("recursion_length")+p.integer("sum_period")+1, age+p.integer("trend_period")+p.integer("slope_span"), p.integer("confirm_lookback")+1)
}

var massIndexCodes = map[string]float64{"entry_long": 1, "entry_short": -1, "no_bulge": 0, "armed": 2, "confirmation_failed": 3, "zero_slope": 4, "insufficient_history": 10,
	"missing_cadence": 12, "nonpositive_price": 15, "invalid_candle_geometry": 16, "negative_volume": 17, "timestamp_order": 18, "cadence_gap": 19,
	"nonpositive_average": 20, "nonfinite_derived": 21}

func trailingSum(s []float64, size int) []float64 {
	out := newSeries(len(s), nan)
	for i := size - 1; i < len(s); i++ {
		out[i] = orderedSum(window(s, i, size))
	}
	return out
}

func massIndex(f *Frame, p Params) *Result {
	r, n := newResult(f.Len()), f.Len()
	names := []string{"ema_period", "sum_period", "trend_period", "slope_span", "confirm_lookback", "max_bulge_age", "recursion_length", "bulge_filter"}
	set := map[string]int{}
	for _, name := range names {
		set[name] = p.integer(name)
		r.constant("mir_"+name, float64(set[name]))
	}
	period, sum, trend, span, look := set["ema_period"], set["sum_period"], set["trend_period"], set["slope_span"], set["confirm_lookback"]
	maxAge, length, filtered := set["max_bulge_age"], set["recursion_length"], set["bulge_filter"] == 1
	upper, lower, need := p.num("upper_threshold"), p.num("lower_threshold"), massIndexHistory(p)
	r.settings("mir_", map[string]float64{"upper_threshold": upper, "lower_threshold": lower, "required_history": float64(need), "interval_ms": intervalOrNaN(f)})
	c := r.empty("mir_", "eval_ts_ms", "bulge_armed_ts_ms", "bulge_age", "bulge_slope", "range", "ema1", "ema2", "ratio", "mass_index", "prev_mass_index", "trend_sma", "trend_slope",
		"upper_cross", "lower_cross", "bulge_direction", "bulge_completed", "tested_side", "confirmed", "filtered", "close", "confirm_high", "confirm_low")
	if f.IntervalMS == 0 {
		return r.holdAll("mir_", "missing_cadence", massIndexCodes)
	}
	copy(c[0], f.evalTimes())
	d := newInputDefects(f, "negative_volume")
	high, low, price := maskNaN(f.High, d.rows), maskNaN(f.Low, d.rows), maskNaN(f.Close, d.rows)
	width := subSeries(high, low)
	ema1, ema2, ratio := newSeries(n, nan), newSeries(n, nan), newSeries(n, nan)
	nonpositive := make([]bool, n)
	alpha := 2 / (float64(period) + 1)
	rest := 1 - alpha
	for i := length; i < n; i++ {
		w := window(width, i, length+1)
		a, b := w[0], w[0]
		for _, v := range w[1:] {
			a = float64(alpha*v) + float64(rest*a)
			b = float64(alpha*a) + float64(rest*b)
		}
		ema1[i], ema2[i] = a, b
		if finite(a, b) && b > 0 && finite(a/b) {
			ratio[i] = a / b
		}
		nonpositive[i] = finite(b) && b <= 0
	}
	mass, average := trailingSum(ratio, sum), trailingSum(price, trend)
	for i := range average {
		average[i] /= float64(trend)
	}
	slope := diff(average, span)
	ratioBad := countBad(n, func(i int) bool { return !finite(ratio[i]) })
	slopeBad := countBad(n, func(i int) bool { return !finite(slope[i]) })
	valid, reasons := make([]bool, n), make([]string, n)
	lastUp, lastDown := -1, -1
	for i := range reasons {
		prev := at(mass, i-1)
		known := finite(mass[i], prev)
		up, down := known && prev <= upper && mass[i] > upper, known && prev >= lower && mass[i] < lower
		armed := lastUp >= 0 && i-lastUp <= maxAge && lastDown < lastUp
		armSlope, direction, candidate, zeroSlope := nan, 0.0, false, false
		if armed {
			armSlope = slope[lastUp]
			candidate, zeroSlope = finite(armSlope) && armSlope != 0, armSlope == 0
			switch {
			case candidate && armSlope < 0:
				direction = 1
			case candidate:
				direction = -1
			}
		}
		completed := candidate && down
		tested := 0.0
		switch {
		case filtered && completed:
			tested = direction
		case !filtered && finite(slope[i]) && slope[i] < 0:
			tested = 1
		case !filtered && finite(slope[i]) && slope[i] > 0:
			tested = -1
		}
		top, bottom := nan, nan
		if i >= look {
			top, bottom = highest(window(high, i-1, look)), lowest(window(low, i-1, look))
		}
		long, short := tested == 1 && price[i] > top, tested == -1 && price[i] < bottom
		confirmed := long || short
		valid[i] = d.clear(i, need) && ratioBad.clear(i, maxAge+sum+1) && slopeBad.clear(i, maxAge+1) && finite(mass[i], prev, price[i], top, bottom)
		if valid[i] {
			for k, v := range []float64{width[i], ema1[i], ema2[i], ratio[i], mass[i], prev, average[i], slope[i], flag01(up), flag01(down), direction, flag01(completed),
				tested, flag01(confirmed), flag01(tested != 0 && !confirmed), price[i], top, bottom} {
				c[k+4][i] = v
			}
			if armed {
				c[1][i], c[2][i], c[3][i] = c[0][lastUp], float64(i-lastUp), armSlope
			}
		}
		switch {
		case !valid[i]:
			if reasons[i] = d.reason(i, need); reasons[i] == "zero_range" {
				reasons[i] = "nonfinite_derived"
				if anyTrue(nonpositive, i-maxAge-sum, i) {
					reasons[i] = "nonpositive_average"
				}
			}
		case short:
			r.Signal[i], reasons[i] = -1, "entry_short"
		case long:
			r.Signal[i], reasons[i] = 1, "entry_long"
		case tested != 0:
			reasons[i] = "confirmation_failed"
		case !filtered || zeroSlope:
			reasons[i] = "zero_slope"
		case candidate && !completed:
			reasons[i] = "armed"
		default:
			reasons[i] = "no_bulge"
		}
		if up {
			lastUp = i
		}
		if down {
			lastDown = i
		}
	}
	return r.finish("mir_", valid, reasons, massIndexCodes)
}
