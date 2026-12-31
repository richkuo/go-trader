package strategyengine

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"strconv"
	"strings"
)

const (
	RuleHyperliquidNative = "hyperliquid_native_close"
	RuleOpeningTime       = "opening_time_fixed_duration"
	MinClosedRows         = 30
)

var fixedDurations = []struct {
	name string
	ms   int64
}{
	{"1m", 60_000}, {"3m", 180_000}, {"5m", 300_000}, {"15m", 900_000}, {"30m", 1_800_000}, {"1h", 3_600_000},
	{"2h", 7_200_000}, {"4h", 14_400_000}, {"6h", 21_600_000}, {"8h", 28_800_000}, {"12h", 43_200_000}, {"1d", 86_400_000},
}

// FixedDurationMS is the bar length of a timeframe, or 0 when it has no fixed length.
func FixedDurationMS(timeframe string) int64 {
	timeframe = strings.TrimSpace(timeframe)
	for _, d := range fixedDurations {
		if d.name == timeframe {
			return d.ms
		}
	}
	return 0
}

func fixedDurationNames() string {
	names := make([]string, len(fixedDurations))
	for i, d := range fixedDurations {
		names[i] = d.name
	}
	return strings.Join(names, ", ")
}

// ClosedBarHold is the reason that no closed bar can decide this check.
type ClosedBarHold struct{ Reason string }

func (h *ClosedBarHold) Error() string { return h.Reason }

func hold(format string, args ...any) error {
	return &ClosedBarHold{Reason: fmt.Sprintf(format, args...)}
}

func closureInterval(timeframe string) (int64, error) {
	if ms := FixedDurationMS(timeframe); ms != 0 {
		return ms, nil
	}
	return 0, hold("timeframe '%s' has no supported fixed-duration closure rule (supported: %s)", strings.TrimSpace(timeframe), fixedDurationNames())
}

type BarTiming struct {
	OpenMS, CloseMS int64
	HasClose        bool
}

type SealedTiming struct {
	Rule       string
	IntervalMS int64
	Bars       []BarTiming
}

// CheckSealedTiming proves that the timing of a sealed frame describes its rows.
func CheckSealedTiming(rows [][]float64, timing *SealedTiming, timeframe string) error {
	if timing == nil {
		return hold("the sealed market frame carries no per-row timing; an older producer cannot prove bar closure")
	}
	if timing.Rule != RuleHyperliquidNative {
		return hold("the sealed market frame timing rule '%s' is not '%s'", timing.Rule, RuleHyperliquidNative)
	}
	interval, err := closureInterval(timeframe)
	if err != nil {
		return err
	}
	if timing.IntervalMS != interval {
		return hold("the sealed market frame interval %d ms does not match %s (%d ms)", timing.IntervalMS, timeframe, interval)
	}
	if len(timing.Bars) != len(rows) {
		return hold("the sealed market frame timing does not cover every row")
	}
	for i, bar := range timing.Bars {
		if len(rows[i]) == 0 {
			return hold("row %d is malformed", i)
		}
		want := bar.OpenMS
		if bar.HasClose {
			want = bar.CloseMS
		}
		if got := int64(rows[i][0]); got != want {
			return hold("sealed row %d timestamp %d contradicts its timing (%d)", i, got, want)
		}
	}
	return nil
}

// ClosedSelection is the part of a frame that had closed at the cutoff.
type ClosedSelection struct {
	Rows          [][]float64
	Timings       []BarTiming
	CutoffMS      int64
	BoundaryMS    int64
	BarOpenMS     int64
	FormingRows   int
	IntervalMS    int64
	timestampKind string
}

// SelectClosed keeps the newest rows that closed at or before the cutoff. A bar that is missing inside the frame does not stop the selection.
func SelectClosed(rows [][]float64, timings []BarTiming, timeframe string, cutoffMS int64, keep, minRows int) (*ClosedSelection, error) {
	if cutoffMS <= 0 {
		return nil, hold("no evaluation cutoff was captured")
	}
	interval, err := closureInterval(timeframe)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, hold("the candle frame carries no rows")
	}
	if len(rows) != len(timings) {
		return nil, hold("the candle timing does not cover every row")
	}
	last := -1
	for i, t := range timings {
		boundary := t.OpenMS + interval
		if t.HasClose && t.CloseMS+1 != boundary {
			return nil, hold("bar opening %d reports closing time %d, which contradicts the %d ms interval", t.OpenMS, t.CloseMS, interval)
		}
		if i > 0 {
			switch prev := timings[i-1].OpenMS; {
			case t.OpenMS == prev:
				return nil, hold("rows %d and %d share opening time %d", i-1, i, t.OpenMS)
			case t.OpenMS < prev:
				return nil, hold("row %d opens before row %d", i, i-1)
			case t.OpenMS < prev+interval:
				return nil, hold("row %d opens before row %d closes", i, i-1)
			}
		}
		if boundary <= cutoffMS {
			last = i
		}
	}
	if last < 0 {
		return nil, hold("no bar in the frame closed at or before the cutoff %d", cutoffMS)
	}
	from := 0
	if keep > 0 {
		from = max(0, last+1-keep)
	}
	s := &ClosedSelection{Rows: rows[from : last+1], Timings: timings[from : last+1], CutoffMS: cutoffMS, BoundaryMS: timings[last].OpenMS + interval,
		BarOpenMS: timings[last].OpenMS, FormingRows: len(rows) - last - 1, IntervalMS: interval}
	if len(s.Rows) < minRows {
		return nil, hold("insufficient closed history: %d closed bars (need %d)", len(s.Rows), minRows)
	}
	for i, row := range s.Rows {
		if err := checkClosedRow(i, row); err != nil {
			return nil, err
		}
	}
	s.timestampKind = timestampKind(s.Rows, s.Timings)
	return s, nil
}

func checkClosedRow(i int, row []float64) error {
	if len(row) != 6 {
		return hold("row %d is malformed", i)
	}
	for _, v := range row[1:] {
		if !isFinite(v) {
			return hold("row %d carries a non-finite price or volume", i)
		}
	}
	switch open, high, low, last, volume := row[1], row[2], row[3], row[4], row[5]; {
	case min(open, high, low, last) <= 0:
		return hold("row %d carries a non-positive price", i)
	case high < low:
		return hold("row %d has high below low", i)
	case volume < 0:
		return hold("row %d has negative volume", i)
	}
	return nil
}

// timestampKind is empty when the rows do not all follow one time rule.
func timestampKind(rows [][]float64, timings []BarTiming) string {
	opening, closing := len(rows) > 0, len(rows) > 0
	for i, t := range timings {
		ts := int64(rows[i][0])
		opening = opening && !t.HasClose && ts == t.OpenMS
		closing = closing && t.HasClose && ts == t.CloseMS
	}
	switch {
	case closing:
		return TimestampNativeClose
	case opening:
		return TimestampOpen
	}
	return ""
}

func (s *ClosedSelection) Frame() (*Frame, error) {
	return NewFrame(s.Rows, nil, Timing{IntervalMS: s.IntervalMS, TimestampKind: s.timestampKind,
		Decision: &DecisionTime{CutoffMS: s.CutoffMS, BoundaryMS: s.BoundaryMS}})
}

// InputSHA256 is the digest that Python takes over its JSON text of the selected rows.
func (s *ClosedSelection) InputSHA256() string {
	b := make([]byte, 0, 96*len(s.Rows))
	b = append(b, `{"rows":[`...)
	for i, row := range s.Rows {
		if i > 0 {
			b = append(b, ',')
		}
		b = strconv.AppendInt(append(b, '['), int64(row[0]), 10)
		for _, v := range row[1:] {
			b = appendPythonFloat(append(b, ','), v)
		}
		b = append(b, ']')
	}
	b = append(b, `],"timing":[`...)
	for i, t := range s.Timings {
		if i > 0 {
			b = append(b, ',')
		}
		b = append(strconv.AppendInt(append(b, '['), t.OpenMS, 10), ',')
		if t.HasClose {
			b = strconv.AppendInt(b, t.CloseMS, 10)
		} else {
			b = append(b, "null"...)
		}
		b = append(b, ']')
	}
	sum := sha256.Sum256(append(b, "]}"...))
	return hex.EncodeToString(sum[:])
}

func appendPythonFloat(b []byte, v float64) []byte {
	if a := math.Abs(v); a != 0 && (a < 1e-4 || a >= 1e16) {
		return strconv.AppendFloat(b, v, 'e', -1, 64)
	}
	from := len(b)
	b = strconv.AppendFloat(b, v, 'f', -1, 64)
	if !strings.Contains(string(b[from:]), ".") {
		b = append(b, ".0"...)
	}
	return b
}
