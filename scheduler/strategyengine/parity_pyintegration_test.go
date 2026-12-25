//go:build pyintegration

package strategyengine

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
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

type cell struct {
	value float64
	text  string
}

func (c *cell) UnmarshalJSON(raw []byte) error {
	switch {
	case bytes.Equal(raw, []byte("null")):
		c.value = math.NaN()
	case raw[0] == '"':
		if err := json.Unmarshal(raw, &c.text); err != nil {
			return err
		}
		c.value = math.NaN()
		if c.text == "inf" || c.text == "-inf" {
			c.value, _ = strconv.ParseFloat(c.text, 64)
			c.text = ""
		}
	default:
		return json.Unmarshal(raw, &c.value)
	}
	return nil
}

func values(cells []cell) []float64 {
	out := make([]float64, len(cells))
	for i, c := range cells {
		out[i] = c.value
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
	frames, timings := map[string][][]float64{}, map[string]Timing{}
	type tally struct{ evaluated, refused, signals int }
	seen := map[string]*tally{}
	pythonCases(t, func(line []byte) {
		var c struct {
			Frame, Strategy, Platform, Error string
			CaseFrame                        string `json:"case_frame"`
			Candles                          [][]float64
			Timing                           Timing
			Overrides                        Params
			Extra                            map[string][]float64
			Columns                          map[string][]cell
		}
		if err := json.Unmarshal(line, &c); err != nil {
			t.Fatal(err)
		}
		if c.Frame != "" {
			frames[c.Frame], timings[c.Frame] = c.Candles, c.Timing
			return
		}
		label := fmt.Sprintf("%s/%s on %s %v", c.Strategy, c.Platform, c.CaseFrame, c.Overrides)
		if seen[c.Strategy] == nil {
			seen[c.Strategy] = &tally{}
		}
		n := seen[c.Strategy]
		f, err := NewFrame(frames[c.CaseFrame], c.Extra, timings[c.CaseFrame])
		if err != nil {
			t.Fatal(err)
		}
		result, _, err := Evaluate(c.Strategy, c.Platform, c.Overrides, f)
		if c.Error != "" {
			n.refused++
			if err == nil {
				t.Errorf("%s: Go accepts, Python refuses: %s", label, c.Error)
			}
			return
		}
		if err != nil {
			t.Errorf("%s: Go refuses, Python accepts: %v", label, err)
			return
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
		delete(c.Columns, "signal")
		for _, col := range result.Columns {
			want, ok := c.Columns[col.Name]
			if !ok {
				t.Errorf("%s: Go returns column %s, Python does not", label, col.Name)
				continue
			}
			delete(c.Columns, col.Name)
			if col.Text != nil {
				for i, v := range col.Text {
					if v != want[i].text {
						t.Errorf("%s: %s: row %d: Go %q, Python %q", label, col.Name, i, v, want[i].text)
						break
					}
				}
			} else if diff := columnMismatch(col.Values, values(want), false); diff != "" {
				t.Errorf("%s: %s: %s", label, col.Name, diff)
			}
		}
		for name := range c.Columns {
			t.Errorf("%s: Python returns column %s, Go does not", label, name)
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
