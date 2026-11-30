package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"time"
)

var edgeThresholdPattern = regexp.MustCompile(`^[0-9]{1,3}$`)

func parseEdgeQuery(r *http.Request) (edgeQuery, error) {
	q := r.URL.Query()
	var out edgeQuery
	if q.Has("min_edge_bps") {
		v := q.Get("min_edge_bps")
		n, err := strconv.Atoi(v)
		if !edgeThresholdPattern.MatchString(v) || err != nil || n < 0 || n > edgeCheckMaxThresholdBps {
			return out, fmt.Errorf("min_edge_bps must be a whole number from 0 through %d", edgeCheckMaxThresholdBps)
		}
		out.MinEdgeBps = n
	}
	if q.Has("since") {
		t, err := time.Parse(time.RFC3339Nano, q.Get("since"))
		if err != nil {
			return out, fmt.Errorf("since must be a timestamp with an offset, such as 2026-11-01T00:00:00Z")
		}
		out.Since = t.UTC()
	}
	return out, nil
}

var errEdgeCheckOverBudget = errors.New("edge check read budget exceeded")

func edgeCheckForPartitions(ctx context.Context, store *StateStore, cfgs []StrategyConfig, parts []RiskPartition, q edgeQuery, maxRows int) ([]edgePartitionResult, error) {
	reads := make([]*attributionFileRead, len(parts))
	members := make([][]StrategyConfig, len(parts))
	remaining := maxRows
	for i, p := range parts {
		members[i] = strategiesInPartition(cfgs, p)
		ids := make([]string, 0, len(members[i]))
		for _, sc := range members[i] {
			ids = append(ids, sc.ID)
		}
		if len(ids) > 0 && remaining < 1 {
			return nil, fmt.Errorf("%w: partition %s has no rows left in the request budget", errEdgeCheckOverBudget, p)
		}
		read, err := store.ReadEdgePartition(ctx, p, ids, q.Since, remaining)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, errAttributionReadBudget) {
				return nil, fmt.Errorf("%w: %v", errEdgeCheckOverBudget, err)
			}
			return nil, err
		}
		remaining -= len(read.Trades) + len(read.Diagnostics) + len(read.Book)
		reads[i] = read
	}
	out := make([]edgePartitionResult, 0, len(parts))
	for i, p := range parts {
		out = append(out, computeEdgePartition(p, members[i], reads[i], q))
	}
	return out, nil
}

func (ss *StatusServer) handleAPIStrategiesEdge(w http.ResponseWriter, r *http.Request) {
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
	query, err := parseEdgeQuery(r)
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
	ctx, cancel := context.WithTimeout(r.Context(), ss.edgeCheckDeadline())
	defer cancel()
	results, err := edgeCheckForPartitions(ctx, ss.stateDB, cfgs, parts, query, ss.edgeCheckRowBudget())
	if err != nil {
		if errors.Is(err, errEdgeCheckOverBudget) {
			writeJSONError(w, http.StatusServiceUnavailable, err.Error())
			return
		}
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, map[string]any{"partitions": results})
}

func (ss *StatusServer) edgeCheckRowBudget() int {
	if ss.edgeCheckMaxRows > 0 {
		return ss.edgeCheckMaxRows
	}
	return edgeCheckReadRowBudget
}

func (ss *StatusServer) edgeCheckDeadline() time.Duration {
	if ss.edgeCheckTimeout > 0 {
		return ss.edgeCheckTimeout
	}
	return edgeCheckReadDeadline
}
