package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	diMomentumOutcomeRoute          = "/api/di-momentum/outcomes"
	diMomentumOutcomeReportDeadline = 5 * time.Second
	diMomentumOutcomeReportMaxRows  = 50000
)

var errDIMomentumOutcomeOverBudget = errors.New("the outcome report is above its row budget; narrow window_days")

type diMomentumOutcomeReportRow struct {
	EventID        string
	CreatedAt      time.Time
	StrategyID     string
	Profile        string
	Digest         string
	DefinitionJSON string
	Delivered      bool
	HasCompanion   bool
	Status         string
	Unavailable    string
	RuleVersion    string
	HorizonBars    int
	PullbackATR    float64
	MoveATR        *float64
	StopResult     string
	StopReason     string
	HistArtifact   string
	HistN          *int64
	HistDet        *int64
}

func (st *StateStore) ReadDIMomentumOutcomePartition(ctx context.Context, p RiskPartition, procIDs []string, since time.Time, maxRows int) ([]diMomentumOutcomeReportRow, error) {
	if st == nil {
		return nil, fmt.Errorf("state store unavailable")
	}
	role := st.layout.roleForPartition(p)
	db := st.file(role)
	if db == nil {
		return nil, fmt.Errorf("state file for partition %s unavailable", p)
	}
	ids := make([]string, 0, len(procIDs))
	for _, id := range procIDs {
		owner, err := st.dbForStrategy(id)
		if err != nil {
			return nil, err
		}
		if owner.storageRoleOf() != role {
			return nil, fmt.Errorf("strategy %q is not owned by the %s state file", id, role)
		}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return nil, nil
	}
	reader, release, err := db.edgeReadHandle()
	if err != nil {
		return nil, fmt.Errorf("momentum outcomes (%s): %w", role, err)
	}
	defer release()
	rows, err := reader.readDIMomentumOutcomes(ctx, p, ids, since, maxRows)
	if err != nil {
		return nil, fmt.Errorf("momentum outcomes (%s): %w", role, err)
	}
	return rows, nil
}

func (sdb *StateDB) readDIMomentumOutcomes(ctx context.Context, p RiskPartition, procIDs []string, since time.Time, maxRows int) ([]diMomentumOutcomeReportRow, error) {
	stored, err := sdb.toStorageIDs(procIDs)
	if err != nil {
		return nil, err
	}
	tx, err := sdb.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	present := func(name string) (bool, error) {
		var n int
		err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, name).Scan(&n)
		return n > 0, err
	}
	for _, t := range []string{"di_momentum_events", "di_momentum_activations", "di_momentum_attempts"} {
		ok, err := present(t)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, nil
		}
	}
	withOutcomes, err := present("di_momentum_outcomes")
	if err != nil {
		return nil, err
	}
	companion := `NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL`
	join := ""
	if withOutcomes {
		companion = `o.status, o.unavailable_reason, o.rule_version, o.horizon_bars, o.pullback_atr, o.move_atr, o.stop_result, o.stop_reason,
 o.hist_artifact_sha256, o.hist_reach_n, o.hist_determinate`
		join = ` LEFT JOIN di_momentum_outcomes o ON o.scope = a.scope AND o.source = a.source AND o.strategy_id = a.strategy_id AND o.event_id = e.event_id`
	}
	ph := strings.TrimSuffix(strings.Repeat("?,", len(stored)), ",")
	bound := since.UTC().Add(-time.Second).Format("2006-01-02T15:04:05")
	args := []any{string(p.Scope), p.Source}
	for _, sid := range stored {
		args = append(args, sid)
	}
	args = append(args, bound, maxRows+1)
	q := `SELECT e.event_id, e.created_at, a.strategy_id, a.profile, a.definition_digest, a.definition_json,
 EXISTS (SELECT 1 FROM di_momentum_attempts t WHERE t.event_id = e.event_id AND t.outcome = 'delivered'), ` + companion + `
FROM di_momentum_events e JOIN di_momentum_activations a ON a.activation_id = e.activation_id` + join + `
WHERE e.kind = 'adverse' AND a.scope = ? AND a.source = ? AND a.strategy_id IN (` + ph + `) AND e.created_at >= ?
ORDER BY e.created_at, e.event_id LIMIT ?`
	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []diMomentumOutcomeReportRow
	for rows.Next() {
		if len(out) >= maxRows {
			return nil, errDIMomentumOutcomeOverBudget
		}
		var r diMomentumOutcomeReportRow
		var created string
		var delivered int
		var status, unavail, rule, stopRes, stopReason, histSHA sql.NullString
		var horizon, histN, histDet sql.NullInt64
		var pullback, move sql.NullFloat64
		if err := rows.Scan(&r.EventID, &created, &r.StrategyID, &r.Profile, &r.Digest, &r.DefinitionJSON, &delivered,
			&status, &unavail, &rule, &horizon, &pullback, &move, &stopRes, &stopReason, &histSHA, &histN, &histDet); err != nil {
			return nil, err
		}
		t, err := time.Parse(time.RFC3339Nano, created)
		if err != nil {
			return nil, fmt.Errorf("event %s has an unreadable created_at %q", r.EventID, created)
		}
		if t.Before(since) {
			continue
		}
		r.CreatedAt = t
		r.StrategyID = sdb.fromStorageID(r.StrategyID)
		r.Delivered = delivered != 0
		if status.Valid {
			r.HasCompanion = true
			r.Status, r.Unavailable, r.RuleVersion = status.String, unavail.String, rule.String
			r.HorizonBars, r.PullbackATR = int(horizon.Int64), pullback.Float64
			r.StopResult, r.StopReason, r.HistArtifact = stopRes.String, stopReason.String, histSHA.String
			if move.Valid {
				v := move.Float64
				r.MoveATR = &v
			}
			if histN.Valid && histDet.Valid {
				n, d := histN.Int64, histDet.Int64
				r.HistN, r.HistDet = &n, &d
			}
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

type diMomentumOutcomePolicyView struct {
	RuleVersion string  `json:"rule_version"`
	HorizonBars int     `json:"horizon_bars"`
	PullbackATR float64 `json:"pullback_atr"`
}

type diMomentumOutcomeMedian struct {
	N     int      `json:"n"`
	Value *float64 `json:"value_atr"`
}

type diMomentumOutcomeShare struct {
	Reached int      `json:"reached"`
	N       int      `json:"n"`
	Share   *float64 `json:"share"`
}

type diMomentumOutcomeHistoricalView struct {
	ArtifactSHA256     string   `json:"artifact_sha256"`
	Matched            int      `json:"matched"`
	ObservedReached    int      `json:"observed_reached"`
	ObservedShare      float64  `json:"observed_share"`
	MeanHistoricalRate float64  `json:"mean_historical_rate"`
	Strategies         []string `json:"strategies"`
}

type diMomentumOutcomeGroup struct {
	Profile            string                            `json:"profile"`
	DefinitionDigest   string                            `json:"definition_digest"`
	Definition         json.RawMessage                   `json:"definition"`
	Policy             *diMomentumOutcomePolicyView      `json:"policy"`
	Strategies         []string                          `json:"strategies"`
	Events             int                               `json:"events"`
	Delivered          int                               `json:"delivered"`
	Outcomes           map[string]int                    `json:"outcomes"`
	UnavailableReasons map[string]int                    `json:"unavailable_reasons"`
	StopUnknown        int                               `json:"stop_unknown"`
	StopUnknownReasons map[string]int                    `json:"stop_unknown_reasons"`
	MedianMove         diMomentumOutcomeMedian           `json:"median_move"`
	StopReach          diMomentumOutcomeShare            `json:"stop_reach"`
	Historical         []diMomentumOutcomeHistoricalView `json:"historical"`
	HistoricalStatus   string                            `json:"historical_status"`

	moves []float64
	strat map[string]bool
}

type diMomentumOutcomeReport struct {
	Partition   string                    `json:"partition"`
	WindowDays  int                       `json:"window_days"`
	Since       string                    `json:"since"`
	GeneratedAt string                    `json:"generated_at"`
	Groups      []*diMomentumOutcomeGroup `json:"groups"`
	Notes       []string                  `json:"notes"`
}

func diMomentumOutcomeAggregate(rows []diMomentumOutcomeReportRow) []*diMomentumOutcomeGroup {
	type gk struct {
		Digest, Profile, Rule string
		Horizon               int
		Pullback              float64
		HasPolicy             bool
	}
	groups := make(map[gk]*diMomentumOutcomeGroup)
	type hk struct {
		g   *diMomentumOutcomeGroup
		sha string
	}
	type hacc struct {
		matched, reached int
		rateSum          float64
		strat            map[string]bool
	}
	hist := make(map[hk]*hacc)
	for _, r := range rows {
		k := gk{Digest: r.Digest, Profile: r.Profile}
		if r.HasCompanion {
			k.Rule, k.Horizon, k.Pullback, k.HasPolicy = r.RuleVersion, r.HorizonBars, r.PullbackATR, true
		}
		g := groups[k]
		if g == nil {
			g = &diMomentumOutcomeGroup{Profile: r.Profile, DefinitionDigest: r.Digest, Definition: json.RawMessage(r.DefinitionJSON),
				Outcomes:           map[string]int{},
				UnavailableReasons: map[string]int{}, StopUnknownReasons: map[string]int{}, strat: map[string]bool{}}
			for _, s := range append([]string{diMomentumOutcomePending}, diMomentumOutcomeTerminalList...) {
				g.Outcomes[s] = 0
			}
			if !json.Valid(g.Definition) {
				g.Definition = json.RawMessage(strconv.Quote(r.DefinitionJSON))
			}
			if k.HasPolicy {
				g.Policy = &diMomentumOutcomePolicyView{RuleVersion: k.Rule, HorizonBars: k.Horizon, PullbackATR: k.Pullback}
			}
			groups[k] = g
		}
		g.Events++
		g.strat[r.StrategyID] = true
		if r.Delivered {
			g.Delivered++
		}
		if !r.HasCompanion {
			g.Outcomes[diMomentumOutcomeUnavailable]++
			g.UnavailableReasons["no_companion"]++
			g.StopUnknown++
			g.StopUnknownReasons["no_companion"]++
			continue
		}
		g.Outcomes[r.Status]++
		if r.Status == diMomentumOutcomeUnavailable {
			reason := r.Unavailable
			if reason == "" {
				reason = "unspecified"
			}
			g.UnavailableReasons[reason]++
		}
		if r.StopResult == diMomentumStopUnknown {
			g.StopUnknown++
			reason := r.StopReason
			if reason == "" {
				reason = "unspecified"
			}
			g.StopUnknownReasons[reason]++
		}
		determinate := (r.Status == diMomentumOutcomeResolved || r.Status == diMomentumOutcomeExpired) && r.MoveATR != nil
		if determinate {
			g.moves = append(g.moves, *r.MoveATR)
		}
		known := r.StopResult == diMomentumStopReached || r.StopResult == diMomentumStopNotReached
		if determinate && known {
			g.StopReach.N++
			if r.StopResult == diMomentumStopReached {
				g.StopReach.Reached++
			}
			if r.HistArtifact != "" && r.HistN != nil && r.HistDet != nil && *r.HistDet > 0 {
				a := hist[hk{g, r.HistArtifact}]
				if a == nil {
					a = &hacc{strat: map[string]bool{}}
					hist[hk{g, r.HistArtifact}] = a
				}
				a.matched++
				if r.StopResult == diMomentumStopReached {
					a.reached++
				}
				a.rateSum += float64(*r.HistN) / float64(*r.HistDet)
				a.strat[r.StrategyID] = true
			}
		}
	}
	out := make([]*diMomentumOutcomeGroup, 0, len(groups))
	for _, g := range groups {
		sort.Float64s(g.moves)
		g.MedianMove.N = len(g.moves)
		if n := len(g.moves); n > 0 {
			v := g.moves[(50*n+99)/100-1]
			g.MedianMove.Value = &v
		}
		if g.StopReach.N > 0 {
			v := float64(g.StopReach.Reached) / float64(g.StopReach.N)
			g.StopReach.Share = &v
		}
		for id := range g.strat {
			g.Strategies = append(g.Strategies, id)
		}
		sort.Strings(g.Strategies)
		out = append(out, g)
	}
	for k, a := range hist {
		v := diMomentumOutcomeHistoricalView{ArtifactSHA256: k.sha, Matched: a.matched, ObservedReached: a.reached,
			ObservedShare: float64(a.reached) / float64(a.matched), MeanHistoricalRate: a.rateSum / float64(a.matched)}
		for id := range a.strat {
			v.Strategies = append(v.Strategies, id)
		}
		sort.Strings(v.Strategies)
		k.g.Historical = append(k.g.Historical, v)
	}
	for _, g := range out {
		sort.Slice(g.Historical, func(i, j int) bool { return g.Historical[i].ArtifactSHA256 < g.Historical[j].ArtifactSHA256 })
		if len(g.Historical) == 0 {
			g.Historical = []diMomentumOutcomeHistoricalView{}
			g.HistoricalStatus = "unavailable: no event has a determinate excursion, a known stop result and a matching frozen historical binding"
		} else {
			g.HistoricalStatus = "available"
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Profile != b.Profile {
			return a.Profile < b.Profile
		}
		if a.DefinitionDigest != b.DefinitionDigest {
			return a.DefinitionDigest < b.DefinitionDigest
		}
		if (a.Policy == nil) != (b.Policy == nil) {
			return a.Policy != nil
		}
		if a.Policy == nil {
			return false
		}
		if a.Policy.HorizonBars != b.Policy.HorizonBars {
			return a.Policy.HorizonBars < b.Policy.HorizonBars
		}
		if a.Policy.PullbackATR != b.Policy.PullbackATR {
			return a.Policy.PullbackATR < b.Policy.PullbackATR
		}
		return a.Policy.RuleVersion < b.Policy.RuleVersion
	})
	return out
}

func (ss *StatusServer) diMomentumOutcomeRowBudget() int {
	if ss.diMomentumOutcomeMaxRows > 0 {
		return ss.diMomentumOutcomeMaxRows
	}
	return diMomentumOutcomeReportMaxRows
}

func (ss *StatusServer) handleAPIDIMomentumOutcomes(w http.ResponseWriter, r *http.Request) {
	if ss.rejectIfDraining(w) {
		return
	}
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if strings.TrimSpace(ss.statusToken) == "" {
		writeJSONError(w, http.StatusForbidden, "the outcome report needs a configured status_token")
		return
	}
	if !ss.diMomentumReachAllowed(r) {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	ss.strategiesMu.RLock()
	policy := ss.diMomentumOutcome
	ss.strategiesMu.RUnlock()
	if policy == nil {
		writeJSONError(w, http.StatusNotFound, "di_momentum_outcome is not configured")
		return
	}
	if ss.stateDB == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "database not available")
		return
	}
	vals := r.URL.Query()[uiPartitionQueryKey]
	if len(vals) != 1 || strings.TrimSpace(vals[0]) == "" {
		writeJSONError(w, http.StatusBadRequest, "exactly one partition is required: live, paper or paper:<source id>")
		return
	}
	filter, ok := ss.uiPartitionParam(w, r)
	if !ok {
		return
	}
	if filter.All {
		writeJSONError(w, http.StatusBadRequest, "exactly one partition is required")
		return
	}
	window := policy.RetentionDays
	if raw, present := r.URL.Query()["window_days"]; present {
		if len(raw) != 1 {
			writeJSONError(w, http.StatusBadRequest, "window_days must be given once")
			return
		}
		n, err := strconv.Atoi(raw[0])
		if err != nil || n < 1 || n > policy.RetentionDays {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("window_days must be an integer in [1, %d]", policy.RetentionDays))
			return
		}
		window = n
	}
	now := time.Now().UTC()
	if ss.now != nil {
		now = ss.now().UTC()
	}
	since := now.Add(-time.Duration(window) * 24 * time.Hour)
	ids := ss.partitionStrategyIDs(filter.Partition)
	ctx, cancel := context.WithTimeout(r.Context(), diMomentumOutcomeReportDeadline)
	defer cancel()
	rows, err := ss.stateDB.ReadDIMomentumOutcomePartition(ctx, filter.Partition, ids, since, ss.diMomentumOutcomeRowBudget())
	if err != nil {
		writeJSONError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	writeJSON(w, diMomentumOutcomeReport{
		Partition: filter.Partition.String(), WindowDays: window, Since: since.Format(time.RFC3339), GeneratedAt: now.Format(time.RFC3339),
		Groups: diMomentumOutcomeAggregate(rows),
		Notes: []string{
			"Observations only: no forecast, target price or stop advice.",
			"A stop is reached when a verified closed candle touches the recorded trigger price; this is a price touch, never a fill.",
			"Live anchors are state changes of an open position; historical rates come from random anchors of the offline study.",
		},
	})
}
