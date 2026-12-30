//go:build pyintegration

package main

import (
	"os"
	"path/filepath"
	"testing"
)

func pyintegrationBinary(t *testing.T) string {
	t.Helper()
	if raceBuildEnabled {
		return sharedTestBinary(t, "pyintegration-race")
	}
	return sharedTestBinary(t, "pyintegration")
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
