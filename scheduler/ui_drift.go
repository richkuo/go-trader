package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// driftAtomicWriteHook is an optional test-only hook invoked inside
// writeDriftBytesAtomic before persisting bytes, used to verify non-blocking
// status snapshots and cancel/queue concurrency while disk writes are in flight.
var driftAtomicWriteHook atomic.Pointer[func(relPath string)]

const (
	driftRunSchemaVersion    = 1
	driftRunQueueCap         = 8
	driftMaxStrategiesPerRun = 16
	driftMaxWindowBars       = 5000
	driftMaxIntervalAttempts = 4
	driftStopTimeout         = 5 * time.Second

	driftRunRecordFile  = "run.json"
	driftRunSpecFile    = "spec.json"
	driftRunSummaryFile = "summary.json"
	driftRunWorkDir     = "work"

	driftStrategyJobFile    = "job.json"
	driftStrategyExportFile = "export.json"
	driftStrategyPlanFile   = "plan.json"
	driftStrategyResultFile = "result.json"
)

type driftRunStatus string

const (
	driftRunQueued      driftRunStatus = "queued"
	driftRunRunning     driftRunStatus = "running"
	driftRunCompleted   driftRunStatus = "completed"
	driftRunFailed      driftRunStatus = "failed"
	driftRunInterrupted driftRunStatus = "interrupted"
	driftRunCancelled   driftRunStatus = "cancelled"
)

var (
	errDriftQueueFull         = errors.New("backtest drift run queue is full")
	errDriftTooManyStrategies = fmt.Errorf("backtest drift run exceeds maximum of %d strategies", driftMaxStrategiesPerRun)
	errDriftRunNotFound       = errors.New("backtest drift run not found")
	errDriftReportNotFound    = errors.New("backtest drift report not found")
	errDriftNotCancellable    = errors.New("backtest drift run is already terminal")

	driftReportFilenameRe = regexp.MustCompile(`^report_[0-9]+\.json$`)
)

type driftIntervalSpec struct {
	Kind  string `json:"kind"` // "auto" or "explicit"
	Start string `json:"start,omitempty"`
	End   string `json:"end,omitempty"`
}

type driftStrategyTarget struct {
	Index             int    `json:"index"`
	DirName           string `json:"dir_name"`
	StrategyID        string `json:"strategy_id"`
	Partition         string `json:"partition"`
	Platform          string `json:"platform"`
	Type              string `json:"type"`
	UnsupportedCode   string `json:"unsupported_code,omitempty"`
	UnsupportedDetail string `json:"unsupported_detail,omitempty"`
}

type driftRunSpec struct {
	SchemaVersion       int                            `json:"schema_version"`
	Partition           string                         `json:"partition"`
	Scope               PortfolioScope                 `json:"scope"`
	PaperSource         string                         `json:"paper_source,omitempty"`
	StrategyIDs         []string                       `json:"strategy_ids"`
	Targets             []driftStrategyTarget          `json:"targets"`
	Mode                string                         `json:"mode"`          // "strict" or "approximate"
	MarketSource        string                         `json:"market_source"` // "auto", "frozen", or "venue"
	Interval            driftIntervalSpec              `json:"interval"`
	Cutoff              time.Time                      `json:"cutoff"`
	WarmupBars          int                            `json:"warmup_bars"`
	MaxWindowBars       int                            `json:"max_window_bars"`
	MaxIntervalAttempts int                            `json:"max_interval_attempts"`
	Tolerances          *BacktestDriftTolerancesConfig `json:"tolerances,omitempty"`
	FrozenInputsDir     string                         `json:"frozen_inputs_dir,omitempty"`
}

type driftReason struct {
	Code   string `json:"code"`
	Detail string `json:"detail,omitempty"`
}

type driftAttemptSummary struct {
	Index         int      `json:"index"`
	Start         string   `json:"start"`
	End           string   `json:"end"`
	Outcome       string   `json:"outcome"`
	StrictSuccess bool     `json:"strict_success"`
	Label         string   `json:"label,omitempty"`
	RefusalCodes  []string `json:"refusal_codes,omitempty"`
	ReportFile    string   `json:"report_file,omitempty"`
	ReportSHA256  string   `json:"report_sha256,omitempty"`
	ReportBytes   int64    `json:"report_bytes,omitempty"`
}

type driftIntervalResult struct {
	Kind           string                `json:"kind"`
	Start          string                `json:"start,omitempty"`
	End            string                `json:"end,omitempty"`
	StartInclusive bool                  `json:"start_inclusive"`
	EndInclusive   bool                  `json:"end_inclusive"`
	Cutoff         string                `json:"cutoff,omitempty"`
	Attempts       []driftAttemptSummary `json:"attempts,omitempty"`
}

type driftMarketSummary struct {
	Source          string         `json:"source,omitempty"`
	Interval        string         `json:"interval,omitempty"`
	WarmupBars      int            `json:"warmup_bars,omitempty"`
	Bars            int            `json:"bars,omitempty"`
	ManifestSHA256  string         `json:"manifest_sha256,omitempty"`
	CandlesSHA256   string         `json:"candles_sha256,omitempty"`
	FundingSHA256   string         `json:"funding_sha256,omitempty"`
	VenueMetaSHA256 string         `json:"venue_meta_sha256,omitempty"`
	Requests        int            `json:"requests,omitempty"`
	Weight          int            `json:"weight,omitempty"`
	Costs           map[string]any `json:"costs,omitempty"`
}

type driftComparisonSummary struct {
	ComparisonOutcome           string   `json:"comparison_outcome,omitempty"`
	StrictSuccess               bool     `json:"strict_success"`
	Label                       string   `json:"label,omitempty"`
	SummaryComplete             bool     `json:"summary_complete"`
	NetDriftBpsOfNotional       *float64 `json:"net_drift_bps_of_notional"`
	NetDifferenceUSD            *float64 `json:"net_difference_usd,omitempty"`
	MatchRate                   *float64 `json:"match_rate,omitempty"`
	Matched                     *int     `json:"matched,omitempty"`
	BookedPositions             *int     `json:"booked_positions,omitempty"`
	SimulatedPositions          *int     `json:"simulated_positions,omitempty"`
	SimulatedOpeningNotionalUSD *float64 `json:"simulated_opening_notional_usd,omitempty"`
}

type driftReportRef struct {
	Index  int    `json:"index"`
	File   string `json:"file"`
	SHA256 string `json:"sha256"`
	Bytes  int64  `json:"bytes"`
}

type driftStrategyResult struct {
	Index       int                     `json:"index"`
	StrategyID  string                  `json:"strategy_id"`
	Partition   string                  `json:"partition"`
	Status      string                  `json:"status"`
	Verdict     string                  `json:"verdict"`
	Mode        string                  `json:"mode"`
	Approximate bool                    `json:"approximate"`
	ReasonCodes []string                `json:"reason_codes,omitempty"`
	Reasons     []driftReason           `json:"reasons,omitempty"`
	Interval    *driftIntervalResult    `json:"interval,omitempty"`
	Coverage    map[string]any          `json:"coverage,omitempty"`
	Market      *driftMarketSummary     `json:"market,omitempty"`
	Summary     *driftComparisonSummary `json:"summary,omitempty"`
	Report      *driftReportRef         `json:"report,omitempty"`
	CompletedAt *time.Time              `json:"completed_at,omitempty"`
	Error       string                  `json:"error,omitempty"`
}

type driftRunStrategyHeadline struct {
	Index                 int      `json:"index"`
	StrategyID            string   `json:"strategy_id"`
	Verdict               string   `json:"verdict"`
	Mode                  string   `json:"mode"`
	Approximate           bool     `json:"approximate"`
	NetDriftBpsOfNotional *float64 `json:"net_drift_bps_of_notional"`
	ReasonCodes           []string `json:"reason_codes,omitempty"`
	HasReport             bool     `json:"has_report"`
}

type driftRunSummary struct {
	SchemaVersion int                   `json:"schema_version"`
	RunID         string                `json:"run_id"`
	Partition     string                `json:"partition"`
	Mode          string                `json:"mode"`
	Status        driftRunStatus        `json:"status"`
	CreatedAt     time.Time             `json:"created_at"`
	StartedAt     *time.Time            `json:"started_at,omitempty"`
	CompletedAt   *time.Time            `json:"completed_at,omitempty"`
	Error         string                `json:"error,omitempty"`
	Counts        map[string]int        `json:"counts,omitempty"`
	Strategies    []driftStrategyResult `json:"strategies"`
}

type driftRunRecord struct {
	ID                string                     `json:"id"`
	Status            driftRunStatus             `json:"status"`
	Partition         string                     `json:"partition"`
	Mode              string                     `json:"mode"`
	StrategyIDs       []string                   `json:"strategy_ids"`
	CreatedAt         time.Time                  `json:"created_at"`
	StartedAt         *time.Time                 `json:"started_at,omitempty"`
	CompletedAt       *time.Time                 `json:"completed_at,omitempty"`
	Error             string                     `json:"error,omitempty"`
	Counts            map[string]int             `json:"counts,omitempty"`
	StrategySummaries []driftRunStrategyHeadline `json:"strategy_summaries,omitempty"`
}

type driftRunDetail struct {
	Run     driftRunRecord   `json:"run"`
	Spec    driftRunSpec     `json:"spec"`
	Summary *driftRunSummary `json:"summary,omitempty"`
}

type driftLatestStrategyView struct {
	StrategyID string               `json:"strategy_id"`
	Partition  string               `json:"partition"`
	RunID      string               `json:"run_id"`
	RunStatus  driftRunStatus       `json:"run_status"`
	RunCreated time.Time            `json:"run_created_at"`
	Completed  *time.Time           `json:"run_completed_at,omitempty"`
	Result     *driftStrategyResult `json:"result,omitempty"`
}

type driftRunJob struct {
	ID     string
	RunDir string
	Spec   driftRunSpec
	Lease  pythonToolLease
}

type driftRunRunner func(context.Context, driftRunJob) (*driftRunSummary, error)

type driftRunManager struct {
	rootDir    string
	root       *os.Root
	configPath string
	wake       chan struct{}
	runner     driftRunRunner
	now        func() time.Time

	mu              sync.RWMutex
	runs            map[string]driftRunRecord
	pending         []driftRunJob
	enqueuing       map[string]bool // reserved queue slots currently writing initial files outside mu
	enqueuingWrites map[string]bool // runs whose initial files are actively being written outside mu
	settings        backtestDriftSettings
	rosterProvider  func() []string
	cancelRequested map[string]bool
	activeRunID     string
	activeCancel    context.CancelFunc
	venueBudget     *driftVenueBudget

	workerMu     sync.Mutex
	workerCancel context.CancelFunc
	workerDone   chan struct{}
	stopped      bool

	pruneMu          sync.Mutex
	pruneStateMu     sync.Mutex
	prunePending     bool
	pruneActive      bool
	pruneDone        chan struct{}
	beforeRemoveRun  func(id string)
	onStatusSnapshot func()
}

func resolveDriftPaths(configPath string) (string, string, error) {
	if strings.TrimSpace(configPath) == "" {
		return "", "", errors.New("config path is not configured")
	}
	abs, err := filepath.Abs(configPath)
	if err != nil {
		return "", "", fmt.Errorf("resolve config path: %w", err)
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", "", fmt.Errorf("resolve config symlink %s: %w", abs, err)
	}
	stateDir := filepath.Dir(resolved)
	return filepath.Join(stateDir, "drift_runs"), resolved, nil
}

func newDriftRunManager(configPath string, settings backtestDriftSettings, runner driftRunRunner) (*driftRunManager, error) {
	rootDir, resolvedConfig, err := resolveDriftPaths(configPath)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(rootDir, 0o700); err != nil {
		return nil, fmt.Errorf("create drift artifact directory %s: %w", rootDir, err)
	}
	rootInfo, err := os.Lstat(rootDir)
	if err != nil || !rootInfo.IsDir() || rootInfo.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("drift artifact path %s is not a real directory", rootDir)
	}
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return nil, fmt.Errorf("open drift artifact root %s: %w", rootDir, err)
	}
	if settings.MaxRetainedRuns <= 0 {
		settings.MaxRetainedRuns = backtestDriftDefaultRetained
	}
	if settings.WarmupBars < 0 {
		settings.WarmupBars = backtestDriftDefaultWarmupBars
	}
	m := &driftRunManager{
		rootDir:         rootDir,
		root:            root,
		configPath:      resolvedConfig,
		wake:            make(chan struct{}, 1),
		runner:          runner,
		now:             func() time.Time { return time.Now().UTC() },
		runs:            make(map[string]driftRunRecord),
		enqueuing:       make(map[string]bool),
		enqueuingWrites: make(map[string]bool),
		settings:        settings,
		cancelRequested: make(map[string]bool),
	}
	if err := m.loadPersistedRuns(); err != nil {
		_ = root.Close()
		return nil, err
	}
	m.pruneRetainedRuns()
	return m, nil
}

func (m *driftRunManager) closeRoot() {
	if m != nil && m.root != nil {
		_ = m.root.Close()
	}
}

func (m *driftRunManager) setRosterProvider(fn func() []string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.rosterProvider = fn
	m.mu.Unlock()
}

func (m *driftRunManager) setVenueBudget(budget *driftVenueBudget) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.venueBudget = budget
	m.mu.Unlock()
}

func (m *driftRunManager) getVenueBudget() *driftVenueBudget {
	if m == nil {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.venueBudget
}

func (m *driftRunManager) applySettings(settings backtestDriftSettings) {
	if m == nil {
		return
	}
	if settings.MaxRetainedRuns <= 0 {
		settings.MaxRetainedRuns = backtestDriftDefaultRetained
	}
	if settings.WarmupBars < 0 {
		settings.WarmupBars = backtestDriftDefaultWarmupBars
	}
	m.mu.Lock()
	m.settings = settings
	m.mu.Unlock()
	m.schedulePrune()
}

func (m *driftRunManager) schedulePrune() {
	if m == nil {
		return
	}
	m.workerMu.Lock()
	if m.stopped {
		m.workerMu.Unlock()
		return
	}
	m.pruneStateMu.Lock()
	m.prunePending = true
	if m.pruneActive {
		m.pruneStateMu.Unlock()
		m.workerMu.Unlock()
		return
	}
	m.pruneActive = true
	done := make(chan struct{})
	m.pruneDone = done
	m.pruneStateMu.Unlock()
	m.workerMu.Unlock()

	go func() {
		defer close(done)
		for {
			m.pruneStateMu.Lock()
			if !m.prunePending {
				m.pruneActive = false
				m.pruneStateMu.Unlock()
				return
			}
			m.prunePending = false
			m.pruneStateMu.Unlock()

			m.workerMu.Lock()
			stopped := m.stopped
			m.workerMu.Unlock()
			if stopped {
				m.pruneStateMu.Lock()
				m.pruneActive = false
				m.pruneStateMu.Unlock()
				return
			}
			m.pruneRetainedRuns()
		}
	}()
}

func (m *driftRunManager) waitForScheduledPrune(timeout time.Duration) bool {
	if m == nil {
		return true
	}
	m.pruneStateMu.Lock()
	done := m.pruneDone
	m.pruneStateMu.Unlock()
	if done == nil {
		return true
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

func (m *driftRunManager) currentSettings() backtestDriftSettings {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := m.settings
	out.Tolerances = cloneBacktestDriftTolerances(m.settings.Tolerances)
	return out
}

func (m *driftRunManager) start(parent context.Context) {
	if m == nil {
		return
	}
	m.workerMu.Lock()
	defer m.workerMu.Unlock()
	if m.workerDone != nil || m.stopped {
		return
	}
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	m.workerCancel = cancel
	m.workerDone = done
	go func() {
		defer close(done)
		m.runLoop(ctx)
	}()
}

// stop cancels any active drift run and waits up to driftStopTimeout (5s) for
// the worker goroutine to exit. Remaining queued runs are marked interrupted.
func (m *driftRunManager) stop() {
	if m == nil {
		return
	}
	m.workerMu.Lock()
	m.stopped = true
	cancel := m.workerCancel
	done := m.workerDone
	m.pruneStateMu.Lock()
	pruneDone := m.pruneDone
	m.pruneStateMu.Unlock()
	m.workerMu.Unlock()

	m.mu.Lock()
	activeCancel := m.activeCancel
	m.mu.Unlock()
	if activeCancel != nil {
		activeCancel()
	}
	if cancel != nil {
		cancel()
	}
	deadline := time.Now().Add(driftStopTimeout)
	if done != nil {
		rem := time.Until(deadline)
		if rem <= 0 {
			rem = time.Millisecond
		}
		timer := time.NewTimer(rem)
		select {
		case <-done:
			timer.Stop()
		case <-timer.C:
			log.Printf("[drift] worker did not exit within %s; continuing shutdown", driftStopTimeout)
		}
	}
	if pruneDone != nil {
		rem := time.Until(deadline)
		if rem <= 0 {
			rem = time.Millisecond
		}
		timer := time.NewTimer(rem)
		select {
		case <-pruneDone:
			timer.Stop()
		case <-timer.C:
			log.Printf("[drift] retention prune did not exit within %s; continuing shutdown", driftStopTimeout)
		}
	}
	m.markRemainingInterrupted("scheduler shutting down before the backtest drift run completed")
	m.closeRoot()
}

func (m *driftRunManager) markRemainingInterrupted(reason string) {
	m.mu.Lock()
	m.pending = nil
	var nonTerminal []driftRunRecord
	for _, rec := range m.runs {
		if rec.Status == driftRunQueued || rec.Status == driftRunRunning {
			nonTerminal = append(nonTerminal, rec)
		}
	}
	m.mu.Unlock()
	for _, rec := range nonTerminal {
		now := m.now()
		m.mu.Lock()
		cur, ok := m.runs[rec.ID]
		if !ok || (cur.Status != driftRunQueued && cur.Status != driftRunRunning) {
			m.mu.Unlock()
			continue
		}
		cur.Status = driftRunInterrupted
		cur.CompletedAt = &now
		cur.Error = reason
		m.runs[rec.ID] = cur
		m.mu.Unlock()
		_ = m.writeRunRecord(cur)
		_ = m.removeWorkDir(cur.ID)
	}
}

func classifyDriftStrategyTarget(index int, sc StrategyConfig, partition string) driftStrategyTarget {
	t := driftStrategyTarget{
		Index:      index,
		DirName:    driftStrategyDirName(index),
		StrategyID: sc.ID,
		Partition:  partition,
		Platform:   sc.Platform,
		Type:       sc.Type,
	}
	if sc.Platform != "hyperliquid" {
		t.UnsupportedCode = "unsupported_platform"
		t.UnsupportedDetail = fmt.Sprintf("only hyperliquid perps strategies are supported; got platform %q", sc.Platform)
		return t
	}
	if sc.Type == "manual" {
		t.UnsupportedCode = "unsupported_owner_manual"
		t.UnsupportedDetail = "manual owner: no signal model"
		return t
	}
	if sc.Type != "perps" {
		t.UnsupportedCode = "unsupported_strategy_type"
		t.UnsupportedDetail = fmt.Sprintf("only perps strategies are supported; got type %q", sc.Type)
		return t
	}
	return t
}

func driftStrategyDirName(index int) string {
	return fmt.Sprintf("s_%02d", index)
}

func (m *driftRunManager) enqueue(spec driftRunSpec) (driftRunRecord, error) {
	if len(spec.StrategyIDs) == 0 || len(spec.Targets) == 0 {
		return driftRunRecord{}, errors.New("at least one strategy is required")
	}
	if len(spec.StrategyIDs) > driftMaxStrategiesPerRun || len(spec.Targets) > driftMaxStrategiesPerRun {
		return driftRunRecord{}, errDriftTooManyStrategies
	}
	if spec.SchemaVersion == 0 {
		spec.SchemaVersion = driftRunSchemaVersion
	}
	if spec.Mode == "" {
		spec.Mode = "strict"
	}
	if spec.MarketSource == "" {
		spec.MarketSource = "auto"
	}
	if spec.Interval.Kind == "" {
		spec.Interval.Kind = "auto"
	}
	if spec.MaxWindowBars <= 0 {
		spec.MaxWindowBars = driftMaxWindowBars
	}
	if spec.MaxIntervalAttempts <= 0 {
		spec.MaxIntervalAttempts = driftMaxIntervalAttempts
	}

	m.workerMu.Lock()
	stopped := m.stopped
	m.workerMu.Unlock()
	if stopped {
		return driftRunRecord{}, errors.New("backtest drift manager is shutting down")
	}
	lease := admitPythonTool(pythonToolDrift)
	if err := lease.refusal(pythonToolDrift); err != nil {
		return driftRunRecord{}, err
	}

	m.mu.Lock()
	if len(m.pending)+len(m.enqueuing) >= driftRunQueueCap {
		m.mu.Unlock()
		return driftRunRecord{}, errDriftQueueFull
	}

	id, err := newDriftRunID(m.now())
	if err != nil {
		m.mu.Unlock()
		return driftRunRecord{}, err
	}
	for m.runs[id].ID != "" || m.enqueuing[id] || m.enqueuingWrites[id] {
		id, err = newDriftRunID(m.now())
		if err != nil {
			m.mu.Unlock()
			return driftRunRecord{}, err
		}
	}

	now := m.now()
	if spec.Cutoff.IsZero() {
		spec.Cutoff = now
	}
	spec.StrategyIDs = append([]string(nil), spec.StrategyIDs...)
	spec.Targets = append([]driftStrategyTarget(nil), spec.Targets...)
	spec.Tolerances = cloneBacktestDriftTolerances(spec.Tolerances)

	initialResults := make([]driftStrategyResult, len(spec.Targets))
	headlines := make([]driftRunStrategyHeadline, len(spec.Targets))
	for i, tgt := range spec.Targets {
		res := driftStrategyResult{
			Index:       tgt.Index,
			StrategyID:  tgt.StrategyID,
			Partition:   tgt.Partition,
			Status:      string(driftRunQueued),
			Verdict:     string(driftRunQueued),
			Mode:        spec.Mode,
			Approximate: spec.Mode == "approximate",
		}
		if tgt.UnsupportedCode != "" {
			res.Status = "completed"
			res.Verdict = "unsupported"
			res.ReasonCodes = []string{tgt.UnsupportedCode}
			res.Reasons = []driftReason{{Code: tgt.UnsupportedCode, Detail: tgt.UnsupportedDetail}}
		}
		initialResults[i] = res
		headlines[i] = driftHeadlineFromResult(res)
	}
	counts := driftVerdictCounts(initialResults)
	rec := driftRunRecord{
		ID:                id,
		Status:            driftRunQueued,
		Partition:         spec.Partition,
		Mode:              spec.Mode,
		StrategyIDs:       append([]string(nil), spec.StrategyIDs...),
		CreatedAt:         now,
		Counts:            counts,
		StrategySummaries: headlines,
	}
	initSummary := driftRunSummary{
		SchemaVersion: driftRunSchemaVersion,
		RunID:         id,
		Partition:     spec.Partition,
		Mode:          spec.Mode,
		Status:        driftRunQueued,
		CreatedAt:     now,
		Counts:        counts,
		Strategies:    initialResults,
	}

	// Reserve the queue slot and publish the queued record before releasing mu so
	// statusSnapshot and other callers never wait on disk writes, while concurrent
	// enqueues respect driftRunQueueCap and cancel(id) can cancel cleanly mid-write.
	m.enqueuing[id] = true
	m.enqueuingWrites[id] = true
	m.runs[id] = rec
	m.mu.Unlock()

	cleanupFailedWrite := func() {
		_ = m.root.RemoveAll(id)
		m.mu.Lock()
		delete(m.enqueuing, id)
		delete(m.enqueuingWrites, id)
		delete(m.runs, id)
		delete(m.cancelRequested, id)
		m.mu.Unlock()
	}

	if err := m.root.Mkdir(id, 0o700); err != nil {
		cleanupFailedWrite()
		return driftRunRecord{}, fmt.Errorf("create drift run %s: %w", id, err)
	}
	if err := m.writeJSONAtomic(filepath.Join(id, driftRunSpecFile), spec); err != nil {
		cleanupFailedWrite()
		return driftRunRecord{}, fmt.Errorf("persist drift spec: %w", err)
	}
	if err := m.writeJSONAtomic(filepath.Join(id, driftRunSummaryFile), initSummary); err != nil {
		cleanupFailedWrite()
		return driftRunRecord{}, fmt.Errorf("persist drift summary: %w", err)
	}
	if err := m.writeJSONAtomic(filepath.Join(id, driftRunRecordFile), rec); err != nil {
		cleanupFailedWrite()
		return driftRunRecord{}, fmt.Errorf("persist drift record: %w", err)
	}

	job := driftRunJob{
		ID:     id,
		RunDir: filepath.Join(m.rootDir, id),
		Spec:   spec,
		Lease:  lease,
	}
	m.mu.Lock()
	delete(m.enqueuingWrites, id)
	wasReserved := m.enqueuing[id]
	delete(m.enqueuing, id)
	if !wasReserved || m.cancelRequested[id] {
		cancelledRec := m.runs[id]
		m.mu.Unlock()
		_ = m.writeRunRecord(cancelledRec)
		m.markSummaryCancelled(id, cancelledRec)
		m.pruneRetainedRuns()
		return cancelledRec, nil
	}
	m.pending = append(m.pending, job)
	m.mu.Unlock()
	select {
	case m.wake <- struct{}{}:
	default:
	}
	return rec, nil
}

func (m *driftRunManager) removePendingLocked(id string) {
	for i := range m.pending {
		if m.pending[i].ID == id {
			copy(m.pending[i:], m.pending[i+1:])
			m.pending[len(m.pending)-1] = driftRunJob{}
			m.pending = m.pending[:len(m.pending)-1]
			return
		}
	}
}

func (m *driftRunManager) cancel(id string) (driftRunRecord, error) {
	if !validDriftRunID(id) {
		return driftRunRecord{}, errDriftRunNotFound
	}
	m.mu.Lock()
	rec, ok := m.runs[id]
	if !ok {
		m.mu.Unlock()
		return driftRunRecord{}, errDriftRunNotFound
	}
	switch rec.Status {
	case driftRunQueued:
		now := m.now()
		rec.Status = driftRunCancelled
		rec.CompletedAt = &now
		rec.Error = "cancelled by operator"
		m.runs[id] = rec
		m.cancelRequested[id] = true
		if m.enqueuingWrites[id] {
			// Free the reserved queue slot once; enqueue finishes persisting
			// the cancelled record/summary and pruning after its initial write
			// completes so we never race on the run directory.
			delete(m.enqueuing, id)
			m.mu.Unlock()
			return rec, nil
		}
		m.removePendingLocked(id)
		m.mu.Unlock()
		_ = m.writeRunRecord(rec)
		m.markSummaryCancelled(id, rec)
		m.pruneRetainedRuns()
		return rec, nil
	case driftRunRunning:
		m.cancelRequested[id] = true
		activeCancel := m.activeCancel
		isActive := m.activeRunID == id
		m.mu.Unlock()
		if isActive && activeCancel != nil {
			activeCancel()
		}
		return rec, nil
	default:
		m.mu.Unlock()
		return rec, errDriftNotCancellable
	}
}

func (m *driftRunManager) markSummaryCancelled(id string, rec driftRunRecord) {
	var sum driftRunSummary
	if err := m.readJSON(filepath.Join(id, driftRunSummaryFile), &sum); err != nil {
		return
	}
	sum.Status = driftRunCancelled
	sum.CompletedAt = rec.CompletedAt
	sum.Error = rec.Error
	for i := range sum.Strategies {
		if sum.Strategies[i].Verdict == string(driftRunQueued) || sum.Strategies[i].Verdict == string(driftRunRunning) {
			sum.Strategies[i].Status = string(driftRunCancelled)
			sum.Strategies[i].Verdict = string(driftRunCancelled)
			sum.Strategies[i].CompletedAt = rec.CompletedAt
		}
	}
	sum.Counts = driftVerdictCounts(sum.Strategies)
	_ = m.writeJSONAtomic(filepath.Join(id, driftRunSummaryFile), sum)
}

func (m *driftRunManager) nextPendingJob() (driftRunJob, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.pending) == 0 {
		return driftRunJob{}, false
	}
	job := m.pending[0]
	copy(m.pending, m.pending[1:])
	m.pending[len(m.pending)-1] = driftRunJob{}
	m.pending = m.pending[:len(m.pending)-1]
	return job, true
}

func (m *driftRunManager) runLoop(ctx context.Context) {
	for {
		if ctx.Err() != nil {
			return
		}
		if job, ok := m.nextPendingJob(); ok {
			m.processJob(ctx, job)
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-m.wake:
		}
	}
}

func (m *driftRunManager) processJob(workerCtx context.Context, job driftRunJob) {
	// CAS queued -> running.
	m.mu.Lock()
	rec, ok := m.runs[job.ID]
	if !ok || rec.Status != driftRunQueued || m.cancelRequested[job.ID] {
		m.mu.Unlock()
		return
	}
	started := m.now()
	rec.Status = driftRunRunning
	rec.StartedAt = &started
	m.runs[job.ID] = rec
	runCtx, runCancel := context.WithCancel(workerCtx)
	m.activeRunID = job.ID
	m.activeCancel = runCancel
	m.mu.Unlock()

	defer func() {
		runCancel()
		m.mu.Lock()
		if m.activeRunID == job.ID {
			m.activeRunID = ""
			m.activeCancel = nil
		}
		delete(m.cancelRequested, job.ID)
		m.mu.Unlock()
		_ = m.removeWorkDir(job.ID)
	}()

	if err := m.writeRunRecord(rec); err != nil {
		log.Printf("[drift] %s: persist running record failed: %v", job.ID, err)
	}

	var summary *driftRunSummary
	var runErr error
	if m.runner != nil {
		summary, runErr = m.runner(runCtx, job)
	} else {
		runErr = errors.New("backtest drift runner is not configured")
	}

	completed := m.now()
	m.mu.Lock()
	cur, ok := m.runs[job.ID]
	if !ok || driftRunStatusIsTerminal(cur.Status) {
		m.mu.Unlock()
		return
	}
	cancelledByOp := m.cancelRequested[job.ID]
	cur.CompletedAt = &completed
	switch {
	case cancelledByOp:
		cur.Status = driftRunCancelled
		cur.Error = "cancelled by operator"
	case workerCtx.Err() != nil:
		cur.Status = driftRunInterrupted
		cur.Error = "backtest drift run interrupted by scheduler shutdown"
	case runErr != nil:
		cur.Status = driftRunFailed
		cur.Error = runErr.Error()
	default:
		cur.Status = driftRunCompleted
		cur.Error = ""
	}
	if summary != nil {
		summary.SchemaVersion = driftRunSchemaVersion
		summary.RunID = cur.ID
		summary.Partition = cur.Partition
		summary.Mode = cur.Mode
		summary.Status = cur.Status
		summary.CreatedAt = cur.CreatedAt
		summary.StartedAt = cur.StartedAt
		summary.CompletedAt = cur.CompletedAt
		summary.Error = cur.Error
		summary.Counts = driftVerdictCounts(summary.Strategies)
		cur.Counts = summary.Counts
		cur.StrategySummaries = driftHeadlinesFromResults(summary.Strategies)
	}
	m.mu.Unlock()

	if summary != nil {
		if err := m.writeJSONAtomic(filepath.Join(job.ID, driftRunSummaryFile), summary); err != nil {
			log.Printf("[drift] %s: persist summary failed: %v", job.ID, err)
		}
	}
	if err := m.writeRunRecord(cur); err != nil {
		log.Printf("[drift] %s: persist terminal record failed: %v", job.ID, err)
	}

	m.mu.Lock()
	if existing, exists := m.runs[job.ID]; exists && !driftRunStatusIsTerminal(existing.Status) {
		m.runs[job.ID] = cur
	}
	m.mu.Unlock()
	m.pruneRetainedRuns()
}

func (m *driftRunManager) publishProgress(runID string, summary *driftRunSummary) {
	if m == nil || summary == nil {
		return
	}
	m.mu.Lock()
	rec, ok := m.runs[runID]
	if !ok || driftRunStatusIsTerminal(rec.Status) {
		m.mu.Unlock()
		return
	}
	summary.SchemaVersion = driftRunSchemaVersion
	summary.RunID = rec.ID
	summary.Partition = rec.Partition
	summary.Mode = rec.Mode
	summary.Status = rec.Status
	summary.CreatedAt = rec.CreatedAt
	summary.StartedAt = rec.StartedAt
	summary.Counts = driftVerdictCounts(summary.Strategies)
	rec.Counts = summary.Counts
	rec.StrategySummaries = driftHeadlinesFromResults(summary.Strategies)
	m.runs[runID] = rec
	m.mu.Unlock()

	_ = m.writeJSONAtomic(filepath.Join(runID, driftRunSummaryFile), summary)
	_ = m.writeRunRecord(rec)
}

func (m *driftRunManager) loadPersistedRuns() error {
	entries, err := os.ReadDir(m.rootDir)
	if err != nil {
		return fmt.Errorf("list drift runs: %w", err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() || !validDriftRunID(name) {
			continue
		}
		_ = m.removeWorkDir(name)
		var rec driftRunRecord
		if err := m.readJSON(filepath.Join(name, driftRunRecordFile), &rec); err != nil {
			log.Printf("[drift] skipping run directory %s: %v", name, err)
			continue
		}
		if rec.ID != name || !validDriftRunStatus(rec.Status) {
			log.Printf("[drift] skipping run directory %s: invalid record id=%q status=%q", name, rec.ID, rec.Status)
			continue
		}
		if rec.Status == driftRunQueued || rec.Status == driftRunRunning {
			now := m.now()
			rec.Status = driftRunInterrupted
			rec.CompletedAt = &now
			rec.Error = "scheduler restarted before the backtest drift run completed"
			if err := m.writeRunRecord(rec); err != nil {
				log.Printf("[drift] mark run %s interrupted failed: %v", rec.ID, err)
			}
			var sum driftRunSummary
			if err := m.readJSON(filepath.Join(name, driftRunSummaryFile), &sum); err == nil {
				sum.Status = driftRunInterrupted
				sum.CompletedAt = rec.CompletedAt
				sum.Error = rec.Error
				for i := range sum.Strategies {
					if sum.Strategies[i].Verdict == string(driftRunQueued) || sum.Strategies[i].Verdict == string(driftRunRunning) {
						sum.Strategies[i].Status = string(driftRunInterrupted)
						sum.Strategies[i].Verdict = string(driftRunInterrupted)
						sum.Strategies[i].CompletedAt = rec.CompletedAt
					}
				}
				sum.Counts = driftVerdictCounts(sum.Strategies)
				rec.Counts = sum.Counts
				rec.StrategySummaries = driftHeadlinesFromResults(sum.Strategies)
				_ = m.writeJSONAtomic(filepath.Join(name, driftRunSummaryFile), sum)
				_ = m.writeRunRecord(rec)
			}
		}
		m.runs[rec.ID] = rec
	}
	return nil
}

func (m *driftRunManager) pruneRetainedRuns() {
	if m == nil {
		return
	}
	m.pruneMu.Lock()
	defer m.pruneMu.Unlock()

	m.mu.Lock()
	maxRetained := m.settings.MaxRetainedRuns
	rosterFn := m.rosterProvider
	beforeRemove := m.beforeRemoveRun
	if maxRetained <= 0 {
		m.mu.Unlock()
		return
	}
	terminal := make([]driftRunRecord, 0, len(m.runs))
	for _, rec := range m.runs {
		if driftRunStatusIsTerminal(rec.Status) && !m.enqueuingWrites[rec.ID] {
			terminal = append(terminal, rec)
		}
	}
	m.mu.Unlock()

	if len(terminal) <= maxRetained {
		return
	}

	sort.Slice(terminal, func(i, j int) bool {
		ti, tj := driftRetentionTime(terminal[i]), driftRetentionTime(terminal[j])
		if !ti.Equal(tj) {
			return ti.After(tj) // newest first
		}
		return terminal[i].ID > terminal[j].ID
	})

	keep := make(map[string]bool, maxRetained+16)
	for i := 0; i < maxRetained && i < len(terminal); i++ {
		keep[terminal[i].ID] = true
	}

	// Keep the latest terminal run containing each current roster strategy.
	if rosterFn != nil {
		rosterIDs := rosterFn()
		needed := make(map[string]bool, len(rosterIDs))
		for _, id := range rosterIDs {
			needed[id] = true
		}
		for _, rec := range terminal {
			if len(needed) == 0 {
				break
			}
			for _, sid := range rec.StrategyIDs {
				if needed[sid] {
					keep[rec.ID] = true
					delete(needed, sid)
				}
			}
		}
	}

	for _, rec := range terminal {
		if keep[rec.ID] {
			continue
		}
		m.workerMu.Lock()
		stopped := m.stopped
		m.workerMu.Unlock()
		if stopped {
			return
		}
		if beforeRemove != nil {
			beforeRemove(rec.ID)
		}
		if err := m.root.RemoveAll(rec.ID); err != nil {
			log.Printf("[drift] prune run %s failed: %v", rec.ID, err)
			continue
		}
		m.mu.Lock()
		delete(m.runs, rec.ID)
		m.mu.Unlock()
	}
}

func (m *driftRunManager) record(id string) (driftRunRecord, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	rec, ok := m.runs[id]
	return rec, ok
}

func (m *driftRunManager) list(partition string) []driftRunRecord {
	m.mu.RLock()
	runs := make([]driftRunRecord, 0, len(m.runs))
	for _, rec := range m.runs {
		if partition != "" && rec.Partition != partition {
			continue
		}
		runs = append(runs, rec)
	}
	m.mu.RUnlock()
	sort.Slice(runs, func(i, j int) bool {
		if runs[i].CreatedAt.Equal(runs[j].CreatedAt) {
			return runs[i].ID > runs[j].ID
		}
		return runs[i].CreatedAt.After(runs[j].CreatedAt)
	})
	return runs
}

func (m *driftRunManager) detail(id string) (driftRunDetail, error) {
	if !validDriftRunID(id) {
		return driftRunDetail{}, errDriftRunNotFound
	}
	rec, ok := m.record(id)
	if !ok {
		return driftRunDetail{}, errDriftRunNotFound
	}
	var spec driftRunSpec
	if err := m.readJSON(filepath.Join(id, driftRunSpecFile), &spec); err != nil {
		return driftRunDetail{}, fmt.Errorf("read drift spec: %w", err)
	}
	var sum driftRunSummary
	var sumPtr *driftRunSummary
	if err := m.readJSON(filepath.Join(id, driftRunSummaryFile), &sum); err == nil {
		sumPtr = &sum
	} else if !errors.Is(err, os.ErrNotExist) {
		return driftRunDetail{}, fmt.Errorf("read drift summary: %w", err)
	}
	return driftRunDetail{Run: rec, Spec: spec, Summary: sumPtr}, nil
}

func (m *driftRunManager) latestForStrategy(strategyID, partition string) (*driftLatestStrategyView, error) {
	runs := m.list(partition)
	for _, rec := range runs {
		found := false
		for _, sid := range rec.StrategyIDs {
			if sid == strategyID {
				found = true
				break
			}
		}
		if !found {
			continue
		}
		var sum driftRunSummary
		if err := m.readJSON(filepath.Join(rec.ID, driftRunSummaryFile), &sum); err != nil {
			continue
		}
		for i := range sum.Strategies {
			if sum.Strategies[i].StrategyID == strategyID {
				resCopy := sum.Strategies[i]
				return &driftLatestStrategyView{
					StrategyID: strategyID,
					Partition:  rec.Partition,
					RunID:      rec.ID,
					RunStatus:  rec.Status,
					RunCreated: rec.CreatedAt,
					Completed:  rec.CompletedAt,
					Result:     &resCopy,
				}, nil
			}
		}
	}
	return nil, nil
}

func (m *driftRunManager) readReport(runID string, index int) ([]byte, string, error) {
	if !validDriftRunID(runID) || index < 0 || index >= driftMaxStrategiesPerRun {
		return nil, "", errDriftReportNotFound
	}
	det, err := m.detail(runID)
	if err != nil {
		return nil, "", err
	}
	if det.Summary == nil {
		return nil, "", errDriftReportNotFound
	}
	var target *driftStrategyResult
	for i := range det.Summary.Strategies {
		if det.Summary.Strategies[i].Index == index {
			target = &det.Summary.Strategies[i]
			break
		}
	}
	if target == nil || target.Report == nil || !driftReportFilenameRe.MatchString(target.Report.File) {
		return nil, "", errDriftReportNotFound
	}
	rel := filepath.Join(runID, driftStrategyDirName(index), target.Report.File)
	data, err := m.root.ReadFile(rel)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, "", errDriftReportNotFound
		}
		return nil, "", err
	}
	sum := sha256.Sum256(data)
	actualHex := hex.EncodeToString(sum[:])
	if target.Report.SHA256 != "" && actualHex != target.Report.SHA256 {
		return nil, "", fmt.Errorf("drift report integrity mismatch for %s", rel)
	}
	return data, actualHex, nil
}

func (m *driftRunManager) statusSnapshot() map[string]any {
	m.mu.RLock()
	queued := len(m.pending) + len(m.enqueuing)
	running := 0
	activeID := m.activeRunID
	budget := m.venueBudget
	settings := m.settings
	onSnapshot := m.onStatusSnapshot
	for _, r := range m.runs {
		if r.Status == driftRunRunning {
			running++
		}
	}
	m.mu.RUnlock()
	if onSnapshot != nil {
		onSnapshot()
	}

	venueMode := "frozen_only"
	var lockoutUntil *string
	if budget != nil {
		if budget.enforcesVenueBudget() {
			venueMode = "budgeted_venue"
		}
		if until, _, ok := budget.activeLockout(); ok {
			s := until.UTC().Format(time.RFC3339)
			lockoutUntil = &s
		}
	}
	return map[string]any{
		"enabled":           true,
		"queued":            queued,
		"running":           running,
		"queue_capacity":    driftRunQueueCap,
		"active_run_id":     activeID,
		"venue_mode":        venueMode,
		"lockout_until":     lockoutUntil,
		"frozen_inputs_dir": settings.FrozenInputsDir != "",
		"max_retained_runs": settings.MaxRetainedRuns,
		"warmup_bars":       settings.WarmupBars,
	}
}

func (m *driftRunManager) writeRunRecord(rec driftRunRecord) error {
	return m.writeJSONAtomic(filepath.Join(rec.ID, driftRunRecordFile), rec)
}

func (m *driftRunManager) removeWorkDir(runID string) error {
	if !validDriftRunID(runID) {
		return nil
	}
	return m.root.RemoveAll(filepath.Join(runID, driftRunWorkDir))
}

func (m *driftRunManager) writeJSONAtomic(relPath string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return writeDriftBytesAtomic(m.root, relPath, data)
}

func (m *driftRunManager) readJSON(relPath string, dst any) error {
	data, err := m.root.ReadFile(relPath)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, dst)
}

func writeDriftBytesAtomic(root *os.Root, relPath string, data []byte) error {
	if hookPtr := driftAtomicWriteHook.Load(); hookPtr != nil && *hookPtr != nil {
		(*hookPtr)(relPath)
	}
	dir := filepath.Dir(relPath)
	if dir != "." && dir != "" {
		if err := root.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	var rnd [6]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return err
	}
	tmpRel := filepath.Join(dir, "."+filepath.Base(relPath)+"."+hex.EncodeToString(rnd[:])+".tmp")
	f, err := root.OpenFile(tmpRel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = root.Remove(tmpRel)
		}
	}()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := root.Rename(tmpRel, relPath); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func driftRunStatusIsTerminal(s driftRunStatus) bool {
	switch s {
	case driftRunCompleted, driftRunFailed, driftRunInterrupted, driftRunCancelled:
		return true
	default:
		return false
	}
}

func validDriftRunStatus(s driftRunStatus) bool {
	switch s {
	case driftRunQueued, driftRunRunning, driftRunCompleted, driftRunFailed, driftRunInterrupted, driftRunCancelled:
		return true
	default:
		return false
	}
}

func validDriftRunID(id string) bool {
	return validTuningRunID(id)
}

func newDriftRunID(now time.Time) (string, error) {
	return newTuningRunID(now)
}

func driftRetentionTime(rec driftRunRecord) time.Time {
	if rec.CompletedAt != nil {
		return rec.CompletedAt.UTC()
	}
	return rec.CreatedAt.UTC()
}

func driftVerdictCounts(results []driftStrategyResult) map[string]int {
	counts := make(map[string]int)
	for _, r := range results {
		v := r.Verdict
		if v == "" {
			v = "unknown"
		}
		counts[v]++
	}
	return counts
}

func driftHeadlineFromResult(r driftStrategyResult) driftRunStrategyHeadline {
	var bps *float64
	if r.Summary != nil && r.Summary.NetDriftBpsOfNotional != nil {
		v := *r.Summary.NetDriftBpsOfNotional
		bps = &v
	}
	return driftRunStrategyHeadline{
		Index:                 r.Index,
		StrategyID:            r.StrategyID,
		Verdict:               r.Verdict,
		Mode:                  r.Mode,
		Approximate:           r.Approximate,
		NetDriftBpsOfNotional: bps,
		ReasonCodes:           append([]string(nil), r.ReasonCodes...),
		HasReport:             r.Report != nil && r.Report.File != "",
	}
}

func driftHeadlinesFromResults(results []driftStrategyResult) []driftRunStrategyHeadline {
	out := make([]driftRunStrategyHeadline, len(results))
	for i, r := range results {
		out[i] = driftHeadlineFromResult(r)
	}
	return out
}
