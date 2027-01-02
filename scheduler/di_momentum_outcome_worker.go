package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime/debug"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

const (
	diMomentumOutcomeTick        = 30 * time.Second
	diMomentumOutcomePassBudget  = 10 * time.Second
	diMomentumOutcomePageSize    = 32
	diMomentumOutcomeMaxJobBars  = 1024
	diMomentumOutcomePruneEvery  = time.Minute
	diMomentumOutcomeDayMs       = int64(24 * time.Hour / time.Millisecond)
	diMomentumOutcomeHoldNoBars  = "no verified closed bars after the cursor"
	diMomentumOutcomeHoldChanged = "a consumed bar changed in a later publication"

	diMomentumOutcomeAbsentPublications = 3
	diMomentumOutcomeAbsentGraceFloor   = 24 * time.Hour
	diMomentumOutcomeAbsentGraceBars    = 4
)

func diMomentumOutcomeAbsentGraceMs(intervalMs int64) int64 {
	return max(int64(diMomentumOutcomeAbsentGraceFloor/time.Millisecond), int64(diMomentumOutcomeAbsentGraceBars)*intervalMs)
}

type diMomentumOutcomeGateEntry struct {
	Enabled bool
	Gen     uint64
}

type diMomentumOutcomeGate struct {
	mu sync.Mutex
	m  atomic.Pointer[map[string]diMomentumOutcomeGateEntry]
}

func newDIMomentumOutcomeGate(cfg *Config) *diMomentumOutcomeGate {
	g := &diMomentumOutcomeGate{}
	g.rebuild(cfg)
	return g
}

func (g *diMomentumOutcomeGate) rebuild(cfg *Config) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	prev := map[string]diMomentumOutcomeGateEntry{}
	if p := g.m.Load(); p != nil {
		prev = *p
	}
	next := make(map[string]diMomentumOutcomeGateEntry, len(prev))
	if cfg != nil {
		for _, sc := range cfg.Strategies {
			en := diMomentumEnabled(sc)
			e, ok := prev[sc.ID]
			if !ok || e.Enabled != en {
				e.Gen++
				e.Enabled = en
			}
			next[sc.ID] = e
		}
	}
	for id, e := range prev {
		if _, kept := next[id]; kept {
			continue
		}
		if e.Enabled {
			e.Gen++
			e.Enabled = false
		}
		next[id] = e
	}
	g.m.Store(&next)
}

func (g *diMomentumOutcomeGate) load() map[string]diMomentumOutcomeGateEntry {
	if g == nil {
		return nil
	}
	if p := g.m.Load(); p != nil {
		return *p
	}
	return nil
}

func (g *diMomentumOutcomeGate) admit(id string, gen uint64) error {
	e, ok := g.load()[id]
	if !ok || !e.Enabled || e.Gen != gen {
		return errDIMomentumOutcomeFenced
	}
	return nil
}

type diMomentumOutcomeLane struct {
	store    *diMomentumStore
	ev       *diMomentumOutcomeEvidence
	gate     *diMomentumOutcomeGate
	policy   DIMomentumOutcomeConfig
	engine   func() diMomentumEngineSelection
	childRun func(ctx context.Context, stdin []byte) ([]byte, error)
	now      func() time.Time
	logf     func(format string, a ...any)
	hook     func(stage string)

	tick        time.Duration
	passBudget  time.Duration
	pageSize    int
	maxJobBars  int
	pruneEvery  time.Duration
	cursors     map[storageRole]string
	lastPrune   map[storageRole]time.Time
	off         atomic.Bool
	passes      atomic.Int64
	childCalls  atomic.Int64
	loggedHolds map[string]string
}

type diMomentumOutcomePassStats struct {
	Scanned   int
	Jobs      int
	Advanced  int
	Finalized int
	Deferred  int
	Fenced    int
	Stale     int
	Pruned    int64
	Errors    []string
}

func newDIMomentumOutcomeLane(store *diMomentumStore, ev *diMomentumOutcomeEvidence, gate *diMomentumOutcomeGate, policy DIMomentumOutcomeConfig,
	logf func(format string, a ...any)) *diMomentumOutcomeLane {
	if logf == nil {
		logf = func(format string, a ...any) { fmt.Printf(format+"\n", a...) }
	}
	return &diMomentumOutcomeLane{
		store: store, ev: ev, gate: gate, policy: policy, engine: currentDIMomentumEngine, childRun: runDIMomentumChild, now: time.Now, logf: logf,
		tick: diMomentumOutcomeTick, passBudget: diMomentumOutcomePassBudget, pageSize: diMomentumOutcomePageSize,
		maxJobBars: diMomentumOutcomeMaxJobBars, pruneEvery: diMomentumOutcomePruneEvery,
		cursors: make(map[storageRole]string), lastPrune: make(map[storageRole]time.Time), loggedHolds: make(map[string]string),
	}
}

func (l *diMomentumOutcomeLane) run(ctx context.Context) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		case <-l.ev.wake:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		}
		if l.off.Load() {
			return
		}
		l.safePass(ctx)
		timer.Reset(l.tick)
	}
}

func (l *diMomentumOutcomeLane) safePass(ctx context.Context) (st diMomentumOutcomePassStats) {
	defer func() {
		if r := recover(); r != nil {
			l.off.Store(true)
			l.ev.disable("the outcome lane stopped")
			l.logf("[di-momentum] WARN: outcome lane stopped by a panic (%v); outcome rows stay pending until restart (warnings and trading unaffected)\n%s", r, debug.Stack())
		}
	}()
	return l.pass(ctx)
}

type diMomentumOutcomeWork struct {
	row       diMomentumOutcomeRow
	gen       uint64
	db        *StateDB
	view      diMomentumEvidenceView
	jobID     string
	hold      string
	result    *diMomentumOutcomeChildResult
	childErr  string
	truncated bool
}

type diMomentumOutcomeEnvelopeJob struct {
	ID           string                  `json:"id"`
	Frame        string                  `json:"frame"`
	Timeframe    string                  `json:"timeframe"`
	CutoffMs     int64                   `json:"cutoff_ms"`
	IntervalMs   int64                   `json:"interval_ms"`
	Direction    string                  `json:"direction"`
	RuleVersion  string                  `json:"rule_version"`
	HorizonBars  int                     `json:"horizon_bars"`
	PullbackATR  float64                 `json:"pullback_atr"`
	StopATR      *float64                `json:"stop_atr"`
	StopOmitted  string                  `json:"stop_omitted"`
	AnchorOpenMs int64                   `json:"anchor_open_ms"`
	AnchorClose  float64                 `json:"anchor_close"`
	ATR          float64                 `json:"atr"`
	Cursor       diMomentumOutcomeCursor `json:"cursor"`
}

type diMomentumOutcomeChildResult struct {
	ID          string                     `json:"id"`
	OK          bool                       `json:"ok"`
	Reason      string                     `json:"reason,omitempty"`
	RuleVersion string                     `json:"rule_version"`
	Cursor      diMomentumOutcomeCursor    `json:"cursor"`
	Advanced    int                        `json:"advanced"`
	Hold        string                     `json:"hold"`
	Terminal    *diMomentumOutcomeTerminal `json:"terminal"`
}

func (l *diMomentumOutcomeLane) owned() (map[storageRole]map[string]string, bool) {
	out := make(map[storageRole]map[string]string)
	complete := true
	st := l.store.st
	if st == nil {
		return out, complete
	}
	gate := l.gate.load()
	ids := make([]string, 0, len(gate))
	for id, e := range gate {
		if e.Enabled {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	for _, id := range ids {
		db, role, err := l.store.outcomeDB(id, nil)
		if err != nil {
			complete = false
			continue
		}
		sid, err := db.toStorageID(id)
		if err != nil {
			complete = false
			continue
		}
		if out[role] == nil {
			out[role] = make(map[string]string)
		}
		out[role][sid] = id
	}
	return out, complete
}

func (l *diMomentumOutcomeLane) pass(ctx context.Context) diMomentumOutcomePassStats {
	engine := l.engine()
	var stats diMomentumOutcomePassStats
	l.passes.Add(1)
	deadline := time.Now().Add(l.passBudget)
	gate := l.gate.load()
	owned, complete := l.owned()
	roles := make([]string, 0, len(owned))
	for r := range owned {
		roles = append(roles, string(r))
	}
	sort.Strings(roles)
	watch := make(map[diMomentumSeriesKey]bool)
	present := make(map[storageRole]bool)
	var work []*diMomentumOutcomeWork
	for _, rs := range roles {
		role := storageRole(rs)
		ids := owned[role]
		var anyID string
		for _, id := range ids {
			anyID = id
			break
		}
		db, _, err := l.store.outcomeDB(anyID, nil)
		if err != nil {
			complete = false
			stats.Errors = append(stats.Errors, err.Error())
			continue
		}
		scan, err := l.store.scanPendingOutcomes(ctx, db, role, ids, l.cursors[role], l.pageSize)
		if err != nil {
			if !errors.Is(err, errDIMomentumOutcomeNoSchema) {
				complete = false
				stats.Errors = append(stats.Errors, fmt.Sprintf("%s scan: %v", role, err))
			}
			continue
		}
		l.cursors[role] = scan.Next
		present[role] = true
		for _, s := range scan.Series {
			watch[s] = true
		}
		for _, r := range scan.Rows {
			stats.Scanned++
			work = append(work, &diMomentumOutcomeWork{row: r, gen: gate[r.ProcID].Gen, db: db})
		}
	}
	if !complete {
		for _, sk := range l.ev.watched() {
			watch[sk] = true
		}
	}
	l.ev.setWatch(watch)
	if l.hook != nil {
		l.hook("scanned")
	}
	envJobs := make([]diMomentumOutcomeEnvelopeJob, 0, len(work))
	frames := make(map[string]diMomentumEnvelopeFrame)
	for i, w := range work {
		r := w.row
		from := r.AnchorOpenMs + r.IntervalMs
		if r.Cursor.BarsDone > 0 {
			from = r.Cursor.LastOpenMs
		}
		to := r.AnchorOpenMs + int64(r.HorizonBars)*r.IntervalMs
		limit := r.HorizonBars - r.Cursor.BarsDone + 1
		if limit > l.maxJobBars {
			limit = l.maxJobBars
		}
		w.view = l.ev.view(r.series(), r.AnchorOpenMs+r.IntervalMs, from, to, limit)
		w.truncated = len(w.view.Bars) >= limit && limit < r.HorizonBars-r.Cursor.BarsDone+1
		if w.view.ConflictAt != 0 && w.view.ConflictAt <= r.Cursor.LastOpenMs {
			w.hold = diMomentumOutcomeHoldChanged
			continue
		}
		next := r.AnchorOpenMs + int64(r.Cursor.BarsDone+1)*r.IntervalMs
		fresh := false
		for _, b := range w.view.Bars {
			if b.OpenMs == next {
				fresh = true
				break
			}
		}
		if !fresh {
			switch {
			case w.view.Unserved != "":
				w.hold = w.view.Unserved
			case len(w.view.Bars) > 0 && w.view.Bars[len(w.view.Bars)-1].OpenMs > next:
				w.hold = fmt.Sprintf("no verified closed bar opening at %d", next)
			default:
				w.hold = diMomentumOutcomeHoldNoBars
			}
			continue
		}
		if err := l.gate.admit(r.ProcID, w.gen); err != nil {
			w.childErr = err.Error()
			continue
		}
		w.jobID = fmt.Sprintf("o%d", i)
		frames[w.jobID] = diMomentumOutcomeFrame(w.view.Bars, r.IntervalMs)
		envJobs = append(envJobs, diMomentumOutcomeEnvelopeJob{
			ID: w.jobID, Frame: w.jobID, Timeframe: r.FeedKey.Timeframe, CutoffMs: w.view.InspectedCutoffMs, IntervalMs: r.IntervalMs,
			Direction: r.Direction, RuleVersion: r.RuleVersion, HorizonBars: r.HorizonBars, PullbackATR: r.PullbackATR, StopATR: r.StopATR,
			StopOmitted: r.StopOmitted, AnchorOpenMs: r.AnchorOpenMs, AnchorClose: r.ClosePx, ATR: r.ATR, Cursor: r.Cursor,
		})
	}
	stats.Jobs = len(envJobs)
	budgetHit := false
	if len(envJobs) > 0 {
		results, failures, err := l.calculate(ctx, engine, envJobs, frames, deadline)
		if err != nil && !pythonToolUnavailable(err) {
			budgetHit = true
			stats.Errors = append(stats.Errors, err.Error())
		}
		for _, w := range work {
			if w.jobID == "" {
				continue
			}
			if err != nil {
				w.childErr = err.Error()
				continue
			}
			if why, failed := failures[w.jobID]; failed {
				w.childErr = why
				continue
			}
			res, ok := results[w.jobID]
			if !ok {
				w.childErr = "the advisory child returned no outcome result"
				continue
			}
			if why := diMomentumValidateOutcomeResult(w.row, res); why != "" {
				w.childErr = "invalid outcome result: " + why
				continue
			}
			w.result = &res
		}
	}
	if l.hook != nil {
		l.hook("before_commit")
	}
	contended := make(map[storageRole]bool)
	for _, w := range work {
		if ctx.Err() != nil || !time.Now().Before(deadline) {
			budgetHit = true
		}
		if budgetHit {
			stats.Deferred++
			continue
		}
		u, write := l.decide(w)
		if !write {
			if w.childErr == errDIMomentumOutcomeFenced.Error() {
				stats.Fenced++
			} else if w.childErr != "" {
				stats.Deferred++
			}
			continue
		}
		if contended[w.row.Role] {
			stats.Deferred++
			continue
		}
		procID, gen := w.row.ProcID, w.gen
		err := l.store.applyOutcomeUpdate(w.db, u, func() error { return l.gate.admit(procID, gen) })
		switch {
		case err == nil:
			if u.Terminal != nil {
				stats.Finalized++
				l.logf("[di-momentum] %s event=%s outcome %s after %d bars (move=%s, stop=%s)", procID, w.row.EventID[:12], u.Terminal.Status, u.Cursor.BarsDone,
					diMomentumFmtOptFloat(u.Terminal.MoveATR), u.Terminal.StopResult)
			} else {
				stats.Advanced++
			}
		case errors.Is(err, errDIMomentumOutcomeFenced):
			stats.Fenced++
		case errors.Is(err, errDIMomentumOutcomeStale):
			stats.Stale++
		case errors.Is(err, errDIMomentumContention):
			contended[w.row.Role] = true
			stats.Deferred++
		default:
			contended[w.row.Role] = true
			stats.Errors = append(stats.Errors, fmt.Sprintf("%s update: %v", w.row.Role, err))
			stats.Deferred++
		}
	}
	if !budgetHit && ctx.Err() == nil {
		stats.Pruned = l.prune(owned, gate, contended, present, &stats)
	}
	if stats.Advanced+stats.Finalized+stats.Fenced+stats.Stale > 0 || stats.Pruned > 0 || len(stats.Errors) > 0 {
		l.logf("[di-momentum] outcome pass scanned=%d jobs=%d advanced=%d finalized=%d deferred=%d fenced=%d stale=%d pruned=%d errors=%d engine=%s",
			stats.Scanned, stats.Jobs, stats.Advanced, stats.Finalized, stats.Deferred, stats.Fenced, stats.Stale, stats.Pruned, len(stats.Errors), engine.view().Engine)
		for _, e := range stats.Errors {
			l.logf("[di-momentum] outcome pass error: %s (trading unaffected)", e)
		}
	}
	return stats
}

func diMomentumFmtOptFloat(v *float64) string {
	if v == nil {
		return "n/a"
	}
	return fmt.Sprintf("%.4f", *v)
}

func diMomentumOutcomeFrame(bars []diMomentumEvidenceBar, intervalMs int64) diMomentumEnvelopeFrame {
	rows := make([][6]float64, 0, len(bars))
	timing := &marketFrameTiming{Rule: marketFrameTimingRuleHyperliquid, IntervalMs: intervalMs, Bars: make([][3]any, 0, len(bars))}
	for _, b := range bars {
		rows = append(rows, [6]float64{float64(b.CloseMs), b.Open, b.High, b.Low, b.Close, 0})
		timing.Bars = append(timing.Bars, [3]any{b.OpenMs, b.CloseMs, true})
	}
	return diMomentumEnvelopeFrame{Rows: rows, Timing: timing}
}

func (l *diMomentumOutcomeLane) calculate(ctx context.Context, engine diMomentumEngineSelection, jobs []diMomentumOutcomeEnvelopeJob,
	frames map[string]diMomentumEnvelopeFrame, deadline time.Time) (map[string]diMomentumOutcomeChildResult, map[string]string, error) {
	stdin, err := json.Marshal(map[string]any{"version": 1, "jobs": []any{}, "frames": frames, "outcome_jobs": jobs})
	if err != nil {
		return nil, nil, fmt.Errorf("outcome envelope could not be built: %v", err)
	}
	cctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	if !engine.useGo() {
		pythonContracts.awaitTool(cctx, pythonToolMomentum, pythonToolCheckWait)
		lease := admitPythonTool(pythonToolMomentum)
		if err := lease.refusal(pythonToolMomentum); err != nil {
			return nil, nil, err
		}
		results, err := l.callChild(lease.context(cctx), stdin)
		return results, nil, err
	}
	b := diMomentumEngineBatch{frames: frames, ready: make(map[string]diMomentumEngineFrame), logf: l.logf}
	if l.hook != nil {
		b.hook = func() { l.hook("calculation") }
	}
	return b.outcomes(cctx, stdin, jobs)
}

func (l *diMomentumOutcomeLane) callChild(ctx context.Context, stdin []byte) (map[string]diMomentumOutcomeChildResult, error) {
	l.childCalls.Add(1)
	raw, err := l.childRun(ctx, stdin)
	if err != nil {
		return nil, err
	}
	var doc struct {
		Version        int                            `json:"version"`
		CalcVersion    string                         `json:"calc_version"`
		OutcomeResults []diMomentumOutcomeChildResult `json:"outcome_results"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("invalid advisory child output: %v", err)
	}
	if doc.Version != 1 || doc.CalcVersion != diMomentumCalcVersion {
		return nil, fmt.Errorf("advisory child answered version %d/%q", doc.Version, doc.CalcVersion)
	}
	out := make(map[string]diMomentumOutcomeChildResult, len(doc.OutcomeResults))
	for _, r := range doc.OutcomeResults {
		if _, dup := out[r.ID]; dup {
			continue
		}
		out[r.ID] = r
	}
	return out, nil
}

func diMomentumValidateOutcomeResult(row diMomentumOutcomeRow, r diMomentumOutcomeChildResult) string {
	if !r.OK {
		return ""
	}
	if r.RuleVersion != row.RuleVersion {
		return "rule version " + r.RuleVersion
	}
	c := r.Cursor
	if c.BarsDone < row.Cursor.BarsDone || c.BarsDone > row.HorizonBars || r.Advanced != c.BarsDone-row.Cursor.BarsDone {
		return fmt.Sprintf("cursor %d after %d", c.BarsDone, row.Cursor.BarsDone)
	}
	if r.Advanced > 0 && c.LastOpenMs != row.AnchorOpenMs+int64(c.BarsDone)*row.IntervalMs {
		return "the cursor bar is not contiguous"
	}
	if diMomentumNotFinite(c.Running) || c.Running < 0 {
		return "running excursion is not finite"
	}
	if t := r.Terminal; t != nil {
		switch t.Status {
		case diMomentumOutcomeResolved, diMomentumOutcomeExpired, diMomentumOutcomeAmbiguous:
		default:
			return "terminal status " + t.Status
		}
		switch t.StopResult {
		case diMomentumStopReached, diMomentumStopNotReached, diMomentumStopUnknown:
		default:
			return "stop result " + t.StopResult
		}
		if t.MoveATR != nil && (diMomentumNotFinite(*t.MoveATR) || *t.MoveATR < 0) {
			return "move is not finite"
		}
		if t.Bars != c.BarsDone {
			return "terminal bars do not match the cursor"
		}
	}
	return ""
}

func diMomentumNotFinite(v float64) bool {
	return v != v || v > 1e308 || v < -1e308
}

func diMomentumOutcomeIncompleteTerminal(r diMomentumOutcomeRow, c diMomentumOutcomeCursor, reason string) *diMomentumOutcomeTerminal {
	t := &diMomentumOutcomeTerminal{Status: diMomentumOutcomeIncomplete, Bars: c.BarsDone, Reason: reason}
	switch {
	case r.StopATR == nil:
		t.StopResult, t.StopReason = diMomentumStopUnknown, r.StopOmitted
		if t.StopReason == "" {
			t.StopReason = diMomentumReachStopNone
		}
	case c.StopReached:
		t.StopResult = diMomentumStopReached
	default:
		t.StopResult, t.StopReason = diMomentumStopUnknown, diMomentumStopReasonPath
	}
	return t
}

func (l *diMomentumOutcomeLane) decide(w *diMomentumOutcomeWork) (diMomentumOutcomeUpdate, bool) {
	r := w.row
	u := diMomentumOutcomeUpdate{Row: r, Cursor: r.Cursor, Hold: w.hold}
	key := diMomentumOutcomeRowKey(r)
	if w.childErr != "" {
		if why := "deferred: " + w.childErr; w.childErr != errDIMomentumOutcomeFenced.Error() && l.loggedHolds[key] != why {
			l.loggedHolds[key] = why
			l.logf("[di-momentum] %s event=%s outcome deferred at bar %d/%d, the row stays pending: %s (logged once until the reason changes)", r.ProcID, r.EventID[:12],
				r.Cursor.BarsDone, r.HorizonBars, w.childErr)
		}
		return u, false
	}
	if res := w.result; res != nil {
		if !res.OK {
			u.Hold = "calculation hold: " + res.Reason
		} else {
			u.Cursor = res.Cursor
			u.Hold = res.Hold
			u.Terminal = res.Terminal
		}
	}
	if u.Terminal == nil && !w.truncated {
		end := r.horizonEndMs()
		now := l.now().UTC().UnixMilli()
		switch {
		case now >= end && w.view.InspectedCutoffMs >= end:
			reason := u.Hold
			if reason == "" {
				reason = diMomentumOutcomeHoldNoBars
			}
			u.Terminal = diMomentumOutcomeIncompleteTerminal(r, u.Cursor, "no contiguous verified path at the horizon: "+reason)
		case now >= end+diMomentumOutcomeAbsentGraceMs(r.IntervalMs) && w.view.Absent >= diMomentumOutcomeAbsentPublications:
			u.Terminal = diMomentumOutcomeIncompleteTerminal(r, u.Cursor, fmt.Sprintf(
				"no publication carried the series after the horizon: the last %d accepted publications in this process omitted it", w.view.Absent))
		}
	}
	if u.Terminal == nil && u.Cursor.BarsDone == r.Cursor.BarsDone {
		if u.Hold != "" && l.loggedHolds[key] != u.Hold {
			l.loggedHolds[key] = u.Hold
			l.logf("[di-momentum] %s event=%s outcome pending at bar %d/%d: %s", r.ProcID, r.EventID[:12], r.Cursor.BarsDone, r.HorizonBars, u.Hold)
		}
		return u, false
	}
	delete(l.loggedHolds, key)
	return u, true
}

func (l *diMomentumOutcomeLane) prune(owned map[storageRole]map[string]string, gate map[string]diMomentumOutcomeGateEntry, contended, present map[storageRole]bool,
	stats *diMomentumOutcomePassStats) int64 {
	if l.policy.RetentionDays <= 0 {
		return 0
	}
	now := l.now()
	before := now.UTC().UnixMilli() - int64(l.policy.RetentionDays)*diMomentumOutcomeDayMs
	var total int64
	roles := make([]string, 0, len(owned))
	for r := range owned {
		roles = append(roles, string(r))
	}
	sort.Strings(roles)
	for _, rs := range roles {
		role := storageRole(rs)
		if contended[role] || !present[role] {
			continue
		}
		if last, ok := l.lastPrune[role]; ok && now.Sub(last) < l.pruneEvery {
			continue
		}
		ids := owned[role]
		stored := make([]string, 0, len(ids))
		var anyID string
		for sid, id := range ids {
			stored = append(stored, sid)
			anyID = id
		}
		sort.Strings(stored)
		db, _, err := l.store.outcomeDB(anyID, nil)
		if err != nil {
			continue
		}
		snapshot := make(map[string]uint64, len(ids))
		for _, id := range ids {
			snapshot[id] = gate[id].Gen
		}
		n, err := l.store.pruneOutcomes(db, role, stored, before, func() error {
			for id, gen := range snapshot {
				if err := l.gate.admit(id, gen); err != nil {
					return err
				}
			}
			return nil
		})
		switch {
		case err == nil:
			l.lastPrune[role] = now
			total += n
		case errors.Is(err, errDIMomentumOutcomeFenced):
			stats.Fenced++
		case errors.Is(err, errDIMomentumContention):
		default:
			stats.Errors = append(stats.Errors, fmt.Sprintf("%s prune: %v", role, err))
		}
	}
	return total
}
