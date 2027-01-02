package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	pythonInterpreterPath = ".venv/bin/python3"

	probeTimeout           = 15 * time.Second
	pythonProbeWorkers     = 4
	pythonProbeOutputLimit = 1 << 20
)

type pythonInterpreterState int

const (
	pythonInterpreterUnusable pythonInterpreterState = iota
	pythonInterpreterAbsent
	pythonInterpreterPresent
)

func currentPythonInterpreter() pythonInterpreterState {
	if _, err := os.Lstat(pythonInterpreterPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return pythonInterpreterAbsent
		}
		return pythonInterpreterUnusable
	}
	info, err := os.Stat(pythonInterpreterPath)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return pythonInterpreterUnusable
	}
	return pythonInterpreterPresent
}

func runPythonInterpreterCheck() error {
	if currentPythonInterpreter() == pythonInterpreterPresent {
		ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
		defer cancel()
		_, stderr, err := execPythonProbe(ctx, []string{"-c", "pass"}, nil)
		if err == nil {
			return nil
		}
		return fmt.Errorf("%s is present but does not run: %v %s", pythonInterpreterPath, err, strings.TrimSpace(string(stderr)))
	}
	return fmt.Errorf("%s is present but is not a usable executable", pythonInterpreterPath)
}

type pythonProbeExpectKind int

const (
	pythonExpectUnset pythonProbeExpectKind = iota
	pythonExpectExitZero
	pythonExpectDocument
	pythonExpectRejects
	pythonExpectMomentum
)

type pythonProbeExpect struct {
	Kind pythonProbeExpectKind
	Name string
}

type pythonProbe struct {
	Argv   []string
	Stdin  []byte
	Expect pythonProbeExpect
}

func pythonExitProbe(argv ...string) pythonProbe {
	return pythonProbe{Argv: argv, Expect: pythonProbeExpect{Kind: pythonExpectExitZero}}
}

func pythonDocumentProbe(contract string, argv ...string) pythonProbe {
	return pythonProbe{Argv: argv, Expect: pythonProbeExpect{pythonExpectDocument, contract}}
}

func pythonRejectProbe(field string, argv ...string) pythonProbe {
	return pythonProbe{Argv: argv, Expect: pythonProbeExpect{pythonExpectRejects, field}}
}

var pythonMomentumProbe = pythonProbe{Stdin: []byte(`{"version":1,"jobs":[],"frames":{},"outcome_jobs":[]}`), Expect: pythonProbeExpect{pythonExpectMomentum, diMomentumCalcVersion}}

func regimeOverrideProbes() []pythonProbe {
	var out []pythonProbe
	for _, base := range [][]string{probeArgv, probeCompositeArgv} {
		out = append(out, pythonExitProbe(regimeOverrideProbeArgv(base, `{"revision":1,"label":"ranging","windows":["default"]}`)...),
			pythonRejectProbe("regime_override", regimeOverrideProbeArgv(base, `{"revision":0,"label":"ranging","windows":["default"]}`)...))
	}
	return out
}

func regimeSideProbes() []pythonProbe {
	var out []pythonProbe
	for _, base := range [][]string{probeArgv, probeCompositeArgv} {
		for _, side := range []string{regimeSideLong, regimeSideShort, regimeSideNone} {
			out = append(out, pythonExitProbe(regimeSideProbeArgv(base, side)...))
		}
		out = append(out, pythonRejectProbe("open_side", regimeSideProbeArgv(base, "sideways")...))
	}
	return out
}

func probeOneCheckScript(script string, argv []string) error {
	return runPythonProbe(context.Background(), script, pythonExitProbe(argv...))
}

func execPythonProbe(parent context.Context, argv []string, stdin []byte) ([]byte, []byte, error) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	cmd := exec.CommandContext(ctx, pythonInterpreterPath, argv...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = pythonPipeWaitDelay
	cmd.Env = egressChildEnvironment(map[string]string{tradeFeedbackAPIKeyEnv: ""})
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	stdout := &pythonBoundedBuffer{stream: "stdout", limit: pythonProbeOutputLimit, cancel: cancel}
	stderr := &pythonBoundedBuffer{stream: "stderr", limit: pythonProbeOutputLimit, cancel: cancel}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	err := cmd.Run()
	for _, b := range []*pythonBoundedBuffer{stdout, stderr} {
		if b.overflow {
			err = &pythonOutputOverflowError{Stream: b.stream, Limit: b.limit}
		}
	}
	return stdout.buf.Bytes(), stderr.buf.Bytes(), err
}

const pythonFailureNoticeSize = 1500

func clipPythonFailure(text string) string {
	if len(text) <= pythonFailureNoticeSize {
		return text
	}
	return strings.ToValidUTF8(text[:pythonFailureNoticeSize], "") + "\n... (the service log has the full text)"
}

func runPythonProbe(parent context.Context, script string, p pythonProbe) error {
	ctx, cancel := context.WithTimeout(parent, probeTimeout)
	defer cancel()
	stdout, stderr, err := execPythonProbe(ctx, egressPythonArgv(script, p.Argv), p.Stdin)
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("%s: probe timed out after %s", script, probeTimeout)
	}
	if p.Expect.Kind == pythonExpectRejects {
		return pythonProbeRejection(script, p.Expect.Name, string(stdout), string(stderr), err)
	}
	if err != nil {
		return formatProbeFailure(script, err, string(stderr), string(stdout))
	}
	switch p.Expect.Kind {
	case pythonExpectExitZero:
		return nil
	case pythonExpectDocument:
		return checkPythonProbeDocument(script, p.Expect.Name, stdout)
	case pythonExpectMomentum:
		var doc struct {
			Version     int    `json:"version"`
			CalcVersion string `json:"calc_version"`
		}
		if err := json.Unmarshal(stdout, &doc); err != nil {
			return fmt.Errorf("%s answered no readable document (binary/Python version mismatch; sync Python with scripts/update.sh): %v", script, err)
		}
		if doc.Version != 1 || doc.CalcVersion != p.Expect.Name {
			return fmt.Errorf("%s answered version %d/%q, want 1/%q (binary/Python version mismatch; sync Python with scripts/update.sh)", script, doc.Version, doc.CalcVersion, p.Expect.Name)
		}
		return nil
	}
	return fmt.Errorf("%s: the check has no expected result", script)
}

func pythonProbeRejection(script, field, stdout, stderr string, err error) error {
	if err == nil {
		return fmt.Errorf("%s accepted an invalid %s request under --probe-only (binary/Python version mismatch: the check script does not validate %s; sync Python with scripts/update.sh)", script, field, field)
	}
	if !strings.Contains(stderr, field) {
		return formatProbeFailure(script, err, stderr, stdout)
	}
	return nil
}

func checkPythonProbeDocument(script, contract string, stdout []byte) error {
	dec := json.NewDecoder(bytes.NewReader(stdout))
	var doc struct {
		Contract string `json:"contract"`
		Probe    bool   `json:"probe"`
	}
	if err := dec.Decode(&doc); err != nil {
		return fmt.Errorf("%s --probe-only wrote no %s document (binary/Python version mismatch; sync Python with scripts/update.sh): %v; stdout: %s", script, contract, err, strings.TrimSpace(string(stdout)))
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); err != io.EOF {
		return fmt.Errorf("%s --probe-only wrote more than one JSON document (binary/Python version mismatch)", script)
	}
	if doc.Contract != contract || !doc.Probe {
		return fmt.Errorf("%s --probe-only reports contract %q, want %q (binary/Python version mismatch; sync Python with scripts/update.sh)", script, doc.Contract, contract)
	}
	return nil
}

func formatProbeFailure(script string, runErr error, stderr, stdout string) error {
	detail := firstNonEmpty(strings.TrimSpace(stderr), strings.TrimSpace(stdout), runErr.Error())
	if strings.Contains(detail, "can't open file") {
		return fmt.Errorf("%s missing from deploy tree (sync Python with binary, e.g. scripts/update.sh): %s", script, detail)
	}
	return fmt.Errorf("%s rejected --probe-only argv (binary/Python version mismatch?): %s", script, detail)
}

type pythonProbeJob struct {
	Contract pythonContract
	Probe    pythonProbe
	Err      error
}

func pythonInterpreterProblem(contracts []pythonContract) error {
	problem := ""
	switch currentPythonInterpreter() {
	case pythonInterpreterPresent:
		return nil
	case pythonInterpreterAbsent:
		problem = "is not installed, but these Python checks need it"
	default:
		problem = "is present but is not a usable executable; these Python checks need it"
	}
	names := make([]string, len(contracts))
	for i, c := range contracts {
		names[i] = fmt.Sprintf("%s (%s)", c.Key, c.reasonText())
	}
	return fmt.Errorf("%s %s:\n%s", pythonInterpreterPath, problem, strings.Join(names, "\n"))
}

func runPythonContractProbes(ctx context.Context, contracts []pythonContract, stopAtFailure bool) []*pythonProbeJob {
	var jobs []*pythonProbeJob
	started := time.Now()
	for _, c := range contracts {
		if c.Unverified {
			fmt.Printf("[python-contracts] unverified: %s (%s): the script has a custom name, so no probe flag is sent to it for this operation\n", c.Key, c.reasonText())
		}
		for _, p := range c.Probes {
			jobs = append(jobs, &pythonProbeJob{Contract: c, Probe: p})
		}
	}
	var next atomic.Int64
	var failed atomic.Bool
	var wg sync.WaitGroup
	for range min(pythonProbeWorkers, len(jobs)) {
		wg.Go(func() {
			for ctx.Err() == nil && !(stopAtFailure && failed.Load()) {
				i := int(next.Add(1)) - 1
				if i >= len(jobs) {
					return
				}
				job := jobs[i]
				if job.Err = runPythonProbe(ctx, job.Contract.Key.Script, job.Probe); job.Err != nil {
					failed.Store(true)
				}
			}
		})
	}
	wg.Wait()
	if !failed.Load() && ctx.Err() == nil {
		fmt.Printf("[python-contracts] checked %d contracts with %d probes in %s\n", len(contracts), len(jobs), time.Since(started).Round(time.Millisecond))
	}
	return slices.DeleteFunc(jobs, func(job *pythonProbeJob) bool { return job.Err == nil })
}

func checkPythonContracts(contracts []pythonContract) error {
	if len(contracts) == 0 {
		return nil
	}
	if err := pythonInterpreterProblem(contracts); err != nil {
		return err
	}
	var failures []string
	for _, job := range runPythonContractProbes(context.Background(), contracts, true) {
		if text := job.failure(); !slices.Contains(failures, text) {
			failures = append(failures, text)
		}
	}
	if len(failures) > 0 {
		return errors.New(strings.Join(failures, "\n"))
	}
	return nil
}

func (job *pythonProbeJob) failure() string {
	return fmt.Sprintf("%s: %v (used because: %s)", job.Contract.Key, job.Err, job.Contract.reasonText())
}

func cleanPythonFailure(text string) string {
	return processEgress.redact(tradeFeedbackRedact(maskHLKeyLike(redactModelCallText(text)), ""))
}

func warnPythonContracts(ctx context.Context, contracts []pythonContract, notify func(string)) {
	if len(contracts) == 0 {
		return
	}
	var failures []string
	if err := pythonInterpreterProblem(contracts); err != nil {
		failures = append(failures, cleanPythonFailure(err.Error()))
	} else {
		reported := map[pythonContractKey]bool{}
		for _, job := range runPythonContractProbes(ctx, contracts, false) {
			if !reported[job.Contract.Key] {
				reported[job.Contract.Key] = true
				failures = append(failures, cleanPythonFailure(job.failure()))
			}
		}
	}
	if len(failures) == 0 || ctx.Err() != nil {
		return
	}
	for _, text := range failures {
		fmt.Printf("[python-contracts] WARN: an optional tool failed its check; trading continues: %s\n", strings.Join(strings.Fields(text), " "))
	}
	if notify != nil {
		notify(fmt.Sprintf("**Optional Python tool check failed** — trading continues, but these tools may not work until the deploy is fixed (`bash scripts/update.sh --restart`):\n```\n%s\n```", clipPythonFailure(strings.Join(failures, "\n"))))
	}
}
