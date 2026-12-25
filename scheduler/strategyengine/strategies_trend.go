package strategyengine

import (
	"math"
	"time"
)

func init() {
	for name, run := range map[string]func(*Frame, Params) *Result{
		"adx_trend":               adxTrend,
		"donchian_breakout":       donchianBreakout,
		"bear_pullback_st":        bearPullback,
		"session_breakout":        sessionBreakout,
		"vwap_rejection_st":       vwapRejection,
		"anchored_vwap":           anchoredVWAP,
		"anchored_vwap_channel":   anchoredVWAPChannel,
		"anchored_vwap_reversion": anchoredVWAPReversion,
		"vol_momentum":            volMomentum,
	} {
		registerOpen(name, openStrategy{run: run})
	}
	registerOpen("momentum_pro", openStrategy{run: momentumPro, implicit: Params{
		"vol_target_atr_pct": 0.0, "vol_target_atr_period": 14.0, "vol_target_min_fraction": 0.1,
	}})
}

type adxComponents struct {
	plusDI, minusDI, adx []float64
	start                int
}

func computeADX(f *Frame, period int) adxComponents {
	n := f.Len()
	tr, plusDM, minusDM := make([]float64, n), make([]float64, n), make([]float64, n)
	for i := 1; i < n; i++ {
		tr[i] = math.Max(f.High[i]-f.Low[i], math.Max(math.Abs(f.High[i]-f.Close[i-1]), math.Abs(f.Low[i]-f.Close[i-1])))
		up, down := f.High[i]-f.High[i-1], f.Low[i-1]-f.Low[i]
		if up > down && up > 0 {
			plusDM[i] = up
		}
		if down > up && down > 0 {
			minusDM[i] = down
		}
	}
	smooth := func(s []float64) []float64 {
		out := make([]float64, n)
		out[period] = pairwiseSum(s[1 : period+1])
		for i := period + 1; i < n; i++ {
			out[i] = out[i-1] - out[i-1]/float64(period) + s[i]
		}
		return out
	}
	smoothTR, smoothPlus, smoothMinus := smooth(tr), smooth(plusDM), smooth(minusDM)
	c := adxComponents{plusDI: make([]float64, n), minusDI: make([]float64, n), adx: make([]float64, n), start: period * 2}
	dx := make([]float64, n)
	for i := period; i < n; i++ {
		if smoothTR[i] != 0 {
			c.plusDI[i] = 100 * smoothPlus[i] / smoothTR[i]
			c.minusDI[i] = 100 * smoothMinus[i] / smoothTR[i]
		}
		if sum := c.plusDI[i] + c.minusDI[i]; sum != 0 {
			dx[i] = 100 * math.Abs(c.plusDI[i]-c.minusDI[i]) / sum
		}
	}
	if c.start >= n {
		return c
	}
	c.start--
	c.adx[c.start] = npMean(dx[period : c.start+1])
	for i := c.start + 1; i < n; i++ {
		c.adx[i] = (float64(c.adx[i-1]*float64(period-1)) + dx[i]) / float64(period)
	}
	return c
}

func adxTrend(f *Frame, p Params) *Result {
	r := newResult(f.Len())
	period, threshold := p.integer("adx_period"), p.num("adx_threshold")
	if f.Len() < period*2+1 {
		return r
	}
	c := computeADX(f, period)
	for i := c.start + 1; i < f.Len(); i++ {
		if c.adx[i] <= threshold {
			continue
		}
		prev, cur := c.plusDI[i-1] > c.minusDI[i-1], c.plusDI[i] > c.minusDI[i]
		if cur && !prev {
			r.Signal[i] = 1
		} else if !cur && prev {
			r.Signal[i] = -1
		}
	}
	return r
}

func donchianBreakout(f *Frame, p Params) *Result {
	r := newResult(f.Len())
	entry, exit := p.integer("entry_period"), p.integer("exit_period")
	if f.Len() < entry+1 {
		for _, name := range []string{"donchian_upper", "donchian_lower", "donchian_exit_upper", "donchian_exit_lower"} {
			r.set(name, newSeries(f.Len(), nan))
		}
		return r
	}
	upper, lower := shift(rollMax(f.High, entry, entry), 1), shift(rollMin(f.Low, entry, entry), 1)
	r.set("donchian_upper", upper)
	r.set("donchian_lower", lower)
	r.set("donchian_exit_upper", shift(rollMax(f.High, exit, exit), 1))
	r.set("donchian_exit_lower", shift(rollMin(f.Low, exit, exit), 1))
	return r.signals(
		func(i int) bool { return crossesAbove(f.Close, upper, i) },
		func(i int) bool { return crossesBelow(f.Close, lower, i) })
}

func recentlyTrue(n, window int, cond func(i int) bool) []bool {
	out := make([]bool, n)
	last := -1
	for i := range out {
		out[i] = i >= window && last >= i-window && last >= 0
		if cond(i) {
			last = i
		}
	}
	return out
}

func (r *Result) emaStack(closes []float64, fastName string, fast, mid, long float64) (a, b, c []float64) {
	a, b, c = ema(closes, fast), ema(closes, mid), ema(closes, long)
	r.set(fastName, a)
	r.set("ema_mid", b)
	r.set("ema_long", c)
	return a, b, c
}

func bearPullback(f *Frame, p Params) *Result {
	r := newResult(f.Len())
	n := f.Len()
	short, mid, long := r.emaStack(f.Close, "ema_short", p.span("ema_short"), p.span("ema_mid"), p.span("ema_long"))
	adxPeriod, rsiPeriod, window := p.integer("adx_period"), p.span("rsi_period"), p.integer("pullback_window")
	if float64(n) < max(p.num("ema_long"), float64(adxPeriod*2), rsiPeriod)+float64(window+2) {
		r.set("adx", make([]float64, n))
		r.set("rsi", newSeries(n, nan))
		return r
	}
	adx, rsi := computeADX(f, adxPeriod).adx, wilderRSI(f.Close, rsiPeriod)
	r.set("adx", adx)
	r.set("rsi", rsi)
	threshold, lower, upper := p.num("adx_threshold"), p.num("rsi_lower"), p.num("rsi_upper")
	touch := 1 + p.num("pullback_touch_buffer_pct")
	pulledBack := recentlyTrue(n, window, func(i int) bool { return f.High[i] > short[i]*touch || f.High[i] > mid[i]*touch })
	rsiZone := recentlyTrue(n, window, func(i int) bool { return rsi[i] >= lower && rsi[i] <= upper })
	for i := range r.Signal {
		trigger := crossesBelow(f.Close, short, i) || f.Close[i] < at(f.Low, i-1)
		if mid[i] < long[i] && adx[i] > threshold && pulledBack[i] && rsiZone[i] && trigger && f.Close[i] < short[i] {
			r.Signal[i] = -1
		}
	}
	return r
}

var sessionWindows = map[string][2]int{"asian": {0, 8}, "us_open": {13, 15}, "us_close": {20, 21}}

func sessionBreakout(f *Frame, p Params) *Result {
	r := newResult(f.Len())
	n := f.Len()
	name := p.text("session")
	window, ok := sessionWindows[name]
	if !ok {
		p.refuse("session", "one of asian, us_close, us_open")
	}
	hours, days := make([]int, n), f.dayKeys(time.UTC)
	var sessionDays []int64
	var highs, lows []float64
	for i := range hours {
		hours[i] = int(floorDiv(f.TimeMS[i], 3_600_000) - days[i]*24)
		if hours[i] < window[0] || hours[i] >= window[1] {
			continue
		}
		if k := len(sessionDays) - 1; k < 0 || sessionDays[k] != days[i] {
			sessionDays, highs, lows = append(sessionDays, days[i]), append(highs, f.High[i]), append(lows, f.Low[i])
		} else {
			highs[k], lows[k] = math.Max(highs[k], f.High[i]), math.Min(lows[k], f.Low[i])
		}
	}
	levelHigh, levelLow, volume := newSeries(n, nan), newSeries(n, nan), newSeries(n, nan)
	r.set("session_high", levelHigh)
	r.set("session_low", levelLow)
	r.set("vol_sma", volume)
	if len(sessionDays) == 0 {
		return r
	}
	lookback := p.integer("lookback")
	highs, lows = rollMax(highs, lookback, 1), rollMin(lows, lookback, 1)
	byDay := make(map[int64]int, len(sessionDays))
	for k, day := range sessionDays {
		byDay[day] = k
	}
	for i, day := range days {
		if k, ok := byDay[day]; ok {
			levelHigh[i], levelLow[i] = highs[k], lows[k]
		}
	}
	copy(volume, sma(f.Volume, p.integer("vol_period")))
	volumeMult, atrMult := p.num("volume_threshold"), p.num("atr_multiplier")
	var tr, atr []float64
	if atrMult > 0 {
		tr = trueRange(f.High, f.Low, f.Close)
		atr = atrFromTrueRange(tr, p.integer("atr_period"), atrOptions{keepPrecision: true})
	}
	active := func(i int) bool {
		return hours[i] >= window[1] && f.Volume[i] > volume[i]*volumeMult && (atr == nil || tr[i] > atr[i]*atrMult)
	}
	return r.signals(
		onFirst(func(i int) bool { return f.Close[i] > levelHigh[i] && active(i) }),
		onFirst(func(i int) bool { return f.Close[i] < levelLow[i] && active(i) }))
}

func sessionVWAP(f *Frame) []float64 {
	day, typical := f.dayKeys(time.UTC), f.typicalPrice()
	total, volume := groupCumSum(mulSeries(typical, f.Volume), day), groupCumSum(f.Volume, day)
	out := make([]float64, f.Len())
	for i := range out {
		out[i] = total[i] / volume[i]
		if volume[i] == 0 || isNaN(out[i]) {
			out[i] = typical[i]
		}
	}
	return out
}

func vwapRejection(f *Frame, p Params) *Result {
	r := newResult(f.Len())
	n := f.Len()
	short, mid, long := r.emaStack(f.Close, "ema_short", p.span("ema_short"), p.span("ema_mid"), p.span("ema_long"))
	vwap := sessionVWAP(f)
	r.set("vwap", vwap)
	rsiPeriod, window := p.span("rsi_period"), p.integer("rally_window")
	if float64(n) < max(p.num("ema_long"), rsiPeriod)+float64(window+2) {
		r.set("rsi", newSeries(n, nan))
		return r
	}
	rsi := wilderRSI(f.Close, rsiPeriod)
	r.set("rsi", rsi)
	touch, rsiMax := 1+p.num("rally_touch_buffer_pct"), p.num("rsi_max_reclaim")
	rallied := recentlyTrue(n, window, func(i int) bool {
		return f.High[i] > vwap[i]*touch || f.High[i] > short[i]*touch || f.High[i] > mid[i]*touch
	})
	for i, c := range f.Close {
		if mid[i] < long[i] && rallied[i] && rsi[i] <= rsiMax && c < f.Open[i] && c < vwap[i] && c < short[i] && c < mid[i] {
			r.Signal[i] = -1
		}
	}
	return r
}

func uniquePivots(s []float64, strength int, better func(v, best float64) bool) []bool {
	out := make([]bool, len(s))
	for i := strength; i < len(s)-strength; i++ {
		out[i] = true
		for j := i - strength; j <= i+strength; j++ {
			if j != i && !better(s[i], s[j]) {
				out[i] = false
				break
			}
		}
	}
	return out
}

func pivotHighs(f *Frame, strength int) []bool {
	return uniquePivots(f.High, strength, func(v, o float64) bool { return v > o })
}

func pivotLows(f *Frame, strength int) []bool {
	return uniquePivots(f.Low, strength, func(v, o float64) bool { return v < o })
}

func confirmedAnchors(strength int, pivots ...[]bool) []float64 {
	out := make([]float64, len(pivots[0]))
	last := -1
	for b := range out {
		for _, pivot := range pivots {
			if q := b - strength; q >= 0 && pivot[q] {
				last = q
			}
		}
		out[b] = float64(last)
	}
	return out
}

type anchorPrefix struct{ typical, value, volume []float64 }

func newAnchorPrefix(f *Frame) anchorPrefix {
	typical := f.typicalPrice()
	return anchorPrefix{typical, append([]float64{0}, cumSum(mulSeries(typical, f.Volume))...), append([]float64{0}, cumSum(f.Volume)...)}
}

func (a anchorPrefix) vwap(anchor []float64) []float64 {
	out := newSeries(len(anchor), nan)
	for b, at := range anchor {
		if at < 0 {
			continue
		}
		from := int(at)
		if volume := a.volume[b+1] - a.volume[from]; volume <= 0 {
			out[b] = a.typical[b]
		} else {
			out[b] = (a.value[b+1] - a.value[from]) / volume
		}
	}
	return out
}

func holds(from, to int, cond func(i int) bool) bool {
	for i := from; i <= to; i++ {
		if !cond(i) {
			return false
		}
	}
	return true
}

func pivotStrength(p Params) int {
	k := p.truncated("pivot_strength")
	if k < 0 {
		p.refuse("pivot_strength", "0 or greater")
	}
	return k
}

func anchoredVWAP(f *Frame, p Params) *Result {
	r := newResult(f.Len())
	n := f.Len()
	k, confirm := pivotStrength(p), p.truncated("confirm_bars")
	r.set("avwap", newSeries(n, nan))
	r.set("anchor_index", newSeries(n, -1))
	atr := atrSeries(f, p.integer("atr_period"), atrOptions{})
	r.set("atr", atr)
	if float64(n) < 2*p.num("pivot_strength")+1+p.num("confirm_bars") {
		return r
	}
	anchor := confirmedAnchors(k, pivotHighs(f, k), pivotLows(f, k))
	line := newAnchorPrefix(f).vwap(anchor)
	r.set("anchor_index", anchor)
	r.set("avwap", line)
	buffer := p.num("buffer_atr_mult")
	for bar := range r.Signal {
		b := bar - confirm + 1
		if b < 1 || anchor[b] < 0 || isNaN(line[b-1]) || isNaN(atr[b]) {
			continue
		}
		buf := float64(buffer * atr[b])
		switch {
		case f.Close[b] >= line[b]+buf && f.Close[b-1] < line[b-1] && holds(b, bar, func(i int) bool { return f.Close[i] >= line[i] }):
			r.Signal[bar] = 1
		case f.Close[b] <= line[b]-buf && f.Close[b-1] > line[b-1] && holds(b, bar, func(i int) bool { return f.Close[i] <= line[i] }):
			r.Signal[bar] = -1
		}
	}
	if period := p.truncated("gate_rsi_period"); period > 0 {
		rsi, level := wilderRSI(f.Close, float64(period)), p.num("gate_rsi_level")
		r.set("gate_rsi", rsi)
		for i, s := range r.Signal {
			if (s == 1 && rsi[i] < level) || (s == -1 && rsi[i] > level) {
				r.Signal[i] = 0
			}
		}
	}
	if period := p.truncated("gate_ema_period"); period > 0 {
		trend := ema(f.Close, float64(period))
		r.set("gate_ema", trend)
		for i, s := range r.Signal {
			if i >= period && ((s == 1 && f.Close[i] < trend[i]) || (s == -1 && f.Close[i] > trend[i])) {
				r.Signal[i] = 0
			}
		}
	}
	return r
}

func anchoredVWAPChannel(f *Frame, p Params) *Result {
	r := newResult(f.Len())
	n := f.Len()
	k, confirm := pivotStrength(p), p.truncated("confirm_bars")
	for name, fill := range map[string]float64{"avwap_support": nan, "avwap_resistance": nan, "anchor_low_index": -1, "anchor_high_index": -1} {
		r.set(name, newSeries(n, fill))
	}
	atr := atrSeries(f, p.integer("atr_period"), atrOptions{})
	r.set("atr", atr)
	if float64(n) < 2*p.num("pivot_strength")+1+p.num("confirm_bars") {
		return r
	}
	anchorHigh, anchorLow := confirmedAnchors(k, pivotHighs(f, k)), confirmedAnchors(k, pivotLows(f, k))
	prefix := newAnchorPrefix(f)
	support, resistance := prefix.vwap(anchorLow), prefix.vwap(anchorHigh)
	r.set("anchor_high_index", anchorHigh)
	r.set("anchor_low_index", anchorLow)
	r.set("avwap_support", support)
	r.set("avwap_resistance", resistance)
	buffer, minWidth := p.num("buffer_atr_mult"), p.num("min_width_atr_mult")
	for bar := range r.Signal {
		b := bar - confirm + 1
		if b < 1 || anchorLow[b] < 0 || anchorHigh[b] < 0 || anchorLow[b-1] < 0 || anchorHigh[b-1] < 0 || isNaN(atr[b]) {
			continue
		}
		if support[b] >= resistance[b] || resistance[b]-support[b] < minWidth*atr[b] {
			continue
		}
		buf := float64(buffer * atr[b])
		switch {
		case f.Low[b] <= support[b] && f.Close[b] >= support[b]+buf && f.Low[b-1] > support[b-1] &&
			holds(b, bar, func(i int) bool { return f.Close[i] >= support[i] }):
			r.Signal[bar] = 1
		case f.High[b] >= resistance[b] && f.Close[b] <= resistance[b]-buf && f.High[b-1] < resistance[b-1] &&
			holds(b, bar, func(i int) bool { return f.Close[i] <= resistance[i] }):
			r.Signal[bar] = -1
		}
	}
	return r
}

func anchoredVWAPReversion(f *Frame, p Params) *Result {
	r := newResult(f.Len())
	n := f.Len()
	k, confirm := pivotStrength(p), p.truncated("confirm_bars")
	r.set("avwap", newSeries(n, nan))
	r.set("anchor_index", newSeries(n, -1))
	atr := atrSeries(f, p.integer("atr_period"), atrOptions{})
	r.set("atr", atr)
	if float64(n) < 2*p.num("pivot_strength")+1+p.num("confirm_bars") {
		return r
	}
	anchor := confirmedAnchors(k, pivotHighs(f, k), pivotLows(f, k))
	line := newAnchorPrefix(f).vwap(anchor)
	r.set("anchor_index", anchor)
	r.set("avwap", line)
	upper, lower := band(line, atr, p.num("entry_atr_mult"))
	buffer := p.num("buffer_atr_mult")
	for bar := range r.Signal {
		b := bar - confirm + 1
		if b < 1 || anchor[b] < 0 || anchor[b-1] < 0 || isNaN(atr[b]) {
			continue
		}
		buf := float64(buffer * atr[b])
		switch {
		case f.Low[b] <= lower[b] && f.Close[b] >= lower[b]+buf && f.Low[b-1] > lower[b-1] &&
			holds(b, bar, func(i int) bool { return f.Close[i] >= lower[i] && f.Close[i] < line[i] }):
			r.Signal[bar] = 1
		case f.High[b] >= upper[b] && f.Close[b] <= upper[b]-buf && f.High[b-1] < upper[b-1] &&
			holds(b, bar, func(i int) bool { return f.Close[i] <= upper[i] && f.Close[i] > line[i] }):
			r.Signal[bar] = -1
		}
	}
	return r
}

func momentumPro(f *Frame, p Params) *Result {
	r := newResult(f.Len())
	n := f.Len()
	fast, mid, long := r.emaStack(f.Close, "ema_fast", p.span("ema_fast"), p.span("ema_mid"), p.span("ema_long"))
	adxPeriod, volPeriod, window := p.integer("adx_period"), p.integer("vol_period"), p.integer("pullback_window")
	if float64(n) < max(p.num("ema_long"), float64(adxPeriod*2), float64(volPeriod))+float64(window+2) {
		r.set("adx", make([]float64, n))
		r.set("vol_sma", newSeries(n, nan))
		return r
	}
	adx, volume := computeADX(f, adxPeriod).adx, sma(f.Volume, volPeriod)
	r.set("adx", adx)
	r.set("vol_sma", volume)
	threshold, volMult, touch := p.num("adx_threshold"), p.num("vol_mult"), p.num("pullback_touch_buffer_pct")
	longPullback := recentlyTrue(n, window, func(i int) bool { return f.Low[i] < fast[i]*(1-touch) })
	shortPullback := recentlyTrue(n, window, func(i int) bool { return f.High[i] > fast[i]*(1+touch) })
	ready := func(i int) bool { return adx[i] > threshold && (volMult <= 0 || f.Volume[i] > volume[i]*volMult) }
	r.signals(
		func(i int) bool {
			return fast[i] > mid[i] && mid[i] > long[i] && ready(i) && longPullback[i] && f.Close[i] > fast[i] && f.Close[i] > at(f.High, i-1)
		},
		func(i int) bool {
			return fast[i] < mid[i] && mid[i] < long[i] && ready(i) && shortPullback[i] && f.Close[i] < fast[i] && f.Close[i] < at(f.Low, i-1)
		})
	if target := p.num("vol_target_atr_pct"); target > 0 {
		floor := p.num("vol_target_min_fraction")
		atr := atrSeries(f, p.integer("vol_target_atr_period"), atrOptions{})
		fraction := newSeries(n, nan)
		for i := range fraction {
			if pct := atr[i] / f.Close[i]; pct > 0 {
				fraction[i] = math.Min(math.Max(target/pct, floor), 1)
			}
		}
		r.set("entry_fraction", fraction)
	}
	return r
}

func ratioOrZero(num, den float64) float64 {
	if q := num / den; den > 0 && !isNaN(q) {
		return q
	}
	return 0
}

func volMomentum(f *Frame, p Params) *Result {
	r := newResult(f.Len())
	n := f.Len()
	window := p.integer("mom_window")
	atr := atrSeries(f, p.integer("atr_period"), atrOptions{})
	net, path := diff(f.Close, window), rollSum(mapSeries(diff(f.Close, 1), math.Abs), window, window)
	mom, efficiency := make([]float64, n), make([]float64, n)
	for i := range mom {
		mom[i] = ratioOrZero(net[i], atr[i]*float64(window))
		efficiency[i] = ratioOrZero(math.Abs(net[i]), path[i])
	}
	r.set("atr", atr)
	r.set("vol_mom", mom)
	r.set("efficiency", efficiency)
	entry, exit, effEntry, effExit := p.num("entry_threshold"), p.num("exit_threshold"), p.num("eff_entry"), p.num("eff_exit")
	allowShort := p.flag("allow_short")
	position := make([]float64, n)
	for i := 1; i < n; i++ {
		cur := position[i-1]
		if (cur == 1 && (mom[i] < exit || efficiency[i] < effExit)) || (cur == -1 && (mom[i] > -exit || efficiency[i] < effExit)) {
			cur = 0
		}
		if efficiency[i] >= effEntry {
			if mom[i] > entry {
				cur = 1
			} else if allowShort && mom[i] < -entry {
				cur = -1
			}
		}
		position[i] = cur
	}
	r.positionSignal(position)
	r.Signal = clip(fillNaN(r.Signal, 0), -1, 1)
	return r
}
