package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"
)

func TestDIMomentumSourceGuard(t *testing.T) {
	files, err := filepath.Glob("di_momentum_*.go")
	if err != nil {
		t.Fatal(err)
	}
	banned := map[string]string{
		"runPython":                  "a trading Python runner",
		"runPythonReadOnly":          "a trading Python runner",
		"runPythonSideEffect":        "a side-effect Python runner",
		"runPythonSideEffectWithEnv": "a side-effect Python runner",
		"spawnPythonProcess":         "a credentialed Python child",
		"spawnPythonProcessWithEnv":  "a credentialed Python child",
		"FetchUICandles":             "a venue candle fetch",
		"FetchPrices":                "a venue price fetch",
		"hlInfoPost":                 "a venue read",
		"hlPostInfoTo":               "a venue read",
		"fetchIncremental":           "a feed fetch",
		"recoverKeyOnce":             "a feed recovery",
		"ApplyGeneration":            "a feed requirement change",
		"deriveFeedRequirements":     "a feed requirement change",
		"cycleRequirementsForDue":    "a feed requirement change",
		"prepareMarketSnapshot":      "mandatory snapshot preparation",
		"SendToAllChannels":          "a broadcast send",
		"SendToAllChannelsDelivered": "a broadcast send",
		"SendToPartitionChannels":    "a broadcast send",
		"SendToChannel":              "a channel fallback send",
		"sendTradeDestination":       "a retrying DM-then-channel send",
		"SendOwnerDM":                "a broadcast owner send",
		"ensurePositionTradeID":      "a book mutation",
		"recordSaveOutcome":          "save health",
		"SaveAllCycle":               "a trading save",
		"SavePartition":              "a trading save",
	}
	checked := 0
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		checked++
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			id, ok := n.(*ast.Ident)
			if !ok {
				return true
			}
			if why, bad := banned[id.Name]; bad {
				t.Errorf("%s: momentum advisory code references %s (%s); the advisory path must stay out of trading, feed demand, book saves and broadcast sends", fset.Position(id.Pos()), id.Name, why)
			}
			return true
		})
	}
	if checked < 9 {
		t.Fatalf("the guard checked %d advisory files, want at least 9", checked)
	}
}
