//go:build !linux && !darwin

package main

import (
	"fmt"
	"runtime"
)

func readStateDiskFile(string) (stateDiskFile, error) {
	return stateDiskFile{}, fmt.Errorf("state disk space cannot be measured on %s; only linux and darwin are supported", runtime.GOOS)
}

func readStateDiskSpace(string) (stateDiskSpace, error) {
	return stateDiskSpace{}, fmt.Errorf("state disk space cannot be measured on %s; only linux and darwin are supported", runtime.GOOS)
}
