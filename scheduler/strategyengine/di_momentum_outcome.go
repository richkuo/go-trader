package strategyengine

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
)

const (
	DIMomentumReachVersion = "di_momentum_reach.v1"

	OutcomeResolved  = "resolved"
	OutcomeExpired   = "expired"
	OutcomeAmbiguous = "ambiguous"

	OutcomeStopReached    = "reached"
	OutcomeStopNotReached = "not_reached"
	OutcomeStopUnknown    = "unknown"

	outcomeStopNone  = "no_recorded_stop"
	outcomeStopOrder = "order_ambiguous"
)

type OutcomeCursor struct {
	BarsDone    int
	Running     float64
	StopReached bool
	LastOpenMS  int64
	LastBarSHA  string
	EvidenceSHA string
}

type OutcomeTerminal struct {
	Status     string
	Move       *float64
	Bars       int
	Reason     string
	StopResult string
	StopReason string
}

type OutcomeJob struct {
	Rows         [][]float64
	Timing       *SealedTiming
	Timeframe    string
	CutoffMS     int64
	IntervalMS   int64
	Direction    string
	RuleVersion  string
	HorizonBars  int
	Pullback     float64
	Stop         *float64
	StopOmitted  string
	AnchorOpenMS int64
	AnchorClose  float64
	ATR          float64
	Cursor       OutcomeCursor
}

type OutcomeProgress struct {
	Cursor   OutcomeCursor
	Advanced int
	Hold     string
	Terminal *OutcomeTerminal
}

type outcomeBar struct {
	openMS, closeMS        int64
	open, high, low, close float64
	sha                    string
}

func AdvanceDIMomentumOutcome(j OutcomeJob) (*OutcomeProgress, error) {
	if err := j.check(); err != nil {
		return nil, err
	}
	bars, err := j.closedBars()
	if err != nil {
		return nil, err
	}
	for _, v := range []struct {
		name  string
		value float64
	}{{"anchor_close", j.AnchorClose}, {"atr", j.ATR}} {
		if !isFinite(v.value) {
			return nil, outcomeError("%s is not a finite number", v.name)
		}
	}
	c, terminal, why := j.advance(bars)
	return &OutcomeProgress{Cursor: c, Advanced: c.BarsDone - j.Cursor.BarsDone, Hold: why, Terminal: terminal}, nil
}

func outcomeError(format string, args ...any) error {
	return hold("outcome step failed: "+format, args...)
}

func (j *OutcomeJob) check() error {
	interval, err := closureInterval(j.Timeframe)
	switch {
	case err != nil:
		return err
	case j.IntervalMS != interval:
		return outcomeError("interval_ms does not match the timeframe")
	case j.Direction != "down" && j.Direction != "up":
		return outcomeError("direction is not down or up")
	case j.RuleVersion != DIMomentumReachVersion:
		return outcomeError("rule_version must be '%s'", DIMomentumReachVersion)
	case !isFinite(j.Pullback):
		return outcomeError("pullback_atr is not a finite number")
	case j.HorizonBars < 1 || j.Pullback <= 0:
		return outcomeError("horizon_bars or pullback_atr is not positive")
	case j.Stop != nil && !isFinite(*j.Stop):
		return outcomeError("stop_atr is not a finite number")
	case j.Stop != nil && *j.Stop <= 0:
		return outcomeError("stop_atr is not positive")
	case !isFinite(j.Cursor.Running):
		return outcomeError("cursor.running is not a finite number")
	case j.Cursor.BarsDone < 0:
		return outcomeError("cursor.bars_done is negative")
	}
	return nil
}

func (j *OutcomeJob) closedBars() ([]outcomeBar, error) {
	if err := CheckSealedTiming(j.Rows, j.Timing, j.Timeframe); err != nil {
		return nil, err
	}
	bars := make([]outcomeBar, 0, len(j.Rows))
	for i, t := range j.Timing.Bars {
		if !t.HasClose {
			continue
		}
		boundary := t.OpenMS + j.IntervalMS
		if t.CloseMS+1 != boundary {
			return nil, hold("bar opening %d reports closing time %d, which contradicts the %d ms interval", t.OpenMS, t.CloseMS, j.IntervalMS)
		}
		if boundary > j.CutoffMS {
			continue
		}
		row := j.Rows[i]
		if len(row) != 6 {
			return nil, hold("a frame row is malformed")
		}
		bars = append(bars, outcomeBar{openMS: t.OpenMS, closeMS: t.CloseMS, open: row[1], high: row[2], low: row[3], close: row[4]})
	}
	return bars, nil
}

func (b *outcomeBar) digest() string {
	text := strconv.AppendInt([]byte{'['}, b.openMS, 10)
	text = strconv.AppendInt(append(text, ','), b.closeMS, 10)
	for _, v := range [...]float64{b.open, b.high, b.low, b.close} {
		text = appendPythonFloat(append(text, ','), v)
	}
	sum := sha256.Sum256(append(text, ']'))
	return hex.EncodeToString(sum[:])
}

func (b *outcomeBar) valid() bool {
	for _, v := range [...]float64{b.open, b.high, b.low, b.close} {
		if !isFinite(v) || v <= 0 {
			return false
		}
	}
	return b.low <= b.high && b.low <= b.open && b.open <= b.high && b.low <= b.close && b.close <= b.high
}

func (j *OutcomeJob) advance(bars []outcomeBar) (OutcomeCursor, *OutcomeTerminal, string) {
	c := j.Cursor
	if j.AnchorClose <= 0 || j.ATR <= 0 {
		return c, nil, "the anchor close or ATR is not finite and positive"
	}
	byOpen := make(map[int64]*outcomeBar, len(bars))
	for i := range bars {
		b := &bars[i]
		b.sha = b.digest()
		if prev := byOpen[b.openMS]; prev != nil && prev.sha != b.sha {
			return c, nil, "conflicting copies of the bar opening at " + strconv.FormatInt(b.openMS, 10)
		}
		byOpen[b.openMS] = b
	}
	if c.BarsDone > 0 {
		if seen := byOpen[c.LastOpenMS]; seen != nil && seen.sha != c.LastBarSHA {
			return c, nil, "the consumed bar opening at " + strconv.FormatInt(c.LastOpenMS, 10) + " changed"
		}
	}
	for c.BarsDone < j.HorizonBars {
		want := j.AnchorOpenMS + int64(c.BarsDone+1)*j.IntervalMS
		b := byOpen[want]
		if b == nil {
			return c, nil, "no verified closed bar opening at " + strconv.FormatInt(want, 10)
		}
		if !b.valid() {
			return c, nil, "the bar opening at " + strconv.FormatInt(want, 10) + " is invalid"
		}
		var done *OutcomeTerminal
		if c, done = j.step(c, b); done != nil {
			return c, done, ""
		}
	}
	return c, nil, "the cursor is already at the horizon"
}

type outcomeMoves struct {
	open, adverse, favorable, close float64
}

func (j *OutcomeJob) moves(b *outcomeBar) outcomeMoves {
	if j.Direction == "down" {
		return outcomeMoves{(j.AnchorClose - b.open) / j.ATR, (j.AnchorClose - b.low) / j.ATR, (j.AnchorClose - b.high) / j.ATR, (j.AnchorClose - b.close) / j.ATR}
	}
	return outcomeMoves{(b.open - j.AnchorClose) / j.ATR, (b.high - j.AnchorClose) / j.ATR, (b.low - j.AnchorClose) / j.ATR, (b.close - j.AnchorClose) / j.ATR}
}

func firstMax(m float64, values ...float64) float64 {
	for _, v := range values {
		if v > m {
			m = v
		}
	}
	return m
}

func (j *OutcomeJob) stopOrders(running float64, x outcomeMoves) (adverseFirst, favorableFirst bool) {
	atOpen := x.open >= *j.Stop
	if x.open <= running-j.Pullback {
		return atOpen, atOpen
	}
	reached := atOpen || x.adverse >= *j.Stop
	if x.favorable <= firstMax(running, x.open)-j.Pullback {
		return reached, atOpen
	}
	return reached, reached
}

func (j *OutcomeJob) excursion(running float64, x outcomeMoves) (next float64, status, reason string) {
	if x.open <= running-j.Pullback {
		return running, OutcomeResolved, "pullback at the open"
	}
	adverseFirst := firstMax(running, x.open, x.adverse)
	endAdverseFirst := x.favorable <= adverseFirst-j.Pullback
	favorableFirst := firstMax(running, x.open)
	endFavorableFirst := x.favorable <= favorableFirst-j.Pullback
	if !endFavorableFirst {
		favorableFirst = firstMax(favorableFirst, x.adverse)
		endFavorableFirst = x.close <= favorableFirst-j.Pullback
	}
	switch {
	case endAdverseFirst != endFavorableFirst || adverseFirst != favorableFirst:
		return running, OutcomeAmbiguous, "the intrabar order changes the result"
	case endAdverseFirst:
		return adverseFirst, OutcomeResolved, "pullback inside the bar"
	}
	return adverseFirst, "", ""
}

func (j *OutcomeJob) stopResult(reached, unclearOrder bool) (string, string) {
	switch {
	case j.Stop == nil && j.StopOmitted != "":
		return OutcomeStopUnknown, j.StopOmitted
	case j.Stop == nil:
		return OutcomeStopUnknown, outcomeStopNone
	case reached:
		return OutcomeStopReached, ""
	case unclearOrder:
		return OutcomeStopUnknown, outcomeStopOrder
	}
	return OutcomeStopNotReached, ""
}

func (j *OutcomeJob) step(c OutcomeCursor, b *outcomeBar) (OutcomeCursor, *OutcomeTerminal) {
	x := j.moves(b)
	both, differ := false, false
	if j.Stop != nil {
		first, second := j.stopOrders(c.Running, x)
		both, differ = first && second, first != second
	}
	running, status, reason := j.excursion(c.Running, x)
	evidence := sha256.Sum256([]byte(c.EvidenceSHA + "|" + b.sha))
	next := OutcomeCursor{BarsDone: c.BarsDone + 1, Running: running, StopReached: c.StopReached || both, LastOpenMS: b.openMS, LastBarSHA: b.sha,
		EvidenceSHA: hex.EncodeToString(evidence[:])}
	if status == "" {
		if next.BarsDone < j.HorizonBars {
			return next, nil
		}
		status, reason, differ = OutcomeExpired, "horizon reached", false
	}
	t := &OutcomeTerminal{Status: status, Move: &running, Bars: next.BarsDone, Reason: reason}
	if status == OutcomeAmbiguous {
		t.Move, differ = nil, true
	}
	t.StopResult, t.StopReason = j.stopResult(next.StopReached, differ)
	return next, t
}
