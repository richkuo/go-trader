package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const (
	tuningDimensionOpen = "open"
	tuningDimensionExit = "exit"
	tuningDimensionGate = "gate"

	tuningValidatorEnv = "GO_TRADER_SCHEDULER_BIN"

	tuningSupportSchema = "tuning_research_support/v1"
	tuningLaunchSchema  = "tuning_launch/v1"
)

var tuningDimensions = []string{tuningDimensionOpen, tuningDimensionExit, tuningDimensionGate}

var tuningOverrideKeys = map[string]bool{
	"params": true, "freeze": true, "dimension": true, "exit_grid": true, "gate_grid": true,
}

func validTuningDimension(d string) bool {
	for _, known := range tuningDimensions {
		if d == known {
			return true
		}
	}
	return false
}

func jsonIsNull(raw json.RawMessage) bool {
	return strings.TrimSpace(string(raw)) == "null"
}

func compactTuningJSON(raw json.RawMessage) (json.RawMessage, error) {
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		return nil, err
	}
	return json.RawMessage(append([]byte(nil), buf.Bytes()...)), nil
}

func decodeTuningStrategyOverride(id string, raw json.RawMessage) (tuningStrategyOverrides, error) {
	var out tuningStrategyOverrides
	if len(raw) == 0 || jsonIsNull(raw) {
		return out, fmt.Errorf("%s: overrides entry must be an object", id)
	}
	var entry map[string]json.RawMessage
	if err := json.Unmarshal(raw, &entry); err != nil || entry == nil {
		return out, fmt.Errorf("%s: overrides entry must be an object", id)
	}
	if _, ok := entry["gate"]; ok {
		return out, fmt.Errorf("%s: the standalone 'gate' override key is not accepted; gate research takes dimension gate and an optional gate_grid", id)
	}
	var unknown []string
	for k := range entry {
		if !tuningOverrideKeys[k] {
			unknown = append(unknown, k)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return out, fmt.Errorf("%s: overrides entry has unknown keys %v; known: [params freeze dimension exit_grid gate_grid]", id, unknown)
	}
	dimension := tuningDimensionOpen
	if rawDim, ok := entry["dimension"]; ok && !jsonIsNull(rawDim) {
		var d string
		if err := json.Unmarshal(rawDim, &d); err != nil {
			return out, fmt.Errorf("%s: overrides dimension must be a string", id)
		}
		if !validTuningDimension(d) {
			return out, fmt.Errorf("%s: unknown dimension %q; known: %v", id, d, tuningDimensions)
		}
		dimension = d
		out.Dimension = d
	}
	_, hasParams := entry["params"]
	_, hasFreeze := entry["freeze"]
	exitRaw, hasExit := entry["exit_grid"]
	gateRaw, hasGate := entry["gate_grid"]
	if dimension != tuningDimensionOpen {
		var mixed []string
		if hasParams {
			mixed = append(mixed, "params")
		}
		if hasFreeze {
			mixed = append(mixed, "freeze")
		}
		if len(mixed) > 0 {
			return out, fmt.Errorf("%s: %s research cannot take entry search fields %v", id, dimension, mixed)
		}
	}
	if dimension == tuningDimensionExit {
		if hasExit {
			var list []json.RawMessage
			if err := json.Unmarshal(exitRaw, &list); err != nil || len(list) == 0 || jsonIsNull(exitRaw) {
				return out, fmt.Errorf("%s: exit_grid must be a non-empty list", id)
			}
			compact, err := compactTuningJSON(exitRaw)
			if err != nil {
				return out, fmt.Errorf("%s: exit_grid: %w", id, err)
			}
			out.ExitGrid = compact
		}
	} else if hasExit {
		return out, fmt.Errorf("%s: exit_grid needs dimension exit", id)
	}
	if dimension == tuningDimensionGate {
		if hasGate {
			if !validTuningGateGrid(gateRaw) {
				return out, fmt.Errorf("%s: gate_grid must be a non-empty list of non-empty label lists", id)
			}
			compact, err := compactTuningJSON(gateRaw)
			if err != nil {
				return out, fmt.Errorf("%s: gate_grid: %w", id, err)
			}
			out.GateGrid = compact
		}
	} else if hasGate {
		return out, fmt.Errorf("%s: gate_grid needs dimension gate", id)
	}
	if dimension != tuningDimensionOpen {
		return out, nil
	}
	params, freeze, err := decodeTuningOpenOverride(id, entry)
	if err != nil {
		return out, err
	}
	out.Params = params
	out.Freeze = freeze
	return out, nil
}

func validTuningGateGrid(raw json.RawMessage) bool {
	if jsonIsNull(raw) {
		return false
	}
	var grid []json.RawMessage
	if err := json.Unmarshal(raw, &grid); err != nil || len(grid) == 0 {
		return false
	}
	for _, rawEntry := range grid {
		if jsonIsNull(rawEntry) {
			return false
		}
		var labels []json.RawMessage
		if err := json.Unmarshal(rawEntry, &labels); err != nil || len(labels) == 0 {
			return false
		}
		for _, rawLabel := range labels {
			var label string
			if err := json.Unmarshal(rawLabel, &label); err != nil || strings.TrimSpace(label) == "" {
				return false
			}
		}
	}
	return true
}

func decodeTuningOpenOverride(id string, entry map[string]json.RawMessage) (map[string][]json.RawMessage, []string, error) {
	var freezeIn []string
	if raw, ok := entry["freeze"]; ok && !jsonIsNull(raw) {
		if err := json.Unmarshal(raw, &freezeIn); err != nil {
			return nil, nil, fmt.Errorf("%s: freeze must be a list of parameter names", id)
		}
	}
	var paramsIn map[string]json.RawMessage
	if raw, ok := entry["params"]; ok && !jsonIsNull(raw) {
		if err := json.Unmarshal(raw, &paramsIn); err != nil {
			return nil, nil, fmt.Errorf("%s: params must be an object of value lists", id)
		}
	}
	frozen := make(map[string]struct{}, len(freezeIn))
	freezeCopy := make([]string, 0, len(freezeIn))
	for _, rawName := range freezeIn {
		name := strings.TrimSpace(rawName)
		if name == "" {
			return nil, nil, fmt.Errorf("%s: freeze contains a blank parameter name", id)
		}
		if _, duplicate := frozen[name]; duplicate {
			return nil, nil, fmt.Errorf("%s: duplicate frozen parameter %q", id, name)
		}
		frozen[name] = struct{}{}
		freezeCopy = append(freezeCopy, name)
	}
	names := make([]string, 0, len(paramsIn))
	for name := range paramsIn {
		names = append(names, name)
	}
	sort.Strings(names)
	paramsCopy := make(map[string][]json.RawMessage, len(paramsIn))
	for _, rawName := range names {
		var values []json.RawMessage
		if err := json.Unmarshal(paramsIn[rawName], &values); err != nil {
			return nil, nil, fmt.Errorf("%s: override parameter %q must be a list of values", id, rawName)
		}
		name := strings.TrimSpace(rawName)
		if name == "" || len(values) == 0 {
			return nil, nil, fmt.Errorf("%s: override parameters need a name and non-empty value list", id)
		}
		if _, duplicate := paramsCopy[name]; duplicate {
			return nil, nil, fmt.Errorf("%s: duplicate override parameter %q", id, name)
		}
		if _, both := frozen[name]; both {
			return nil, nil, fmt.Errorf("%s: parameter %q cannot be both overridden and frozen", id, name)
		}
		copied := make([]json.RawMessage, 0, len(values))
		for _, value := range values {
			if len(value) == 0 || !json.Valid(value) {
				return nil, nil, fmt.Errorf("%s: override parameter %q contains invalid JSON", id, name)
			}
			copied = append(copied, append(json.RawMessage(nil), value...))
		}
		paramsCopy[name] = copied
	}
	return paramsCopy, freezeCopy, nil
}

func cloneTuningStrategyOverrides(in tuningStrategyOverrides) tuningStrategyOverrides {
	out := tuningStrategyOverrides{Dimension: in.Dimension}
	if in.Params != nil {
		out.Params = make(map[string][]json.RawMessage, len(in.Params))
		for k, values := range in.Params {
			copied := make([]json.RawMessage, len(values))
			for i, v := range values {
				copied[i] = append(json.RawMessage(nil), v...)
			}
			out.Params[k] = copied
		}
	}
	if in.Freeze != nil {
		out.Freeze = append([]string(nil), in.Freeze...)
	}
	if in.ExitGrid != nil {
		out.ExitGrid = append(json.RawMessage(nil), in.ExitGrid...)
	}
	if in.GateGrid != nil {
		out.GateGrid = append(json.RawMessage(nil), in.GateGrid...)
	}
	return out
}

func cloneTuningOverridesMap(in map[string]tuningStrategyOverrides) map[string]tuningStrategyOverrides {
	if in == nil {
		return nil
	}
	out := make(map[string]tuningStrategyOverrides, len(in))
	for k, v := range in {
		out[k] = cloneTuningStrategyOverrides(v)
	}
	return out
}

func (spec tuningRunSpec) dimensionFor(strategyID string) string {
	if ov, ok := spec.Overrides[strategyID]; ok {
		return ov.dimension()
	}
	return tuningDimensionOpen
}

var tuningSchedulerExecutable = func() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(exe)
	if err != nil {
		return "", err
	}
	return resolved, nil
}

func tuningWorkerEnv(job tuningRunJob) (map[string]string, error) {
	env := map[string]string{tuningCacheEnv: job.CacheDBPath}
	needsValidator := false
	for _, id := range job.Spec.StrategyIDs {
		if job.Spec.dimensionFor(id) != tuningDimensionOpen {
			needsValidator = true
		}
	}
	exe, err := tuningSchedulerExecutable()
	if !needsValidator {
		if err == nil {
			env[tuningValidatorEnv] = exe
		}
		return env, nil
	}
	if err != nil {
		return nil, fmt.Errorf("resolve the installed scheduler executable for the tuning validator: %w", err)
	}
	info, err := os.Stat(exe)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return nil, fmt.Errorf("the installed scheduler executable %s is not a runnable file, so exit and gate research cannot run its validator", exe)
	}
	env[tuningValidatorEnv] = exe
	return env, nil
}

type tuningDimensionSupport struct {
	Dimension string `json:"dimension"`
	Supported bool   `json:"supported"`
	Status    string `json:"status"`
	Reason    string `json:"reason,omitempty"`
}

type tuningSupportResponse struct {
	Schema       string                   `json:"schema"`
	StrategyID   string                   `json:"strategy_id"`
	Advisory     bool                     `json:"advisory"`
	Dimensions   []tuningDimensionSupport `json:"dimensions"`
	LaunchSchema string                   `json:"launch_schema"`
	Error        string                   `json:"error,omitempty"`
}

func tuningSupportFromResearch(strategyID string, research tradeFeedbackResearchSupport) tuningSupportResponse {
	out := tuningSupportResponse{Schema: tuningSupportSchema, StrategyID: strategyID, Advisory: true, LaunchSchema: tuningLaunchSchema}
	for _, d := range tuningDimensions {
		row, ok := research.Dimensions[d]
		if !ok {
			if d == tuningDimensionOpen && len(research.Dimensions) == 0 {
				row = research
			} else {
				row = tradeFeedbackResearchSupport{Status: "unknown", Reason: "the tuning harness reported no support row for this dimension"}
			}
		}
		out.Dimensions = append(out.Dimensions, tuningDimensionSupport{Dimension: d, Supported: row.Supported, Status: row.Status, Reason: row.Reason})
	}
	return out
}

func (ss *StatusServer) handleAPITuningSupport(w http.ResponseWriter, r *http.Request) {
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
	id := strings.TrimSpace(r.URL.Query().Get("strategy_id"))
	if id == "" {
		writeJSONError(w, http.StatusBadRequest, "strategy_id is required")
		return
	}
	sc, ok := ss.strategyConfig(id)
	if !ok {
		writeJSONError(w, http.StatusNotFound, "strategy not found")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), tradeFeedbackMetaTimeout)
	defer cancel()
	meta, err := ss.feedbackMeta(ctx, sc)
	if err != nil {
		resp := tuningSupportFromResearch(id, tradeFeedbackResearchSupport{})
		for i := range resp.Dimensions {
			resp.Dimensions[i].Status = "unknown"
			resp.Dimensions[i].Reason = "the tuning harness support check failed"
		}
		resp.Error = err.Error()
		if errors.Is(err, context.DeadlineExceeded) {
			resp.Error = "the tuning harness support check timed out"
		}
		writeJSON(w, resp)
		return
	}
	writeJSON(w, tuningSupportFromResearch(id, meta.Research))
}
