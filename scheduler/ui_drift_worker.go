package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	driftExportRetryMaxAttempts = 4
	driftExportRetryPoll        = 250 * time.Millisecond
	driftExportRetryTimeout     = 30 * time.Second
	driftDefaultChildTimeout    = 180 * time.Second
	driftFailureDetailMaxRunes  = 240
	driftEngineSwitchReason     = "engine_switch_moved_start"
)

type driftWorkerDeps struct {
	StateMu      *sync.RWMutex
	StrategiesMu *sync.RWMutex
	Config       func() *Config
	Store        *StateStore
	Journal      *settingsJournal
	Manager      *driftRunManager
	Limits       ledgerViewLimits
	Clock        func() time.Time
	ScriptPath   string
	ChildTimeout time.Duration
	SchedulerBin string
}

type driftChildStdout struct {
	Status string `json:"status"`
	File   string `json:"file"`
	SHA256 string `json:"sha256"`
	Error  string `json:"error,omitempty"`
}

type driftPlanCandidate struct {
	Start string `json:"start"`
	End   string `json:"end"`
}

type driftPlanOutput struct {
	SchemaVersion int                     `json:"schema_version"`
	StrategyID    string                  `json:"strategy_id"`
	Partition     string                  `json:"partition"`
	Mode          string                  `json:"mode"`
	Coin          string                  `json:"coin"`
	Interval      string                  `json:"interval"`
	Cutoff        string                  `json:"cutoff"`
	Status        string                  `json:"status"`
	Verdict       string                  `json:"verdict"`
	ReasonCodes   []string                `json:"reason_codes"`
	Reasons       []driftReason           `json:"reasons"`
	Coverage      map[string]any          `json:"coverage"`
	Candidates    []driftPlanCandidate    `json:"candidates"`
	MarketRequest *driftPlanMarketRequest `json:"market_request"`
	FrozenMatch   *driftPlanFrozenMatch   `json:"frozen_match"`
	FrozenStatus  string                  `json:"frozen_status"`
	FrozenDetail  string                  `json:"frozen_detail"`
}

type driftCompareOutput struct {
	SchemaVersion int                     `json:"schema_version"`
	StrategyID    string                  `json:"strategy_id"`
	Partition     string                  `json:"partition"`
	Verdict       string                  `json:"verdict"`
	Mode          string                  `json:"mode"`
	Approximate   bool                    `json:"approximate"`
	ReasonCodes   []string                `json:"reason_codes"`
	Reasons       []driftReason           `json:"reasons"`
	Interval      *driftIntervalResult    `json:"interval"`
	Coverage      map[string]any          `json:"coverage"`
	Market        *driftMarketSummary     `json:"market"`
	Summary       *driftComparisonSummary `json:"summary"`
	Report        *driftReportRef         `json:"report"`
}

type driftStrategyJobDoc struct {
	SchemaVersion       int                            `json:"schema_version"`
	StrategyID          string                         `json:"strategy_id"`
	Partition           string                         `json:"partition"`
	Mode                string                         `json:"mode"`
	Interval            driftIntervalSpec              `json:"interval"`
	Cutoff              string                         `json:"cutoff"`
	WarmupBars          int                            `json:"warmup_bars"`
	MaxWindowBars       int                            `json:"max_window_bars"`
	MaxIntervalAttempts int                            `json:"max_interval_attempts"`
	Tolerances          *BacktestDriftTolerancesConfig `json:"tolerances"`
	Export              driftPlanFileRef               `json:"export"`
	MarketSource        string                         `json:"market_source"`
}

func resolveDriftScriptPath(explicit string) string {
	if explicit != "" {
		return explicit
	}
	candidates := []string{
		filepath.Join("backtest", "ledger_drift_run.py"),
		filepath.Join("..", "backtest", "ledger_drift_run.py"),
	}
	for _, c := range candidates {
		if abs, err := filepath.Abs(c); err == nil {
			if info, statErr := os.Stat(abs); statErr == nil && info.Mode().IsRegular() {
				return abs
			}
		}
	}
	return filepath.Join("backtest", "ledger_drift_run.py")
}

func makeDriftWorkerRunner(deps driftWorkerDeps) driftRunRunner {
	return func(ctx context.Context, job driftRunJob) (*driftRunSummary, error) {
		return executeDriftRun(job.Lease.context(ctx), deps, job)
	}
}

func executeDriftRun(ctx context.Context, deps driftWorkerDeps, job driftRunJob) (*driftRunSummary, error) {
	nowFn := deps.Clock
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	mgr := deps.Manager
	if mgr == nil || mgr.root == nil {
		return nil, errors.New("drift manager root is unavailable")
	}

	results := make([]driftStrategyResult, len(job.Spec.Targets))
	for i, tgt := range job.Spec.Targets {
		res := driftStrategyResult{
			Index:       tgt.Index,
			StrategyID:  tgt.StrategyID,
			Partition:   tgt.Partition,
			Status:      string(driftRunQueued),
			Verdict:     string(driftRunQueued),
			Mode:        job.Spec.Mode,
			Approximate: job.Spec.Mode == "approximate",
		}
		if tgt.UnsupportedCode != "" {
			doneAt := nowFn()
			res.Status = "completed"
			res.Verdict = "unsupported"
			res.ReasonCodes = []string{tgt.UnsupportedCode}
			res.Reasons = []driftReason{{Code: tgt.UnsupportedCode, Detail: tgt.UnsupportedDetail}}
			res.CompletedAt = &doneAt
		}
		results[i] = res
	}

	summary := &driftRunSummary{
		SchemaVersion: driftRunSchemaVersion,
		RunID:         job.ID,
		Partition:     job.Spec.Partition,
		Mode:          job.Spec.Mode,
		Status:        driftRunRunning,
		Strategies:    results,
	}
	mgr.publishProgress(job.ID, summary)

	cache := newDriftRunMarketCache()
	for i, tgt := range job.Spec.Targets {
		if tgt.UnsupportedCode != "" {
			continue
		}
		if ctx.Err() != nil {
			markRemainingDriftStrategies(summary.Strategies[i:], ctx.Err(), nowFn())
			break
		}
		summary.Strategies[i].Status = string(driftRunRunning)
		summary.Strategies[i].Verdict = string(driftRunRunning)
		mgr.publishProgress(job.ID, summary)

		res := executeDriftStrategy(ctx, deps, job, tgt, cache, nowFn)
		summary.Strategies[i] = res
		mgr.publishProgress(job.ID, summary)
	}

	return summary, nil
}

func markRemainingDriftStrategies(rem []driftStrategyResult, ctxErr error, now time.Time) {
	state := string(driftRunCancelled)
	if errors.Is(ctxErr, context.DeadlineExceeded) {
		state = string(driftRunInterrupted)
	}
	for i := range rem {
		if rem[i].Verdict == string(driftRunQueued) || rem[i].Verdict == string(driftRunRunning) {
			rem[i].Status = state
			rem[i].Verdict = state
			rem[i].CompletedAt = &now
		}
	}
}

func executeDriftStrategy(
	ctx context.Context,
	deps driftWorkerDeps,
	job driftRunJob,
	tgt driftStrategyTarget,
	cache *driftRunMarketCache,
	nowFn func() time.Time,
) driftStrategyResult {
	mgr := deps.Manager
	res := driftStrategyResult{
		Index:       tgt.Index,
		StrategyID:  tgt.StrategyID,
		Partition:   tgt.Partition,
		Status:      "completed",
		Mode:        job.Spec.Mode,
		Approximate: job.Spec.Mode == "approximate",
	}
	finish := func(verdict string, codes []string, reasons []driftReason, errMsg string) driftStrategyResult {
		done := nowFn()
		res.Verdict = verdict
		res.ReasonCodes = codes
		res.Reasons = reasons
		res.Error = redactAndTruncateDriftDetail(errMsg)
		res.CompletedAt = &done
		return res
	}

	stratRelDir := filepath.Join(job.ID, tgt.DirName)
	if err := mgr.root.MkdirAll(stratRelDir, 0o700); err != nil {
		return finish("failed", []string{"artifact_dir_failed"}, []driftReason{{Code: "artifact_dir_failed", Detail: redactAndTruncateDriftDetail(err.Error())}}, err.Error())
	}
	stratRoot, err := mgr.root.OpenRoot(stratRelDir)
	if err != nil {
		return finish("failed", []string{"artifact_dir_failed"}, []driftReason{{Code: "artifact_dir_failed", Detail: redactAndTruncateDriftDetail(err.Error())}}, err.Error())
	}
	defer stratRoot.Close()

	absStratDir := filepath.Join(mgr.rootDir, stratRelDir)
	workRelDir := filepath.Join(job.ID, driftRunWorkDir, tgt.DirName)
	if err := mgr.root.MkdirAll(workRelDir, 0o700); err != nil {
		return finish("failed", []string{"work_dir_failed"}, []driftReason{{Code: "work_dir_failed", Detail: redactAndTruncateDriftDetail(err.Error())}}, err.Error())
	}
	absWorkDir := filepath.Join(mgr.rootDir, workRelDir)
	defer func() { _ = mgr.root.RemoveAll(workRelDir) }()

	// Phase A: bounded in-process export (short lock capture, lock-free read & publish).
	part := RiskPartition{Scope: job.Spec.Scope, Source: job.Spec.PaperSource}
	built, err := exportDriftStrategyWithRetry(ctx, deps, part, tgt.StrategyID, stratRoot, absStratDir, nowFn)
	if err != nil {
		if ctx.Err() != nil {
			return finish(string(driftRunCancelled), []string{"cancelled"}, nil, "")
		}
		detail := redactAndTruncateDriftDetail(err.Error())
		return finish("failed", []string{"export_failed"}, []driftReason{{Code: "export_failed", Detail: detail}}, detail)
	}

	// Phase B: write job.json and invoke Python plan child.
	jobDoc := driftStrategyJobDoc{
		SchemaVersion:       driftRunSchemaVersion,
		StrategyID:          tgt.StrategyID,
		Partition:           tgt.Partition,
		Mode:                job.Spec.Mode,
		Interval:            job.Spec.Interval,
		Cutoff:              job.Spec.Cutoff.UTC().Format(time.RFC3339Nano),
		WarmupBars:          job.Spec.WarmupBars,
		MaxWindowBars:       job.Spec.MaxWindowBars,
		MaxIntervalAttempts: job.Spec.MaxIntervalAttempts,
		Tolerances:          job.Spec.Tolerances,
		Export: driftPlanFileRef{
			Path:   driftStrategyExportFile,
			SHA256: built.SHA256,
		},
		MarketSource: job.Spec.MarketSource,
	}
	// Backtest script reads export.file (not path); marshal with exact contract keys.
	jobPayload := map[string]any{
		"schema_version":        jobDoc.SchemaVersion,
		"strategy_id":           jobDoc.StrategyID,
		"partition":             jobDoc.Partition,
		"mode":                  jobDoc.Mode,
		"interval":              jobDoc.Interval,
		"cutoff":                jobDoc.Cutoff,
		"warmup_bars":           jobDoc.WarmupBars,
		"max_window_bars":       jobDoc.MaxWindowBars,
		"max_interval_attempts": jobDoc.MaxIntervalAttempts,
		"tolerances":            jobDoc.Tolerances,
		"export": map[string]string{
			"file":   driftStrategyExportFile,
			"sha256": built.SHA256,
		},
		"market_source": jobDoc.MarketSource,
	}
	if err := mgr.writeJSONAtomic(filepath.Join(stratRelDir, driftStrategyJobFile), jobPayload); err != nil {
		return finish("failed", []string{"job_write_failed"}, []driftReason{{Code: "job_write_failed", Detail: redactAndTruncateDriftDetail(err.Error())}}, err.Error())
	}

	scriptPath := resolveDriftScriptPath(deps.ScriptPath)
	childTimeout := deps.ChildTimeout
	if childTimeout <= 0 {
		childTimeout = driftDefaultChildTimeout
	}

	schedulerBin := deps.SchedulerBin
	if schedulerBin == "" {
		if exe, err := tuningSchedulerExecutable(); err == nil {
			schedulerBin = exe
		}
	}

	planArgs := []string{"plan", "--strategy-dir", absStratDir}
	if job.Spec.FrozenInputsDir != "" {
		planArgs = append(planArgs, "--frozen-dir", job.Spec.FrozenInputsDir)
	}
	planBytes, err := runDriftPythonChild(ctx, childTimeout, scriptPath, planArgs, absWorkDir, schedulerBin, stratRoot, driftStrategyPlanFile)
	if err != nil {
		if ctx.Err() != nil {
			return finish(string(driftRunCancelled), []string{"cancelled"}, nil, "")
		}
		detail := redactAndTruncateDriftDetail(err.Error())
		return finish("failed", []string{"plan_failed"}, []driftReason{{Code: "plan_failed", Detail: detail}}, detail)
	}
	var planOut driftPlanOutput
	if err := json.Unmarshal(planBytes, &planOut); err != nil {
		detail := redactAndTruncateDriftDetail(err.Error())
		return finish("failed", []string{"plan_decode_failed"}, []driftReason{{Code: "plan_decode_failed", Detail: detail}}, detail)
	}
	if planOut.SchemaVersion != driftRunSchemaVersion || planOut.StrategyID != tgt.StrategyID || planOut.Partition != tgt.Partition {
		return finish("failed", []string{"plan_identity_mismatch"}, []driftReason{{Code: "plan_identity_mismatch", Detail: "plan.json identity does not match requested strategy or partition"}}, "plan identity mismatch")
	}

	res.Coverage = planOut.Coverage
	res.Interval = &driftIntervalResult{
		Kind:           job.Spec.Interval.Kind,
		Start:          job.Spec.Interval.Start,
		End:            job.Spec.Interval.End,
		StartInclusive: true,
		EndInclusive:   false,
		Cutoff:         planOut.Cutoff,
	}
	if planOut.Status != "ready" || planOut.MarketRequest == nil {
		verdict := planOut.Verdict
		if verdict == "" {
			verdict = "refused"
		}
		return finish(verdict, planOut.ReasonCodes, planOut.Reasons, "")
	}
	if note := driftPlanSwitchReason(planOut); note != nil {
		if len(planOut.Candidates) > 0 {
			res.Interval.Start, res.Interval.End = planOut.Candidates[0].Start, planOut.Candidates[0].End
		}
		finishRun := finish
		finish = func(verdict string, codes []string, reasons []driftReason, errMsg string) driftStrategyResult {
			return finishRun(verdict, append(codes, note.Code), append(reasons, *note), errMsg)
		}
	}

	// Phase C: stage market inputs (frozen manifest, per-run reuse, or budgeted venue acquire).
	if err := stageDriftMarket(
		ctx,
		mgr.root,
		stratRelDir,
		*planOut.MarketRequest,
		planOut.FrozenMatch,
		planOut.FrozenStatus,
		planOut.FrozenDetail,
		job.Spec.MarketSource,
		mgr.getVenueBudget(),
		cache,
		nowFn(),
	); err != nil {
		if ctx.Err() != nil {
			return finish(string(driftRunCancelled), []string{"cancelled"}, nil, "")
		}
		if ve, ok := isDriftVenueError(err); ok {
			detail := redactAndTruncateDriftDetail(ve.Detail)
			return finish("refused", []string{ve.Code}, []driftReason{{Code: ve.Code, Detail: detail}}, "")
		}
		detail := redactAndTruncateDriftDetail(err.Error())
		return finish("failed", []string{"market_acquisition_failed"}, []driftReason{{Code: "market_acquisition_failed", Detail: detail}}, detail)
	}

	// Phase D: invoke Python compare child and validate result.json + report hash.
	cmpArgs := []string{"compare", "--strategy-dir", absStratDir}
	resBytes, err := runDriftPythonChild(ctx, childTimeout, scriptPath, cmpArgs, absWorkDir, schedulerBin, stratRoot, driftStrategyResultFile)
	if err != nil {
		if ctx.Err() != nil {
			return finish(string(driftRunCancelled), []string{"cancelled"}, nil, "")
		}
		detail := redactAndTruncateDriftDetail(err.Error())
		return finish("failed", []string{"compare_failed"}, []driftReason{{Code: "compare_failed", Detail: detail}}, detail)
	}
	var cmpOut driftCompareOutput
	if err := json.Unmarshal(resBytes, &cmpOut); err != nil {
		detail := redactAndTruncateDriftDetail(err.Error())
		return finish("failed", []string{"result_decode_failed"}, []driftReason{{Code: "result_decode_failed", Detail: detail}}, detail)
	}
	if cmpOut.SchemaVersion != driftRunSchemaVersion || cmpOut.StrategyID != tgt.StrategyID || cmpOut.Partition != tgt.Partition {
		return finish("failed", []string{"result_identity_mismatch"}, []driftReason{{Code: "result_identity_mismatch", Detail: "result.json identity does not match requested strategy or partition"}}, "result identity mismatch")
	}
	if cmpOut.Report != nil {
		if !driftReportFilenameRe.MatchString(cmpOut.Report.File) {
			return finish("failed", []string{"report_integrity_failed"}, []driftReason{{Code: "report_integrity_failed", Detail: "invalid report filename"}}, "invalid report filename")
		}
		repBytes, rerr := stratRoot.ReadFile(cmpOut.Report.File)
		if rerr != nil {
			return finish("failed", []string{"report_integrity_failed"}, []driftReason{{Code: "report_integrity_failed", Detail: "cannot read report file"}}, rerr.Error())
		}
		repSum := sha256.Sum256(repBytes)
		if hex.EncodeToString(repSum[:]) != cmpOut.Report.SHA256 {
			return finish("failed", []string{"report_integrity_failed"}, []driftReason{{Code: "report_integrity_failed", Detail: "report sha256 mismatch"}}, "report sha256 mismatch")
		}
	}

	done := nowFn()
	res.Verdict = cmpOut.Verdict
	res.Mode = cmpOut.Mode
	res.Approximate = cmpOut.Approximate
	res.ReasonCodes = cmpOut.ReasonCodes
	res.Reasons = cmpOut.Reasons
	res.Interval = cmpOut.Interval
	res.Coverage = cmpOut.Coverage
	res.Market = cmpOut.Market
	res.Summary = cmpOut.Summary
	res.Report = cmpOut.Report
	res.CompletedAt = &done
	return res
}

func driftPlanSwitchReason(plan driftPlanOutput) *driftReason {
	for i := range plan.Reasons {
		if plan.Reasons[i].Code == driftEngineSwitchReason {
			return &plan.Reasons[i]
		}
	}
	return nil
}

func exportDriftStrategyWithRetry(
	ctx context.Context,
	deps driftWorkerDeps,
	part RiskPartition,
	strategyID string,
	stratRoot *os.Root,
	absStratDir string,
	nowFn func() time.Time,
) (ledgerInProcessBuild, error) {
	if deps.Store == nil || deps.Config == nil {
		return ledgerInProcessBuild{}, errors.New("in-process export dependencies are not configured")
	}
	deadline := time.Now().Add(driftExportRetryTimeout)
	var lastErr error
	for attempt := 0; attempt < driftExportRetryMaxAttempts; attempt++ {
		if ctx.Err() != nil {
			return ledgerInProcessBuild{}, ctx.Err()
		}
		deps.Journal.writePending(ctx, strategyID)
		// Lock order: StateMu (mu) -> StrategiesMu. Never hold locks across SQLite or disk I/O.
		if deps.StateMu != nil {
			deps.StateMu.RLock()
		}
		if deps.StrategiesMu != nil {
			deps.StrategiesMu.RLock()
		}
		cfg := deps.Config()
		sel, selErr := selectLedgerInProcess(cfg, deps.Store.ident, part, strategyID)
		var cand settingsJournalCandidate
		if selErr == nil && deps.Journal != nil {
			cand = deps.Journal.exportCandidate(sel.Strategy.ID)
		}
		if deps.StrategiesMu != nil {
			deps.StrategiesMu.RUnlock()
		}
		if deps.StateMu != nil {
			deps.StateMu.RUnlock()
		}
		if selErr != nil {
			return ledgerInProcessBuild{}, selErr
		}

		built, err := buildLedgerInProcess(ctx, ledgerInProcessBuildRequest{
			Store:     deps.Store,
			Journal:   deps.Journal,
			Selection: sel,
			Candidate: cand,
			Partition: part,
			Limits:    deps.Limits,
			Clock:     nowFn,
		})
		if err == nil {
			err = publishLedgerInRunDir(stratRoot, absStratDir, driftStrategyExportFile, built)
		}
		if err == nil {
			return built, nil
		}
		lastErr = err
		if !errors.Is(err, errLedgerViewRace) && !errors.Is(err, errLedgerViewBusy) {
			return ledgerInProcessBuild{}, err
		}
		if attempt+1 >= driftExportRetryMaxAttempts || time.Now().After(deadline) {
			break
		}
		timer := time.NewTimer(driftExportRetryPoll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ledgerInProcessBuild{}, ctx.Err()
		case <-timer.C:
		}
	}
	return ledgerInProcessBuild{}, lastErr
}

func runDriftPythonChild(
	ctx context.Context,
	timeout time.Duration,
	scriptPath string,
	args []string,
	workDir string,
	schedulerBin string,
	stratRoot *os.Root,
	expectedFile string,
) ([]byte, error) {
	for _, sub := range []string{"tmp", "pycache", "cache", "home"} {
		if err := os.MkdirAll(filepath.Join(workDir, sub), 0o700); err != nil {
			return nil, fmt.Errorf("prepare drift child workdir %s: %w", sub, err)
		}
	}
	stdout, stderr, err := spawnPythonProcessAllowlisted(
		ctx,
		scriptPath,
		args,
		nil,
		timeout,
		pythonAllowlistEnv{WorkDir: workDir, SchedulerBin: schedulerBin},
		pythonOutputLimits{Stdout: 256 << 10, Stderr: 512 << 10},
	)
	if err != nil {
		msg := strings.TrimSpace(string(stderr))
		if msg == "" {
			msg = strings.TrimSpace(string(stdout))
		}
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("drift child failed: %s", redactAndTruncateDriftDetail(msg))
	}
	var out driftChildStdout
	if err := json.Unmarshal(bytesTrimSpace(stdout), &out); err != nil {
		return nil, fmt.Errorf("invalid drift child stdout JSON: %v", err)
	}
	if out.Status != "ok" || out.File != expectedFile || out.SHA256 == "" {
		return nil, fmt.Errorf("unexpected drift child output status=%q file=%q err=%q", out.Status, out.File, redactAndTruncateDriftDetail(out.Error))
	}
	data, err := stratRoot.ReadFile(expectedFile)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", expectedFile, err)
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != out.SHA256 {
		return nil, fmt.Errorf("%s sha256 mismatch between file and child stdout", expectedFile)
	}
	return data, nil
}

func bytesTrimSpace(b []byte) []byte {
	return []byte(strings.TrimSpace(string(b)))
}

func redactAndTruncateDriftDetail(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	s = processEgress.redact(s)
	runes := []rune(s)
	if len(runes) > driftFailureDetailMaxRunes {
		return string(runes[:driftFailureDetailMaxRunes-3]) + "..."
	}
	return s
}
