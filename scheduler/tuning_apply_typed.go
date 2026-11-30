package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"time"
)

const (
	tuningResultsSchemaV4    = 4
	tuningExitBaselineSchema = "tune_live_exit_baseline/v1"
	tuningGateBaselineSchema = "tune_live_gate_baseline/v1"

	tuningReasonEvidenceIncomplete = "evidence_incomplete"
	tuningReasonUnsupportedPatch   = "unsupported_patch"
	tuningReasonNotPaused          = "not_paused"
	tuningReasonNotFlat            = "not_flat"
	tuningReasonAwaitingReload     = "awaiting_reload"
	tuningReasonActivationRefused  = "activation_refused"
	tuningReasonActivationHeld     = "activation_held"
	tuningReasonNoChange           = "no_change"
	tuningReasonUnavailable        = "activation_unavailable"
)

var tuningBaselineStrategyFields = []string{
	"id", "type", "platform", "symbol", "timeframe", "args", "open_strategy", "close_strategy",
	"close_strategies", "direction", "allow_shorts", "invert_signal", "allowed_regimes",
	"regime_gate_on_failure", "regime_gate_window", "regime_atr_window", "regime_directional_window",
	"regime_directional_policy", "regime_window_divergence", "regime_profile_allocation",
	"regime_side", "allow_uncertified_regime_side", "hurst_gate", "htf_filter",
	"closed_bar_decisions", "resting_tp_trade_through", "atr_method", "leverage", "sizing_leverage",
	"margin_per_trade_usd", "margin_mode", "risk_per_trade_pct", "capital", "capital_pct",
	"initial_capital", "max_drawdown_pct", "stop_loss_atr_mult", "trailing_stop_atr_mult",
	"stop_loss_pct", "stop_loss_margin_pct", "trailing_stop_pct", "stop_loss_atr_mult_regime",
	"trailing_stop_atr_mult_regime", "atr_regime_stop_loss", "atr_regime_trailing_stop",
	"trailing_stop_min_move_pct", "allow_scale_in", "scale_in", "hedge",
}

var tuningBaselinePeerFields = []string{
	"id", "type", "platform", "args", "open_strategy", "close_strategy", "close_strategies",
	"capital", "capital_pct", "initial_capital", "margin_per_trade_usd", "risk_per_trade_pct",
	"stop_loss_atr_mult", "trailing_stop_atr_mult", "stop_loss_pct", "stop_loss_margin_pct",
	"trailing_stop_pct", "stop_loss_atr_mult_regime", "trailing_stop_atr_mult_regime",
}

var tuningBaselineRootFields = []string{"regime", "atr_method", "default_stop_loss_atr_mult", "user_close_defaults", "config_version"}

var tuningBaselineUserDefaultFields = []string{"close", "regime_atr", "close_profiles"}

var tuningExitFamilies = map[string]bool{
	"tiered_tp_atr": true, "tiered_tp_atr_live": true, "tiered_tp_atr_regime": true, "trailing_tp_ratchet": true,
}

var tuningExitOwnerKeys = []string{"stop_loss_atr_mult", "trailing_stop_atr_mult"}

var tuningExitPatchKeys = map[string]bool{"strategy_id": true, "exit": true, "field_changes": true, "provenance": true, "made_explicit": true}

var tuningGatePatchKeys = map[string]bool{"strategy_id": true, "gate": true, "field_changes": true, "effective_change": true}

func tuningBaselineSchemaFor(dimension string) string {
	if dimension == tuningDimensionGate {
		return tuningGateBaselineSchema
	}
	return tuningExitBaselineSchema
}

type tuningTypedTarget struct {
	Key            tuningOperationKey
	Dimension      string
	Patch          tuningTypedPatch
	PatchHash      string
	Evidence       map[string]any
	EvidenceDigest string
	Display        map[string]any
}

type tuningApplyRefusal struct {
	Reason string
	Err    error
}

func (r *tuningApplyRefusal) Error() string { return r.Err.Error() }

func refuseTyped(reason string, format string, args ...any) *tuningApplyRefusal {
	return &tuningApplyRefusal{Reason: reason, Err: fmt.Errorf(format, args...)}
}

func tuningFieldWrapper(container map[string]any, key string) map[string]any {
	if container != nil {
		if v, ok := container[key]; ok {
			return map[string]any{"present": true, "value": v}
		}
	}
	return map[string]any{"present": false, "value": nil}
}

func tuningEvidenceProjectionOf(raw []byte, strategyID string) (map[string]any, error) {
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil || root == nil {
		return nil, errors.New("config is not a JSON object")
	}
	var strategies []map[string]any
	if list, ok := root["strategies"].([]any); ok {
		for _, item := range list {
			if m, ok := item.(map[string]any); ok {
				strategies = append(strategies, m)
			}
		}
	}
	var sc map[string]any
	for _, s := range strategies {
		if id, _ := s["id"].(string); id == strategyID {
			sc = s
			break
		}
	}
	if sc == nil {
		return nil, fmt.Errorf("%w: %s", errTuningStrategyMissing, strategyID)
	}
	strategy := map[string]any{}
	for _, k := range tuningBaselineStrategyFields {
		strategy[k] = tuningFieldWrapper(sc, k)
	}
	rootFields := map[string]any{}
	for _, k := range tuningBaselineRootFields {
		rootFields[k] = tuningFieldWrapper(root, k)
	}
	_, udPresent := root["user_defaults"]
	ud, _ := root["user_defaults"].(map[string]any)
	udFields := map[string]any{}
	for _, k := range tuningBaselineUserDefaultFields {
		udFields[k] = tuningFieldWrapper(ud, k)
	}
	platformRisk := map[string]any{}
	if platforms, ok := root["platforms"].(map[string]any); ok {
		for name, block := range platforms {
			var risk map[string]any
			if b, ok := block.(map[string]any); ok {
				risk, _ = b["risk"].(map[string]any)
			}
			platformRisk[name] = tuningFieldWrapper(risk, "max_drawdown_pct")
		}
	}
	peers := []any{}
	for _, p := range strategies {
		if id, _ := p["id"].(string); id == strategyID {
			continue
		}
		peer := map[string]any{}
		for _, k := range tuningBaselinePeerFields {
			peer[k] = tuningFieldWrapper(p, k)
		}
		peers = append(peers, peer)
	}
	return map[string]any{
		"strategy_id":   strategyID,
		"strategy":      strategy,
		"root":          rootFields,
		"user_defaults": map[string]any{"present": udPresent, "fields": udFields},
		"platform_risk": platformRisk,
		"peers":         peers,
	}, nil
}

func checkTuningWrapperSet(raw any, fields []string, what string) (map[string]any, error) {
	m, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s is not an object", what)
	}
	if len(m) != len(fields) {
		return nil, fmt.Errorf("%s has %d fields, want %d", what, len(m), len(fields))
	}
	out := make(map[string]any, len(fields))
	for _, f := range fields {
		w, err := checkTuningWrapper(m[f], what+"."+f)
		if err != nil {
			return nil, err
		}
		out[f] = w
	}
	return out, nil
}

func checkTuningWrapper(raw any, what string) (map[string]any, error) {
	w, ok := raw.(map[string]any)
	if !ok || len(w) != 2 {
		return nil, fmt.Errorf("%s is not a {present, value} field wrapper", what)
	}
	present, ok := w["present"].(bool)
	if !ok {
		return nil, fmt.Errorf("%s.present is not a boolean", what)
	}
	value, ok := w["value"]
	if !ok {
		return nil, fmt.Errorf("%s has no value", what)
	}
	if !present && value != nil {
		return nil, fmt.Errorf("%s is absent but carries a value", what)
	}
	return map[string]any{"present": present, "value": value}, nil
}

func tuningEvidenceFromArtifact(raw any, dimension, strategyID string) (map[string]any, error) {
	eb, ok := raw.(map[string]any)
	if !ok {
		return nil, errors.New("evidence_baseline missing")
	}
	if schema, _ := eb["schema"].(string); schema != tuningBaselineSchemaFor(dimension) {
		return nil, fmt.Errorf("evidence_baseline schema %q is not %s", schema, tuningBaselineSchemaFor(dimension))
	}
	if sid, _ := eb["strategy_id"].(string); sid != strategyID {
		return nil, fmt.Errorf("evidence_baseline names strategy %q, not %q", sid, strategyID)
	}
	strategy, err := checkTuningWrapperSet(eb["strategy"], tuningBaselineStrategyFields, "evidence_baseline.strategy")
	if err != nil {
		return nil, err
	}
	rootFields, err := checkTuningWrapperSet(eb["root"], tuningBaselineRootFields, "evidence_baseline.root")
	if err != nil {
		return nil, err
	}
	udRaw, ok := eb["user_defaults"].(map[string]any)
	if !ok || len(udRaw) != 2 {
		return nil, errors.New("evidence_baseline.user_defaults is not {present, fields}")
	}
	udPresent, ok := udRaw["present"].(bool)
	if !ok {
		return nil, errors.New("evidence_baseline.user_defaults.present is not a boolean")
	}
	udFields, err := checkTuningWrapperSet(udRaw["fields"], tuningBaselineUserDefaultFields, "evidence_baseline.user_defaults.fields")
	if err != nil {
		return nil, err
	}
	prRaw, ok := eb["platform_risk"].(map[string]any)
	if !ok {
		return nil, errors.New("evidence_baseline.platform_risk is not an object")
	}
	platformRisk := map[string]any{}
	for name, w := range prRaw {
		checked, err := checkTuningWrapper(w, "evidence_baseline.platform_risk."+name)
		if err != nil {
			return nil, err
		}
		platformRisk[name] = checked
	}
	peersRaw, ok := eb["peers"].([]any)
	if !ok {
		return nil, errors.New("evidence_baseline.peers is not a list")
	}
	peers := make([]any, 0, len(peersRaw))
	for i, p := range peersRaw {
		checked, err := checkTuningWrapperSet(p, tuningBaselinePeerFields, fmt.Sprintf("evidence_baseline.peers[%d]", i))
		if err != nil {
			return nil, err
		}
		peers = append(peers, checked)
	}
	if _, ok := eb["run_capital"]; !ok {
		return nil, errors.New("evidence_baseline.run_capital provenance missing")
	}
	return map[string]any{
		"strategy_id":   strategyID,
		"strategy":      strategy,
		"root":          rootFields,
		"user_defaults": map[string]any{"present": udPresent, "fields": udFields},
		"platform_risk": platformRisk,
		"peers":         peers,
	}, nil
}

func tuningEvidenceDigest(projection map[string]any) (string, error) {
	canon, err := json.Marshal(projection)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canon)
	return hex.EncodeToString(sum[:]), nil
}

func tuningEvidenceEqual(a, b map[string]any) bool {
	ra, err := json.Marshal(a)
	if err != nil {
		return false
	}
	rb, err := json.Marshal(b)
	if err != nil {
		return false
	}
	var va, vb any
	if json.Unmarshal(ra, &va) != nil || json.Unmarshal(rb, &vb) != nil {
		return false
	}
	return reflect.DeepEqual(va, vb)
}

func tuningEvidenceAfterPatch(evidence map[string]any, after map[string]tuningFieldState) (map[string]any, error) {
	raw, err := json.Marshal(evidence)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	strategy, _ := out["strategy"].(map[string]any)
	for field, st := range after {
		if _, tracked := strategy[field]; !tracked {
			continue
		}
		if !st.Present {
			strategy[field] = map[string]any{"present": false, "value": nil}
			continue
		}
		var v any
		if err := json.Unmarshal(st.Value, &v); err != nil {
			return nil, err
		}
		strategy[field] = map[string]any{"present": true, "value": v}
	}
	return out, nil
}

func strictJSONObject(raw any, what string) (map[string]any, error) {
	m, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s is not an object", what)
	}
	return m, nil
}

func finitePositiveNumber(v any) (float64, bool) {
	f, ok := v.(float64)
	if !ok || math.IsNaN(f) || math.IsInf(f, 0) || f <= 0 {
		return 0, false
	}
	return f, true
}

func rawOf(v any) (json.RawMessage, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(b), nil
}

func typedExitPatch(payload map[string]any) (tuningTypedPatch, error) {
	var stopKey string
	for k := range payload {
		switch k {
		case "close_strategy":
		case "stop_loss_atr_mult", "trailing_stop_atr_mult":
			if stopKey != "" {
				return tuningTypedPatch{}, errors.New("the exit payload sets more than one scalar ATR stop")
			}
			stopKey = k
		default:
			return tuningTypedPatch{}, fmt.Errorf("the exit payload writes unknown field %q", k)
		}
	}
	if stopKey == "" {
		return tuningTypedPatch{}, errors.New("the exit payload sets no scalar ATR stop")
	}
	value, ok := finitePositiveNumber(payload[stopKey])
	if !ok {
		return tuningTypedPatch{}, fmt.Errorf("%s must be a finite positive number", stopKey)
	}
	close, ok := payload["close_strategy"].(map[string]any)
	if !ok {
		return tuningTypedPatch{}, errors.New("the exit payload has no close_strategy object")
	}
	for k := range close {
		if k != "name" && k != "params" {
			return tuningTypedPatch{}, fmt.Errorf("close_strategy has unknown field %q", k)
		}
	}
	name, _ := close["name"].(string)
	if !tuningExitFamilies[strings.ToLower(strings.TrimSpace(name))] || name != strings.TrimSpace(name) {
		return tuningTypedPatch{}, fmt.Errorf("unsupported exit family %q", name)
	}
	params, ok := close["params"].(map[string]any)
	if !ok {
		return tuningTypedPatch{}, errors.New("close_strategy.params is not an object")
	}
	if _, ok := params["use_defaults"]; ok {
		return tuningTypedPatch{}, errors.New("close_strategy.params keeps use_defaults; the worker writes a materialized ladder")
	}
	if _, ok := params["trend_regime"]; ok {
		return tuningTypedPatch{}, errors.New("unified regime close ladders are out of scope")
	}
	tiers, ok := params["tp_tiers"].([]any)
	if !ok || len(tiers) == 0 {
		return tuningTypedPatch{}, errors.New("close_strategy.params.tp_tiers is not a materialized non-empty ladder")
	}
	closeRaw, err := rawOf(close)
	if err != nil {
		return tuningTypedPatch{}, err
	}
	stopRaw, err := rawOf(value)
	if err != nil {
		return tuningTypedPatch{}, err
	}
	remove := []string{"close_strategies"}
	for _, k := range tuningExitOwnerKeys {
		if k != stopKey {
			remove = append(remove, k)
		}
	}
	return tuningTypedPatch{Dimension: tuningDimensionExit,
		Set:    map[string]json.RawMessage{"close_strategy": closeRaw, stopKey: stopRaw},
		Remove: remove}, nil
}

func typedGatePatch(payload map[string]any) (tuningTypedPatch, error) {
	for k := range payload {
		if k != "allowed_regimes" {
			return tuningTypedPatch{}, fmt.Errorf("the gate payload writes unknown field %q", k)
		}
	}
	list, ok := payload["allowed_regimes"].([]any)
	if !ok || len(list) == 0 {
		return tuningTypedPatch{}, errors.New("allowed_regimes must be a non-empty list")
	}
	seen := map[string]bool{}
	labels := make([]string, 0, len(list))
	for _, v := range list {
		s, ok := v.(string)
		if !ok || strings.TrimSpace(s) == "" || s != strings.TrimSpace(s) {
			return tuningTypedPatch{}, errors.New("allowed_regimes labels must be non-empty strings")
		}
		if seen[s] {
			return tuningTypedPatch{}, fmt.Errorf("allowed_regimes repeats %q", s)
		}
		seen[s] = true
		labels = append(labels, s)
	}
	raw, err := rawOf(labels)
	if err != nil {
		return tuningTypedPatch{}, err
	}
	return tuningTypedPatch{Dimension: tuningDimensionGate, Set: map[string]json.RawMessage{"allowed_regimes": raw}}, nil
}

func tuningResultsDimensions(results map[string]any) map[string]bool {
	out := map[string]bool{}
	list, _ := results["dimensions"].([]any)
	for _, v := range list {
		if s, ok := v.(string); ok {
			out[s] = true
		}
	}
	return out
}

func tuningStrategyEntryDimension(entry map[string]any) string {
	d, _ := entry["dimension"].(string)
	if d == "" {
		return tuningDimensionOpen
	}
	return d
}

func resolveTypedApplyTarget(results map[string]any, spec tuningRunSpec, runStatus tuningRunStatus, key tuningOperationKey) (*tuningTypedTarget, *tuningApplyRefusal) {
	if runStatus != tuningRunCompleted {
		return nil, refuseTyped(tuningReasonNotCompleted, "run status is %s", runStatus)
	}
	schema, err := tuningResultsSchemaVersion(results)
	if err != nil || schema != tuningResultsSchemaV4 {
		return nil, refuseTyped(tuningReasonLegacy, "exit and gate apply needs artifact schema_version 4 (got %d)", schema)
	}
	entry, err := findTuningStrategyEntry(results, key.StrategyID)
	if err != nil {
		return nil, refuseTyped(tuningReasonBadRequest, "%v", err)
	}
	dimension := tuningStrategyEntryDimension(entry)
	if dimension != tuningDimensionExit && dimension != tuningDimensionGate {
		return nil, refuseTyped(tuningReasonBadRequest, "strategy %s is %s research, not exit or gate", key.StrategyID, dimension)
	}
	if spec.dimensionFor(key.StrategyID) != dimension {
		return nil, refuseTyped(tuningReasonUnsupportedPatch, "the run was launched as %s research for %s, but the artifact reports %s", spec.dimensionFor(key.StrategyID), key.StrategyID, dimension)
	}
	if !tuningResultsDimensions(results)[dimension] {
		return nil, refuseTyped(tuningReasonUnsupportedPatch, "the artifact's dimensions list does not name %s", dimension)
	}
	if sch, _ := entry["schema"].(map[string]any); sch == nil || sch["dimension"] != dimension {
		return nil, refuseTyped(tuningReasonUnsupportedPatch, "the strategy result's schema does not name the %s dimension", dimension)
	}
	if status, _ := entry["status"].(string); status != "ranked" {
		return nil, refuseTyped(tuningReasonNotSurvivor, "strategy result status is %q, not ranked", status)
	}
	evidence, err := tuningEvidenceFromArtifact(entry["evidence_baseline"], dimension, key.StrategyID)
	if err != nil {
		return nil, refuseTyped(tuningReasonEvidenceIncomplete, "%v", err)
	}
	row, err := findTuningRankedRow(entry, key.SuggestionKey)
	if err != nil {
		return nil, refuseTyped(tuningReasonBadRequest, "%v", err)
	}
	if verdict, _ := row["verdict"].(string); verdict != "survivor" || key.SuggestionKey == "baseline" {
		return nil, refuseTyped(tuningReasonNotSurvivor, "suggestion is not a promotable survivor")
	}
	if comp, _ := row["completeness"].(map[string]any); comp == nil || comp["complete"] != true {
		return nil, refuseTyped(tuningReasonEvidenceIncomplete, "the survivor's evidence is not complete")
	}
	patch, err := strictJSONObject(row["patch"], "patch")
	if err != nil {
		return nil, refuseTyped(tuningReasonNotSurvivor, "ranked row has no patch")
	}
	allowed := tuningExitPatchKeys
	payloadKey := "exit"
	if dimension == tuningDimensionGate {
		allowed = tuningGatePatchKeys
		payloadKey = "gate"
	}
	for k := range patch {
		if !allowed[k] {
			return nil, refuseTyped(tuningReasonUnsupportedPatch, "the %s patch envelope has unknown field %q", dimension, k)
		}
	}
	if sid, _ := patch["strategy_id"].(string); sid != key.StrategyID {
		return nil, refuseTyped(tuningReasonUnsupportedPatch, "the patch names strategy %q, not %q", sid, key.StrategyID)
	}
	payload, err := strictJSONObject(patch[payloadKey], "patch."+payloadKey)
	if err != nil {
		return nil, refuseTyped(tuningReasonUnsupportedPatch, "%v", err)
	}
	spec2, err := strictJSONObject(row["spec"], "spec")
	if err != nil || !reflect.DeepEqual(spec2, payload) {
		return nil, refuseTyped(tuningReasonUnsupportedPatch, "the patch payload is not the ranked candidate's spec")
	}
	var typed tuningTypedPatch
	if dimension == tuningDimensionExit {
		typed, err = typedExitPatch(payload)
	} else {
		typed, err = typedGatePatch(payload)
	}
	if err != nil {
		return nil, refuseTyped(tuningReasonUnsupportedPatch, "%v", err)
	}
	payloadRaw, _ := json.Marshal(payload)
	hash, err := patchSHA256(payloadRaw)
	if err != nil {
		return nil, refuseTyped(tuningReasonConflict, "%v", err)
	}
	digest, err := tuningEvidenceDigest(evidence)
	if err != nil {
		return nil, refuseTyped(tuningReasonConflict, "%v", err)
	}
	display := map[string]any{"dimension": dimension}
	for _, k := range []string{"field_changes", "provenance", "made_explicit", "effective_change"} {
		if v, ok := patch[k]; ok {
			display[k] = v
		}
	}
	return &tuningTypedTarget{Key: key, Dimension: dimension, Patch: typed, PatchHash: hash,
		Evidence: evidence, EvidenceDigest: digest, Display: display}, nil
}

type tuningCandidatePlan struct {
	IncumbentBytes  []byte
	CandidateBytes  []byte
	MarkedBytes     []byte
	IncumbentDigest string
	Generation      string
	Before          map[string]tuningFieldState
	After           map[string]tuningFieldState
	Marker          tuningActivationMarker
}

func tuningAfterStates(patch tuningTypedPatch) map[string]tuningFieldState {
	after := map[string]tuningFieldState{}
	for k, v := range patch.Set {
		c, err := compactTuningJSON(v)
		if err != nil {
			c = append(json.RawMessage(nil), v...)
		}
		after[k] = tuningFieldState{Present: true, Value: c}
	}
	for _, k := range patch.Remove {
		after[k] = tuningFieldState{}
	}
	return after
}

func planTuningCandidate(incumbentRaw []byte, target *tuningTypedTarget) (*tuningCandidatePlan, *tuningApplyRefusal) {
	root, err := parseConfigRootStrict(incumbentRaw)
	if err != nil {
		return nil, refuseTyped(tuningReasonConflict, "%v", err)
	}
	if _, ok := root[tuningActivationMarkerKey]; ok {
		return nil, refuseTyped(tuningReasonActivationHeld, "the config already carries an activation marker")
	}
	touched := target.Patch.touchedFields()
	before, err := strategyFieldStates(root, target.Key.StrategyID, touched)
	if err != nil {
		if isTuningStrategyIdentityError(err) {
			return nil, refuseTyped(tuningReasonManualReview, "%v", err)
		}
		return nil, refuseTyped(tuningReasonConflict, "%v", err)
	}
	after := tuningAfterStates(target.Patch)
	if fieldStatesEqual(before, after) {
		return nil, refuseTyped(tuningReasonNoChange, "the approved fields already hold the survivor's values")
	}
	incDigest, err := tuningRootDigest(root)
	if err != nil {
		return nil, refuseTyped(tuningReasonConflict, "%v", err)
	}
	cand := cloneRawRoot(root)
	if err := setStrategyFieldStates(cand, target.Key.StrategyID, after); err != nil {
		return nil, refuseTyped(tuningReasonConflict, "%v", err)
	}
	candBytes, err := encodeConfigRoot(cand)
	if err != nil {
		return nil, refuseTyped(tuningReasonConflict, "%v", err)
	}
	gen, err := tuningConfigDigest(candBytes)
	if err != nil {
		return nil, refuseTyped(tuningReasonConflict, "%v", err)
	}
	marker := tuningActivationMarker{Schema: tuningActivationMarkerSchema, OperationID: target.Key.id(), Operation: target.Key,
		Dimension: target.Dimension, Generation: gen, IncumbentDigest: incDigest, Before: before, After: after}
	markerRaw, err := json.Marshal(marker)
	if err != nil {
		return nil, refuseTyped(tuningReasonConflict, "%v", err)
	}
	marked := cloneRawRoot(cand)
	marked[tuningActivationMarkerKey] = markerRaw
	markedBytes, err := encodeConfigRoot(marked)
	if err != nil {
		return nil, refuseTyped(tuningReasonConflict, "%v", err)
	}
	return &tuningCandidatePlan{IncumbentBytes: append([]byte(nil), incumbentRaw...), CandidateBytes: candBytes, MarkedBytes: markedBytes,
		IncumbentDigest: incDigest, Generation: gen, Before: before, After: after, Marker: marker}, nil
}

func incumbentFromMarked(raw []byte, marker *tuningActivationMarker) ([]byte, []byte, error) {
	root, err := parseConfigRootStrict(raw)
	if err != nil {
		return nil, nil, err
	}
	delete(root, tuningActivationMarkerKey)
	candBytes, err := encodeConfigRoot(root)
	if err != nil {
		return nil, nil, err
	}
	gen, err := tuningConfigDigest(candBytes)
	if err != nil {
		return nil, nil, err
	}
	if gen != marker.Generation {
		return nil, candBytes, fmt.Errorf("the marked config is not the marked generation (digest %s, marker %s)", gen[:12], marker.Generation[:12])
	}
	cur, err := strategyFieldStates(root, marker.Operation.StrategyID, sortedFieldKeys(marker.After))
	if err != nil {
		return nil, candBytes, err
	}
	if !fieldStatesEqual(cur, marker.After) {
		return nil, candBytes, errors.New("the marked config's strategy fields are not the marker's approved values")
	}
	inc := cloneRawRoot(root)
	if err := setStrategyFieldStates(inc, marker.Operation.StrategyID, marker.Before); err != nil {
		return nil, candBytes, err
	}
	incBytes, err := encodeConfigRoot(inc)
	if err != nil {
		return nil, candBytes, err
	}
	incDigest, err := tuningConfigDigest(incBytes)
	if err != nil {
		return nil, candBytes, err
	}
	if incDigest != marker.IncumbentDigest {
		return nil, candBytes, errors.New("restoring the marker's before-fields does not reproduce the incumbent digest")
	}
	return incBytes, candBytes, nil
}

func sortedFieldKeys(m map[string]tuningFieldState) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func tuningRefusalHTTPStatus(reason string) int {
	switch reason {
	case tuningReasonRunMissing:
		return http.StatusNotFound
	case tuningReasonBadRequest:
		return http.StatusBadRequest
	case tuningReasonConflict, tuningReasonUnavailable:
		return http.StatusInternalServerError
	}
	return http.StatusConflict
}

func (m *tuningRunManager) resolveTypedTarget(key tuningOperationKey) (*tuningTypedTarget, bool, *tuningApplyRefusal) {
	if !validTuningRunID(key.RunID) {
		return nil, false, nil
	}
	rec, ok := m.record(key.RunID)
	if !ok {
		return nil, false, nil
	}
	runDir := filepath.Join(m.rootDir, key.RunID)
	var spec tuningRunSpec
	if err := readTuningJSON(filepath.Join(runDir, tuningRunSpecFile), &spec); err != nil {
		return nil, false, nil
	}
	results, err := readTuningResults(filepath.Join(runDir, tuningRunResultsFile))
	if err != nil {
		if spec.dimensionFor(key.StrategyID) != tuningDimensionOpen {
			return nil, true, refuseTyped(tuningReasonLegacy, "%v", err)
		}
		return nil, false, nil
	}
	entry, err := findTuningStrategyEntry(results, key.StrategyID)
	if err != nil {
		if spec.dimensionFor(key.StrategyID) != tuningDimensionOpen {
			return nil, true, refuseTyped(tuningReasonBadRequest, "%v", err)
		}
		return nil, false, nil
	}
	dim := tuningStrategyEntryDimension(entry)
	if dim == tuningDimensionOpen && spec.dimensionFor(key.StrategyID) == tuningDimensionOpen {
		return nil, false, nil
	}
	target, ref := resolveTypedApplyTarget(results, spec, rec.Status, key)
	return target, true, ref
}

func tuningEligibilityForRefusal(reason string) string {
	switch reason {
	case tuningReasonLegacy:
		return tuningEligLegacyArtifact
	case tuningReasonEvidenceIncomplete:
		return tuningReasonEvidenceIncomplete
	case tuningReasonUnsupportedPatch:
		return tuningReasonUnsupportedPatch
	case tuningReasonBaselineDrift:
		return tuningEligBaselineDrifted
	case tuningReasonConflict:
		return tuningEligConfigUnavailable
	}
	return tuningEligNotSurvivor
}

func tuningApplyPreview(target *tuningTypedTarget, liveRoot map[string]json.RawMessage) map[string]any {
	preview := map[string]any{"dimension": target.Dimension}
	set := map[string]any{}
	for k, v := range target.Patch.Set {
		var decoded any
		_ = json.Unmarshal(v, &decoded)
		set[k] = decoded
	}
	preview["set"] = set
	for k, v := range target.Display {
		if k != "dimension" {
			preview[k] = v
		}
	}
	if liveRoot != nil {
		if before, err := strategyFieldStates(liveRoot, target.Key.StrategyID, target.Patch.touchedFields()); err == nil {
			live := map[string]any{}
			removals := []string{}
			for _, k := range sortedFieldKeys(before) {
				st := before[k]
				if !st.Present {
					live[k] = map[string]any{"present": false}
					continue
				}
				var decoded any
				_ = json.Unmarshal(st.Value, &decoded)
				live[k] = map[string]any{"present": true, "value": decoded}
				if _, setByPatch := target.Patch.Set[k]; !setByPatch {
					removals = append(removals, k)
				}
			}
			preview["live"] = live
			preview["removals"] = removals
		}
	}
	return preview
}

func overlayTypedApplyEligibility(detail *tuningRunDetail, configPath string, act *tuningActivator) {
	if detail == nil || detail.Results == nil {
		return
	}
	strategies, ok := detail.Results["strategies"].([]any)
	if !ok {
		return
	}
	liveRaw, liveErr := os.ReadFile(configPath)
	var liveRoot map[string]json.RawMessage
	markerOp := ""
	if liveErr == nil {
		if root, err := parseConfigRootStrict(liveRaw); err == nil {
			liveRoot = root
			if m, present, _ := tuningMarkerFromRoot(root); present {
				markerOp = "unreadable"
				if m != nil {
					markerOp = m.OperationID
				}
			}
		}
	}
	for _, raw := range strategies {
		strategy, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if d := tuningStrategyEntryDimension(strategy); d != tuningDimensionExit && d != tuningDimensionGate {
			continue
		}
		strategyID, _ := strategy["strategy_id"].(string)
		ranked, _ := strategy["ranked"].([]any)
		for _, rowRaw := range ranked {
			row, ok := rowRaw.(map[string]any)
			if !ok {
				continue
			}
			key, _ := row["key"].(string)
			opKey := tuningOperationKey{RunID: detail.Run.ID, StrategyID: strategyID, SuggestionKey: key}
			target, ref := resolveTypedApplyTarget(detail.Results, detail.Spec, detail.Run.Status, opKey)
			if ref != nil {
				row["apply_eligibility"] = tuningEligibilityForRefusal(ref.Reason)
				row["apply_refusal"] = ref.Error()
				continue
			}
			row["apply_preview"] = tuningApplyPreview(target, liveRoot)
			elig := tuningEligEligible
			switch {
			case liveErr != nil || liveRoot == nil:
				elig = tuningEligConfigUnavailable
			case markerOp != "":
				elig = tuningReasonActivationHeld
			default:
				if ref := tuningEvidenceStillHolds(liveRaw, target); ref != nil {
					elig = tuningEligibilityForRefusal(ref.Reason)
					row["apply_refusal"] = ref.Error()
				}
			}
			if act == nil {
				if elig == tuningEligEligible {
					elig = tuningReasonUnavailable
				}
			} else if st, found, _ := act.statusFor(opKey); found {
				row["activation"] = st
				switch {
				case st.State == tuningActApplied:
					elig = tuningEligAlreadyApplied
					if st.AppliedAt != nil {
						row["applied_at"] = st.AppliedAt.UTC().Format(time.RFC3339Nano)
					}
				case st.State == tuningActManualReview:
					elig = tuningReasonManualReview
				case !st.terminal():
					elig = tuningReasonAwaitingReload
				}
			}
			row["apply_eligibility"] = elig
		}
	}
}
