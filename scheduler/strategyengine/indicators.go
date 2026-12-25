package strategyengine

import (
	"fmt"
	"math"
	"strings"
)

const (
	ATRMethodSimple = "simple"
	ATRMethodWilder = "wilder"
)

func NormalizeATRMethod(method string) (string, error) {
	switch m := strings.ToLower(strings.TrimSpace(method)); m {
	case "":
		return ATRMethodSimple, nil
	case ATRMethodSimple, ATRMethodWilder:
		return m, nil
	}
	return "", fmt.Errorf("atr_method must be one of [simple wilder], got %q", method)
}

func wilderRSI(closes []float64, period float64) []float64 {
	delta := diff(closes, 1)
	gain := clip(delta, 0, math.Inf(1))
	loss := clip(scaleSeries(delta, -1), 0, math.Inf(1))
	avgGain := ewmAlpha(gain, 1/period, int(period))
	avgLoss := ewmAlpha(loss, 1/period, int(period))
	return zipSeries(avgGain, avgLoss, func(g, l float64) float64 { return 100 - (100 / (1 + g/l)) })
}

func trueRange(high, low, closes []float64) []float64 {
	prev := shift(closes, 1)
	absDiff := func(x, y float64) float64 { return math.Abs(x - y) }
	return rowMax(subSeries(high, low), zipSeries(high, prev, absDiff), zipSeries(low, prev, absDiff))
}

type atrOptions struct {
	keepPrecision bool
	minPeriods    *int
	method        string
}

func atrFromTrueRange(tr []float64, period int, o atrOptions) []float64 {
	minPeriods := period
	if o.minPeriods != nil {
		minPeriods = *o.minPeriods
	}
	if o.method == ATRMethodWilder {
		return ewmAlpha(tr, 1/float64(period), minPeriods)
	}
	atr := rollMean(tr, period, minPeriods)
	if o.keepPrecision {
		return atr
	}
	return mapSeries(atr, func(v float64) float64 {
		if v < 100 {
			return v
		}
		return math.RoundToEven(v)
	})
}

func atrSeries(f *Frame, period int, o atrOptions) []float64 {
	return atrFromTrueRange(trueRange(f.High, f.Low, f.Close), period, o)
}

func fixedLengthEMA(s []float64, period, length int) []float64 {
	out := newSeries(len(s), nan)
	alpha := 2 / (float64(period) + 1)
	keep := 1 - alpha
	for end := length - 1; end < len(s); end++ {
		acc := s[end+1-length]
		for _, v := range s[end+2-length : end+1] {
			acc = float64(alpha*v) + float64(keep*acc)
		}
		out[end] = acc
	}
	return out
}
