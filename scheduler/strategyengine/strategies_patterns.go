package strategyengine

import (
	"math"
)

func init() {
	registerOpen("chart_pattern", openStrategy{run: chartPattern})
}

type patternMatch struct {
	bar    int
	signal float64
}

// swings holds the confirmed swing highs and lows of a frame. Each detector mirrors one detector of chart_patterns.py.
type swings struct {
	f           *Frame
	high, low   []float64
	highs, lows []int
	tolerance   float64
	lookback    int
	atr         []float64
}

func swingPoints(s []float64, lookback int, extreme func([]float64) float64) ([]float64, []int) {
	out, found := newSeries(len(s), nan), []int(nil)
	before := false
	for i := lookback; i < len(s)-lookback; i++ {
		swing := s[i] == extreme(s[i-lookback:i+lookback+1])
		if swing && !before {
			out[i], found = s[i], append(found, i)
		}
		before = swing
	}
	return out, found
}

func pick(s []float64, rows []int) []float64 {
	out := make([]float64, len(rows))
	for i, k := range rows {
		out[i] = s[k]
	}
	return out
}

func between(rows []int, from, to int) []int {
	var out []int
	for _, i := range rows {
		if i > from && i < to {
			out = append(out, i)
		}
	}
	return out
}

func apart(a, b, tolerance float64) bool { return math.Abs(a-b)/math.Max(a, 1e-9) > tolerance }

func (s *swings) firstClose(from, to int, hit func(i int) bool, signal float64) []patternMatch {
	for i := from; i < to; i++ {
		if hit(i) {
			return []patternMatch{{i, signal}}
		}
	}
	return nil
}

// peaks returns the matches of the patterns that need count swings of nearly equal height and a close beyond the neckline.
// top is true for the bearish form. neckline returns false when the swings do not form the pattern.
func (s *swings) peaks(top bool, count int, neckline func(peaks, valleys []float64) (float64, bool)) (out []patternMatch) {
	peaks, valleys, high, low, signal := s.highs, s.lows, s.high, s.low, -1.0
	if !top {
		peaks, valleys, high, low, signal = s.lows, s.highs, s.low, s.high, 1
	}
	for k := 0; k+count <= len(peaks); k++ {
		group := peaks[k : k+count]
		inner := between(valleys, group[0], group[count-1])
		if len(inner) == 0 {
			continue
		}
		level, ok := neckline(pick(high, group), pick(low, inner))
		if !ok {
			continue
		}
		out = append(out, s.firstClose(group[count-1]+s.lookback+1, s.f.Len(), func(i int) bool {
			return top && s.f.Close[i] < level || !top && s.f.Close[i] > level
		}, signal)...)
	}
	return out
}

func (s *swings) flags(bull bool) (out []patternMatch) {
	const poleMin, poleMax, flagMin, flagMax = 5, 20, 5, 30
	f, n := s.f, s.f.Len()
	if n < poleMin+flagMin+10 {
		return nil
	}
	tips, level, signal := s.highs, s.high, 1.0
	if !bull {
		tips, level, signal = s.lows, s.low, -1
	}
	for _, tip := range tips {
		if tip < poleMin || tip >= n-flagMin {
			continue
		}
		from := max(0, tip-poleMax)
		base := from
		for i := from; i < tip; i++ {
			if bull && f.Close[i] < f.Close[base] || !bull && f.Close[i] > f.Close[base] {
				base = i
			}
		}
		if tip-base < poleMin {
			continue
		}
		pole := level[tip] - f.Close[base]
		if !bull {
			pole = f.Close[base] - level[tip]
		}
		if s.atr[tip] > 0 && pole < 2*s.atr[tip] {
			continue
		}
		end := min(tip+flagMax, n-1) + 1
		if end-tip < flagMin {
			continue
		}
		top, bottom := highest(f.High[tip:end]), lowest(f.Low[tip:end])
		if top-bottom > 0.5*pole {
			continue
		}
		out = append(out, s.firstClose(tip+max(flagMin, s.lookback+1), end, func(i int) bool {
			return bull && f.Close[i] > top || !bull && f.Close[i] < bottom
		}, signal)...)
	}
	return out
}

func fitSlope(rows []int, values []float64) float64 {
	x := make([]float64, len(rows))
	for i, v := range rows {
		x[i] = float64(v)
	}
	xMean, yMean := npMean(x), npMean(values)
	squares, cross := make([]float64, len(x)), make([]float64, len(x))
	for i := range x {
		squares[i], cross[i] = (x[i]-xMean)*(x[i]-xMean), (x[i]-xMean)*(values[i]-yMean)
	}
	if spread := pairwiseSum(squares); spread != 0 {
		return pairwiseSum(cross) / spread
	}
	return 0
}

func (s *swings) triangles(kind string) (out []patternMatch) {
	const flat = 0.0001
	f := s.f
	for _, points := range []int{2, 3, 4} {
		if len(s.highs) < points || len(s.lows) < points {
			continue
		}
		tops, bottoms := s.highs[len(s.highs)-points:], s.lows[len(s.lows)-points:]
		high, low := pick(s.high, tops), pick(s.low, bottoms)
		highSlope, lowSlope, highMean, lowMean := fitSlope(tops, high), fitSlope(bottoms, low), npMean(high), npMean(low)
		price := (highMean + lowMean) / 2
		if price <= 0 {
			continue
		}
		highTilt, lowTilt := highSlope/price, lowSlope/price
		end := max(tops[points-1], bottoms[points-1])
		from, to := end+s.lookback+1, min(end+20, f.Len())
		switch kind {
		case "ascending":
			if math.Abs(highTilt) <= flat && lowTilt > flat {
				out = append(out, s.firstClose(from, to, func(i int) bool { return f.Close[i] > highMean }, 1)...)
			}
		case "descending":
			if math.Abs(lowTilt) <= flat && highTilt < -flat {
				out = append(out, s.firstClose(from, to, func(i int) bool { return f.Close[i] < lowMean }, -1)...)
			}
		case "symmetrical":
			if highTilt >= -flat || lowTilt <= flat {
				continue
			}
			center := func(rows []int) float64 {
				total := 0.0
				for _, i := range rows {
					total += float64(i)
				}
				return total / float64(len(rows))
			}
			highCenter, lowCenter := center(tops), center(bottoms)
			for i := from; i < to; i++ {
				if f.Close[i] > highMean+float64(highSlope*(float64(i)-highCenter)) {
					out = append(out, patternMatch{i, 1})
					break
				}
				if f.Close[i] < lowMean+float64(lowSlope*(float64(i)-lowCenter)) {
					out = append(out, patternMatch{i, -1})
					break
				}
			}
		}
	}
	return out
}

func (s *swings) cups() (out []patternMatch) {
	f := s.f
	if len(s.highs) < 3 || len(s.lows) < 1 {
		return nil
	}
	for k := 0; k < len(s.highs)-2; k++ {
		leftBar := s.highs[k]
		left := s.high[leftBar]
		for _, rightBar := range s.highs[k+1:] {
			right := s.high[rightBar]
			inner := between(s.lows, leftBar, rightBar)
			if apart(left, right, s.tolerance) || len(inner) == 0 {
				continue
			}
			rim := (left + right) / 2
			depth := rim - lowest(pick(s.low, inner))
			end := min(rightBar+20, f.Len())
			if depth/math.Max(rim, 1e-9) < 0.10 || end <= rightBar+2 || rim-lowest(f.Close[rightBar:end]) > 0.5*depth {
				continue
			}
			level := math.Max(left, right)
			out = append(out, s.firstClose(rightBar+s.lookback+1, min(end+10, f.Len()), func(i int) bool { return f.Close[i] > level }, 1)...)
			// Python stops at this right rim when any cup is found so far, also one of an earlier left rim.
			if len(out) > 0 {
				break
			}
		}
	}
	return out
}

func (s *swings) matches() (out []patternMatch) {
	level := func(extreme func([]float64) float64) func(peaks, valleys []float64) (float64, bool) {
		return func(peaks, valleys []float64) (float64, bool) {
			if len(peaks) == 2 {
				return extreme(valleys), !apart(peaks[0], peaks[1], s.tolerance)
			}
			average := (peaks[0] + peaks[1] + peaks[2]) / 3
			for _, v := range peaks {
				if math.Abs(v-average)/math.Max(average, 1e-9) > s.tolerance {
					return 0, false
				}
			}
			return extreme(valleys), true
		}
	}
	shoulders := func(beyond func(v, other float64) bool) func(peaks, valleys []float64) (float64, bool) {
		return func(peaks, valleys []float64) (float64, bool) {
			return npMean(valleys), beyond(peaks[1], peaks[0]) && beyond(peaks[1], peaks[2]) && !apart(peaks[0], peaks[2], s.tolerance)
		}
	}
	for _, found := range [][]patternMatch{
		s.peaks(true, 2, level(lowest)), s.peaks(false, 2, level(highest)), s.peaks(true, 3, level(lowest)), s.peaks(false, 3, level(highest)),
		s.peaks(true, 3, shoulders(above)), s.peaks(false, 3, shoulders(below)), s.flags(true), s.flags(false),
		s.triangles("ascending"), s.triangles("descending"), s.triangles("symmetrical"), s.cups(),
	} {
		out = append(out, found...)
	}
	return out
}

// higherTimeframeTrend is the trend and the count of complete higher-timeframe candles at each row.
func higherTimeframeTrend(f *Frame, factor int, fastSpan, slowSpan float64) (trend, count []float64) {
	h := f.resample(factor)
	if h.frame.Len() == 0 {
		return make([]float64, f.Len()), make([]float64, f.Len())
	}
	fast, slow := ema(h.frame.Close, fastSpan), ema(h.frame.Close, slowSpan)
	trend, count = make([]float64, len(fast)), make([]float64, len(fast))
	for k := range fast {
		count[k] = float64(k + 1)
		if float64(k) >= slowSpan {
			trend[k] = flag01(fast[k] > slow[k]) - flag01(fast[k] < slow[k])
		}
	}
	return fillNaN(h.project(f, trend), 0), fillNaN(h.project(f, count), 0)
}

func chartPattern(f *Frame, p Params) *Result {
	r, n := newResult(f.Len()), f.Len()
	mode := p.text("htf_gate_mode")
	if mode != "veto" && mode != "align" {
		p.refuse("htf_gate_mode", "veto or align")
	}
	lookback := p.integer("pivot_lookback")
	if n < 2*lookback+5 {
		r.empty("", "swing_high", "swing_low")
		return r
	}
	s := &swings{f: f, tolerance: p.num("tolerance"), lookback: lookback}
	s.high, s.highs = swingPoints(f.High, lookback, highest)
	s.low, s.lows = swingPoints(f.Low, lookback, lowest)
	least := 1
	s.atr = atrSeries(f, 14, atrOptions{keepPrecision: true, minPeriods: &least})
	volumeMult := p.num("vol_multiplier")
	p.num("vol_period")
	for _, m := range s.matches() {
		period := p.integer("vol_period")
		if m.bar >= period {
			if average := npMean(f.Volume[m.bar-period : m.bar]); average > 0 && !(f.Volume[m.bar] > volumeMult*average) {
				continue
			}
		}
		r.Signal[m.bar] = m.signal
	}
	r.set("swing_high", s.high)
	r.set("swing_low", s.low)
	factor := p.truncated("htf_gate_factor")
	if factor <= 1 {
		return r
	}
	trend, count := higherTimeframeTrend(f, factor, p.span("htf_gate_ema_fast"), p.span("htf_gate_ema_slow"))
	need := math.Ceil(p.num("htf_gate_ema_slow")) + 1
	r.set("htf_gate_trend", trend)
	r.set("htf_gate_buckets", count)
	r.set("htf_gate_warm", boolSeries(n, func(i int) bool { return count[i] >= need }))
	r.constant("htf_gate_candles", float64(n))
	r.constant("htf_gate_min_candles", float64(factor)*need)
	for i, v := range r.Signal {
		if mode == "align" && trend[i] != v || mode == "veto" && trend[i] == -v {
			r.Signal[i] = 0
		}
	}
	return r
}
