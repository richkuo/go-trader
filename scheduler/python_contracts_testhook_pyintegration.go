//go:build pyintegration

package main

import (
	"os"
	"slices"
	"strings"
)

const (
	pythonContractOmitTestEnv    = "GO_TRADER_TEST_OMIT_PYTHON_CONTRACT"
	pythonContractUnprobeTestEnv = "GO_TRADER_TEST_UNPROBED_PYTHON_CONTRACT"
)

func init() {
	pythonContractOmitted = pythonContractTestFilter(pythonContractOmitTestEnv)
	pythonContractUnprobed = pythonContractTestFilter(pythonContractUnprobeTestEnv)
}

func pythonContractTestFilter(env string) func(pythonContractKey) bool {
	keys := strings.Split(os.Getenv(env), ",")
	return func(key pythonContractKey) bool { return slices.Contains(keys, key.String()) }
}
