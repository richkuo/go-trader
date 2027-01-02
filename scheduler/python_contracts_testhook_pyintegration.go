//go:build pyintegration

package main

import "os"

const pythonContractOmitTestEnv = "GO_TRADER_TEST_OMIT_PYTHON_CONTRACT"

func init() {
	if omit := os.Getenv(pythonContractOmitTestEnv); omit != "" {
		pythonContractOmitted = func(key pythonContractKey) bool { return key.String() == omit }
	}
}
