package strategyengine

const (
	DIMomentumVersion   = "di_momentum.v1"
	DIMomentumATRPeriod = 14
	DIMomentumATRMethod = "simple"

	diMomentumMinPeriod = 2
	diMomentumMaxPeriod = 2000
	diMomentumMinRows   = 15
)

type DIMomentum struct {
	ADX, PlusDI, MinusDI, ATR, Close float64
	BarOpenMS, BoundaryMS            int64
	Rows, FormingRows, Period        int
	InputSHA256                      string
}

func DIMomentumRows(period int) int {
	return max(2*period+1, diMomentumMinRows)
}

func ComputeDIMomentum(rows [][]float64, timing *SealedTiming, timeframe string, period int, cutoffMS int64) (*DIMomentum, error) {
	if period < diMomentumMinPeriod || period > diMomentumMaxPeriod {
		return nil, hold("period %d is outside %d..%d", period, diMomentumMinPeriod, diMomentumMaxPeriod)
	}
	if len(rows) == 0 {
		return nil, hold("the candle frame carries no rows")
	}
	for i, row := range rows {
		if len(row) != 6 {
			return nil, hold("row %d is malformed", i)
		}
	}
	if err := CheckSealedTiming(rows, timing, timeframe); err != nil {
		return nil, err
	}
	need := DIMomentumRows(period)
	sel, err := SelectClosed(rows, timing.Bars, timeframe, cutoffMS, need, need)
	if err != nil {
		return nil, err
	}
	for i := 1; i < len(sel.Timings); i++ {
		if got, want := sel.Timings[i].OpenMS, sel.Timings[i-1].OpenMS+sel.IntervalMS; got != want {
			return nil, hold("closed rows are not contiguous: row %d opens at %d, expected %d", i, got, want)
		}
	}
	if want := cutoffMS / sel.IntervalMS * sel.IntervalMS; sel.BoundaryMS != want {
		return nil, hold("the newest closed bar ends at %d, expected %d for cutoff %d; the frame is stale", sel.BoundaryMS, want, cutoffMS)
	}
	frame, err := sel.Frame()
	if err != nil {
		return nil, err
	}
	c, last := computeADX(frame, period), frame.Len()-1
	r := &DIMomentum{ADX: c.adx[last], PlusDI: c.plusDI[last], MinusDI: c.minusDI[last], ATR: LastATR(frame, DIMomentumATRMethod), Close: frame.Close[last],
		BarOpenMS: sel.BarOpenMS, BoundaryMS: sel.BoundaryMS, Rows: len(sel.Rows), FormingRows: sel.FormingRows, Period: period}
	values := []struct {
		name  string
		value float64
	}{{"adx", r.ADX}, {"plus_di", r.PlusDI}, {"minus_di", r.MinusDI}, {"atr", r.ATR}}
	for _, v := range values {
		if !isFinite(v.value) {
			return nil, hold("%s is not finite", v.name)
		}
	}
	for _, v := range values[:3] {
		if v.value < 0 || v.value > 100 {
			return nil, hold("%s %s is outside 0..100", v.name, appendPythonFloat(nil, v.value))
		}
	}
	if r.ATR < 0 {
		return nil, hold("atr is negative")
	}
	r.InputSHA256 = sel.InputSHA256()
	return r, nil
}
