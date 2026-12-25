package strategyengine

import (
	"math"
	"strings"
)

func finite(values ...float64) bool {
	for _, v := range values {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return false
		}
	}
	return true
}

func badHLC(f *Frame, i int) bool {
	return f.High[i] < f.Low[i] || f.Close[i] > f.High[i] || f.Close[i] < f.Low[i]
}

func badOHLC(f *Frame, i int) bool {
	return badHLC(f, i) || f.Open[i] > f.High[i] || f.Open[i] < f.Low[i]
}

func nonpositivePrice(f *Frame, i int) bool {
	return f.Open[i] <= 0 || f.High[i] <= 0 || f.Low[i] <= 0 || f.Close[i] <= 0
}

func reasonSeries(n int, reason func(i int) string) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = reason(i)
	}
	return out
}

func candleReasons(f *Frame, negativeVolume string) []string {
	return reasonSeries(f.Len(), func(i int) string {
		switch {
		case nonpositivePrice(f, i):
			return "nonpositive_price"
		case badOHLC(f, i):
			return "invalid_candle_geometry"
		case negativeVolume != "" && f.Volume[i] < 0:
			return negativeVolume
		}
		return ""
	})
}

func hlcReasons(f *Frame, negativeVolume string) []string {
	return reasonSeries(f.Len(), func(i int) string {
		switch {
		case negativeVolume != "" && f.Volume[i] < 0:
			return negativeVolume
		case badHLC(f, i):
			return "inconsistent_hlc"
		case i > 0 && f.TimeMS[i] <= f.TimeMS[i-1]:
			return "timestamp_order"
		}
		return ""
	})
}

func stepReasons(f *Frame) []string {
	return reasonSeries(f.Len(), func(i int) string {
		switch {
		case i == 0:
			return ""
		case f.TimeMS[i] <= f.TimeMS[i-1]:
			return "timestamp_order"
		case f.TimeMS[i]-f.TimeMS[i-1] != f.IntervalMS:
			return "cadence_gap"
		}
		return ""
	})
}

func lastReason(reasons []string, lo, hi int) (int, string) {
	for i := hi; i >= max(lo, 0); i-- {
		if reasons[i] != "" {
			return i, reasons[i]
		}
	}
	return -1, ""
}

type reasonWindow struct {
	reasons []string
	lo, hi  int
}

func newestReason(windows ...reasonWindow) string {
	at, reason := -1, ""
	for _, w := range windows {
		if pos, r := lastReason(w.reasons, w.lo, w.hi); pos > at {
			at, reason = pos, r
		}
	}
	return reason
}

type badCounts []int

func countBad(n int, bad func(i int) bool) badCounts {
	out := make(badCounts, n+1)
	for i := 0; i < n; i++ {
		out[i+1] = out[i]
		if bad(i) {
			out[i+1]++
		}
	}
	return out
}

func countReasons(reasons []string) badCounts {
	return countBad(len(reasons), func(i int) bool { return reasons[i] != "" })
}

func (c badCounts) clear(end, length int) bool {
	return length <= 0 || (end >= length-1 && c[end+1] == c[end+1-length])
}

func window(s []float64, end, length int) []float64 {
	if end < length-1 {
		return nil
	}
	return s[end+1-length : end+1]
}

func orderedSum(s []float64) float64 {
	total := s[0]
	for _, v := range s[1:] {
		total += v
	}
	return total
}

func highest(s []float64) float64 {
	out := math.Inf(-1)
	for _, v := range s {
		out = math.Max(out, v)
	}
	return out
}

func lowest(s []float64) float64 {
	out := math.Inf(1)
	for _, v := range s {
		out = math.Min(out, v)
	}
	return out
}

func (f *Frame) evalTimes() []float64 {
	return mapTimes(f, func(ms int64) float64 {
		switch f.TimestampKind {
		case TimestampOpen:
			return float64(ms)
		case TimestampNativeClose:
			return float64(ms - f.IntervalMS + 1)
		}
		return nan
	})
}

func (f *Frame) rawTimes() []float64 {
	return mapTimes(f, func(ms int64) float64 { return float64(ms) })
}

func mapTimes(f *Frame, value func(ms int64) float64) []float64 {
	out := make([]float64, f.Len())
	for i, ms := range f.TimeMS {
		out[i] = value(ms)
	}
	return out
}

func maskNaN(s []float64, bad []string) []float64 {
	out := make([]float64, len(s))
	for i, v := range s {
		out[i] = v
		if bad[i] != "" {
			out[i] = nan
		}
	}
	return out
}

func (r *Result) empty(prefix string, names ...string) [][]float64 {
	out := make([][]float64, len(names))
	for i, name := range names {
		out[i] = newSeries(len(r.Signal), nan)
		r.set(prefix+name, out[i])
	}
	return out
}

func (r *Result) constant(name string, value float64) {
	r.set(name, newSeries(len(r.Signal), value))
}

func (r *Result) finish(prefix string, valid []bool, reasons []string, codes map[string]float64) *Result {
	n := len(r.Signal)
	r.set(prefix+"valid", boolSeries(n, func(i int) bool { return valid[i] }))
	r.setText(prefix+"reason", reasons)
	code := make([]float64, n)
	for i, reason := range reasons {
		name, _, _ := strings.Cut(reason, ":")
		value, ok := codes[name]
		if !ok {
			panic("strategyengine: " + prefix + " has no code for reason " + reason)
		}
		code[i] = value
	}
	r.set(prefix+"reason_code", code)
	return r
}

func (r *Result) holdAll(prefix, reason string, codes map[string]float64) *Result {
	n := len(r.Signal)
	return r.finish(prefix, make([]bool, n), reasonSeries(n, func(int) string { return reason }), codes)
}
