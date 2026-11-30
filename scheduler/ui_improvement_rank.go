package main

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
)

const (
	improvementRankSchema       = "tune_live_improvement_rank/v1"
	improvementRationaleLimit   = 2000
	improvementRepeatLimitation = "repeated analyses reuse the same held-out scoring windows, so rank values across requests are not independent tests"
)

type improvementRankMeasure struct {
	Schema   string          `json:"schema"`
	Value    *float64        `json:"value"`
	Complete bool            `json:"complete"`
	Unit     string          `json:"unit,omitempty"`
	Problems []string        `json:"problems,omitempty"`
	Cells    json.RawMessage `json:"cells,omitempty"`
}

type improvementSuggestionPayload struct {
	Rank          int                    `json:"rank"`
	LossSource    string                 `json:"loss_source"`
	LossValue     float64                `json:"loss_value"`
	Surface       string                 `json:"surface"`
	Param         string                 `json:"param"`
	Values        json.RawMessage        `json:"values"`
	Dimension     string                 `json:"dimension"`
	Rationale     string                 `json:"rationale"`
	Evidence      []string               `json:"evidence"`
	Verdict       string                 `json:"verdict"`
	Label         string                 `json:"label,omitempty"`
	PatchSHA256   string                 `json:"patch_sha256"`
	Measure       improvementRankMeasure `json:"measure"`
	Limitations   []string               `json:"limitations"`
	CandidateSpec json.RawMessage        `json:"candidate,omitempty"`
}

type improvementRankedStrategy struct {
	StrategyID    string   `json:"strategy_id"`
	Status        string   `json:"status"`
	Reason        string   `json:"reason,omitempty"`
	SuggestionKey string   `json:"suggestion_key,omitempty"`
	Value         *float64 `json:"value,omitempty"`
}

type improvementRankedPayload struct {
	Measure     string                      `json:"measure"`
	Strategies  []improvementRankedStrategy `json:"strategies"`
	Limitations []string                    `json:"limitations"`
}

func improvementStringList(v interface{}) []string {
	list, _ := v.([]interface{})
	out := make([]string, 0, len(list))
	for _, x := range list {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func improvementMeasureFor(row map[string]interface{}) improvementRankMeasure {
	m := improvementRankMeasure{Schema: improvementRankSchema}
	raw, ok := row["improvement_rank"].(map[string]interface{})
	if !ok {
		m.Problems = []string{"missing_measure"}
		return m
	}
	if s, _ := raw["schema"].(string); s != improvementRankSchema {
		m.Problems = []string{"unknown_measure_schema"}
		return m
	}
	m.Unit, _ = raw["unit"].(string)
	m.Problems = improvementStringList(raw["problems"])
	if cells, err := json.Marshal(raw["cells"]); err == nil {
		m.Cells = cells
	}
	complete, _ := raw["complete"].(bool)
	v, isNum := raw["value"].(float64)
	if complete && isNum && !math.IsNaN(v) && !math.IsInf(v, 0) {
		m.Complete = true
		m.Value = ptrFloat(v)
	}
	return m
}

func rankImprovementRun(detail tuningRunDetail, accepted improvementEvent, outcome improvementOutcomePayload, bundle improvementBundle, inRoster func(string) bool) (improvementEvent, []improvementEvent, string, error) {
	if detail.Results == nil {
		return improvementEvent{}, nil, "missing_results", fmt.Errorf("the completed run has no results artifact")
	}
	if digest, _ := detail.Results["config_digest"].(string); digest != detail.Spec.ExpectedConfigSHA256 || digest == "" {
		return improvementEvent{}, nil, "config_mismatch", fmt.Errorf("the run's results were produced from other config bytes")
	}
	if detail.Spec.Origin == nil || detail.Spec.Origin.RequestID != accepted.RequestID {
		return improvementEvent{}, nil, "origin_mismatch", fmt.Errorf("the run's origin does not name this request")
	}
	entries, ok := detail.Results["strategies"].([]interface{})
	if !ok {
		return improvementEvent{}, nil, "malformed_results", fmt.Errorf("the results artifact has no strategies list")
	}
	byID := map[string]map[string]interface{}{}
	for _, raw := range entries {
		if e, ok := raw.(map[string]interface{}); ok {
			if id, _ := e["strategy_id"].(string); id != "" {
				byID[id] = e
			}
		}
	}
	lossValue := map[string]float64{}
	for _, s := range bundle.Strategies {
		lossValue[s.StrategyID] = s.LossValue
	}
	type pick struct {
		sid   string
		key   string
		value float64
		row   map[string]interface{}
		prop  improvementProposal
		dim   string
	}
	var picks []pick
	var others []improvementRankedStrategy
	proposals := []improvementProposal{}
	if outcome.Validation != nil {
		proposals = outcome.Validation.Proposals
	}
	for _, prop := range proposals {
		sid := prop.StrategyID
		other := func(reason string) {
			others = append(others, improvementRankedStrategy{StrategyID: sid, Status: "not_ranked", Reason: reason})
		}
		if !inRoster(sid) {
			other("strategy_removed")
			continue
		}
		e, ok := byID[sid]
		if !ok {
			other("missing_strategy_result")
			continue
		}
		if status, _ := e["status"].(string); status != "ranked" {
			other("tuning_status:" + status)
			continue
		}
		rows, _ := e["ranked"].([]interface{})
		var best *pick
		survivors, rankable := 0, 0
		for _, raw := range rows {
			row, ok := raw.(map[string]interface{})
			if !ok {
				continue
			}
			key, _ := row["key"].(string)
			verdict, _ := row["verdict"].(string)
			if key == "" || key == "baseline" || verdict != "survivor" || row["patch"] == nil {
				continue
			}
			survivors++
			m := improvementMeasureFor(row)
			if !m.Complete {
				continue
			}
			rankable++
			v := *m.Value
			if v <= 0 {
				continue
			}
			if best == nil || v > best.value || (v == best.value && key < best.key) {
				dim, _ := e["dimension"].(string)
				best = &pick{sid: sid, key: key, value: v, row: row, prop: prop, dim: dim}
			}
		}
		switch {
		case best != nil:
			picks = append(picks, *best)
		case survivors == 0:
			other("no_promotable_survivor")
		case rankable == 0:
			other("incomplete_evidence")
		default:
			other("no_positive_improvement")
		}
	}
	sort.Slice(picks, func(i, j int) bool {
		if picks[i].value != picks[j].value {
			return picks[i].value > picks[j].value
		}
		return picks[i].sid < picks[j].sid
	})
	sort.Slice(others, func(i, j int) bool { return others[i].StrategyID < others[j].StrategyID })
	payload := improvementRankedPayload{Measure: improvementRankSchema, Strategies: []improvementRankedStrategy{},
		Limitations: []string{improvementRepeatLimitation}}
	var suggestions []improvementEvent
	for i, pk := range picks {
		patchRaw, err := json.Marshal(pk.row["patch"])
		if err != nil {
			return improvementEvent{}, nil, "malformed_results", fmt.Errorf("encode the patch of %s/%s: %v", pk.sid, pk.key, err)
		}
		patchDigest, err := patchSHA256(patchRaw)
		if err != nil {
			return improvementEvent{}, nil, "malformed_results", fmt.Errorf("digest the patch of %s/%s: %v", pk.sid, pk.key, err)
		}
		verdict, _ := pk.row["verdict"].(string)
		label, _ := pk.row["label"].(string)
		limitations := append(improvementStringList(pk.row["limitations"]), improvementRepeatLimitation)
		dim := pk.prop.Dimension
		if dim == "" {
			dim = pk.dim
		}
		var cand json.RawMessage
		for _, k := range []string{"params", "spec", "allowed_regimes"} {
			if v, ok := pk.row[k]; ok {
				cand, _ = json.Marshal(map[string]interface{}{k: v})
				break
			}
		}
		sp := improvementSuggestionPayload{Rank: i + 1, LossSource: pk.prop.LossSource, LossValue: lossValue[pk.sid],
			Surface: pk.prop.Surface, Param: pk.prop.Param, Values: pk.prop.Values, Dimension: dim,
			Rationale: truncateUTF8(pk.prop.Rationale, improvementRationaleLimit), Evidence: pk.prop.Evidence,
			Verdict: verdict, Label: label, PatchSHA256: patchDigest, Measure: improvementMeasureFor(pk.row),
			Limitations: limitations, CandidateSpec: cand}
		raw, err := json.Marshal(sp)
		if err != nil {
			return improvementEvent{}, nil, "malformed_results", err
		}
		v := pk.value
		payload.Strategies = append(payload.Strategies, improvementRankedStrategy{StrategyID: pk.sid, Status: "suggested",
			SuggestionKey: pk.key, Value: &v})
		suggestions = append(suggestions, improvementEvent{StrategyID: pk.sid, SuggestionKey: pk.key, PayloadJSON: string(raw)})
	}
	payload.Strategies = append(payload.Strategies, others...)
	raw, err := json.Marshal(payload)
	if err != nil {
		return improvementEvent{}, nil, "malformed_results", err
	}
	return improvementEvent{Kind: improvementRanked, PayloadJSON: string(raw)}, suggestions, "", nil
}
