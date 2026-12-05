package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	diMomentumScript         = "shared_scripts/di_momentum_eval.py"
	diMomentumChildTimeout   = 20 * time.Second
	diMomentumSendTimeout    = 10 * time.Second
	diMomentumSenderQueueLen = 16
)

type diMomentumCalcResult struct {
	ID                 string  `json:"id"`
	OK                 bool    `json:"ok"`
	Reason             string  `json:"reason,omitempty"`
	ADX                float64 `json:"adx"`
	PlusDI             float64 `json:"plus_di"`
	MinusDI            float64 `json:"minus_di"`
	ATR                float64 `json:"atr"`
	BarOpenMs          int64   `json:"bar_open_ms"`
	BoundaryMs         int64   `json:"boundary_ms"`
	Rows               int     `json:"rows"`
	FormingRowsDropped int     `json:"forming_rows_dropped"`
	InputSHA256        string  `json:"input_sha256"`
	CalcVersion        string  `json:"calc_version"`
	Period             int     `json:"period"`
	Close              float64 `json:"close"`
	ClosureRule        string  `json:"closure_rule"`
	ATRPeriod          int     `json:"atr_period"`
	ATRMethod          string  `json:"atr_method"`
}

type diMomentumCalcKey struct {
	Key    marketFeedKey
	Period int
}

type diMomentumCalc struct {
	Result      diMomentumCalcResult
	Reason      string
	Provenance  string
	FeedKey     marketFeedKey
	ReachReason string

	SourceClass  string
	SourceDetail string
}

type diMomentumDeps struct {
	Mu        *sync.RWMutex
	State     *AppState
	Config    *Config
	Store     *diMomentumStore
	Notifier  *MultiNotifier
	Registry  *diMomentumRegistry
	Views     *diMomentumViewStore
	Reach     *diMomentumReachHolder
	Outcome   *DIMomentumOutcomeConfig
	RunPython func(ctx context.Context, stdin []byte) ([]byte, error)
	Now       func() time.Time
	Hook      func(stage string, key diMomentumProfileKey)
	Logf      func(format string, a ...any)
}

type diMomentumTrack struct {
	epoch           uint64
	observedOther   bool
	firstSeen       bool
	activation      *diMomentumActivation
	failing         bool
	lastPositionID  string
	reach           *diMomentumReachSnapshot
	reachActivation string
}

type diMomentumSendTask struct {
	ProcID    string
	AttemptID string
	EventID   string
	Dest      diMomentumDestination
	Content   string
	Note      string
}

type diMomentumWorker struct {
	deps   diMomentumDeps
	queue  chan diMomentumJob
	tracks map[diMomentumProfileKey]*diMomentumTrack

	sendersMu sync.Mutex
	senders   map[string]chan diMomentumSendTask
	sendWG    sync.WaitGroup
	ctx       context.Context

	captures  atomic.Int64
	overloads atomic.Int64
	children  atomic.Int64
	disabled  atomic.Bool
}

func newDIMomentumWorker(deps diMomentumDeps) *diMomentumWorker {
	if deps.Now == nil {
		deps.Now = time.Now
	}
	if deps.Logf == nil {
		deps.Logf = func(format string, a ...any) { fmt.Printf(format+"\n", a...) }
	}
	if deps.Views == nil {
		deps.Views = globalDIMomentumViews
	}
	if deps.RunPython == nil {
		deps.RunPython = runDIMomentumChild
	}
	return &diMomentumWorker{
		deps:    deps,
		queue:   make(chan diMomentumJob, 1),
		tracks:  make(map[diMomentumProfileKey]*diMomentumTrack),
		senders: make(map[string]chan diMomentumSendTask),
		ctx:     context.Background(),
	}
}

func (w *diMomentumWorker) enqueue(job diMomentumJob) bool {
	if w == nil {
		return false
	}
	select {
	case w.queue <- job:
		return true
	default:
		w.overloads.Add(1)
		w.deps.Logf("[di-momentum] cycle=%d overload: the previous job is still queued; this cycle's advisory work is dropped (trading unaffected)", job.Cycle)
		return false
	}
}

func (w *diMomentumWorker) run(ctx context.Context) {
	w.ctx = ctx
	for {
		select {
		case <-ctx.Done():
			return
		case job := <-w.queue:
			w.process(ctx, job)
		}
	}
}

func runDIMomentumChild(ctx context.Context, stdin []byte) ([]byte, error) {
	workDir := filepath.Join(os.TempDir(), fmt.Sprintf("go-trader-di-momentum-%d", os.Getpid()))
	for _, sub := range []string{"tmp", "pycache", "cache", "home"} {
		if err := os.MkdirAll(filepath.Join(workDir, sub), 0o700); err != nil {
			return nil, fmt.Errorf("prepare advisory child workdir: %w", err)
		}
	}
	stdout, stderr, err := spawnPythonProcessAllowlisted(ctx, diMomentumScript, nil, stdin, diMomentumChildTimeout,
		pythonAllowlistEnv{WorkDir: workDir}, pythonOutputLimits{Stdout: 1 << 20, Stderr: 64 << 10})
	if err != nil {
		msg := strings.TrimSpace(string(stderr))
		if msg == "" {
			msg = strings.TrimSpace(string(stdout))
		}
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return nil, fmt.Errorf("advisory child failed: %v: %s", err, msg)
	}
	return stdout, nil
}

type diMomentumEnvelopeJob struct {
	ID        string `json:"id"`
	Frame     string `json:"frame"`
	Timeframe string `json:"timeframe"`
	Period    int    `json:"period"`
	CutoffMs  int64  `json:"cutoff_ms"`
}

type diMomentumEnvelopeFrame struct {
	Rows   [][6]float64       `json:"rows"`
	Timing *marketFrameTiming `json:"timing"`
}

func diMomentumEnvelopeRows(f marketFrame) [][6]float64 {
	out := make([][6]float64, 0, len(f.Rows))
	for _, r := range f.Rows {
		out = append(out, [6]float64{float64(r.TimestampMs), r.Open, r.High, r.Low, r.Close, r.Volume})
	}
	return out
}

func (w *diMomentumWorker) calculate(ctx context.Context, job diMomentumJob) map[diMomentumCalcKey]diMomentumCalc {
	out := make(map[diMomentumCalcKey]diMomentumCalc)
	frameIDs := make(map[marketFeedKey]string)
	frames := make(map[string]diMomentumEnvelopeFrame)
	var envJobs []diMomentumEnvelopeJob
	expected := make(map[string]diMomentumCalcKey)
	for _, it := range job.Items {
		if it.Flat {
			continue
		}
		for _, p := range it.Profiles {
			key := feedKeyFor(it.FeedSymbol, p.Profile.Timeframe)
			ck := diMomentumCalcKey{Key: key, Period: p.Profile.Period}
			if _, done := out[ck]; done {
				continue
			}
			ref := job.Frames[key]
			if ref == nil || ref.Provenance == "" {
				reason := "no frame captured"
				if ref != nil && ref.Reason != "" {
					reason = ref.Reason
				}
				out[ck] = diMomentumCalc{Reason: reason}
				continue
			}
			fid, ok := frameIDs[key]
			if !ok {
				fid = fmt.Sprintf("f%d", len(frameIDs))
				frameIDs[key] = fid
				frames[fid] = diMomentumEnvelopeFrame{Rows: diMomentumEnvelopeRows(ref.Frame), Timing: ref.Frame.Timing}
			}
			id := fmt.Sprintf("j%d", len(envJobs))
			envJobs = append(envJobs, diMomentumEnvelopeJob{ID: id, Frame: fid, Timeframe: p.Profile.Timeframe, Period: p.Profile.Period, CutoffMs: job.CutoffMs})
			expected[id] = ck
			out[ck] = diMomentumCalc{Reason: "pending", Provenance: ref.Provenance}
		}
	}
	if len(envJobs) == 0 {
		return out
	}
	stdin, err := json.Marshal(map[string]any{"version": 1, "jobs": envJobs, "frames": frames})
	if err != nil {
		for _, ck := range expected {
			out[ck] = diMomentumCalc{Reason: "envelope could not be built"}
		}
		return out
	}
	w.children.Add(1)
	if w.deps.Hook != nil {
		w.deps.Hook("child", diMomentumProfileKey{})
	}
	raw, err := w.deps.RunPython(ctx, stdin)
	var doc struct {
		Version     int                    `json:"version"`
		CalcVersion string                 `json:"calc_version"`
		Results     []diMomentumCalcResult `json:"results"`
	}
	if err == nil {
		if jerr := json.Unmarshal(raw, &doc); jerr != nil {
			err = fmt.Errorf("invalid advisory child output: %v", jerr)
		} else if doc.Version != 1 || doc.CalcVersion != diMomentumCalcVersion {
			err = fmt.Errorf("advisory child answered version %d/%q", doc.Version, doc.CalcVersion)
		}
	}
	if err != nil {
		for _, ck := range expected {
			prev := out[ck]
			out[ck] = diMomentumCalc{Reason: err.Error(), Provenance: prev.Provenance}
		}
		return out
	}
	seen := make(map[string]bool)
	for _, r := range doc.Results {
		ck, ok := expected[r.ID]
		if !ok || seen[r.ID] {
			continue
		}
		seen[r.ID] = true
		prev := out[ck]
		if !r.OK {
			out[ck] = diMomentumCalc{Reason: "calculation hold: " + r.Reason, Provenance: prev.Provenance}
			continue
		}
		if why := validateDIMomentumResult(r, ck, job.CutoffMs); why != "" {
			out[ck] = diMomentumCalc{Reason: "invalid result: " + why, Provenance: prev.Provenance}
			continue
		}
		reachWhy, class, detail := "", "", ""
		if ref := job.Frames[ck.Key]; ref != nil {
			reachWhy = diMomentumReachInputReason(r, ref.Frame)
			class, detail = ref.SourceClass, ref.SourceDetail
		} else {
			reachWhy = "no frame to verify the close"
		}
		out[ck] = diMomentumCalc{Result: r, Provenance: prev.Provenance, FeedKey: ck.Key, ReachReason: reachWhy, SourceClass: class, SourceDetail: detail}
	}
	for id, ck := range expected {
		if !seen[id] {
			prev := out[ck]
			out[ck] = diMomentumCalc{Reason: "the advisory child returned no result", Provenance: prev.Provenance}
		}
	}
	return out
}

func validateDIMomentumResult(r diMomentumCalcResult, ck diMomentumCalcKey, cutoffMs int64) string {
	interval, ok := hlCandleIntervalMs(ck.Key.Timeframe)
	if !ok || interval <= 0 {
		return "unknown interval"
	}
	if r.CalcVersion != diMomentumCalcVersion {
		return "calculation version " + r.CalcVersion
	}
	if r.Period != ck.Period {
		return fmt.Sprintf("period echo %d", r.Period)
	}
	for _, v := range []float64{r.ADX, r.PlusDI, r.MinusDI} {
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 100 {
			return "indicator outside 0..100"
		}
	}
	if math.IsNaN(r.ATR) || math.IsInf(r.ATR, 0) || r.ATR < 0 {
		return "atr is not a finite non-negative value"
	}
	boundary := (cutoffMs / interval) * interval
	if r.BoundaryMs != boundary || r.BarOpenMs != boundary-interval {
		return fmt.Sprintf("bar boundary %d is not the expected %d", r.BoundaryMs, boundary)
	}
	if r.Rows != diMomentumRequiredRows(ck.Period) {
		return fmt.Sprintf("row count %d", r.Rows)
	}
	return ""
}

func diMomentumDirection(adx, plusDI, minusDI, threshold float64) string {
	if !(adx > threshold) || plusDI == minusDI {
		return "neutral"
	}
	if plusDI > minusDI {
		return "up"
	}
	return "down"
}

func diMomentumStateFor(direction, side string) string {
	long := strings.EqualFold(side, "long") || strings.EqualFold(side, "buy")
	switch {
	case direction == "neutral":
		return diMomentumStateNeutral
	case (direction == "up") == long:
		return diMomentumStateWith
	default:
		return diMomentumStateAgainst
	}
}

func (w *diMomentumWorker) senderFor(backend string) chan diMomentumSendTask {
	w.sendersMu.Lock()
	defer w.sendersMu.Unlock()
	if ch := w.senders[backend]; ch != nil {
		return ch
	}
	ch := make(chan diMomentumSendTask, diMomentumSenderQueueLen)
	w.senders[backend] = ch
	w.sendWG.Add(1)
	go func() {
		defer w.sendWG.Done()
		for {
			select {
			case <-w.ctx.Done():
				return
			case task := <-ch:
				w.deliver(task)
			}
		}
	}()
	return ch
}

func (w *diMomentumWorker) deliver(task diMomentumSendTask) {
	ctx, cancel := context.WithTimeout(w.ctx, diMomentumSendTimeout)
	res := diMomentumDeliver(ctx, task.Dest, task.Content)
	cancel()
	if task.Note != "" {
		if res.Detail == "" {
			res.Detail = task.Note
		} else {
			res.Detail += "; " + task.Note
		}
	}
	w.deps.Logf("[di-momentum] %s event=%s backend=%s outcome=%s %s", task.ProcID, task.EventID[:12], task.Dest.Backend, res.Outcome, res.Detail)
	if err := w.deps.Store.recordAttempt(task.ProcID, w.admittedRoles(), task.AttemptID, res.Outcome, res.Detail); err != nil {
		w.deps.Logf("[di-momentum] %s event=%s backend=%s result not recorded (%v); the attempt stays reserved and reads as unknown after restart", task.ProcID, task.EventID[:12], task.Dest.Backend, err)
	}
}

func (w *diMomentumWorker) admittedRoles() map[storageRole]bool {
	w.deps.Mu.RLock()
	defer w.deps.Mu.RUnlock()
	return w.admittedRolesLocked()
}

func (w *diMomentumWorker) admittedRolesLocked() map[storageRole]bool {
	out := make(map[storageRole]bool)
	if w.deps.Store == nil || w.deps.Store.st == nil || w.deps.Config == nil {
		return out
	}
	for _, sc := range w.deps.Config.Strategies {
		if !diMomentumEnabled(sc) {
			continue
		}
		if db, err := w.deps.Store.st.dbForStrategy(sc.ID); err == nil {
			out[db.storageRoleOf()] = true
		}
	}
	return out
}

func diMomentumSortedTrackKeys(m map[diMomentumProfileKey]*diMomentumTrack) []diMomentumProfileKey {
	keys := make([]diMomentumProfileKey, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].StrategyID != keys[j].StrategyID {
			return keys[i].StrategyID < keys[j].StrategyID
		}
		return keys[i].Profile < keys[j].Profile
	})
	return keys
}
