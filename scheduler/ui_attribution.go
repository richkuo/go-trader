package main

import (
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode"
)

type attributionQuery struct {
	GroupBy  string
	Since    time.Time
	Strategy string
}

func parseAttributionQuery(r *http.Request) (attributionQuery, error) {
	q := r.URL.Query()
	out := attributionQuery{GroupBy: attributionGroupStrategy}
	if q.Has("group_by") {
		v := q.Get("group_by")
		if !attributionGroupChoices[v] {
			return out, fmt.Errorf("group_by must be one of exit_reason, regime, entry_style or strategy")
		}
		out.GroupBy = v
	}
	if q.Has("since") {
		v := q.Get("since")
		t, err := time.Parse(time.RFC3339Nano, v)
		if err != nil {
			return out, fmt.Errorf("since must be a timestamp with an offset, such as 2026-11-01T00:00:00Z")
		}
		out.Since = t.UTC()
	}
	if q.Has("strategy") {
		v := q.Get("strategy")
		if v == "" || strings.TrimSpace(v) != v || strings.IndexFunc(v, unicode.IsControl) >= 0 {
			return out, fmt.Errorf("strategy must be a non-empty strategy id")
		}
		out.Strategy = v
	}
	return out, nil
}

func tradeAttributionForPartitions(store *StateStore, cfgs []StrategyConfig, parts []RiskPartition, q attributionQuery) ([]attributionBlock, error) {
	opts := attributionOptions{GroupBy: q.GroupBy, Since: q.Since, Strategy: q.Strategy, FundingWriters: attributionFundingWriters(cfgs)}
	blocks := make([]attributionBlock, 0, len(parts))
	for _, p := range parts {
		ids := []string{}
		for _, sc := range strategiesInPartition(cfgs, p) {
			if q.Strategy == "" || sc.ID == q.Strategy {
				ids = append(ids, sc.ID)
			}
		}
		read, err := store.ReadAttributionPartition(p, ids, q.Since)
		if err != nil {
			return nil, err
		}
		blocks = append(blocks, computeTradeAttribution(p.String(), []*attributionFileRead{read}, nil, opts))
	}
	return blocks, nil
}

func (ss *StatusServer) handleAPIAttribution(w http.ResponseWriter, r *http.Request) {
	if ss.rejectIfDraining(w) {
		return
	}
	if !ss.requireAPIAuth(w, r) {
		return
	}
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if ss.stateDB == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "database not available")
		return
	}
	query, err := parseAttributionQuery(r)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	filter, ok := ss.uiPartitionParam(w, r)
	if !ok {
		return
	}
	ss.strategiesMu.RLock()
	cfgs := append([]StrategyConfig(nil), ss.strategies...)
	ss.strategiesMu.RUnlock()
	parts := []RiskPartition{filter.Partition}
	if filter.All {
		parts = activePartitions(cfgs)
	}
	blocks, err := tradeAttributionForPartitions(ss.stateDB, cfgs, parts, query)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, map[string]any{
		"contract_version": attributionContractVersion,
		"group_by":         query.GroupBy,
		"blocks":           blocks,
	})
}
