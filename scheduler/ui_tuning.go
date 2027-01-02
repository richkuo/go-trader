package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	tuningRunSchemaVersion       = 1
	tuningRunQueueCap            = 16
	tuningCacheEnv               = "GO_TRADER_OHLCV_CACHE_DB"
	tuningRunRecordFile          = "run.json"
	tuningRunSpecFile            = "spec.json"
	tuningRunOverridesFile       = "overrides.json"
	tuningRunProgressFile        = "tune_live.progress.json"
	tuningRunResultsFile         = "results.json"
	tuningFailureDetailMaxRunes  = 240
	tuningFailureSummaryMaxRunes = 4096
)

type tuningRunStatus string

const (
	tuningRunQueued      tuningRunStatus = "queued"
	tuningRunRunning     tuningRunStatus = "running"
	tuningRunCompleted   tuningRunStatus = "completed"
	tuningRunFailed      tuningRunStatus = "failed"
	tuningRunInterrupted tuningRunStatus = "interrupted"
	tuningRunRejected    tuningRunStatus = "rejected"
)

var errTuningQueueFull = errors.New("tuning run queue is full")

type tuningStrategyOverrides struct {
	Params    map[string][]json.RawMessage `json:"params,omitempty"`
	Freeze    []string                     `json:"freeze,omitempty"`
	Dimension string                       `json:"dimension,omitempty"`
	ExitGrid  json.RawMessage              `json:"exit_grid,omitempty"`
	GateGrid  json.RawMessage              `json:"gate_grid,omitempty"`
}

func (o tuningStrategyOverrides) dimension() string {
	if o.Dimension == "" {
		return tuningDimensionOpen
	}
	return o.Dimension
}

type tuningStartRequest struct {
	StrategyIDs []string                   `json:"strategy_ids"`
	Overrides   map[string]json.RawMessage `json:"overrides,omitempty"`
}

type tuningRunSpec struct {
	SchemaVersion        int                                `json:"schema_version"`
	StrategyIDs          []string                           `json:"strategy_ids"`
	Overrides            map[string]tuningStrategyOverrides `json:"overrides,omitempty"`
	Origin               *tuningRunOrigin                   `json:"origin,omitempty"`
	ExpectedConfigSHA256 string                             `json:"expected_config_sha256,omitempty"`
	EvidenceBefore       string                             `json:"evidence_before,omitempty"`
}

type tuningRunOrigin struct {
	Kind       string `json:"kind"`
	Partition  string `json:"partition"`
	RequestID  string `json:"request_id"`
	Attempt    int    `json:"attempt"`
	SpecSHA256 string `json:"spec_sha256"`
}

func (o *tuningRunOrigin) clone() *tuningRunOrigin {
	if o == nil {
		return nil
	}
	c := *o
	return &c
}

type tuningRunRecord struct {
	ID          string           `json:"id"`
	Status      tuningRunStatus  `json:"status"`
	StrategyIDs []string         `json:"strategy_ids"`
	CreatedAt   time.Time        `json:"created_at"`
	StartedAt   *time.Time       `json:"started_at,omitempty"`
	CompletedAt *time.Time       `json:"completed_at,omitempty"`
	Error       string           `json:"error,omitempty"`
	Origin      *tuningRunOrigin `json:"origin,omitempty"`
}

type tuningRunDetail struct {
	Run         tuningRunRecord          `json:"run"`
	Spec        tuningRunSpec            `json:"spec"`
	Progress    map[string]any           `json:"progress,omitempty"`
	Results     map[string]any           `json:"results,omitempty"`
	Activations []tuningActivationStatus `json:"activations,omitempty"`
}

type tuningRunJob struct {
	ID          string
	RunDir      string
	ConfigPath  string
	CacheDBPath string
	Spec        tuningRunSpec
	Lease       pythonToolLease
}

type tuningRunRunner func(context.Context, tuningRunJob) error

type tuningRunManager struct {
	rootDir     string
	configPath  string
	cacheDBPath string
	jobs        chan tuningRunJob
	runner      tuningRunRunner
	now         func() time.Time

	mu              sync.RWMutex
	runs            map[string]tuningRunRecord
	maxRetainedRuns int

	journalMu     sync.Mutex
	applyInflight map[string]chan struct{}

	slotMu      sync.Mutex
	reserved    int
	released    map[string]bool
	unpersisted map[string]tuningRunRecord
	onTerminal  func(tuningRunRecord)
}

func resolveTuningPaths(configPath string) (string, string, error) {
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
	return filepath.Join(stateDir, "tuning_runs"),
		filepath.Join(stateDir, "ohlcv_cache.sqlite3"), nil
}

func newTuningRunManager(configPath string, runner tuningRunRunner, maxRetainedRuns int) (*tuningRunManager, error) {
	rootDir, cacheDBPath, err := resolveTuningPaths(configPath)
	if err != nil {
		return nil, err
	}
	abs, err := filepath.Abs(configPath)
	if err != nil {
		return nil, fmt.Errorf("resolve config path: %w", err)
	}
	resolvedConfig, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, fmt.Errorf("resolve config symlink %s: %w", abs, err)
	}
	if err := os.MkdirAll(rootDir, 0o700); err != nil {
		return nil, fmt.Errorf("create tuning artifact directory %s: %w", rootDir, err)
	}
	rootInfo, err := os.Lstat(rootDir)
	if err != nil || !rootInfo.IsDir() || rootInfo.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("tuning artifact path %s is not a real directory", rootDir)
	}
	if err := ensureTuningCacheWritable(cacheDBPath); err != nil {
		return nil, err
	}
	if runner == nil {
		runner = runTuningProcess
	}
	if maxRetainedRuns < 0 {
		maxRetainedRuns = 0
	}
	m := &tuningRunManager{
		rootDir:         rootDir,
		configPath:      resolvedConfig,
		cacheDBPath:     cacheDBPath,
		jobs:            make(chan tuningRunJob, tuningRunQueueCap),
		runner:          runner,
		now:             func() time.Time { return time.Now().UTC() },
		runs:            make(map[string]tuningRunRecord),
		maxRetainedRuns: maxRetainedRuns,
		applyInflight:   make(map[string]chan struct{}),
		released:        make(map[string]bool),
		unpersisted:     make(map[string]tuningRunRecord),
	}
	if err := m.loadPersistedRuns(); err != nil {
		return nil, err
	}
	m.pruneRetainedRuns()
	return m, nil
}

func ensureTuningCacheWritable(path string) error {
	if info, err := os.Lstat(path); err == nil {
		if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("tuning OHLCV cache path %s is not a regular file", path)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect tuning OHLCV cache path %s: %w", path, err)
	}
	probe, err := os.CreateTemp(filepath.Dir(path), ".ohlcv-cache-write-*")
	if err != nil {
		return fmt.Errorf("tuning OHLCV cache directory %s is not writable: %w", filepath.Dir(path), err)
	}
	probePath := probe.Name()
	if err := probe.Close(); err != nil {
		_ = os.Remove(probePath)
		return fmt.Errorf("close tuning OHLCV cache probe %s: %w", probePath, err)
	}
	if err := os.Remove(probePath); err != nil {
		return fmt.Errorf("remove tuning OHLCV cache probe %s: %w", probePath, err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("tuning OHLCV cache path %s is not writable: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close tuning OHLCV cache path %s: %w", path, err)
	}
	return nil
}

func (m *tuningRunManager) loadPersistedRuns() error {
	entries, err := os.ReadDir(m.rootDir)
	if err != nil {
		return fmt.Errorf("list tuning runs: %w", err)
	}
	for _, entry := range entries {
		if !entry.IsDir() || !validTuningRunID(entry.Name()) {
			continue
		}
		path := filepath.Join(m.rootDir, entry.Name(), tuningRunRecordFile)
		var rec tuningRunRecord
		if err := readTuningJSON(path, &rec); err != nil {
			log.Printf("[tuning] skipping run directory %s: %v", entry.Name(), err)
			continue
		}
		if rec.ID != entry.Name() {
			log.Printf("[tuning] skipping run directory %s: record id %q does not match directory",
				entry.Name(), rec.ID)
			continue
		}
		if !validTuningRunStatus(rec.Status) {
			log.Printf("[tuning] skipping run directory %s: invalid status %q",
				entry.Name(), rec.Status)
			continue
		}
		if rec.Status == tuningRunQueued || rec.Status == tuningRunRunning {
			now := m.now()
			rec.Status = tuningRunInterrupted
			rec.CompletedAt = &now
			rec.Error = "scheduler restarted before the tuning run completed"
			if err := writeTuningJSON(path, rec); err != nil {
				log.Printf("[tuning] mark run %s interrupted on disk failed: %v", rec.ID, err)
			}
		}
		m.runs[rec.ID] = rec
	}
	return nil
}

func (m *tuningRunManager) admit(spec tuningRunSpec, lease pythonToolLease) (tuningRunRecord, tuningRunJob, error) {
	if spec.SchemaVersion == 0 {
		spec.SchemaVersion = tuningRunSchemaVersion
	}
	id, err := newTuningRunID(m.now())
	if err != nil {
		return tuningRunRecord{}, tuningRunJob{}, err
	}
	runDir := filepath.Join(m.rootDir, id)
	if err := os.Mkdir(runDir, 0o700); err != nil {
		return tuningRunRecord{}, tuningRunJob{}, fmt.Errorf("create tuning run %s: %w", id, err)
	}
	spec.Overrides = cloneTuningOverridesMap(spec.Overrides)
	spec.Origin = spec.Origin.clone()
	if err := writeTuningJSON(filepath.Join(runDir, tuningRunSpecFile), spec); err != nil {
		return tuningRunRecord{}, tuningRunJob{}, fmt.Errorf("persist tuning run spec: %w", err)
	}
	if len(spec.Overrides) > 0 {
		if err := writeTuningJSON(filepath.Join(runDir, tuningRunOverridesFile), spec.Overrides); err != nil {
			return tuningRunRecord{}, tuningRunJob{}, fmt.Errorf("persist tuning overrides: %w", err)
		}
	}
	rec := tuningRunRecord{
		ID:          id,
		Status:      tuningRunQueued,
		StrategyIDs: append([]string(nil), spec.StrategyIDs...),
		CreatedAt:   m.now(),
		Origin:      spec.Origin.clone(),
	}
	if err := writeTuningJSON(filepath.Join(runDir, tuningRunRecordFile), rec); err != nil {
		return tuningRunRecord{}, tuningRunJob{}, fmt.Errorf("persist tuning run: %w", err)
	}
	m.mu.Lock()
	m.runs[id] = rec
	m.mu.Unlock()
	jobSpec := spec
	jobSpec.StrategyIDs = append([]string(nil), spec.StrategyIDs...)
	jobSpec.Overrides = cloneTuningOverridesMap(spec.Overrides)
	jobSpec.Origin = spec.Origin.clone()
	job := tuningRunJob{ID: id, RunDir: runDir, ConfigPath: m.configPath,
		CacheDBPath: m.cacheDBPath, Spec: jobSpec, Lease: lease}
	return rec, job, nil
}

func (m *tuningRunManager) reserveSlot() error {
	m.slotMu.Lock()
	defer m.slotMu.Unlock()
	if len(m.jobs)+m.reserved >= cap(m.jobs) {
		return errTuningQueueFull
	}
	m.reserved++
	return nil
}

func (m *tuningRunManager) releaseSlot() {
	m.slotMu.Lock()
	if m.reserved > 0 {
		m.reserved--
	}
	m.slotMu.Unlock()
}

func (m *tuningRunManager) publishReserved(job tuningRunJob) {
	m.slotMu.Lock()
	if m.reserved > 0 {
		m.reserved--
	}
	m.jobs <- job
	m.slotMu.Unlock()
}

func (m *tuningRunManager) abandon(rec tuningRunRecord, reason string) error {
	now := m.now()
	rec.Status = tuningRunRejected
	rec.CompletedAt = &now
	rec.Error = reason
	return m.storeRecord(rec)
}

func (m *tuningRunManager) enqueue(spec tuningRunSpec) (tuningRunRecord, error) {
	lease := admitPythonTool(pythonToolTuning)
	if err := lease.refusal(pythonToolTuning); err != nil {
		return tuningRunRecord{}, err
	}
	rec, job, err := m.admit(spec, lease)
	if err != nil {
		return tuningRunRecord{}, err
	}
	m.slotMu.Lock()
	if len(m.jobs)+m.reserved < cap(m.jobs) {
		m.jobs <- job
		m.slotMu.Unlock()
		return rec, nil
	}
	m.slotMu.Unlock()
	now := m.now()
	rec.Status = tuningRunRejected
	rec.CompletedAt = &now
	rec.Error = errTuningQueueFull.Error()
	if updateErr := m.storeRecord(rec); updateErr != nil {
		return rec, fmt.Errorf("%w; persist rejection: %v", errTuningQueueFull, updateErr)
	}
	return rec, errTuningQueueFull
}

func (m *tuningRunManager) run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case job := <-m.jobs:
			m.process(ctx, job)
		}
	}
}

func (m *tuningRunManager) process(ctx context.Context, job tuningRunJob) {
	rec, ok := m.record(job.ID)
	if !ok {
		log.Printf("[tuning] queued run %s has no persisted record", job.ID)
		return
	}
	started := m.now()
	rec.Status = tuningRunRunning
	rec.StartedAt = &started
	if err := m.storeRecord(rec); err != nil {
		log.Printf("[tuning] %s: persist running status: %v", job.ID, err)
		return
	}
	err := m.runner(ctx, job)
	completed := m.now()
	rec.CompletedAt = &completed
	if ctx.Err() != nil {
		rec.Status = tuningRunInterrupted
		rec.Error = "tuning run interrupted by scheduler shutdown"
	} else if err != nil {
		rec.Status = tuningRunFailed
		rec.Error = err.Error()
	} else {
		rec.Status = tuningRunCompleted
		rec.Error = ""
	}
	if storeErr := m.storeRecord(rec); storeErr != nil {
		log.Printf("[tuning] %s: persist terminal status: %v", job.ID, storeErr)
		m.mu.Lock()
		m.unpersisted[rec.ID] = rec
		m.mu.Unlock()
		return
	}
	m.notifyTerminal(rec)
}

func (m *tuningRunManager) notifyTerminal(rec tuningRunRecord) {
	m.mu.RLock()
	hook := m.onTerminal
	m.mu.RUnlock()
	if hook != nil && rec.Origin != nil {
		hook(rec)
	}
}

func (m *tuningRunManager) setTerminalHook(hook func(tuningRunRecord)) {
	m.mu.Lock()
	m.onTerminal = hook
	m.mu.Unlock()
}

func (m *tuningRunManager) retryUnpersisted() {
	m.mu.Lock()
	pending := make([]tuningRunRecord, 0, len(m.unpersisted))
	for _, rec := range m.unpersisted {
		pending = append(pending, rec)
	}
	m.mu.Unlock()
	for _, rec := range pending {
		if err := m.storeRecord(rec); err != nil {
			log.Printf("[tuning] %s: retry persist terminal status: %v", rec.ID, err)
			continue
		}
		m.mu.Lock()
		delete(m.unpersisted, rec.ID)
		m.mu.Unlock()
		m.notifyTerminal(rec)
	}
}

func (m *tuningRunManager) unpersistedTerminal(id string) (tuningRunRecord, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	rec, ok := m.unpersisted[id]
	return rec, ok
}

func (m *tuningRunManager) releaseHold(id string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.released[id] = true
	m.mu.Unlock()
	m.pruneRetainedRuns()
}

func (m *tuningRunManager) heldRuns() []tuningRunRecord {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []tuningRunRecord
	for _, rec := range m.runs {
		if rec.Origin != nil && !m.released[rec.ID] {
			out = append(out, rec)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (m *tuningRunManager) storeRecord(rec tuningRunRecord) error {
	path := filepath.Join(m.rootDir, rec.ID, tuningRunRecordFile)
	if err := writeTuningJSON(path, rec); err != nil {
		return err
	}
	m.mu.Lock()
	m.runs[rec.ID] = rec
	m.mu.Unlock()
	if tuningRunStatusIsTerminal(rec.Status) {
		m.pruneRetainedRuns()
	}
	return nil
}

func tuningRunStatusIsTerminal(status tuningRunStatus) bool {
	switch status {
	case tuningRunCompleted, tuningRunFailed, tuningRunInterrupted, tuningRunRejected:
		return true
	default:
		return false
	}
}

func (m *tuningRunManager) setMaxRetainedRuns(n int) {
	if m == nil {
		return
	}
	if n < 0 {
		n = 0
	}
	m.mu.Lock()
	m.maxRetainedRuns = n
	m.mu.Unlock()
	m.pruneRetainedRuns()
}

func (m *tuningRunManager) pruneRetainedRuns() {
	if m == nil {
		return
	}
	m.mu.Lock()
	max := m.maxRetainedRuns
	if max <= 0 {
		m.mu.Unlock()
		return
	}
	terminal := make([]tuningRunRecord, 0, len(m.runs))
	for _, rec := range m.runs {
		if rec.Origin != nil && !m.released[rec.ID] {
			continue
		}
		if tuningRunStatusIsTerminal(rec.Status) {
			terminal = append(terminal, rec)
		}
	}
	if len(terminal) <= max {
		m.mu.Unlock()
		return
	}
	rootDir := m.rootDir
	m.mu.Unlock()

	type pruneCandidate struct {
		rec        tuningRunRecord
		hasResults bool
		retainedAt time.Time
	}
	cands := make([]pruneCandidate, len(terminal))
	for i, rec := range terminal {
		cands[i] = pruneCandidate{
			rec:        rec,
			hasResults: tuningRunDirHasResults(filepath.Join(rootDir, rec.ID)),
			retainedAt: tuningRunRetentionTime(rec),
		}
	}
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].hasResults != cands[j].hasResults {
			return !cands[i].hasResults && cands[j].hasResults
		}
		if !cands[i].retainedAt.Equal(cands[j].retainedAt) {
			return cands[i].retainedAt.Before(cands[j].retainedAt)
		}
		return cands[i].rec.ID < cands[j].rec.ID
	})
	toDelete := cands[:len(cands)-max]

	for _, cand := range toDelete {
		runDir := filepath.Join(rootDir, cand.rec.ID)
		if err := os.RemoveAll(runDir); err != nil {
			log.Printf("[tuning] prune run %s failed: %v", cand.rec.ID, err)
			continue
		}
		m.mu.Lock()
		delete(m.runs, cand.rec.ID)
		m.mu.Unlock()
	}
}

func tuningRunRetentionTime(rec tuningRunRecord) time.Time {
	if rec.CompletedAt != nil {
		return rec.CompletedAt.UTC()
	}
	return rec.CreatedAt.UTC()
}

func tuningRunDirHasResults(runDir string) bool {
	info, err := os.Stat(filepath.Join(runDir, tuningRunResultsFile))
	return err == nil && info.Mode().IsRegular() && info.Size() > 0
}

func (m *tuningRunManager) record(id string) (tuningRunRecord, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	rec, ok := m.runs[id]
	return rec, ok
}

func (m *tuningRunManager) list() []tuningRunRecord {
	m.mu.RLock()
	runs := make([]tuningRunRecord, 0, len(m.runs))
	for _, rec := range m.runs {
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

func (m *tuningRunManager) detail(id string) (tuningRunDetail, error) {
	if !validTuningRunID(id) {
		return tuningRunDetail{}, os.ErrNotExist
	}
	rec, ok := m.record(id)
	if !ok {
		return tuningRunDetail{}, os.ErrNotExist
	}
	runDir := filepath.Join(m.rootDir, id)
	var spec tuningRunSpec
	if err := readTuningJSON(filepath.Join(runDir, tuningRunSpecFile), &spec); err != nil {
		return tuningRunDetail{}, fmt.Errorf("read tuning spec: %w", err)
	}
	detail := tuningRunDetail{Run: rec, Spec: spec}
	if err := readOptionalTuningMap(filepath.Join(runDir, tuningRunProgressFile), &detail.Progress); err != nil {
		return tuningRunDetail{}, fmt.Errorf("read tuning progress: %w", err)
	}
	if err := readOptionalTuningMap(filepath.Join(runDir, tuningRunResultsFile), &detail.Results); err != nil {
		return tuningRunDetail{}, fmt.Errorf("read tuning results: %w", err)
	}
	return detail, nil
}

func readOptionalTuningMap(path string, dst *map[string]any) error {
	err := readTuningJSON(path, dst)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func newTuningRunID(now time.Time) (string, error) {
	random := make([]byte, 6)
	if _, err := rand.Read(random); err != nil {
		return "", fmt.Errorf("generate tuning run id: %w", err)
	}
	return now.UTC().Format("20060102T150405000000000Z") + "-" + hex.EncodeToString(random), nil
}

func validTuningRunID(id string) bool {
	if len(id) < 20 || len(id) > 80 || strings.Contains(id, "..") {
		return false
	}
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || r == '-' {
			continue
		}
		return false
	}
	return true
}

func validTuningRunStatus(status tuningRunStatus) bool {
	switch status {
	case tuningRunQueued, tuningRunRunning, tuningRunCompleted,
		tuningRunFailed, tuningRunInterrupted, tuningRunRejected:
		return true
	default:
		return false
	}
}

func writeTuningJSON(path string, value any) (retErr error) {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tuning-json-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer func() {
		if retErr != nil {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	enc := json.NewEncoder(tmp)
	enc.SetIndent("", "  ")
	if err := enc.Encode(value); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	if dirHandle, err := os.Open(dir); err == nil {
		_ = dirHandle.Sync()
		_ = dirHandle.Close()
	}
	return nil
}

func readTuningJSON(path string, dst any) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	dec := json.NewDecoder(io.LimitReader(f, 64<<20))
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return errors.New("trailing data after JSON document")
	}
	return nil
}

var tuningProcessSpawner = func(ctx context.Context, script string, args []string, env map[string]string) ([]byte, []byte, error) {
	return spawnPythonProcessWithEnv(ctx, script, args, nil, 0, env)
}

func runTuningProcess(ctx context.Context, job tuningRunJob) error {
	args := []string{"--config", job.ConfigPath}
	for _, strategyID := range job.Spec.StrategyIDs {
		args = append(args, "--strategy", strategyID)
	}
	args = append(args, "--out-dir", job.RunDir,
		"--json", filepath.Join(job.RunDir, tuningRunResultsFile))
	if len(job.Spec.Overrides) > 0 {
		args = append(args, "--overrides", filepath.Join(job.RunDir, tuningRunOverridesFile))
	}
	if job.Spec.Origin != nil {
		args = append(args, "--expected-config-sha256", job.Spec.ExpectedConfigSHA256,
			"--evidence-before", job.Spec.EvidenceBefore, "--improvement-rank")
	}
	env, envErr := tuningWorkerEnv(job)
	if envErr != nil {
		return envErr
	}
	_, stderr, processErr := tuningProcessSpawner(job.Lease.context(ctx), pythonTuningScript, args, env)
	resultsPath := filepath.Join(job.RunDir, tuningRunResultsFile)
	results, resultsErr := readTuningResults(resultsPath)
	if processErr != nil {
		if resultsErr == nil {
			if summary := tuningFailureSummary(results); summary != "" {
				return fmt.Errorf("tune_live failed: %w (results: %s)", processErr, summary)
			}
		}
		return fmt.Errorf("tune_live failed: %w (stderr: %s)", processErr, firstLine(stderr))
	}
	if resultsErr != nil {
		return resultsErr
	}
	return nil
}

func readTuningResults(path string) (map[string]any, error) {
	var results map[string]any
	if err := readTuningJSON(path, &results); err != nil {
		return nil, fmt.Errorf("read tuning results %s: %w", path, err)
	}
	if _, err := tuningResultsSchemaVersion(results); err != nil {
		return nil, fmt.Errorf("tuning results %s: %w", path, err)
	}
	if _, ok := results["strategies"].([]any); !ok {
		return nil, fmt.Errorf("tuning results %s missing strategies array", path)
	}
	return results, nil
}

func tuningFailureSummary(results map[string]any) string {
	strategies, _ := results["strategies"].([]any)
	parts := make([]string, 0, len(strategies))
	usedRunes := 0
	for i, raw := range strategies {
		strategy, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		id := tuningSummaryString(strategy["strategy_id"])
		if id == "" {
			id = fmt.Sprintf("strategy[%d]", i)
		}
		status := tuningSummaryString(strategy["status"])
		detail := tuningSummaryString(strategy["error"])
		if detail == "" {
			detail = tuningSummaryString(strategy["reason"])
		}
		var part string
		switch {
		case status != "" && detail != "":
			part = fmt.Sprintf("%s [%s]: %s", id, status, detail)
		case detail != "":
			part = fmt.Sprintf("%s: %s", id, detail)
		case status != "":
			part = fmt.Sprintf("%s: %s", id, status)
		default:
			continue
		}
		separatorRunes := 0
		if len(parts) > 0 {
			separatorRunes = 2
		}
		if usedRunes+separatorRunes+len([]rune(part)) > tuningFailureSummaryMaxRunes {
			parts = append(parts, fmt.Sprintf("%d additional strategy result(s) omitted", len(strategies)-i))
			break
		}
		parts = append(parts, part)
		usedRunes += separatorRunes + len([]rune(part))
	}
	summary := strings.Join(parts, "; ")
	runes := []rune(summary)
	if len(runes) > tuningFailureSummaryMaxRunes {
		return string(runes[:tuningFailureSummaryMaxRunes-1]) + "…"
	}
	return summary
}

func tuningSummaryString(value any) string {
	text, ok := value.(string)
	if !ok {
		return ""
	}
	text = strings.Join(strings.Fields(text), " ")
	runes := []rune(text)
	if len(runes) <= tuningFailureDetailMaxRunes {
		return text
	}
	return string(runes[:tuningFailureDetailMaxRunes-1]) + "…"
}

func validateTuningStartRequest(req tuningStartRequest, strategies []StrategyConfig) (tuningRunSpec, error) {
	if len(req.StrategyIDs) == 0 {
		return tuningRunSpec{}, errors.New("strategy_ids must contain at least one strategy id")
	}
	known := make(map[string]struct{}, len(strategies))
	for _, sc := range strategies {
		known[sc.ID] = struct{}{}
	}
	selected := make(map[string]struct{}, len(req.StrategyIDs))
	strategyIDs := make([]string, 0, len(req.StrategyIDs))
	for _, rawID := range req.StrategyIDs {
		id := strings.TrimSpace(rawID)
		if id == "" {
			return tuningRunSpec{}, errors.New("strategy_ids must not contain blank ids")
		}
		if _, duplicate := selected[id]; duplicate {
			return tuningRunSpec{}, fmt.Errorf("duplicate strategy id %q", id)
		}
		if _, ok := known[id]; !ok {
			return tuningRunSpec{}, fmt.Errorf("unknown strategy %q", id)
		}
		selected[id] = struct{}{}
		strategyIDs = append(strategyIDs, id)
	}
	overridesCopy := make(map[string]tuningStrategyOverrides, len(req.Overrides))
	ids := make([]string, 0, len(req.Overrides))
	for id := range req.Overrides {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if _, ok := selected[id]; !ok {
			return tuningRunSpec{}, fmt.Errorf("override strategy %q is not selected", id)
		}
		decoded, err := decodeTuningStrategyOverride(id, req.Overrides[id])
		if err != nil {
			return tuningRunSpec{}, err
		}
		overridesCopy[id] = decoded
	}
	return tuningRunSpec{SchemaVersion: tuningRunSchemaVersion,
		StrategyIDs: strategyIDs, Overrides: overridesCopy}, nil
}

func (ss *StatusServer) tuningStrategySnapshot() []StrategyConfig {
	ss.strategiesMu.RLock()
	defer ss.strategiesMu.RUnlock()
	return append([]StrategyConfig(nil), ss.strategies...)
}

func (ss *StatusServer) handleAPITuningRuns(w http.ResponseWriter, r *http.Request) {
	if ss.rejectIfDraining(w) {
		return
	}
	switch r.Method {
	case http.MethodGet:
		if !ss.requireAPIAuth(w, r) {
			return
		}
		if ss.tuning == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "tuning service unavailable")
			return
		}
		writeJSON(w, map[string]any{"runs": ss.tuning.list()})
	case http.MethodPost:
		if !ss.requireMutatingAPIAuth(w, r) || !requireJSONContentType(w, r) || !requireSameOrigin(w, r) {
			return
		}
		if ss.tuning == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "tuning service unavailable")
			return
		}
		var req tuningStartRequest
		dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid json body: "+err.Error())
			return
		}
		if err := dec.Decode(&struct{}{}); err != io.EOF {
			writeJSONError(w, http.StatusBadRequest, "invalid json body: trailing data")
			return
		}
		spec, err := validateTuningStartRequest(req, ss.tuningStrategySnapshot())
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		if provenance := r.Header.Get(tradeFeedbackResearchHeader); provenance != "" {
			if rerr := ss.verifyTradeFeedbackResearchLaunch(r.Context(), provenance, tradeRunSpecView{StrategyIDs: spec.StrategyIDs, Overrides: spec.Overrides}); rerr != nil {
				writeJSONError(w, rerr.Status, rerr.Msg+"; no tuning run was started")
				return
			}
		}
		rec, err := ss.tuning.enqueue(spec)
		if pythonToolUnavailable(err) {
			writeJSONError(w, http.StatusServiceUnavailable, err.Error()+"; no tuning run was started")
			return
		}
		if errors.Is(err, errTuningQueueFull) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": err.Error(), "run": rec})
			return
		}
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(rec)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (ss *StatusServer) handleAPITuningRun(w http.ResponseWriter, r *http.Request) {
	if ss.rejectIfDraining(w) {
		return
	}
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if !ss.requireAPIAuth(w, r) {
		return
	}
	if ss.tuning == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "tuning service unavailable")
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/api/tuning/runs/")
	if id == "" || strings.Contains(id, "/") {
		writeJSONError(w, http.StatusNotFound, "tuning run not found")
		return
	}
	detail, err := ss.tuning.detail(id)
	if errors.Is(err, os.ErrNotExist) {
		if ss.tuningActivation != nil && validTuningRunID(id) {
			if ops := ss.tuningActivation.statusesForRun(id); len(ops) > 0 {
				writeJSON(w, tuningRunDetail{Run: tuningRunRecord{ID: id, Status: "pruned",
					Error: "the run's artifacts are gone; its activation status is kept by the scheduler"}, Activations: ops})
				return
			}
		}
		writeJSONError(w, http.StatusNotFound, "tuning run not found")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	overlayTuningApplyEligibility(&detail, ss.configPath, ss.tuning)
	overlayTypedApplyEligibility(&detail, ss.configPath, ss.tuningActivation)
	if ss.tuningActivation != nil {
		detail.Activations = ss.tuningActivation.statusesForRun(id)
	}
	writeJSON(w, detail)
}
