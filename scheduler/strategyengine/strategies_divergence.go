package strategyengine

import (
	"math"
	"sort"
)

const (
	setupNone     = 0.0
	setupEmitted  = 1.0
	setupArmed    = 2.0
	setupAwaiting = 3.0
)

// pivotSetup is one confirmed pivot with the earlier pivot that it is compared to.
type pivotSetup struct {
	pivot, confirm, prior, emit    int
	armed                          bool
	state                          float64
	signed, abs, divergence, price float64
}

// strictPivots returns the rows that are better than each other row of their span. Each row of the span must be clean.
func strictPivots(s []float64, clean badCounts, left, right int, better func(v, other float64) bool) []int {
	var out []int
	for i := left; i < len(s)-right; i++ {
		if !clean.clear(i+right, left+right+1) {
			continue
		}
		strict := true
		for j := i - left; j <= i+right && strict; j++ {
			strict = j == i || better(s[i], s[j])
		}
		if strict {
			out = append(out, i)
		}
	}
	return out
}

type pivotRules struct {
	right, minSeparation, maxSeparation, expiry int
	consumed                                    float64
}

// setups pairs each pivot with the nearest earlier pivot in reach. judge decides whether a pair arms; hit is the entry condition of a later row.
// An entry after the next setup confirms has no effect, because each shows only the newest setup.
func (rules pivotRules) setups(n int, pivots []int, noPair float64, judge func(s *pivotSetup), hit func(s *pivotSetup, i int) bool) []pivotSetup {
	out := make([]pivotSetup, len(pivots))
	for k, pivot := range pivots {
		s := &out[k]
		*s = pivotSetup{pivot: pivot, confirm: pivot + rules.right, prior: -1, emit: -1, state: noPair, signed: nan, abs: nan, divergence: nan, price: nan}
		if j := sort.SearchInts(pivots, pivot-rules.minSeparation+1) - 1; j >= 0 && pivots[j] >= pivot-rules.maxSeparation {
			s.prior = pivots[j]
			judge(s)
		}
		if !s.armed {
			continue
		}
		for i := s.confirm + 1; i <= min(s.confirm+rules.expiry, n-1); i++ {
			if hit(s, i) {
				s.emit = i
				break
			}
		}
	}
	return out
}

func (rules pivotRules) stateAt(s *pivotSetup, i int) float64 {
	switch {
	case !s.armed:
		return s.state
	case s.emit == i:
		return setupEmitted
	case s.emit >= 0 && s.emit < i:
		return rules.consumed
	case i == s.confirm:
		return setupArmed
	}
	return setupAwaiting
}

// each calls visit for every row that the newest confirmed setup still covers.
func (rules pivotRules) each(n int, setups []pivotSetup, visit func(s *pivotSetup, i int)) {
	k := -1
	for i := 0; i < n; i++ {
		for k+1 < len(setups) && setups[k+1].confirm <= i {
			k++
		}
		if k >= 0 && i-setups[k].confirm <= rules.expiry {
			visit(&setups[k], i)
		}
	}
}

func newPivotRules(p Params, consumed float64) (rules pivotRules, left int) {
	return pivotRules{right: p.integer("right_span"), minSeparation: p.integer("min_separation"), maxSeparation: p.integer("max_separation"),
		expiry: p.integer("setup_expiry"), consumed: consumed}, p.integer("left_span")
}

func above(v, other float64) bool { return v > other }
func below(v, other float64) bool { return v < other }

func volumeDivergenceHistory(p Params) int {
	return p.integer("left_span") + p.integer("max_separation") + p.integer("right_span") + p.integer("setup_expiry") + 1
}

const (
	obvNoPair          = 5.0
	obvNoDivergence    = 6.0
	obvNotConfirmed    = 7.0
	obvZeroVolume      = 8.0
	obvConsumed        = 9.0
	obvUnobservable    = 19.0
	klingerConsumed    = 4.0
	klingerNoPair      = 6.0
	klingerNoDiverge   = 7.0
	klingerNoOscillate = 9.0
)

func boundedSums(segment []float64) (signed, abs, divergence float64) {
	scale := 0.0
	for _, v := range segment {
		scale = math.Max(scale, math.Abs(v))
	}
	if !(scale > 0) {
		return 0, 0, nan
	}
	scaled, sizes := make([]float64, len(segment)), make([]float64, len(segment))
	for i, v := range segment {
		scaled[i] = v / scale
		sizes[i] = math.Abs(scaled[i])
	}
	signed, abs = exactSum(scaled), exactSum(sizes)
	divergence = signed / abs
	signed, abs = signed*scale, abs*scale
	return okValue(finite(signed), signed), okValue(finite(abs), abs), divergence
}

func volumeDivergence(f *Frame, p Params) *Result {
	r, n := newResult(f.Len()), f.Len()
	rules, left := newPivotRules(p, obvConsumed)
	threshold, volumeTest, need := p.num("volume_threshold"), p.boolean("volume_test"), volumeDivergenceHistory(p)
	rows := reasonSeries(n, func(i int) string {
		switch {
		case nonpositivePrice(f, i):
			return "invalid_price"
		case badOHLC(f, i):
			return "inconsistent_ohlc"
		case f.Volume[i] < 0:
			return "invalid_volume"
		}
		return ""
	})
	clean, pace := countReasons(rows), paceChanges(f)
	order := countBad(n, func(i int) bool { return outOfOrder(f, i) })
	flow, counted, segment := newSeries(n, nan), make([]float64, n), make([]int64, n)
	id := int64(0)
	for i := range flow {
		linked := i > 0 && rows[i-1] == ""
		if i > 0 {
			flow[i] = 0
			if f.Close[i] > f.Close[i-1] {
				flow[i] = f.Volume[i]
			} else if f.Close[i] < f.Close[i-1] {
				flow[i] = -f.Volume[i]
			}
		}
		if rows[i] == "" && linked {
			counted[i] = flow[i]
		} else if rows[i] == "" {
			id++
		}
		segment[i] = id
	}
	obv := groupCumSum(counted, segment)
	for i := range obv {
		if rows[i] != "" || !finite(obv[i]) {
			obv[i] = nan
		}
	}
	r.set("obv", obv)
	times := f.rawTimes()
	side := func(name string, extremes []float64, long bool) (state, failure []float64) {
		better, beyond, reach, extreme := above, below, f.Low, lowest
		if long {
			better, beyond, reach, extreme = below, above, f.High, highest
		}
		setups := rules.setups(n, strictPivots(extremes, clean, left, rules.right, better), obvNoPair, func(s *pivotSetup) {
			if !clean.clear(s.pivot, s.pivot-s.prior+1) {
				s.state = obvUnobservable
				return
			}
			s.signed, s.abs, s.divergence = boundedSums(flow[s.prior+1 : s.pivot+1])
			switch {
			case !better(extremes[s.pivot], extremes[s.prior]):
				s.state = obvNoDivergence
			case isNaN(s.divergence):
				s.state = obvZeroVolume
			case volumeTest && !(long && s.divergence > threshold || !long && s.divergence < -threshold):
				s.state = obvNotConfirmed
			default:
				s.armed, s.price = true, extreme(reach[s.pivot:s.confirm+1])
			}
		}, func(s *pivotSetup, i int) bool { return beyond(f.Close[i], s.price) })
		state, failure = make([]float64, n), make([]float64, n)
		r.set("obvd_"+name+"_state", state)
		c := r.empty("obvd_"+name+"_", "pivot1_ts_ms", "pivot1_price", "obv1", "pivot2_ts_ms", "pivot2_price", "obv2", "signed_sum", "abs_sum", "divergence", "reclaim",
			"confirm_ts_ms", "expiry_ts_ms")
		rules.each(n, setups, func(s *pivotSetup, i int) {
			state[i] = rules.stateAt(s, i)
			if !s.armed && i == s.confirm && s.state != obvUnobservable {
				failure[i] = s.state
			}
			if s.prior >= 0 {
				c[0][i], c[1][i], c[2][i] = times[s.prior], extremes[s.prior], obv[s.prior]
			}
			pace := times[max(i, 1)] - times[max(i, 1)-1]
			for k, v := range []float64{times[s.pivot], extremes[s.pivot], obv[s.pivot], s.signed, s.abs, s.divergence, s.price, times[s.confirm],
				times[s.confirm] + float64(float64(rules.expiry)*pace)} {
				c[k+3][i] = v
			}
		})
		return state, failure
	}
	longState, longFailure := side("long", f.Low, true)
	shortState, shortFailure := side("short", f.High, false)
	start := r.empty("obvd_", "support_start_ts_ms")[0]
	failures := map[float64]string{obvNoPair: "no_pivot_pair", obvNoDivergence: "no_price_divergence", obvNotConfirmed: "volume_not_confirmed", obvZeroVolume: "zero_volume_span"}
	valid, reasons := make([]bool, n), make([]string, n)
	for i := range reasons {
		if i >= need-1 {
			start[i] = times[i-need+1]
		}
		if valid[i] = clean.clear(i, need) && order.clear(i, need-1) && pace.clear(i, need-2); !valid[i] {
			lo := max(0, i-need+1)
			_, reasons[i] = lastReason(rows, lo, i)
			switch {
			case reasons[i] != "":
			case order[i+1] != order[lo+1]:
				reasons[i] = "timestamp_order"
			case i > lo && pace[i+1] != pace[lo+2]:
				reasons[i] = "cadence_gap"
			default:
				reasons[i] = "insufficient_history"
			}
			continue
		}
		long, short := longState[i], shortState[i]
		switch {
		case long == setupEmitted && short == setupEmitted:
			reasons[i] = "opposite_events"
		case long == setupEmitted:
			r.Signal[i], reasons[i] = 1, "entry_long"
		case short == setupEmitted:
			r.Signal[i], reasons[i] = -1, "entry_short"
		case long == setupArmed || short == setupArmed:
			reasons[i] = "setup_armed"
		case long == setupAwaiting || short == setupAwaiting:
			reasons[i] = "awaiting_reclaim"
		case longFailure[i] != 0:
			reasons[i] = failures[longFailure[i]]
		case shortFailure[i] != 0:
			reasons[i] = failures[shortFailure[i]]
		default:
			reasons[i] = "no_setup"
		}
	}
	r.constant("obvd_support_bars", float64(need))
	r.constant("obvd_volume_test", flag01(volumeTest))
	r.set("obvd_eval_ts_ms", times)
	return r.finish("obvd_", valid, reasons, map[string]float64{"entry_long": 1, "entry_short": -1, "no_setup": 0, "setup_armed": 2, "awaiting_reclaim": 3, "opposite_events": 4,
		"no_pivot_pair": 5, "no_price_divergence": 6, "volume_not_confirmed": 7, "zero_volume_span": 8, "insufficient_history": 10, "invalid_price": 12, "inconsistent_ohlc": 13,
		"timestamp_order": 14, "cadence_gap": 15, "invalid_volume": 16})
}

var klingerCodes = map[string]float64{"entry_long": 1, "entry_short": -1, "no_setup": 0, "setup_armed": 2, "awaiting_cross": 3, "setup_consumed": 4, "opposite_events": 5,
	"no_pivot_pair": 6, "no_divergence": 7, "insufficient_history": 10, "missing_cadence": 12, "nonpositive_price": 15, "invalid_candle_geometry": 16, "negative_volume": 17,
	"timestamp_order": 18, "cadence_gap": 19, "zero_cm": 20, "nonfinite_derived": 21,
	"decision_time_missing": 22, "decision_bar_stale": 23, "decision_bar_future": 24, "decision_boundary_mismatch": 25}

var klingerSideFields = []string{"pivot1_ts_ms", "pivot1_price", "pivot1_oscillator", "pivot2_ts_ms", "pivot2_price", "pivot2_oscillator", "confirm_ts_ms", "expiry_ts_ms"}

func klingerDivergence(f *Frame, p Params) *Result {
	r, n := newResult(f.Len()), f.Len()
	rules, left := newPivotRules(p, klingerConsumed)
	replay, divergenceTest := p.integer("replay_bars"), p.boolean("divergence_test")
	need := volumeDivergenceHistory(p) + replay + 1
	for _, name := range []string{"fast_period", "slow_period", "signal_period", "replay_bars", "left_span", "right_span", "min_separation", "max_separation", "setup_expiry"} {
		r.constant("klinger_"+name, float64(p.integer(name)))
	}
	r.settings("klinger_", map[string]float64{"interval_ms": intervalOrNaN(f), "divergence_test": flag01(divergenceTest), "support_bars": float64(need)})
	c := r.empty("klinger_", "eval_ts_ms", "replay_start_ts_ms", "support_start_ts_ms", "prev_oscillator", "prev_signal_line", "cross",
		"trend", "dm", "cm", "volume_force", "fast_ema", "slow_ema", "oscillator", "signal_line")
	eval, cross, oscillator, line := c[0], c[5], c[12], c[13]
	states, armed, sides := [2][]float64{}, [2][]float64{}, [2][][]float64{}
	for k, name := range []string{"long", "short"} {
		states[k], armed[k] = make([]float64, n), make([]float64, n)
		r.set("klinger_"+name+"_state", states[k])
		r.set("klinger_"+name+"_armed", armed[k])
		sides[k] = r.empty("klinger_"+name+"_", klingerSideFields...)
	}
	ready := make([]bool, n)
	if f.IntervalMS == 0 {
		r.empty("klinger_", "decision_cutoff_ms", "decision_boundary_ms")
		r.constant("klinger_endpoint_valid", 0)
		return r.holdAll("klinger_", "missing_cadence", klingerCodes)
	}
	copy(eval, f.evalTimes())
	d := newInputDefects(f, "negative_volume")
	alphaFast, alphaSlow, alphaLine := 2/float64(p.integer("fast_period")+1), 2/float64(p.integer("slow_period")+1), 2/float64(p.integer("signal_period")+1)
	range1 := func(i int) float64 { return f.High[i] - f.Low[i] }
	total := func(i int) float64 { return f.High[i] + f.Low[i] + f.Close[i] }
	for i := range ready {
		if i >= replay {
			c[1][i] = eval[i-replay]
		}
		if i >= need-1 {
			c[2][i] = eval[i-need+1]
		}
		if d.clear(i, replay+1) {
			from := i - replay
			trend, dm := -1.0, range1(from)
			cm, zero := dm, false
			force := func(k int) float64 {
				ratio := 0.0
				if cm > 0 {
					ratio = dm / cm
				} else {
					zero = true
				}
				return float64(f.Volume[k] * 2 * (ratio - 1) * trend * 100)
			}
			vf := force(from)
			fast, slow := vf, vf
			osc := fast - slow
			signal := osc
			for k := from + 1; k <= i; k++ {
				next := -1.0
				if total(k) > total(k-1) {
					next = 1
				}
				last := dm
				dm = range1(k)
				if next == trend {
					cm += dm
				} else {
					cm = last + dm
				}
				trend = next
				vf = force(k)
				fast = float64(alphaFast*vf) + float64((1-alphaFast)*fast)
				slow = float64(alphaSlow*vf) + float64((1-alphaSlow)*slow)
				osc = fast - slow
				signal = float64(alphaLine*osc) + float64((1-alphaLine)*signal)
			}
			endpoint := []float64{trend, dm, cm, vf, fast, slow, osc, signal}
			d.zeroRange[i] = zero
			if ready[i] = !zero && finite(endpoint...); ready[i] {
				for k, v := range endpoint {
					c[k+6][i] = v
				}
			}
		}
		if after(ready, i) {
			c[3][i], c[4][i] = oscillator[i-1], line[i-1]
			if ready[i] {
				cross[i] = 0
				if c[3][i] <= c[4][i] && oscillator[i] > line[i] {
					cross[i] = 1
				}
				if c[3][i] >= c[4][i] && oscillator[i] < line[i] {
					cross[i] = -1
				}
			}
		}
	}
	unready := countBad(n, func(i int) bool { return !ready[i] })
	valid, reasons := make([]bool, n), make([]string, n)
	for i := range valid {
		valid[i] = d.clear(i, need) && unready.clear(i, need-replay)
	}
	for k, extremes := range [][]float64{f.Low, f.High} {
		better, against, want := below, above, 1.0
		if k == 1 {
			better, against, want = above, below, -1
		}
		setups := rules.setups(n, strictPivots(extremes, d.rowClean, left, rules.right, better), klingerNoPair, func(s *pivotSetup) {
			switch {
			case !ready[s.prior] || !ready[s.pivot]:
				s.state = klingerNoOscillate
			case divergenceTest && !(better(extremes[s.pivot], extremes[s.prior]) && against(oscillator[s.pivot], oscillator[s.prior])):
				s.state = klingerNoDiverge
			default:
				s.armed = true
			}
		}, func(_ *pivotSetup, i int) bool { return cross[i] == want })
		rules.each(n, setups, func(s *pivotSetup, i int) {
			if !valid[i] {
				return
			}
			states[k][i], armed[k][i] = rules.stateAt(s, i), flag01(s.armed)
			if s.prior >= 0 {
				sides[k][0][i], sides[k][1][i], sides[k][2][i] = eval[s.prior], extremes[s.prior], oscillator[s.prior]
			}
			for j, v := range []float64{eval[s.pivot], extremes[s.pivot], oscillator[s.pivot], eval[s.confirm], eval[s.confirm] + float64(int64(rules.expiry)*f.IntervalMS)} {
				sides[k][j+3][i] = v
			}
		})
	}
	failures := map[float64]string{klingerNoPair: "no_pivot_pair", klingerNoDiverge: "no_divergence"}
	for i := range reasons {
		long, short := states[0][i], states[1][i]
		switch {
		case !valid[i]:
			if reasons[i] = d.reason(i, need); reasons[i] == "zero_range" {
				reasons[i] = "nonfinite_derived"
				if anyTrue(d.zeroRange, i-need+replay+1, i) {
					reasons[i] = "zero_cm"
				}
			}
		case long == setupEmitted && short == setupEmitted:
			reasons[i] = "opposite_events"
		case long == setupEmitted:
			r.Signal[i], reasons[i] = 1, "entry_long"
		case short == setupEmitted:
			r.Signal[i], reasons[i] = -1, "entry_short"
		case long == setupArmed || short == setupArmed:
			reasons[i] = "setup_armed"
		case long == setupAwaiting || short == setupAwaiting:
			reasons[i] = "awaiting_cross"
		case long == klingerConsumed || short == klingerConsumed:
			reasons[i] = "setup_consumed"
		case failures[long] != "":
			reasons[i] = failures[long]
		case failures[short] != "":
			reasons[i] = failures[short]
		default:
			reasons[i] = "no_setup"
		}
	}
	r.decisionHold("klinger_", f, valid, reasons)
	r.set("klinger_endpoint_valid", boolSeries(n, func(i int) bool { return ready[i] }))
	return r.finish("klinger_", valid, reasons, klingerCodes)
}
