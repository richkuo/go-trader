package strategyengine

import (
	"fmt"
	"math"
)

func init() {
	registerOpen("camarilla_pivot_reversal", openStrategy{run: camarillaReversal, validate: func(p Params) error {
		switch p.integer("expected_interval_ms") {
		case 900_000, 1_800_000, 3_600_000, 7_200_000, 14_400_000, 28_800_000, 43_200_000:
			return nil
		}
		return fmt.Errorf("expected_interval_ms=%v is not a supported interval", p["expected_interval_ms"])
	}})
	registerOpen("calendar_conditioned_entry", openStrategy{run: calendarEntry, validate: func(p Params) error {
		p.integer("training_bars")
		p.integer("holding_bars")
		p.integer("refit_bars")
		p.integer("min_effective_obs")
		interval := int64(p.integer("expected_interval_ms"))
		for _, d := range fixedDurations {
			if d.ms == interval {
				return nil
			}
		}
		return fmt.Errorf("expected_interval_ms=%d is not a supported interval", interval)
	}})
}

// openTimes gives the open time of each row, or the reason that the caller did not declare the expected timing.
func (f *Frame) openTimes(interval int64) ([]int64, string) {
	switch {
	case f.IntervalMS == 0 || f.TimestampKind == "":
		return nil, "undeclared_timing"
	case f.IntervalMS != interval:
		return nil, "timing_contradiction"
	}
	out := make([]int64, f.Len())
	for i, ms := range f.TimeMS {
		out[i] = ms
		if f.TimestampKind == TimestampNativeClose {
			out[i] = ms - interval + 1
		}
	}
	return out, ""
}

func gridReasons(f *Frame, opens []int64, interval int64) (rows, edges []string) {
	received := f.receivedReasons(make([]string, f.Len()))
	rows = reasonSeries(f.Len(), func(i int) string {
		switch {
		case floorMod(opens[i], interval) != 0:
			return "grid_misaligned"
		case received[i] != "":
			return "received_out_of_order"
		case nonpositivePrice(f, i):
			return "nonpositive_price"
		case badOHLC(f, i):
			return "inconsistent_candle"
		}
		return ""
	})
	edges = reasonSeries(f.Len(), func(i int) string {
		switch {
		case i == 0 || opens[i]-opens[i-1] == interval:
			return ""
		case opens[i] == opens[i-1]:
			return "duplicate_timestamp"
		}
		return "cadence_gap"
	})
	return rows, edges
}

var camarillaCodes = map[string]float64{"entry_long": 1, "entry_short": -1, "no_cross": 0, "level_equal": 2, "long_opposite_jump": 3, "short_opposite_jump": 4,
	"long_outer_breach": 5, "short_outer_breach": 6, "first_bar_of_day": 7, "insufficient_history": 10, "duplicate_timestamp": 12, "received_out_of_order": 14,
	"cadence_gap": 15, "grid_misaligned": 16, "nonpositive_price": 18, "inconsistent_candle": 19, "prior_day_missing": 20, "prior_day_incomplete": 21, "zero_range": 22,
	"nonfinite_derived": 23, "undeclared_timing": 26, "timing_contradiction": 27,
	"decision_time_missing": 28, "decision_bar_stale": 29, "decision_bar_future": 30, "decision_boundary_mismatch": 31}

// daySegment is one run of rows of the same UTC day. day is -1 for a row without a usable time.
type daySegment struct {
	first, count, lastBad int
	day                   int64
	high, low             float64
	clean                 bool
}

func camarillaReversal(f *Frame, p Params) *Result {
	r, n := newResult(f.Len()), f.Len()
	interval := int64(p.integer("expected_interval_ms"))
	perDay := int(dayMS / interval)
	names := []string{"eval_ts_ms", "day_open_ms", "bar_in_day", "prior_day_open_ms", "prior_high", "prior_low", "prior_close", "range", "s3", "r3", "s4", "r4"}
	c := r.empty("cpr_", names...)
	r.constant("cpr_interval_ms", float64(interval))
	opens, hold := f.openTimes(interval)
	if hold != "" {
		r.empty("cpr_", "prev_ts_ms", "prev_close", "close", "prev_low", "low", "prev_high", "high", "decision_cutoff_ms", "decision_boundary_ms")
		return r.holdAll("cpr_", hold, camarillaCodes)
	}
	rows, edges := gridReasons(f, opens, interval)
	timed := func(i int) bool { return rows[i] != "grid_misaligned" && rows[i] != "received_out_of_order" }
	var segments []daySegment
	valid, reasons := make([]bool, n), make([]string, n)
	for i := range reasons {
		c[0][i] = float64(opens[i])
		day := int64(-1)
		if timed(i) {
			day = floorDiv(opens[i], dayMS)
			c[1][i], c[2][i] = float64(day*dayMS), float64(floorMod(opens[i], dayMS)/interval)
		}
		if k := len(segments) - 1; k < 0 || !timed(i) || edges[i] == "duplicate_timestamp" || day != segments[k].day {
			segments = append(segments, daySegment{first: i, day: day, lastBad: -1, high: math.Inf(-1), low: math.Inf(1), clean: timed(i) && edges[i] != "duplicate_timestamp"})
		}
		k := len(segments) - 1
		s := &segments[k]
		s.count++
		if rows[i] != "" {
			s.lastBad = i
		} else {
			s.high, s.low = math.Max(s.high, f.High[i]), math.Min(s.low, f.Low[i])
		}
		var prior *daySegment
		if k > 0 {
			prior = &segments[k-1]
		}
		if rows[i] != "" || i == 0 || i == s.first || edges[i] != "" || rows[i-1] != "" || !s.clean || prior == nil ||
			prior.day != day-1 || prior.count != perDay || prior.lastBad >= 0 || !prior.clean {
			reasons[i] = camarillaHold(i, rows, edges, opens, interval, segments, perDay)
			continue
		}
		last := f.Close[s.first-1]
		size := prior.high - prior.low
		inner, outer := float64(1.1*size)/4, float64(1.1*size)/2
		levels := []float64{prior.high, prior.low, last, size, last - inner, last + inner, last - outer, last + outer}
		c[3][i] = c[1][i] - float64(dayMS)
		for j, v := range levels {
			c[4+j][i] = v
		}
		if !finite(levels[3:]...) {
			reasons[i] = "nonfinite_derived"
			continue
		}
		if size <= 0 {
			reasons[i] = "zero_range"
			continue
		}
		valid[i] = true
		s3, r3, s4, r4 := levels[4], levels[5], levels[6], levels[7]
		before, price := f.Close[i-1], f.Close[i]
		switch {
		case before >= r3 && price < r3:
			switch {
			case !(price > s3):
				reasons[i] = "short_opposite_jump"
			case !(f.High[i-1] < r4 && f.High[i] < r4):
				reasons[i] = "short_outer_breach"
			default:
				r.Signal[i], reasons[i] = -1, "entry_short"
			}
		case before <= s3 && price > s3:
			switch {
			case !(price < r3):
				reasons[i] = "long_opposite_jump"
			case !(f.Low[i-1] > s4 && f.Low[i] > s4):
				reasons[i] = "long_outer_breach"
			default:
				r.Signal[i], reasons[i] = 1, "entry_long"
			}
		case before <= s3 && price == s3, before >= r3 && price == r3:
			reasons[i] = "level_equal"
		default:
			reasons[i] = "no_cross"
		}
	}
	r.set("cpr_prev_ts_ms", shift(c[0], 1))
	for name, s := range map[string][]float64{"close": f.Close, "low": f.Low, "high": f.High} {
		r.set("cpr_"+name, s)
		r.set("cpr_prev_"+name, shift(s, 1))
	}
	r.decisionHold("cpr_", f, valid, reasons)
	return r.finish("cpr_", valid, reasons, camarillaCodes)
}

// camarillaHold is _hold_reason of camarilla_pivot_reversal.py for the newest segment.
func camarillaHold(i int, rows, edges []string, opens []int64, interval int64, segments []daySegment, perDay int) string {
	s := segments[len(segments)-1]
	switch {
	case rows[i] != "":
		return rows[i]
	case i == 0:
		return "insufficient_history"
	case edges[i] != "":
		return edges[i]
	case rows[i-1] == "grid_misaligned" || rows[i-1] == "received_out_of_order":
		return rows[i-1]
	case floorDiv(opens[i-1], dayMS) != s.day:
		return "first_bar_of_day"
	case rows[i-1] != "":
		return rows[i-1]
	case s.first == i:
		return "first_bar_of_day"
	case !s.clean:
		return edges[s.first]
	case len(segments) == 1:
		return "insufficient_history"
	}
	prior := segments[len(segments)-2]
	switch {
	case prior.day < 0:
		return rows[prior.first]
	case prior.day != s.day-1:
		return "prior_day_missing"
	case prior.lastBad >= 0:
		return rows[prior.lastBad]
	case !prior.clean:
		return edges[prior.first]
	case prior.count != perDay:
		before := prior.first - 1
		if before >= 0 && rows[before] != "" && floorDiv(opens[before], dayMS) == s.day-1 {
			return rows[before]
		}
		if before < 0 && floorMod(opens[prior.first], dayMS) >= interval {
			return "insufficient_history"
		}
	}
	return "prior_day_incomplete"
}

const (
	weekMS       = 7 * dayMS
	mondayMS     = 345_600_000
	calendarSize = 7 * 24
)

var calendarCodes = map[string]float64{"entry_long": 1, "entry_short": -1, "below_threshold": 0, "direction_tie": 2, "empty_cell": 3, "insufficient_effective_obs": 4,
	"no_uncertainty_estimate": 5, "nonfinite_statistic": 6, "insufficient_history": 10, "duplicate_timestamp": 12, "received_out_of_order": 14, "cadence_gap": 15,
	"grid_misaligned": 16, "nonpositive_price": 18, "inconsistent_candle": 19, "history_duplicate_timestamp": 22, "history_received_out_of_order": 24,
	"history_cadence_gap": 25, "history_grid_misaligned": 26, "history_nonpositive_price": 28, "history_inconsistent_candle": 29, "undeclared_timing": 42,
	"timing_contradiction": 43, "decision_time_missing": 44, "decision_bar_stale": 45, "decision_bar_future": 46, "decision_boundary_mismatch": 47}

// inverseNormal is the inverse of the standard normal distribution, with the steps of NormalDist.inv_cdf of Python.
func inverseNormal(p float64) float64 {
	poly := func(x float64, coefficients ...float64) float64 {
		out := coefficients[0]
		for _, c := range coefficients[1:] {
			out = float64(out*x) + c
		}
		return out
	}
	q := p - 0.5
	if math.Abs(q) <= 0.425 {
		r := 0.180625 - float64(q*q)
		return poly(r, 2.5090809287301226727e+3, 3.3430575583588128105e+4, 6.7265770927008700853e+4, 4.5921953931549871457e+4, 1.3731693765509461125e+4,
			1.9715909503065514427e+3, 1.3314166789178437745e+2, 3.3871328727963666080e+0) * q /
			poly(r, 5.2264952788528545610e+3, 2.8729085735721942674e+4, 3.9307895800092710610e+4, 2.1213794301586595867e+4, 5.3941960214247511077e+3,
				6.8718700749205790830e+2, 4.2313330701600911252e+1, 1.0)
	}
	r := p
	if q > 0 {
		r = 1 - p
	}
	r = math.Sqrt(-math.Log(r))
	var x float64
	if r <= 5 {
		r -= 1.6
		x = poly(r, 7.74545014278341407640e-4, 2.27238449892691845833e-2, 2.41780725177450611770e-1, 1.27045825245236838258e+0, 3.64784832476320460504e+0,
			5.76949722146069140550e+0, 4.63033784615654529590e+0, 1.42343711074968357734e+0) /
			poly(r, 1.05075007164441684324e-9, 5.47593808499534494600e-4, 1.51986665636164571966e-2, 1.48103976427480074590e-1, 6.89767334985100004550e-1,
				1.67638483018380384940e+0, 2.05319162663775882187e+0, 1.0)
	} else {
		r -= 5
		x = poly(r, 2.01033439929228813265e-7, 2.71155556874348757815e-5, 1.24266094738807843860e-3, 2.65321895265761230930e-2, 2.96560571828504891230e-1,
			1.78482653991729133580e+0, 5.46378491116411436990e+0, 6.65790464350110377720e+0) /
			poly(r, 2.04426310338993978564e-15, 1.42151175831644588870e-7, 1.84631831751005468180e-5, 7.86869131145613259100e-4, 1.48753612908506148525e-2,
				1.36929880922735805310e-1, 5.99832206555887937690e-1, 1.0)
	}
	if q < 0 {
		return -x
	}
	return x
}

func calendarCell(open int64) int {
	since := open - mondayMS
	return int(floorMod(floorDiv(since, dayMS), 7)*24 + floorMod(since, dayMS)/hourMS)
}

type calendarStat struct {
	mean, longNet, shortNet, longBound, shortBound, raw, weeks, effective, stderr, decision float64
	reason                                                                                  string
}

type calendarFit struct {
	training, holding, lag int
	z, cost, least         float64
}

// cell fits one hour of the week from the labels of the training rows that end at row last.
func (fit calendarFit) cell(f *Frame, opens []int64, last, cell int) calendarStat {
	first := last - fit.training + 1
	start, end := floorDiv(opens[first]-mondayMS, weekMS), floorDiv(opens[last-fit.holding]-mondayMS, weekMS)
	sums, counts := make([]float64, end-start+1), make([]float64, end-start+1)
	s := calendarStat{}
	for i := first; i <= last-fit.holding; i++ {
		if calendarCell(opens[i]) == cell {
			week := floorDiv(opens[i]-mondayMS, weekMS) - start
			sums[week] += f.Open[i+fit.holding]/f.Open[i] - 1
			counts[week]++
			s.raw++
		}
	}
	total := 0.0
	for k, count := range counts {
		if count > 0 {
			sums[k] /= count
			total += sums[k]
			s.weeks++
		}
	}
	if s.weeks == 0 {
		return calendarStat{mean: nan, longNet: nan, shortNet: nan, longBound: nan, shortBound: nan, stderr: nan, reason: "empty_cell"}
	}
	s.mean = total / s.weeks
	variance := 0.0
	for k, count := range counts {
		if count > 0 {
			variance += float64((sums[k] - s.mean) * (sums[k] - s.mean))
		}
	}
	variance /= s.weeks
	long := variance
	for lag := 1; lag <= fit.lag && lag < len(counts); lag++ {
		shared := 0.0
		for k := lag; k < len(counts); k++ {
			if counts[k] > 0 && counts[k-lag] > 0 {
				shared += float64((sums[k] - s.mean) * (sums[k-lag] - s.mean))
			}
		}
		long += float64(2 * (1 - float64(lag)/(float64(fit.lag)+1)) * (shared / s.weeks))
	}
	used := math.Max(long, variance)
	if used > 0 {
		s.effective = s.weeks * variance / used
	}
	s.stderr = math.Sqrt(used * okValue(s.weeks > 1, s.weeks/(s.weeks-1)) / s.weeks)
	s.longNet, s.shortNet = s.mean-fit.cost, -s.mean-fit.cost
	s.longBound, s.shortBound = s.longNet-float64(fit.z*s.stderr), s.shortNet-float64(fit.z*s.stderr)
	switch {
	case !(s.stderr > 0):
		s.reason = "no_uncertainty_estimate"
	case !finite(s.longBound, s.shortBound, s.stderr, s.effective):
		s.reason = "nonfinite_statistic"
	case s.effective < fit.least:
		s.reason = "insufficient_effective_obs"
	case s.longBound > 0 && s.longBound > s.shortBound:
		s.decision, s.reason = 1, "entry_long"
	case s.shortBound > 0 && s.shortBound > s.longBound:
		s.decision, s.reason = -1, "entry_short"
	case s.longBound > 0:
		s.reason = "direction_tie"
	default:
		s.reason = "below_threshold"
	}
	return s
}

func calendarEntry(f *Frame, p Params) *Result {
	r, n := newResult(f.Len()), f.Len()
	interval, refit := int64(p.integer("expected_interval_ms")), int64(p.integer("refit_bars"))
	fit := calendarFit{training: p.integer("training_bars"), holding: p.integer("holding_bars"), cost: p.num("cost_hurdle"), least: float64(p.integer("min_effective_obs"))}
	fit.lag = max(1, int(math.Ceil(float64(int64(fit.holding)*interval)/float64(weekMS))))
	alpha := (1 - p.num("confidence")) / (2 * calendarSize)
	fit.z = inverseNormal(1 - alpha)
	c := r.empty("cce_", "eval_ts_ms", "next_open_ms", "next_cell", "next_weekday", "next_hour", "history_bars", "required_bars", "refit_boundary_ms",
		"refit_bar_open_ms", "training_first_open_ms", "gross_mean", "long_net_edge", "short_net_edge", "long_lower_bound", "short_lower_bound", "raw_obs", "weekly_obs",
		"effective_obs", "std_error", "cell_decision")
	fixed := r.empty("cce_", "family_size", "corrected_z", "corrected_alpha", "nw_lag")
	r.constant("cce_interval_ms", float64(interval))
	opens, hold := f.openTimes(interval)
	if hold != "" {
		r.empty("cce_", "decision_cutoff_ms", "decision_boundary_ms")
		return r.holdAll("cce_", hold, calendarCodes)
	}
	for k, v := range []float64{2 * calendarSize, fit.z, alpha, float64(fit.lag)} {
		copy(fixed[k], newSeries(n, v))
	}
	rows, edges := gridReasons(f, opens, interval)
	valid, reasons := make([]bool, n), make([]string, n)
	broken := 0
	for i := range reasons {
		if rows[i] != "" || edges[i] != "" {
			broken = i
		}
		next := opens[i] + interval
		cell := calendarCell(next)
		for k, v := range []float64{float64(opens[i]), float64(next), float64(cell), float64(cell / 24), float64(cell % 24)} {
			c[k][i] = v
		}
		if rows[i] != "" {
			reasons[i] = rows[i]
			continue
		}
		boundary := mondayMS + floorDiv(next-mondayMS, refit*interval)*refit*interval
		behind := int((next - boundary) / interval)
		start := broken
		if rows[broken] != "" {
			start++
		}
		c[5][i], c[6][i], c[7][i] = float64(i-start+1), float64(fit.training+behind), float64(boundary)
		if i-start+1 < fit.training+behind {
			switch {
			case broken == 0 && rows[0] == "":
				reasons[i] = "insufficient_history"
			case broken == i:
				reasons[i] = edges[i]
			case rows[broken] != "":
				reasons[i] = "history_" + rows[broken]
			default:
				reasons[i] = "history_" + edges[broken]
			}
			continue
		}
		last := i - behind
		s := fit.cell(f, opens, last, cell)
		for k, v := range []float64{float64(opens[last]), float64(opens[last-fit.training+1]), s.mean, s.longNet, s.shortNet, s.longBound, s.shortBound, s.raw, s.weeks,
			s.effective, s.stderr, s.decision} {
			c[8+k][i] = v
		}
		valid[i], r.Signal[i], reasons[i] = true, s.decision, s.reason
	}
	r.decisionHold("cce_", f, valid, reasons)
	return r.finish("cce_", valid, reasons, calendarCodes)
}
