//go:build pyintegration

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestStrategyEngineBacktestsMatchPython(t *testing.T) {
	root := pyRepoRoot(t)
	_ = os.TempDir() // Go keys its test cache on this read, so each CI lane runs the test.
	cmd := exec.Command(filepath.Join(root, ".venv", "bin", "python3"), filepath.Join(root, "scripts", "strategy_engine_backtests.py"))
	cmd.Env = append(os.Environ(), "GO_TRADER_SCHEDULER_BIN="+pyintegrationBinary(t))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out[max(0, len(out)-4000):])
	}
}
