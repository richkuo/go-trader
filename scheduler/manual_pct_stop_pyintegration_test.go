//go:build pyintegration

package main

import "testing"

func hlCaseManualPctStopPython(t *testing.T) {
	root := entryOperatorRepoRoot(t)
	t.Chdir(root)
	t.Setenv("PYTHONPATH", hlReadsPythonDir(t))
	hlCaseManualPctStopOn(t, hlReadsPython)
}

func percentStops(v *hlOrdersVenue) []int64 {
	oids, _, _ := (&pctStopBench{v: v}).slOnVenue()
	return oids
}
