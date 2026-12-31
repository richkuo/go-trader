package main

import "golang.org/x/sys/unix"

const (
	rhTerminalGet = unix.TIOCGETA
	rhTerminalSet = unix.TIOCSETA
)
