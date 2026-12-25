package strategyengine

import (
	"math"
	"slices"
)

const (
	hurstMinPoints = 100
	hurstMinScale  = 8
	hurstNumScales = 12
)

// hurstExponent is the detrended-fluctuation estimate over log returns, or NaN when the closes cannot support one.
func hurstExponent(closes []float64) float64 {
	if len(closes) < hurstMinPoints+1 || slices.Min(closes) <= 0 {
		return nan
	}
	returns := make([]float64, 0, len(closes)-1)
	for i := 1; i < len(closes); i++ {
		if r := math.Log(closes[i]) - math.Log(closes[i-1]); isFinite(r) {
			returns = append(returns, r)
		}
	}
	n := len(returns)
	if n < hurstMinPoints {
		return nan
	}
	mean, total := npMean(returns), 0.0
	profile := make([]float64, n)
	for i, r := range returns {
		total += r - mean
		profile[i] = total
	}
	scales := hurstScales(n)
	if len(scales) < 2 {
		return nan
	}
	x, y := make([]float64, len(scales)), make([]float64, len(scales))
	for i, scale := range scales {
		fluctuation := hurstFluctuation(profile, scale)
		if !isFinite(fluctuation) || fluctuation <= 0 {
			return nan
		}
		x[i], y[i] = math.Log(float64(scale)), math.Log(fluctuation)
	}
	slope, _ := lineFit(x, y)
	if !isFinite(slope) {
		return nan
	}
	return slope
}

func hurstScales(n int) []int {
	top := max(hurstMinScale, n/4)
	// The conversions stop a fused multiply on arm64.
	first, last := float64(math.Log10(hurstMinScale)), float64(math.Log10(float64(top)))
	scales := []int{hurstMinScale}
	for i := 1; i < hurstNumScales; i++ {
		scale := top
		if i < hurstNumScales-1 {
			scale = int(math.Pow(10, first+float64(float64(i)*((last-first)/(hurstNumScales-1)))))
		}
		if scale != scales[len(scales)-1] {
			scales = append(scales, scale)
		}
	}
	return scales
}

// hurstFluctuation reads the profile in whole segments from its start and, when a remainder exists, again from its end.
func hurstFluctuation(profile []float64, scale int) float64 {
	covered := len(profile) / scale * scale
	head, tail := profile[:covered], profile[len(profile)-covered:]
	blocks := [][]float64{head}
	if !slices.Equal(head, tail) {
		blocks = append(blocks, tail)
	}
	x := make([]float64, scale)
	for i := range x {
		x[i] = float64(i)
	}
	var segments []float64
	squares := make([]float64, scale)
	for _, block := range blocks {
		for from := 0; from < covered; from += scale {
			segment := block[from : from+scale]
			slope, mean := lineFit(x, segment)
			for i, v := range segment {
				residual := v - mean - float64(slope*(x[i]-float64(scale-1)/2))
				squares[i] = residual * residual
			}
			segments = append(segments, npMean(squares))
		}
	}
	return math.Sqrt(npMean(segments))
}

func lineFit(x, y []float64) (slope, meanY float64) {
	meanX := npMean(x)
	meanY = npMean(y)
	var xy, xx float64
	for i := range x {
		xy += float64((x[i] - meanX) * (y[i] - meanY))
		xx += float64((x[i] - meanX) * (x[i] - meanX))
	}
	return xy / xx, meanY
}
