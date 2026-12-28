package main

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func diag2295(format string, args ...any) {
	path := os.Getenv("DIAG_2295_LOG")
	if path == "" {
		return
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o666)
	if err != nil {
		return
	}
	defer f.Close()
	f.WriteString(fmt.Sprintf(format, args...) + "\n")
}

func diag2295Pressure(kind string) int64 {
	blob, err := os.ReadFile("/proc/pressure/" + kind)
	if err != nil {
		return -1
	}
	_, total, ok := strings.Cut(strings.SplitN(string(blob), "\n", 2)[0], "total=")
	if !ok {
		return -1
	}
	n, err := strconv.ParseInt(strings.TrimSpace(total), 10, 64)
	if err != nil {
		return -1
	}
	return n
}

func diag2295Child(start time.Time, cpu0, io0 int64, cmdArgs []string, state *os.ProcessState, ctxErr error) {
	if os.Getenv("DIAG_2295_LOG") == "" || state == nil {
		return
	}
	ru, ok := state.SysUsage().(*syscall.Rusage)
	if !ok {
		return
	}
	diag2295("child pid=%d start_ms=%d wall_ms=%d user_ms=%d sys_ms=%d majflt=%d inblock=%d nivcsw=%d nvcsw=%d psi_cpu_ms=%d psi_io_ms=%d ctx_err=%v args=%q sched=%q",
		os.Getpid(), start.UnixMilli(), time.Since(start).Milliseconds(), state.UserTime().Milliseconds(), state.SystemTime().Milliseconds(),
		int64(ru.Majflt), int64(ru.Inblock), int64(ru.Nivcsw), int64(ru.Nvcsw),
		(diag2295Pressure("cpu")-cpu0)/1000, (diag2295Pressure("io")-io0)/1000, ctxErr != nil, strings.Join(cmdArgs, " "), strings.Join(os.Args, " "))
}
