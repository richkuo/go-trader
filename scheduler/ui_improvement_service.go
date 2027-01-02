package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	improvementNoticeCap   = 64
	improvementSweepPeriod = 30 * time.Second
	improvementLaunchBuild = 5 * time.Minute
)

type improvementNotice struct {
	partition RiskPartition
	requestID string
	run       *tuningRunRecord
}

type strategyImprovementService struct {
	ss        *StatusServer
	store     *StateStore
	tuning    *tuningRunManager
	lane      *tradeFeedbackAnalysisManager
	provider  tradeFeedbackAnalysisAdapter
	validator improvementValidatorFactory

	mu sync.Mutex

	notices chan improvementNotice
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	sweep   time.Duration

	stateMu    sync.Mutex
	unresolved map[string]string
}

func improvementKey(p RiskPartition, requestID string) string {
	return p.String() + "\x00" + requestID
}

func (svc *strategyImprovementService) setUnresolved(p RiskPartition, requestID, reason string) {
	svc.stateMu.Lock()
	svc.unresolved[improvementKey(p, requestID)] = tradeFeedbackRedact(reason, svc.ss.statusToken)
	svc.stateMu.Unlock()
}

func (svc *strategyImprovementService) clearUnresolved(p RiskPartition, requestID string) {
	svc.stateMu.Lock()
	delete(svc.unresolved, improvementKey(p, requestID))
	svc.stateMu.Unlock()
}

func (svc *strategyImprovementService) unresolvedFor(p RiskPartition, requestID string) string {
	svc.stateMu.Lock()
	defer svc.stateMu.Unlock()
	return svc.unresolved[improvementKey(p, requestID)]
}

func (svc *strategyImprovementService) notify(n improvementNotice) {
	select {
	case svc.notices <- n:
	default:
		log.Printf("[strategy-improvement] %s %s: notice queue full; the next sweep handles it", n.partition, n.requestID)
	}
}

func (svc *strategyImprovementService) logf(p RiskPartition, requestID string, attempt int, runID, format string, args ...interface{}) {
	prefix := fmt.Sprintf("[strategy-improvement] %s %s", p, requestID)
	if attempt > 0 {
		prefix += fmt.Sprintf(" attempt=%d", attempt)
	}
	if runID != "" {
		prefix += " run=" + runID
	}
	log.Printf("%s: %s", prefix, fmt.Sprintf(format, args...))
}

func newStrategyImprovementService(ss *StatusServer, store *StateStore, tuning *tuningRunManager, lane *tradeFeedbackAnalysisManager) *strategyImprovementService {
	ctx, cancel := context.WithCancel(context.Background())
	return &strategyImprovementService{ss: ss, store: store, tuning: tuning, lane: lane,
		provider: &improvementAPIAdapter{ss: ss}, validator: runImprovementValidator,
		notices: make(chan improvementNotice, improvementNoticeCap), ctx: ctx, cancel: cancel,
		sweep: improvementSweepPeriod, unresolved: map[string]string{}}
}

func (svc *strategyImprovementService) start() {
	svc.tuning.setTerminalHook(func(rec tuningRunRecord) {
		if rec.Origin == nil || rec.Origin.Kind != improvementOriginKind {
			return
		}
		p, err := parseRiskPartition(rec.Origin.Partition)
		if err != nil {
			return
		}
		r := rec
		svc.notify(improvementNotice{partition: p, requestID: rec.Origin.RequestID, run: &r})
	})
	svc.wg.Add(1)
	go svc.loop()
}

func (svc *strategyImprovementService) stop() {
	if svc == nil {
		return
	}
	svc.cancel()
	svc.wg.Wait()
}

func (svc *strategyImprovementService) loop() {
	defer svc.wg.Done()
	ticker := time.NewTicker(svc.sweep)
	defer ticker.Stop()
	for {
		select {
		case <-svc.ctx.Done():
			return
		case n := <-svc.notices:
			if n.run != nil {
				svc.complete(*n.run)
				continue
			}
			if rerr := svc.launch(svc.ctx, n.partition, n.requestID, false); rerr != nil {
				svc.logf(n.partition, n.requestID, 0, "", "launch refused: %s", rerr.Msg)
			}
		case <-ticker.C:
			svc.sweepOnce()
		}
	}
}

func (svc *strategyImprovementService) files() []*StateDB {
	var out []*StateDB
	for _, role := range svc.store.order {
		if db := svc.store.files[role]; db != nil {
			out = append(out, db)
		}
	}
	return out
}

func (svc *strategyImprovementService) sweepOnce() {
	svc.tuning.retryUnpersisted()
	for _, db := range svc.files() {
		reqs, err := db.ReadAllImprovementRequests()
		if err != nil {
			log.Printf("[strategy-improvement] sweep %s: %v", db.storageRoleOf(), err)
			continue
		}
		for _, req := range reqs {
			p, err := parseRiskPartition(req.Accepted.Partition)
			if err != nil {
				continue
			}
			if req.Outcome != nil && req.Outcome.Kind == improvementOK && req.Outcome.SpecSHA256 != "" && len(req.Attempts) == 0 {
				if rerr := svc.launch(svc.ctx, p, req.Accepted.RequestID, false); rerr != nil {
					svc.logf(p, req.Accepted.RequestID, 0, "", "launch refused: %s", rerr.Msg)
				}
				continue
			}
			a := req.activeAttempt()
			if a == nil || a.Started == nil {
				continue
			}
			rec, ok := svc.tuning.record(a.Started.RunID)
			if ok && tuningRunStatusIsTerminal(rec.Status) {
				svc.complete(rec)
				continue
			}
			if !ok {
				if _, pending := svc.tuning.unpersistedTerminal(a.Started.RunID); pending {
					continue
				}
				svc.mu.Lock()
				svc.appendEnd(db, p, req.Accepted.RequestID, a.Attempt, improvementRankingFailed, a.Started.RunID,
					"missing_run", "the linked tuning run is gone; no result can be ranked")
				svc.mu.Unlock()
			}
		}
	}
}

func (svc *strategyImprovementService) appendEnd(db *StateDB, p RiskPartition, requestID string, attempt int, kind, runID, class, msg string) bool {
	payload := ""
	if class != "" {
		raw, _ := json.Marshal(map[string]string{"class": class})
		payload = string(raw)
	}
	ev := improvementEvent{Partition: p.String(), RequestID: requestID, Kind: kind, Attempt: attempt, RunID: runID,
		Error: truncateUTF8(tradeFeedbackRedact(msg, svc.ss.statusToken), tradeFeedbackAnalysisErrorLimit), PayloadJSON: payload}
	if _, err := db.AppendImprovementEvent(&ev, nil); err != nil {
		svc.setUnresolved(p, requestID, fmt.Sprintf("attempt %d: %s could not be recorded: %v", attempt, kind, err))
		svc.logf(p, requestID, attempt, runID, "WARN: %s write failed: %v", kind, err)
		return false
	}
	svc.clearUnresolved(p, requestID)
	svc.logf(p, requestID, attempt, runID, "%s%s", kind, strings.TrimSpace(" "+msg))
	if runID != "" {
		svc.tuning.releaseHold(runID)
	}
	return true
}

type improvementLaunchState struct {
	db       *StateDB
	req      *improvementRequest
	spec     tuningRunSpec
	attempt  int
	cutoff   time.Time
	settings strategyImprovementSettings
}

func (svc *strategyImprovementService) launchState(p RiskPartition, requestID string) (*improvementLaunchState, *tradeReviewError) {
	db, err := svc.store.improvementFile(p)
	if err != nil {
		return nil, reviewErr(http.StatusNotFound, "%v", err)
	}
	req, err := db.ReadImprovementRequest(p.String(), requestID)
	if errors.Is(err, errImprovementUnknownRequest) {
		return nil, reviewErr(http.StatusNotFound, "analysis %s not found in partition %s", requestID, p)
	}
	if err != nil {
		return nil, reviewErr(http.StatusInternalServerError, "read analysis %s: %v", requestID, err)
	}
	if req.Outcome == nil || req.Outcome.Kind != improvementOK || req.Outcome.SpecSHA256 == "" {
		return nil, reviewErr(http.StatusConflict, "analysis %s has no validated proposal to research", requestID)
	}
	if a := req.activeAttempt(); a != nil {
		return nil, reviewErr(http.StatusConflict, "attempt %d of analysis %s is still active", a.Attempt, requestID)
	}
	if a := req.latest(); a != nil && a.End.Kind != improvementTuningFailed && a.End.Kind != improvementTuningInterrupted {
		return nil, reviewErr(http.StatusConflict, "attempt %d of analysis %s ended with %s; only a failed or interrupted attempt can be retried", a.Attempt, requestID, a.End.Kind)
	}
	payload, err := decodeImprovementOutcome(req.Outcome)
	if err != nil || payload.Spec == nil {
		return nil, reviewErr(http.StatusConflict, "analysis %s has an unreadable stored spec", requestID)
	}
	if d, err := improvementSpecDigest(*payload.Spec); err != nil || d != req.Outcome.SpecSHA256 {
		return nil, reviewErr(http.StatusConflict, "analysis %s stored spec does not match its digest", requestID)
	}
	cutoff, err := improvementCutoffTime(req.Accepted.EvidenceCutoff)
	if err != nil {
		return nil, reviewErr(http.StatusConflict, "%v", err)
	}
	settings := strategyImprovementSettings{TimeoutS: req.Accepted.TimeoutS, MinClosedTrades: req.Accepted.MinClosedTrades,
		MaxStrategies: req.Accepted.MaxStrategies, APIModel: req.Accepted.Model, APIEffort: req.Accepted.Effort}
	return &improvementLaunchState{db: db, req: req, spec: *payload.Spec, attempt: req.maxAttempt() + 1, cutoff: cutoff, settings: settings}, nil
}

func (svc *strategyImprovementService) bindingRefusal(p RiskPartition, st *improvementLaunchState, configSHA256, rosterSHA256 string) string {
	acc := st.req.Accepted
	if configSHA256 != acc.ConfigSHA256 {
		return "the config changed after the analysis was accepted; start a new analysis"
	}
	if rosterSHA256 != acc.RosterSHA256 {
		return "the partition roster changed after the analysis was accepted; start a new analysis"
	}
	for _, id := range st.spec.StrategyIDs {
		sc, ok := svc.ss.strategyConfig(id)
		if !ok {
			return fmt.Sprintf("strategy %q left the running roster", id)
		}
		if partitionFor(sc) != p {
			return fmt.Sprintf("strategy %q moved out of partition %s", id, p)
		}
		if refusal := svc.ss.tradeFeedbackContextRefusal(tradeFeedbackContextFor(sc)); refusal != "" {
			return refusal
		}
	}
	return ""
}

func (svc *strategyImprovementService) launch(ctx context.Context, p RiskPartition, requestID string, sync bool) *tradeReviewError {
	st, rerr := svc.launchState(p, requestID)
	if rerr != nil {
		return rerr
	}
	lease := admitPythonTool(pythonToolTuning)
	unavailable := lease.refusal(pythonToolTuning)
	if !sync && (pythonToolUnchecked(unavailable) || pythonContracts.toolPending(pythonToolImprovementMetadata)) {
		return reviewErr(http.StatusServiceUnavailable, "the check of the Python tools has not finished; the next sweep starts the research")
	}
	buildCtx, cancel := context.WithTimeout(ctx, improvementLaunchBuild)
	var build *improvementBuild
	var brerr *tradeReviewError
	if unavailable == nil {
		build, brerr = svc.ss.buildImprovementBundle(buildCtx, p, st.settings, st.cutoff)
	}
	cancel()
	svc.mu.Lock()
	defer svc.mu.Unlock()
	cur, rerr := svc.launchState(p, requestID)
	if rerr != nil {
		return rerr
	}
	if cur.attempt != st.attempt {
		return reviewErr(http.StatusConflict, "another attempt of analysis %s started meanwhile", requestID)
	}
	refuse := func(status int, msg string) *tradeReviewError {
		if !sync {
			svc.appendEnd(cur.db, p, requestID, cur.attempt, improvementTuningFailed, "", "", msg+"; nothing was started")
		}
		return reviewErr(status, "%s; nothing was started", msg)
	}
	if unavailable != nil {
		return refuse(http.StatusServiceUnavailable, unavailable.Error())
	}
	if brerr != nil {
		return refuse(brerr.Status, "rebuild the accepted input: "+brerr.Msg)
	}
	if build.digest() != cur.req.Accepted.BundleSHA256 {
		return refuse(http.StatusConflict, "the analysis input changed since it was accepted (bundle digest differs)")
	}
	spec := cur.spec
	spec.Origin = &tuningRunOrigin{Kind: improvementOriginKind, Partition: p.String(), RequestID: requestID, Attempt: cur.attempt,
		SpecSHA256: cur.req.Outcome.SpecSHA256}
	spec.ExpectedConfigSHA256 = cur.req.Accepted.ConfigSHA256
	spec.EvidenceBefore = cur.req.Accepted.EvidenceCutoff
	svc.ss.configWriteMu.Lock()
	refusal := svc.bindingRefusal(p, cur, build.configSHA256, improvementRosterDigest(svc.ss.improvementMembers(p)))
	var appendErr error
	if refusal == "" {
		digest, err := tradeFeedbackConfigDigest(svc.ss.configPath)
		if err != nil || digest != cur.req.Accepted.ConfigSHA256 {
			refusal = "the config changed after the analysis was accepted; start a new analysis"
		}
	}
	if refusal == "" {
		ev := improvementEvent{Partition: p.String(), RequestID: requestID, Kind: improvementTuningRequested, Attempt: cur.attempt,
			SpecSHA256: cur.req.Outcome.SpecSHA256, ConfigSHA256: cur.req.Accepted.ConfigSHA256, SnapshotSHA256: cur.req.Accepted.SnapshotSHA256}
		_, appendErr = cur.db.AppendImprovementEvent(&ev, nil)
	}
	svc.ss.configWriteMu.Unlock()
	if refusal != "" {
		return refuse(http.StatusConflict, refusal)
	}
	if appendErr != nil {
		return refuse(http.StatusConflict, "record the launch intent: "+appendErr.Error())
	}
	fail := func(status int, msg string) *tradeReviewError {
		svc.appendEnd(cur.db, p, requestID, cur.attempt, improvementTuningFailed, "", "", msg)
		return reviewErr(status, "%s", msg)
	}
	if verr := build.verifySnapshot(svc.ss.stateDB, cur.req.Accepted.SnapshotSHA256); verr != nil {
		status := http.StatusInternalServerError
		if errors.Is(verr, errImprovementConflict) || errors.Is(verr, errImprovementReadBudget) || errors.Is(verr, context.DeadlineExceeded) {
			status = http.StatusConflict
		}
		return fail(status, verr.Error()+"; nothing was started")
	}
	if err := svc.tuning.reserveSlot(); err != nil {
		return fail(http.StatusTooManyRequests, "the tuning queue is full; nothing was started")
	}
	rec, job, err := svc.tuning.admit(spec, lease)
	if err != nil {
		svc.tuning.releaseSlot()
		return fail(http.StatusInternalServerError, "admit the tuning run: "+err.Error())
	}
	started := improvementEvent{Partition: p.String(), RequestID: requestID, Kind: improvementTuningStarted, Attempt: cur.attempt, RunID: rec.ID}
	if _, err := cur.db.AppendImprovementEvent(&started, nil); err != nil {
		svc.tuning.releaseSlot()
		if aerr := svc.tuning.abandon(rec, "the improvement audit could not record the start; the run was not published"); aerr != nil {
			svc.logf(p, requestID, cur.attempt, rec.ID, "WARN: abandon run: %v", aerr)
		}
		return fail(http.StatusInternalServerError, "record the tuning start: "+err.Error())
	}
	svc.tuning.publishReserved(job)
	svc.logf(p, requestID, cur.attempt, rec.ID, "tuning_started for %d strateg(ies)", len(spec.StrategyIDs))
	return nil
}

func (svc *strategyImprovementService) complete(rec tuningRunRecord) {
	o := rec.Origin
	if o == nil || o.Kind != improvementOriginKind || !tuningRunStatusIsTerminal(rec.Status) {
		return
	}
	p, err := parseRiskPartition(o.Partition)
	if err != nil {
		return
	}
	svc.mu.Lock()
	defer svc.mu.Unlock()
	db, err := svc.store.improvementFile(p)
	if err != nil {
		return
	}
	req, err := db.ReadImprovementRequest(p.String(), o.RequestID)
	if err != nil {
		svc.logf(p, o.RequestID, o.Attempt, rec.ID, "WARN: read request: %v", err)
		return
	}
	a := req.attempt(o.Attempt)
	if a == nil || a.Started == nil || a.Started.RunID != rec.ID || req.Outcome == nil || req.Outcome.SpecSHA256 != o.SpecSHA256 {
		return
	}
	if a.End != nil {
		svc.tuning.releaseHold(rec.ID)
		return
	}
	switch rec.Status {
	case tuningRunCompleted:
		svc.rank(db, p, req, a, rec)
	case tuningRunInterrupted:
		svc.appendEnd(db, p, o.RequestID, o.Attempt, improvementTuningInterrupted, rec.ID, "", rec.Error)
	default:
		svc.appendEnd(db, p, o.RequestID, o.Attempt, improvementTuningFailed, rec.ID, "", fmt.Sprintf("tuning run %s: %s", rec.Status, rec.Error))
	}
}

func (svc *strategyImprovementService) rank(db *StateDB, p RiskPartition, req *improvementRequest, a *improvementAttempt, rec tuningRunRecord) {
	detail, err := svc.tuning.detail(rec.ID)
	if err != nil {
		class := "unreadable_artifacts"
		if errors.Is(err, os.ErrNotExist) {
			class = "missing_run"
		}
		svc.appendEnd(db, p, req.Accepted.RequestID, a.Attempt, improvementRankingFailed, rec.ID, class, "read the tuning run: "+err.Error())
		return
	}
	payload, err := decodeImprovementOutcome(req.Outcome)
	if err != nil || payload.Validation == nil || payload.Spec == nil {
		svc.appendEnd(db, p, req.Accepted.RequestID, a.Attempt, improvementRankingFailed, rec.ID, "unreadable_audit", "the stored proposals are unreadable")
		return
	}
	bundleJSON, err := db.ReadImprovementBundle(p.String(), req.Accepted.RequestID)
	if err != nil {
		svc.appendEnd(db, p, req.Accepted.RequestID, a.Attempt, improvementRankingFailed, rec.ID, "unreadable_audit", "read the accepted bundle: "+err.Error())
		return
	}
	var bundle improvementBundle
	if err := json.Unmarshal([]byte(bundleJSON), &bundle); err != nil {
		svc.appendEnd(db, p, req.Accepted.RequestID, a.Attempt, improvementRankingFailed, rec.ID, "unreadable_audit", "decode the accepted bundle: "+err.Error())
		return
	}
	ranked, suggestions, class, err := rankImprovementRun(detail, req.Accepted, payload, bundle, func(id string) bool {
		_, ok := svc.ss.strategyConfig(id)
		return ok
	})
	if err != nil {
		svc.appendEnd(db, p, req.Accepted.RequestID, a.Attempt, improvementRankingFailed, rec.ID, class, err.Error())
		return
	}
	ranked.Partition, ranked.RequestID, ranked.Attempt, ranked.RunID = p.String(), req.Accepted.RequestID, a.Attempt, rec.ID
	ranked.CreatedAt = time.Now().UTC()
	if _, err := db.AppendImprovementRanking(&ranked, suggestions); err != nil {
		svc.setUnresolved(p, req.Accepted.RequestID, fmt.Sprintf("attempt %d: the ranking could not be recorded: %v", a.Attempt, err))
		svc.logf(p, req.Accepted.RequestID, a.Attempt, rec.ID, "WARN: ranking write failed: %v", err)
		return
	}
	svc.clearUnresolved(p, req.Accepted.RequestID)
	svc.logf(p, req.Accepted.RequestID, a.Attempt, rec.ID, "ranked %d suggestion(s)", len(suggestions))
	svc.tuning.releaseHold(rec.ID)
}

func improvementOriginMatches(rec tuningRunRecord, p RiskPartition, req *improvementRequest, attempt int) bool {
	o := rec.Origin
	return o != nil && o.Kind == improvementOriginKind && o.Partition == p.String() && o.RequestID == req.Accepted.RequestID &&
		o.Attempt == attempt && req.Outcome != nil && o.SpecSHA256 == req.Outcome.SpecSHA256
}

func (svc *strategyImprovementService) recover(now time.Time) (int, error) {
	runs := svc.tuning.list()
	changed := 0
	var errs []string
	resolved := map[string]bool{}
	known := map[string]bool{}
	for _, role := range svc.store.order {
		db := svc.store.files[role]
		if db == nil {
			continue
		}
		owned := svc.store.layout.partitionsForRole(role)
		reqs, err := db.ReadAllImprovementRequests()
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", role, err))
			continue
		}
		for _, req := range reqs {
			p, perr := parseRiskPartition(req.Accepted.Partition)
			if perr != nil || p == unassignedPartition || !partitionInList(p, owned) {
				errs = append(errs, fmt.Sprintf("%s: analysis %s names partition %q that this file does not own; left unresolved", role, req.Accepted.RequestID, req.Accepted.Partition))
				continue
			}
			id := req.Accepted.RequestID
			for _, a := range req.Attempts {
				if a.Started != nil {
					known[a.Started.RunID] = true
					if a.End != nil {
						resolved[a.Started.RunID] = true
					}
				}
			}
			ok := func(e error) {
				if e != nil {
					errs = append(errs, fmt.Sprintf("%s: analysis %s: %v", role, id, e))
				} else {
					changed++
				}
			}
			switch {
			case req.Outcome == nil:
				_, err := db.AppendImprovementEvent(&improvementEvent{Partition: p.String(), RequestID: id, Kind: improvementFailed,
					Provider: req.Accepted.Provider, Model: req.Accepted.Model, Effort: req.Accepted.Effort,
					Error: improvementInterruptedMessage, CreatedAt: now}, nil)
				ok(err)
				continue
			case req.Outcome.Kind != improvementOK || req.Outcome.SpecSHA256 == "":
				continue
			case len(req.Attempts) == 0:
				_, err := db.AppendImprovementEvent(&improvementEvent{Partition: p.String(), RequestID: id, Kind: improvementTuningFailed,
					Attempt: 1, Error: "the scheduler restarted before research was requested; retry to start it", CreatedAt: now}, nil)
				ok(err)
				continue
			}
			a := req.activeAttempt()
			if a == nil {
				continue
			}
			if a.Started == nil {
				var match *tuningRunRecord
				for i := range runs {
					if improvementOriginMatches(runs[i], p, req, a.Attempt) {
						match = &runs[i]
					}
				}
				if match == nil || match.Status == tuningRunRejected {
					_, err := db.AppendImprovementEvent(&improvementEvent{Partition: p.String(), RequestID: id, Kind: improvementTuningFailed,
						Attempt: a.Attempt, Error: "the scheduler restarted after the launch intent and no admitted tuning run exists; retry to start it", CreatedAt: now}, nil)
					ok(err)
					if match != nil {
						resolved[match.ID] = true
					}
					continue
				}
				_, err := db.AppendImprovementEvent(&improvementEvent{Partition: p.String(), RequestID: id, Kind: improvementTuningStarted,
					Attempt: a.Attempt, RunID: match.ID, CreatedAt: now}, nil)
				if err != nil {
					ok(err)
					continue
				}
				known[match.ID] = true
				a.Started = &improvementEvent{RunID: match.ID}
			}
			rec, found := svc.tuning.record(a.Started.RunID)
			if !found || !improvementOriginMatches(rec, p, req, a.Attempt) {
				_, err := db.AppendImprovementEvent(&improvementEvent{Partition: p.String(), RequestID: id, Kind: improvementRankingFailed,
					Attempt: a.Attempt, RunID: a.Started.RunID, PayloadJSON: `{"class":"missing_run"}`,
					Error: "the linked tuning run is missing after restart; no result can be ranked", CreatedAt: now}, nil)
				ok(err)
				resolved[a.Started.RunID] = err == nil
				continue
			}
			if tuningRunStatusIsTerminal(rec.Status) {
				svc.complete(rec)
				if r2, err := db.ReadImprovementRequest(p.String(), id); err == nil {
					if a2 := r2.attempt(a.Attempt); a2 != nil && a2.End != nil {
						resolved[rec.ID] = true
						changed++
					}
				}
			}
		}
	}
	if len(errs) > 0 {
		return changed, errors.New(strings.Join(errs, "; "))
	}
	for _, rec := range runs {
		if rec.Origin == nil {
			continue
		}
		if resolved[rec.ID] || !known[rec.ID] && rec.Status != tuningRunQueued && rec.Status != tuningRunRunning {
			svc.tuning.releaseHold(rec.ID)
		}
	}
	svc.tuning.pruneRetainedRuns()
	return changed, nil
}

func startStrategyImprovement(server *StatusServer, store *StateStore, tuning *tuningRunManager, lane *tradeFeedbackAnalysisManager) *strategyImprovementService {
	if server == nil {
		return nil
	}
	switch {
	case store == nil:
		server.improvementDown = "the state store is unavailable"
	case tuning == nil:
		server.improvementDown = "the tuning service is unavailable"
	case lane == nil:
		server.improvementDown = "the shared analysis lane is unavailable: " + server.feedbackAnalysisUnavailableReason()
	}
	if server.improvementDown != "" {
		return nil
	}
	for _, role := range store.order {
		if db := store.files[role]; db != nil && db.readOnly {
			server.improvementDown = "the state files are open read-only"
			return nil
		}
	}
	svc := newStrategyImprovementService(server, store, tuning, lane)
	if server.improvementProviderOverride != nil {
		svc.provider = server.improvementProviderOverride
	}
	if server.improvementValidatorOverride != nil {
		svc.validator = server.improvementValidatorOverride
	}
	n, err := svc.recover(time.Now().UTC())
	if n > 0 {
		log.Printf("[strategy-improvement] restart recovery recorded %d event(s)", n)
	}
	if err != nil {
		server.improvementDown = "restart recovery failed: " + err.Error()
		log.Printf("[strategy-improvement] WARN: analysis stays unavailable; %d linked tuning run(s) stay held from pruning: %v", len(tuning.heldRuns()), err)
		return nil
	}
	if held := len(tuning.heldRuns()); held > 0 {
		log.Printf("[strategy-improvement] %d linked tuning run(s) are held from pruning until their audit event commits", held)
	}
	svc.start()
	server.improvement = svc
	return svc
}
