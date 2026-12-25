package strategyengine

import (
	"math"
	"sort"
)

func init() {
	registerOpen("delta_neutral_funding", openStrategy{run: deltaNeutralFunding})
	registerOpen("funding_skew", openStrategy{run: fundingSkew, sealed: []string{"funding_records"}})
}

func fundingWindowBars(f *Frame) int {
	hours := 1.0
	if n := f.Len(); n >= 2 {
		steps := make([]float64, n-1)
		for i := range steps {
			steps[i] = float64(f.TimeMS[i+1] - f.TimeMS[i])
		}
		sort.Float64s(steps)
		mid := (n - 1) / 2
		median := steps[mid]
		if (n-1)%2 == 0 {
			median = (steps[mid-1] + steps[mid]) / 2
		}
		if median > 0 {
			hours = median / 1000 / 3600
		}
	}
	return max(1, int(math.RoundToEven(7*24/hours)))
}

func deltaNeutralFunding(f *Frame, p Params) *Result {
	n := f.Len()
	r := newResult(n)
	r.constant("delta_drift_pct", 0)
	r.constant("rebalance_needed", 0)
	funding := f.Extra["funding_rate"]
	known := false
	for _, v := range funding {
		known = known || !isNaN(v)
	}
	if known {
		entry, exit := p.num("entry_threshold"), p.num("exit_threshold")
		bars := fundingWindowBars(f)
		avg := rollMean(funding, bars, bars)
		r.set("funding_rate", funding)
		r.set("avg_funding_7d", avg)
		r.set("funding_apy", mapSeries(avg, func(v float64) float64 { return v * 24 * 365 * 100 }))
		for i, v := range avg {
			if v > entry {
				r.Signal[i] = -1
			}
			if v < exit {
				r.Signal[i] = 1
			}
		}
		return r
	}
	avg := p.num("avg_funding_rate_7d")
	r.constant("funding_rate", p.num("current_funding_rate"))
	r.constant("avg_funding_7d", avg)
	r.constant("funding_apy", avg*3*365*100)
	switch {
	case avg == 0:
	case avg > p.num("entry_threshold"):
		r.Signal[n-1] = -1
	case avg < p.num("exit_threshold"):
		r.Signal[n-1] = 1
	}
	return r
}

type fundingRecord struct {
	ms   int64
	rate float64
}

func parseFundingRecords(v any) []fundingRecord {
	list, ok := v.([]any)
	if v != nil && !ok {
		panic("funding_records is not a list")
	}
	out := make([]fundingRecord, len(list))
	for i, item := range list {
		record, _ := item.(map[string]any)
		ms, okTime := wholeInt(record["time"])
		rate, okRate := pythonFloat(record["rate"])
		if !okTime || !okRate {
			panic("a funding record has no readable time or rate")
		}
		out[i] = fundingRecord{ms, rate}
	}
	sort.SliceStable(out, func(a, b int) bool { return out[a].ms < out[b].ms })
	return out
}

func alignFunding(times []int64, records []fundingRecord) []float64 {
	out := newSeries(len(times), nan)
	next := 0
	for i, ms := range times {
		for next < len(records) && records[next].ms <= ms {
			next++
		}
		if next > 0 {
			out[i] = records[next-1].rate
		}
	}
	return out
}

func fundingSkew(f *Frame, p Params) *Result {
	n := f.Len()
	r := newResult(n)
	window, zEntry, zExit := p.window("funding_window"), p.num("z_entry"), p.num("z_exit")
	minRate, allowShort := p.num("min_abs_rate"), p.flag("allow_short")
	funding, given := f.Extra["funding_rate"]
	if !given {
		funding = alignFunding(f.TimeMS, parseFundingRecords(p["funding_records"]))
	}
	mean, std := rollMean(funding, window, window), rollStd(funding, window, window)
	z := newSeries(n, nan)
	for i := range z {
		if std[i] > 0 {
			z[i] = (funding[i] - mean[i]) / std[i]
		}
	}
	line := ema(f.Close, p.span("confirm_ema"))
	pos := make([]float64, n)
	for i := 1; i < n; i++ {
		cur := pos[i-1]
		known, above, below := !isNaN(z[i]), f.Close[i] > line[i], f.Close[i] < line[i]
		switch {
		case cur == 1 && (!known || z[i] >= -zExit || below):
			cur = 0
		case cur == -1 && (!known || z[i] <= zExit || above):
			cur = 0
		}
		if known && !isNaN(funding[i]) {
			switch {
			case z[i] <= -zEntry && funding[i] < -minRate && above:
				cur = 1
			case allowShort && z[i] >= zEntry && funding[i] > minRate && below:
				cur = -1
			}
		}
		pos[i] = cur
		r.Signal[i] = math.Max(-1, math.Min(1, pos[i]-pos[i-1]))
	}
	r.set("position", pos)
	r.set("funding_rate", funding)
	r.set("funding_z", z)
	return r
}
