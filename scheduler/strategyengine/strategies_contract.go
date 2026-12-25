package strategyengine

import (
	"fmt"
	"math"
	"slices"
)

func init() {
	registerOpen("commodity_channel_trend", openStrategy{run: commodityChannelTrend})
	registerOpen("vortex_trend", openStrategy{run: vortexTrend})
	registerOpen("aroon_trend", openStrategy{run: aroonTrend})
	registerOpen("chaikin_money_flow_breakout", openStrategy{run: chaikinMoneyFlow})
	registerOpen("ease_of_movement_breakout", openStrategy{run: easeOfMovement})
	registerOpen("volume_spike_breakout", openStrategy{
		run:  func(f *Frame, p Params) *Result { return volumeSpikeBreakout(f, p, true) },
		spot: func(f *Frame, p Params) *Result { return volumeSpikeBreakout(f, p, false) },
	})
	registerOpen("adaptive_moving_average", openStrategy{run: adaptiveMovingAverage, validate: func(p Params) error {
		if need := amaHistory(p); need > maxClosedRows {
			return fmt.Errorf("recursion_length + efficiency_period + max(slope_span, 1) = %d rows exceeds %d", need, maxClosedRows)
		}
		return nil
	}})
	registerOpen("trix_momentum", openStrategy{run: trixMomentum, validate: func(p Params) error {
		if length, least := p.integer("recursion_length"), 6*p.integer("period"); length < least {
			return fmt.Errorf("recursion_length must be at least 6 * period = %d, got %d", least, length)
		}
		return nil
	}})
	registerOpen("elder_ray_pullback", openStrategy{run: elderRayPullback})
	registerOpen("elder_force_pullback", openStrategy{run: elderForcePullback, validate: func(p Params) error {
		if length, least := p.integer("recursion_length"), 10*p.integer("force_period"); length < least {
			return fmt.Errorf("recursion_length must be at least 10 * force_period = %d, got %d", least, length)
		}
		if need := elderForceHistory(p); need > maxClosedRows {
			return fmt.Errorf("required history %d rows exceeds %d", need, maxClosedRows)
		}
		return nil
	}})
	registerOpen("dual_thrust", openStrategy{run: dualThrust, validate: validateDualThrust})
}

const maxClosedRows = 199

func firstReason(reasons []string, i, need int) string {
	if reasons[i] != "" {
		return reasons[i]
	}
	_, reason := lastReason(reasons, i-need+1, i-1)
	return reason
}

func okValue(ok bool, v float64) float64 {
	if ok {
		return v
	}
	return nan
}

func flag01(v bool) float64 {
	if v {
		return 1
	}
	return 0
}

func commodityChannelTrend(f *Frame, p Params) *Result {
	r, n := newResult(f.Len()), f.Len()
	lookback, trendPeriod, threshold := p.integer("lookback"), p.integer("trend_period"), p.num("threshold")
	rows := hlcReasons(f, "")
	clean := countReasons(rows)
	c := r.empty("cct_", "typical", "mean", "mean_dev", "index", "prev_index", "trend_sma")
	typical, mean, dev, index, prevIndex, trend := c[0], c[1], c[2], c[3], c[4], c[5]
	r.constant("cct_threshold", threshold)
	r.set("cct_eval_ts_ms", f.rawTimes())
	valid, zero, trendOK, reasons := make([]bool, n), make([]bool, n), make([]bool, n), make([]string, n)
	need := max(lookback+1, trendPeriod)
	for i := range reasons {
		if rows[i] == "" {
			typical[i] = (f.High[i] + f.Low[i] + f.Close[i]) / 3
		}
		if clean.clear(i, lookback) {
			w := window(typical, i, lookback)
			mean[i] = npMean(w)
			dev[i] = npMean(mapSeries(w, func(v float64) float64 { return math.Abs(v - mean[i]) }))
			if dev[i] > 0 {
				index[i] = (typical[i] - mean[i]) / (0.015 * dev[i])
			} else {
				zero[i] = true
			}
		}
		if trendOK[i] = clean.clear(i, trendPeriod); trendOK[i] {
			trend[i] = npMean(window(f.Close, i, trendPeriod))
		}
		prevIndex[i] = at(index, i-1)
		prevReady := i > 0 && clean.clear(i-1, lookback) && !zero[i-1]
		valid[i] = clean.clear(i, lookback) && !zero[i] && prevReady && trendOK[i]
		if !valid[i] {
			if reasons[i] = firstReason(rows, i, need); reasons[i] == "" {
				reasons[i] = "insufficient_history"
				if zero[i] || (i > 0 && zero[i-1] && trendOK[i]) {
					reasons[i] = "zero_mean_deviation"
				}
			}
			continue
		}
		up := prevIndex[i] <= threshold && index[i] > threshold
		down := prevIndex[i] >= -threshold && index[i] < -threshold
		switch {
		case up && f.Close[i] > trend[i]:
			r.Signal[i], reasons[i] = 1, "entry_long"
		case down && f.Close[i] < trend[i]:
			r.Signal[i], reasons[i] = -1, "entry_short"
		case up || down:
			reasons[i] = "trend_blocked"
		default:
			reasons[i] = "no_cross"
		}
	}
	return r.finish("cct_", valid, reasons, map[string]float64{"entry_long": 1, "entry_short": -1, "no_cross": 0, "trend_blocked": 2,
		"insufficient_history": 10, "inconsistent_hlc": 13, "timestamp_order": 14, "zero_mean_deviation": 15})
}

func vortexTrend(f *Frame, p Params) *Result {
	r, n := newResult(f.Len()), f.Len()
	period, separation := p.integer("period"), p.num("min_separation")
	rows := hlcReasons(f, "")
	pairBad := func(i int) bool { return i == 0 || rows[i] != "" || rows[i-1] != "" }
	pairs := countBad(n, pairBad)
	tr, plus, minus := trueRange(f.High, f.Low, f.Close), make([]float64, n), make([]float64, n)
	for i := range tr {
		if pairBad(i) {
			tr[i] = 0
			continue
		}
		plus[i], minus[i] = math.Abs(f.High[i]-f.Low[i-1]), math.Abs(f.Low[i]-f.High[i-1])
	}
	c := r.empty("vortex_", "vi_plus", "vi_minus", "diff", "prev_diff", "tr_sum")
	viPlus, viMinus, diff, prevDiff, trSum := c[0], c[1], c[2], c[3], c[4]
	r.constant("vortex_separation", separation)
	r.set("vortex_eval_ts_ms", f.rawTimes())
	ready, zero, valid, reasons := make([]bool, n), make([]bool, n), make([]bool, n), make([]string, n)
	for i := range reasons {
		if pairs.clear(i, period) {
			trSum[i] = pairwiseSum(window(tr, i, period))
			if zero[i] = !(trSum[i] > 0); !zero[i] {
				ready[i] = true
				viPlus[i], viMinus[i] = pairwiseSum(window(plus, i, period))/trSum[i], pairwiseSum(window(minus, i, period))/trSum[i]
				diff[i] = viPlus[i] - viMinus[i]
			}
		}
		if valid[i] = ready[i] && i > 0 && ready[i-1]; !valid[i] {
			if reasons[i] = firstReason(rows, i, period+2); reasons[i] == "" {
				reasons[i] = "insufficient_history"
				if zero[i] || (i > 0 && zero[i-1]) {
					reasons[i] = "zero_true_range"
				}
			}
			continue
		}
		d, prev := diff[i], diff[i-1]
		prevDiff[i] = prev
		switch {
		case d < -separation && prev >= -separation:
			r.Signal[i], reasons[i] = -1, "entry_short"
		case d > separation && prev <= separation:
			r.Signal[i], reasons[i] = 1, "entry_long"
		case (d > 0 && prev <= 0) || (d < 0 && prev >= 0):
			reasons[i] = "separation_not_met"
		default:
			reasons[i] = "no_cross"
		}
	}
	return r.finish("vortex_", valid, reasons, map[string]float64{"entry_long": 1, "entry_short": -1, "no_cross": 0, "separation_not_met": 2,
		"insufficient_history": 10, "inconsistent_hlc": 12, "timestamp_order": 13, "zero_true_range": 14})
}

func aroonTrend(f *Frame, p Params) *Result {
	r, n := newResult(f.Len()), f.Len()
	period, strength := p.integer("period"), p.num("strength")
	rows := hlcReasons(f, "")
	clean := countReasons(rows)
	c := r.empty("aroon_", "up", "down", "prev_up", "prev_down", "high_age", "low_age")
	up, down, prevUp, prevDown, highAge, lowAge := c[0], c[1], c[2], c[3], c[4], c[5]
	r.set("aroon_eval_ts_ms", f.rawTimes())
	r.constant("aroon_period", float64(period))
	r.constant("aroon_strength", strength)
	ready, flat, valid, reasons := make([]bool, n), make([]bool, n), make([]bool, n), make([]string, n)
	for i := range reasons {
		if clean.clear(i, period+1) {
			high, low := i, i
			for j := i - 1; j >= i-period; j-- {
				if f.High[j] > f.High[high] {
					high = j
				}
				if f.Low[j] < f.Low[low] {
					low = j
				}
			}
			if flat[i] = f.High[high] == f.Low[low]; !flat[i] {
				ready[i] = true
				highAge[i], lowAge[i] = float64(i-high), float64(i-low)
				up[i] = 100 * (float64(period) - highAge[i]) / float64(period)
				down[i] = 100 * (float64(period) - lowAge[i]) / float64(period)
			}
		}
		if valid[i] = ready[i] && i > 0 && ready[i-1]; !valid[i] {
			if reasons[i] = firstReason(rows, i, period+2); reasons[i] == "" {
				reasons[i] = "insufficient_history"
				if flat[i] || (i > 0 && flat[i-1]) {
					reasons[i] = "flat_range"
				}
			}
			continue
		}
		prevUp[i], prevDown[i] = up[i-1], down[i-1]
		crossUp, crossDown := prevUp[i] <= prevDown[i] && up[i] > down[i], prevDown[i] <= prevUp[i] && down[i] > up[i]
		switch {
		case crossUp && up[i] > strength:
			r.Signal[i], reasons[i] = 1, "entry_long"
		case crossDown && down[i] > strength:
			r.Signal[i], reasons[i] = -1, "entry_short"
		case crossUp || crossDown:
			reasons[i] = "strength_not_met"
		default:
			reasons[i] = "no_cross"
		}
	}
	return r.finish("aroon_", valid, reasons, map[string]float64{"entry_long": 1, "entry_short": -1, "no_cross": 0, "strength_not_met": 2,
		"insufficient_history": 10, "inconsistent_hlc": 12, "timestamp_order": 13, "flat_range": 14})
}

func chaikinMoneyFlow(f *Frame, p Params) *Result {
	r, n := newResult(f.Len()), f.Len()
	flowWindow, rangeWindow, threshold := p.integer("flow_window"), p.integer("breakout_window"), p.num("flow_threshold")
	rows := hlcReasons(f, "negative_volume")
	clean := countReasons(rows)
	flow, volume := make([]float64, n), make([]float64, n)
	for i := range flow {
		if rows[i] != "" {
			continue
		}
		volume[i] = f.Volume[i]
		if span := f.High[i] - f.Low[i]; span > 0 {
			flow[i] = (2*f.Close[i] - f.High[i] - f.Low[i]) / span * volume[i]
		}
	}
	c := r.empty("cmf", "", "_upper", "_lower", "_breakout_state")
	cmf, upper, lower, state := c[0], c[1], c[2], c[3]
	r.constant("cmf_threshold", threshold)
	r.set("cmf_eval_ts_ms", f.rawTimes())
	valid, reasons := make([]bool, n), make([]string, n)
	need := max(flowWindow, rangeWindow+2)
	for i := range reasons {
		zeroVolume := false
		if clean.clear(i, flowWindow) {
			total := pairwiseSum(window(volume, i, flowWindow))
			if zeroVolume = total <= 0; !zeroVolume {
				cmf[i] = pairwiseSum(window(flow, i, flowWindow)) / total
			}
		}
		if clean.clear(i, rangeWindow+1) {
			upper[i], lower[i], state[i] = highest(window(f.High, i-1, rangeWindow)), lowest(window(f.Low, i-1, rangeWindow)), 0
			if f.Close[i] > upper[i] {
				state[i] = 1
			}
			if f.Close[i] < lower[i] {
				state[i] = -1
			}
		}
		prev := at(state, i-1)
		if valid[i] = !isNaN(state[i]) && !isNaN(prev) && clean.clear(i, flowWindow) && !zeroVolume; !valid[i] {
			switch prior := firstReason(rows, i, need); {
			case rows[i] == "" && zeroVolume:
				reasons[i] = "zero_volume_window"
			case prior != "":
				reasons[i] = prior
			default:
				reasons[i] = "insufficient_history"
			}
			continue
		}
		switch {
		case state[i] == 0:
			reasons[i] = "no_breakout"
		case state[i] == prev:
			reasons[i] = "breakout_continuation"
		case state[i] == 1 && cmf[i] > threshold:
			r.Signal[i], reasons[i] = 1, "entry_long"
		case state[i] == -1 && cmf[i] < -threshold:
			r.Signal[i], reasons[i] = -1, "entry_short"
		default:
			reasons[i] = "flow_below_threshold"
		}
	}
	return r.finish("cmf_", valid, reasons, map[string]float64{"entry_long": 1, "entry_short": -1, "no_breakout": 0, "flow_below_threshold": 2,
		"breakout_continuation": 3, "insufficient_history": 10, "negative_volume": 12, "inconsistent_hlc": 13, "timestamp_order": 14, "zero_volume_window": 15})
}

var easeOfMovementCodes = map[string]float64{"entry_long": 1, "entry_short": -1, "no_breakout": 0, "indicator_disagrees": 2, "zero_indicator": 3,
	"breakout_continuation": 4, "insufficient_history": 10, "missing_cadence": 11, "cadence_gap": 12, "timestamp_order": 13, "invalid_volume": 16,
	"inconsistent_range": 17, "nonfinite_derived": 18}

func easeOfMovement(f *Frame, p Params) *Result {
	r, n := newResult(f.Len()), f.Len()
	period, breakoutWindow := p.integer("eom_period"), p.integer("breakout_window")
	c := r.empty("eom_", "eval_ts_ms", "interval_ms", "mid_change", "raw", "smoothed", "prior_high", "prior_low", "setup")
	midChange, raw, smoothed, upper, lower, setup := c[2], c[3], c[4], c[5], c[6], c[7]
	if f.IntervalMS == 0 {
		return r.holdAll("eom_", "missing_cadence", easeOfMovementCodes)
	}
	r.set("eom_eval_ts_ms", f.evalTimes())
	r.constant("eom_interval_ms", float64(f.IntervalMS))
	pick := func(bad func(i int) bool, reason string) []string {
		return reasonSeries(n, func(i int) string {
			if bad(i) {
				return reason
			}
			return ""
		})
	}
	prices := pick(func(i int) bool { return badHLC(f, i) }, "inconsistent_range")
	volumes := pick(func(i int) bool { return f.Volume[i] <= 0 }, "invalid_volume")
	steps, derived := stepReasons(f), make([]string, n)
	priceClean, stepClean := countReasons(prices), countReasons(steps)
	summed := make([]float64, n)
	for i := 1; i < n; i++ {
		if prices[i] != "" || prices[i-1] != "" || volumes[i] != "" || steps[i] != "" {
			continue
		}
		change := (f.High[i]+f.Low[i])/2 - (f.High[i-1]+f.Low[i-1])/2
		value := change * (f.High[i] - f.Low[i]) / f.Volume[i]
		if !finite(change, value) {
			derived[i] = "nonfinite_derived"
			continue
		}
		midChange[i], raw[i], summed[i] = change, value, value
	}
	observed := countBad(n, func(i int) bool { return isNaN(raw[i]) })
	valid, reasons := make([]bool, n), make([]string, n)
	need := max(period+1, breakoutWindow+2)
	for i := range reasons {
		derivedBad := false
		if observed.clear(i, period) {
			v := pairwiseSum(window(summed, i, period)) / float64(period)
			if derivedBad = !finite(v); !derivedBad {
				smoothed[i] = v
			}
		}
		if i >= breakoutWindow && priceClean.clear(i, breakoutWindow+1) && stepClean.clear(i, breakoutWindow) {
			upper[i], lower[i], setup[i] = highest(window(f.High, i-1, breakoutWindow)), lowest(window(f.Low, i-1, breakoutWindow)), 0
			if f.Close[i] > upper[i] {
				setup[i] = 1
			}
			if f.Close[i] < lower[i] {
				setup[i] = -1
			}
		}
		prev := at(setup, i-1)
		if valid[i] = !isNaN(setup[i]) && !isNaN(prev) && !isNaN(smoothed[i]); !valid[i] {
			lo := max(0, i-need+1)
			reasons[i] = newestReason(reasonWindow{prices, lo, i}, reasonWindow{steps, lo + 1, i},
				reasonWindow{volumes, i - period + 1, i}, reasonWindow{derived, i - period + 1, i})
			if reasons[i] == "" {
				reasons[i] = "insufficient_history"
				if i >= need-1 && derivedBad {
					reasons[i] = "nonfinite_derived"
				}
			}
			continue
		}
		switch {
		case setup[i] == 0:
			reasons[i] = "no_breakout"
		case setup[i] == prev:
			reasons[i] = "breakout_continuation"
		case smoothed[i] == 0:
			reasons[i] = "zero_indicator"
		case setup[i] == 1 && smoothed[i] > 0:
			r.Signal[i], reasons[i] = 1, "entry_long"
		case setup[i] == -1 && smoothed[i] < 0:
			r.Signal[i], reasons[i] = -1, "entry_short"
		default:
			reasons[i] = "indicator_disagrees"
		}
	}
	return r.finish("eom_", valid, reasons, easeOfMovementCodes)
}

func volumeSpikeBreakout(f *Frame, p Params, allowShort bool) *Result {
	r, n := newResult(f.Len()), f.Len()
	lookback, volPeriod, mult, minBody := p.integer("lookback"), p.integer("vol_period"), p.num("vol_multiplier"), p.num("min_body_frac")
	rows := reasonSeries(n, func(i int) string {
		switch {
		case nonpositivePrice(f, i):
			return "nonpositive_price"
		case f.Volume[i] <= 0:
			return "invalid_volume"
		case badOHLC(f, i):
			return "inconsistent_ohlc"
		}
		return ""
	})
	steps := reasonSeries(n, func(i int) string {
		if i > 0 && f.TimeMS[i] <= f.TimeMS[i-1] {
			return "timestamp_order"
		}
		return ""
	})
	rowClean, stepClean := countReasons(rows), countReasons(steps)
	c := r.empty("vsb_", "range_high", "range_low", "base_volume", "rel_vol", "body_frac", "long_qualified", "short_qualified", "prev_long_qualified", "prev_short_qualified")
	span := max(lookback, volPeriod)
	for name, v := range map[string]float64{"lookback": float64(lookback), "vol_period": float64(volPeriod), "vol_multiplier": mult,
		"min_body_frac": minBody, "required_history": float64(span + 2), "short_entries": flag01(allowShort)} {
		r.constant("vsb_"+name, v)
	}
	ready, longs, shorts := make([]bool, n), make([]bool, n), make([]bool, n)
	valid, reasons := make([]bool, n), make([]string, n)
	for i := range reasons {
		up, down, volumeOK, bodyOK := false, false, false, false
		if rowClean.clear(i, span+1) && stepClean.clear(i, span) {
			high, low := highest(window(f.High, i-1, lookback)), lowest(window(f.Low, i-1, lookback))
			base := orderedSum(window(f.Volume, i-1, volPeriod)) / float64(volPeriod)
			relative, body := f.Volume[i]/base, nan
			if size := f.High[i] - f.Low[i]; size > 0 {
				body = math.Abs(f.Close[i]-f.Open[i]) / size
			}
			if finite(high, low, base, relative) && base > 0 {
				ready[i] = true
				up, down = f.Close[i] > high, f.Close[i] < low
				volumeOK, bodyOK = relative > mult, minBody <= 0 || (finite(body) && body >= minBody)
				longs[i], shorts[i] = up && volumeOK && bodyOK, down && volumeOK && bodyOK
				for k, v := range []float64{high, low, base, relative, body, flag01(longs[i]), flag01(shorts[i])} {
					c[k][i] = v
				}
			}
		}
		prevReady := i > 0 && ready[i-1]
		if prevReady {
			c[7][i], c[8][i] = flag01(longs[i-1]), flag01(shorts[i-1])
		}
		if valid[i] = ready[i] && prevReady; !valid[i] {
			start := i - span - 1
			reasons[i] = newestReason(reasonWindow{rows, start, i}, reasonWindow{steps, start + 1, i})
			if reasons[i] == "" {
				reasons[i] = "nonfinite_derived"
				if start < 0 {
					reasons[i] = "insufficient_history"
				}
			}
			continue
		}
		longEdge, shortEdge := longs[i] && !longs[i-1], shorts[i] && !shorts[i-1]
		switch {
		case longEdge && shortEdge:
			reasons[i] = "both_sides_qualified"
		case shortEdge && allowShort:
			r.Signal[i], reasons[i] = -1, "entry_short"
		case shortEdge:
			reasons[i] = "short_suppressed_spot"
		case longEdge:
			r.Signal[i], reasons[i] = 1, "entry_long"
		case longs[i] || shorts[i]:
			reasons[i] = "breakout_continuation"
		case (up || down) && !volumeOK:
			reasons[i] = "volume_below_threshold"
		case (up || down) && !bodyOK:
			reasons[i] = "body_below_threshold"
		default:
			reasons[i] = "no_breakout"
		}
	}
	return r.finish("vsb_", valid, reasons, map[string]float64{"entry_long": 1, "entry_short": -1, "no_breakout": 0, "volume_below_threshold": 2,
		"body_below_threshold": 3, "breakout_continuation": 4, "short_suppressed_spot": 5, "both_sides_qualified": 6, "insufficient_history": 10,
		"nonpositive_price": 13, "invalid_volume": 14, "inconsistent_ohlc": 15, "timestamp_order": 17, "nonfinite_derived": 18})
}

func amaHistory(p Params) int {
	return p.integer("recursion_length") + p.integer("efficiency_period") + max(p.integer("slope_span"), 1)
}

var amaCodes = map[string]float64{"entry_long": 1, "entry_short": -1, "no_cross": 0, "slope_disagrees": 2, "insufficient_history": 10,
	"missing_cadence": 11, "cadence_gap": 12, "timestamp_order": 13, "nonpositive_price": 16, "invalid_candle_geometry": 17, "invalid_volume": 18,
	"nonfinite_derived": 19}

func adaptiveMovingAverage(f *Frame, p Params) *Result {
	r, n := newResult(f.Len()), f.Len()
	e, span, length, need := p.integer("efficiency_period"), p.integer("slope_span"), p.integer("recursion_length"), amaHistory(p)
	fast, slow := p.integer("fast_period"), p.integer("slow_period")
	c := r.empty("ama_", "eval_ts_ms", "close", "prev_close", "seed_close", "efficiency", "smoothing", "value", "prev_value", "slope_ref", "slope", "interval_ms")
	for name, v := range map[string]int{"efficiency_period": e, "fast_period": fast, "slow_period": slow, "slope_span": span, "recursion_length": length, "required_history": need} {
		r.constant("ama_"+name, float64(v))
	}
	if f.IntervalMS == 0 {
		return r.holdAll("ama_", "missing_cadence", amaCodes)
	}
	r.set("ama_eval_ts_ms", f.evalTimes())
	r.constant("ama_interval_ms", float64(f.IntervalMS))
	rows, steps, derived := candleReasons(f, "invalid_volume"), stepReasons(f), make([]string, n)
	rowClean, stepClean := countReasons(rows), countReasons(steps)
	closes := maskNaN(f.Close, rows)
	moves := mapSeries(diff(closes, 1), math.Abs)
	fastRate, slowRate := 2/(float64(fast)+1), 2/(float64(slow)+1)
	efficiency, smoothing := newSeries(n, nan), newSeries(n, nan)
	for i := e; i < n; i++ {
		change, noise := math.Abs(closes[i]-closes[i-e]), orderedSum(moves[i-e+1:i+1])
		if finite(change, noise) {
			efficiency[i] = 0
			if noise > 0 {
				efficiency[i] = change / noise
			}
		}
		root := float64(efficiency[i]*(fastRate-slowRate)) + slowRate
		smoothing[i] = root * root
		if rowClean.clear(i, e+1) && stepClean.clear(i, e) && !finite(change, noise, efficiency[i], smoothing[i]) {
			derived[i] = "nonfinite_derived"
		}
	}
	derivedClean := countReasons(derived)
	average := newSeries(n, nan)
	for i := length + e - 1; i < n; i++ {
		a := closes[i-length]
		for k := i - length + 1; k <= i; k++ {
			a += float64(smoothing[k] * (closes[k] - a))
		}
		average[i] = a
	}
	valid, reasons := make([]bool, n), make([]string, n)
	for i := range reasons {
		prevAverage, ref, prevClose := at(average, i-1), at(average, i-span), at(closes, i-1)
		slope := average[i] - ref
		valid[i] = i >= need-1 && rowClean.clear(i, need) && stepClean.clear(i, need-1) && derivedClean.clear(i, span+length) &&
			finite(average[i], prevAverage, ref, slope, closes[i], prevClose)
		if !valid[i] {
			lo := i - need + 1
			reasons[i] = newestReason(reasonWindow{rows, lo, i}, reasonWindow{steps, lo + 1, i}, reasonWindow{derived, i - span - length + 1, i})
			if reasons[i] == "" {
				reasons[i] = "nonfinite_derived"
				if i < need-1 {
					reasons[i] = "insufficient_history"
				}
			}
			continue
		}
		for k, v := range []float64{closes[i], prevClose, at(closes, i-length), efficiency[i], smoothing[i], average[i], prevAverage, ref, slope} {
			c[k+1][i] = v
		}
		up, down := closes[i] > average[i] && prevClose <= prevAverage, closes[i] < average[i] && prevClose >= prevAverage
		switch {
		case up && slope > 0:
			r.Signal[i], reasons[i] = 1, "entry_long"
		case down && slope < 0:
			r.Signal[i], reasons[i] = -1, "entry_short"
		case up || down:
			reasons[i] = "slope_disagrees"
		default:
			reasons[i] = "no_cross"
		}
	}
	return r.finish("ama_", valid, reasons, amaCodes)
}

var trixCodes = map[string]float64{"entry_long": 1, "entry_short": -1, "no_cross": 0, "zero_line_disagrees": 2, "insufficient_history": 10,
	"missing_cadence": 12, "nonpositive_price": 15, "invalid_candle_geometry": 16, "timestamp_order": 17, "cadence_gap": 18,
	"invalid_denominator": 19, "nonfinite_derived": 20}

func trixMomentum(f *Frame, p Params) *Result {
	r, n := newResult(f.Len()), f.Len()
	period, signalPeriod, length := p.integer("period"), p.integer("signal_period"), p.integer("recursion_length")
	c := r.empty("trix_", "eval_ts_ms", "interval_ms", "close", "seed_close", "ema3", "ema3_base", "value", "signal_line", "diff",
		"prev_close", "prev_seed_close", "prev_ema3", "prev_ema3_base", "prev_value", "prev_signal_line", "prev_diff")
	for name, v := range map[string]int{"period": period, "signal_period": signalPeriod, "recursion_length": length, "required_history": length + 2} {
		r.constant("trix_"+name, float64(v))
	}
	ready := make([]bool, n)
	if f.IntervalMS == 0 {
		r.constant("trix_value_valid", 0)
		return r.holdAll("trix_", "missing_cadence", trixCodes)
	}
	r.set("trix_eval_ts_ms", f.evalTimes())
	r.constant("trix_interval_ms", float64(f.IntervalMS))
	rows, steps, derived := candleReasons(f, ""), stepReasons(f), make([]string, n)
	rowClean, stepClean := countReasons(rows), countReasons(steps)
	alpha, beta := 2/(float64(period)+1), 2/(float64(signalPeriod)+1)
	valid, reasons := make([]bool, n), make([]string, n)
	for i := range reasons {
		if rowClean.clear(i, length+1) && stepClean.clear(i, length) {
			seed := f.Close[i-length]
			e1, e2, e3, base, line, value := seed, seed, seed, seed, nan, nan
			badBase, broken := false, false
			for k := i - length + 1; k <= i; k++ {
				base = e3
				e1 += float64(alpha * (f.Close[k] - e1))
				e2 += float64(alpha * (e1 - e2))
				e3 += float64(alpha * (e2 - e3))
				den := base
				if !finite(base) || base == 0 {
					badBase, den = true, 1
				}
				value = 100 * (e3 - base) / den
				if k == i-length+1 {
					line = value
				} else {
					line += float64(beta * (value - line))
				}
				broken = broken || !finite(e1, e2, e3, value, line)
			}
			switch {
			case badBase:
				derived[i] = "invalid_denominator"
			case broken:
				derived[i] = "nonfinite_derived"
			default:
				ready[i] = true
				for k, v := range []float64{f.Close[i], seed, e3, base, value, line, value - line} {
					c[k+2][i] = v
				}
			}
		}
		if i > 0 && ready[i-1] {
			for k := 0; k < 7; k++ {
				c[k+9][i] = c[k+2][i-1]
			}
		}
		if valid[i] = ready[i] && i > 0 && ready[i-1]; !valid[i] {
			lo := i - length - 1
			reasons[i] = newestReason(reasonWindow{rows, lo, i}, reasonWindow{steps, lo + 1, i})
			if reasons[i] == "" && lo < 0 {
				reasons[i] = "insufficient_history"
			} else if reasons[i] == "" {
				if _, reasons[i] = lastReason(derived, i-1, i); reasons[i] == "" {
					reasons[i] = "nonfinite_derived"
				}
			}
			continue
		}
		value, gap, prevGap := c[6][i], c[8][i], c[15][i]
		up, down := gap > 0 && prevGap <= 0, gap < 0 && prevGap >= 0
		switch {
		case up && value > 0:
			r.Signal[i], reasons[i] = 1, "entry_long"
		case down && value < 0:
			r.Signal[i], reasons[i] = -1, "entry_short"
		case up || down:
			reasons[i] = "zero_line_disagrees"
		default:
			reasons[i] = "no_cross"
		}
	}
	r.set("trix_value_valid", boolSeries(n, func(i int) bool { return ready[i] }))
	return r.finish("trix_", valid, reasons, trixCodes)
}

const elderRayHorizon = 64

func elderRayPullback(f *Frame, p Params) *Result {
	r, n := newResult(f.Len()), f.Len()
	period, slopeSpan, pullback := p.integer("ema_period"), p.integer("slope_span"), p.integer("pullback_window")
	need := elderRayHorizon + slopeSpan + pullback + 1
	rows := candleReasons(f, "negative_volume")
	rowClean := countReasons(rows)
	orderBad := countBad(n, func(i int) bool { return i > 0 && f.TimeMS[i] <= f.TimeMS[i-1] })
	paceBad := countBad(n, func(i int) bool { return i > 1 && f.TimeMS[i]-f.TimeMS[i-1] != f.TimeMS[i-1]-f.TimeMS[i-2] })
	spanClear := func(i, span int) bool {
		return rowClean.clear(i, span) && orderBad.clear(i, span-1) && paceBad.clear(i, span-2)
	}
	cols := map[string][]float64{}
	for _, name := range []string{"ema", "ema_prior", "slope", "bull_power", "bear_power", "setup_side", "setup_age", "high", "low", "close", "ema_valid", "slope_valid"} {
		cols[name] = make([]float64, n)
		r.set("erp_"+name, cols[name])
	}
	r.set("erp_eval_ts_ms", f.rawTimes())
	for name, v := range map[string]int{"ema_period": period, "slope_span": slopeSpan, "pullback_window": pullback, "horizon": elderRayHorizon, "required_history": need} {
		r.constant("erp_"+name, float64(v))
	}
	closes := make([]float64, n)
	for i := range closes {
		if rows[i] == "" {
			closes[i] = f.Close[i]
			cols["high"][i], cols["low"][i], cols["close"][i] = f.High[i], f.Low[i], f.Close[i]
		}
	}
	alpha := 2 / (float64(period) + 1)
	beta := 1 - alpha
	average := make([]float64, n)
	for i := elderRayHorizon - 1; i < n; i++ {
		e := closes[i-elderRayHorizon+1]
		for _, v := range closes[i-elderRayHorizon+2 : i+1] {
			e = float64(alpha*v) + float64(beta*e)
		}
		average[i] = e
	}
	overflow := make([]bool, n)
	valid, reasons := make([]bool, n), make([]string, n)
	longRun, shortRun := 0, 0
	for i := range reasons {
		ready := spanClear(i, elderRayHorizon)
		bull, bear := cols["high"][i]-average[i], cols["low"][i]-average[i]
		prior, slope, usable := 0.0, 0.0, false
		if i >= slopeSpan {
			prior = average[i-slopeSpan]
			slope = average[i] - prior
			if ready && spanClear(i-slopeSpan, elderRayHorizon) {
				usable = finite(average[i], prior, slope, bull, bear)
				overflow[i] = !usable
			}
		}
		if ready && finite(average[i]) {
			cols["ema"][i], cols["ema_valid"][i] = average[i], 1
		}
		if usable {
			cols["ema_prior"][i], cols["slope"][i], cols["bull_power"][i], cols["bear_power"][i], cols["slope_valid"][i] = prior, slope, bull, bear, 1
		}
		rising, falling := usable && slope > 0, usable && slope < 0
		longSetup, shortSetup := rising && bear < 0, falling && bull > 0
		prevLong, prevShort := longRun, shortRun
		longRun, shortRun = cappedRun(longSetup, longRun, pullback+1), cappedRun(shortSetup, shortRun, pullback+1)
		recentOverflow := slices.Contains(overflow[max(0, i-pullback-1):i+1], true)
		cols["setup_age"][i] = -1
		if valid[i] = spanClear(i, need) && !recentOverflow; !valid[i] {
			lo := max(0, i-need+1)
			switch _, row := lastReason(rows, lo, i); {
			case row != "":
				reasons[i] = row
			case orderBad[i+1] > orderBad[min(lo+1, i+1)]:
				reasons[i] = "timestamp_order"
			case paceBad[i+1] > paceBad[min(lo+2, i+1)]:
				reasons[i] = "irregular_cadence"
			case recentOverflow:
				reasons[i] = "arithmetic_overflow"
			default:
				reasons[i] = "insufficient_history"
			}
			continue
		}
		longLive, shortLive := prevLong >= 1 && prevLong <= pullback, prevShort >= 1 && prevShort <= pullback
		setup := func(side float64, age int, reason string) {
			cols["setup_side"][i], cols["setup_age"][i], reasons[i] = side, float64(age), reason
		}
		switch {
		case rising && bear >= 0 && longLive:
			r.Signal[i] = 1
			setup(1, prevLong, "entry_long")
		case falling && bull <= 0 && shortLive:
			r.Signal[i] = -1
			setup(-1, prevShort, "entry_short")
		case longSetup && prevLong <= pullback:
			setup(1, prevLong, "pullback_long")
		case shortSetup && prevShort <= pullback:
			setup(-1, prevShort, "pullback_short")
		case prevLong > pullback || prevShort > pullback:
			reasons[i] = "setup_expired"
		case longLive || shortLive:
			reasons[i] = "trend_cleared"
		default:
			reasons[i] = "no_setup"
		}
	}
	return r.finish("erp_", valid, reasons, map[string]float64{"entry_long": 1, "entry_short": -1, "no_setup": 0, "pullback_long": 2, "pullback_short": -2,
		"setup_expired": 3, "trend_cleared": 4, "insufficient_history": 10, "nonpositive_price": 14, "invalid_candle_geometry": 15, "negative_volume": 16,
		"timestamp_order": 17, "irregular_cadence": 18, "arithmetic_overflow": 19})
}

func cappedRun(active bool, run, limit int) int {
	if !active {
		return 0
	}
	return min(run+1, limit)
}

func elderForceHistory(p Params) int {
	return max(p.integer("recursion_length")+2, p.integer("trend_period")+p.integer("slope_span")+1)
}

var elderForceCodes = map[string]float64{"entry_long": 1, "entry_short": -1, "no_cross": 0, "zero_force": 2, "trend_unconfirmed": 3,
	"volume_ineligible": 4, "insufficient_history": 10, "missing_cadence": 12, "nonpositive_price": 15, "invalid_candle_geometry": 16,
	"negative_volume": 17, "timestamp_order": 18, "cadence_gap": 19, "nonfinite_derived": 21}

func elderForcePullback(f *Frame, p Params) *Result {
	r, n := newResult(f.Len()), f.Len()
	period, trendPeriod, span, length, need := p.integer("force_period"), p.integer("trend_period"), p.integer("slope_span"), p.integer("recursion_length"), elderForceHistory(p)
	weighted := p.integer("volume_weighting") == 1
	c := r.empty("efp_", "eval_ts_ms", "interval_ms", "close", "prev_close", "volume", "prev_volume", "weight", "raw_force", "prev_raw_force", "seed_force",
		"prev_seed_force", "force", "prev_force", "trend_sma", "trend_sma_lag", "prev_trend_sma", "prev_trend_sma_lag", "uptrend", "prev_uptrend",
		"downtrend", "prev_downtrend", "cross", "volume_eligible")
	for name, v := range map[string]int{"force_period": period, "trend_period": trendPeriod, "slope_span": span, "recursion_length": length,
		"volume_weighting": int(flag01(weighted)), "required_history": need} {
		r.constant("efp_"+name, float64(v))
	}
	if f.IntervalMS == 0 {
		return r.holdAll("efp_", "missing_cadence", elderForceCodes)
	}
	r.set("efp_eval_ts_ms", f.evalTimes())
	r.constant("efp_interval_ms", float64(f.IntervalMS))
	rows, steps := f.receivedReasons(candleReasons(f, "negative_volume")), stepReasons(f)
	rowClean, stepClean := countReasons(rows), countReasons(steps)
	closes, volumes := maskNaN(f.Close, rows), maskNaN(f.Volume, rows)
	weights := volumes
	if !weighted {
		weights = maskNaN(newSeries(n, 1), rows)
	}
	raw := mulSeries(diff(closes, 1), weights)
	force := fixedLengthEMA(raw, period, length)
	trend := newSeries(n, nan)
	for i := trendPeriod - 1; i < n; i++ {
		trend[i] = orderedSum(window(closes, i, trendPeriod)) / float64(trendPeriod)
	}
	valid, reasons := make([]bool, n), make([]string, n)
	for i := range reasons {
		prevClose, prevVolume, prevForce := at(closes, i-1), at(volumes, i-1), at(force, i-1)
		lag, prevTrend, prevLag := at(trend, i-span), at(trend, i-1), at(trend, i-span-1)
		valid[i] = i >= need-1 && rowClean.clear(i, need) && stepClean.clear(i, need-1) &&
			finite(force[i], prevForce, trend[i], lag, prevTrend, prevLag, closes[i], prevClose)
		if !valid[i] {
			lo := i - need + 1
			reasons[i] = newestReason(reasonWindow{rows, lo, i}, reasonWindow{steps, lo + 1, i})
			if reasons[i] == "" {
				reasons[i] = "nonfinite_derived"
				if i < need-1 {
					reasons[i] = "insufficient_history"
				}
			}
			continue
		}
		up, prevUp := closes[i] > trend[i] && trend[i] > lag, prevClose > prevTrend && prevTrend > prevLag
		down, prevDown := closes[i] < trend[i] && trend[i] < lag, prevClose < prevTrend && prevTrend < prevLag
		crossUp, crossDown := prevForce < 0 && force[i] > 0, prevForce > 0 && force[i] < 0
		eligible := volumes[i] > 0 && prevVolume > 0
		for k, v := range []float64{closes[i], prevClose, volumes[i], prevVolume, weights[i], raw[i], at(raw, i-1), at(raw, i-length+1), at(raw, i-length),
			force[i], prevForce, trend[i], lag, prevTrend, prevLag, flag01(up), flag01(prevUp), flag01(down), flag01(prevDown),
			flag01(crossUp) - flag01(crossDown), flag01(eligible)} {
			c[k+2][i] = v
		}
		confirmed := (crossUp && up && prevUp) || (crossDown && down && prevDown)
		switch {
		case !crossUp && !crossDown && (force[i] == 0 || prevForce == 0):
			reasons[i] = "zero_force"
		case !crossUp && !crossDown:
			reasons[i] = "no_cross"
		case !confirmed:
			reasons[i] = "trend_unconfirmed"
		case !eligible:
			reasons[i] = "volume_ineligible"
		case crossUp:
			r.Signal[i], reasons[i] = 1, "entry_long"
		default:
			r.Signal[i], reasons[i] = -1, "entry_short"
		}
	}
	return r.finish("efp_", valid, reasons, elderForceCodes)
}

const (
	hourMS = int64(3_600_000)
	dayMS  = 24 * hourMS
)

func validateDualThrust(p Params) error {
	lookback, hour, interval := int64(p.integer("lookback_sessions")), int64(p.integer("session_start_hour")), int64(p.integer("expected_interval_ms"))
	if dayMS%interval != 0 {
		return fmt.Errorf("expected_interval_ms=%d must divide a 24-hour UTC day (%d ms) exactly", interval, dayMS)
	}
	if hour*hourMS%interval != 0 {
		return fmt.Errorf("session_start_hour=%d is not on the %d ms candle grid", hour, interval)
	}
	if bars := (lookback + 1) * (dayMS / interval); bars > 200 {
		return fmt.Errorf("(lookback_sessions + 1) x bars per session = %d exceeds the 200-bar check window", bars)
	}
	return nil
}

func dualThrust(f *Frame, p Params) *Result {
	r, n := newResult(f.Len()), f.Len()
	lookback, hour, interval := p.integer("lookback_sessions"), int64(p.integer("session_start_hour")), int64(p.integer("expected_interval_ms"))
	kLong, kShort := p.num("k_long"), p.num("k_short")
	c := r.empty("dt_", "eval_ts_ms", "session_open_ms", "bar_in_session", "hh", "lc", "hc", "ll", "range", "anchor", "upper", "lower", "long_consumed", "short_consumed",
		"open", "high", "low", "close")
	for name, v := range map[string]float64{"lookback_sessions": float64(lookback), "k_long": kLong, "k_short": kShort, "session_start_hour": float64(hour), "interval_ms": float64(interval)} {
		r.constant("dt_"+name, v)
	}
	codes := map[string]float64{"entry_long": 1, "entry_short": -1, "inside_range": 0, "threshold_equal": 2, "long_consumed": 3, "short_consumed": 4,
		"insufficient_history": 10, "duplicate_timestamp": 12, "cadence_gap": 14, "grid_misaligned": 15, "nonpositive_price": 17,
		"inconsistent_candle": 18, "zero_range": 19, "nonfinite_derived": 20, "timing_contradiction": 23, "undeclared_timing": 24}
	if f.IntervalMS != 0 && f.IntervalMS != interval {
		return r.holdAll("dt_", "timing_contradiction", codes)
	}
	if f.TimestampKind == "" && f.NoTimeZone {
		return r.holdAll("dt_", "undeclared_timing", codes)
	}
	opens := make([]int64, n)
	rows := reasonSeries(n, func(i int) string {
		opens[i] = f.TimeMS[i]
		if f.TimestampKind == TimestampNativeClose || (f.TimestampKind == "" && floorMod(opens[i], interval) == interval-1) {
			opens[i] += 1 - interval
		}
		switch {
		case floorMod(opens[i], interval) != 0:
			opens[i] = f.TimeMS[i]
			if f.TimestampKind == TimestampNativeClose {
				opens[i] += 1 - interval
			}
			return "grid_misaligned"
		case nonpositivePrice(f, i):
			return "nonpositive_price"
		case badOHLC(f, i):
			return "inconsistent_candle"
		}
		return ""
	})
	steps := reasonSeries(n, func(i int) string {
		switch {
		case i == 0 || opens[i]-opens[i-1] == interval:
			return ""
		case opens[i] == opens[i-1]:
			return "duplicate_timestamp"
		}
		return "cadence_gap"
	})
	perSession := int(dayMS / interval)
	history := lookback * perSession
	longs, shorts := make(badCounts, n+1), make(badCounts, n+1)
	valid, reasons := make([]bool, n), make([]string, n)
	for i := range reasons {
		longs[i+1], shorts[i+1] = longs[i], shorts[i]
		c[0][i], c[13][i], c[14][i], c[15][i], c[16][i] = float64(opens[i]), f.Open[i], f.High[i], f.Low[i], f.Close[i]
		bar := 0
		if rows[i] == "" {
			bar = int(floorMod(opens[i]-hour*hourMS, dayMS) / interval)
			c[1][i], c[2][i] = float64(opens[i]-int64(bar)*interval), float64(bar)
		}
		first := i - bar
		from := first - history
		lo := max(from, 0)
		rowAt, rowReason := lastReason(rows, lo, i)
		stepAt, stepReason := lastReason(steps, lo, i)
		if rows[i] != "" || from < 0 || rowAt >= from || stepAt > from {
			switch {
			case rows[i] != "":
				reasons[i] = rows[i]
			case rowAt >= lo && (stepAt <= lo || rowAt >= stepAt):
				reasons[i] = rowReason
			case stepAt > lo:
				reasons[i] = stepReason
			default:
				reasons[i] = "insufficient_history"
			}
			continue
		}
		high, low := highest(f.High[from:first]), lowest(f.Low[from:first])
		closeHigh, closeLow := math.Inf(-1), math.Inf(1)
		for s := 0; s < lookback; s++ {
			v := f.Close[first-1-s*perSession]
			closeHigh, closeLow = math.Max(closeHigh, v), math.Min(closeLow, v)
		}
		size := math.Max(high-closeLow, closeHigh-low)
		anchor := f.Open[first]
		upper, lower := anchor+float64(kLong*size), anchor-float64(kShort*size)
		for k, v := range []float64{high, closeLow, closeHigh, low, size, anchor, upper, lower} {
			c[k+3][i] = v
		}
		if !finite(size, upper, lower) {
			reasons[i] = "nonfinite_derived"
			continue
		}
		if size == 0 {
			reasons[i] = "zero_range"
			continue
		}
		valid[i] = true
		price := f.Close[i]
		if price > upper {
			longs[i+1]++
		}
		if price < lower {
			shorts[i+1]++
		}
		longCount, shortCount := longs[i+1]-longs[first], shorts[i+1]-shorts[first]
		c[11][i], c[12][i] = flag01(longCount > 0), flag01(shortCount > 0)
		switch {
		case price < lower && shortCount == 1:
			r.Signal[i], reasons[i] = -1, "entry_short"
		case price > upper && longCount == 1:
			r.Signal[i], reasons[i] = 1, "entry_long"
		case price < lower:
			reasons[i] = "short_consumed"
		case price > upper:
			reasons[i] = "long_consumed"
		case price == upper || price == lower:
			reasons[i] = "threshold_equal"
		default:
			reasons[i] = "inside_range"
		}
	}
	return r.finish("dt_", valid, reasons, codes)
}

func floorMod(a, b int64) int64 { return a - floorDiv(a, b)*b }
