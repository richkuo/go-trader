package strategyengine

import (
	"math"
	"sort"
	"time"
)

func init() {
	for name, run := range map[string]func(*Frame, Params) *Result{
		"amd_ifvg":            amdInversion,
		"liquidity_sweeps":    liquiditySweeps,
		"range_scalper":       rangeScalper,
		"analog_retrieval":    analogRetrieval,
		"consolidation_range": consolidationRange,
	} {
		registerOpen(name, openStrategy{run: run})
	}
	registerOpen("sweep_squeeze_combo", openStrategy{run: sweepSqueezeCombo, implicit: Params{"confirmation": 1.0, "bb_period": 20.0, "bb_std": 2.0,
		"kc_period": 20.0, "kc_mult": 1.5, "mom_lookback": 12.0, "rsi_period": 14.0, "stoch_period": 14.0, "k_smooth": 3.0, "d_smooth": 3.0, "overbought": 80.0, "oversold": 20.0}})
	registerOpen("inversion_fvg", openStrategy{
		run:  func(f *Frame, p Params) *Result { return inversionGap(f, p, true) },
		spot: func(f *Frame, p Params) *Result { return inversionGap(f, p, false) },
		validate: func(p Params) error {
			return atMost("max_gap_age + retest_window + 15", inversionHistory(p), 200)
		},
	})
}

func floatMod(a, b float64) float64 { return a - math.Floor(a/b)*b }

func hourInWindow(hour, start, end float64) bool {
	if end == 0 {
		end = 24
	}
	if start = floatMod(start, 24); start < end {
		return hour >= start && hour < end
	}
	return hour >= start || hour < floatMod(end, 24)
}

func amdInversion(f *Frame, p Params) *Result {
	r, n := newResult(f.Len()), f.Len()
	c := r.empty("", "asian_high", "asian_low", "ifvg_high", "ifvg_low")
	direction := make([]float64, n)
	r.set("sweep_dir", direction)
	if n < 3 {
		return r
	}
	asianStart, asianEnd, londonStart, londonEnd := p.num("asian_start_hour"), p.num("asian_end_hour"), p.num("london_start_hour"), p.num("london_end_hour")
	minGap, sweepShare := p.num("min_ifvg_pct"), p.num("sweep_threshold_pct")
	zone, err := time.LoadLocation(p.text("session_tz"))
	if err != nil {
		p.refuse("session_tz", "a time zone name")
	}
	hours := make([]float64, n)
	var days []int64
	rows := map[int64][]int{}
	for i, ms := range f.TimeMS {
		_, offset := time.UnixMilli(ms).In(zone).Zone()
		local := ms + int64(offset)*1000
		hours[i] = float64(floorMod(local, dayMS) / hourMS)
		day := floorDiv(local-int64(floatMod(asianStart, 24)*float64(hourMS)), dayMS)
		if rows[day] == nil {
			days = append(days, day)
		}
		rows[day] = append(rows[day], i)
	}
	for _, day := range days {
		var asian, london []int
		for _, i := range rows[day] {
			if hourInWindow(hours[i], asianStart, asianEnd) {
				asian = append(asian, i)
			}
			if hourInWindow(hours[i], londonStart, londonEnd) {
				london = append(london, i)
			}
		}
		if len(asian) < 2 {
			continue
		}
		high, low := math.Inf(-1), math.Inf(1)
		for _, i := range asian {
			high, low = math.Max(high, f.High[i]), math.Min(low, f.Low[i])
		}
		if high-low <= 0 {
			continue
		}
		for _, i := range rows[day] {
			c[0][i], c[1][i] = high, low
		}
		if len(london) < 3 {
			continue
		}
		reach := float64((high - low) * sweepShare)
		under, over := -1, -1
		repeated := func(rows []int, k int) bool { return k > 0 && f.TimeMS[rows[k]] == f.TimeMS[rows[k-1]] }
		for k, i := range london {
			// Python reads each candle by its time until it has both sweeps, so it stops at a repeated time.
			if (under < 0 || over < 0) && (repeated(london, k) || (k+1 < len(london) && repeated(london, k+1))) {
				panic(&paramError{"two candles of one session have the same time"})
			}
			if under < 0 && f.Low[i] < low-reach {
				under = i
			}
			if over < 0 && f.High[i] > high+reach {
				over = i
			}
		}
		bias, sweep := 0.0, 0
		switch {
		case under >= 0 && (over < 0 || f.TimeMS[under] <= f.TimeMS[over]):
			bias, sweep = -1, under
		case over >= 0:
			bias, sweep = 1, over
		default:
			continue
		}
		for _, i := range london {
			direction[i] = bias
		}
		var later []int
		for _, i := range rows[day] {
			if f.TimeMS[i] >= f.TimeMS[sweep] {
				later = append(later, i)
			}
		}
		for k := range later {
			if repeated(later, k) {
				panic(&paramError{"two candles of one session have the same time"})
			}
		}
		type gap struct {
			low, high float64
			at        int
		}
		var gaps []gap
		for k := 2; k < len(later); k++ {
			a, b := later[k-2], later[k]
			g := gap{low: f.High[a], high: f.Low[b], at: k}
			if bias == 1 {
				g.low, g.high = f.High[b], f.Low[a]
			}
			if middle := (g.high + g.low) / 2; g.low < g.high && middle > 0 && (g.high-g.low)/middle*100 >= minGap {
				gaps = append(gaps, g)
			}
		}
		for k := 1; k < len(later) && len(gaps) > 0; k++ {
			i := later[k]
			best, distance := gap{at: -1}, math.Inf(1)
			for _, g := range gaps {
				if d := math.Abs(f.Close[i] - (g.low+g.high)/2); g.at < k && (best.at < 0 || d < distance) {
					best, distance = g, d
				}
			}
			long := bias == -1 && f.Low[i] <= best.high && f.Close[i] >= best.low
			short := bias == 1 && f.High[i] >= best.low && f.Close[i] <= best.high
			if best.at < 0 || !long && !short {
				continue
			}
			r.Signal[i] = -bias
			for _, j := range rows[day] {
				if f.TimeMS[j] >= f.TimeMS[i] {
					c[2][j], c[3][j] = best.high, best.low
				}
			}
			break
		}
	}
	return r
}

func sweepSignals(f *Frame, lookback int) []float64 {
	n := f.Len()
	signal := make([]float64, n)
	if n < lookback*2+1 {
		return signal
	}
	swingHigh, swingLow := nan, nan
	for i := range signal {
		before := okValue(i > 0, at(signal, i-1))
		if f.High[i] > swingHigh && f.Close[i] < swingHigh && before != -1 {
			signal[i], swingHigh = -1, nan
		}
		if f.Low[i] < swingLow && f.Close[i] > swingLow && before != 1 {
			signal[i], swingLow = 1, nan
		}
		if k := i - lookback - 1; k >= lookback {
			span := f.High[k-lookback : k+lookback+1]
			if f.High[k] == highest(span) {
				swingHigh = f.High[k]
			}
			if span = f.Low[k-lookback : k+lookback+1]; f.Low[k] == lowest(span) {
				swingLow = f.Low[k]
			}
		}
	}
	return signal
}

func liquiditySweeps(f *Frame, p Params) *Result {
	return &Result{Signal: sweepSignals(f, p.integer("swing_lookback"))}
}

func sweepSqueezeCombo(f *Frame, p Params) *Result {
	for _, name := range []string{"bb_period", "mom_lookback", "stoch_period", "k_smooth", "d_smooth"} {
		p.window(name)
	}
	p.span("kc_period")
	r, n := newResult(f.Len()), f.Len()
	votes := [3][]float64{sweepSignals(f, p.integer("swing_lookback")), squeezeMomentum(f, p).Signal, stochRSI(f, p).Signal}
	buys, sells := make([]float64, n), make([]float64, n)
	need := p.num("min_agree")
	for i := range r.Signal {
		for _, v := range votes {
			buys[i] += flag01(v[i] == 1)
			sells[i] += flag01(v[i] == -1)
		}
		if sells[i] >= need {
			r.Signal[i] = -1
		} else if buys[i] >= need {
			r.Signal[i] = 1
		}
	}
	r.set("ls_signal", votes[0])
	r.set("sq_signal", votes[1])
	r.set("sr_signal", votes[2])
	r.set("buy_votes", buys)
	r.set("sell_votes", sells)
	return r
}

func rangeScalper(f *Frame, p Params) *Result {
	r, n := newResult(f.Len()), f.Len()
	period := p.integer("bb_period")
	mid := sma(f.Close, period)
	upper, lower := band(mid, rollStd(f.Close, period, period), p.num("bb_std"))
	volume, rsi := sma(f.Volume, period), wilderRSI(f.Close, p.span("rsi_period"))
	ratio, narrow := p.num("vol_ratio"), p.num("bw_threshold")
	width := make([]float64, n)
	for i := range width {
		width[i] = okValue(mid[i] != 0, (upper[i]-lower[i])/mid[i])
	}
	quiet := boolSeries(n, func(i int) bool { return f.Volume[i] < volume[i]*ratio })
	inRange := boolSeries(n, func(i int) bool { return width[i] < narrow && quiet[i] == 1 })
	for name, s := range map[string][]float64{"bb_mid": mid, "bb_upper": upper, "bb_lower": lower, "bb_bandwidth": width, "vol_sma": volume,
		"low_volume": quiet, "in_range": inRange, "rsi": rsi} {
		r.set(name, s)
	}
	oversold, overbought := p.num("rsi_os"), p.num("rsi_ob")
	return r.signals(
		func(i int) bool {
			return f.Close[i] <= lower[i] && at(f.Close, i-1) > at(lower, i-1) && rsi[i] < oversold && inRange[i] == 1
		},
		func(i int) bool {
			return f.Close[i] >= upper[i] && at(f.Close, i-1) < at(upper, i-1) && rsi[i] > overbought && inRange[i] == 1
		})
}

func consolidationRange(f *Frame, p Params) *Result {
	r, n := newResult(f.Len()), f.Len()
	bars, limit, edge := p.integer("min_bars"), p.num("box_width_pct"), p.num("edge_entry_frac")
	top, bottom := rollMax(f.High, bars, bars), rollMin(f.Low, bars, bars)
	mid := make([]float64, n)
	for i := range mid {
		mid[i] = (top[i] + bottom[i]) / 2
	}
	inRange := boolSeries(n, func(i int) bool { return mid[i] != 0 && (top[i]-bottom[i])/mid[i] <= limit })
	place := func(i int) float64 {
		return okValue(top[i] != bottom[i], (f.Close[i]-bottom[i])/(top[i]-bottom[i]))
	}
	r.set("box_top", top)
	r.set("box_bottom", bottom)
	r.set("box_mid", mid)
	r.set("in_range", inRange)
	return r.signals(
		func(i int) bool { return inRange[i] == 1 && place(i) <= edge },
		func(i int) bool { return inRange[i] == 1 && place(i) >= 1-edge })
}

// analogFeatures describes each bar with five numbers. A row with a missing number cannot be a neighbor.
func analogFeatures(f *Frame, atr []float64, window, baseline int) [5][]float64 {
	n := f.Len()
	move := diff(f.Close, window)
	path := rollSum(mapSeries(diff(f.Close, 1), math.Abs), window, window)
	fast, slow := ema(f.Close, float64(window)), ema(f.Close, float64(4*window))
	var out [5][]float64
	for k := range out {
		out[k] = make([]float64, n)
	}
	root := math.Sqrt(float64(window))
	for i := range move {
		if path[i] > 0 {
			out[0][i] = move[i] / path[i]
		}
		out[1][i] = move[i] / float64(atr[i]*root)
		out[2][i] = atr[i] / f.Close[i]
		out[4][i] = (fast[i] - slow[i]) / atr[i]
	}
	usual := newSeries(n, nan)
	if baseline > 0 {
		usual = sma(out[2], baseline)
	}
	out[3] = divSeries(out[2], usual)
	for _, s := range out {
		for i, v := range s {
			if math.IsInf(v, 0) {
				s[i] = nan
			}
		}
	}
	return out
}

func analogRetrieval(f *Frame, p Params) *Result {
	r, n := newResult(f.Len()), f.Len()
	window, horizon, neighbors, baseline := p.integer("feat_window"), p.integer("horizon"), p.integer("k_neighbors"), p.window("vol_baseline")
	least, most, minT, minEdge := math.Max(p.num("min_index"), 1), p.num("max_index"), p.num("min_t_stat"), p.num("min_edge_atr")
	atr := atrSeries(f, p.integer("atr_period"), atrOptions{})
	c := r.empty("analog_", "mean_fwd", "t_stat")
	used := make([]float64, n)
	r.set("analog_k", used)
	r.set("atr", atr)
	features := analogFeatures(f, atr, window, baseline)
	var means, deviations [5][]float64
	for k, s := range features {
		means[k], deviations[k] = rollMean(s, n, 2), rollStd(s, n, 2)
	}
	complete := func(i int) bool {
		return finite(features[0][i], features[1][i], features[2][i], features[3][i], features[4][i])
	}
	var known []int
	for i := range r.Signal {
		if j := i - horizon; j >= 0 && complete(j) {
			known = append(known, j)
		}
		if !complete(i) || float64(len(known)) < least {
			continue
		}
		rows := known
		if most != 0 && float64(len(rows)) > most {
			start := -p.integer("max_index")
			if start < 0 {
				start += len(rows)
			}
			rows = rows[min(max(start, 0), len(rows)):]
		}
		var mean, scale [5]float64
		usable := true
		for k := range mean {
			mean[k], scale[k] = means[k][i], deviations[k][i]
			usable = usable && !isNaN(mean[k]) && !isNaN(scale[k])
			if !(scale[k] > 0) {
				scale[k] = 1
			}
		}
		if !usable {
			continue
		}
		distance := make([]float64, len(rows))
		order := make([]int, len(rows))
		for m, j := range rows {
			total := 0.0
			for k, s := range features {
				d := (s[j]-mean[k])/scale[k] - (s[i]-mean[k])/scale[k]
				total += float64(d * d)
			}
			distance[m], order[m] = math.Sqrt(total), m
		}
		sort.SliceStable(order, func(a, b int) bool { return distance[order[a]] < distance[order[b]] })
		var moves []float64
		for _, m := range order[:min(neighbors, len(order))] {
			j := rows[m]
			if v := f.Close[j+horizon]/f.Close[j] - 1; !isNaN(v) {
				moves = append(moves, v)
			}
		}
		if len(moves) < 2 {
			continue
		}
		count := float64(len(moves))
		average := npMean(moves)
		spread := math.Sqrt(pairwiseSum(mapSeries(moves, func(v float64) float64 { return (v - average) * (v - average) })) / (count - 1))
		t := average / (spread / math.Sqrt(count))
		if spread == 0 {
			t = okValue(average != 0, math.Copysign(math.Inf(1), average))
		}
		c[0][i], c[1][i], used[i] = average, t, count
		if math.Abs(average) >= minEdge*features[2][i]*math.Sqrt(float64(horizon)) && math.Abs(t) >= minT {
			r.Signal[i] = -1
			if average > 0 {
				r.Signal[i] = 1
			}
		}
	}
	return r
}

const inversionATRPeriod = 14

func inversionHistory(p Params) int {
	return p.integer("max_gap_age") + p.integer("retest_window") + inversionATRPeriod + 1
}

type inversionZone struct {
	gap, armed, event       int
	bottom, top, level, atr float64
	qualified               bool
}

func inversionGap(f *Frame, p Params, allowShort bool) *Result {
	r, n := newResult(f.Len()), f.Len()
	minGap, maxAge, retest, entry, need := p.num("min_fvg_atr"), p.integer("max_gap_age"), p.integer("retest_window"), p.num("entry_level"), inversionHistory(p)
	sides := [2]string{"long", "short"}
	var cols [2][][]float64
	for k, side := range sides {
		cols[k] = r.empty("invfvg_"+side+"_", "zone_bottom", "zone_top", "level", "gap_atr", "gap_ts_ms", "armed_ts_ms", "bars_since_armed", "qualified")
	}
	r.settings("invfvg_", map[string]float64{"min_fvg_atr": minGap, "max_gap_age": float64(maxAge), "retest_window": float64(retest), "entry_level": entry,
		"required_history": float64(need), "short_entries": flag01(allowShort)})
	rows := reasonSeries(n, func(i int) string {
		switch {
		case nonpositivePrice(f, i):
			return "nonpositive_price"
		case badOHLC(f, i):
			return "inconsistent_ohlc"
		}
		return ""
	})
	steps := reasonSeries(n, func(i int) string {
		if outOfOrder(f, i) {
			return "timestamp_order"
		}
		return ""
	})
	tr, broken := trueRange(f.High, f.Low, f.Close), make([]bool, n)
	latest := [2]map[int]*inversionZone{{}, {}}
	for i := inversionATRPeriod; i < n; i++ {
		atr := orderedSum(window(tr, i, inversionATRPeriod)) / inversionATRPeriod
		if broken[i] = !finite(atr); broken[i] {
			continue
		}
		z := &inversionZone{gap: i, armed: -1, event: -1, atr: atr}
		side := 1
		switch {
		case f.Low[i] > f.High[i-2]:
			z.bottom, z.top = f.High[i-2], f.Low[i]
		case f.High[i] < f.Low[i-2]:
			z.bottom, z.top, side = f.High[i], f.Low[i-2], 0
		default:
			continue
		}
		width, least := z.top-z.bottom, minGap*atr
		if broken[i] = !finite(width, least); broken[i] || !(width > 0 && width >= least) {
			continue
		}
		long, short := z.bottom+float64(entry*width), z.top-float64(entry*width)
		if broken[i] = !finite(long, short); broken[i] {
			continue
		}
		if z.level = short; side == 0 {
			z.level = long
		}
		for k := i + 1; k <= min(i+maxAge, n-1) && z.armed < 0; k++ {
			if side == 0 && f.Close[k] > z.top || side == 1 && f.Close[k] < z.bottom {
				z.armed = k
			}
		}
		if z.armed < 0 {
			continue
		}
		for k := z.armed + 1; k <= min(z.armed+retest, n-1) && z.event < 0; k++ {
			cleared := side == 0 && f.Close[k] < z.bottom || side == 1 && f.Close[k] > z.top
			z.qualified = !cleared && f.Low[k] <= z.level && z.level <= f.High[k]
			if cleared || z.qualified {
				z.event = k
			}
		}
		// Gaps come in row order, so the newest gap that arms on a bar replaces an older one.
		latest[side][z.armed] = z
	}
	rowClean, stepClean, derived := countReasons(rows), countReasons(steps), countBad(n, func(i int) bool { return broken[i] })
	times := f.rawTimes()
	var newest [2]*inversionZone
	valid, reasons := make([]bool, n), make([]string, n)
	for i := range reasons {
		var state [2]string
		for k := range newest {
			if z := latest[k][i]; z != nil {
				newest[k] = z
			}
			switch z := newest[k]; {
			case z == nil || i > z.armed+retest || z.event >= 0 && z.event < i:
			case z.armed == i:
				state[k] = "armed_now"
			case z.event != i:
				state[k] = "armed"
			case z.qualified:
				state[k] = "qualified"
			default:
				state[k] = "cleared"
			}
		}
		if valid[i] = rowClean.clear(i, need) && stepClean.clear(i, need-1) && derived.clear(i, need-inversionATRPeriod); !valid[i] {
			lo := i - need + 1
			if reasons[i] = newestReason(reasonWindow{rows, lo, i}, reasonWindow{steps, lo + 1, i}); reasons[i] == "" {
				reasons[i] = "nonfinite_derived"
				if lo < 0 {
					reasons[i] = "insufficient_history"
				}
			}
			continue
		}
		either := func(name string) bool { return state[0] == name || state[1] == name }
		switch {
		case state[0] == "qualified" && state[1] == "qualified":
			reasons[i] = "both_sides_qualified"
		case state[0] == "qualified":
			r.Signal[i], reasons[i] = 1, "entry_long"
		case state[1] == "qualified" && allowShort:
			r.Signal[i], reasons[i] = -1, "entry_short"
		case state[1] == "qualified":
			reasons[i] = "short_suppressed_spot"
		case either("armed_now"):
			reasons[i] = "zone_armed_this_bar"
		case either("cleared"):
			reasons[i] = "zone_invalidated"
		case either("armed"):
			reasons[i] = "awaiting_retest"
		default:
			reasons[i] = "no_armed_zone"
		}
		for k, z := range newest {
			cols[k][7][i] = flag01(state[k] == "qualified")
			if state[k] == "" {
				continue
			}
			for j, v := range []float64{z.bottom, z.top, z.level, z.atr, times[z.gap], times[z.armed], float64(i - z.armed)} {
				cols[k][j][i] = v
			}
		}
	}
	return r.finish("invfvg_", valid, reasons, map[string]float64{"entry_long": 1, "entry_short": -1, "no_armed_zone": 0, "awaiting_retest": 2, "zone_armed_this_bar": 3,
		"zone_invalidated": 4, "short_suppressed_spot": 5, "both_sides_qualified": 6, "insufficient_history": 10, "nonpositive_price": 13, "inconsistent_ohlc": 15,
		"timestamp_order": 17, "nonfinite_derived": 18})
}
