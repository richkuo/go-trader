package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"
)

const improvementRoute = "/api/improvement-analyses"

var improvementRequestIDRE = regexp.MustCompile(`^sia-[0-9]{8}T[0-9]{6}-[0-9a-f]{16}$`)

func newImprovementRequestID(now time.Time) (string, error) {
	id, err := newTradeFeedbackRequestID(now)
	if err != nil {
		return "", err
	}
	return "sia-" + strings.TrimPrefix(id, "tfa-"), nil
}

func decodeImprovementBody(w http.ResponseWriter, r *http.Request, dst interface{}) *tradeReviewError {
	body := http.MaxBytesReader(w, r.Body, tradeFeedbackAnalysisBodyLimit)
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	classify := func(err error, what string) *tradeReviewError {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return reviewErr(http.StatusRequestEntityTooLarge, "request body exceeds %d bytes", tradeFeedbackAnalysisBodyLimit)
		}
		return reviewErr(http.StatusBadRequest, "invalid json body: %s", what)
	}
	if err := dec.Decode(dst); err != nil {
		return classify(err, err.Error())
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		if err == nil {
			return reviewErr(http.StatusBadRequest, "invalid json body: trailing data")
		}
		return classify(err, "trailing data")
	}
	return nil
}

func (ss *StatusServer) improvementPartition(w http.ResponseWriter, r *http.Request) (RiskPartition, bool) {
	filter, ok := ss.uiPartitionParam(w, r)
	if !ok {
		return RiskPartition{}, false
	}
	if filter.All {
		writeJSONError(w, http.StatusBadRequest, "select one partition (live, paper or paper:<source id>); the analysis never spans partitions")
		return RiskPartition{}, false
	}
	return filter.Partition, true
}

func (ss *StatusServer) handleAPIImprovementAnalyses(w http.ResponseWriter, r *http.Request) {
	if ss.rejectIfDraining(w) {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	rest := strings.TrimPrefix(r.URL.Path, improvementRoute)
	if rest != "" && rest != "/" {
		ss.handleAPIImprovementAnalysis(w, r, strings.TrimPrefix(rest, "/"))
		return
	}
	switch r.Method {
	case http.MethodGet:
		if !ss.requireFeedbackAnalysisToken(w, r) {
			return
		}
		p, ok := ss.improvementPartition(w, r)
		if !ok {
			return
		}
		ss.listImprovementAnalyses(w, r, p)
	case http.MethodPost:
		if !ss.requireFeedbackAnalysisToken(w, r) || !requireSameOrigin(w, r) || !requireJSONContentType(w, r) {
			return
		}
		p, ok := ss.improvementPartition(w, r)
		if !ok {
			return
		}
		ss.submitImprovementAnalysis(w, r, p)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (ss *StatusServer) handleAPIImprovementAnalysis(w http.ResponseWriter, r *http.Request, rest string) {
	parts := strings.Split(rest, "/")
	if !ss.requireFeedbackAnalysisToken(w, r) {
		return
	}
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if !requireSameOrigin(w, r) || !requireJSONContentType(w, r) {
		return
	}
	p, ok := ss.improvementPartition(w, r)
	if !ok {
		return
	}
	if len(parts) != 2 || !improvementRequestIDRE.MatchString(parts[0]) {
		writeJSONError(w, http.StatusNotFound, "analysis not found")
		return
	}
	switch parts[1] {
	case "decisions":
		ss.decideImprovementSuggestion(w, r, p, parts[0])
	case "tuning":
		ss.retryImprovementTuning(w, r, p, parts[0])
	default:
		writeJSONError(w, http.StatusNotFound, "analysis route not found")
	}
}

func (ss *StatusServer) improvementUnavailable() string {
	if ss.improvementDown != "" {
		return ss.improvementDown
	}
	return "the improvement analysis service is not running"
}

type improvementSubmit struct {
	Provider string `json:"provider"`
}

func (ss *StatusServer) submitImprovementAnalysis(w http.ResponseWriter, r *http.Request, p RiskPartition) {
	var req improvementSubmit
	if rerr := decodeImprovementBody(w, r, &req); rerr != nil {
		writeJSONError(w, rerr.Status, rerr.Msg)
		return
	}
	if req.Provider != improvementProvider {
		writeJSONError(w, http.StatusBadRequest, "provider must be "+improvementProvider)
		return
	}
	svc := ss.improvement
	if svc == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "strategy improvement analysis is unavailable: "+ss.improvementUnavailable())
		return
	}
	if ok, reason := svc.provider.Available(); !ok {
		writeJSONError(w, http.StatusConflict, fmt.Sprintf("provider %s is unavailable: %s; nothing was started", improvementProvider, reason))
		return
	}
	lease := admitPythonTool(pythonToolImprovementAnalysis)
	if err := lease.refusal(pythonToolImprovementAnalysis); err != nil {
		writeJSONError(w, http.StatusServiceUnavailable, err.Error()+"; nothing was started")
		return
	}
	db, err := ss.stateDB.improvementFile(p)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, err.Error())
		return
	}
	if pending, err := db.pendingImprovementOutcomes(p.String()); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "read pending analyses: "+err.Error())
		return
	} else if pending > 0 {
		writeJSONError(w, http.StatusConflict, fmt.Sprintf("partition %s already has an analysis waiting for its provider outcome; nothing was started", p))
		return
	}
	settings, engine := ss.currentImprovementConfig()
	if settings.APIModel == "" {
		writeJSONError(w, http.StatusConflict, fmt.Sprintf("provider %s is unavailable: %s; nothing was started", improvementProvider, strategyImprovementUnavailableReason(settings)))
		return
	}
	build, rerr := ss.buildImprovementBundle(r.Context(), p, settings, time.Time{})
	if rerr != nil {
		writeJSONError(w, rerr.Status, rerr.Msg+"; nothing was started")
		return
	}
	if len(build.eligible) == 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"error": fmt.Sprintf("no strategy in partition %s is eligible; nothing was started", p),
			"evidence_cutoff": build.bundle.EvidenceCutoff, "exclusions": build.bundle.Exclusions})
		return
	}
	if reason := paidAnalysisBundleRefusal(build.bundleJSON); reason != "" {
		writeJSONError(w, http.StatusConflict, reason+"; nothing was started")
		return
	}
	now := time.Now().UTC()
	requestID, err := newImprovementRequestID(now)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "request id: "+err.Error())
		return
	}
	res, status, msg := svc.lane.reserve()
	if status != 0 {
		writeJSONError(w, status, msg)
		return
	}
	accPayload, _ := json.Marshal(improvementAcceptedPayload{Eligible: build.eligible, Exclusions: build.bundle.Exclusions})
	ev := &improvementEvent{Partition: p.String(), RequestID: requestID, Provider: improvementProvider, Model: settings.APIModel,
		Effort: settings.APIEffort, TimeoutS: settings.TimeoutS, MinClosedTrades: settings.MinClosedTrades, MaxStrategies: settings.MaxStrategies,
		BundleVersion: improvementBundleVersion, BundleSHA256: build.digest(), SnapshotSHA256: build.evidence.digest,
		ConfigSHA256: build.configSHA256, RosterSHA256: build.rosterSHA256, EvidenceCutoff: build.bundle.EvidenceCutoff,
		PayloadJSON: string(accPayload), BundleJSON: string(build.bundleJSON), CreatedAt: now}
	ss.configWriteMu.Lock()
	refusal := ""
	if digest, err := tradeFeedbackConfigDigest(ss.configPath); err != nil || digest != build.configSHA256 {
		refusal = "the config changed while the request was prepared"
	} else if improvementRosterDigest(ss.improvementMembers(p)) != build.rosterSHA256 {
		refusal = "the partition roster changed while the request was prepared"
	} else {
		for _, id := range build.eligible {
			sc, ok := ss.strategyConfig(id)
			if !ok {
				refusal = fmt.Sprintf("strategy %q left the running roster", id)
				break
			}
			if r := ss.tradeFeedbackContextRefusal(tradeFeedbackContextFor(sc)); r != "" {
				refusal = r
				break
			}
		}
	}
	if refusal == "" {
		err = db.InsertImprovementAccepted(ev, improvementPendingCheck(p.String()))
	}
	ss.configWriteMu.Unlock()
	if refusal != "" {
		svc.lane.release(res)
		writeJSONError(w, http.StatusConflict, refusal+"; nothing was started")
		return
	}
	if errors.Is(err, errImprovementPending) {
		svc.lane.release(res)
		writeJSONError(w, http.StatusConflict, fmt.Sprintf("partition %s already has an analysis waiting for its provider outcome; nothing was started", p))
		return
	}
	if err != nil {
		svc.lane.release(res)
		status := http.StatusInternalServerError
		if errors.Is(err, errImprovementConflict) {
			status = http.StatusConflict
		}
		writeJSONError(w, status, "record analysis admission: "+tradeFeedbackRedact(err.Error(), ss.statusToken)+"; nothing was started")
		return
	}
	if verr := build.verifySnapshot(ss.stateDB, build.evidence.digest); verr != nil {
		svc.lane.release(res)
		msg := truncateUTF8(tradeFeedbackRedact(verr.Error(), ss.statusToken), tradeFeedbackAnalysisErrorLimit)
		failed := improvementEvent{Partition: p.String(), RequestID: requestID, Kind: improvementFailed, Provider: improvementProvider,
			Model: settings.APIModel, Effort: settings.APIEffort, Error: msg + "; the provider was not called"}
		if _, aerr := db.AppendImprovementEvent(&failed, nil); aerr != nil {
			svc.setUnresolved(p, requestID, aerr.Error())
			log.Printf("[strategy-improvement] %s %s: WARN: record the refused admission: %v", p, requestID, aerr)
		}
		status := http.StatusInternalServerError
		if errors.Is(verr, errImprovementConflict) || errors.Is(verr, errImprovementReadBudget) || errors.Is(verr, context.DeadlineExceeded) {
			status = http.StatusConflict
		}
		writeJSONError(w, status, msg+"; nothing was started")
		return
	}
	job := &tradeFeedbackAnalysisJob{
		RequestID: requestID, StrategyID: p.String(), Provider: improvementProvider, Adapter: svc.provider,
		Admission: tradeFeedbackAdmission{Model: settings.APIModel, Effort: settings.APIEffort, Engine: engine},
		Bundle:    build.bundleJSON, BundleSHA256: build.digest(), Deadline: now.Add(time.Duration(settings.TimeoutS) * time.Second),
		Settings: tradeFeedbackAnalysisSettings{TimeoutS: settings.TimeoutS}, ConfigPath: ss.configPath, ConfigSHA256: build.configSHA256, Lease: lease, db: db,
		validator: svc.validator(ss.configPath, build.configSHA256), terminalWriter: svc.outcomeWriter(p, *ev),
		logPrefix: "[strategy-improvement]",
	}
	svc.lane.enqueue(res, job)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"request_id": requestID, "status": improvementAccepted, "partition": p.String(),
		"bundle_sha256": build.digest(), "eligible": build.eligible, "evidence_cutoff": build.bundle.EvidenceCutoff})
}

type improvementDecisionRequest struct {
	Attempt       int    `json:"attempt"`
	StrategyID    string `json:"strategy_id"`
	SuggestionKey string `json:"suggestion_key"`
	Decision      string `json:"decision"`
}

func (ss *StatusServer) decideImprovementSuggestion(w http.ResponseWriter, r *http.Request, p RiskPartition, requestID string) {
	var req improvementDecisionRequest
	if rerr := decodeImprovementBody(w, r, &req); rerr != nil {
		writeJSONError(w, rerr.Status, rerr.Msg)
		return
	}
	if req.Decision != improvementRejected || req.Attempt <= 0 || req.StrategyID == "" || req.SuggestionKey == "" {
		writeJSONError(w, http.StatusBadRequest, "send attempt, strategy_id, suggestion_key and decision \"rejected\"")
		return
	}
	db, err := ss.stateDB.improvementFile(p)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, err.Error())
		return
	}
	if _, err := db.ReadImprovementRequest(p.String(), requestID); err != nil {
		if errors.Is(err, errImprovementUnknownRequest) {
			writeJSONError(w, http.StatusNotFound, "analysis not found in this partition")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	ev := improvementEvent{Partition: p.String(), RequestID: requestID, Kind: improvementRejected, Attempt: req.Attempt,
		StrategyID: req.StrategyID, SuggestionKey: req.SuggestionKey}
	var inserted bool
	if svc := ss.improvement; svc != nil {
		svc.mu.Lock()
		inserted, err = db.AppendImprovementEvent(&ev, nil)
		svc.mu.Unlock()
	} else {
		inserted, err = db.AppendImprovementEvent(&ev, nil)
	}
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, errImprovementConflict) {
			status = http.StatusConflict
		}
		writeJSONError(w, status, tradeFeedbackRedact(err.Error(), ss.statusToken))
		return
	}
	state := "recorded"
	if !inserted {
		state = "unchanged"
	}
	writeJSON(w, map[string]interface{}{"status": state, "decision": improvementRejected, "request_id": requestID,
		"attempt": req.Attempt, "strategy_id": req.StrategyID, "suggestion_key": req.SuggestionKey})
}

func (ss *StatusServer) retryImprovementTuning(w http.ResponseWriter, r *http.Request, p RiskPartition, requestID string) {
	var req struct{}
	if rerr := decodeImprovementBody(w, r, &req); rerr != nil {
		writeJSONError(w, rerr.Status, rerr.Msg)
		return
	}
	svc := ss.improvement
	if svc == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "strategy improvement analysis is unavailable: "+ss.improvementUnavailable())
		return
	}
	if rerr := svc.launch(r.Context(), p, requestID, true); rerr != nil {
		writeJSONError(w, rerr.Status, rerr.Msg)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"request_id": requestID, "status": improvementTuningStarted})
}

type improvementApplyView struct {
	Available       bool   `json:"available"`
	Reason          string `json:"reason,omitempty"`
	Eligibility     string `json:"eligibility,omitempty"`
	AppliedAt       string `json:"applied_at,omitempty"`
	ActivationState string `json:"activation_state,omitempty"`
}

type improvementSuggestionView struct {
	StrategyID    string                       `json:"strategy_id"`
	SuggestionKey string                       `json:"suggestion_key"`
	RunID         string                       `json:"run_id"`
	Detail        improvementSuggestionPayload `json:"detail"`
	Rejected      bool                         `json:"rejected"`
	Apply         improvementApplyView         `json:"apply"`
}

type improvementAttemptView struct {
	Attempt     int                         `json:"attempt"`
	State       string                      `json:"state"`
	RunID       string                      `json:"run_id,omitempty"`
	RunStatus   string                      `json:"run_status,omitempty"`
	Error       string                      `json:"error,omitempty"`
	Class       string                      `json:"class,omitempty"`
	Ranked      *improvementRankedPayload   `json:"ranked,omitempty"`
	Suggestions []improvementSuggestionView `json:"suggestions"`
}

type improvementRequestView struct {
	RequestID         string                   `json:"request_id"`
	Status            string                   `json:"status"`
	Progress          string                   `json:"progress,omitempty"`
	Unresolved        string                   `json:"unresolved,omitempty"`
	Provider          string                   `json:"provider"`
	Model             string                   `json:"model"`
	ModelVerification string                   `json:"model_verification,omitempty"`
	Effort            string                   `json:"effort"`
	TimeoutS          int                      `json:"timeout_s"`
	MinClosedTrades   int                      `json:"min_closed_trades"`
	MaxStrategies     int                      `json:"max_strategies"`
	AcceptedAt        time.Time                `json:"accepted_at"`
	EvidenceCutoff    string                   `json:"evidence_cutoff"`
	BundleSHA256      string                   `json:"bundle_sha256"`
	Eligible          []string                 `json:"eligible"`
	Exclusions        []improvementExclusion   `json:"exclusions"`
	Error             string                   `json:"error,omitempty"`
	Summary           string                   `json:"summary,omitempty"`
	Confidence        string                   `json:"confidence,omitempty"`
	Proposals         []improvementProposal    `json:"proposals"`
	ValidationReasons []string                 `json:"validation_reasons,omitempty"`
	Attempts          []improvementAttemptView `json:"attempts"`
	RetryAllowed      bool                     `json:"retry_allowed"`
	Usage             json.RawMessage          `json:"usage,omitempty"`
}

func improvementRequestStatus(req *improvementRequest) string {
	switch {
	case req.Outcome == nil:
		return improvementAccepted
	case req.Outcome.Kind != improvementOK:
		return req.Outcome.Kind
	case req.Outcome.SpecSHA256 == "":
		return "completed_no_proposals"
	}
	a := req.latest()
	switch {
	case a == nil:
		return "validated"
	case a.End != nil:
		return a.End.Kind
	case a.Started != nil:
		return "tuning"
	}
	return improvementTuningRequested
}

func (ss *StatusServer) improvementApplyIndex(runID string) (map[string]map[string]interface{}, string) {
	if ss.tuning == nil {
		return nil, "the tuning service is unavailable"
	}
	detail, err := ss.tuning.detail(runID)
	if errors.Is(err, os.ErrNotExist) {
		return nil, "the run's artifacts are gone; approval is unavailable"
	}
	if err != nil {
		return nil, "the run's artifacts are unreadable: " + err.Error()
	}
	overlayTuningApplyEligibility(&detail, ss.configPath, ss.tuning)
	overlayTypedApplyEligibility(&detail, ss.configPath, ss.tuningActivation)
	out := map[string]map[string]interface{}{}
	strategies, _ := detail.Results["strategies"].([]interface{})
	for _, raw := range strategies {
		e, _ := raw.(map[string]interface{})
		sid, _ := e["strategy_id"].(string)
		rows, _ := e["ranked"].([]interface{})
		for _, rr := range rows {
			row, _ := rr.(map[string]interface{})
			key, _ := row["key"].(string)
			if sid != "" && key != "" {
				out[sid+"\x00"+key] = row
			}
		}
	}
	return out, ""
}

func (ss *StatusServer) improvementRequestViewFor(p RiskPartition, req *improvementRequest, progress map[string]string) improvementRequestView {
	acc := req.Accepted
	v := improvementRequestView{RequestID: acc.RequestID, Status: improvementRequestStatus(req), Provider: acc.Provider, Model: acc.Model,
		Effort: acc.Effort, TimeoutS: acc.TimeoutS, MinClosedTrades: acc.MinClosedTrades, MaxStrategies: acc.MaxStrategies,
		AcceptedAt: acc.CreatedAt, EvidenceCutoff: acc.EvidenceCutoff, BundleSHA256: acc.BundleSHA256, Eligible: []string{},
		Exclusions: []improvementExclusion{}, Proposals: []improvementProposal{}, Attempts: []improvementAttemptView{}}
	var accPayload improvementAcceptedPayload
	if json.Unmarshal([]byte(acc.PayloadJSON), &accPayload) == nil {
		if accPayload.Eligible != nil {
			v.Eligible = accPayload.Eligible
		}
		if accPayload.Exclusions != nil {
			v.Exclusions = accPayload.Exclusions
		}
	}
	if req.Outcome == nil {
		v.Progress = progress[acc.RequestID]
	}
	if ss.improvement != nil {
		v.Unresolved = ss.improvement.unresolvedFor(p, acc.RequestID)
	}
	if o := req.Outcome; o != nil {
		v.Error, v.ModelVerification = o.Error, o.ModelVerification
		if o.UsageJSON != "" && json.Valid([]byte(o.UsageJSON)) {
			v.Usage = json.RawMessage(o.UsageJSON)
		}
		if payload, err := decodeImprovementOutcome(o); err == nil && payload.Validation != nil {
			v.Summary, v.Confidence = payload.Validation.Summary, payload.Validation.Confidence
			v.ValidationReasons = payload.Validation.Reasons
			if payload.Validation.Proposals != nil && o.Kind == improvementOK {
				v.Proposals = payload.Validation.Proposals
			}
		}
	}
	applyCache := map[string]map[string]map[string]interface{}{}
	applyErr := map[string]string{}
	for _, a := range req.Attempts {
		av := improvementAttemptView{Attempt: a.Attempt, State: improvementTuningRequested, Suggestions: []improvementSuggestionView{}}
		if a.Started != nil {
			av.State, av.RunID = "tuning", a.Started.RunID
			if ss.tuning != nil {
				if rec, ok := ss.tuning.record(a.Started.RunID); ok {
					av.RunStatus = string(rec.Status)
				} else {
					av.RunStatus = "pruned"
				}
			}
		}
		if a.End != nil {
			av.State, av.Error = a.End.Kind, a.End.Error
			if a.End.RunID != "" {
				av.RunID = a.End.RunID
			}
			var cls struct {
				Class string `json:"class"`
			}
			if a.End.Kind != improvementRanked && json.Unmarshal([]byte(a.End.PayloadJSON), &cls) == nil {
				av.Class = cls.Class
			}
			if a.End.Kind == improvementRanked {
				var rp improvementRankedPayload
				if json.Unmarshal([]byte(a.End.PayloadJSON), &rp) == nil {
					av.Ranked = &rp
				}
			}
		}
		rejected := map[string]bool{}
		for _, r := range a.Rejections {
			rejected[r.StrategyID+"\x00"+r.SuggestionKey] = true
		}
		for _, s := range a.Suggestions {
			sv := improvementSuggestionView{StrategyID: s.StrategyID, SuggestionKey: s.SuggestionKey, RunID: s.RunID,
				Rejected: rejected[s.StrategyID+"\x00"+s.SuggestionKey]}
			_ = json.Unmarshal([]byte(s.PayloadJSON), &sv.Detail)
			idx, ok := applyCache[s.RunID]
			if !ok {
				idx, applyErr[s.RunID] = ss.improvementApplyIndex(s.RunID)
				applyCache[s.RunID] = idx
			}
			sv.Apply = improvementApplyFor(ss, s, idx, applyErr[s.RunID], sv.Rejected)
			av.Suggestions = append(av.Suggestions, sv)
		}
		v.Attempts = append(v.Attempts, av)
	}
	if latest := req.latest(); req.Outcome != nil && req.Outcome.Kind == improvementOK && req.Outcome.SpecSHA256 != "" && latest != nil &&
		latest.End != nil && (latest.End.Kind == improvementTuningFailed || latest.End.Kind == improvementTuningInterrupted) {
		v.RetryAllowed = true
	}
	return v
}

func improvementApplyFor(ss *StatusServer, s improvementEvent, idx map[string]map[string]interface{}, idxErr string, rejected bool) improvementApplyView {
	out := improvementApplyView{}
	if ss.tuningActivation != nil {
		for _, st := range ss.tuningActivation.statusesForRun(s.RunID) {
			if st.Operation.StrategyID == s.StrategyID && st.Operation.SuggestionKey == s.SuggestionKey {
				out.ActivationState = st.State
				if st.AppliedAt != nil {
					out.AppliedAt = st.AppliedAt.UTC().Format(time.RFC3339Nano)
				}
			}
		}
	}
	switch {
	case rejected:
		out.Reason = "rejected in this panel"
		return out
	case idxErr != "":
		out.Reason = idxErr
		return out
	}
	row, ok := idx[s.StrategyID+"\x00"+s.SuggestionKey]
	if !ok {
		out.Reason = "the run no longer lists this suggestion; approval is unavailable"
		return out
	}
	out.Eligibility, _ = row["apply_eligibility"].(string)
	if at, ok := row["applied_at"].(string); ok && out.AppliedAt == "" {
		out.AppliedAt = at
	}
	if out.Eligibility == tuningEligEligible {
		out.Available = true
		return out
	}
	out.Reason = "approval is unavailable: " + out.Eligibility
	if msg, ok := row["apply_refusal"].(string); ok && msg != "" {
		out.Reason += " (" + msg + ")"
	}
	return out
}

type improvementEligibilityView struct {
	EvidenceCutoff string                 `json:"evidence_cutoff"`
	ScoringWindows map[string][]*string   `json:"scoring_windows"`
	Eligible       []string               `json:"eligible"`
	EligibleTotal  int                    `json:"eligible_total"`
	Exclusions     []improvementExclusion `json:"exclusions"`
	BundleSHA256   string                 `json:"bundle_sha256"`
}

type improvementProviderView struct {
	ID        string `json:"id"`
	Available bool   `json:"available"`
	Reason    string `json:"reason,omitempty"`
	Model     string `json:"model"`
	Effort    string `json:"effort"`
}

func (ss *StatusServer) listImprovementAnalyses(w http.ResponseWriter, r *http.Request, p RiskPartition) {
	view := r.URL.Query().Get("view")
	if r.URL.Query().Has("view") && view != "history" {
		writeJSONError(w, http.StatusBadRequest, "view must be history when set")
		return
	}
	db, err := ss.stateDB.improvementFile(p)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, err.Error())
		return
	}
	history, err := db.ReadImprovementHistory(p.String(), improvementHistoryLimit)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "read analyses: "+err.Error())
		return
	}
	progress := map[string]string{}
	if ss.improvement != nil {
		progress = ss.improvement.lane.progressSnapshot()
	}
	analyses := make([]improvementRequestView, 0, len(history))
	for _, req := range history {
		analyses = append(analyses, ss.improvementRequestViewFor(p, req, progress))
	}
	settings := ss.currentImprovementSettings()
	resp := map[string]interface{}{
		"partition":          p.String(),
		"available":          ss.improvement != nil,
		"unavailable_reason": "",
		"settings":           settings,
		"analyses":           analyses,
		"changes_settings":   false,
	}
	if ss.improvement == nil {
		resp["unavailable_reason"] = ss.improvementUnavailable()
	}
	prov := improvementProviderView{ID: improvementProvider, Model: settings.APIModel, Effort: settings.APIEffort}
	if ss.improvement != nil {
		prov.Available, prov.Reason = ss.improvement.provider.Available()
	} else {
		prov.Reason = ss.improvementUnavailable()
	}
	resp["provider"] = prov
	if ss.tuning != nil {
		resp["held_runs"] = len(ss.tuning.heldRuns())
	}
	if view != "history" {
		build, rerr := ss.buildImprovementBundle(r.Context(), p, settings, time.Time{})
		if rerr != nil {
			resp["eligibility_error"] = rerr.Msg
		} else {
			resp["eligibility"] = improvementEligibilityView{EvidenceCutoff: build.bundle.EvidenceCutoff, ScoringWindows: build.bundle.ScoringWindows,
				Eligible: append([]string{}, build.eligible...), EligibleTotal: len(build.eligible), Exclusions: build.bundle.Exclusions,
				BundleSHA256: build.digest()}
		}
	}
	writeJSON(w, resp)
}

type improvementQuerier interface {
	QueryRow(query string, args ...interface{}) *sql.Row
}

func improvementPendingCheck(partition string) improvementTxCheck {
	return func(tx *sql.Tx) error {
		n, err := countPendingImprovementOutcomes(tx, partition)
		if err != nil {
			return fmt.Errorf("read pending analyses: %w", err)
		}
		if n > 0 {
			return errImprovementPending
		}
		return nil
	}
}

func (sdb *StateDB) pendingImprovementOutcomes(partition string) (int, error) {
	if sdb == nil || sdb.db == nil {
		return 0, fmt.Errorf("state db unavailable")
	}
	return countPendingImprovementOutcomes(sdb.db, partition)
}

func countPendingImprovementOutcomes(q improvementQuerier, partition string) (int, error) {
	var n int
	err := q.QueryRow(`SELECT COUNT(*) FROM strategy_improvement_events a WHERE a.partition = ? AND a.event_kind = 'accepted'
		AND NOT EXISTS (SELECT 1 FROM strategy_improvement_events o WHERE o.partition = a.partition AND o.request_id = a.request_id
		AND o.event_kind IN ('ok', 'invalid', 'failed'))`, partition).Scan(&n)
	return n, err
}
