//go:build pyintegration

package strategyengine

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

func pythonCases(t *testing.T, visit func(line []byte), args ...string) {
	t.Helper()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	python := filepath.Join(root, ".venv", "bin", "python3")
	if _, err := os.Stat(python); err != nil {
		t.Fatalf("the parity cases need the project environment (uv sync): %v", err)
	}
	// Go caches a test result and cannot see the Python files. Each CI lane has its own TMPDIR, so this read keeps a cached pass out of CI.
	_ = os.TempDir()
	cmd := exec.Command(python, append([]string{filepath.Join(root, "scripts", "strategy_engine_cases.py")}, args...)...)
	cmd.Dir = root
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReaderSize(stdout, 1<<20)
	n := 0
	for {
		line, err := reader.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			visit(line)
			n++
		}
		if err != nil {
			break
		}
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("strategy_engine_cases.py %v: %v\n%s", args, err, stderr.String())
	}
	if n == 0 {
		t.Fatalf("strategy_engine_cases.py %v produced no cases", args)
	}
}

func TestStrategyEngineParamsMatchPythonRegistry(t *testing.T) {
	catalog, err := DefaultCatalog()
	if err != nil {
		t.Fatal(err)
	}
	accepted, refused := 0, 0
	pythonCases(t, func(line []byte) {
		var c struct {
			Strategy, Platform, Error string
			Overrides, Params         Params
		}
		if err := json.Unmarshal(line, &c); err != nil {
			t.Fatal(err)
		}
		entry, err := catalog.Entry(KindOpen, c.Strategy)
		if err != nil {
			t.Fatal(err)
		}
		got, err := entry.Resolve(c.Platform, c.Overrides)
		if c.Error != "" {
			refused++
			if err == nil {
				t.Errorf("%s/%s %v: Go accepts, Python refuses: %s", c.Strategy, c.Platform, c.Overrides, c.Error)
			} else if strings.Contains(c.Error, "violated") != strings.Contains(err.Error(), "violated") {
				t.Errorf("%s/%s %v: Go %q, Python %q", c.Strategy, c.Platform, c.Overrides, err, c.Error)
			}
			return
		}
		accepted++
		if err != nil {
			t.Errorf("%s/%s %v: Go refuses, Python accepts: %v", c.Strategy, c.Platform, c.Overrides, err)
		} else if !reflect.DeepEqual(got, c.Params) {
			t.Errorf("%s/%s %v: Go %v, Python %v", c.Strategy, c.Platform, c.Overrides, got, c.Params)
		}
	}, "params")
	t.Logf("accepted=%d refused=%d", accepted, refused)
}

func values(cells []any) []float64 {
	out := make([]float64, len(cells))
	for i, c := range cells {
		switch v := c.(type) {
		case float64:
			out[i] = v
		case string:
			out[i] = math.NaN()
			if v == "inf" || v == "-inf" {
				out[i], _ = strconv.ParseFloat(v, 64)
			}
		default:
			out[i] = math.NaN()
		}
	}
	return out
}

const parityTolerance = 1e-9

func sameNumber(got, want float64) bool {
	if math.IsNaN(got) || math.IsNaN(want) {
		return math.IsNaN(got) && math.IsNaN(want)
	}
	if math.IsInf(got, 0) || math.IsInf(want, 0) {
		return got == want
	}
	return got == want || math.Abs(got-want) <= parityTolerance*math.Max(math.Abs(got), math.Abs(want))
}

func columnMismatch(got, want []float64, exact bool) string {
	if len(got) != len(want) {
		return fmt.Sprintf("Go has %d rows, Python %d", len(got), len(want))
	}
	for i := range got {
		same := sameNumber(got[i], want[i])
		if exact {
			same = got[i] == want[i] || (math.IsNaN(got[i]) && math.IsNaN(want[i]))
		}
		if !same {
			return fmt.Sprintf("row %d: Go %v, Python %v", i, got[i], want[i])
		}
	}
	return ""
}

func TestStrategyEngineStrategiesMatchPython(t *testing.T) {
	frames, timings, inputs := map[string][][]float64{}, map[string]Timing{}, map[string]any{}
	type tally struct{ evaluated, refused, signals int }
	seen := map[string]*tally{}
	pythonCases(t, func(line []byte) {
		var c struct {
			Frame, Strategy, Error, Input string
			Platforms                     []string
			CaseFrame                     string `json:"case_frame"`
			Candles                       [][]float64
			Timing                        *Timing
			Decision                      *DecisionTime
			Overrides                     Params
			Value                         json.RawMessage
			Inputs                        map[string]string
			Extra                         map[string][]Cell
			Columns                       map[string][]any
		}
		if err := json.Unmarshal(line, &c); err != nil {
			t.Fatal(err)
		}
		if c.Input != "" {
			value, err := DecodeSealed(c.Value)
			if err != nil {
				t.Fatal(err)
			}
			inputs[c.Input] = value
			return
		}
		if c.Timing == nil {
			c.Timing = &Timing{}
			*c.Timing = timings[c.CaseFrame]
		}
		if c.Frame != "" {
			frames[c.Frame], timings[c.Frame] = c.Candles, *c.Timing
			return
		}
		label := fmt.Sprintf("%s/%v on %s %v %v %v", c.Strategy, c.Platforms, c.CaseFrame, c.Overrides, c.Inputs, c.Decision)
		for name, id := range c.Inputs {
			c.Overrides[name] = inputs[id]
		}
		extra := map[string][]float64{}
		for name, col := range c.Extra {
			extra[name] = CellValues(col)
		}
		if seen[c.Strategy] == nil {
			seen[c.Strategy] = &tally{}
		}
		n := seen[c.Strategy]
		timing := *c.Timing
		timing.Decision = c.Decision
		f, err := NewFrame(frames[c.CaseFrame], extra, timing)
		if err != nil {
			t.Fatal(err)
		}
		for _, platform := range c.Platforms {
			result, _, err := Evaluate(c.Strategy, platform, c.Overrides, f)
			if c.Error != "" {
				n.refused++
				if err == nil {
					t.Errorf("%s: Go accepts, Python refuses: %s", label, c.Error)
				}
				continue
			}
			if err != nil {
				t.Errorf("%s: Go refuses, Python accepts: %v", label, err)
				continue
			}
			n.evaluated++
			if diff := columnMismatch(result.Signal, values(c.Columns["signal"]), true); diff != "" {
				t.Errorf("%s: signal: %s", label, diff)
			}
			for _, v := range result.Signal {
				if v != 0 && !math.IsNaN(v) {
					n.signals++
				}
			}
			want := maps.Clone(c.Columns)
			delete(want, "signal")
			for _, col := range result.Columns {
				cells, ok := want[col.Name]
				if !ok {
					t.Errorf("%s: Go returns column %s, Python does not", label, col.Name)
					continue
				}
				delete(want, col.Name)
				if col.Text != nil {
					for i, v := range col.Text {
						if v != cells[i] {
							t.Errorf("%s: %s: row %d: Go %q, Python %v", label, col.Name, i, v, cells[i])
							break
						}
					}
				} else if diff := columnMismatch(col.Values, values(cells), false); diff != "" {
					t.Errorf("%s: %s: %s", label, col.Name, diff)
				}
			}
			for name := range want {
				if given, isInput := extra[name]; isInput && columnMismatch(given, values(want[name]), true) == "" {
					continue // Python keeps an input column in its result, and Go returns only what the strategy writes.
				}
				t.Errorf("%s: Python returns column %s, Go does not", label, name)
			}
		}
	}, "strategies", strings.Join(Ported(), ","))
	for _, name := range Ported() {
		n := seen[name]
		if n == nil || n.evaluated == 0 {
			t.Errorf("%s: no parity case ran", name)
			continue
		}
		t.Logf("%s: evaluated=%d refused=%d nonzero_signals=%d", name, n.evaluated, n.refused, n.signals)
		if n.signals == 0 && name != "hold" {
			t.Errorf("%s: no case produced a signal, so signal parity is not proven", name)
		}
	}
}

// jsonMismatch names the first field where two JSON documents differ. Numbers use the tolerance; text, flags and field names are exact.
func jsonMismatch(t *testing.T, got any, want json.RawMessage) string {
	t.Helper()
	raw, err := json.Marshal(got)
	if err != nil {
		return "Go cannot write its result: " + err.Error()
	}
	var g, w any
	if err := errors.Join(json.Unmarshal(raw, &g), json.Unmarshal(want, &w)); err != nil {
		t.Fatal(err)
	}
	var walk func(path string, g, w any) string
	walk = func(path string, g, w any) string {
		gm, gok := g.(map[string]any)
		wm, wok := w.(map[string]any)
		if gok && wok {
			for k := range gm {
				if _, ok := wm[k]; !ok {
					return path + "." + k + " is only in Go"
				}
			}
			for k, v := range wm {
				if _, ok := gm[k]; !ok {
					return path + "." + k + " is only in Python"
				}
				if diff := walk(path+"."+k, gm[k], v); diff != "" {
					return diff
				}
			}
			return ""
		}
		gn, gok := g.(float64)
		wn, wok := w.(float64)
		if (gok && wok && sameNumber(gn, wn)) || reflect.DeepEqual(g, w) {
			return ""
		}
		return fmt.Sprintf("%s: Go %v, Python %v", path, g, w)
	}
	return walk("result", g, w)
}

func TestStrategyEngineMarketStateMatchesPython(t *testing.T) {
	frames := map[string][][]float64{}
	accepted, refused, labels := map[string]int{}, map[string]int{}, map[string]int{}
	pythonCases(t, func(line []byte) {
		var c struct {
			Frame, Case, Timeframe, Input string
			Candles                       [][]float64
			CaseFrame                     string `json:"case_frame"`
			Bars                          int
			Windows                       string
			ATRWindow                     string `json:"atr_window"`
			Injected                      *string
			Override                      *RegimeOverride
			Signal                        int
			Closes                        []Cell
			FetchError                    string `json:"fetch_error"`
			Rows                          [][]Cell
			Timing                        *struct {
				Rule     string
				Interval int64 `json:"interval_ms"`
				Bars     [][3]any
			}
			Cutoff  int64
			Keep    int
			MinRows int `json:"min_rows"`
			Want    json.RawMessage
			Error   *string
		}
		if err := json.Unmarshal(line, &c); err != nil {
			t.Fatal(err)
		}
		if c.Frame != "" {
			frames[c.Frame] = c.Candles
			return
		}
		var f *Frame
		label := fmt.Sprintf("%s %s %s", c.Case, c.Input, c.Timeframe)
		if c.CaseFrame != "" {
			var err error
			if f, err = NewFrame(frames[c.CaseFrame][:c.Bars], nil, Timing{}); err != nil {
				t.Fatal(err)
			}
			label = fmt.Sprintf("%s on %s[:%d] windows=%s atr=%s", c.Case, c.CaseFrame, c.Bars, c.Windows, c.ATRWindow)
			if c.Injected != nil {
				label += " injected=" + *c.Injected
			}
		}
		var got any
		var err error
		exactError := false
		switch c.Case {
		case "atr":
			got = map[string]float64{"simple": LatestATR(f, ATRMethodSimple), "wilder": LatestATR(f, ATRMethodWilder)}
		case "regime":
			var windows map[string]RegimeSpec
			var view RegimeView
			var echo *RegimeOverrideEcho
			if windows, err = ParseRegimeWindows(c.Windows); err == nil {
				view, err = PrepareRegime(f, RegimeRequest{Enabled: true, Windows: windows, ATRWindow: c.ATRWindow, Injected: c.Injected})
			}
			if err == nil {
				view, echo = ApplyRegimeOverride(view, c.Override, c.ATRWindow)
				labels[view.LiveATR]++
			}
			got = map[string]any{"payload": view.Payload, "live": view.LiveATR, "strategy": view.Strategy, "echo": echo}
		case "htf":
			signal, block, indicators := FilterByHigherTimeframe(c.Signal, "BTC", c.Timeframe, func(string, int) ([]float64, error) {
				if c.FetchError != "" {
					return nil, errors.New(c.FetchError)
				}
				if c.Closes == nil {
					return nil, nil
				}
				return CellValues(c.Closes), nil
			})
			if indicators == nil {
				indicators = map[string]float64{}
			}
			got = map[string]any{"signal": signal, "block": block, "indicators": indicators}
		case "htf_blocks":
			got = []HTFBlock{HTFSkipped("1h", "funding_skew"), HTFNotEvaluated("1d", "held")}
		case "closed":
			exactError = true
			label = fmt.Sprintf("closed %s cutoff=%d keep=%d min=%d", c.Timeframe, c.Cutoff, c.Keep, c.MinRows)
			var timing *SealedTiming
			if c.Timing != nil {
				timing = &SealedTiming{Rule: c.Timing.Rule, IntervalMS: c.Timing.Interval}
				for _, b := range c.Timing.Bars {
					timing.Bars = append(timing.Bars, BarTiming{int64(b[0].(float64)), int64(b[1].(float64)), b[2].(bool)})
				}
			}
			rows := CellRows(c.Rows)
			var s *ClosedSelection
			if err = CheckSealedTiming(rows, timing, c.Timeframe); err == nil {
				s, err = SelectClosed(rows, timing.Bars, c.Timeframe, c.Cutoff, c.Keep, c.MinRows)
			}
			if err == nil {
				frame, ferr := s.Frame()
				if ferr != nil {
					t.Fatal(ferr)
				}
				got = map[string]any{"enabled": true, "held": false, "hold_reason": "", "cutoff_ms": s.CutoffMS, "decision_boundary_ms": s.BoundaryMS,
					"bar_open_ms": s.BarOpenMS, "closure_rule": RuleHyperliquidNative, "interval_ms": frame.IntervalMS, "rows": frame.Len(),
					"forming_rows_dropped": s.FormingRows, "input_sha256": s.InputSHA256(), "first_ms": frame.TimeMS[0], "timestamp_kind": frame.TimestampKind}
			}
		default:
			t.Fatalf("unknown case %q", c.Case)
		}
		if c.Error != nil {
			refused[c.Case]++
			if err == nil {
				t.Errorf("%s: Go accepts, Python refuses: %s", label, *c.Error)
			} else if exactError && err.Error() != *c.Error {
				t.Errorf("%s: Go %q, Python %q", label, err, *c.Error)
			}
			return
		}
		accepted[c.Case]++
		if err != nil {
			t.Errorf("%s: Go refuses, Python accepts: %v", label, err)
		} else if diff := jsonMismatch(t, got, c.Want); diff != "" {
			t.Errorf("%s: %s", label, diff)
		}
	}, "market")
	t.Logf("accepted=%v refused=%v labels=%v", accepted, refused, labels)
	for _, classifier := range []string{ClassifierADX, ClassifierComposite} {
		for _, name := range regimeLabels[classifier] {
			if labels[name] == 0 {
				t.Errorf("no case produced the label %s, so its parity is not proven", name)
			}
		}
	}
}
