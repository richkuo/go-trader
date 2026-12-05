package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	tuningActivationQueueCap     = 4
	tuningActivationLockAttempt  = 2 * time.Second
	tuningActivationHandlerWait  = 20 * time.Second
	tuningActivationStateQueued  = "queued"
	tuningActivationStateRunning = "running"
)

type tuningActivationStatus struct {
	OperationID string                      `json:"operation_id"`
	Operation   tuningOperationKey          `json:"operation"`
	Dimension   string                      `json:"dimension,omitempty"`
	State       string                      `json:"state"`
	Reason      string                      `json:"reason,omitempty"`
	Detail      string                      `json:"detail,omitempty"`
	Durable     bool                        `json:"durable"`
	UpdatedAt   time.Time                   `json:"updated_at"`
	AppliedAt   *time.Time                  `json:"applied_at,omitempty"`
	Before      map[string]tuningFieldState `json:"before,omitempty"`
	After       map[string]tuningFieldState `json:"after,omitempty"`
}

func (s tuningActivationStatus) terminal() bool {
	switch s.State {
	case tuningActApplied, tuningActRefused, tuningActManualReview, tuningActResolved:
		return true
	}
	return false
}

type tuningActivationJob struct {
	key    tuningOperationKey
	target *tuningTypedTarget
	done   chan struct{}
}

type tuningBoundaryDeps struct {
	Cfg    *Config
	State  *AppState
	Store  *StateStore
	Mu     *sync.RWMutex
	Server *StatusServer
	Reload func(allow *tuningActivationMarker) error
	Venue  tuningVenueFlatReader
	Notify func(string)
	Now    func() time.Time
	Ctx    context.Context
}

type tuningActivator struct {
	configPath string
	recordPath string
	queue      chan *tuningActivationJob
	wake       chan struct{}
	now        func() time.Time

	mu        sync.Mutex
	status    map[string]tuningActivationStatus
	inflight  map[string]*tuningActivationJob
	confirmed map[string]string
	alerted   map[string]string
	alerts    []string
}

func newTuningActivator(configPath string) (*tuningActivator, error) {
	resolved, err := resolvedTuningConfigPath(configPath)
	if err != nil {
		return nil, err
	}
	recordPath, err := tuningActivationRecordPath(resolved)
	if err != nil {
		return nil, err
	}
	return &tuningActivator{
		configPath: resolved,
		recordPath: recordPath,
		queue:      make(chan *tuningActivationJob, tuningActivationQueueCap),
		wake:       make(chan struct{}, 1),
		now:        func() time.Time { return time.Now().UTC() },
		status:     map[string]tuningActivationStatus{},
		inflight:   map[string]*tuningActivationJob{},
		confirmed:  map[string]string{},
		alerted:    map[string]string{},
	}, nil
}

func (a *tuningActivator) Wake() <-chan struct{} {
	if a == nil {
		return nil
	}
	return a.wake
}

func (a *tuningActivator) setStatus(st tuningActivationStatus) {
	st.UpdatedAt = a.now()
	a.mu.Lock()
	a.status[st.OperationID] = st
	a.mu.Unlock()
}

func (a *tuningActivator) alert(opID, kind, msg string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.alerted[opID] == kind {
		return
	}
	a.alerted[opID] = kind
	a.alerts = append(a.alerts, msg)
}

func (a *tuningActivator) flushAlerts(d tuningBoundaryDeps) {
	a.mu.Lock()
	pending := a.alerts
	a.alerts = nil
	a.mu.Unlock()
	for _, msg := range pending {
		log.Printf("[tuning-activation] operator alert: %s", msg)
		if d.Notify != nil {
			d.Notify(msg)
		}
	}
}

func (a *tuningActivator) rememberConfirmed(opID, generation string) {
	a.mu.Lock()
	a.confirmed[opID] = generation
	a.mu.Unlock()
}

func (a *tuningActivator) forgetConfirmed(opID string) {
	a.mu.Lock()
	delete(a.confirmed, opID)
	a.mu.Unlock()
}

func (a *tuningActivator) wasConfirmed(rec tuningActivationRecord) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	g, ok := a.confirmed[rec.OperationID]
	return ok && g == rec.Generation
}

func (a *tuningActivator) memoryStatus(opID string) (tuningActivationStatus, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	st, ok := a.status[opID]
	return st, ok
}

func statusFromRecord(rec tuningActivationRecord) tuningActivationStatus {
	return tuningActivationStatus{OperationID: rec.OperationID, Operation: rec.Operation, Dimension: rec.Dimension,
		State: rec.State, Reason: rec.Reason, Detail: rec.Detail, Durable: true, UpdatedAt: rec.UpdatedAt,
		AppliedAt: rec.AppliedAt, Before: rec.Before, After: rec.After}
}

func (a *tuningActivator) statusFor(key tuningOperationKey) (tuningActivationStatus, bool, error) {
	opID := key.id()
	doc, _, err := readTuningActivationFile(a.recordPath)
	if err == nil {
		if idx := doc.find(opID); idx >= 0 {
			rec := doc.Operations[idx]
			if mem, ok := a.memoryStatus(opID); ok && !mem.Durable && mem.UpdatedAt.After(rec.UpdatedAt) {
				return mem, true, nil
			}
			return statusFromRecord(rec), true, nil
		}
	}
	if mem, ok := a.memoryStatus(opID); ok {
		return mem, true, err
	}
	return tuningActivationStatus{}, false, err
}

func (a *tuningActivator) statusesForRun(runID string) []tuningActivationStatus {
	byID := map[string]tuningActivationStatus{}
	if doc, _, err := readTuningActivationFile(a.recordPath); err == nil {
		for _, rec := range doc.Operations {
			if rec.Operation.RunID == runID {
				byID[rec.OperationID] = statusFromRecord(rec)
			}
		}
	}
	a.mu.Lock()
	for id, st := range a.status {
		if st.Operation.RunID != runID {
			continue
		}
		if cur, ok := byID[id]; !ok || (!st.Durable && st.UpdatedAt.After(cur.UpdatedAt)) {
			byID[id] = st
		}
	}
	a.mu.Unlock()
	out := make([]tuningActivationStatus, 0, len(byID))
	for _, st := range byID {
		out = append(out, st)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].OperationID < out[j].OperationID })
	return out
}

var errTuningActivationQueueFull = errors.New("the tuning activation queue is full")

func (a *tuningActivator) submit(target *tuningTypedTarget) (*tuningActivationJob, error) {
	opID := target.Key.id()
	a.mu.Lock()
	if job, ok := a.inflight[opID]; ok {
		a.mu.Unlock()
		return job, nil
	}
	job := &tuningActivationJob{key: target.Key, target: target, done: make(chan struct{})}
	select {
	case a.queue <- job:
	default:
		a.mu.Unlock()
		return nil, errTuningActivationQueueFull
	}
	a.inflight[opID] = job
	a.status[opID] = tuningActivationStatus{OperationID: opID, Operation: target.Key, Dimension: target.Dimension,
		State: tuningActivationStateQueued, Reason: tuningReasonAwaitingReload,
		Detail: "accepted; the scheduler commits it at its next cycle boundary", UpdatedAt: a.now()}
	a.mu.Unlock()
	select {
	case a.wake <- struct{}{}:
	default:
	}
	return job, nil
}

func (a *tuningActivator) finish(job *tuningActivationJob) {
	a.mu.Lock()
	if a.inflight[job.key.id()] == job {
		delete(a.inflight, job.key.id())
	}
	a.mu.Unlock()
	close(job.done)
}

func (a *tuningActivator) RunBoundary(d tuningBoundaryDeps) {
	if a == nil {
		return
	}
	if d.Now == nil {
		d.Now = a.now
	}
	if d.Ctx == nil {
		d.Ctx = context.Background()
	}
	a.recoverPending(d)
	a.flushAlerts(d)
	for {
		select {
		case job := <-a.queue:
			a.setStatus(tuningActivationStatus{OperationID: job.key.id(), Operation: job.key, Dimension: job.target.Dimension,
				State: tuningActivationStateRunning, Reason: tuningReasonAwaitingReload, Detail: "the scheduler is proving pause and flat state"})
			st := a.commit(job.target, d)
			a.setStatus(st)
			a.finish(job)
			a.flushAlerts(d)
		default:
			return
		}
	}
}

type tuningBoundaryLocks struct {
	release []func()
}

func (l *tuningBoundaryLocks) unlock() {
	for i := len(l.release) - 1; i >= 0; i-- {
		l.release[i]()
	}
	l.release = nil
}

func lockTuningBoundary(d tuningBoundaryDeps, sid string) (*tuningBoundaryLocks, tuningActivationStorage, *tuningApplyRefusal) {
	locks := &tuningBoundaryLocks{}
	var storage tuningActivationStorage
	if d.Server == nil || d.Store == nil {
		return nil, storage, refuseTyped(tuningReasonUnavailable, "the scheduler state is not wired")
	}
	d.Server.tradeActionMu.Lock()
	locks.release = append(locks.release, d.Server.tradeActionMu.Unlock)
	d.Server.configWriteMu.Lock()
	locks.release = append(locks.release, d.Server.configWriteMu.Unlock)
	db, err := d.Store.dbForStrategy(sid)
	if err != nil {
		locks.unlock()
		return nil, storage, refuseTyped(tuningReasonManualReview, "the target's storage owner is unknown: %v", err)
	}
	part, _ := d.Store.partitionForStrategy(sid)
	storage = tuningActivationStorage{Role: string(db.role), DBPath: db.path, Partition: part.String()}
	if db.ident != nil {
		storage.StorageID, _ = db.toStorageID(sid)
	} else {
		storage.StorageID = sid
	}
	release, err := acquireManualActionFileLockWithWait(db.path, tuningActivationLockAttempt)
	if err != nil {
		locks.unlock()
		return nil, storage, refuseTyped(tuningReasonConflict, "the owning state file's manual-action lock is busy: %v", err)
	}
	locks.release = append(locks.release, release)
	deadline := time.Now().Add(tuningActivationLockAttempt)
	for {
		if rel, ok := tryLockEntryAttempt(sid); ok {
			locks.release = append(locks.release, rel)
			break
		}
		if time.Now().After(deadline) {
			locks.unlock()
			return nil, storage, refuseTyped(tuningReasonConflict, "an entry attempt for %s is in progress", sid)
		}
		time.Sleep(25 * time.Millisecond)
	}
	return locks, storage, nil
}

func loadTuningActivationConfig(configPath string, data []byte) (*Config, error) {
	ev := readRegimeSideEvidence(directionalCertPath())
	cfg, err := loadConfigDataOpts(configPath, append([]byte(nil), data...), false, true, configLoadOptions{regimeSideEvidence: ev})
	if err != nil {
		return nil, err
	}
	if err := validateContainerRuntimeConfig(cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

type tuningCandidateReports struct {
	Incumbent tuningValidateReport
	Candidate tuningValidateReport
}

func tuningStopOwners(r tuningValidateReport) map[string]float64 {
	out := map[string]float64{}
	if r.Stop == nil {
		return out
	}
	add := func(k string, v *float64) {
		if v != nil && *v != 0 {
			out[k] = *v
		}
	}
	add("stop_loss_atr_mult", r.Stop.StopLossATRMult)
	add("trailing_stop_atr_mult", r.Stop.TrailingStopATRMult)
	add("stop_loss_pct", r.Stop.StopLossPct)
	add("stop_loss_margin_pct", r.Stop.StopLossMarginPct)
	add("trailing_stop_pct", r.Stop.TrailingStopPct)
	return out
}

func tuningStopRegime(r tuningValidateReport) bool {
	return r.Stop != nil && (r.Stop.StopLossATRMultRegime || r.Stop.TrailingStopATRMultRegime || r.Stop.UnifiedRegimeClose)
}

func jsonEqual(a, b any) bool {
	ra, err1 := json.Marshal(a)
	rb, err2 := json.Marshal(b)
	if err1 != nil || err2 != nil {
		return false
	}
	return canonicalJSONEqual(ra, rb)
}

func tuningTargetConfigWithout(sc StrategyConfig, dimension string, from StrategyConfig) StrategyConfig {
	out := sc
	if dimension == tuningDimensionExit {
		out.CloseStrategy = from.CloseStrategy
		out.StopLossATRMult = from.StopLossATRMult
		out.TrailingStopATRMult = from.TrailingStopATRMult
	} else {
		out.AllowedRegimes = from.AllowedRegimes
	}
	return out
}

func validateTuningCandidate(configPath string, running *Config, runningMu *sync.RWMutex, plan *tuningCandidatePlan, target *tuningTypedTarget) (*tuningCandidateReports, *tuningApplyRefusal) {
	return validateTuningCandidateWith(configPath, running, runningMu, plan, target, false)
}

func validateTuningCandidateWith(configPath string, running *Config, runningMu *sync.RWMutex, plan *tuningCandidatePlan, target *tuningTypedTarget, allowRunningCandidate bool) (*tuningCandidateReports, *tuningApplyRefusal) {
	sid := target.Key.StrategyID
	incCfg, err := loadTuningActivationConfig(configPath, plan.IncumbentBytes)
	if err != nil {
		return nil, refuseTyped(tuningReasonConflict, "the incumbent config does not load: %v", err)
	}
	candCfg, err := loadTuningActivationConfig(configPath, plan.CandidateBytes)
	if err != nil {
		return nil, refuseTyped(tuningReasonUnsupportedPatch, "the candidate config does not load: %v", err)
	}
	if runningMu != nil {
		runningMu.RLock()
		defer runningMu.RUnlock()
	}
	if running == nil {
		return nil, refuseTyped(tuningReasonUnavailable, "no running config")
	}
	runReport := tuningValidateReportFor(running, sid)
	incReport := tuningValidateReportFor(incCfg, sid)
	candReport := tuningValidateReportFor(candCfg, sid)
	if !runReport.OK || !incReport.OK || !candReport.OK {
		return nil, refuseTyped(tuningReasonConflict, "the strategy does not resolve: running=%q incumbent=%q candidate=%q", runReport.Error, incReport.Error, candReport.Error)
	}
	if !jsonEqual(runReport, incReport) && !(allowRunningCandidate && jsonEqual(runReport, candReport)) {
		return nil, refuseTyped(tuningReasonBaselineDrift, "the running effective settings of %s differ from the config on disk; reload or restart first", sid)
	}
	if err := validateHotReloadCompatible(running, candCfg); err != nil {
		return nil, refuseTyped(tuningReasonUnsupportedPatch, "the daemon's reload compatibility check refuses the candidate: %v", err)
	}
	if err := reloadNoEdgeAcknowledgementPreflight(running, plan.CandidateBytes); err != nil {
		return nil, refuseTyped(tuningReasonUnsupportedPatch, "the reload admission check refuses the candidate: %v", err)
	}
	if errs := regimeSideReloadAdmissionErrors(running, candCfg, candCfg.regimeSideEvidence, time.Now().UTC()); len(errs) > 0 {
		return nil, refuseTyped(tuningReasonUnsupportedPatch, "the regime admission check refuses the candidate: %s", strings.Join(errs, "; "))
	}
	if candReport.Type != incReport.Type || candReport.Platform != incReport.Platform {
		return nil, refuseTyped(tuningReasonUnsupportedPatch, "the candidate changes the strategy's type or platform")
	}
	switch target.Dimension {
	case tuningDimensionExit:
		var close map[string]any
		_ = json.Unmarshal(target.Patch.Set["close_strategy"], &close)
		if candReport.CloseStrategy == nil || !jsonEqual(candReport.CloseStrategy, close) {
			return nil, refuseTyped(tuningReasonUnsupportedPatch, "the candidate's effective close ladder is not the approved ladder")
		}
		if tuningStopRegime(incReport) || tuningStopRegime(candReport) {
			return nil, refuseTyped(tuningReasonUnsupportedPatch, "a regime stop or unified regime close owns the stop; switching stop owners is out of scope")
		}
		incOwners, candOwners := tuningStopOwners(incReport), tuningStopOwners(candReport)
		var stopKey string
		var stopVal float64
		for k, v := range target.Patch.Set {
			if k != "close_strategy" {
				stopKey = k
				_ = json.Unmarshal(v, &stopVal)
			}
		}
		if len(incOwners) != 1 {
			return nil, refuseTyped(tuningReasonUnsupportedPatch, "the incumbent has no single scalar stop owner (%v)", incOwners)
		}
		if _, ok := incOwners[stopKey]; !ok {
			return nil, refuseTyped(tuningReasonUnsupportedPatch, "the survivor switches the stop owner to %s; switching stop owners is out of scope", stopKey)
		}
		if len(candOwners) != 1 || candOwners[stopKey] != stopVal {
			return nil, refuseTyped(tuningReasonUnsupportedPatch, "the candidate's effective stop owner is %v, not %s=%g", candOwners, stopKey, stopVal)
		}
		if !jsonEqual(candReport.Gate, incReport.Gate) {
			return nil, refuseTyped(tuningReasonUnsupportedPatch, "the exit candidate changes the effective entry gate")
		}
	case tuningDimensionGate:
		var labels []string
		_ = json.Unmarshal(target.Patch.Set["allowed_regimes"], &labels)
		if candReport.Gate == nil || incReport.Gate == nil || !incReport.Gate.RegimeEnabled {
			return nil, refuseTyped(tuningReasonUnsupportedPatch, "the strategy has no enabled regime gate")
		}
		if !reflect.DeepEqual(candReport.Gate.AllowedRegimes, labels) {
			return nil, refuseTyped(tuningReasonUnsupportedPatch, "the candidate's effective gate is %v, not %v", candReport.Gate.AllowedRegimes, labels)
		}
		vocab := map[string]bool{}
		for _, v := range incReport.Gate.GateVocabulary {
			vocab[v] = true
		}
		for _, l := range labels {
			if !vocab[l] {
				return nil, refuseTyped(tuningReasonUnsupportedPatch, "gate label %q is not in the admitted vocabulary %v", l, incReport.Gate.GateVocabulary)
			}
		}
		if reflect.DeepEqual(incReport.Gate.AllowedRegimes, labels) {
			return nil, refuseTyped(tuningReasonNoChange, "the candidate does not change the effective gate")
		}
		ic, cc := *incReport.Gate, *candReport.Gate
		ic.AllowedRegimes, cc.AllowedRegimes = nil, nil
		if !jsonEqual(ic, cc) {
			return nil, refuseTyped(tuningReasonUnsupportedPatch, "the gate candidate changes another gate setting")
		}
		if !jsonEqual(candReport.CloseStrategy, incReport.CloseStrategy) || !jsonEqual(candReport.Stop, incReport.Stop) || !jsonEqual(candReport.CloseProfile, incReport.CloseProfile) {
			return nil, refuseTyped(tuningReasonUnsupportedPatch, "the gate candidate changes the effective exit or stop")
		}
	default:
		return nil, refuseTyped(tuningReasonBadRequest, "unknown dimension %q", target.Dimension)
	}
	if len(incCfg.Strategies) != len(candCfg.Strategies) {
		return nil, refuseTyped(tuningReasonUnsupportedPatch, "the candidate changes the roster")
	}
	for i := range incCfg.Strategies {
		inc, cand := incCfg.Strategies[i], candCfg.Strategies[i]
		if inc.ID != cand.ID {
			return nil, refuseTyped(tuningReasonUnsupportedPatch, "the candidate changes the roster order")
		}
		if inc.ID == sid {
			cand = tuningTargetConfigWithout(cand, target.Dimension, inc)
		}
		if !jsonEqual(inc, cand) {
			if inc.ID == sid {
				return nil, refuseTyped(tuningReasonUnsupportedPatch, "the candidate changes an effective setting of %s outside the approved fields", sid)
			}
			return nil, refuseTyped(tuningReasonUnsupportedPatch, "the candidate changes the effective settings of peer %s", inc.ID)
		}
	}
	return &tuningCandidateReports{Incumbent: incReport, Candidate: candReport}, nil
}

func (a *tuningActivator) readConfig() ([]byte, map[string]json.RawMessage, *tuningApplyRefusal) {
	raw, err := os.ReadFile(a.configPath)
	if err != nil {
		return nil, nil, refuseTyped(tuningReasonConflict, "read config: %v", err)
	}
	root, err := parseConfigRootStrict(raw)
	if err != nil {
		return nil, nil, refuseTyped(tuningReasonConflict, "%v", err)
	}
	return raw, root, nil
}

func refusalStatus(key tuningOperationKey, dimension string, r *tuningApplyRefusal) tuningActivationStatus {
	return tuningActivationStatus{OperationID: key.id(), Operation: key, Dimension: dimension, State: tuningActRefused, Reason: r.Reason, Detail: r.Error()}
}

func (a *tuningActivator) guardPausedFlat(d tuningBoundaryDeps, root map[string]json.RawMessage, sid string) (*tuningGuardEvidence, *tuningApplyRefusal) {
	ev := &tuningGuardEvidence{}
	d.Mu.RLock()
	running := append([]StrategyConfig(nil), d.Cfg.Strategies...)
	d.Mu.RUnlock()
	served := d.Server.tuningStrategySnapshot()
	sc, ref := tuningRosterAndDiskPaused(running, served, root, sid)
	if ref != nil {
		return nil, ref
	}
	book, rows, queued, ref := a.readExposure(d, sid)
	if ref != nil {
		return nil, ref
	}
	ev.Book, ev.Rows, ev.Queued = book, rows, queued
	ev.Live = portfolioScopeFor(sc) == ScopeLive
	if ev.Live {
		venue, ref := tuningLiveFlatProof(d.Ctx, d.Venue, sc, d.Now())
		if ref != nil {
			return nil, ref
		}
		ev.Venue = venue
	}
	return ev, nil
}

func (a *tuningActivator) readExposure(d tuningBoundaryDeps, sid string) (string, tuningExposureRows, []string, *tuningApplyRefusal) {
	d.Mu.RLock()
	bookIssues := tuningBookExposure(d.State, sid)
	d.Mu.RUnlock()
	if len(bookIssues) > 0 {
		return "", tuningExposureRows{}, nil, tuningNotFlat("strategy %q is not flat in the book: %s", sid, strings.Join(bookIssues, "; "))
	}
	db, err := d.Store.dbForStrategy(sid)
	if err != nil {
		return "", tuningExposureRows{}, nil, tuningNotFlat("the owning state file of %q is unknown: %v", sid, err)
	}
	rows, err := db.tuningActivationExposureRows(sid)
	if err != nil {
		return "", rows, nil, tuningNotFlat("the exposure rows of %q are unreadable: %v", sid, err)
	}
	if issues := rows.describe(); len(issues) > 0 {
		return "", rows, nil, tuningNotFlat("strategy %q holds %s in its state file", sid, strings.Join(issues, ", "))
	}
	queued, err := tuningQueuedRows(d.Store, sid)
	if err != nil {
		return "", rows, nil, tuningNotFlat("%v; cannot prove the strategy has no queued action", err)
	}
	if len(queued) > 0 {
		return "", rows, queued, tuningNotFlat("strategy %q has queued rows that can still open or protect a position (%s)", sid, strings.Join(queued, ", "))
	}
	if why := regimeOverrideTuningRefusal(db, d.Cfg, sid); why != "" {
		return "", rows, nil, refuseTyped(tuningReasonManualReview, "%s", why)
	}
	return "flat", rows, nil, nil
}

func (a *tuningActivator) durableDoc() (tuningActivationFile, *tuningApplyRefusal) {
	doc, _, err := readTuningActivationFile(a.recordPath)
	if err != nil {
		return doc, refuseTyped(tuningReasonManualReview, "%v", err)
	}
	return doc, nil
}

func (a *tuningActivator) commit(target *tuningTypedTarget, d tuningBoundaryDeps) tuningActivationStatus {
	key, sid := target.Key, target.Key.StrategyID
	locks, storage, ref := lockTuningBoundary(d, sid)
	if ref != nil {
		return refusalStatus(key, target.Dimension, ref)
	}
	defer locks.unlock()
	doc, ref := a.durableDoc()
	if ref != nil {
		return refusalStatus(key, target.Dimension, ref)
	}
	for _, rec := range doc.Operations {
		if rec.inFlight() || (rec.holds() && rec.Operation.StrategyID == sid) {
			return refusalStatus(key, target.Dimension, refuseTyped(tuningReasonActivationHeld, "activation %s for %s is %s", rec.OperationID, rec.Operation.StrategyID, rec.State))
		}
		if rec.OperationID == key.id() && rec.State == tuningActApplied {
			return statusFromRecord(rec)
		}
	}
	raw, root, ref := a.readConfig()
	if ref != nil {
		return refusalStatus(key, target.Dimension, ref)
	}
	if _, ok := root[tuningActivationMarkerKey]; ok {
		return refusalStatus(key, target.Dimension, refuseTyped(tuningReasonActivationHeld, "the config carries an unacknowledged activation marker"))
	}
	if ref := tuningEvidenceStillHolds(raw, target); ref != nil {
		return refusalStatus(key, target.Dimension, ref)
	}
	d.Mu.RLock()
	runningRoster := append([]StrategyConfig(nil), d.Cfg.Strategies...)
	d.Mu.RUnlock()
	if _, ref := tuningRosterAndDiskPaused(runningRoster, d.Server.tuningStrategySnapshot(), root, sid); ref != nil {
		return refusalStatus(key, target.Dimension, ref)
	}
	plan, ref := planTuningCandidate(raw, target)
	if ref != nil {
		return refusalStatus(key, target.Dimension, ref)
	}
	reports, ref := validateTuningCandidate(a.configPath, d.Cfg, d.Mu, plan, target)
	if ref != nil {
		return refusalStatus(key, target.Dimension, ref)
	}
	guard, ref := a.guardPausedFlat(d, root, sid)
	if ref != nil {
		return refusalStatus(key, target.Dimension, ref)
	}
	recheck, _, ref := a.readConfig()
	if ref != nil {
		return refusalStatus(key, target.Dimension, ref)
	}
	if !bytes.Equal(recheck, raw) {
		return refusalStatus(key, target.Dimension, refuseTyped(tuningReasonBaselineDrift, "the config changed while the flat evidence was read"))
	}
	if _, _, _, ref := a.readExposure(d, sid); ref != nil {
		return refusalStatus(key, target.Dimension, ref)
	}
	if guard.Live {
		d.Mu.RLock()
		running := append([]StrategyConfig(nil), d.Cfg.Strategies...)
		d.Mu.RUnlock()
		if _, ref := tuningRosterAndDiskPaused(running, d.Server.tuningStrategySnapshot(), root, sid); ref != nil {
			return refusalStatus(key, target.Dimension, ref)
		}
	}
	expectedPost, err := tuningEvidenceAfterPatch(target.Evidence, plan.After)
	if err != nil {
		return refusalStatus(key, target.Dimension, refuseTyped(tuningReasonConflict, "%v", err))
	}
	postDigest, _ := tuningEvidenceDigest(expectedPost)
	now := d.Now()
	rec := tuningActivationRecord{OperationID: key.id(), Operation: key, Dimension: target.Dimension, ConfigPath: a.configPath,
		Storage: storage, EvidenceDigest: target.EvidenceDigest, ExpectedPostDigest: postDigest, Patch: target.Patch,
		Before: plan.Before, After: plan.After, IncumbentDigest: plan.IncumbentDigest, Generation: plan.Generation,
		State: tuningActPendingWrite, Reason: tuningReasonAwaitingReload, CreatedAt: now, UpdatedAt: now}
	if err := upsertTuningActivationRecord(a.recordPath, rec); err != nil {
		return refusalStatus(key, target.Dimension, refuseTyped(tuningReasonConflict, "persist the activation record: %v", err))
	}
	renamed, werr := writeConfigBytesDurably(a.configPath, plan.MarkedBytes)
	if werr != nil && !renamed {
		disk, _ := os.ReadFile(a.configPath)
		if dg, err := tuningConfigDigest(disk); err == nil && dg == plan.IncumbentDigest && !bytes.Contains(disk, []byte(`"`+tuningActivationMarkerKey+`"`)) {
			if err := removeTuningActivationRecord(a.recordPath, rec.OperationID, tuningActPendingWrite); err != nil {
				return a.manualReview(rec, fmt.Sprintf("the config write failed (%v) and the pending record could not be removed: %v", werr, err))
			}
			return refusalStatus(key, target.Dimension, refuseTyped(tuningReasonConflict, "the config write failed before the rename: %v", werr))
		}
		return a.manualReview(rec, fmt.Sprintf("the config write failed (%v) and the config on disk is not the proved incumbent", werr))
	}
	written := d.Now()
	rec.State, rec.WrittenAt, rec.UpdatedAt = tuningActWritten, &written, written
	if werr != nil {
		rec.Detail = "the config rename succeeded but its durability is uncertain: " + werr.Error()
	}
	if err := upsertTuningActivationRecord(a.recordPath, rec); err != nil {
		a.alert(rec.OperationID, "written_record_failed", fmt.Sprintf("Tuning activation %s for %s: the candidate config is on disk but its record update failed (%v). Config writes and reloads wait; the next cycle boundary activates it after a new pause and flat proof, or restores the incumbent.", rec.OperationID, rec.Operation.StrategyID, err))
		return tuningActivationStatus{OperationID: rec.OperationID, Operation: key, Dimension: target.Dimension, State: tuningActPendingWrite,
			Reason: tuningReasonAwaitingReload, Detail: "the candidate is on disk; the record update failed and recovery resumes at the next boundary: " + err.Error()}
	}
	return a.activate(rec, plan.Marker, reports.Candidate, d)
}

func tuningEvidenceStillHolds(raw []byte, target *tuningTypedTarget) *tuningApplyRefusal {
	cur, err := tuningEvidenceProjectionOf(raw, target.Key.StrategyID)
	if err != nil {
		if isTuningStrategyIdentityError(err) {
			return refuseTyped(tuningReasonManualReview, "%v", err)
		}
		return refuseTyped(tuningReasonConflict, "%v", err)
	}
	if !tuningEvidenceEqual(cur, target.Evidence) {
		return refuseTyped(tuningReasonBaselineDrift, "an evidence dependency of %s changed since the run", target.Key.StrategyID)
	}
	return nil
}

func (a *tuningActivator) manualReview(rec tuningActivationRecord, detail string) tuningActivationStatus {
	now := a.now()
	rec.State, rec.Reason, rec.Detail, rec.UpdatedAt = tuningActManualReview, tuningReasonManualReview, detail, now
	log.Printf("[tuning-activation] CRITICAL: %s %s needs operator review: %s", rec.OperationID, rec.Operation.StrategyID, detail)
	a.forgetConfirmed(rec.OperationID)
	a.alert(rec.OperationID, tuningActManualReview, fmt.Sprintf("CRITICAL: tuning activation %s for %s needs operator review and the strategy stays held and paused: %s. Run `go-trader tuning-activation --config <path>` to list the record.", rec.OperationID, rec.Operation.StrategyID, detail))
	if err := upsertTuningActivationRecord(a.recordPath, rec); err != nil {
		log.Printf("[tuning-activation] CRITICAL: could not persist manual review for %s: %v", rec.OperationID, err)
	}
	st := statusFromRecord(rec)
	return st
}

func (a *tuningActivator) activate(rec tuningActivationRecord, marker tuningActivationMarker, want tuningValidateReport, d tuningBoundaryDeps) tuningActivationStatus {
	if d.Reload == nil {
		return a.restoreIncumbent(rec, &marker, d, "the daemon reload path is not wired")
	}
	if err := d.Reload(&marker); err != nil {
		return a.restoreIncumbent(rec, &marker, d, "the daemon refused the candidate reload: "+err.Error())
	}
	if cause := runningMatchesApproved(d, rec.Operation.StrategyID, want); cause != "" {
		return a.restoreIncumbent(rec, &marker, d, cause)
	}
	return a.acknowledge(rec, d)
}

func tuningActivationNotify(n *MultiNotifier) func(string) {
	return func(msg string) {
		if n.HasOwner() {
			n.SendOwnerDM(msg)
			return
		}
		n.SendToAllChannels(msg)
	}
}

func runningMatchesApproved(d tuningBoundaryDeps, sid string, want tuningValidateReport) string {
	d.Mu.RLock()
	got := tuningValidateReportFor(d.Cfg, sid)
	paused := false
	for _, sc := range d.Cfg.Strategies {
		if sc.ID == sid {
			paused = sc.Paused
		}
	}
	d.Mu.RUnlock()
	if !jsonEqual(got, want) {
		return "the reloaded effective settings are not the approved values"
	}
	if !paused {
		return "the strategy is not paused after the reload"
	}
	return ""
}

func (a *tuningActivator) acknowledge(rec tuningActivationRecord, d tuningBoundaryDeps) tuningActivationStatus {
	acked := d.Now()
	rec.State, rec.ActivatedAt, rec.UpdatedAt, rec.Detail = tuningActActivated, &acked, acked, "the daemon confirmed the approved effective values"
	if err := upsertTuningActivationRecord(a.recordPath, rec); err != nil {
		a.rememberConfirmed(rec.OperationID, rec.Generation)
		a.alert(rec.OperationID, "ack_failed", fmt.Sprintf("Tuning activation %s for %s: the approved settings are effective and the strategy stays held and paused, but the acknowledgement could not be saved (%v). Config writes and reloads wait; the scheduler retries the acknowledgement at each cycle boundary.", rec.OperationID, rec.Operation.StrategyID, err))
		return tuningActivationStatus{OperationID: rec.OperationID, Operation: rec.Operation, Dimension: rec.Dimension, State: tuningActWritten,
			Reason: tuningReasonAwaitingReload, Detail: "effective values confirmed, but the acknowledgement could not be persisted; recovery resumes at the next boundary: " + err.Error()}
	}
	a.forgetConfirmed(rec.OperationID)
	return a.clearMarker(rec, d)
}

func (a *tuningActivator) clearMarker(rec tuningActivationRecord, d tuningBoundaryDeps) tuningActivationStatus {
	pending := tuningActivationStatus{OperationID: rec.OperationID, Operation: rec.Operation, Dimension: rec.Dimension, State: tuningActActivated,
		Reason: tuningReasonAwaitingReload, Durable: true}
	raw, root, ref := a.readConfig()
	if ref != nil {
		pending.Detail = "acknowledged; clearing the marker failed and resumes at the next boundary: " + ref.Error()
		return pending
	}
	m, present, err := tuningMarkerFromRoot(root)
	if present {
		if err != nil || m.OperationID != rec.OperationID {
			return a.manualReview(rec, "the config carries a different or unreadable activation marker after the acknowledgement")
		}
		delete(root, tuningActivationMarkerKey)
		out, err := encodeConfigRoot(root)
		if err != nil {
			pending.Detail = err.Error()
			return pending
		}
		if g, err := tuningConfigDigest(out); err != nil || g != rec.Generation {
			return a.manualReview(rec, "the config without its marker is not the acknowledged generation")
		}
		if _, err := writeConfigBytesDurably(a.configPath, out); err != nil {
			pending.Detail = "acknowledged; clearing the marker failed and resumes at the next boundary: " + err.Error()
			return pending
		}
	} else if g, err := tuningConfigDigest(raw); err != nil || g != rec.Generation {
		return a.manualReview(rec, "the acknowledged generation is no longer on disk")
	}
	now := d.Now()
	rec.State, rec.Reason, rec.AppliedAt, rec.UpdatedAt = tuningActApplied, tuningReasonApplied, &now, now
	if err := upsertTuningActivationRecord(a.recordPath, rec); err != nil {
		pending.Detail = "the marker is cleared; recording the final result failed and resumes at the next boundary: " + err.Error()
		return pending
	}
	log.Printf("[tuning-activation] %s %s applied (%s generation %s)", rec.OperationID, rec.Operation.StrategyID, rec.Dimension, shortDigest(rec.Generation))
	return statusFromRecord(rec)
}

func shortDigest(d string) string {
	if len(d) > 12 {
		return d[:12]
	}
	return d
}

func (a *tuningActivator) restoreIncumbent(rec tuningActivationRecord, marker *tuningActivationMarker, d tuningBoundaryDeps, cause string) tuningActivationStatus {
	raw, root, ref := a.readConfig()
	if ref != nil {
		return a.manualReview(rec, cause+"; the config could not be read to restore the incumbent: "+ref.Error())
	}
	var incBytes []byte
	if _, present, _ := tuningMarkerFromRoot(root); present && marker != nil {
		inc, _, err := incumbentFromMarked(raw, marker)
		if err != nil {
			return a.manualReview(rec, cause+"; the incumbent cannot be proved: "+err.Error())
		}
		incBytes = inc
	} else {
		dg, err := tuningConfigDigest(raw)
		switch {
		case err == nil && dg == rec.IncumbentDigest:
			incBytes = raw
		case err == nil && dg == rec.Generation:
			inc := cloneRawRoot(root)
			if err := setStrategyFieldStates(inc, rec.Operation.StrategyID, rec.Before); err != nil {
				return a.manualReview(rec, cause+"; "+err.Error())
			}
			out, _ := encodeConfigRoot(inc)
			if g, _ := tuningConfigDigest(out); g != rec.IncumbentDigest {
				return a.manualReview(rec, cause+"; restoring the before-fields does not reproduce the incumbent")
			}
			incBytes = out
		default:
			return a.manualReview(rec, cause+"; the config on disk is neither the incumbent nor the candidate")
		}
	}
	if !bytes.Equal(incBytes, raw) {
		if _, err := writeConfigBytesDurably(a.configPath, incBytes); err != nil {
			return a.manualReview(rec, cause+"; writing the incumbent back failed: "+err.Error())
		}
	}
	if d.Reload != nil {
		if err := d.Reload(nil); err != nil {
			return a.manualReview(rec, cause+"; the incumbent is on disk but the daemon could not reload it: "+err.Error())
		}
	}
	incCfg, err := loadTuningActivationConfig(a.configPath, incBytes)
	if err != nil {
		return a.manualReview(rec, cause+"; the restored incumbent does not load: "+err.Error())
	}
	d.Mu.RLock()
	running := tuningValidateReportFor(d.Cfg, rec.Operation.StrategyID)
	d.Mu.RUnlock()
	if !jsonEqual(running, tuningValidateReportFor(incCfg, rec.Operation.StrategyID)) {
		return a.manualReview(rec, cause+"; the running settings are not the restored incumbent")
	}
	a.forgetConfirmed(rec.OperationID)
	now := d.Now()
	rec.State, rec.Reason, rec.Detail, rec.UpdatedAt = tuningActRefused, tuningReasonActivationRefused, cause+"; the proved incumbent is restored and effective", now
	if err := upsertTuningActivationRecord(a.recordPath, rec); err != nil {
		log.Printf("[tuning-activation] CRITICAL: %s restored the incumbent but could not record it: %v", rec.OperationID, err)
	}
	log.Printf("[tuning-activation] %s %s refused after the write; incumbent restored: %s", rec.OperationID, rec.Operation.StrategyID, cause)
	return statusFromRecord(rec)
}

func (a *tuningActivator) recoverPending(d tuningBoundaryDeps) {
	doc, _, docErr := readTuningActivationFile(a.recordPath)
	raw, err := os.ReadFile(a.configPath)
	if err != nil {
		log.Printf("[tuning-activation] recovery skipped: read config: %v", err)
		return
	}
	root, err := parseConfigRootStrict(raw)
	if err != nil {
		return
	}
	marker, present, merr := tuningMarkerFromRoot(root)
	if docErr != nil {
		if present && merr == nil {
			a.recoverMarkerOnly(marker, d, "the activation record is unreadable ("+docErr.Error()+")")
		}
		return
	}
	var pending []tuningActivationRecord
	for _, rec := range doc.Operations {
		if rec.inFlight() {
			pending = append(pending, rec)
		}
	}
	if present && merr == nil {
		matched := false
		for _, rec := range pending {
			if rec.OperationID == marker.OperationID {
				matched = true
			}
		}
		if !matched {
			a.recoverMarkerOnly(marker, d, "the config marker has no matching in-flight record")
			return
		}
	}
	for _, rec := range pending {
		st := a.recoverRecord(rec, d)
		a.setStatus(st)
	}
}

func (a *tuningActivator) recoverMarkerOnly(marker *tuningActivationMarker, d tuningBoundaryDeps, why string) {
	locks, storage, ref := lockTuningBoundary(d, marker.Operation.StrategyID)
	if ref != nil {
		log.Printf("[tuning-activation] marker recovery for %s waits: %s", marker.OperationID, ref.Error())
		return
	}
	defer locks.unlock()
	now := d.Now()
	rec := tuningActivationRecord{OperationID: marker.OperationID, Operation: marker.Operation, Dimension: marker.Dimension,
		ConfigPath: a.configPath, Storage: storage, Before: marker.Before, After: marker.After,
		IncumbentDigest: marker.IncumbentDigest, Generation: marker.Generation, State: tuningActWritten, CreatedAt: now, UpdatedAt: now}
	st := a.restoreIncumbent(rec, marker, d, "a marked config alone never authorizes activation: "+why)
	a.setStatus(st)
}

func (a *tuningActivator) recoverRecord(rec tuningActivationRecord, d tuningBoundaryDeps) tuningActivationStatus {
	sid := rec.Operation.StrategyID
	locks, _, ref := lockTuningBoundary(d, sid)
	if ref != nil {
		st := statusFromRecord(rec)
		st.Durable = false
		st.Detail = "recovery waits: " + ref.Error()
		return st
	}
	defer locks.unlock()
	raw, root, ref := a.readConfig()
	if ref != nil {
		return a.manualReview(rec, ref.Error())
	}
	marker, present, merr := tuningMarkerFromRoot(root)
	if merr != nil {
		return a.manualReview(rec, merr.Error())
	}
	dg, err := tuningConfigDigest(raw)
	if err != nil {
		return a.manualReview(rec, err.Error())
	}
	if !present {
		switch {
		case dg == rec.IncumbentDigest && rec.State == tuningActPendingWrite:
			if err := removeTuningActivationRecord(a.recordPath, rec.OperationID, tuningActPendingWrite); err != nil {
				return a.manualReview(rec, "the pending record is proved unwritten but could not be removed: "+err.Error())
			}
			return refusalStatus(rec.Operation, rec.Dimension, refuseTyped(tuningReasonActivationRefused, "interrupted before the config write; nothing was written, retry the apply"))
		case dg == rec.Generation && rec.State == tuningActActivated:
			return a.clearMarker(rec, d)
		case dg == rec.Generation || dg == rec.IncumbentDigest:
			return a.restoreIncumbent(rec, nil, d, "the config has no activation marker for this unacknowledged write")
		default:
			return a.manualReview(rec, "the config on disk is neither the incumbent nor the candidate of this operation")
		}
	}
	if marker.OperationID != rec.OperationID || marker.Generation != rec.Generation || marker.IncumbentDigest != rec.IncumbentDigest ||
		!fieldStatesEqual(marker.Before, rec.Before) || !fieldStatesEqual(marker.After, rec.After) {
		return a.manualReview(rec, "the config marker does not match the activation record")
	}
	incBytes, candBytes, err := incumbentFromMarked(raw, marker)
	if err != nil {
		return a.manualReview(rec, "the marked candidate cannot be proved: "+err.Error())
	}
	if rec.State == tuningActActivated {
		return a.clearMarker(rec, d)
	}
	target := &tuningTypedTarget{Key: rec.Operation, Dimension: rec.Dimension, Patch: rec.Patch}
	plan := &tuningCandidatePlan{IncumbentBytes: incBytes, CandidateBytes: candBytes, IncumbentDigest: rec.IncumbentDigest,
		Generation: rec.Generation, Before: rec.Before, After: rec.After, Marker: *marker}
	if ev, err := tuningEvidenceProjectionOf(incBytes, sid); err != nil {
		return a.restoreIncumbent(rec, marker, d, "the incumbent evidence is unreadable: "+err.Error())
	} else if dg, _ := tuningEvidenceDigest(ev); dg != rec.EvidenceDigest {
		return a.restoreIncumbent(rec, marker, d, "an evidence dependency drifted while the activation was pending")
	}
	if ev, err := tuningEvidenceProjectionOf(candBytes, sid); err != nil {
		return a.restoreIncumbent(rec, marker, d, "the candidate evidence is unreadable: "+err.Error())
	} else if dg, _ := tuningEvidenceDigest(ev); dg != rec.ExpectedPostDigest {
		return a.restoreIncumbent(rec, marker, d, "the candidate is not the expected post-write projection")
	}
	reports, ref := validateTuningCandidateWith(a.configPath, d.Cfg, d.Mu, plan, target, true)
	if ref != nil {
		return a.restoreIncumbent(rec, marker, d, "the candidate no longer validates: "+ref.Error())
	}
	if a.wasConfirmed(rec) && runningMatchesApproved(d, sid, reports.Candidate) == "" {
		return a.acknowledge(rec, d)
	}
	if _, ref := a.guardPausedFlat(d, root, sid); ref != nil {
		return a.recoverWithoutFlatProof(rec, marker, incBytes, d, ref)
	}
	return a.activate(rec, *marker, reports.Candidate, d)
}

func (a *tuningActivator) recoverWithoutFlatProof(rec tuningActivationRecord, marker *tuningActivationMarker, incBytes []byte, d tuningBoundaryDeps, ref *tuningApplyRefusal) tuningActivationStatus {
	sid := rec.Operation.StrategyID
	incCfg, err := loadTuningActivationConfig(a.configPath, incBytes)
	if err == nil {
		d.Mu.RLock()
		running := tuningValidateReportFor(d.Cfg, sid)
		d.Mu.RUnlock()
		if jsonEqual(running, tuningValidateReportFor(incCfg, sid)) {
			st := a.restoreIncumbent(rec, marker, d, "recovery could not prove the strategy paused and flat again ("+ref.Error()+") while the proved incumbent was already effective; retry the apply")
			if st.State == tuningActRefused {
				a.alert(rec.OperationID, tuningActRefused, fmt.Sprintf("Tuning activation %s for %s was interrupted and could not be finished: %s. The proved incumbent settings stay effective and are restored on disk; the strategy stays paused. Retry the apply once it is flat.", rec.OperationID, sid, ref.Error()))
			}
			return st
		}
	}
	st := statusFromRecord(rec)
	st.Durable = false
	st.Reason, st.Detail = ref.Reason, "recovery holds entry until the strategy is proved paused and flat again; the running settings are not the proved incumbent, so the incumbent is not reloaded without a flat proof: "+ref.Error()
	a.alert(rec.OperationID, "recovery_wait", fmt.Sprintf("Tuning activation %s for %s waits: %s. The strategy stays held and paused, and config writes and reloads wait until the scheduler proves it paused and flat or an operator reviews it.", rec.OperationID, sid, ref.Error()))
	return st
}

type tuningStartupPlan struct {
	Effective []byte
	Holds     map[string]string
	Notes     []string
}

func tuningActivationStartupPlan(configPath string) (*tuningStartupPlan, error) {
	plan := &tuningStartupPlan{Holds: map[string]string{}}
	raw, err := os.ReadFile(configPath)
	if err != nil {
		return plan, nil
	}
	root, err := parseConfigRootStrict(raw)
	if err != nil {
		return plan, nil
	}
	recordPath, err := tuningActivationRecordPath(configPath)
	if err != nil {
		return plan, nil
	}
	doc, _, docErr := readTuningActivationFile(recordPath)
	marker, present, merr := tuningMarkerFromRoot(root)
	if merr != nil {
		return nil, fmt.Errorf("tuning activation: %v; restore the config from the record's before-fields or remove the marker after review", merr)
	}
	if docErr == nil {
		for _, rec := range doc.Operations {
			if rec.holds() {
				plan.Holds[rec.Operation.StrategyID] = fmt.Sprintf("tuning activation %s is %s", rec.OperationID, rec.State)
			}
		}
	} else {
		plan.Notes = append(plan.Notes, fmt.Sprintf("the activation record is unreadable (%v); config writes are refused until it is repaired", docErr))
	}
	if present {
		sid := marker.Operation.StrategyID
		plan.Holds[sid] = fmt.Sprintf("the config carries the unacknowledged activation marker %s", marker.OperationID)
		inc, cand, err := incumbentFromMarked(raw, marker)
		var rec *tuningActivationRecord
		if docErr == nil {
			if idx := doc.find(marker.OperationID); idx >= 0 {
				r := doc.Operations[idx]
				rec = &r
			}
		}
		switch {
		case err != nil:
			plan.Effective = cand
			plan.Notes = append(plan.Notes, fmt.Sprintf("CRITICAL: %s: the incumbent cannot be proved (%v); %s starts held and paused and needs operator review", marker.OperationID, err, sid))
		case rec != nil && rec.State == tuningActActivated && rec.Generation == marker.Generation:
			plan.Effective = cand
			plan.Notes = append(plan.Notes, fmt.Sprintf("%s: the candidate was acknowledged; the marker is cleared at the first cycle boundary", marker.OperationID))
		default:
			plan.Effective = inc
			plan.Notes = append(plan.Notes, fmt.Sprintf("%s: the unacknowledged candidate stays inactive; %s starts on the proved incumbent and the first cycle boundary re-proves pause and flat state", marker.OperationID, sid))
		}
		return plan, nil
	}
	if docErr != nil {
		return plan, nil
	}
	dg, err := tuningConfigDigest(raw)
	if err != nil {
		return plan, nil
	}
	for _, rec := range doc.Operations {
		if !rec.inFlight() || rec.State == tuningActActivated || dg != rec.Generation {
			continue
		}
		inc := cloneRawRoot(root)
		if err := setStrategyFieldStates(inc, rec.Operation.StrategyID, rec.Before); err == nil {
			if out, err := encodeConfigRoot(inc); err == nil {
				if g, _ := tuningConfigDigest(out); g == rec.IncumbentDigest {
					plan.Effective = out
					plan.Notes = append(plan.Notes, fmt.Sprintf("%s: the unmarked candidate stays inactive; the proved incumbent starts", rec.OperationID))
					continue
				}
			}
		}
		plan.Notes = append(plan.Notes, fmt.Sprintf("CRITICAL: %s: the incumbent cannot be proved; %s starts held", rec.OperationID, rec.Operation.StrategyID))
	}
	return plan, nil
}

func loadStartupConfig(configPath string) (*Config, map[string]string, []string, error) {
	plan, err := tuningActivationStartupPlan(configPath)
	if err != nil {
		return nil, nil, nil, err
	}
	var cfg *Config
	if plan.Effective == nil {
		cfg, err = LoadConfig(configPath)
	} else {
		cfg, err = loadConfigDataOpts(configPath, plan.Effective, false, true, configLoadOptions{})
		if err == nil {
			err = validateContainerRuntimeConfig(cfg)
		}
	}
	if err != nil {
		return nil, nil, plan.Notes, err
	}
	applyTuningActivationHolds(cfg, plan.Holds)
	return cfg, plan.Holds, plan.Notes, nil
}

func applyTuningActivationHolds(cfg *Config, holds map[string]string) []string {
	var forced []string
	if cfg == nil {
		return forced
	}
	for i := range cfg.Strategies {
		if _, ok := holds[cfg.Strategies[i].ID]; ok && !cfg.Strategies[i].Paused {
			cfg.Strategies[i].Paused = true
			forced = append(forced, cfg.Strategies[i].ID)
		}
	}
	sort.Strings(forced)
	return forced
}

func tuningReloadGate(configPath string, data []byte, allow *tuningActivationMarker) (map[string]string, error) {
	root, err := parseConfigRootStrict(data)
	if err != nil {
		return nil, err
	}
	marker, present, merr := tuningMarkerFromRoot(root)
	if present {
		if merr != nil {
			return nil, fmt.Errorf("the config carries an unreadable tuning activation marker: %v", merr)
		}
		if allow == nil || allow.OperationID != marker.OperationID || allow.Generation != marker.Generation {
			return nil, fmt.Errorf("tuning activation %s for %s is not acknowledged; the scheduler finishes or restores it at its cycle boundary before any other reload", marker.OperationID, marker.Operation.StrategyID)
		}
	} else if allow != nil {
		return nil, fmt.Errorf("the activation reload found no marker for %s on disk", allow.OperationID)
	}
	holds, herr := tuningActivationDiskHolds(configPath)
	if herr != nil && !errors.Is(herr, os.ErrNotExist) {
		if errors.Is(herr, errTuningActivationRecordUnreadable) {
			return nil, fmt.Errorf("reload refused: %v", herr)
		}
	}
	out := map[string]string{}
	for sid, h := range holds {
		out[sid] = h.OperationID + " " + h.State
	}
	return out, nil
}

func writeTuningActivationResponse(w http.ResponseWriter, st tuningActivationStatus) {
	status := http.StatusOK
	reason := st.Reason
	switch st.State {
	case tuningActApplied:
		reason = tuningReasonApplied
	case tuningActRefused:
		status = http.StatusConflict
		if st.Reason == tuningReasonConflict || st.Reason == tuningReasonUnavailable {
			status = http.StatusInternalServerError
		}
		if st.Reason == tuningReasonBadRequest {
			status = http.StatusBadRequest
		}
	case tuningActManualReview:
		status = http.StatusConflict
		reason = tuningReasonManualReview
	default:
		status = http.StatusAccepted
		reason = tuningReasonAwaitingReload
	}
	payload := map[string]any{"reason": reason, "operation_id": st.OperationID, "state": st.State, "activation": st}
	if st.AppliedAt != nil {
		payload["applied_at"] = st.AppliedAt.UTC().Format(time.RFC3339Nano)
	}
	if status >= 400 && st.Detail != "" {
		payload["error"] = st.Detail
	} else if st.Detail != "" {
		payload["message"] = st.Detail
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

var tuningActivationHandlerWaitFor = tuningActivationHandlerWait

func (ss *StatusServer) applyTypedTuningPromotion(w http.ResponseWriter, r *http.Request, target *tuningTypedTarget) {
	act := ss.tuningActivation
	if act == nil {
		writeTuningApplyResponse(w, http.StatusServiceUnavailable, tuningReasonUnavailable, time.Time{}, "exit and gate activation runs only in the scheduler daemon", "")
		return
	}
	st, found, err := act.statusFor(target.Key)
	if err != nil && errors.Is(err, errTuningActivationRecordUnreadable) {
		writeTuningApplyResponse(w, http.StatusConflict, tuningReasonManualReview, time.Time{}, err.Error(), "")
		return
	}
	if found {
		switch {
		case st.State == tuningActApplied:
			st.Reason = tuningReasonAlreadyApplied
			writeTuningApplyResponseFromStatus(w, st)
			return
		case st.State == tuningActManualReview:
			writeTuningActivationResponse(w, st)
			return
		case !st.terminal():
			writeTuningActivationResponse(w, st)
			return
		}
	}
	raw, err := os.ReadFile(ss.configPath)
	if err != nil {
		writeTuningApplyResponse(w, http.StatusInternalServerError, tuningReasonConflict, time.Time{}, err.Error(), "")
		return
	}
	if ref := tuningEvidenceStillHolds(raw, target); ref != nil {
		status := http.StatusConflict
		if ref.Reason == tuningReasonConflict {
			status = http.StatusInternalServerError
		}
		writeTuningApplyResponse(w, status, ref.Reason, time.Time{}, ref.Error(), "")
		return
	}
	job, err := act.submit(target)
	if err != nil {
		writeTuningApplyResponse(w, http.StatusTooManyRequests, tuningReasonConflict, time.Time{}, err.Error(), "")
		return
	}
	timer := time.NewTimer(tuningActivationHandlerWaitFor)
	defer timer.Stop()
	select {
	case <-job.done:
	case <-timer.C:
	case <-r.Context().Done():
	}
	st, _, _ = act.statusFor(target.Key)
	if st.State == tuningActApplied {
		st.Reason = tuningReasonApplied
		writeTuningApplyResponseFromStatus(w, st)
		return
	}
	writeTuningActivationResponse(w, st)
}

func writeTuningApplyResponseFromStatus(w http.ResponseWriter, st tuningActivationStatus) {
	payload := map[string]any{"reason": st.Reason, "operation_id": st.OperationID, "state": st.State, "activation": st,
		"message": "Applied by the scheduler at its cycle boundary; entry stays paused until you unpause the strategy."}
	if st.AppliedAt != nil {
		payload["applied_at"] = st.AppliedAt.UTC().Format(time.RFC3339Nano)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(payload)
}

func loadGatedReloadConfig(configPath string, cfg *Config, mu *sync.RWMutex, allow *tuningActivationMarker, ev *regimeSideEvidence) (*Config, error) {
	data, err := os.ReadFile(configPath)
	if err != nil {
		return nil, &reloadLoadError{err: err}
	}
	holds, err := tuningReloadGate(configPath, data, allow)
	if err != nil {
		return nil, err
	}
	mu.RLock()
	preErr := reloadNoEdgeAcknowledgementPreflight(cfg, data)
	mu.RUnlock()
	if preErr != nil {
		return nil, preErr
	}
	nextCfg, err := LoadConfigWithRegimeSideEvidence(configPath, ev)
	if err != nil {
		return nil, &reloadLoadError{err: err}
	}
	if allow != nil {
		if after, rerr := os.ReadFile(configPath); rerr != nil || !bytes.Equal(after, data) {
			return nil, fmt.Errorf("the config changed while the activation reload loaded it")
		}
	}
	for _, id := range applyTuningActivationHolds(nextCfg, holds) {
		fmt.Printf("[reload] %s stays paused: tuning activation %s is pending\n", id, holds[id])
	}
	return nextCfg, nil
}

type reloadLoadError struct{ err error }

func (e *reloadLoadError) Error() string { return e.err.Error() }

func (e *reloadLoadError) Unwrap() error { return e.err }

func reloadErrorVerb(err error) string {
	var le *reloadLoadError
	if errors.As(err, &le) {
		return "reload failed"
	}
	return "reload rejected"
}
