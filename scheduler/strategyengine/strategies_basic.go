package strategyengine

import (
	"fmt"
	"math"
	"time"
)

func init() {
	for name, run := range map[string]func(*Frame, Params) *Result{
		"hold":             func(f *Frame, _ Params) *Result { return newResult(f.Len()) },
		"sma_crossover":    smaCrossover,
		"ema_crossover":    emaCrossover,
		"rsi":              rsiReversal,
		"bollinger_bands":  bollingerBands,
		"macd":             macdCross,
		"mean_reversion":   meanReversion,
		"momentum":         momentum,
		"volume_weighted":  volumeWeighted,
		"triple_ema":       tripleEMA,
		"triple_ema_bidir": tripleEMABidir,
		"tema_cross":       temaCross,
		"tema_cross_bd":    temaCrossBidir,
		"rsi_macd_combo":   rsiMACDCombo,
		"stoch_rsi":        stochRSI,
		"supertrend":       supertrend,
		"ichimoku_cloud":   ichimokuCloud,
		"pairs_spread":     pairsSpread,
		"squeeze_momentum": squeezeMomentum,
		"breakout":         breakout,
		"atr_breakout":     atrBreakout,
		"heikin_ashi_ema":  heikinAshiEMA,
		"order_blocks":     orderBlocks,
		"vwap_reversion":   vwapReversion,
		"parabolic_sar":    parabolicSAR,
	} {
		registerOpen(name, openStrategy{run: run})
	}
}

func crossesAbove(a, b []float64, i int) bool { return a[i] > b[i] && at(a, i-1) <= at(b, i-1) }

func crossesBelow(a, b []float64, i int) bool { return a[i] < b[i] && at(a, i-1) >= at(b, i-1) }

func risesAbove(a []float64, level float64, i int) bool { return a[i] > level && at(a, i-1) <= level }

func fallsBelow(a []float64, level float64, i int) bool { return a[i] < level && at(a, i-1) >= level }

func (r *Result) signals(long, short func(i int) bool) *Result {
	for i := range r.Signal {
		if long(i) {
			r.Signal[i] = 1
		}
		if short(i) {
			r.Signal[i] = -1
		}
	}
	return r
}

func (r *Result) positionSignal(position []float64) *Result {
	r.set("position", position)
	r.Signal = diff(position, 1)
	return r
}

func smaCrossover(f *Frame, p Params) *Result {
	r := newResult(f.Len())
	fast, slow := sma(f.Close, p.integer("fast_period")), sma(f.Close, p.integer("slow_period"))
	r.set("sma_fast", fast)
	r.set("sma_slow", slow)
	return r.positionSignal(boolSeries(f.Len(), func(i int) bool { return fast[i] > slow[i] }))
}

func emaCrossover(f *Frame, p Params) *Result {
	r := newResult(f.Len())
	fast, slow := ema(f.Close, p.span("fast_period")), ema(f.Close, p.span("slow_period"))
	r.set("ema_fast", fast)
	r.set("ema_slow", slow)
	return r.positionSignal(boolSeries(f.Len(), func(i int) bool { return fast[i] > slow[i] }))
}

func rsiReversal(f *Frame, p Params) *Result {
	r := newResult(f.Len())
	rsi := wilderRSI(f.Close, p.span("period"))
	r.set("rsi", rsi)
	oversold, overbought := p.num("oversold"), p.num("overbought")
	return r.signals(
		func(i int) bool { return risesAbove(rsi, oversold, i) },
		func(i int) bool { return fallsBelow(rsi, overbought, i) })
}

func band(mid, width []float64, mult float64) (upper, lower []float64) {
	upper = zipSeries(mid, width, func(m, w float64) float64 { return m + float64(w*mult) })
	lower = zipSeries(mid, width, func(m, w float64) float64 { return m - float64(w*mult) })
	return upper, lower
}

func bollingerBands(f *Frame, p Params) *Result {
	r := newResult(f.Len())
	period := p.integer("period")
	mid := sma(f.Close, period)
	upper, lower := band(mid, rollStd(f.Close, period, period), p.num("num_std"))
	r.set("bb_middle", mid)
	r.set("bb_upper", upper)
	r.set("bb_lower", lower)
	return r.signals(
		func(i int) bool { return crossesAbove(f.Close, lower, i) },
		func(i int) bool { return crossesBelow(f.Close, upper, i) })
}

func macdLines(closes []float64, fast, slow, signal float64) (line, signalLine []float64) {
	line = subSeries(ema(closes, fast), ema(closes, slow))
	return line, ema(line, signal)
}

func macdCross(f *Frame, p Params) *Result {
	r := newResult(f.Len())
	line, signal := macdLines(f.Close, p.span("fast_period"), p.span("slow_period"), p.span("signal_period"))
	r.set("macd_line", line)
	r.set("macd_signal", signal)
	r.set("macd_hist", subSeries(line, signal))
	return r.positionSignal(boolSeries(f.Len(), func(i int) bool { return line[i] > signal[i] }))
}

func zScore(s []float64, window int) (mean, std, z []float64) {
	mean, std = rollMean(s, window, window), rollStd(s, window, window)
	z = make([]float64, len(s))
	for i := range s {
		z[i] = (s[i] - mean[i]) / std[i]
	}
	return mean, std, z
}

func meanReversion(f *Frame, p Params) *Result {
	r := newResult(f.Len())
	mean, std, z := zScore(f.Close, p.integer("lookback"))
	r.set("rolling_mean", mean)
	r.set("rolling_std", std)
	r.set("z_score", z)
	entry, exit := p.num("entry_std"), p.num("exit_std")
	return r.signals(
		func(i int) bool { return risesAbove(z, -entry, i) },
		func(i int) bool { return fallsBelow(z, exit, i) })
}

func momentum(f *Frame, p Params) *Result {
	r := newResult(f.Len())
	prev := shift(f.Close, p.integer("roc_period"))
	roc := zipSeries(f.Close, prev, func(c, b float64) float64 { return (c - b) / b * 100 })
	r.set("roc", roc)
	threshold := p.num("threshold")
	return r.signals(
		func(i int) bool { return risesAbove(roc, threshold, i) },
		func(i int) bool { return fallsBelow(roc, -threshold, i) })
}

func volumeWeighted(f *Frame, p Params) *Result {
	r := newResult(f.Len())
	period, mult := p.integer("sma_period"), p.num("vol_multiplier")
	price, volume := sma(f.Close, period), sma(f.Volume, period)
	high := boolSeries(f.Len(), func(i int) bool { return f.Volume[i] > volume[i]*mult })
	r.set("price_sma", price)
	r.set("vol_sma", volume)
	r.set("high_volume", high)
	return r.signals(
		func(i int) bool { return high[i] == 1 && crossesAbove(f.Close, price, i) },
		func(i int) bool { return high[i] == 1 && crossesBelow(f.Close, price, i) })
}

func (r *Result) emaTriple(f *Frame, p Params) (short, mid, long []float64) {
	short, mid, long = ema(f.Close, p.span("short_period")), ema(f.Close, p.span("mid_period")), ema(f.Close, p.span("long_period"))
	r.set("ema_short", short)
	r.set("ema_mid", mid)
	r.set("ema_long", long)
	return short, mid, long
}

func tripleEMA(f *Frame, p Params) *Result {
	r := newResult(f.Len())
	short, mid, long := r.emaTriple(f, p)
	return r.positionSignal(boolSeries(f.Len(), func(i int) bool { return short[i] > mid[i] && mid[i] > long[i] }))
}

func tripleEMABidir(f *Frame, p Params) *Result {
	r := newResult(f.Len())
	short, mid, long := r.emaTriple(f, p)
	position := make([]float64, f.Len())
	for i := range position {
		switch {
		case short[i] > mid[i] && mid[i] > long[i]:
			position[i] = 1
		case short[i] < mid[i] && mid[i] < long[i]:
			position[i] = -1
		}
	}
	r.positionSignal(position)
	r.Signal = clip(r.Signal, -1, 1)
	return r
}

func temaCross(f *Frame, p Params) *Result {
	r := newResult(f.Len())
	short, mid, long := r.emaTriple(f, p)
	raw := newSeries(f.Len(), nan)
	for i := range raw {
		if mid[i] > long[i] && crossesAbove(short, mid, i) {
			raw[i] = 1
		}
		if crossesBelow(short, mid, i) {
			raw[i] = 0
		}
	}
	r.positionSignal(fillNaN(ffill(raw), 0))
	r.Signal = fillNaN(r.Signal, 0)
	return r
}

func temaCrossBidir(f *Frame, p Params) *Result {
	r := newResult(f.Len())
	short, mid, long := r.emaTriple(f, p)
	raw := newSeries(f.Len(), nan)
	for i := range raw {
		up, down := mid[i] > long[i], mid[i] < long[i]
		if crossesAbove(short, mid, i) {
			raw[i] = 0
			if up {
				raw[i] = 1
			}
		}
		if crossesBelow(short, mid, i) {
			raw[i] = 0
			if down {
				raw[i] = -1
			}
		}
	}
	r.positionSignal(fillNaN(ffill(raw), 0))
	r.Signal = clip(fillNaN(r.Signal, 0), -1, 1)
	return r
}

func rsiMACDCombo(f *Frame, p Params) *Result {
	r := newResult(f.Len())
	rsi := wilderRSI(f.Close, p.span("rsi_period"))
	line, signal := macdLines(f.Close, p.span("macd_fast"), p.span("macd_slow"), p.span("macd_signal"))
	r.set("rsi", rsi)
	r.set("macd_line", line)
	r.set("macd_signal_line", signal)
	longMax, shortMin := p.num("rsi_long_max"), p.num("rsi_short_min")
	return r.signals(
		func(i int) bool { return crossesAbove(line, signal, i) && rsi[i] < longMax },
		func(i int) bool { return crossesBelow(line, signal, i) && rsi[i] > shortMin })
}

func stochRSI(f *Frame, p Params) *Result {
	r := newResult(f.Len())
	rsi := wilderRSI(f.Close, p.span("rsi_period"))
	window, kSmooth, dSmooth := p.integer("stoch_period"), p.integer("k_smooth"), p.integer("d_smooth")
	low, high := rollMin(rsi, window, window), rollMax(rsi, window, window)
	stoch := make([]float64, f.Len())
	for i := range stoch {
		stoch[i] = (rsi[i] - low[i]) / (high[i] - low[i]) * 100
	}
	k := rollMean(stoch, kSmooth, kSmooth)
	d := rollMean(k, dSmooth, dSmooth)
	r.set("rsi", rsi)
	r.set("stoch_k", k)
	r.set("stoch_d", d)
	oversold, overbought := p.num("oversold"), p.num("overbought")
	return r.signals(
		func(i int) bool { return crossesAbove(k, d, i) && k[i] < oversold },
		func(i int) bool { return crossesBelow(k, d, i) && k[i] > overbought })
}

func supertrend(f *Frame, p Params) *Result {
	r := newResult(f.Len())
	n := f.Len()
	atr := atrSeries(f, p.integer("atr_period"), atrOptions{keepPrecision: true})
	mult := p.num("multiplier")
	upper, lower := make([]float64, n), make([]float64, n)
	start := -1
	for i := range atr {
		mid := (f.High[i] + f.Low[i]) / 2
		upper[i], lower[i] = mid+float64(mult*atr[i]), mid-float64(mult*atr[i])
		if start < 0 && !isNaN(atr[i]) {
			start = i
		}
	}
	direction := make([]float64, n)
	if start < 0 {
		r.set("supertrend", newSeries(n, nan))
		r.set("st_direction", direction)
		return r
	}
	for i := start + 1; i < n; i++ {
		if !(upper[i] < upper[i-1] || f.Close[i-1] > upper[i-1]) {
			upper[i] = upper[i-1]
		}
		if !(lower[i] > lower[i-1] || f.Close[i-1] < lower[i-1]) {
			lower[i] = lower[i-1]
		}
		switch {
		case direction[i-1] <= 0 && f.Close[i] > upper[i]:
			direction[i] = 1
		case direction[i-1] <= 0:
			direction[i] = -1
		case f.Close[i] < lower[i]:
			direction[i] = -1
		default:
			direction[i] = 1
		}
	}
	line := make([]float64, n)
	for i := range line {
		line[i] = upper[i]
		if direction[i] == 1 {
			line[i] = lower[i]
		}
	}
	r.set("supertrend", line)
	r.set("st_direction", direction)
	return r.signals(
		func(i int) bool { return direction[i] == 1 && at(direction, i-1) == -1 },
		func(i int) bool { return direction[i] == -1 && at(direction, i-1) == 1 })
}

func ichimokuCloud(f *Frame, p Params) *Result {
	r := newResult(f.Len())
	midpoint := func(period int) []float64 {
		return zipSeries(rollMax(f.High, period, period), rollMin(f.Low, period, period), func(h, l float64) float64 { return (h + l) / 2 })
	}
	kijunPeriod := p.integer("kijun_period")
	tenkan, kijun, spanB := midpoint(p.integer("tenkan_period")), midpoint(kijunPeriod), midpoint(p.integer("senkou_b_period"))
	spanA := zipSeries(tenkan, kijun, func(t, k float64) float64 { return (t + k) / 2 })
	r.set("tenkan", tenkan)
	r.set("kijun", kijun)
	r.set("senkou_a", spanA)
	r.set("senkou_b", spanB)
	return r.signals(
		func(i int) bool {
			return f.Close[i] > spanA[i] && f.Close[i] > spanB[i] && crossesAbove(tenkan, kijun, i) && f.Close[i] > at(f.Close, i-kijunPeriod)
		},
		func(i int) bool {
			return f.Close[i] < spanA[i] && f.Close[i] < spanB[i] && crossesBelow(tenkan, kijun, i) && f.Close[i] < at(f.Close, i-kijunPeriod)
		})
}

func pairsSpread(f *Frame, p Params) *Result {
	r := newResult(f.Len())
	spread := append([]float64(nil), f.Close...)
	if other, ok := f.Extra["close_b"]; ok {
		spread = divSeries(f.Close, other)
	}
	mean, std, z := zScore(spread, p.integer("lookback"))
	r.set("spread", spread)
	r.set("spread_mean", mean)
	r.set("spread_std", std)
	r.set("z_score", z)
	entry, exit := p.num("entry_z"), p.num("exit_z")
	return r.signals(
		func(i int) bool { return risesAbove(z, -entry, i) },
		func(i int) bool { return fallsBelow(z, exit, i) })
}

func linregLast(lookback int) func(w []float64) float64 {
	x := make([]float64, lookback)
	for i := range x {
		x[i] = float64(i)
	}
	xMean := npMean(x)
	sq := mapSeries(x, func(v float64) float64 { return (v - xMean) * (v - xMean) })
	xVar := pairwiseSum(sq)
	return func(w []float64) float64 {
		mean := npMean(w)
		cross := make([]float64, len(w))
		for i, v := range w {
			cross[i] = (x[i] - xMean) * (v - mean)
		}
		slope := pairwiseSum(cross) / xVar
		return float64(slope*(float64(lookback)-1-xMean)) + mean
	}
}

func squeezeMomentum(f *Frame, p Params) *Result {
	r := newResult(f.Len())
	n := f.Len()
	bbPeriod, kcPeriod, lookback := p.integer("bb_period"), p.integer("kc_period"), p.integer("mom_lookback")
	mid := sma(f.Close, bbPeriod)
	bbUpper, bbLower := band(mid, rollStd(f.Close, bbPeriod, bbPeriod), p.num("bb_std"))
	atr := atrSeries(f, kcPeriod, atrOptions{keepPrecision: true})
	kcUpper, kcLower := band(ema(f.Close, float64(kcPeriod)), atr, p.num("kc_mult"))
	on := boolSeries(n, func(i int) bool { return bbLower[i] > kcLower[i] && bbUpper[i] < kcUpper[i] })
	high, low := rollMax(f.High, kcPeriod, kcPeriod), rollMin(f.Low, kcPeriod, kcPeriod)
	delta := make([]float64, n)
	for i := range delta {
		delta[i] = f.Close[i] - ((high[i]+low[i])/2+mid[i])/2
	}
	mom := rollApply(delta, lookback, linregLast(lookback))
	r.set("squeeze_on", on)
	r.set("squeeze_mom", mom)
	fired := func(i int) bool { return on[i] == 0 && at(on, i-1) == 1 }
	return r.signals(
		func(i int) bool { return fired(i) && mom[i] > 0 && mom[i] > at(mom, i-1) },
		func(i int) bool { return fired(i) && mom[i] < 0 && mom[i] < at(mom, i-1) })
}

func onFirst(cond func(i int) bool) func(i int) bool {
	return func(i int) bool { return cond(i) && (i == 0 || !cond(i-1)) }
}

func breakout(f *Frame, p Params) *Result {
	r := newResult(f.Len())
	lookback, mult := p.integer("lookback"), p.num("atr_multiplier")
	high, low := rollMax(f.High, lookback, lookback), rollMin(f.Low, lookback, lookback)
	tr := trueRange(f.High, f.Low, f.Close)
	atr := atrFromTrueRange(tr, p.integer("atr_period"), atrOptions{})
	r.set("high_roll", high)
	r.set("low_roll", low)
	r.set("atr", atr)
	return r.signals(
		onFirst(func(i int) bool { return f.Close[i] > at(high, i-1) && tr[i] > atr[i]*mult }),
		onFirst(func(i int) bool { return f.Close[i] < at(low, i-1) && tr[i] > atr[i]*mult }))
}

func atrBreakout(f *Frame, p Params) *Result {
	r := newResult(f.Len())
	atr := atrSeries(f, p.integer("atr_period"), atrOptions{})
	r.set("atr", atr)
	upper, lower := band(shift(f.Close, 1), atr, p.num("multiplier"))
	return r.signals(
		func(i int) bool { return crossesAbove(f.Close, upper, i) },
		func(i int) bool { return crossesBelow(f.Close, lower, i) })
}

func heikinAshiEMA(f *Frame, p Params) *Result {
	r := newResult(f.Len())
	n := f.Len()
	haClose := make([]float64, n)
	for i := range haClose {
		haClose[i] = (f.Open[i] + f.High[i] + f.Low[i] + f.Close[i]) / 4
	}
	haOpen := append([]float64(nil), haClose...)
	for i := 1; i < n; i++ {
		haOpen[i] = (haOpen[i-1] + haClose[i-1]) / 2
	}
	haHigh, haLow := rowMax(f.High, haOpen, haClose), rowMin(f.Low, haOpen, haClose)
	trend := ema(haClose, p.span("ema_period"))
	bullish := boolSeries(n, func(i int) bool { return haClose[i] > haOpen[i] && haLow[i] == haOpen[i] })
	bearish := boolSeries(n, func(i int) bool { return haClose[i] < haOpen[i] && haHigh[i] == haOpen[i] })
	r.set("ha_open", haOpen)
	r.set("ha_close", haClose)
	r.set("ha_high", haHigh)
	r.set("ha_low", haLow)
	r.set("ha_ema", trend)
	r.set("ha_bullish", bullish)
	r.set("ha_bearish", bearish)
	confirmation := p.integer("confirmation")
	if confirmation < 0 {
		p.refuse("confirmation", "0 or greater")
	}
	bull, bear := rollSum(bullish, confirmation, confirmation), rollSum(bearish, confirmation, confirmation)
	want := float64(confirmation)
	return r.signals(
		onFirst(func(i int) bool { return bull[i] == want && haClose[i] > trend[i] }),
		onFirst(func(i int) bool { return bear[i] == want && haClose[i] < trend[i] }))
}

func orderBlocks(f *Frame, p Params) *Result {
	r := newResult(f.Len())
	atr := atrSeries(f, p.integer("atr_period"), atrOptions{keepPrecision: true})
	mult, lookback, maxAge := p.num("displacement_mult"), p.integer("ob_lookback"), p.num("max_ob_age")
	type block struct {
		bull, touched bool
		high, low     float64
		birth         int
	}
	var active []block
	for i := 1; i < f.Len(); i++ {
		if isNaN(atr[i]) {
			continue
		}
		if math.Abs(f.Close[i]-f.Open[i]) > mult*atr[i] {
			bullish := f.Close[i] > f.Open[i]
			for j := i - 1; j >= max(i-lookback-1, 0); j-- {
				if (bullish && f.Close[j] < f.Open[j]) || (!bullish && f.Close[j] > f.Open[j]) {
					active = append(active, block{bull: bullish, high: f.High[j], low: f.Low[j], birth: i})
					break
				}
			}
		}
		kept := active[:0]
		for _, b := range active {
			switch {
			case float64(i-b.birth) > maxAge, b.bull && f.Close[i] < b.low, !b.bull && f.Close[i] > b.high:
				continue
			case b.touched:
			case b.bull && f.Low[i] <= b.high:
				r.Signal[i], b.touched = 1, true
			case !b.bull && f.High[i] >= b.low:
				r.Signal[i], b.touched = -1, true
			}
			kept = append(kept, b)
		}
		active = kept
	}
	return r
}

func vwapReversion(f *Frame, p Params) *Result {
	r := newResult(f.Len())
	n := f.Len()
	for i := 1; i < n; i++ {
		if f.TimeMS[i] == f.TimeMS[i-1] {
			panic(&paramError{fmt.Sprintf("candle time_ms %d is repeated", f.TimeMS[i])})
		}
	}
	day := f.dayKeys(time.UTC)
	vwap := divSeries(groupCumSum(mulSeries(f.typicalPrice(), f.Volume), day), groupCumSum(f.Volume, day))
	std := make([]float64, 0, n)
	for start := 0; start < n; {
		end := start + 1
		for end < n && day[end] == day[start] {
			end++
		}
		std = append(std, rollStd(subSeries(f.Close[start:end], vwap[start:end]), end-start, 1)...)
		start = end
	}
	std = fillNaN(std, 0)
	r.set("vwap", vwap)
	r.set("vwap_std", std)
	upper, lower := band(vwap, std, p.num("entry_std"))
	return r.signals(
		func(i int) bool { return crossesBelow(f.Close, lower, i) },
		func(i int) bool { return crossesAbove(f.Close, upper, i) })
}

func parabolicSAR(f *Frame, p Params) *Result {
	r := newResult(f.Len())
	n := f.Len()
	iaf, step, limit := p.num("iaf"), p.num("af_step"), p.num("max_af")
	if n < 2 {
		r.set("sar", newSeries(n, nan))
		return r
	}
	sar, trend := make([]float64, n), make([]float64, n)
	sar[0], trend[0] = f.Low[0], 1
	extreme, accel := f.High[0], iaf
	for i := 1; i < n; i++ {
		next := sar[i-1] + float64(accel*(extreme-sar[i-1]))
		up := trend[i-1] == 1
		for back := 1; back <= 2 && i-back >= 0; back++ {
			if up {
				next = math.Min(next, f.Low[i-back])
			} else {
				next = math.Max(next, f.High[i-back])
			}
		}
		if up && f.Low[i] < next {
			trend[i], sar[i], extreme, accel = -1, extreme, f.Low[i], iaf
			continue
		}
		if !up && f.High[i] > next {
			trend[i], sar[i], extreme, accel = 1, extreme, f.High[i], iaf
			continue
		}
		trend[i], sar[i] = trend[i-1], next
		prev := extreme
		if up {
			extreme = math.Max(extreme, f.High[i])
		} else {
			extreme = math.Min(extreme, f.Low[i])
		}
		if extreme != prev {
			accel = math.Min(accel+step, limit)
		}
	}
	r.set("sar", sar)
	return r.signals(
		func(i int) bool { return trend[i] == 1 && at(trend, i-1) == -1 },
		func(i int) bool { return trend[i] == -1 && at(trend, i-1) == 1 })
}
