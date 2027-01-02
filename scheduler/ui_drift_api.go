package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

type driftStartRequest struct {
	Partition    string             `json:"partition"`
	StrategyIDs  []string           `json:"strategy_ids,omitempty"`
	Mode         string             `json:"mode,omitempty"`
	MarketSource string             `json:"market_source,omitempty"`
	Interval     *driftIntervalSpec `json:"interval,omitempty"`
}

func (ss *StatusServer) handleAPIDriftRuns(w http.ResponseWriter, r *http.Request) {
	if ss.rejectIfDraining(w) {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	switch r.Method {
	case http.MethodGet:
		if !ss.requireAPIAuth(w, r) {
			return
		}
		if ss.drift == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "backtest drift service unavailable")
			return
		}
		filter, ok := ss.uiPartitionParam(w, r)
		if !ok {
			return
		}
		partFilter := ""
		if !filter.All {
			partFilter = filter.Partition.String()
		}
		writeJSON(w, map[string]any{
			"runs":   ss.drift.list(partFilter),
			"status": ss.drift.statusSnapshot(),
		})
	case http.MethodPost:
		if !ss.requireMutatingAPIAuth(w, r) || !requireJSONContentType(w, r) || !requireSameOrigin(w, r) {
			return
		}
		if ss.drift == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "backtest drift service unavailable")
			return
		}
		var req driftStartRequest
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
		spec, status, msg := ss.buildDriftRunSpec(req)
		if status != http.StatusOK {
			writeJSONError(w, status, msg)
			return
		}
		rec, err := ss.drift.enqueue(spec)
		if pythonToolUnavailable(err) {
			writeJSONError(w, http.StatusServiceUnavailable, err.Error()+"; no backtest drift run was started")
			return
		}
		if errors.Is(err, errDriftQueueFull) {
			writeJSONError(w, http.StatusTooManyRequests, err.Error())
			return
		}
		if errors.Is(err, errDriftTooManyStrategies) {
			writeJSONError(w, http.StatusBadRequest, err.Error())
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

func (ss *StatusServer) buildDriftRunSpec(req driftStartRequest) (driftRunSpec, int, string) {
	rawPart := strings.TrimSpace(req.Partition)
	if rawPart == "" {
		return driftRunSpec{}, http.StatusBadRequest, "partition is required (live, paper, or paper:<source id>)"
	}
	part, err := parseRiskPartition(rawPart)
	if err != nil {
		return driftRunSpec{}, http.StatusBadRequest, err.Error()
	}
	if part == unassignedPartition {
		return driftRunSpec{}, http.StatusBadRequest, "partition must be live, paper or paper:<source id>"
	}

	mode := strings.TrimSpace(req.Mode)
	if mode == "" {
		mode = "strict"
	}
	if mode != "strict" && mode != "approximate" {
		return driftRunSpec{}, http.StatusBadRequest, fmt.Sprintf("mode must be strict or approximate, got %q", mode)
	}

	marketSource := strings.TrimSpace(req.MarketSource)
	if marketSource == "" {
		marketSource = "auto"
	}
	if marketSource != "auto" && marketSource != "frozen" && marketSource != "venue" {
		return driftRunSpec{}, http.StatusBadRequest, fmt.Sprintf("market_source must be auto, frozen, or venue, got %q", marketSource)
	}

	interval := driftIntervalSpec{Kind: "auto"}
	if req.Interval != nil {
		kind := strings.TrimSpace(req.Interval.Kind)
		if kind == "" {
			kind = "auto"
		}
		switch kind {
		case "auto":
			if strings.TrimSpace(req.Interval.Start) != "" || strings.TrimSpace(req.Interval.End) != "" {
				return driftRunSpec{}, http.StatusBadRequest, "auto interval must not specify start or end"
			}
			interval = driftIntervalSpec{Kind: "auto"}
		case "explicit":
			sStr := strings.TrimSpace(req.Interval.Start)
			eStr := strings.TrimSpace(req.Interval.End)
			if sStr == "" || eStr == "" {
				return driftRunSpec{}, http.StatusBadRequest, "explicit interval requires both start and end RFC3339 timestamps"
			}
			st, serr := time.Parse(time.RFC3339Nano, sStr)
			et, eerr := time.Parse(time.RFC3339Nano, eStr)
			if serr != nil || eerr != nil {
				return driftRunSpec{}, http.StatusBadRequest, "explicit interval start and end must be RFC3339 timestamps"
			}
			if !st.Before(et) {
				return driftRunSpec{}, http.StatusBadRequest, "explicit interval start must precede end"
			}
			interval = driftIntervalSpec{
				Kind:  "explicit",
				Start: st.UTC().Format(time.RFC3339),
				End:   et.UTC().Format(time.RFC3339),
			}
		default:
			return driftRunSpec{}, http.StatusBadRequest, fmt.Sprintf("interval.kind must be auto or explicit, got %q", kind)
		}
	}

	ss.strategiesMu.RLock()
	cfgs := append([]StrategyConfig(nil), ss.strategies...)
	ss.strategiesMu.RUnlock()

	if !partitionInList(part, activePartitions(cfgs)) {
		return driftRunSpec{}, http.StatusNotFound, "this process owns no partition " + part.String()
	}

	byID := make(map[string]StrategyConfig, len(cfgs))
	for _, sc := range cfgs {
		byID[sc.ID] = sc
	}

	var selected []StrategyConfig
	if len(req.StrategyIDs) == 0 {
		selected = strategiesInPartition(cfgs, part)
		sort.Slice(selected, func(i, j int) bool { return selected[i].ID < selected[j].ID })
		if len(selected) == 0 {
			return driftRunSpec{}, http.StatusBadRequest, "no strategies configured in partition " + part.String()
		}
		if len(selected) > driftMaxStrategiesPerRun {
			return driftRunSpec{}, http.StatusBadRequest, fmt.Sprintf("partition %s has %d strategies, exceeding max %d per run; select a subset explicitly", part.String(), len(selected), driftMaxStrategiesPerRun)
		}
	} else {
		if len(req.StrategyIDs) > driftMaxStrategiesPerRun {
			return driftRunSpec{}, http.StatusBadRequest, errDriftTooManyStrategies.Error()
		}
		seen := make(map[string]bool, len(req.StrategyIDs))
		for _, rawID := range req.StrategyIDs {
			id := strings.TrimSpace(rawID)
			if id == "" {
				return driftRunSpec{}, http.StatusBadRequest, "strategy_ids cannot contain empty entries"
			}
			if seen[id] {
				return driftRunSpec{}, http.StatusBadRequest, fmt.Sprintf("duplicate strategy_id %q", id)
			}
			seen[id] = true
			sc, ok := byID[id]
			if !ok {
				return driftRunSpec{}, http.StatusNotFound, fmt.Sprintf("strategy %q not found", id)
			}
			if partitionFor(sc) != part {
				return driftRunSpec{}, http.StatusBadRequest, fmt.Sprintf("strategy %q belongs to partition %s, not %s", id, partitionFor(sc).String(), part.String())
			}
			selected = append(selected, sc)
		}
	}

	ids := make([]string, len(selected))
	targets := make([]driftStrategyTarget, len(selected))
	for i, sc := range selected {
		ids[i] = sc.ID
		targets[i] = classifyDriftStrategyTarget(i, sc, part.String())
	}

	settings := ss.drift.currentSettings()
	now := time.Now().UTC()
	if ss.now != nil {
		now = ss.now().UTC()
	}
	return driftRunSpec{
		SchemaVersion:       driftRunSchemaVersion,
		Partition:           part.String(),
		Scope:               part.Scope,
		PaperSource:         part.Source,
		StrategyIDs:         ids,
		Targets:             targets,
		Mode:                mode,
		MarketSource:        marketSource,
		Interval:            interval,
		Cutoff:              now,
		WarmupBars:          settings.WarmupBars,
		MaxWindowBars:       driftMaxWindowBars,
		MaxIntervalAttempts: driftMaxIntervalAttempts,
		Tolerances:          settings.Tolerances,
		FrozenInputsDir:     settings.FrozenInputsDir,
	}, http.StatusOK, ""
}

func (ss *StatusServer) handleAPIDriftRun(w http.ResponseWriter, r *http.Request) {
	if ss.rejectIfDraining(w) {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	rest := strings.TrimPrefix(r.URL.Path, "/api/drift/runs/")
	if rest == "" {
		http.NotFound(w, r)
		return
	}
	parts := strings.Split(rest, "/")
	runID := parts[0]
	if !validDriftRunID(runID) {
		writeJSONError(w, http.StatusNotFound, "backtest drift run not found")
		return
	}

	switch len(parts) {
	case 1:
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if !ss.requireAPIAuth(w, r) {
			return
		}
		if ss.drift == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "backtest drift service unavailable")
			return
		}
		detail, err := ss.drift.detail(runID)
		if errors.Is(err, errDriftRunNotFound) {
			writeJSONError(w, http.StatusNotFound, "backtest drift run not found")
			return
		}
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, detail)
	case 2:
		if parts[1] != "cancel" {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if !ss.requireMutatingAPIAuth(w, r) || !requireSameOrigin(w, r) {
			return
		}
		if ss.drift == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "backtest drift service unavailable")
			return
		}
		rec, err := ss.drift.cancel(runID)
		if errors.Is(err, errDriftRunNotFound) {
			writeJSONError(w, http.StatusNotFound, "backtest drift run not found")
			return
		}
		if errors.Is(err, errDriftNotCancellable) {
			writeJSONError(w, http.StatusConflict, err.Error())
			return
		}
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, rec)
	case 3:
		if parts[1] != "reports" {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if !ss.requireAPIAuth(w, r) {
			return
		}
		if ss.drift == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "backtest drift service unavailable")
			return
		}
		idx, err := strconv.Atoi(parts[2])
		if err != nil || idx < 0 || idx >= driftMaxStrategiesPerRun {
			writeJSONError(w, http.StatusNotFound, "backtest drift report not found")
			return
		}
		data, shaHex, err := ss.drift.readReport(runID, idx)
		if errors.Is(err, errDriftRunNotFound) || errors.Is(err, errDriftReportNotFound) {
			writeJSONError(w, http.StatusNotFound, "backtest drift report not found")
			return
		}
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Report-SHA256", shaHex)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	default:
		http.NotFound(w, r)
	}
}

func (ss *StatusServer) handleAPIStrategyDrift(w http.ResponseWriter, r *http.Request, id string) {
	w.Header().Set("Cache-Control", "no-store")
	if ss.drift == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "backtest drift service unavailable")
		return
	}
	filter, ok := ss.uiPartitionParam(w, r)
	if !ok {
		return
	}
	sc, ok := ss.strategyConfig(id)
	if !ok {
		writeJSONError(w, http.StatusNotFound, "strategy not found")
		return
	}
	scPart := partitionFor(sc)
	if !filter.All && scPart != filter.Partition {
		writeJSONError(w, http.StatusNotFound, "strategy not found in partition")
		return
	}
	part := scPart.String()
	latest, err := ss.drift.latestForStrategy(sc.ID, part)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, map[string]any{
		"strategy_id": sc.ID,
		"partition":   part,
		"latest":      latest,
	})
}
