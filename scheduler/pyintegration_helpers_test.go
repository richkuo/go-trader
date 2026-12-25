//go:build pyintegration

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
)

var (
	pyintegrationBinOnce sync.Once
	pyintegrationBinPath string
	pyintegrationBinErr  error
)

func pyintegrationBinary(t *testing.T) string {
	t.Helper()
	pyintegrationBinOnce.Do(func() {
		_, thisFile, _, ok := runtime.Caller(0)
		if !ok {
			pyintegrationBinErr = fmt.Errorf("runtime.Caller failed")
			return
		}
		name, args := "pyintegration", []string{"build"}
		if raceBuildEnabled {
			name, args = "pyintegration-race", []string{"build", "-race"}
		}
		pyintegrationBinPath, pyintegrationBinErr = buildSharedTestBinary(name, func(out string) error {
			cmd := exec.Command("go", append(args, "-tags", "pyintegration", "-o", out, ".")...)
			cmd.Dir = filepath.Dir(thisFile)
			if msg, err := cmd.CombinedOutput(); err != nil {
				return fmt.Errorf("go build: %v: %s", err, msg)
			}
			return nil
		})
	})
	if pyintegrationBinErr != nil {
		t.Fatal(pyintegrationBinErr)
	}
	return pyintegrationBinPath
}

func pyRepoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, ".venv", "bin", "python3")); err != nil {
		t.Skipf("repository virtualenv missing (%v); run uv sync", err)
	}
	return root
}
