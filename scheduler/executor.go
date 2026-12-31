package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type pythonScriptTimeoutError struct {
	d time.Duration
}

func (e *pythonScriptTimeoutError) Error() string {
	return fmt.Sprintf("script timed out after %s", e.d)
}

var pythonSemaphore = make(chan struct{}, 4)

const scriptTimeout = 30 * time.Second

const pythonPipeWaitDelay = 5 * time.Second

type SpotResult struct {
	StrategyDecisionFields
	Strategy   string                 `json:"strategy"`
	Symbol     string                 `json:"symbol"`
	Timeframe  string                 `json:"timeframe"`
	Signal     int                    `json:"signal"`
	Price      float64                `json:"price"`
	Indicators map[string]interface{} `json:"indicators"`
	Timestamp  string                 `json:"timestamp"`
	Error      string                 `json:"error,omitempty"`

	IndicatorLabels map[string]string `json:"indicator_labels,omitempty"`
	raw             engineRawOutput
}

type HyperliquidResult struct {
	StrategyDecisionFields
	Strategy                        string                 `json:"strategy"`
	Symbol                          string                 `json:"symbol"`
	Timeframe                       string                 `json:"timeframe"`
	Signal                          int                    `json:"signal"`
	Price                           float64                `json:"price"`
	Indicators                      map[string]interface{} `json:"indicators"`
	IndicatorLabels                 map[string]string      `json:"indicator_labels,omitempty"`
	Mode                            string                 `json:"mode"`
	Platform                        string                 `json:"platform"`
	Timestamp                       string                 `json:"timestamp"`
	Error                           string                 `json:"error,omitempty"`
	Degraded                        string                 `json:"degraded,omitempty"`
	Divergence                      DivergenceResult       `json:"-"`
	ForceFullClose                  bool                   `json:"-"`
	SharedCloseStrandedUSD          float64                `json:"-"`
	SharedCloseEscalateFailedUSD    float64                `json:"-"`
	SharedCloseEscalateFailureError string                 `json:"-"`
	LiveOrderSubmitted              bool                   `json:"-"`
	LiveOrderCancelRequested        bool                   `json:"-"`
	SizedCloseBookFraction          float64                `json:"-"`
	SizedCloseCanceledOIDs          []int64                `json:"-"`
	SizedCloseBookedQty             float64                `json:"-"`
	SizedClosePreSend               hlCloseView            `json:"-"`
	PaperPartialCloseHold           string                 `json:"-"`
	EntrySubmitGate                 hlEntrySubmitGate      `json:"-"`
	SendRecord                      *hlSendRecord          `json:"-"`
	addRequest                      hlSendRequest
	RegimeSide                      regimeSideResolution `json:"-"`
	StrategyEngine                  string               `json:"-"`
	raw                             engineRawOutput
}

type hlEntryOrderTags struct {
	Cloid              string
	StopCloid          string
	ExpiresAfterMs     int64
	StopExpiresAfterMs int64
}

type hlEntrySubmitGate func(side string, size, stopLossPct float64) (hlEntryOrderTags, error)

type HyperliquidFill struct {
	AvgPx             float64 `json:"avg_px"`
	TotalSz           float64 `json:"total_sz"`
	OID               int64   `json:"oid,omitempty"`
	Fee               float64 `json:"fee,omitempty"`
	StopLossOID       int64   `json:"stop_loss_oid,omitempty"`
	StopLossTriggerPx float64 `json:"stop_loss_trigger_px,omitempty"`
}

type HyperliquidExecution struct {
	Action string           `json:"action"`
	Symbol string           `json:"symbol"`
	Size   float64          `json:"size"`
	Fill   *HyperliquidFill `json:"fill,omitempty"`
}

type HyperliquidExecuteResult struct {
	Execution                   *HyperliquidExecution `json:"execution"`
	Platform                    string                `json:"platform"`
	Timestamp                   string                `json:"timestamp"`
	Error                       string                `json:"error,omitempty"`
	CancelStopLossError         string                `json:"cancel_stop_loss_error,omitempty"`
	CancelStopLossSucceeded     bool                  `json:"cancel_stop_loss_succeeded,omitempty"`
	CancelStopLossSucceededOIDs []int64               `json:"cancel_stop_loss_succeeded_oids,omitempty"`
	CancelStopLossFailedOIDs    []int64               `json:"cancel_stop_loss_failed_oids,omitempty"`
	StopLossError               string                `json:"stop_loss_error,omitempty"`
	StopLossFilledImmediately   bool                  `json:"stop_loss_filled_immediately,omitempty"`
	OrderOutcome                string                `json:"order_outcome,omitempty"`
	ClientOrderID               string                `json:"client_order_id,omitempty"`
	StopClientOrderID           string                `json:"stop_client_order_id,omitempty"`
	Recorded                    bool                  `json:"-"`
}

type HyperliquidStopLossUpdateResult struct {
	Platform                  string  `json:"platform"`
	Timestamp                 string  `json:"timestamp"`
	Error                     string  `json:"error,omitempty"`
	StopLossOID               int64   `json:"stop_loss_oid,omitempty"`
	StopLossTriggerPx         float64 `json:"stop_loss_trigger_px,omitempty"`
	CancelStopLossError       string  `json:"cancel_stop_loss_error,omitempty"`
	CancelStopLossSucceeded   bool    `json:"cancel_stop_loss_succeeded,omitempty"`
	StopLossError             string  `json:"stop_loss_error,omitempty"`
	StopLossFilledImmediately bool    `json:"stop_loss_filled_immediately,omitempty"`
	StopLossFilledExternally  bool    `json:"stop_loss_filled_externally,omitempty"`
	StopLossOutcomeUnknown    bool    `json:"stop_loss_outcome_unknown,omitempty"`
	StopLossOldStillOpen      bool    `json:"stop_loss_old_still_open,omitempty"`
	PrePlaceOpenOIDs          []int64 `json:"pre_place_open_oids,omitempty"`
	OpenOrderCheckError       string  `json:"open_order_check_error,omitempty"`
	SentCancelOID             int64   `json:"-"`
	MatchedSize               float64 `json:"-"`
	CancelOnly                bool    `json:"cancel_only,omitempty"`
	StopLossNotOpen           bool    `json:"stop_loss_not_open,omitempty"`
	StopLossSize              float64 `json:"stop_loss_size,omitempty"`
}

func hlPlacedStopQty(sent, reported float64) float64 {
	if reported > 0 && reported < sent {
		return reported
	}
	return sent
}

type HyperliquidProtectionSyncResult struct {
	Platform                  string    `json:"platform"`
	Timestamp                 string    `json:"timestamp"`
	Error                     string    `json:"error,omitempty"`
	StopLossOID               int64     `json:"stop_loss_oid,omitempty"`
	StopLossTriggerPx         float64   `json:"stop_loss_trigger_px,omitempty"`
	TPOIDs                    []int64   `json:"tp_oids,omitempty"`
	TPPxs                     []float64 `json:"tp_pxs,omitempty"`
	TPErrors                  []string  `json:"tp_errors,omitempty"`
	TPFilledExternally        []bool    `json:"tp_filled_externally,omitempty"`
	TPFilledImmediately       []bool    `json:"tp_filled_immediately,omitempty"`
	TPSizeSkipped             []bool    `json:"tp_size_skipped,omitempty"`
	TPOutcomeUnknown          []bool    `json:"tp_outcome_unknown,omitempty"`
	TP1OID                    int64     `json:"tp1_oid,omitempty"`
	TP2OID                    int64     `json:"tp2_oid,omitempty"`
	TP1Px                     float64   `json:"tp1_px,omitempty"`
	TP2Px                     float64   `json:"tp2_px,omitempty"`
	StopLossError             string    `json:"stop_loss_error,omitempty"`
	TP1Error                  string    `json:"tp1_error,omitempty"`
	TP2Error                  string    `json:"tp2_error,omitempty"`
	OpenOrderCheckError       string    `json:"open_order_check_error,omitempty"`
	StopLossFilledExternally  bool      `json:"stop_loss_filled_externally,omitempty"`
	StopLossFilledImmediately bool      `json:"stop_loss_filled_immediately,omitempty"`
	TP1FilledExternally       bool      `json:"tp1_filled_externally,omitempty"`
	TP2FilledExternally       bool      `json:"tp2_filled_externally,omitempty"`
	TPCancelFailedOIDs        []int64   `json:"tp_cancel_failed_oids,omitempty"`
	TPCancelFilledOIDs        []int64   `json:"tp_cancel_filled_oids,omitempty"`
	TPCancelNotOpenOIDs       []int64   `json:"tp_cancel_not_open_oids,omitempty"`
	CancelStopLossSucceeded   bool      `json:"cancel_stop_loss_succeeded,omitempty"`
	CancelStopLossError       string    `json:"cancel_stop_loss_error,omitempty"`
	StopLossOutcomeUnknown    bool      `json:"stop_loss_outcome_unknown,omitempty"`
	StopLossSize              float64   `json:"stop_loss_size,omitempty"`
}

func runPython(parentCtx context.Context, script string, args []string, stdinData []byte) ([]byte, []byte, error) {
	return runPythonWithTimeout(parentCtx, script, args, stdinData, scriptTimeout)
}

func runPythonWithTimeout(parentCtx context.Context, script string, args []string, stdinData []byte, timeout time.Duration) ([]byte, []byte, error) {
	pythonSemaphore <- struct{}{}
	defer func() { <-pythonSemaphore }()
	return spawnPythonProcess(parentCtx, script, args, stdinData, timeout)
}

func spawnPythonProcess(parentCtx context.Context, script string, args []string, stdinData []byte, timeout time.Duration) ([]byte, []byte, error) {
	return spawnPythonProcessWithEnv(parentCtx, script, args, stdinData, timeout, nil)
}

func spawnPythonProcessWithEnv(parentCtx context.Context, script string, args []string, stdinData []byte, timeout time.Duration, envOverrides map[string]string) ([]byte, []byte, error) {
	return spawnPythonProcessWithEnvLimited(parentCtx, script, args, stdinData, timeout, envOverrides, pythonOutputLimits{})
}

type pythonOutputLimits struct {
	Stdout int
	Stderr int
}

type pythonOutputOverflowError struct {
	Stream string
	Limit  int
}

func (e *pythonOutputOverflowError) Error() string {
	return fmt.Sprintf("script %s exceeded the %d byte output limit; the process group was cancelled", e.Stream, e.Limit)
}

type pythonBoundedBuffer struct {
	stream   string
	limit    int
	buf      bytes.Buffer
	overflow bool
	cancel   context.CancelFunc
}

func (b *pythonBoundedBuffer) Write(p []byte) (int, error) {
	if b.limit <= 0 {
		return b.buf.Write(p)
	}
	if b.overflow {
		return len(p), nil
	}
	if room := b.limit - b.buf.Len(); len(p) > room {
		if room > 0 {
			b.buf.Write(p[:room])
		}
		b.overflow = true
		b.cancel()
		return len(p), nil
	}
	return b.buf.Write(p)
}

func spawnPythonProcessWithEnvLimited(parentCtx context.Context, script string, args []string, stdinData []byte, timeout time.Duration, envOverrides map[string]string, limits pythonOutputLimits) ([]byte, []byte, error) {
	stdout, stderr, err := spawnPythonProcessRawLimited(parentCtx, ".venv/bin/python3", egressPythonArgv(script, args), stdinData, timeout, egressChildEnvironment(envOverrides), limits)
	return stdout, processEgress.recordChildOutcome(stderr), err
}

type pythonAllowlistEnv struct {
	WorkDir      string
	SchedulerBin string
}

func (e pythonAllowlistEnv) mapValues() map[string]string {
	work := filepath.Clean(e.WorkDir)
	tmp := filepath.Join(work, "tmp")
	m := map[string]string{
		"GO_TRADER_OHLCV_CACHE_DB": filepath.Join(work, "cache", "ohlcv_cache.sqlite3"),
		"TMPDIR":                   tmp,
		"TMP":                      tmp,
		"TEMP":                     tmp,
		"PYTHONPYCACHEPREFIX":      filepath.Join(work, "pycache"),
		"HOME":                     filepath.Join(work, "home"),
		"PATH":                     "/usr/bin:/bin",
		"LANG":                     "C.UTF-8",
		"PYTHONUTF8":               "1",
		"PYTHONNOUSERSITE":         "1",
		"PYTHONHASHSEED":           "0",
		"OMP_NUM_THREADS":          "1",
		"OPENBLAS_NUM_THREADS":     "1",
	}
	if e.SchedulerBin != "" {
		m[tuningValidatorEnv] = e.SchedulerBin
	}
	for k, v := range processEgress.childPolicyEnv() {
		m[k] = v
	}
	return m
}

func (e pythonAllowlistEnv) list() []string {
	m := e.mapValues()
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+m[k])
	}
	return out
}

func spawnPythonProcessAllowlisted(parentCtx context.Context, script string, args []string, stdinData []byte, timeout time.Duration, env pythonAllowlistEnv, limits pythonOutputLimits) ([]byte, []byte, error) {
	stdout, stderr, err := spawnPythonProcessRawLimited(parentCtx, ".venv/bin/python3", egressPythonArgv(script, args), stdinData, timeout, env.list(), limits)
	return stdout, processEgress.recordChildOutcome(stderr), err
}

func spawnPythonProcessRaw(parentCtx context.Context, python string, cmdArgs []string, stdinData []byte, timeout time.Duration, env []string) ([]byte, []byte, error) {
	return spawnPythonProcessRawLimited(parentCtx, python, cmdArgs, stdinData, timeout, env, pythonOutputLimits{})
}

func spawnPythonProcessRawLimited(parentCtx context.Context, python string, cmdArgs []string, stdinData []byte, timeout time.Duration, env []string, limits pythonOutputLimits) ([]byte, []byte, error) {
	var ctx context.Context
	var cancel context.CancelFunc
	if timeout > 0 {
		ctx, cancel = context.WithTimeout(parentCtx, timeout)
	} else {
		ctx, cancel = context.WithCancel(parentCtx)
	}
	defer cancel()

	cmd := exec.CommandContext(ctx, python, cmdArgs...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
			if errors.Is(err, syscall.ESRCH) {
				return os.ErrProcessDone
			}
			return err
		}
		return nil
	}
	cmd.WaitDelay = pythonPipeWaitDelay
	if env != nil {
		cmd.Env = env
	}
	if stdinData != nil {
		cmd.Stdin = bytes.NewReader(stdinData)
	}

	stdout := &pythonBoundedBuffer{stream: "stdout", limit: limits.Stdout, cancel: cancel}
	stderr := &pythonBoundedBuffer{stream: "stderr", limit: limits.Stderr, cancel: cancel}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	if err := cmd.Start(); err != nil {
		return nil, nil, err
	}
	applyPythonChildPriority(ctx, cmd.Process.Pid)
	err := cmd.Wait()
	if ctx.Err() != nil {
		if cmd.Process != nil {
			syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
	}
	for _, b := range []*pythonBoundedBuffer{stdout, stderr} {
		if b.overflow {
			return stdout.buf.Bytes(), stderr.buf.Bytes(), &pythonOutputOverflowError{Stream: b.stream, Limit: b.limit}
		}
	}
	if ctx.Err() == context.DeadlineExceeded {
		return stdout.buf.Bytes(), stderr.buf.Bytes(), &pythonScriptTimeoutError{d: timeout}
	}
	return stdout.buf.Bytes(), stderr.buf.Bytes(), err
}

func processEnvironment(overrides map[string]string) []string {
	keys := make([]string, 0, len(overrides))
	for key := range overrides {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	prefixes := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		prefixes[key+"="] = struct{}{}
	}
	env := make([]string, 0, len(os.Environ())+len(keys))
	for _, item := range os.Environ() {
		replaced := false
		for prefix := range prefixes {
			if strings.HasPrefix(item, prefix) {
				replaced = true
				break
			}
		}
		if !replaced {
			env = append(env, item)
		}
	}
	for _, key := range keys {
		env = append(env, key+"="+overrides[key])
	}
	return env
}

func runPythonReadOnly(script string, args []string) ([]byte, []byte, error) {
	if err := venueReadOnlyLaunchRefusal(script, args); err != nil {
		return nil, nil, err
	}
	return runPython(shutdownReadOnlyCtx, script, args, nil)
}

func runPythonReadOnlyWithin(timeout time.Duration, script string, args []string, limits pythonOutputLimits) ([]byte, []byte, error) {
	if err := venueReadOnlyLaunchRefusal(script, args); err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithTimeout(shutdownReadOnlyCtx, timeout)
	defer cancel()
	select {
	case pythonSemaphore <- struct{}{}:
	case <-ctx.Done():
		return nil, nil, &pythonScriptTimeoutError{d: timeout}
	}
	defer func() { <-pythonSemaphore }()
	deadline, _ := ctx.Deadline()
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return nil, nil, &pythonScriptTimeoutError{d: timeout}
	}
	return spawnPythonProcessWithEnvLimited(ctx, script, args, nil, remaining, nil, limits)
}

func runPythonReadOnlyWithStdin(script string, args []string, stdinData []byte) ([]byte, []byte, error) {
	if err := venueReadOnlyLaunchRefusal(script, args); err != nil {
		return nil, nil, err
	}
	return runPython(shutdownReadOnlyCtx, script, args, stdinData)
}

func runPythonReadOnlyPriority(prio pythonChildPriority, script string, args []string, stdinData []byte) ([]byte, []byte, error) {
	if err := venueReadOnlyLaunchRefusal(script, args); err != nil {
		return nil, nil, err
	}
	return runPython(withPythonChildPriority(shutdownReadOnlyCtx, prio), script, args, stdinData)
}

func runPythonSideEffect(script string, args []string) ([]byte, []byte, error) {
	if err := venueSideEffectLaunchRefusal(script, args); err != nil {
		return nil, nil, err
	}
	sideEffectWG.Add(1)
	defer sideEffectWG.Done()
	return runPython(shutdownSideEffectCtx, script, args, nil)
}

func RunPythonScript(script string, args []string) ([]byte, []byte, error) {
	return runPythonReadOnly(script, args)
}

func RunSpotCheck(prio pythonChildPriority, script string, args []string) (*SpotResult, string, error) {
	stdout, stderr, err := runPythonReadOnlyPriority(prio, script, args, nil)
	stderrStr := string(stderr)
	if err != nil {
		var result SpotResult
		if jsonErr := json.Unmarshal(stdout, &result); jsonErr == nil && result.Error != "" {
			return &result, stderrStr, nil
		}
		return nil, stderrStr, fmt.Errorf("script error: %w (stderr: %s)", err, stderrStr)
	}

	var result SpotResult
	if err := json.Unmarshal(stdout, &result); err != nil {
		return nil, stderrStr, fmt.Errorf("parse output: %w (stdout: %s)", err, string(stdout))
	}
	return &result, stderrStr, nil
}

func RunPythonScriptWithStdin(script string, args []string, stdinData []byte) ([]byte, []byte, error) {
	return runPythonReadOnlyWithStdin(script, args, stdinData)
}

func RunOptionsCheckWithStdin(prio pythonChildPriority, script string, args []string, positionsJSON string) (*OptionsResult, string, error) {
	stdout, stderr, err := runPythonReadOnlyPriority(prio, script, args, []byte(positionsJSON))
	stderrStr := string(stderr)
	if err != nil {
		var result OptionsResult
		if jsonErr := json.Unmarshal(stdout, &result); jsonErr == nil && result.Error != "" {
			return &result, stderrStr, nil
		}
		return nil, stderrStr, fmt.Errorf("script error: %w (stderr: %s)", err, stderrStr)
	}

	var result OptionsResult
	if err := json.Unmarshal(stdout, &result); err != nil {
		return nil, stderrStr, fmt.Errorf("parse output: %w (stdout: %s)", err, string(stdout))
	}
	return &result, stderrStr, nil
}

func RunHyperliquidCheck(prio pythonChildPriority, script string, args []string) (*HyperliquidResult, string, error) {
	return runHyperliquidCheckStdout(runPythonReadOnlyPriority(prio, script, args, nil))
}

func RunHyperliquidCheckWithStdin(prio pythonChildPriority, script string, args []string, stdinData []byte) (*HyperliquidResult, string, error) {
	return runHyperliquidCheckStdout(runPythonReadOnlyPriority(prio, script, args, stdinData))
}

func runHyperliquidCheckStdout(stdout, stderr []byte, err error) (*HyperliquidResult, string, error) {
	stderrStr := string(stderr)
	if err != nil {
		var result HyperliquidResult
		if jsonErr := json.Unmarshal(stdout, &result); jsonErr == nil && result.Error != "" {
			return &result, stderrStr, nil
		}
		return nil, stderrStr, fmt.Errorf("script error: %w (stderr: %s)", err, stderrStr)
	}

	var result HyperliquidResult
	if err := json.Unmarshal(stdout, &result); err != nil {
		return nil, stderrStr, fmt.Errorf("parse output: %w (stdout: %s)", err, string(stdout))
	}
	result.raw = engineRawOutput{Stdout: stdout}
	return &result, stderrStr, nil
}

type hlExecuteSnapshot struct {
	AccountLeverage   int
	AccountMarginMode string
	Entry             hlEntryOrderTags
}

type hlCloseMode int

const (
	hlCloseModeNone hlCloseMode = iota
	hlCloseModeWhole
	hlCloseModeReduceOnly
	hlCloseModeCross
)

func (m hlCloseMode) String() string {
	switch m {
	case hlCloseModeWhole:
		return "whole"
	case hlCloseModeReduceOnly:
		return "reduce_only"
	case hlCloseModeCross:
		return "cross"
	default:
		return "none"
	}
}

func buildHyperliquidExecuteArgs(symbol, side string, size, stopLossPct float64, cancelStopLossOID int64, prevPosQty float64, marginMode string, leverage float64, closeMode hlCloseMode, snapshot hlExecuteSnapshot, extraCancelOIDs ...int64) []string {
	args := []string{
		"--execute",
		fmt.Sprintf("--symbol=%s", symbol),
		fmt.Sprintf("--side=%s", side),
		"--mode=live",
	}
	switch closeMode {
	case hlCloseModeWhole:
		args = append(args, "--close-full-position")
	case hlCloseModeReduceOnly, hlCloseModeCross:
		args = append(args, fmt.Sprintf("--size=%g", size), "--close-mode="+closeMode.String())
	default:
		args = append(args, fmt.Sprintf("--size=%g", size))
	}
	if stopLossPct > 0 {
		args = append(args, fmt.Sprintf("--stop-loss-pct=%g", stopLossPct))
	}
	if cancelStopLossOID > 0 {
		args = append(args, fmt.Sprintf("--cancel-stop-loss-oid=%d", cancelStopLossOID))
	}
	for _, oid := range extraCancelOIDs {
		if oid > 0 && oid != cancelStopLossOID {
			args = append(args, fmt.Sprintf("--cancel-stop-loss-oid=%d", oid))
		}
	}
	if prevPosQty > 0 {
		args = append(args, fmt.Sprintf("--prev-pos-qty=%g", prevPosQty))
	}
	if snapshot.Entry.Cloid != "" {
		args = append(args, "--cloid="+snapshot.Entry.Cloid)
		if snapshot.Entry.ExpiresAfterMs > 0 {
			args = append(args, fmt.Sprintf("--expires-after-ms=%d", snapshot.Entry.ExpiresAfterMs))
		}
		if snapshot.Entry.StopCloid != "" {
			args = append(args, "--stop-cloid="+snapshot.Entry.StopCloid)
		}
		if snapshot.Entry.StopExpiresAfterMs > 0 {
			args = append(args, fmt.Sprintf("--stop-expires-after-ms=%d", snapshot.Entry.StopExpiresAfterMs))
		}
	}
	if marginMode != "" {
		args = append(args, fmt.Sprintf("--margin-mode=%s", marginMode))
		if leverage > 0 {
			args = append(args, fmt.Sprintf("--leverage=%g", leverage))
		}
		if snapshot.AccountLeverage > 0 && (snapshot.AccountMarginMode == "isolated" || snapshot.AccountMarginMode == "cross") {
			args = append(args, fmt.Sprintf("--account-leverage=%d", snapshot.AccountLeverage))
			args = append(args, fmt.Sprintf("--account-margin-mode=%s", snapshot.AccountMarginMode))
		}
	}
	return args
}

func RunHyperliquidExecute(auth hlWriteAuth, script, symbol, side string, size, stopLossPct float64, cancelStopLossOID int64, prevPosQty float64, marginMode string, leverage float64, closeMode hlCloseMode, snapshot hlExecuteSnapshot, extraCancelOIDs ...int64) (*HyperliquidExecuteResult, string, error) {
	if err := auth.check(hlWriteExecute, symbol, 0); err != nil {
		return nil, "", err
	}
	args := buildHyperliquidExecuteArgs(symbol, side, size, stopLossPct, cancelStopLossOID, prevPosQty, marginMode, leverage, closeMode, snapshot, extraCancelOIDs...)
	if err := venueSideEffectLaunchRefusal(script, args); err != nil {
		return nil, "", err
	}
	if closeMode == hlCloseModeNone {
		if hold := auth.record.entryHold(symbol); hold != "" {
			return &HyperliquidExecuteResult{Platform: "hyperliquid", Timestamp: hlOrderTimestamp(), Error: hold, OrderOutcome: hlOrderOutcomeNotSent}, "", nil
		}
	} else if closeMode != hlCloseModeWhole {
		if ev, hold := auth.record.resumeClose(script, symbol, side, auth.record.bookQty()); hold != "" {
			return &HyperliquidExecuteResult{Platform: "hyperliquid", Timestamp: hlOrderTimestamp(), Error: hold, OrderOutcome: hlOrderOutcomeNotSent}, "", nil
		} else if ev != nil {
			return &HyperliquidExecuteResult{Platform: "hyperliquid", Timestamp: hlOrderTimestamp(), OrderOutcome: "filled", Recorded: true, Execution: &HyperliquidExecution{Action: side, Symbol: symbol, Size: size,
				Fill: &HyperliquidFill{AvgPx: ev.AvgPx, TotalSz: ev.FilledQty, OID: ev.orderID(), Fee: ev.Fee}}}, "", nil
		}
	}
	if auth, use := routeHLOrder(auth, script); use {
		res, warnings := goHLExecute(auth, hlExecuteCall{Symbol: symbol, Side: side, Size: size, StopLossPct: stopLossPct,
			CancelOIDs: uniquePositiveOIDs(append([]int64{cancelStopLossOID}, extraCancelOIDs...)...), PrevPosQty: prevPosQty,
			MarginMode: marginMode, Leverage: leverage, CloseMode: closeMode, Snapshot: snapshot})
		return res, warnings, nil
	}
	stdout, stderr, err := runPythonSideEffect(script, args)
	if isVenueWriteRefused(err) {
		return nil, "", err
	}
	observeHLAgentScriptOutput(stdout, stderr)
	hlNoteCoinSubmission(symbol)
	return parseHyperliquidExecuteOutput(stdout, string(stderr), err)
}

var runHyperliquidExecuteFn = RunHyperliquidExecute

func RunHyperliquidUpdateStopLoss(auth hlWriteAuth, script, symbol, side string, size, triggerPx float64, cancelStopLossOID int64) (*HyperliquidStopLossUpdateResult, string, error) {
	if err := auth.check(hlWriteStop, symbol, 0); err != nil {
		return nil, "", err
	}
	args := []string{
		"--update-stop-loss",
		fmt.Sprintf("--symbol=%s", symbol),
		fmt.Sprintf("--side=%s", side),
		fmt.Sprintf("--size=%g", size),
		fmt.Sprintf("--trigger-px=%g", triggerPx),
		"--mode=live",
	}
	if cancelStopLossOID > 0 {
		args = append(args, fmt.Sprintf("--cancel-stop-loss-oid=%d", cancelStopLossOID))
	}
	if err := venueSideEffectLaunchRefusal(script, args); err != nil {
		return nil, "", err
	}
	if auth, use := routeHLOrder(auth, script); use {
		res, warnings := goHLUpdateStop(auth, symbol, side, size, triggerPx, cancelStopLossOID)
		if hlStopUpdateMovesChain(res) {
			hlNoteCoinSubmission(symbol)
		}
		return res, warnings, nil
	}
	stdout, stderr, err := runPythonSideEffect(script, args)
	if isVenueWriteRefused(err) {
		return nil, "", err
	}
	observeHLAgentScriptOutput(stdout, stderr)
	res, stderrStr, parseErr := parseHyperliquidUpdateStopLossOutput(stdout, string(stderr), err)
	if hlStopUpdateMovesChain(res) {
		hlNoteCoinSubmission(symbol)
	}
	return res, stderrStr, parseErr
}

var runHyperliquidListOpenOrderOIDsFunc = RunHyperliquidListOpenOrderOIDs

type hlListedOpenOrder struct {
	OID        int64   `json:"oid"`
	Coin       string  `json:"coin"`
	Side       string  `json:"side"`
	Sz         float64 `json:"sz"`
	ReduceOnly bool    `json:"reduce_only"`
	IsTrigger  bool    `json:"is_trigger"`
	OrderType  string  `json:"order_type"`
	TriggerPx  float64 `json:"trigger_px"`
}

type hlAllOpenOrders struct {
	Orders   []hlListedOpenOrder
	Decimals map[string]int
	ReadErr  string
}

func RunHyperliquidListOpenOrderOIDs(script, symbol string) (orders []hlListedOpenOrder, readErr string, err error) {
	args := []string{"--list-open-order-oids", fmt.Sprintf("--symbol=%s", symbol)}
	if err := venueSideEffectLaunchRefusal(script, args); err != nil {
		return nil, "", err
	}
	if sel, use := selectHLRead(script, true); use {
		listed := goHyperliquidListOpenOrders(sel, symbol)
		return listed.Orders, listed.ReadErr, nil
	}
	stdout, _, err := runPythonSideEffect(script, args)
	if err != nil && len(stdout) == 0 {
		return nil, "", err
	}
	var payload struct {
		OpenOrders          []hlListedOpenOrder `json:"open_orders"`
		OpenOrderCheckError string              `json:"open_order_check_error"`
		SzDecimals          *int                `json:"sz_decimals"`
		SzDecimalsByCoin    map[string]int      `json:"sz_decimals_by_coin"`
	}
	if uerr := json.Unmarshal(stdout, &payload); uerr != nil {
		return nil, "", uerr
	}
	if payload.OpenOrderCheckError != "" {
		return nil, payload.OpenOrderCheckError, nil
	}
	return payload.OpenOrders, "", nil
}

func parseHLAllOpenOrders(stdout []byte) (hlAllOpenOrders, error) {
	var payload struct {
		OpenOrders          []hlListedOpenOrder `json:"open_orders"`
		OpenOrderCheckError string              `json:"open_order_check_error"`
		SzDecimalsByCoin    map[string]int      `json:"sz_decimals_by_coin"`
	}
	if err := json.Unmarshal(stdout, &payload); err != nil {
		return hlAllOpenOrders{}, err
	}
	if payload.OpenOrderCheckError != "" {
		return hlAllOpenOrders{ReadErr: payload.OpenOrderCheckError}, nil
	}
	decimals := make(map[string]int, len(payload.SzDecimalsByCoin))
	for coin, d := range payload.SzDecimalsByCoin {
		if key := hlCoinKey(coin); key != "" {
			decimals[key] = d
		}
	}
	return hlAllOpenOrders{Orders: payload.OpenOrders, Decimals: decimals}, nil
}

func RunHyperliquidListAllOpenOrders(script string) (hlAllOpenOrders, error) {
	args := []string{"--list-open-order-oids"}
	if err := venueSideEffectLaunchRefusal(script, args); err != nil {
		return hlAllOpenOrders{}, err
	}
	if sel, use := selectHLRead(script, true); use {
		return goHyperliquidListOpenOrders(sel, ""), nil
	}
	stdout, _, err := runPythonSideEffect(script, args)
	if err != nil && len(stdout) == 0 {
		return hlAllOpenOrders{}, err
	}
	return parseHLAllOpenOrders(stdout)
}

var runHyperliquidListAllOpenOrdersFn = RunHyperliquidListAllOpenOrders

func buildHyperliquidSyncProtectionArgv(plan hlProtectionPlan, reconcileFillHintsJSON []byte) []string {
	tiers := plan.Tiers
	args := []string{
		"--sync-protection",
		fmt.Sprintf("--symbol=%s", plan.Symbol),
		fmt.Sprintf("--side=%s", plan.Side),
		fmt.Sprintf("--size=%g", plan.Size),
		fmt.Sprintf("--avg-cost=%g", plan.AvgCost),
		fmt.Sprintf("--entry-atr=%g", plan.EntryATR),
		fmt.Sprintf("--stop-loss-atr-mult=%g", plan.StopLossATRMult),
		"--mode=live",
	}
	if plan.StopLossATRMult > 0 && (plan.PreserveMovedStop || plan.StopLossTriggerPx != 0) {
		args = append(args, fmt.Sprintf("--stop-loss-trigger-px=%g", plan.StopLossTriggerPx))
	}
	if plan.StopLossATRMult > 0 && plan.PreserveMovedStop {
		args = append(args, "--preserve-moved-stop")
	}
	if len(tiers) > 0 {
		tierArgs := make([]map[string]float64, 0, len(tiers))
		for _, tier := range tiers {
			tierArgs = append(tierArgs, map[string]float64{
				"atr_multiple":   tier.Multiple,
				"close_fraction": tier.Fraction,
			})
		}
		if b, err := json.Marshal(tierArgs); err == nil {
			args = append(args, fmt.Sprintf("--tp-tiers-json=%s", string(b)))
		}
	}
	if plan.StopLossOID > 0 {
		args = append(args, fmt.Sprintf("--stop-loss-oid=%d", plan.StopLossOID))
	}
	if len(plan.TPOIDs) > 0 {
		if b, err := json.Marshal(plan.TPOIDs); err == nil {
			args = append(args, fmt.Sprintf("--tp-oids-json=%s", string(b)))
		}
	}
	if len(tiers) > 0 {
		armed := tpArmedTiersForTierCount(plan.TPArmedTiers, len(tiers))
		if b, err := json.Marshal(armed); err == nil {
			args = append(args, fmt.Sprintf("--tp-armed-tiers-json=%s", string(b)))
		} else {
			fmt.Fprintf(os.Stderr, "[WARN] json.Marshal(tp armed tiers) failed: %v — sync-protection omitting --tp-armed-tiers-json\n", err)
		}
	}
	if plan.ForceSLReplace {
		args = append(args, "--force-sl-replace")
	}
	if len(plan.ForceTPReplace) > 0 {
		if b, err := json.Marshal(plan.ForceTPReplace); err == nil {
			args = append(args, fmt.Sprintf("--force-tp-replace-json=%s", string(b)))
		}
	}
	if len(plan.CancelTPOIDs) > 0 {
		if b, err := json.Marshal(plan.CancelTPOIDs); err == nil {
			args = append(args, fmt.Sprintf("--cancel-tp-oids-json=%s", string(b)))
		}
	}
	if len(reconcileFillHintsJSON) > 0 {
		args = append(args, fmt.Sprintf("--reconcile-fill-hints-json=%s", string(reconcileFillHintsJSON)))
	}
	return args
}

func RunHyperliquidSyncProtection(auth hlWriteAuth, script string, plan hlProtectionPlan, reconcileFillHintsJSON []byte) (*HyperliquidProtectionSyncResult, string, error) {
	if err := auth.check(hlWriteProtection, plan.Symbol, 0); err != nil {
		return nil, "", err
	}
	args := buildHyperliquidSyncProtectionArgv(plan, reconcileFillHintsJSON)
	if err := venueSideEffectLaunchRefusal(script, args); err != nil {
		return nil, "", err
	}
	if auth, use := routeHLOrder(auth, script); use {
		res, warnings := goHLSyncProtection(auth, plan, reconcileFillHintsJSON)
		if hlProtectionSyncMovesChain(res) {
			hlNoteCoinSubmission(plan.Symbol)
		}
		return res, warnings, nil
	}
	stdout, stderr, err := runPythonSideEffect(script, args)
	if isVenueWriteRefused(err) {
		return nil, "", err
	}
	observeHLAgentScriptOutput(stdout, stderr)
	stderrStr := string(stderr)
	var result HyperliquidProtectionSyncResult
	if jsonErr := json.Unmarshal(stdout, &result); jsonErr != nil {
		if err != nil {
			return nil, stderrStr, fmt.Errorf("script error: %w (stderr: %s; stdout: %s)", err, stderrStr, string(stdout))
		}
		return nil, stderrStr, fmt.Errorf("parse output: %w (stdout: %s)", jsonErr, string(stdout))
	}
	if hlProtectionSyncMovesChain(&result) {
		hlNoteCoinSubmission(plan.Symbol)
	}
	if err != nil && result.Error == "" {
		return &result, stderrStr, fmt.Errorf("script error: %w (stderr: %s)", err, stderrStr)
	}
	return &result, stderrStr, nil
}

func parseHyperliquidUpdateStopLossOutput(stdout []byte, stderrStr string, runErr error) (*HyperliquidStopLossUpdateResult, string, error) {
	if runErr != nil {
		var result HyperliquidStopLossUpdateResult
		if jsonErr := json.Unmarshal(stdout, &result); jsonErr == nil && result.Error != "" {
			return &result, stderrStr, nil
		}
		return nil, stderrStr, fmt.Errorf("update stop-loss error: %w (stderr: %s)", runErr, stderrStr)
	}

	var result HyperliquidStopLossUpdateResult
	if err := json.Unmarshal(stdout, &result); err != nil {
		return nil, stderrStr, fmt.Errorf("parse output: %w (stdout: %s)", err, string(stdout))
	}
	return &result, stderrStr, nil
}

func parseHyperliquidExecuteOutput(stdout []byte, stderrStr string, runErr error) (*HyperliquidExecuteResult, string, error) {
	if runErr != nil {
		var result HyperliquidExecuteResult
		if jsonErr := json.Unmarshal(stdout, &result); jsonErr == nil {
			if result.Error != "" {
				return &result, stderrStr, nil
			}
			return &result, stderrStr, fmt.Errorf("execute error: %w (stderr: %s)", runErr, stderrStr)
		}
		return nil, stderrStr, fmt.Errorf("execute error: %w (stderr: %s)", runErr, stderrStr)
	}

	var result HyperliquidExecuteResult
	if err := json.Unmarshal(stdout, &result); err != nil {
		return nil, stderrStr, fmt.Errorf("parse execute output: %w (stdout: %s)", err, string(stdout))
	}
	return &result, stderrStr, nil
}

func confirmHyperliquidExecuteFill(res *HyperliquidExecuteResult, err error) (*HyperliquidExecuteResult, error) {
	if err != nil {
		return res, err
	}
	if res == nil {
		return res, fmt.Errorf("exchange returned no confirmed fill")
	}
	if res.Error != "" {
		return res, fmt.Errorf("%s", res.Error)
	}
	if res.Execution == nil || res.Execution.Fill == nil {
		return res, fmt.Errorf("exchange returned no confirmed fill")
	}
	fill := res.Execution.Fill
	if !(fill.AvgPx > 0) || !(fill.TotalSz > 0) || math.IsInf(fill.AvgPx, 0) || math.IsInf(fill.TotalSz, 0) {
		return res, fmt.Errorf("exchange returned no confirmed fill (sz=%.8f px=%.8f)", fill.TotalSz, fill.AvgPx)
	}
	return res, nil
}

type hlCloseFillOutcome struct {
	Filled float64
	Known  bool
}

func hlExecuteFillOutcome(res *HyperliquidExecuteResult, err error, bookQty float64) hlCloseFillOutcome {
	if res == nil {
		return hlCloseFillOutcome{}
	}
	switch res.OrderOutcome {
	case "rejected", "not_sent":
		return hlCloseFillOutcome{Known: true}
	case "filled":
		if _, confirmErr := confirmHyperliquidExecuteFill(res, err); confirmErr != nil {
			return hlCloseFillOutcome{}
		}
		booked, _, _ := manualCloseFillAttribution(bookQty, res.Execution.Fill)
		return hlCloseFillOutcome{Filled: booked, Known: true}
	}
	return hlCloseFillOutcome{}
}

func hyperliquidExecuteSucceededCancelOIDs(result *HyperliquidExecuteResult, requested []int64) []int64 {
	if result == nil {
		return nil
	}
	if len(result.CancelStopLossSucceededOIDs) > 0 {
		requestedSet := make(map[int64]struct{}, len(requested))
		for _, oid := range requested {
			if oid > 0 {
				requestedSet[oid] = struct{}{}
			}
		}
		if len(requestedSet) == 0 {
			return nil
		}
		seen := make(map[int64]struct{}, len(result.CancelStopLossSucceededOIDs))
		var out []int64
		for _, oid := range result.CancelStopLossSucceededOIDs {
			if oid <= 0 {
				continue
			}
			if len(requestedSet) > 0 {
				if _, ok := requestedSet[oid]; !ok {
					continue
				}
			}
			if _, ok := seen[oid]; ok {
				continue
			}
			seen[oid] = struct{}{}
			out = append(out, oid)
		}
		return out
	}
	if result.CancelStopLossSucceeded && result.CancelStopLossError == "" {
		seen := make(map[int64]struct{}, len(requested))
		var out []int64
		for _, oid := range requested {
			if oid <= 0 {
				continue
			}
			if _, ok := seen[oid]; ok {
				continue
			}
			seen[oid] = struct{}{}
			out = append(out, oid)
		}
		return out
	}
	return nil
}

type HyperliquidCloseFill struct {
	AvgPx   float64 `json:"avg_px"`
	TotalSz float64 `json:"total_sz"`
	OID     int64   `json:"oid,omitempty"`
	Fee     float64 `json:"fee,omitempty"`
}

type HyperliquidClose struct {
	Symbol      string                `json:"symbol"`
	Fill        *HyperliquidCloseFill `json:"fill,omitempty"`
	AlreadyFlat bool                  `json:"already_flat,omitempty"`
	SubmittedSz float64               `json:"submitted_sz,omitempty"`
}

type HyperliquidCloseResult struct {
	Close                       *HyperliquidClose `json:"close"`
	Platform                    string            `json:"platform"`
	Timestamp                   string            `json:"timestamp"`
	Error                       string            `json:"error,omitempty"`
	CancelStopLossError         string            `json:"cancel_stop_loss_error,omitempty"`
	CancelStopLossSucceeded     bool              `json:"cancel_stop_loss_succeeded,omitempty"`
	CancelStopLossSucceededOIDs []int64           `json:"cancel_stop_loss_succeeded_oids,omitempty"`
	CancelStopLossFailedOIDs    []int64           `json:"cancel_stop_loss_failed_oids,omitempty"`
	OrderOutcome                string            `json:"order_outcome,omitempty"`

	CancelStopLossUnacknowledgedOIDs []int64 `json:"cancel_stop_loss_unacknowledged_oids,omitempty"`
}

type hlSizedCloseRequest struct {
	Symbol        string
	Side          string
	Mode          hlCloseMode
	Size          float64
	CancelOIDs    []int64
	CancelMinFill float64
	ClientOrderID string
	BookQty       float64
	Auth          hlWriteAuth
}

var hlClientOrderIDPattern = regexp.MustCompile(`^0x[0-9a-f]{32}$`)

type hlSizedCloser func(req hlSizedCloseRequest) (*HyperliquidCloseResult, error)

func hlSizedCloseRequestError(req hlSizedCloseRequest) string {
	if strings.TrimSpace(req.Symbol) == "" {
		return "sized close has no symbol"
	}
	if req.Side != "buy" && req.Side != "sell" {
		return fmt.Sprintf("sized close %s side %q is neither buy nor sell", req.Symbol, req.Side)
	}
	if req.Mode != hlCloseModeReduceOnly && req.Mode != hlCloseModeCross {
		return fmt.Sprintf("sized close %s mode %s is neither reduce_only nor cross", req.Symbol, req.Mode)
	}
	if !finitePositive(req.Size) {
		return fmt.Sprintf("sized close %s size %v is not a positive finite quantity", req.Symbol, req.Size)
	}
	for _, oid := range req.CancelOIDs {
		if oid > 0 && !finitePositive(req.CancelMinFill) {
			return fmt.Sprintf("sized close %s cancels protection but has no positive fill threshold", req.Symbol)
		}
	}
	if req.ClientOrderID != "" && !hlClientOrderIDPattern.MatchString(req.ClientOrderID) {
		return fmt.Sprintf("sized close %s client order id %q is not 0x followed by 32 lowercase hex digits", req.Symbol, req.ClientOrderID)
	}
	return ""
}

// hlFullCloseTolerance is the slack under which a fill still covers a
// protective close. It is always below a positive quantity, so qty minus
// this tolerance stays a positive cancel threshold.
func hlFullCloseTolerance(qty float64) float64 {
	if !finitePositive(qty) {
		return 0
	}
	tol := qty * 0.01
	if tol > 0.0001 {
		return 0.0001
	}
	return tol
}

func buildHyperliquidSizedCloseArgs(req hlSizedCloseRequest) []string {
	args := []string{
		fmt.Sprintf("--symbol=%s", req.Symbol),
		"--mode=live",
		fmt.Sprintf("--sz=%s", strconv.FormatFloat(req.Size, 'f', -1, 64)),
		fmt.Sprintf("--side=%s", req.Side),
		"--close-mode=" + req.Mode.String(),
	}
	cancel := false
	for _, oid := range req.CancelOIDs {
		if oid > 0 {
			args = append(args, fmt.Sprintf("--cancel-stop-loss-oid=%d", oid))
			cancel = true
		}
	}
	if cancel {
		args = append(args, "--cancel-protection-after-close", fmt.Sprintf("--cancel-min-fill=%s", strconv.FormatFloat(req.CancelMinFill, 'f', -1, 64)))
	}
	if req.ClientOrderID != "" {
		args = append(args, "--cloid="+req.ClientOrderID)
	}
	return args
}

func RunHyperliquidSizedClose(script string, req hlSizedCloseRequest) (*HyperliquidCloseResult, string, error) {
	if msg := hlSizedCloseRequestError(req); msg != "" {
		return &HyperliquidCloseResult{Close: &HyperliquidClose{Symbol: req.Symbol}, Platform: "hyperliquid", Error: msg, OrderOutcome: "not_sent"}, "", fmt.Errorf("%s", msg)
	}
	if err := req.Auth.check(hlWriteClose, req.Symbol, 0); err != nil {
		return hlCloseNotSentResult(req.Symbol, err), "", err
	}
	args := buildHyperliquidSizedCloseArgs(req)
	if err := venueSideEffectLaunchRefusal(script, args); err != nil {
		return hlCloseNotSentResult(req.Symbol, err), "", err
	}
	if res, err := resumeHLClose(req.Auth, req.Symbol, req.Side); res != nil {
		return res, "", err
	}
	if auth, use := routeHLOrder(req.Auth, script); use {
		req.Auth = auth
		return goHLSizedClose(req)
	}
	stdout, stderr, runErr := runPythonSideEffect(script, args)
	if isVenueWriteRefused(runErr) {
		return hlCloseNotSentResult(req.Symbol, runErr), "", runErr
	}
	observeHLAgentScriptOutput(stdout, stderr)
	hlNoteCoinSubmission(req.Symbol)
	return parseHyperliquidCloseOutput(stdout, string(stderr), runErr)
}

func defaultHyperliquidSizedCloser(req hlSizedCloseRequest) (*HyperliquidCloseResult, error) {
	result, stderr, err := RunHyperliquidSizedClose(hyperliquidLiveCloseScript, req)
	if stderr != "" {
		fmt.Fprintf(os.Stderr, "[hl-sized-close] %s stderr: %s\n", req.Symbol, stderr)
	}
	return result, err
}

type hlSizedCloseOutcome struct {
	Filled  float64
	AvgPx   float64
	Fee     float64
	OID     int64
	Known   bool
	NotSent bool
	Detail  string
}

func classifyHLSizedClose(res *HyperliquidCloseResult, err error) hlSizedCloseOutcome {
	detail := ""
	if err != nil {
		detail = err.Error()
	} else if res == nil {
		detail = "no close result returned"
	} else if res.Error != "" {
		detail = res.Error
	}
	if res == nil {
		return hlSizedCloseOutcome{Detail: detail}
	}
	switch res.OrderOutcome {
	case "not_sent":
		return hlSizedCloseOutcome{Known: true, NotSent: true, Detail: detail}
	case "rejected":
		return hlSizedCloseOutcome{Known: true, Detail: detail}
	case "filled":
		if err != nil || res.Error != "" || res.Close == nil || res.Close.Fill == nil {
			break
		}
		f := res.Close.Fill
		if !finitePositive(f.TotalSz) || !finitePositive(f.AvgPx) {
			detail = fmt.Sprintf("the close reported a fill with no usable size or price (sz=%v px=%v)", f.TotalSz, f.AvgPx)
			break
		}
		return hlSizedCloseOutcome{Filled: f.TotalSz, AvgPx: f.AvgPx, Fee: f.Fee, OID: f.OID, Known: true}
	}
	if detail == "" {
		detail = fmt.Sprintf("the close reported no readable outcome (order_outcome=%q)", res.OrderOutcome)
	}
	return hlSizedCloseOutcome{Detail: detail}
}

func RunHyperliquidClose(auth hlWriteAuth, script, symbol string, partialSz *float64, cancelStopLossOIDs []int64) (*HyperliquidCloseResult, string, error) {
	return runHyperliquidClose(auth, script, symbol, partialSz, cancelStopLossOIDs, false)
}

func RunHyperliquidCloseCancelAfterFill(auth hlWriteAuth, script, symbol string, partialSz *float64, cancelStopLossOIDs []int64) (*HyperliquidCloseResult, string, error) {
	return runHyperliquidClose(auth, script, symbol, partialSz, cancelStopLossOIDs, true)
}

func resumeHLClose(auth hlWriteAuth, symbol, side string) (*HyperliquidCloseResult, error) {
	script := auth.script
	if script == "" {
		script = hyperliquidCheckScript
	}
	ev, hold := auth.record.resumeClose(script, symbol, side, auth.record.bookQty())
	switch {
	case hold != "":
		err := errors.New(hold)
		return hlCloseNotSentResult(symbol, err), err
	case ev != nil:
		return &HyperliquidCloseResult{Platform: "hyperliquid", Timestamp: hlOrderTimestamp(), OrderOutcome: "filled",
			Close: &HyperliquidClose{Symbol: symbol, SubmittedSz: ev.FilledQty, Fill: &HyperliquidCloseFill{AvgPx: ev.AvgPx, TotalSz: ev.FilledQty, OID: ev.orderID(), Fee: ev.Fee}}}, nil
	}
	return nil, nil
}

func hlCloseNotSentResult(symbol string, err error) *HyperliquidCloseResult {
	return &HyperliquidCloseResult{Close: &HyperliquidClose{Symbol: symbol}, Platform: "hyperliquid", Error: err.Error(), OrderOutcome: "not_sent"}
}

func runHyperliquidClose(auth hlWriteAuth, script, symbol string, partialSz *float64, cancelStopLossOIDs []int64, cancelProtectionAfterClose bool) (*HyperliquidCloseResult, string, error) {
	if err := auth.check(hlWriteClose, symbol, 0); err != nil {
		return hlCloseNotSentResult(symbol, err), "", err
	}
	args := buildHyperliquidCloseArgs(symbol, partialSz, cancelStopLossOIDs, cancelProtectionAfterClose)
	if err := venueSideEffectLaunchRefusal(script, args); err != nil {
		return hlCloseNotSentResult(symbol, err), "", err
	}
	if partialSz != nil {
		if res, err := resumeHLClose(auth, symbol, auth.record.side()); res != nil {
			return res, "", err
		}
	}
	if auth, use := routeHLOrder(auth, script); use {
		return goHLClose(auth, symbol, partialSz, cancelStopLossOIDs, cancelProtectionAfterClose)
	}
	stdout, stderr, runErr := runPythonSideEffect(script, args)
	if isVenueWriteRefused(runErr) {
		return hlCloseNotSentResult(symbol, runErr), "", runErr
	}
	observeHLAgentScriptOutput(stdout, stderr)
	hlNoteCoinSubmission(symbol)
	return parseHyperliquidCloseOutput(stdout, string(stderr), runErr)
}

func buildHyperliquidCloseArgs(symbol string, partialSz *float64, cancelStopLossOIDs []int64, cancelProtectionAfterClose bool) []string {
	args := []string{
		fmt.Sprintf("--symbol=%s", symbol),
		"--mode=live",
	}
	if partialSz != nil {
		args = append(args, fmt.Sprintf("--sz=%s", strconv.FormatFloat(*partialSz, 'f', -1, 64)))
	}
	for _, oid := range cancelStopLossOIDs {
		if oid > 0 {
			args = append(args, fmt.Sprintf("--cancel-stop-loss-oid=%d", oid))
		}
	}
	if cancelProtectionAfterClose {
		args = append(args, "--cancel-protection-after-close")
	}
	return args
}

func parseHyperliquidCloseOutput(stdout []byte, stderrStr string, runErr error) (*HyperliquidCloseResult, string, error) {
	var result HyperliquidCloseResult
	parseErr := json.Unmarshal(stdout, &result)

	switch {
	case runErr == nil && parseErr == nil && result.Error == "":
		return &result, stderrStr, nil

	case runErr == nil && parseErr == nil && result.Error != "":
		return &result, stderrStr, fmt.Errorf("close reported error despite exit 0: %s", result.Error)

	case parseErr == nil && result.Error != "":
		return &result, stderrStr, fmt.Errorf("close failed: %s", result.Error)

	case parseErr == nil && runErr != nil:
		return &result, stderrStr, fmt.Errorf("close subprocess exit %v with no error field (stderr: %s)", runErr, stderrStr)

	default:
		return nil, stderrStr, fmt.Errorf("parse close output: %v (run err: %v, stdout: %s)", parseErr, runErr, string(stdout))
	}
}

type ContractSpec struct {
	TickSize   float64 `json:"tick_size"`
	TickValue  float64 `json:"tick_value"`
	Multiplier float64 `json:"multiplier"`
	Margin     float64 `json:"margin"`
}

type TopStepResult struct {
	StrategyDecisionFields
	Strategy     string                 `json:"strategy"`
	Symbol       string                 `json:"symbol"`
	Timeframe    string                 `json:"timeframe"`
	Signal       int                    `json:"signal"`
	Price        float64                `json:"price"`
	ContractSpec ContractSpec           `json:"contract_spec"`
	MarketOpen   *bool                  `json:"market_open"`
	Indicators   map[string]interface{} `json:"indicators"`
	Mode         string                 `json:"mode"`
	Platform     string                 `json:"platform"`
	Timestamp    string                 `json:"timestamp"`
	Error        string                 `json:"error,omitempty"`
}

type TopStepFill struct {
	AvgPx          float64 `json:"avg_px"`
	TotalContracts int     `json:"total_contracts"`
	OID            string  `json:"oid,omitempty"`
	Fee            float64 `json:"fee,omitempty"`
}

type TopStepExecution struct {
	Action    string       `json:"action"`
	Symbol    string       `json:"symbol"`
	Contracts int          `json:"contracts"`
	Fill      *TopStepFill `json:"fill,omitempty"`
}

type TopStepExecuteResult struct {
	Execution *TopStepExecution `json:"execution"`
	Platform  string            `json:"platform"`
	Timestamp string            `json:"timestamp"`
	Error     string            `json:"error,omitempty"`
}

func RunTopStepCheck(prio pythonChildPriority, script string, args []string) (*TopStepResult, string, error) {
	stdout, stderr, err := runPythonReadOnlyPriority(prio, script, args, nil)
	stderrStr := string(stderr)
	if err != nil {
		var result TopStepResult
		if jsonErr := json.Unmarshal(stdout, &result); jsonErr == nil && result.Error != "" {
			return &result, stderrStr, nil
		}
		return nil, stderrStr, fmt.Errorf("script error: %w (stderr: %s)", err, stderrStr)
	}

	var result TopStepResult
	if err := json.Unmarshal(stdout, &result); err != nil {
		return nil, stderrStr, fmt.Errorf("parse output: %w (stdout: %s)", err, string(stdout))
	}
	return &result, stderrStr, nil
}

func RunTopStepExecute(script, symbol, side string, contracts int) (*TopStepExecuteResult, string, error) {
	args := []string{
		"--execute",
		fmt.Sprintf("--symbol=%s", symbol),
		fmt.Sprintf("--side=%s", side),
		fmt.Sprintf("--contracts=%d", contracts),
		"--mode=live",
	}
	stdout, stderr, err := runPythonSideEffect(script, args)
	if isVenueWriteRefused(err) {
		return nil, "", err
	}
	stderrStr := string(stderr)
	if err != nil {
		var result TopStepExecuteResult
		if jsonErr := json.Unmarshal(stdout, &result); jsonErr == nil && result.Error != "" {
			return &result, stderrStr, nil
		}
		return nil, stderrStr, fmt.Errorf("execute error: %w (stderr: %s)", err, stderrStr)
	}

	var result TopStepExecuteResult
	if err := json.Unmarshal(stdout, &result); err != nil {
		return nil, stderrStr, fmt.Errorf("parse execute output: %w (stdout: %s)", err, string(stdout))
	}
	return &result, stderrStr, nil
}

type TopStepCloseFill struct {
	AvgPx          float64 `json:"avg_px,omitempty"`
	TotalContracts int     `json:"total_contracts,omitempty"`
	OID            string  `json:"oid,omitempty"`
}

type TopStepClose struct {
	Symbol string            `json:"symbol"`
	Fill   *TopStepCloseFill `json:"fill,omitempty"`
}

type TopStepCloseResult struct {
	Close     *TopStepClose `json:"close"`
	Platform  string        `json:"platform"`
	Timestamp string        `json:"timestamp"`
	Error     string        `json:"error,omitempty"`
}

func RunTopStepClose(script, symbol string) (*TopStepCloseResult, string, error) {
	args := []string{
		fmt.Sprintf("--symbol=%s", symbol),
		"--mode=live",
	}
	stdout, stderr, runErr := runPythonSideEffect(script, args)
	if isVenueWriteRefused(runErr) {
		return nil, "", runErr
	}
	return parseTopStepCloseOutput(stdout, string(stderr), runErr)
}

func parseTopStepCloseOutput(stdout []byte, stderrStr string, runErr error) (*TopStepCloseResult, string, error) {
	var result TopStepCloseResult
	parseErr := json.Unmarshal(stdout, &result)

	switch {
	case runErr == nil && parseErr == nil && result.Error == "":
		return &result, stderrStr, nil

	case runErr == nil && parseErr == nil && result.Error != "":
		return &result, stderrStr, fmt.Errorf("close reported error despite exit 0: %s", result.Error)

	case parseErr == nil && result.Error != "":
		return &result, stderrStr, fmt.Errorf("close failed: %s", result.Error)

	case parseErr == nil && runErr != nil:
		return &result, stderrStr, fmt.Errorf("close subprocess exit %v with no error field (stderr: %s)", runErr, stderrStr)

	default:
		return nil, stderrStr, fmt.Errorf("parse close output: %v (run err: %v, stdout: %s)", parseErr, runErr, string(stdout))
	}
}

type TopStepPositionsResult struct {
	Positions []TopStepPositionJSON `json:"positions"`
	Platform  string                `json:"platform"`
	Timestamp string                `json:"timestamp"`
	Error     string                `json:"error,omitempty"`
}

type TopStepPositionJSON struct {
	Coin     string  `json:"coin"`
	Size     int     `json:"size"`
	AvgPrice float64 `json:"avg_price"`
	Side     string  `json:"side"`
}

func RunTopStepFetchPositions(script string) (*TopStepPositionsResult, string, error) {
	stdout, stderr, runErr := RunPythonScript(script, nil)
	return parseTopStepPositionsOutput(stdout, string(stderr), runErr)
}

func parseTopStepPositionsOutput(stdout []byte, stderrStr string, runErr error) (*TopStepPositionsResult, string, error) {
	var result TopStepPositionsResult
	parseErr := json.Unmarshal(stdout, &result)

	switch {
	case runErr == nil && parseErr == nil && result.Error == "":
		return &result, stderrStr, nil

	case runErr == nil && parseErr == nil && result.Error != "":
		return &result, stderrStr, fmt.Errorf("fetch positions reported error despite exit 0: %s", result.Error)

	case parseErr == nil && result.Error != "":
		return &result, stderrStr, fmt.Errorf("fetch positions failed: %s", result.Error)

	case parseErr == nil && runErr != nil:
		return &result, stderrStr, fmt.Errorf("fetch positions subprocess exit %v with no error field (stderr: %s)", runErr, stderrStr)

	default:
		return nil, stderrStr, fmt.Errorf("parse positions output: %v (run err: %v, stdout: %s)", parseErr, runErr, string(stdout))
	}
}

type TopStepBalanceResult struct {
	Balance       float64 `json:"balance"`
	UnrealizedPnL float64 `json:"unrealized_pnl"`
	Platform      string  `json:"platform"`
	Timestamp     string  `json:"timestamp"`
	Error         string  `json:"error,omitempty"`
}

func RunTopStepFetchBalance(script string) (*TopStepBalanceResult, string, error) {
	stdout, stderr, runErr := RunPythonScript(script, nil)
	return parseTopStepBalanceOutput(stdout, string(stderr), runErr)
}

func parseTopStepBalanceOutput(stdout []byte, stderrStr string, runErr error) (*TopStepBalanceResult, string, error) {
	var result TopStepBalanceResult
	parseErr := json.Unmarshal(stdout, &result)

	switch {
	case runErr == nil && parseErr == nil && result.Error == "":
		return &result, stderrStr, nil

	case runErr == nil && parseErr == nil && result.Error != "":
		return &result, stderrStr, fmt.Errorf("fetch balance reported error despite exit 0: %s", result.Error)

	case parseErr == nil && result.Error != "":
		return &result, stderrStr, fmt.Errorf("fetch balance failed: %s", result.Error)

	case parseErr == nil && runErr != nil:
		return &result, stderrStr, fmt.Errorf("fetch balance subprocess exit %v with no error field (stderr: %s)", runErr, stderrStr)

	default:
		return nil, stderrStr, fmt.Errorf("parse balance output: %v (run err: %v, stdout: %s)", parseErr, runErr, string(stdout))
	}
}

type TopStepFillsResult struct {
	Fills     []topstepFillRecord `json:"fills"`
	Capped    bool                `json:"capped"`
	Platform  string              `json:"platform"`
	Timestamp string              `json:"timestamp"`
	Error     string              `json:"error,omitempty"`
}

func RunTopStepFetchFills(script string, sinceMs int64) (*TopStepFillsResult, string, error) {
	args := []string{fmt.Sprintf("--since-ms=%d", sinceMs)}
	stdout, stderr, runErr := RunPythonScript(script, args)
	return parseTopStepFillsOutput(stdout, string(stderr), runErr)
}

func parseTopStepFillsOutput(stdout []byte, stderrStr string, runErr error) (*TopStepFillsResult, string, error) {
	var result TopStepFillsResult
	parseErr := json.Unmarshal(stdout, &result)

	switch {
	case runErr == nil && parseErr == nil && result.Error == "":
		return &result, stderrStr, nil

	case runErr == nil && parseErr == nil && result.Error != "":
		return &result, stderrStr, fmt.Errorf("fetch fills reported error despite exit 0: %s", result.Error)

	case parseErr == nil && result.Error != "":
		return &result, stderrStr, fmt.Errorf("fetch fills failed: %s", result.Error)

	case parseErr == nil && runErr != nil:
		return &result, stderrStr, fmt.Errorf("fetch fills subprocess exit %v with no error field (stderr: %s)", runErr, stderrStr)

	default:
		return nil, stderrStr, fmt.Errorf("parse fills output: %v (run err: %v, stdout: %s)", parseErr, runErr, string(stdout))
	}
}

type RobinhoodResult struct {
	StrategyDecisionFields
	Strategy   string                 `json:"strategy"`
	Symbol     string                 `json:"symbol"`
	Timeframe  string                 `json:"timeframe"`
	Signal     int                    `json:"signal"`
	Price      float64                `json:"price"`
	Indicators map[string]interface{} `json:"indicators"`
	Mode       string                 `json:"mode"`
	Platform   string                 `json:"platform"`
	Timestamp  string                 `json:"timestamp"`
	Error      string                 `json:"error,omitempty"`
}

type RobinhoodFill struct {
	AvgPx    float64 `json:"avg_px"`
	Quantity float64 `json:"quantity"`
	OID      string  `json:"oid,omitempty"`
	Fee      float64 `json:"fee,omitempty"`
}

type RobinhoodExecution struct {
	Action    string         `json:"action"`
	Symbol    string         `json:"symbol"`
	AmountUSD float64        `json:"amount_usd,omitempty"`
	Quantity  float64        `json:"quantity,omitempty"`
	Fill      *RobinhoodFill `json:"fill,omitempty"`
}

type RobinhoodOrderEvidence struct {
	ID                 string `json:"id,omitempty"`
	RefID              string `json:"ref_id,omitempty"`
	State              string `json:"state,omitempty"`
	Side               string `json:"side,omitempty"`
	CurrencyPairID     string `json:"currency_pair_id,omitempty"`
	AccountID          string `json:"account_id,omitempty"`
	Quantity           string `json:"quantity,omitempty"`
	Price              string `json:"price,omitempty"`
	CumulativeQuantity string `json:"cumulative_quantity,omitempty"`
	AveragePrice       string `json:"average_price,omitempty"`
	CreatedAt          string `json:"created_at,omitempty"`
}

type RobinhoodOrderCancel struct {
	Requested    bool   `json:"requested"`
	Acknowledged bool   `json:"acknowledged"`
	Detail       string `json:"detail,omitempty"`
}

type RobinhoodSellSizing struct {
	AskedQuantity     float64 `json:"asked_quantity"`
	AccountQuantity   float64 `json:"account_quantity,omitempty"`
	AccountAvailable  float64 `json:"account_available"`
	SentQuantity      float64 `json:"sent_quantity"`
	MinOrderSize      float64 `json:"min_order_size"`
	QuantityIncrement float64 `json:"quantity_increment"`
	MaxOrderSize      float64 `json:"max_order_size,omitempty"`
	CloseKind         string  `json:"close_kind"`
	SoleOwner         bool    `json:"sole_owner"`
	Swept             bool    `json:"swept"`
	Capped            bool    `json:"capped"`
	AccountShort      bool    `json:"account_short"`
	ResidueQuantity   float64 `json:"residue_quantity"`
}

type RobinhoodBuySizing struct {
	BudgetUSD         float64  `json:"budget_usd"`
	AskPrice          float64  `json:"ask_price"`
	LimitPrice        float64  `json:"limit_price"`
	PriceIncrement    float64  `json:"price_increment"`
	Headroom          float64  `json:"headroom"`
	SentQuantity      float64  `json:"sent_quantity"`
	MinOrderSize      float64  `json:"min_order_size"`
	QuantityIncrement float64  `json:"quantity_increment"`
	MaxOrderSize      *float64 `json:"max_order_size,omitempty"`
	MaxCostUSD        float64  `json:"max_cost_usd"`
	CappedByMax       bool     `json:"capped_by_max"`
}

const (
	robinhoodSellPriceFloorIncrement = "floor_increment"
	robinhoodSellPriceFloorDecimals  = "floor_decimals"
	robinhoodSellPriceRoundFallback  = "round_fallback"
	robinhoodSellPriceOneStep        = "one_step"
	robinhoodSellPriceWireFloor      = "wire_floor"
)

type RobinhoodSellPrice struct {
	BidPrice              float64  `json:"bid_price"`
	SentPrice             float64  `json:"sent_price"`
	PriceDecimals         int      `json:"price_decimals"`
	PriceIncrement        *float64 `json:"price_increment,omitempty"`
	PriceIncrementProblem string   `json:"price_increment_problem,omitempty"`
	Rule                  string   `json:"rule"`
	TodayPrice            float64  `json:"today_price"`
	FallbackReason        string   `json:"fallback_reason,omitempty"`
}

type RobinhoodExecuteResult struct {
	Execution         *RobinhoodExecution    `json:"execution"`
	OrderOutcome      string                 `json:"order_outcome,omitempty"`
	Order             RobinhoodOrderEvidence `json:"order"`
	RefID             string                 `json:"ref_id,omitempty"`
	RequestedQuantity float64                `json:"requested_quantity,omitempty"`
	Sizing            *RobinhoodSellSizing   `json:"sizing,omitempty"`
	BuySizingRaw      json.RawMessage        `json:"buy_sizing,omitempty"`
	SellPriceRaw      json.RawMessage        `json:"sell_price,omitempty"`
	AccountID         string                 `json:"account_id,omitempty"`
	Cancel            RobinhoodOrderCancel   `json:"cancel"`
	Platform          string                 `json:"platform"`
	Timestamp         string                 `json:"timestamp"`
	Error             string                 `json:"error,omitempty"`
	BuySizing         *RobinhoodBuySizing    `json:"-"`
	SellPrice         *RobinhoodSellPrice    `json:"-"`
	EchoProblems      []string               `json:"-"`
}

func robinhoodEchoAbsent(raw json.RawMessage) bool {
	t := strings.TrimSpace(string(raw))
	return t == "" || t == "null"
}

func robinhoodEchoNumbersValid(fields map[string]float64, positive map[string]bool) error {
	keys := make([]string, 0, len(fields))
	for k := range fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := fields[k]
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			return fmt.Errorf("%s %v is not a finite non-negative number", k, v)
		}
		if positive[k] && v <= 0 {
			return fmt.Errorf("%s %v is not positive", k, v)
		}
	}
	return nil
}

func decodeRobinhoodBuySizing(raw json.RawMessage) (*RobinhoodBuySizing, error) {
	if robinhoodEchoAbsent(raw) {
		return nil, nil
	}
	var b RobinhoodBuySizing
	if err := json.Unmarshal(raw, &b); err != nil {
		return nil, fmt.Errorf("buy_sizing is unreadable: %v", err)
	}
	fields := map[string]float64{
		"budget_usd": b.BudgetUSD, "ask_price": b.AskPrice, "limit_price": b.LimitPrice, "price_increment": b.PriceIncrement,
		"headroom": b.Headroom, "sent_quantity": b.SentQuantity, "min_order_size": b.MinOrderSize,
		"quantity_increment": b.QuantityIncrement, "max_cost_usd": b.MaxCostUSD,
	}
	if b.MaxOrderSize != nil {
		fields["max_order_size"] = *b.MaxOrderSize
	}
	positive := map[string]bool{"budget_usd": true, "ask_price": true, "limit_price": true, "price_increment": true,
		"sent_quantity": true, "quantity_increment": true, "max_cost_usd": true, "max_order_size": true}
	if err := robinhoodEchoNumbersValid(fields, positive); err != nil {
		return nil, fmt.Errorf("buy_sizing: %v", err)
	}
	return &b, nil
}

func robinhoodSellPriceRuleKnown(rule string) bool {
	switch rule {
	case robinhoodSellPriceFloorIncrement, robinhoodSellPriceFloorDecimals, robinhoodSellPriceRoundFallback, robinhoodSellPriceOneStep, robinhoodSellPriceWireFloor:
		return true
	}
	return false
}

func decodeRobinhoodSellPrice(raw json.RawMessage) (*RobinhoodSellPrice, error) {
	if robinhoodEchoAbsent(raw) {
		return nil, nil
	}
	var p RobinhoodSellPrice
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, fmt.Errorf("sell_price is unreadable: %v", err)
	}
	fields := map[string]float64{"bid_price": p.BidPrice, "sent_price": p.SentPrice, "today_price": p.TodayPrice}
	if p.PriceIncrement != nil {
		fields["price_increment"] = *p.PriceIncrement
	}
	positive := map[string]bool{"bid_price": true, "sent_price": true, "price_increment": true}
	if err := robinhoodEchoNumbersValid(fields, positive); err != nil {
		return nil, fmt.Errorf("sell_price: %v", err)
	}
	if p.PriceDecimals != 2 && p.PriceDecimals != 4 && p.PriceDecimals != 6 {
		return nil, fmt.Errorf("sell_price: price_decimals %d is not 2, 4 or 6", p.PriceDecimals)
	}
	if !robinhoodSellPriceRuleKnown(p.Rule) {
		return nil, fmt.Errorf("sell_price: rule %q is not a known rule", p.Rule)
	}
	return &p, nil
}

func decodeRobinhoodPricingEchoes(buyRaw, sellRaw json.RawMessage) (*RobinhoodBuySizing, *RobinhoodSellPrice, []string) {
	var problems []string
	buy, err := decodeRobinhoodBuySizing(buyRaw)
	if err != nil {
		problems = append(problems, err.Error())
	}
	sell, err := decodeRobinhoodSellPrice(sellRaw)
	if err != nil {
		problems = append(problems, err.Error())
	}
	return buy, sell, problems
}

const (
	robinhoodCloseKindWhole     = "whole"
	robinhoodCloseKindPartial   = "partial"
	robinhoodCloseKindEmergency = "emergency"
)

type RobinhoodSellArgs struct {
	CloseKind         string
	SoleOwner         bool
	ExpectedAccountID string
}

func RunRobinhoodCheck(prio pythonChildPriority, script string, args []string) (*RobinhoodResult, string, error) {
	stdout, stderr, err := runPythonReadOnlyPriority(prio, script, args, nil)
	stderrStr := string(stderr)
	if err != nil {
		var result RobinhoodResult
		if jsonErr := json.Unmarshal(stdout, &result); jsonErr == nil && result.Error != "" {
			return &result, stderrStr, nil
		}
		return nil, stderrStr, fmt.Errorf("script error: %w (stderr: %s)", err, stderrStr)
	}

	var result RobinhoodResult
	if err := json.Unmarshal(stdout, &result); err != nil {
		return nil, stderrStr, fmt.Errorf("parse output: %w (stdout: %s)", err, string(stdout))
	}
	return &result, stderrStr, nil
}

var robinhoodOrderScriptTimeout = 60 * time.Second

const robinhoodOrderScriptMargin = 10 * time.Second

const robinhoodOrderBudgetMinMs = 2000

func robinhoodOrderBudgetMs() int64 {
	ms := int64((robinhoodOrderScriptTimeout - robinhoodOrderScriptMargin) / time.Millisecond)
	if ms < robinhoodOrderBudgetMinMs {
		ms = robinhoodOrderBudgetMinMs
	}
	return ms
}

func runPythonSideEffectWithTimeout(script string, args []string, timeout time.Duration) ([]byte, []byte, error) {
	if err := venueSideEffectLaunchRefusal(script, args); err != nil {
		return nil, nil, err
	}
	sideEffectWG.Add(1)
	defer sideEffectWG.Done()
	return runPythonWithTimeout(shutdownSideEffectCtx, script, args, nil, timeout)
}

func parseRobinhoodOrderOutput(stdout []byte, stderrStr string, runErr error) (*RobinhoodExecuteResult, string, error) {
	var result RobinhoodExecuteResult
	parseErr := json.Unmarshal(stdout, &result)
	if parseErr == nil {
		result.BuySizing, result.SellPrice, result.EchoProblems = decodeRobinhoodPricingEchoes(result.BuySizingRaw, result.SellPriceRaw)
	}
	var timeoutErr *pythonScriptTimeoutError
	switch {
	case errors.As(runErr, &timeoutErr):
		return nil, stderrStr, fmt.Errorf("order script killed: %w (stderr: %s)", runErr, stderrStr)
	case parseErr != nil:
		return nil, stderrStr, fmt.Errorf("parse order output: %v (run err: %v, stdout: %s)", parseErr, runErr, string(stdout))
	case runErr != nil:
		return &result, stderrStr, fmt.Errorf("order script exit: %w (error: %s)", runErr, result.Error)
	}
	return &result, stderrStr, nil
}

func RunRobinhoodExecute(script, symbol, side string, amountUSD, quantity float64, refID string, sell RobinhoodSellArgs) (*RobinhoodExecuteResult, string, error) {
	args := []string{
		"--execute",
		fmt.Sprintf("--symbol=%s", symbol),
		fmt.Sprintf("--side=%s", side),
		"--mode=live",
		"--ref-id=" + refID,
		fmt.Sprintf("--budget-ms=%d", robinhoodOrderBudgetMs()),
	}
	if side == "buy" {
		args = append(args, fmt.Sprintf("--amount_usd=%s", strconv.FormatFloat(amountUSD, 'f', -1, 64)))
	} else {
		args = append(args, fmt.Sprintf("--quantity=%s", strconv.FormatFloat(quantity, 'f', -1, 64)))
		closeKind := robinhoodCloseKindPartial
		if sell.CloseKind == robinhoodCloseKindWhole {
			closeKind = robinhoodCloseKindWhole
		}
		args = append(args, "--close-kind="+closeKind)
		if sell.SoleOwner {
			args = append(args, "--sole-owner")
		}
	}
	if sell.ExpectedAccountID != "" {
		args = append(args, "--expected-account-id="+sell.ExpectedAccountID)
	}
	stdout, stderr, runErr := runPythonSideEffectWithTimeout(script, args, robinhoodOrderScriptTimeout)
	if isVenueWriteRefused(runErr) {
		return nil, "", runErr
	}
	return parseRobinhoodOrderOutput(stdout, string(stderr), runErr)
}

type RobinhoodResolveRequest struct {
	Symbol            string
	Side              string
	RefID             string
	OrderID           string
	RequestedQuantity float64
	SubmittedAfterMs  int64
	SubmittedBeforeMs int64
	ExpectedAccountID string
	CancelOpen        bool
	VerifyFields      bool
}

func robinhoodResolveArgs(req RobinhoodResolveRequest) []string {
	args := []string{
		"--resolve-order",
		"--symbol=" + req.Symbol,
		"--side=" + req.Side,
		"--ref-id=" + req.RefID,
		fmt.Sprintf("--budget-ms=%d", robinhoodOrderBudgetMs()),
		fmt.Sprintf("--submitted-after-ms=%d", req.SubmittedAfterMs),
		fmt.Sprintf("--submitted-before-ms=%d", req.SubmittedBeforeMs),
		"--mode=live",
	}
	if req.OrderID != "" {
		args = append(args, "--order-id="+req.OrderID)
	}
	if req.RequestedQuantity > 0 && !math.IsInf(req.RequestedQuantity, 0) {
		args = append(args, "--requested-quantity="+strconv.FormatFloat(req.RequestedQuantity, 'f', -1, 64))
	}
	if req.ExpectedAccountID != "" {
		args = append(args, "--expected-account-id="+req.ExpectedAccountID)
	}
	if req.CancelOpen {
		args = append(args, "--cancel-open")
	}
	if req.VerifyFields {
		args = append(args, "--verify-order-fields")
	}
	return args
}

func RunRobinhoodResolveOrder(script string, req RobinhoodResolveRequest) (*RobinhoodExecuteResult, string, error) {
	stdout, stderr, runErr := runPythonSideEffectWithTimeout(script, robinhoodResolveArgs(req), robinhoodOrderScriptTimeout)
	if isVenueWriteRefused(runErr) {
		return nil, "", runErr
	}
	return parseRobinhoodOrderOutput(stdout, string(stderr), runErr)
}

type OKXResult struct {
	StrategyDecisionFields
	Strategy        string                 `json:"strategy"`
	Symbol          string                 `json:"symbol"`
	Timeframe       string                 `json:"timeframe"`
	Signal          int                    `json:"signal"`
	Price           float64                `json:"price"`
	Indicators      map[string]interface{} `json:"indicators"`
	Mode            string                 `json:"mode"`
	Platform        string                 `json:"platform"`
	Timestamp       string                 `json:"timestamp"`
	Error           string                 `json:"error,omitempty"`
	EntrySubmitGate okxEntrySubmitGate     `json:"-"`
	CloseReduceOnly bool                   `json:"-"`
	PaperOpenQty    float64                `json:"-"`
	OrderSubmitted  bool                   `json:"-"`
}

type okxEntrySubmitGate func(side string, size float64) (okxEntryOrderTags, error)

type okxEntryOrderTags struct {
	ClientOrderID  string
	ExpiresAfterMs int64
}

type okxExecuteOptions struct {
	ClientOrderID  string
	ExpiresAfterMs int64
	ReduceOnly     bool
}

type OKXFill struct {
	AvgPx   float64 `json:"avg_px"`
	TotalSz float64 `json:"total_sz"`
	OID     string  `json:"oid,omitempty"`
	Fee     float64 `json:"fee,omitempty"`
}

type OKXExecution struct {
	Action string   `json:"action"`
	Symbol string   `json:"symbol"`
	Size   float64  `json:"size"`
	Fill   *OKXFill `json:"fill,omitempty"`
}

type OKXExecuteResult struct {
	Execution     *OKXExecution `json:"execution"`
	Platform      string        `json:"platform"`
	Timestamp     string        `json:"timestamp"`
	Error         string        `json:"error,omitempty"`
	OrderOutcome  string        `json:"order_outcome,omitempty"`
	ClientOrderID string        `json:"client_order_id,omitempty"`
	OrderStatus   string        `json:"order_status,omitempty"`
}

func RunOKXCheck(prio pythonChildPriority, script string, args []string) (*OKXResult, string, error) {
	stdout, stderr, err := runPythonReadOnlyPriority(prio, script, args, nil)
	stderrStr := string(stderr)
	if err != nil {
		var result OKXResult
		if jsonErr := json.Unmarshal(stdout, &result); jsonErr == nil && result.Error != "" {
			return &result, stderrStr, nil
		}
		return nil, stderrStr, fmt.Errorf("script error: %w (stderr: %s)", err, stderrStr)
	}

	var result OKXResult
	if err := json.Unmarshal(stdout, &result); err != nil {
		return nil, stderrStr, fmt.Errorf("parse output: %w (stdout: %s)", err, string(stdout))
	}
	return &result, stderrStr, nil
}

func RunOKXExecute(script, symbol, side string, size float64, instType string) (*OKXExecuteResult, string, error) {
	return RunOKXExecuteWithOptions(script, symbol, side, size, instType, okxExecuteOptions{})
}

func buildOKXExecuteArgs(symbol, side string, size float64, instType string, opts okxExecuteOptions) []string {
	args := []string{
		"--execute",
		fmt.Sprintf("--symbol=%s", symbol),
		fmt.Sprintf("--side=%s", side),
		fmt.Sprintf("--size=%g", size),
		"--mode=live",
		fmt.Sprintf("--inst-type=%s", instType),
	}
	if opts.ClientOrderID != "" {
		args = append(args, "--client-order-id="+opts.ClientOrderID)
	}
	if opts.ExpiresAfterMs > 0 {
		args = append(args, fmt.Sprintf("--exp-time-ms=%d", opts.ExpiresAfterMs))
	}
	if opts.ReduceOnly {
		args = append(args, "--reduce-only")
	}
	return args
}

func RunOKXExecuteWithOptions(script, symbol, side string, size float64, instType string, opts okxExecuteOptions) (*OKXExecuteResult, string, error) {
	args := buildOKXExecuteArgs(symbol, side, size, instType, opts)
	stdout, stderr, err := runPythonSideEffect(script, args)
	if isVenueWriteRefused(err) {
		return nil, "", err
	}
	stderrStr := string(stderr)
	if err != nil {
		var result OKXExecuteResult
		if jsonErr := json.Unmarshal(stdout, &result); jsonErr == nil && result.Error != "" {
			return &result, stderrStr, nil
		}
		return nil, stderrStr, fmt.Errorf("execute error: %w (stderr: %s)", err, stderrStr)
	}

	var result OKXExecuteResult
	if err := json.Unmarshal(stdout, &result); err != nil {
		return nil, stderrStr, fmt.Errorf("parse execute output: %w (stdout: %s)", err, string(stdout))
	}
	return &result, stderrStr, nil
}

type OKXCloseFill struct {
	AvgPx   float64 `json:"avg_px,omitempty"`
	TotalSz float64 `json:"total_sz,omitempty"`
	OID     string  `json:"oid,omitempty"`
	Fee     float64 `json:"fee,omitempty"`
}

type OKXClose struct {
	Symbol      string        `json:"symbol"`
	Fill        *OKXCloseFill `json:"fill,omitempty"`
	AlreadyFlat bool          `json:"already_flat,omitempty"`
}

type OKXCloseResult struct {
	Close     *OKXClose `json:"close"`
	Platform  string    `json:"platform"`
	Timestamp string    `json:"timestamp"`
	Error     string    `json:"error,omitempty"`
}

func RunOKXClose(script, symbol string, partialSz *float64) (*OKXCloseResult, string, error) {
	args := []string{
		fmt.Sprintf("--symbol=%s", symbol),
		"--mode=live",
	}
	if partialSz != nil {
		args = append(args, fmt.Sprintf("--sz=%s", strconv.FormatFloat(*partialSz, 'f', -1, 64)))
	}
	stdout, stderr, runErr := runPythonSideEffect(script, args)
	if isVenueWriteRefused(runErr) {
		return nil, "", runErr
	}
	return parseOKXCloseOutput(stdout, string(stderr), runErr)
}

func parseOKXCloseOutput(stdout []byte, stderrStr string, runErr error) (*OKXCloseResult, string, error) {
	var result OKXCloseResult
	parseErr := json.Unmarshal(stdout, &result)

	switch {
	case runErr == nil && parseErr == nil && result.Error == "":
		return &result, stderrStr, nil

	case runErr == nil && parseErr == nil && result.Error != "":
		return &result, stderrStr, fmt.Errorf("close reported error despite exit 0: %s", result.Error)

	case parseErr == nil && result.Error != "":
		return &result, stderrStr, fmt.Errorf("close failed: %s", result.Error)

	case parseErr == nil && runErr != nil:
		return &result, stderrStr, fmt.Errorf("close subprocess exit %v with no error field (stderr: %s)", runErr, stderrStr)

	default:
		return nil, stderrStr, fmt.Errorf("parse close output: %v (run err: %v, stdout: %s)", parseErr, runErr, string(stdout))
	}
}

type OKXPositionsResult struct {
	Positions []OKXPositionJSON `json:"positions"`
	Platform  string            `json:"platform"`
	Timestamp string            `json:"timestamp"`
	Error     string            `json:"error,omitempty"`
}

type OKXPositionJSON struct {
	Coin          string  `json:"coin"`
	Size          float64 `json:"size"`
	EntryPrice    float64 `json:"entry_price"`
	Side          string  `json:"side"`
	UnrealizedPnL float64 `json:"unrealized_pnl"`
	InstID        string  `json:"inst_id,omitempty"`
	Contracts     float64 `json:"contracts,omitempty"`
	ContractSize  float64 `json:"contract_size,omitempty"`
	MarginMode    string  `json:"margin_mode,omitempty"`
	Account       string  `json:"account,omitempty"`
}

func RunOKXFetchPositions(script string) (*OKXPositionsResult, string, error) {
	stdout, stderr, runErr := RunPythonScript(script, nil)
	return parseOKXPositionsOutput(stdout, string(stderr), runErr)
}

func parseOKXPositionsOutput(stdout []byte, stderrStr string, runErr error) (*OKXPositionsResult, string, error) {
	var result OKXPositionsResult
	parseErr := json.Unmarshal(stdout, &result)

	switch {
	case runErr == nil && parseErr == nil && result.Error == "":
		return &result, stderrStr, nil

	case runErr == nil && parseErr == nil && result.Error != "":
		return &result, stderrStr, fmt.Errorf("fetch positions reported error despite exit 0: %s", result.Error)

	case parseErr == nil && result.Error != "":
		return &result, stderrStr, fmt.Errorf("fetch positions failed: %s", result.Error)

	case parseErr == nil && runErr != nil:
		return &result, stderrStr, fmt.Errorf("fetch positions subprocess exit %v with no error field (stderr: %s)", runErr, stderrStr)

	default:
		return nil, stderrStr, fmt.Errorf("parse positions output: %v (run err: %v, stdout: %s)", parseErr, runErr, string(stdout))
	}
}

const (
	okxStrictPositionsContract   = "okx_swap_positions_strict_v1"
	okxStrictPositionReadTimeout = 30 * time.Second
	okxStrictPositionMaxStdout   = 4 << 20
	okxStrictPositionMaxStderr   = 1 << 20
)

func RunOKXFetchPositionsStrict(ctx context.Context, script string) (okxStrictPositionSnapshot, string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stopShutdown := context.AfterFunc(shutdownReadOnlyCtx, cancel)
	defer stopShutdown()
	pythonSemaphore <- struct{}{}
	stdout, stderr, runErr := spawnPythonProcessWithEnvLimited(runCtx, script, []string{"--strict"}, nil, okxStrictPositionReadTimeout, nil,
		pythonOutputLimits{Stdout: okxStrictPositionMaxStdout, Stderr: okxStrictPositionMaxStderr})
	<-pythonSemaphore
	snap, err := parseOKXStrictPositionsOutput(stdout, runErr)
	return snap, string(stderr), err
}

func parseOKXStrictPositionsOutput(stdout []byte, runErr error) (okxStrictPositionSnapshot, error) {
	var env struct {
		Contract  string          `json:"contract"`
		Account   string          `json:"account"`
		Positions json.RawMessage `json:"positions"`
		Error     string          `json:"error"`
	}
	parseErr := json.Unmarshal(stdout, &env)
	switch {
	case parseErr == nil && env.Error != "":
		return okxStrictPositionSnapshot{}, fmt.Errorf("strict positions read failed: %s", env.Error)
	case runErr != nil:
		return okxStrictPositionSnapshot{}, fmt.Errorf("strict positions subprocess failed: %v", runErr)
	case parseErr != nil:
		return okxStrictPositionSnapshot{}, fmt.Errorf("parse strict positions output: %v (stdout: %s)", parseErr, string(stdout))
	}
	if env.Contract != okxStrictPositionsContract {
		return okxStrictPositionSnapshot{}, fmt.Errorf("strict positions output has contract %q, want %q (an older script cannot prove flat)", env.Contract, okxStrictPositionsContract)
	}
	if strings.TrimSpace(env.Account) == "" {
		return okxStrictPositionSnapshot{}, fmt.Errorf("strict positions output names no account")
	}
	if len(env.Positions) == 0 || strings.TrimSpace(string(env.Positions)) == "null" {
		return okxStrictPositionSnapshot{}, fmt.Errorf("strict positions output has no positions list")
	}
	var raws []json.RawMessage
	if err := json.Unmarshal(env.Positions, &raws); err != nil {
		return okxStrictPositionSnapshot{}, fmt.Errorf("strict positions output positions is not a list: %w", err)
	}
	snap := okxStrictPositionSnapshot{Account: env.Account, Rows: make([]okxStrictPositionRow, 0, len(raws))}
	seen := map[string]bool{}
	for i, raw := range raws {
		var row struct {
			InstID     *string `json:"inst_id"`
			InstType   *string `json:"inst_type"`
			PosSide    *string `json:"pos_side"`
			MarginMode *string `json:"margin_mode"`
			Pos        *string `json:"pos"`
		}
		if err := json.Unmarshal(raw, &row); err != nil {
			return okxStrictPositionSnapshot{}, fmt.Errorf("strict position row %d is malformed: %w", i, err)
		}
		if row.InstID == nil || row.InstType == nil || row.PosSide == nil || row.MarginMode == nil || row.Pos == nil {
			return okxStrictPositionSnapshot{}, fmt.Errorf("strict position row %d is missing a required field", i)
		}
		if *row.InstType != "SWAP" {
			return okxStrictPositionSnapshot{}, fmt.Errorf("strict position row %d has instrument type %q, want SWAP", i, *row.InstType)
		}
		coin, _, ok := strings.Cut(*row.InstID, "-")
		if !ok || coin == "" || !strings.HasSuffix(*row.InstID, "-SWAP") {
			return okxStrictPositionSnapshot{}, fmt.Errorf("strict position row %d has instrument %q, which is not a swap instrument", i, *row.InstID)
		}
		switch *row.PosSide {
		case "long", "short", "net":
		default:
			return okxStrictPositionSnapshot{}, fmt.Errorf("strict position row %d (%s) has position side %q", i, *row.InstID, *row.PosSide)
		}
		switch *row.MarginMode {
		case "cross", "isolated":
		default:
			return okxStrictPositionSnapshot{}, fmt.Errorf("strict position row %d (%s) has margin mode %q", i, *row.InstID, *row.MarginMode)
		}
		contracts, err := parseStrictVenueSize(*row.Pos)
		if err != nil {
			return okxStrictPositionSnapshot{}, fmt.Errorf("strict position row %d (%s) pos: %w", i, *row.InstID, err)
		}
		switch *row.PosSide {
		case "long":
			contracts = math.Abs(contracts)
		case "short":
			contracts = -math.Abs(contracts)
		}
		key := *row.InstID + "|" + *row.PosSide + "|" + *row.MarginMode
		if seen[key] {
			return okxStrictPositionSnapshot{}, fmt.Errorf("strict positions output has more than one %s %s %s row", *row.InstID, *row.PosSide, *row.MarginMode)
		}
		seen[key] = true
		snap.Rows = append(snap.Rows, okxStrictPositionRow{
			InstID: *row.InstID, Coin: coin, PosSide: *row.PosSide, MarginMode: *row.MarginMode, Contracts: contracts,
		})
	}
	return snap, nil
}

type OKXBalanceResult struct {
	Balance       float64 `json:"balance"`
	UnrealizedPnL float64 `json:"unrealized_pnl"`
	Platform      string  `json:"platform"`
	Timestamp     string  `json:"timestamp"`
	Error         string  `json:"error,omitempty"`
}

func RunOKXFetchBalance(script string) (*OKXBalanceResult, string, error) {
	stdout, stderr, runErr := RunPythonScript(script, nil)
	return parseOKXBalanceOutput(stdout, string(stderr), runErr)
}

func parseOKXBalanceOutput(stdout []byte, stderrStr string, runErr error) (*OKXBalanceResult, string, error) {
	var result OKXBalanceResult
	parseErr := json.Unmarshal(stdout, &result)

	switch {
	case runErr == nil && parseErr == nil && result.Error == "":
		return &result, stderrStr, nil

	case runErr == nil && parseErr == nil && result.Error != "":
		return &result, stderrStr, fmt.Errorf("fetch balance reported error despite exit 0: %s", result.Error)

	case parseErr == nil && result.Error != "":
		return &result, stderrStr, fmt.Errorf("fetch balance failed: %s", result.Error)

	case parseErr == nil && runErr != nil:
		return &result, stderrStr, fmt.Errorf("fetch balance subprocess exit %v with no error field (stderr: %s)", runErr, stderrStr)

	default:
		return nil, stderrStr, fmt.Errorf("parse balance output: %v (run err: %v, stdout: %s)", parseErr, runErr, string(stdout))
	}
}

type OKXBillsResult struct {
	Bills     []okxBillRecord `json:"bills"`
	Capped    bool            `json:"capped"`
	Platform  string          `json:"platform"`
	Timestamp string          `json:"timestamp"`
	Error     string          `json:"error,omitempty"`
}

func RunOKXFetchBills(script string, sinceMs int64) (*OKXBillsResult, string, error) {
	args := []string{fmt.Sprintf("--since-ms=%d", sinceMs)}
	stdout, stderr, runErr := RunPythonScript(script, args)
	return parseOKXBillsOutput(stdout, string(stderr), runErr)
}

func parseOKXBillsOutput(stdout []byte, stderrStr string, runErr error) (*OKXBillsResult, string, error) {
	var result OKXBillsResult
	parseErr := json.Unmarshal(stdout, &result)

	switch {
	case runErr == nil && parseErr == nil && result.Error == "":
		return &result, stderrStr, nil

	case runErr == nil && parseErr == nil && result.Error != "":
		return &result, stderrStr, fmt.Errorf("fetch bills reported error despite exit 0: %s", result.Error)

	case parseErr == nil && result.Error != "":
		return &result, stderrStr, fmt.Errorf("fetch bills failed: %s", result.Error)

	case parseErr == nil && runErr != nil:
		return &result, stderrStr, fmt.Errorf("fetch bills subprocess exit %v with no error field (stderr: %s)", runErr, stderrStr)

	default:
		return nil, stderrStr, fmt.Errorf("parse bills output: %v (run err: %v, stdout: %s)", parseErr, runErr, string(stdout))
	}
}

type RobinhoodCloseFill struct {
	AvgPx   float64 `json:"avg_px,omitempty"`
	TotalSz float64 `json:"total_sz,omitempty"`
	OID     string  `json:"oid,omitempty"`
	Fee     float64 `json:"fee,omitempty"`
}

type RobinhoodClose struct {
	Symbol       string              `json:"symbol"`
	HeldQty      float64             `json:"held_qty,omitempty"`
	AvailableQty float64             `json:"available_qty,omitempty"`
	Fill         *RobinhoodCloseFill `json:"fill,omitempty"`
	AlreadyFlat  bool                `json:"already_flat,omitempty"`
}

type RobinhoodCloseResult struct {
	Close             *RobinhoodClose        `json:"close"`
	OrderOutcome      string                 `json:"order_outcome,omitempty"`
	Order             RobinhoodOrderEvidence `json:"order"`
	RefID             string                 `json:"ref_id,omitempty"`
	RequestedQuantity float64                `json:"requested_quantity,omitempty"`
	Sizing            *RobinhoodSellSizing   `json:"sizing,omitempty"`
	SellPriceRaw      json.RawMessage        `json:"sell_price,omitempty"`
	AccountID         string                 `json:"account_id,omitempty"`
	Cancel            RobinhoodOrderCancel   `json:"cancel"`
	Platform          string                 `json:"platform"`
	Timestamp         string                 `json:"timestamp"`
	Error             string                 `json:"error,omitempty"`
	SellPrice         *RobinhoodSellPrice    `json:"-"`
	EchoProblems      []string               `json:"-"`
	RunErr            error                  `json:"-"`
	AskedQty          float64                `json:"-"`
	NoBook            bool                   `json:"-"`
}

func RunRobinhoodClose(script, symbol, refID string, quantity float64, expectedAccountID string) (*RobinhoodCloseResult, string, error) {
	if !(quantity > 0) || math.IsInf(quantity, 0) {
		return nil, "", fmt.Errorf("the close quantity %v is not a finite positive number; no order was sent", quantity)
	}
	if strings.TrimSpace(expectedAccountID) == "" {
		return nil, "", fmt.Errorf("the close has no expected Robinhood account id; no order was sent")
	}
	args := []string{
		fmt.Sprintf("--symbol=%s", symbol),
		"--mode=live",
		"--quantity=" + strconv.FormatFloat(quantity, 'f', -1, 64),
		fmt.Sprintf("--budget-ms=%d", robinhoodOrderBudgetMs()),
	}
	if refID != "" {
		args = append(args, "--ref-id="+refID)
	}
	args = append(args, "--expected-account-id="+expectedAccountID)
	stdout, stderr, runErr := runPythonSideEffectWithTimeout(script, args, robinhoodOrderScriptTimeout)
	if isVenueWriteRefused(runErr) {
		return nil, "", runErr
	}
	result, stderrStr, err := parseRobinhoodCloseOutput(stdout, string(stderr), runErr)
	if result != nil {
		result.RunErr = runErr
	}
	return result, stderrStr, err
}

func parseRobinhoodCloseOutput(stdout []byte, stderrStr string, runErr error) (*RobinhoodCloseResult, string, error) {
	var result RobinhoodCloseResult
	parseErr := json.Unmarshal(stdout, &result)
	if parseErr == nil {
		_, result.SellPrice, result.EchoProblems = decodeRobinhoodPricingEchoes(nil, result.SellPriceRaw)
	}
	var timeoutErr *pythonScriptTimeoutError

	switch {
	case errors.As(runErr, &timeoutErr):
		return nil, stderrStr, fmt.Errorf("close script killed: %w (stderr: %s)", runErr, stderrStr)

	case runErr == nil && parseErr == nil && result.Error == "":
		return &result, stderrStr, nil

	case runErr == nil && parseErr == nil && result.Error != "":
		return &result, stderrStr, fmt.Errorf("close reported error despite exit 0: %s", result.Error)

	case parseErr == nil && result.Error != "":
		return &result, stderrStr, fmt.Errorf("close failed: %s", result.Error)

	case parseErr == nil && runErr != nil:
		return &result, stderrStr, fmt.Errorf("close subprocess exit %v with no error field (stderr: %s)", runErr, stderrStr)

	default:
		return nil, stderrStr, fmt.Errorf("parse close output: %v (run err: %v, stdout: %s)", parseErr, runErr, string(stdout))
	}
}

func robinhoodCloseAsOrderResult(res *RobinhoodCloseResult) *RobinhoodExecuteResult {
	if res == nil {
		return nil
	}
	out := &RobinhoodExecuteResult{
		OrderOutcome:      res.OrderOutcome,
		Order:             res.Order,
		RefID:             res.RefID,
		RequestedQuantity: res.RequestedQuantity,
		Sizing:            res.Sizing,
		AccountID:         res.AccountID,
		Cancel:            res.Cancel,
		Platform:          res.Platform,
		Timestamp:         res.Timestamp,
		Error:             res.Error,
		SellPrice:         res.SellPrice,
		EchoProblems:      res.EchoProblems,
	}
	if res.Close != nil {
		out.Execution = &RobinhoodExecution{Action: "sell", Symbol: res.Close.Symbol, Quantity: res.RequestedQuantity}
		if f := res.Close.Fill; f != nil && (f.AvgPx != 0 || f.TotalSz != 0 || f.OID != "" || f.Fee != 0) {
			out.Execution.Fill = &RobinhoodFill{AvgPx: f.AvgPx, Quantity: f.TotalSz, OID: f.OID, Fee: f.Fee}
		}
	}
	return out
}

type RobinhoodPositionsResult struct {
	Positions []RobinhoodPositionJSON `json:"positions"`
	AccountID string                  `json:"account_id"`
	Platform  string                  `json:"platform"`
	Timestamp string                  `json:"timestamp"`
	Error     string                  `json:"error,omitempty"`
}

type RobinhoodPositionJSON struct {
	Coin     string  `json:"coin"`
	Size     float64 `json:"size"`
	AvgPrice float64 `json:"avg_price"`
}

func RunRobinhoodFetchPositions(script string) (*RobinhoodPositionsResult, string, error) {
	stdout, stderr, runErr := RunPythonScript(script, nil)
	return parseRobinhoodPositionsOutput(stdout, string(stderr), runErr)
}

func parseRobinhoodPositionsOutput(stdout []byte, stderrStr string, runErr error) (*RobinhoodPositionsResult, string, error) {
	var result RobinhoodPositionsResult
	parseErr := json.Unmarshal(stdout, &result)

	switch {
	case runErr == nil && parseErr == nil && result.Error == "":
		return &result, stderrStr, nil

	case runErr == nil && parseErr == nil && result.Error != "":
		return &result, stderrStr, fmt.Errorf("fetch positions reported error despite exit 0: %s", result.Error)

	case parseErr == nil && result.Error != "":
		return &result, stderrStr, fmt.Errorf("fetch positions failed: %s", result.Error)

	case parseErr == nil && runErr != nil:
		return &result, stderrStr, fmt.Errorf("fetch positions subprocess exit %v with no error field (stderr: %s)", runErr, stderrStr)

	default:
		return nil, stderrStr, fmt.Errorf("parse positions output: %v (run err: %v, stdout: %s)", parseErr, runErr, string(stdout))
	}
}

func FetchPrices(symbols []string) (map[string]float64, error) {
	return currentBinanceUSReadSelection().FetchPrices(symbols, venueRequestTrading)
}

func fetchPricesPython(symbols []string) (map[string]float64, string, error) {
	stdout, stderr, err := RunPythonScript("shared_scripts/check_price.py", symbols)
	if err != nil {
		return nil, string(stderr), fmt.Errorf("price fetch error: %w (stderr: %s)", err, string(stderr))
	}

	var prices map[string]float64
	if err := json.Unmarshal(stdout, &prices); err != nil {
		return nil, string(stderr), fmt.Errorf("parse prices: %w (stdout: %s)", err, string(stdout))
	}
	return prices, string(stderr), nil
}

const FuturesMarkModePaperFallback = "paper_fallback"

func FetchFuturesMarks(symbols []string) (map[string]float64, string, error) {
	if len(symbols) == 0 {
		return map[string]float64{}, "", nil
	}
	stdout, stderr, err := RunPythonScript("shared_scripts/fetch_futures_marks.py", symbols)
	if err != nil {
		return nil, "", fmt.Errorf("futures marks fetch error: %w (stderr: %s)", err, string(stderr))
	}

	var raw map[string]interface{}
	if err := json.Unmarshal(stdout, &raw); err != nil {
		return nil, "", fmt.Errorf("parse futures marks: %w (stdout: %s)", err, string(stdout))
	}

	marks := make(map[string]float64, len(raw))
	mode := ""
	for k, v := range raw {
		if k == "_mode" {
			if s, ok := v.(string); ok {
				mode = s
			}
			continue
		}
		if f, ok := v.(float64); ok {
			marks[k] = f
		}
	}
	return marks, mode, nil
}
