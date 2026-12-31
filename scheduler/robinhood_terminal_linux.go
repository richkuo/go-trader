package main

import "golang.org/x/sys/unix"

const (
	rhTerminalGet = unix.TCGETS
	rhTerminalSet = unix.TCSETS
)
