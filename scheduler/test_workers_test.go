package main

import (
	"bytes"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
)

const (
	testWorkersEnv = "GO_TRADER_TEST_WORKERS"
	testBinDirEnv  = "GO_TRADER_TEST_BIN_DIR"
	testBatchCap   = 12
)

func TestMain(m *testing.M) {
	flag.Parse()
	workers, _ := strconv.Atoi(os.Getenv(testWorkersEnv))
	os.Unsetenv(testWorkersEnv)
	if workers < 2 || !testWorkersApply() {
		os.Exit(m.Run())
	}
	names, err := selectedTestNames()
	if err != nil {
		fmt.Fprintf(os.Stderr, "list the tests for %d workers: %v\n", workers, err)
		os.Exit(2)
	}
	if len(names) < 2 {
		os.Exit(m.Run())
	}
	os.Exit(runTestWorkers(names, workers))
}

func testWorkersApply() bool {
	unset := map[string]string{
		"test.list": "", "test.bench": "", "test.fuzz": "", "test.coverprofile": "", "test.gocoverdir": "", "test.cpuprofile": "",
		"test.memprofile": "", "test.blockprofile": "", "test.mutexprofile": "", "test.trace": "", "test.shuffle": "off",
	}
	for name, want := range unset {
		if f := flag.Lookup(name); f != nil && f.Value.String() != want {
			return false
		}
	}
	for _, name := range []string{"test.run", "test.skip"} {
		if f := flag.Lookup(name); f != nil && strings.Contains(f.Value.String(), "/") {
			return false
		}
	}
	v := flag.Lookup("test.v")
	return v == nil || v.Value.String() != "test2json"
}

func selectedTestNames() ([]string, error) {
	run, err := regexp.Compile(flag.Lookup("test.run").Value.String())
	if err != nil {
		return nil, err
	}
	skipText := flag.Lookup("test.skip").Value.String()
	skip, err := regexp.Compile(skipText)
	if err != nil {
		return nil, err
	}
	out, err := exec.Command(os.Args[0], "-test.list=^(Test|Fuzz|Example)").Output()
	if err != nil {
		return nil, err
	}
	var names []string
	for _, name := range strings.Fields(string(out)) {
		if run.MatchString(name) && (skipText == "" || !skip.MatchString(name)) {
			names = append(names, name)
		}
	}
	return names, nil
}

func runTestWorkers(names []string, workers int) int {
	var args []string
	for i := 1; i < len(os.Args); i++ {
		name, _, inline := strings.Cut(strings.TrimLeft(os.Args[i], "-"), "=")
		if name == "test.run" || name == "test.skip" || name == "test.testlogfile" {
			if !inline {
				i++
			}
			continue
		}
		args = append(args, os.Args[i])
	}
	size := len(names) / (workers * 8)
	size = max(1, min(size, testBatchCap))
	batches := make(chan []string, len(names))
	total := 0
	for start := 0; start < len(names); start += size {
		batches <- names[start:min(start+size, len(names))]
		total++
	}
	close(batches)

	var mu sync.Mutex
	running := map[*os.Process]bool{}
	stopped := false
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGQUIT, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		sig := <-quit
		mu.Lock()
		defer mu.Unlock()
		stopped = true
		for p := range running {
			p.Signal(sig)
		}
	}()

	failed, done := 0, 0
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for batch := range batches {
				cmd := exec.Command(os.Args[0], append([]string{"-test.run=^(" + strings.Join(batch, "|") + ")$"}, args...)...)
				var out bytes.Buffer
				cmd.Stdout, cmd.Stderr = &out, &out
				mu.Lock()
				if stopped {
					mu.Unlock()
					return
				}
				err := cmd.Start()
				if err == nil {
					running[cmd.Process] = true
				}
				mu.Unlock()
				if err == nil {
					err = cmd.Wait()
				}
				mu.Lock()
				delete(running, cmd.Process)
				done++
				os.Stdout.Write(out.Bytes())
				if err != nil {
					failed++
					fmt.Printf("FAIL: test worker batch %s: %v\n", strings.Join(batch, " "), err)
				}
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	fmt.Printf("test workers: %d tests in %d of %d batches on %d workers, %d failed\n", len(names), done, total, workers, failed)
	if failed > 0 || done != total {
		return 1
	}
	return 0
}

func buildSharedTestBinary(name string, build func(out string) error) (string, error) {
	dir := os.Getenv(testBinDirEnv)
	if dir == "" {
		tmp, err := os.MkdirTemp("", name+"-bin-")
		if err != nil {
			return "", err
		}
		out := filepath.Join(tmp, "go-trader")
		return out, build(out)
	}
	dir = filepath.Join(dir, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	lock, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return "", err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return "", err
	}
	out := filepath.Join(dir, "go-trader")
	if _, err := os.Stat(out); err == nil {
		return out, nil
	}
	if err := build(out + ".tmp"); err != nil {
		return "", err
	}
	return out, os.Rename(out+".tmp", out)
}
