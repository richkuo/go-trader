package strategyengine

import "math"

var nan = math.NaN()

const invCondTol = 0x1p-52 * 1e3

func isNaN(v float64) bool { return v != v }

func newSeries(n int, fill float64) []float64 {
	out := make([]float64, n)
	if fill != 0 {
		for i := range out {
			out[i] = fill
		}
	}
	return out
}

func at(s []float64, i int) float64 {
	if i < 0 || i >= len(s) {
		return nan
	}
	return s[i]
}

func mapSeries(s []float64, f func(float64) float64) []float64 {
	out := make([]float64, len(s))
	for i, v := range s {
		out[i] = f(v)
	}
	return out
}

func zipSeries(a, b []float64, f func(x, y float64) float64) []float64 {
	out := make([]float64, len(a))
	for i := range a {
		out[i] = f(a[i], b[i])
	}
	return out
}

func addSeries(a, b []float64) []float64 {
	return zipSeries(a, b, func(x, y float64) float64 { return x + y })
}

func subSeries(a, b []float64) []float64 {
	return zipSeries(a, b, func(x, y float64) float64 { return x - y })
}

func mulSeries(a, b []float64) []float64 {
	return zipSeries(a, b, func(x, y float64) float64 { return x * y })
}

func divSeries(a, b []float64) []float64 {
	return zipSeries(a, b, func(x, y float64) float64 { return x / y })
}

func scaleSeries(a []float64, k float64) []float64 {
	return mapSeries(a, func(x float64) float64 { return x * k })
}

func shift(s []float64, n int) []float64 {
	out := make([]float64, len(s))
	for i := range out {
		out[i] = at(s, i-n)
	}
	return out
}

func diff(s []float64, n int) []float64 {
	out := make([]float64, len(s))
	for i := range out {
		out[i] = s[i] - at(s, i-n)
	}
	return out
}

func clip(s []float64, lo, hi float64) []float64 {
	return mapSeries(s, func(v float64) float64 {
		if v < lo {
			return lo
		}
		if v > hi {
			return hi
		}
		return v
	})
}

func ffill(s []float64) []float64 {
	out := make([]float64, len(s))
	last := nan
	for i, v := range s {
		if !isNaN(v) {
			last = v
		}
		out[i] = last
	}
	return out
}

func fillNaN(s []float64, value float64) []float64 {
	return mapSeries(s, func(v float64) float64 {
		if isNaN(v) {
			return value
		}
		return v
	})
}

func boolSeries(n int, f func(i int) bool) []float64 {
	out := make([]float64, n)
	for i := range out {
		if f(i) {
			out[i] = 1
		}
	}
	return out
}

func rowMax(cols ...[]float64) []float64 {
	return rowExtreme(cols, func(v, best float64) bool { return v > best })
}

func rowMin(cols ...[]float64) []float64 {
	return rowExtreme(cols, func(v, best float64) bool { return v < best })
}

func rowExtreme(cols [][]float64, better func(v, best float64) bool) []float64 {
	out := newSeries(len(cols[0]), nan)
	for i := range out {
		for _, c := range cols {
			if v := c[i]; !isNaN(v) && (isNaN(out[i]) || better(v, out[i])) {
				out[i] = v
			}
		}
	}
	return out
}

func windowInput(s []float64) []float64 {
	for i, v := range s {
		if math.IsInf(v, 0) {
			out := append([]float64(nil), s...)
			for j := i; j < len(out); j++ {
				if math.IsInf(out[j], 0) {
					out[j] = nan
				}
			}
			return out
		}
	}
	return s
}

func windowStart(i, window int) int {
	if s := i + 1 - window; s > 0 {
		return s
	}
	return 0
}

type kahanWindow struct {
	nobs, negative, same int
	sum, compAdd, compRm float64
	prev                 float64
}

func (w *kahanWindow) add(v float64) {
	if isNaN(v) {
		return
	}
	w.nobs++
	y := v - w.compAdd
	t := w.sum + y
	w.compAdd = t - w.sum - y
	w.sum = t
	if math.Signbit(v) {
		w.negative++
	}
	if v == w.prev {
		w.same++
	} else {
		w.same = 1
	}
	w.prev = v
}

func (w *kahanWindow) remove(v float64) {
	if isNaN(v) {
		return
	}
	w.nobs--
	y := -v - w.compRm
	t := w.sum + y
	w.compRm = t - w.sum - y
	w.sum = t
	if math.Signbit(v) {
		w.negative--
	}
}

func rollKahan(s []float64, window int, value func(w *kahanWindow) float64) []float64 {
	s = windowInput(s)
	out := make([]float64, len(s))
	var w kahanWindow
	for i := range s {
		start := windowStart(i, window)
		if i == 0 || start >= i {
			w = kahanWindow{prev: s[min(start, len(s)-1)]}
			for j := start; j <= i; j++ {
				w.add(s[j])
			}
		} else {
			for j := windowStart(i-1, window); j < start; j++ {
				w.remove(s[j])
			}
			w.add(s[i])
		}
		out[i] = value(&w)
	}
	return out
}

func rollMean(s []float64, window, minPeriods int) []float64 {
	return rollKahan(s, window, func(w *kahanWindow) float64 {
		if w.nobs < minPeriods || w.nobs == 0 {
			return nan
		}
		r := w.sum / float64(w.nobs)
		switch {
		case w.same >= w.nobs:
			return w.prev
		case w.negative == 0 && r < 0, w.negative == w.nobs && r > 0:
			return 0
		}
		return r
	})
}

func rollSum(s []float64, window, minPeriods int) []float64 {
	return rollKahan(s, window, func(w *kahanWindow) float64 {
		switch {
		case w.nobs == 0 && minPeriods == 0:
			return 0
		case w.nobs < minPeriods:
			return nan
		case w.same >= w.nobs:
			return w.prev * float64(w.nobs)
		}
		return w.sum
	})
}

type varianceWindow struct {
	nobs, mean, ssq, compAdd, compRm float64
	unstable                         bool
}

func (w *varianceWindow) add(v float64) {
	if isNaN(v) {
		return
	}
	prevSSQ := w.ssq
	w.nobs++
	prevMean := w.mean - w.compAdd
	y := v - w.compAdd
	t := y - w.mean
	w.compAdd = t + w.mean - y
	w.mean += t / w.nobs
	w.ssq += float64((v - prevMean) * (v - w.mean))
	if prevSSQ*invCondTol > w.ssq {
		w.unstable = true
	}
}

func (w *varianceWindow) remove(v float64) {
	if isNaN(v) {
		return
	}
	prevSSQ := w.ssq
	w.nobs--
	if w.nobs == 0 {
		w.mean, w.ssq, w.unstable = 0, 0, false
		return
	}
	prevMean := w.mean - w.compRm
	y := v - w.compRm
	t := y - w.mean
	w.compRm = t + w.mean - y
	w.mean -= t / w.nobs
	w.ssq -= float64((v - prevMean) * (v - w.mean))
	if prevSSQ*invCondTol > w.ssq {
		w.unstable = true
	}
}

func rollStdDDOF(s []float64, window, minPeriods int, ddof float64) []float64 {
	s = windowInput(s)
	out := make([]float64, len(s))
	minObs := float64(max(minPeriods, 1))
	var w varianceWindow
	for i := range s {
		start := windowStart(i, window)
		rebuild := i == 0 || start >= i
		if !rebuild {
			for j := windowStart(i-1, window); j < start; j++ {
				w.remove(s[j])
			}
			w.add(s[i])
		}
		if rebuild || w.unstable {
			w = varianceWindow{}
			for j := start; j <= i; j++ {
				w.add(s[j])
			}
			w.unstable = false
		}
		out[i] = nan
		if w.nobs >= minObs && w.nobs > ddof {
			if v := w.ssq / (w.nobs - ddof); v < 0 {
				out[i] = 0
			} else {
				out[i] = math.Sqrt(v)
			}
		}
	}
	return out
}

func rollStd(s []float64, window, minPeriods int) []float64 {
	return rollStdDDOF(s, window, minPeriods, 1)
}

func rollExtreme(s []float64, window, minPeriods int, better func(v, best float64) bool) []float64 {
	s = windowInput(s)
	out := make([]float64, len(s))
	queue := make([]int, 0, len(s))
	head, nobs := 0, 0
	for i, v := range s {
		start := windowStart(i, window)
		if i > 0 {
			for j := windowStart(i-1, window); j < start && j < i; j++ {
				if !isNaN(s[j]) {
					nobs--
				}
			}
		}
		if !isNaN(v) {
			nobs++
			for len(queue) > head && !better(s[queue[len(queue)-1]], v) {
				queue = queue[:len(queue)-1]
			}
			queue = append(queue, i)
		}
		for head < len(queue) && queue[head] < start {
			head++
		}
		out[i] = nan
		if nobs >= minPeriods && head < len(queue) {
			out[i] = s[queue[head]]
		}
	}
	return out
}

func rollMax(s []float64, window, minPeriods int) []float64 {
	return rollExtreme(s, window, minPeriods, func(v, best float64) bool { return v > best })
}

func rollMin(s []float64, window, minPeriods int) []float64 {
	return rollExtreme(s, window, minPeriods, func(v, best float64) bool { return v < best })
}

func rollApply(s []float64, window int, f func(w []float64) float64) []float64 {
	s = windowInput(s)
	out := newSeries(len(s), nan)
	nobs := 0
	for i, v := range s {
		if !isNaN(v) {
			nobs++
		}
		if i >= window && !isNaN(s[i-window]) {
			nobs--
		}
		if i+1 >= window && nobs >= window {
			out[i] = f(s[i+1-window : i+1])
		}
	}
	return out
}

func ewmCOM(s []float64, com float64, minPeriods int) []float64 {
	s = windowInput(s)
	out := make([]float64, len(s))
	if len(s) == 0 {
		return out
	}
	alpha := 1 / (1 + com)
	decay := 1 - alpha
	minObs := max(minPeriods, 1)
	weighted, oldWeight, newWeight := s[0], 1.0, alpha
	nobs := 0
	for i, cur := range s {
		observed := !isNaN(cur)
		if observed {
			nobs++
		}
		switch {
		case i == 0:
		case !isNaN(weighted):
			oldWeight = float64(oldWeight * decay)
			if observed {
				if weighted != cur {
					if com == 1 {
						newWeight = 1 - oldWeight
					}
					weighted = float64(oldWeight*weighted) + float64(newWeight*cur)
					weighted /= oldWeight + newWeight
				}
				oldWeight = 1
			}
		case observed:
			weighted = cur
		}
		out[i] = nan
		if nobs >= minObs {
			out[i] = weighted
		}
	}
	return out
}

func ewmSpan(s []float64, span float64, minPeriods int) []float64 {
	return ewmCOM(s, (span-1)/2, minPeriods)
}

func ewmAlpha(s []float64, alpha float64, minPeriods int) []float64 {
	return ewmCOM(s, (1-alpha)/alpha, minPeriods)
}

func sma(s []float64, period int) []float64 { return rollMean(s, period, period) }

func ema(s []float64, span float64) []float64 { return ewmSpan(s, span, 0) }

func cumSum(s []float64) []float64 {
	out := make([]float64, len(s))
	total := 0.0
	for i, v := range s {
		if isNaN(v) {
			out[i] = nan
			continue
		}
		total += v
		out[i] = total
	}
	return out
}

func groupCumSum(s []float64, group []int64) []float64 {
	type acc struct{ sum, comp float64 }
	out := make([]float64, len(s))
	state := map[int64]*acc{}
	for i, v := range s {
		a := state[group[i]]
		if a == nil {
			a = &acc{}
			state[group[i]] = a
		}
		if isNaN(v) {
			out[i] = nan
			continue
		}
		y := v - a.comp
		t := a.sum + y
		a.comp = t - a.sum - y
		a.sum = t
		out[i] = t
	}
	return out
}

func pairwiseSum(v []float64) float64 {
	n := len(v)
	if n < 8 {
		total := 0.0
		for _, x := range v {
			total += x
		}
		return total
	}
	if n > 128 {
		half := n / 2
		half -= half % 8
		return pairwiseSum(v[:half]) + pairwiseSum(v[half:])
	}
	var r [8]float64
	copy(r[:], v[:8])
	i := 8
	for ; i < n-n%8; i += 8 {
		for k := range r {
			r[k] += v[i+k]
		}
	}
	total := ((r[0] + r[1]) + (r[2] + r[3])) + ((r[4] + r[5]) + (r[6] + r[7]))
	for ; i < n; i++ {
		total += v[i]
	}
	return total
}

func npMean(v []float64) float64 {
	return pairwiseSum(v) / float64(len(v))
}

func npStd(v []float64) float64 {
	mean := npMean(v)
	sq := make([]float64, len(v))
	for i, x := range v {
		sq[i] = (x - mean) * (x - mean)
	}
	return math.Sqrt(npMean(sq))
}

// exactSum is math.fsum of Python: the correctly rounded sum, or +Inf when it overflows.
func exactSum(values []float64) float64 {
	var partials []float64
	for _, x := range values {
		kept := partials[:0]
		for _, y := range partials {
			if math.Abs(x) < math.Abs(y) {
				x, y = y, x
			}
			hi := x + y
			if lo := y - (hi - x); lo != 0 {
				kept = append(kept, lo)
			}
			x = hi
		}
		if math.IsInf(x, 0) || isNaN(x) {
			return math.Inf(1)
		}
		partials = append(kept, x)
	}
	n := len(partials)
	if n == 0 {
		return 0
	}
	hi, lo := partials[n-1], 0.0
	n--
	for n > 0 {
		x, y := hi, partials[n-1]
		n--
		hi = x + y
		if lo = y - (hi - x); lo != 0 {
			break
		}
	}
	if n > 0 && ((lo < 0 && partials[n-1] < 0) || (lo > 0 && partials[n-1] > 0)) {
		y := lo * 2
		if x := hi + y; y == x-hi {
			hi = x
		}
	}
	return hi
}
