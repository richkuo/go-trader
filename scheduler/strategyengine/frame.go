package strategyengine

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"time"
)

// Cell is one JSON number. encoding/json leaves a plain float64 at 0 for null, so null decodes to NaN here.
type Cell float64

func (c *Cell) UnmarshalJSON(raw []byte) error {
	switch string(bytes.TrimSpace(raw)) {
	case "null":
		*c = Cell(nan)
		return nil
	case `"inf"`:
		*c = Cell(math.Inf(1))
		return nil
	case `"-inf"`:
		*c = Cell(math.Inf(-1))
		return nil
	}
	var v float64
	if err := json.Unmarshal(raw, &v); err != nil {
		return err
	}
	*c = Cell(v)
	return nil
}

func CellRows(rows [][]Cell) [][]float64 {
	out := make([][]float64, len(rows))
	for i, row := range rows {
		out[i] = CellValues(row)
	}
	return out
}

func CellValues(row []Cell) []float64 {
	out := make([]float64, len(row))
	for i, v := range row {
		out[i] = float64(v)
	}
	return out
}

const (
	TimestampOpen        = "open"
	TimestampNativeClose = "native_close_inclusive"
)

// DecisionTime is the closed-bar cutoff and boundary of a check. A zero value stays unknown.
type DecisionTime struct {
	CutoffMS   int64 `json:"cutoff_ms"`
	BoundaryMS int64 `json:"boundary_ms"`
}

// Timing is what the caller declares about the candle times. A zero value stays unknown.
// Decision is set for a check at run time and is nil for a historical run, as FRAME_DECISION_TIME_ATTR is in Python.
type Timing struct {
	IntervalMS           int64   `json:"interval_ms"`
	TimestampKind        string  `json:"timestamp_kind"`
	ReceivedOrderDefects []int64 `json:"received_order_defect_ms"`
	// NoTimeZone says that the times carry no time zone. A strategy that needs exact times then wants a declared TimestampKind.
	NoTimeZone bool `json:"no_time_zone"`

	Decision *DecisionTime `json:"decision_time"`
}

type Frame struct {
	Timing
	TimeMS                         []int64
	Open, High, Low, Close, Volume []float64
	Extra                          map[string][]float64
}

func NewFrame(candles [][]float64, extra map[string][]float64, timing Timing) (*Frame, error) {
	n := len(candles)
	if timing.IntervalMS < 0 {
		return nil, fmt.Errorf("interval_ms: %d is negative", timing.IntervalMS)
	}
	if k := timing.TimestampKind; k != "" && k != TimestampOpen && k != TimestampNativeClose {
		return nil, fmt.Errorf("timestamp_kind: %q is not %s or %s", k, TimestampOpen, TimestampNativeClose)
	}
	if n == 0 {
		return nil, fmt.Errorf("candles: at least one row is required")
	}
	f := &Frame{Timing: timing, TimeMS: make([]int64, n), Open: make([]float64, n), High: make([]float64, n), Low: make([]float64, n),
		Close: make([]float64, n), Volume: make([]float64, n), Extra: extra}
	for i, row := range candles {
		if len(row) != 6 {
			return nil, fmt.Errorf("candles[%d]: %d fields, want 6 (time_ms, open, high, low, close, volume)", i, len(row))
		}
		for k, v := range row {
			if math.IsNaN(v) || math.IsInf(v, 0) {
				return nil, fmt.Errorf("candles[%d][%d]: not a finite number", i, k)
			}
		}
		if row[0] != math.Trunc(row[0]) || math.Abs(row[0]) > 1<<53 {
			return nil, fmt.Errorf("candles[%d]: time_ms %v is not an integer", i, row[0])
		}
		f.TimeMS[i] = int64(row[0])
		if i > 0 && f.TimeMS[i] < f.TimeMS[i-1] {
			return nil, fmt.Errorf("candles[%d]: time_ms %d is before %d", i, f.TimeMS[i], f.TimeMS[i-1])
		}
		f.Open[i], f.High[i], f.Low[i], f.Close[i], f.Volume[i] = row[1], row[2], row[3], row[4], row[5]
	}
	for name, col := range extra {
		if len(col) != n {
			return nil, fmt.Errorf("columns[%s]: %d rows, want %d", name, len(col), n)
		}
	}
	return f, nil
}

func (f *Frame) Len() int { return len(f.Close) }

func (f *Frame) typicalPrice() []float64 {
	out := make([]float64, f.Len())
	for i := range out {
		out[i] = (f.High[i] + f.Low[i] + f.Close[i]) / 3
	}
	return out
}

func (f *Frame) dayKeys(loc *time.Location) []int64 {
	out := make([]int64, f.Len())
	for i, ms := range f.TimeMS {
		t := time.UnixMilli(ms).In(loc)
		_, offset := t.Zone()
		out[i] = floorDiv(ms+int64(offset)*1000, 86_400_000)
	}
	return out
}

func floorDiv(a, b int64) int64 {
	q := a / b
	if a%b != 0 && (a < 0) != (b < 0) {
		q--
	}
	return q
}

type Column struct {
	Name   string
	Values []float64
	Text   []string
}

type Result struct {
	Signal  []float64
	Columns []Column
}

func newResult(n int) *Result { return &Result{Signal: make([]float64, n)} }

func (r *Result) set(name string, values []float64) {
	for i := range r.Columns {
		if r.Columns[i].Name == name {
			r.Columns[i] = Column{Name: name, Values: values}
			return
		}
	}
	r.Columns = append(r.Columns, Column{Name: name, Values: values})
}

func (r *Result) setText(name string, values []string) {
	r.Columns = append(r.Columns, Column{Name: name, Text: values})
}

func nullable(values []float64) []any {
	out := make([]any, len(values))
	for i, v := range values {
		switch {
		case math.IsNaN(v):
		case math.IsInf(v, 1):
			out[i] = "inf"
		case math.IsInf(v, -1):
			out[i] = "-inf"
		default:
			out[i] = v
		}
	}
	return out
}

func (r *Result) MarshalJSON() ([]byte, error) {
	cols := make(map[string]any, len(r.Columns)+1)
	cols["signal"] = nullable(r.Signal)
	for _, c := range r.Columns {
		if c.Text != nil {
			cols[c.Name] = c.Text
		} else {
			cols[c.Name] = nullable(c.Values)
		}
	}
	return json.Marshal(cols)
}
