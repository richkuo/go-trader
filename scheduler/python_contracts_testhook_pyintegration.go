//go:build pyintegration

package main

import (
	"os"
	"slices"
	"strings"
)

const pythonContractOmitTestEnv = "GO_TRADER_TEST_OMIT_PYTHON_CONTRACT"

func init() {
	if omit := os.Getenv(pythonContractOmitTestEnv); omit != "" {
		keys := strings.Split(omit, ",")
		pythonContractOmitted = func(key pythonContractKey) bool { return slices.Contains(keys, key.String()) }
	}
}
