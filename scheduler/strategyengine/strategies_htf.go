package strategyengine

import (
	"math"
	"sort"
)

func init() {
	registerOpen("mtf_confluence", openStrategy{run: mtfConfluence})
	registerOpen("regime_adaptive", openStrategy{run: regimeAdaptive})
	registerOpen("regime_adaptive_htf", openStrategy{run: regimeAdaptiveHTF})
}

// resampled holds the higher-timeframe candles of a frame. visible is the time of the last input row that a candle can hold.
type resampled struct {
	frame   *Frame
	visible []int64
}

func (f *Frame) usualStep() int64 {
	counts, best := map[int64]int{}, int64(0)
	if f.Len() < 3 {
		return 0
	}
	for i := 1; i < f.Len(); i++ {
		counts[f.TimeMS[i]-f.TimeMS[i-1]]++
	}
	most := 0
	for step, count := range counts {
		if count > most || count == most && step < best {
			best, most = step, count
		}
	}
	return best
}

func (f *Frame) resample(factor int) resampled {
	out := resampled{frame: &Frame{}}
	add := func(i int, visible int64, fresh bool) {
		h := out.frame
		if fresh {
			h.Open, h.High, h.Low, h.Close = append(h.Open, f.Open[i]), append(h.High, f.High[i]), append(h.Low, f.Low[i]), append(h.Close, f.Close[i])
			out.visible = append(out.visible, visible)
			return
		}
		k := h.Len() - 1
		h.High[k], h.Low[k], h.Close[k] = math.Max(h.High[k], f.High[i]), math.Min(h.Low[k], f.Low[i]), f.Close[i]
	}
	step := f.usualStep()
	if step <= 0 {
		for i := 0; i < f.Len()/factor*factor; i++ {
			add(i, f.TimeMS[i/factor*factor+factor-1], i%factor == 0)
		}
		return out
	}
	size := step * int64(factor)
	for i, ms := range f.TimeMS {
		bucket := floorDiv(ms, size)
		add(i, (bucket+1)*size-step, i == 0 || bucket != floorDiv(f.TimeMS[i-1], size))
	}
	return out
}

// project gives each input row the value of the newest higher-timeframe candle that is complete at that row.
func (h resampled) project(f *Frame, s []float64) []float64 {
	out := newSeries(f.Len(), nan)
	for i, ms := range f.TimeMS {
		if k := sort.Search(len(h.visible), func(k int) bool { return h.visible[k] > ms }); k > 0 {
			out[i] = s[k-1]
		}
	}
	return out
}

func mtfConfluence(f *Frame, p Params) *Result {
	r, n := newResult(f.Len()), f.Len()
	factor := max(p.truncated("htf_factor"), 1)
	c := r.empty("", "htf_ema_fast", "htf_ema_slow", "ltf_ema")
	position, trend := make([]float64, n), make([]float64, n)
	r.set("position", position)
	r.set("htf_trend", trend)
	if n < factor+2 {
		return r
	}
	h := f.resample(factor)
	if h.frame.Len() == 0 {
		return r
	}
	slowSpan, gap := p.num("htf_ema_slow"), p.num("htf_sep_pct")
	fast, slow := ema(h.frame.Close, p.span("htf_ema_fast")), ema(h.frame.Close, p.span("htf_ema_slow"))
	state, holdUp, holdDown := make([]float64, len(fast)), make([]float64, len(fast)), make([]float64, len(fast))
	for k := range fast {
		if float64(k) < slowSpan {
			continue
		}
		holdUp[k], holdDown[k] = flag01(fast[k] > slow[k]), flag01(fast[k] < slow[k])
		switch before := at(fast, k-1); {
		case fast[k] > slow[k]*(1+gap) && fast[k] > before:
			state[k] = 1
		case fast[k] < slow[k]*(1-gap) && fast[k] < before:
			state[k] = -1
		}
	}
	copy(trend, fillNaN(h.project(f, state), 0))
	copy(c[0], h.project(f, fast))
	copy(c[1], h.project(f, slow))
	up, down := h.project(f, holdUp), h.project(f, holdDown)
	line, window, buffer, allowShort := ema(f.Close, p.span("ltf_ema")), p.integer("pullback_window"), p.num("pullback_touch_buffer_pct"), p.flag("allow_short")
	copy(c[2], line)
	longTouch := recentlyTrue(n, window, func(i int) bool { return f.Low[i] < line[i]*(1-buffer) })
	shortTouch := recentlyTrue(n, window, func(i int) bool { return f.High[i] > line[i]*(1+buffer) })
	held := 0.0
	for i := range position {
		if held == 1 && up[i] != 1 || held == -1 && down[i] != 1 {
			held = 0
		}
		if held == 0 {
			switch {
			case trend[i] == 1 && longTouch[i] && f.Close[i] > line[i] && f.Close[i] > at(f.High, i-1):
				held = 1
			case allowShort && trend[i] == -1 && shortTouch[i] && f.Close[i] < line[i] && f.Close[i] < at(f.Low, i-1):
				held = -1
			}
		}
		position[i] = held
	}
	return r.turns(position)
}

// turns gives a signal in the direction of each position change.
func (r *Result) turns(position []float64) *Result {
	before := 0.0
	for i, v := range position {
		r.Signal[i] = math.Max(-1, math.Min(1, v-before))
		before = v
	}
	return r
}

const (
	labelWarmup             = ""
	labelUpClean            = "trending_up_clean"
	labelUpChoppy           = "trending_up_choppy"
	labelDownClean          = "trending_down_clean"
	labelDownChoppy         = "trending_down_choppy"
	labelRangingDirectional = "ranging_directional"
	labelRangingVolatile    = "ranging_volatile"
	labelRangingQuiet       = "ranging_quiet"
)

type adaptiveLabels struct {
	labels                               []string
	returnEff, rangeEff, efficiency, adx []float64
}

func adaptiveADXPeriod(period int) int { return min(period, 14) }

// absPath is the sum of the close changes of the last size bars. pandas gives 0 for a window of no bars.
func absPath(closes []float64, size int) []float64 {
	if size == 0 {
		return make([]float64, len(closes))
	}
	return rollSum(mapSeries(diff(closes, 1), math.Abs), size, size)
}

func classifyAdaptive(f *Frame, p Params, period int) adaptiveLabels {
	n := f.Len()
	out := adaptiveLabels{labels: make([]string, n), returnEff: make([]float64, n), rangeEff: make([]float64, n), efficiency: make([]float64, n),
		adx: computeADX(f, adaptiveADXPeriod(period)).adx}
	atr, net, path := atrSeries(f, period, atrOptions{}), subSeries(f.Close, shift(f.Close, period-1)), absPath(f.Close, period-1)
	high, low := rollMax(f.High, period, period), rollMin(f.Low, period, period)
	minADX, minReturn, minRange, minEfficiency := p.num("adx_threshold"), p.num("return_eff_threshold"), p.num("range_eff_threshold"), p.num("efficiency_threshold")
	for i := range out.labels {
		if scale := atr[i] * float64(period); scale > 0 {
			out.returnEff[i], out.rangeEff[i] = net[i]/scale, (high[i]-low[i])/scale
		}
		if path[i] > 0 {
			out.efficiency[i] = math.Abs(net[i]) / path[i]
		}
		trending := out.adx[i] >= minADX
		clean := out.efficiency[i] >= minEfficiency && trending
		big, up := math.Abs(out.returnEff[i]) >= minReturn, out.returnEff[i] > 0
		switch {
		case isNaN(net[i]) || isNaN(atr[i]):
			out.labels[i] = labelWarmup
		case big && up && clean:
			out.labels[i] = labelUpClean
		case big && up:
			out.labels[i] = labelUpChoppy
		case big && clean:
			out.labels[i] = labelDownClean
		case big:
			out.labels[i] = labelDownChoppy
		case trending:
			out.labels[i] = labelRangingDirectional
		case out.rangeEff[i] >= minRange:
			out.labels[i] = labelRangingVolatile
		default:
			out.labels[i] = labelRangingQuiet
		}
	}
	return out
}

// adaptiveFade holds the inputs that both regime-adaptive strategies read at the candle timeframe.
type adaptiveFade struct {
	z, slow           []float64
	entry, exit, veto float64
	breakUp, breakOut []float64
	noDrift           bool
}

func newAdaptiveFade(f *Frame, p Params, atrPeriod int) adaptiveFade {
	n, lookback, slowLookback := f.Len(), p.integer("breakout_lookback"), p.integer("slow_trend_lookback")
	_, _, z := zScore(f.Close, p.integer("mr_lookback"))
	a := adaptiveFade{z: z, slow: newSeries(n, nan), entry: p.num("mr_entry_z"), exit: p.num("mr_exit_z"), veto: p.num("slow_veto_threshold"), noDrift: slowLookback <= 0,
		breakUp: shift(rollMax(f.High, lookback, lookback), 1), breakOut: shift(rollMin(f.Low, lookback, lookback), 1)}
	if a.noDrift {
		return a
	}
	atr := atrSeries(f, atrPeriod, atrOptions{})
	for i := range a.slow {
		a.slow[i] = 0
		if scale := atr[i] * float64(slowLookback); scale > 0 {
			a.slow[i] = (f.Close[i] - at(f.Close, i-slowLookback)) / scale
		}
	}
	return a
}

// next moves the position of the last bar to bar i: 1 and -1 follow a trend, 2 and -2 fade a move back to the mean.
func (a adaptiveFade) next(held, i int, label string, allowShort, trendLong, trendShort, fades bool) int {
	switch {
	case label == labelWarmup:
		return 0
	case held == 1 && label != labelUpClean && label != labelUpChoppy,
		held == -1 && label != labelDownClean && label != labelDownChoppy,
		held == 2 && (a.z[i] >= a.exit || label == labelDownClean),
		held == -2 && (a.z[i] <= -a.exit || label == labelUpClean):
		held = 0
	}
	switch {
	case held != 0:
		return held
	case label == labelUpClean && trendLong:
		return 1
	case allowShort && label == labelDownClean && trendShort:
		return -1
	case !fades:
		return 0
	case risesAbove(a.z, -a.entry, i) && !(a.slow[i] <= -a.veto):
		return 2
	case allowShort && fallsBelow(a.z, a.entry, i) && !(a.slow[i] >= a.veto):
		return -2
	}
	return 0
}

func fadesRange(label string) bool {
	return label == labelRangingQuiet || label == labelRangingVolatile
}

func fadesChop(label string) bool {
	return fadesRange(label) || label == labelUpChoppy || label == labelDownChoppy
}

func side(held int) float64 { return float64(max(-1, min(1, held))) }

func regimeAdaptive(f *Frame, p Params) *Result {
	r, n := newResult(f.Len()), f.Len()
	period := p.integer("period")
	position := make([]float64, n)
	r.set("position", position)
	if n <= adaptiveADXPeriod(period) {
		r.setText("ra_label", make([]string, n))
		r.empty("ra_", "return_eff", "range_eff", "efficiency", "z", "slow_eff")
		r.constant("ra_adx", 0)
		return r
	}
	labels, fade := classifyAdaptive(f, p, period), newAdaptiveFade(f, p, period)
	allowShort := p.flag("allow_short")
	held := 0
	for i, label := range labels.labels {
		held = fade.next(held, i, label, allowShort, f.Close[i] > fade.breakUp[i], f.Close[i] < fade.breakOut[i], fadesChop(label))
		position[i] = side(held)
	}
	r.setText("ra_label", labels.labels)
	r.set("ra_return_eff", labels.returnEff)
	r.set("ra_range_eff", labels.rangeEff)
	r.set("ra_efficiency", labels.efficiency)
	r.set("ra_adx", labels.adx)
	r.set("ra_z", fade.z)
	r.set("ra_slow_eff", fade.slow)
	return r.turns(position)
}

// confirmLabels changes the label only after the new one repeats for the given count of candles.
func confirmLabels(raw []string, buckets float64) []string {
	if buckets <= 1 {
		return raw
	}
	out := make([]string, len(raw))
	current, streak := labelWarmup, 0
	for i, label := range raw {
		if i == 0 || label != raw[i-1] {
			streak = 0
		}
		if streak++; label != labelWarmup && float64(streak) >= buckets {
			current = label
		}
		out[i] = current
	}
	return out
}

func regimeAdaptiveHTF(f *Frame, p Params) *Result {
	r, n := newResult(f.Len()), f.Len()
	factor, period := max(p.truncated("htf_factor"), 1), p.integer("period")
	position, raw, confirmed := make([]float64, n), make([]string, n), make([]string, n)
	r.set("position", position)
	r.setText("rah_label", confirmed)
	r.setText("rah_raw_label", raw)
	h := f.resample(factor)
	if h.frame.Len() <= adaptiveADXPeriod(period) {
		r.empty("rah_", "z", "slow_eff")
		return r
	}
	labels := classifyAdaptive(h.frame, p, period).labels
	steady := confirmLabels(labels, p.num("confirm_buckets"))
	index := make([]float64, len(labels))
	for k := range index {
		index[k] = float64(k)
	}
	for i, k := range h.project(f, index) {
		if !isNaN(k) {
			raw[i], confirmed[i] = labels[int(k)], steady[int(k)]
		}
	}
	fade := newAdaptiveFade(f, p, p.integer("mr_lookback"))
	allowShort, entry, all := p.flag("allow_short"), p.text("trend_entry"), p.text("fade_labels") == "all_mr"
	drift, pullback, window := p.num("trend_drift_confirm"), p.num("pullback_z"), p.num("transition_window")
	held, flip, before := 0, -1, labelWarmup
	for i, label := range confirmed {
		if label != before && label != labelWarmup {
			flip = i
		}
		before = label
		long, short := false, false
		switch entry {
		case "breakout":
			long, short = f.Close[i] > fade.breakUp[i], f.Close[i] < fade.breakOut[i]
		case "pullback":
			long, short = risesAbove(fade.z, -pullback, i), fallsBelow(fade.z, pullback, i)
		case "transition":
			long = float64(i-flip) < window
			short = long
		}
		fades := fadesRange(label) || all && fadesChop(label)
		held = fade.next(held, i, label, allowShort, long && (fade.noDrift || fade.slow[i] >= drift), short && (fade.noDrift || fade.slow[i] <= -drift), fades)
		position[i] = side(held)
	}
	r.set("rah_z", fade.z)
	r.set("rah_slow_eff", fade.slow)
	return r.turns(position)
}
