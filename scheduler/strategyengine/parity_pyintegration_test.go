//go:build pyintegration

package strategyengine

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func pythonCases(t *testing.T, mode string, visit func(line []byte)) {
	t.Helper()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	python := filepath.Join(root, ".venv", "bin", "python3")
	if _, err := os.Stat(python); err != nil {
		t.Fatalf("the parity cases need the project environment (uv sync): %v", err)
	}
	cmd := exec.Command(python, filepath.Join(root, "scripts", "strategy_engine_cases.py"), mode)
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
		t.Fatalf("strategy_engine_cases.py %s: %v\n%s", mode, err, stderr.String())
	}
	if n == 0 {
		t.Fatalf("strategy_engine_cases.py %s produced no cases", mode)
	}
}

func TestStrategyEngineParamsMatchPythonRegistry(t *testing.T) {
	catalog, err := DefaultCatalog()
	if err != nil {
		t.Fatal(err)
	}
	accepted, refused := 0, 0
	pythonCases(t, "params", func(line []byte) {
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
	})
	t.Logf("accepted=%d refused=%d", accepted, refused)
}
