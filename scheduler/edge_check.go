package main

import (
	"fmt"
	"hash/fnv"
	"math"
	"math/rand/v2"
	"sort"
	"strings"
	"time"
)

const (
	edgeCheckContractVersion    = 1
	edgeCheckMinPositions       = 30
	edgeCheckMinCloseDays       = 10
	edgeCheckMaxExclusionShare  = 0.10
	edgeCheckCandidateCap       = 500
	edgeCheckReplicates         = 10000
	edgeCheckAlpha              = 0.05
	edgeCheckMaxThresholdBps    = 200
	edgeCheckReadRowBudget      = 400000
	edgeCheckReadDeadline       = 15 * time.Second
	edgeCheckIntervalLowerShare = 0.025
	edgeCheckIntervalUpperShare = 0.975

	edgeVerdictBelow        = "below_threshold"
	edgeVerdictAbove        = "above_threshold"
	edgeVerdictInconclusive = "inconclusive"
	edgeVerdictIncomplete   = "evidence_incomplete"
	edgeVerdictNotEnough    = "not_enough_data"
	edgeVerdictUnsupported  = "unsupported"

	edgeExcludeSynthetic    = "synthetic_close"
	edgeExcludeUnsupported  = "unsupported_instrument"
	edgeExcludeMissingClose = "missing_close_fill"
	edgeExcludeInvalidFills = "invalid_fill_evidence"
	edgeExcludeNoDiag       = "missing_diagnostics"
	edgeExcludeDupDiag      = "duplicate_diagnostics"
	edgeExcludeManual       = "manual_entry"
	edgeExcludeProvisional  = "provisional_fees"
	edgeExcludeModeledRecon = "modeled_reconciliation"
	edgeExcludeUnits        = "invalid_economic_units"

	edgeReasonUnsupportedType    = "unsupported_strategy_type"
	edgeReasonShortPositions     = "eligible_positions_below_floor"
	edgeReasonShortDays          = "close_days_below_floor"
	edgeReasonExclusionShare     = "exclusion_share_above_limit"
	edgeReasonUnresolvedClose    = "unresolved_close_membership"
	edgeReasonUnresolvedBooked   = "unresolved_booked_amounts"
	edgeReasonDegenerate         = "degenerate_day_evidence"
	edgeReasonNonFinite          = "non_finite_day_evidence"
	edgeReasonNotSignificant     = "not_significant_after_adjustment"
	edgeCoverageNoDiagTable      = "diagnostics_table_missing"
	edgeCoverageCapped           = "older_candidates_omitted"
	edgeCoverageOpen             = "open_or_partial_positions"
	edgeCoverageKeylessClose     = "keyless_close_in_window"
	edgeCoverageUntimedClose     = "close_without_time"
	edgeCoverageClosureConflict  = "conflicting_closure_evidence"
	edgeCoverageUnboundFunding   = "unbound_funding"
	edgeCoverageFeeCorrections   = "unresolved_fee_corrections"
	edgeCoverageOtherRows        = "unreconciled_booked_rows"
	edgeCoverageUnreadable       = "unreadable_booked_amounts"
	edgeCoverageFeeSplit         = "fee_split_unknown"
	edgeCoverageFundingUnproven  = "funding_coverage_unproven"
	edgeCoverageFundingNotBooked = "venue_funding_not_booked"
	edgeCoverageExcluded         = "excluded_positions"

	edgeFundingBindingPaper = "paper_funding_exposure"
	edgeFundingBindingQuote = "quote_owner_ledger"
	edgeQuoteFundingSuffix  = "(quote owner)"

	edgeSeedMix uint64 = 0x9e3779b97f4a7c15
)

var edgeExclusionOrder = []string{
	edgeExcludeSynthetic,
	edgeExcludeUnsupported,
	edgeExcludeMissingClose,
	edgeExcludeInvalidFills,
	edgeExcludeNoDiag,
	edgeExcludeDupDiag,
	edgeExcludeManual,
	edgeExcludeProvisional,
	edgeExcludeModeledRecon,
	edgeExcludeUnits,
}

var edgeVerdictRank = map[string]int{
	edgeVerdictBelow:        0,
	edgeVerdictInconclusive: 1,
	edgeVerdictAbove:        2,
	edgeVerdictIncomplete:   3,
	edgeVerdictNotEnough:    4,
	edgeVerdictUnsupported:  5,
}

var edgeCheckNotes = []string{
	"return is booked net divided by verified opening notional, in basis points; fill prices already include execution slippage",
	"probabilities and the interval come from a whole-day bootstrap that assumes independent UTC close-day clusters; they are approximate",
	"the verdict applies to the selected historical cohort; a new threshold or time window defines a new analysis",
	"adjusted values use Benjamini-Yekutieli at 0.05 across both directions for every tested strategy in this partition",
	"the verdict describes booked evidence; unbooked or unproven venue funding is reported as coverage",
	"this report changes nothing; use the existing strategy controls to pause position increases",
}

type edgeQuery struct {
	MinEdgeBps int
	Since      time.Time
}

type edgeRule struct {
	ContractVersion     int        `json:"contract_version"`
	MinEdgeBps          int        `json:"min_edge_bps"`
	Since               *time.Time `json:"since"`
	ReturnBasis         string     `json:"return_basis"`
	MinEligible         int        `json:"min_eligible_positions"`
	MinCloseDays        int        `json:"min_close_days"`
	MaxExclusionShare   float64    `json:"max_exclusion_share"`
	CandidateCap        int        `json:"candidate_cap"`
	Cluster             string     `json:"cluster"`
	Estimator           string     `json:"estimator"`
	Replicates          int        `json:"bootstrap_replicates"`
	Tails               string     `json:"tails"`
	Interval            string     `json:"interval"`
	Correction          string     `json:"correction"`
	Alpha               float64    `json:"alpha"`
	SeedBasis           string     `json:"seed_basis"`
	ExclusionsBasis     string     `json:"exclusion_share_basis"`
	VerdictOrder        []string   `json:"verdict_order"`
	ExclusionReasonKeys []string   `json:"exclusion_reasons"`
	Notes               []string   `json:"notes"`
}

func newEdgeRule(q edgeQuery) edgeRule {
	r := edgeRule{
		ContractVersion:     edgeCheckContractVersion,
		MinEdgeBps:          q.MinEdgeBps,
		ReturnBasis:         "10000 x booked net / verified opening notional",
		MinEligible:         edgeCheckMinPositions,
		MinCloseDays:        edgeCheckMinCloseDays,
		MaxExclusionShare:   edgeCheckMaxExclusionShare,
		CandidateCap:        edgeCheckCandidateCap,
		Cluster:             "utc_close_day",
		Estimator:           "position_weighted_mean",
		Replicates:          edgeCheckReplicates,
		Tails:               "null_centered_with_equality_plus_one",
		Interval:            "percentile_95_descriptive",
		Correction:          "benjamini_yekutieli",
		Alpha:               edgeCheckAlpha,
		SeedBasis:           "fnv1a64(partition, strategy_id)",
		ExclusionsBasis:     "excluded terminal candidates / (eligible positions + excluded terminal candidates)",
		VerdictOrder:        []string{edgeVerdictUnsupported, edgeVerdictNotEnough, edgeVerdictIncomplete, edgeVerdictInconclusive, edgeVerdictBelow, edgeVerdictAbove},
		ExclusionReasonKeys: edgeExclusionOrder,
		Notes:               edgeCheckNotes,
	}
	if !q.Since.IsZero() {
		s := q.Since
		r.Since = &s
	}
	return r
}

type edgeShortfall struct {
	Metric string `json:"metric"`
	Have   int    `json:"have"`
	Need   int    `json:"need"`
}

type edgeUnresolvedCloses struct {
	KeylessCloseFills  int `json:"keyless_close_fills"`
	KeylessDiagnostics int `json:"keyless_diagnostics"`
	Untimed            int `json:"untimed_closes"`
	Conflicting        int `json:"conflicting_closures"`
}

func (u edgeUnresolvedCloses) total() int {
	return u.KeylessCloseFills + u.KeylessDiagnostics + u.Untimed + u.Conflicting
}

type edgeSample struct {
	EligiblePositions   int                  `json:"eligible_positions"`
	CloseDays           int                  `json:"close_days"`
	TerminalCandidates  int                  `json:"terminal_candidates"`
	CandidatesInWindow  int                  `json:"candidates_in_window"`
	OmittedOlder        int                  `json:"omitted_older_candidates"`
	Capped              bool                 `json:"capped"`
	CutoffClose         *time.Time           `json:"cutoff_close"`
	ExcludedTerminal    int                  `json:"excluded_terminal_candidates"`
	ExclusionShare      float64              `json:"exclusion_share"`
	Exclusions          map[string]int       `json:"exclusions"`
	OpenOrPartial       int                  `json:"open_or_partial"`
	UnresolvedCloses    edgeUnresolvedCloses `json:"unresolved_closes"`
	FirstClose          *time.Time           `json:"first_close"`
	LastClose           *time.Time           `json:"last_close"`
	FundingUnprovenRows int                  `json:"funding_coverage_unproven_positions"`
}

type edgeStats struct {
	MeanBps    float64 `json:"mean_bps"`
	CILowBps   float64 `json:"ci_low_bps"`
	CIHighBps  float64 `json:"ci_high_bps"`
	PBelow     float64 `json:"p_below"`
	PAbove     float64 `json:"p_above"`
	QBelow     float64 `json:"q_below"`
	QAbove     float64 `json:"q_above"`
	Replicates int     `json:"replicates"`
	Seed       string  `json:"seed"`
}

type edgeBooked struct {
	NetUSD                float64        `json:"net_usd"`
	MeanNetUSD            *float64       `json:"mean_net_usd"`
	MeanReturnBps         *float64       `json:"mean_return_bps"`
	OpeningNotionalUSD    float64        `json:"opening_notional_usd"`
	OpeningFeesUSD        float64        `json:"opening_fees_usd"`
	ClosingFeesUSD        float64        `json:"closing_fees_usd"`
	BoundFundingUSD       float64        `json:"bound_funding_usd"`
	FeeSplitUnknown       int            `json:"fee_split_unknown_positions"`
	Wins                  int            `json:"wins"`
	WinRate               *float64       `json:"win_rate"`
	FeeSources            map[string]int `json:"fee_sources"`
	BoundFundingRows      int            `json:"bound_funding_rows"`
	ScaleInPositions      int            `json:"scale_in_positions"`
	CloseResiduePositions int            `json:"final_close_quantity_differs_positions"`
}

type edgeAudit struct {
	FundingLowerBound      *time.Time `json:"funding_lower_bound"`
	FundingLowerBoundOpen  bool       `json:"funding_lower_bound_open"`
	FundingUpperBound      *time.Time `json:"funding_upper_bound"`
	CloseWindowStart       *time.Time `json:"close_window_start"`
	EligibleNet            float64    `json:"eligible_net"`
	ExcludedNet            float64    `json:"excluded_net"`
	OutsideSampleNet       float64    `json:"outside_sample_net"`
	UnboundFunding         float64    `json:"unbound_funding"`
	FeeCorrections         float64    `json:"fee_corrections"`
	OtherUnreconciled      float64    `json:"other_unreconciled"`
	UnresolvedNet          float64    `json:"unresolved_net"`
	AuditedNet             *float64   `json:"audited_net"`
	EligibleRows           int        `json:"eligible_rows"`
	ExcludedRows           int        `json:"excluded_rows"`
	OutsideSampleRows      int        `json:"outside_sample_rows"`
	UnboundFundingRows     int        `json:"unbound_funding_rows"`
	FeeCorrectionRows      int        `json:"fee_correction_rows"`
	OtherUnreconciledRows  int        `json:"other_unreconciled_rows"`
	UnreadableRows         int        `json:"unreadable_rows"`
	MaterialUnresolvedRows int        `json:"material_unresolved_rows"`
	AuditedRows            int        `json:"audited_rows"`
}

type edgeStrategyResult struct {
	StrategyID        string          `json:"strategy_id"`
	Type              string          `json:"type"`
	Platform          string          `json:"platform"`
	Paused            bool            `json:"paused"`
	RegistryEdgeLabel string          `json:"registry_edge_label"`
	RegistryEdgeRefs  []string        `json:"registry_edge_refs"`
	AllowNoEdge       bool            `json:"allow_no_edge"`
	FundingWriter     string          `json:"funding_writer"`
	Verdict           string          `json:"verdict"`
	VerdictReasons    []string        `json:"verdict_reasons"`
	Shortfalls        []edgeShortfall `json:"shortfalls"`
	CoverageReasons   []string        `json:"coverage_reasons"`
	Sample            *edgeSample     `json:"sample"`
	Stats             *edgeStats      `json:"stats"`
	Booked            *edgeBooked     `json:"booked"`
	Audit             *edgeAudit      `json:"audit"`

	days []edgeDay
	seed uint64
}

type edgePartitionResult struct {
	Partition           string               `json:"partition"`
	Scope               string               `json:"scope"`
	SourceRole          string               `json:"source_role"`
	Rule                edgeRule             `json:"rule"`
	FamilySize          int                  `json:"family_size"`
	TestedStrategyCount int                  `json:"tested_strategy_count"`
	DiagnosticsTable    bool                 `json:"diagnostics_table"`
	Strategies          []edgeStrategyResult `json:"strategies"`
}

type edgeDay struct {
	Day string
	Sum float64
	N   int
}

type edgeKeyEvidence struct {
	pid         string
	fills       []Trade
	unsupported []Trade
	funding     []Trade
	diags       []TradeDiagnosticsRow
	book        bool
}

type edgeCandidate struct {
	ev     *edgeKeyEvidence
	closed time.Time
}

func edgeFundingBinding(t Trade) string {
	if t.PositionID == "" {
		return ""
	}
	if strings.HasPrefix(t.ExchangeOrderID, paperFundingOrderIDPrefix) {
		return edgeFundingBindingPaper
	}
	if strings.HasSuffix(strings.TrimSpace(t.Details), edgeQuoteFundingSuffix) {
		return edgeFundingBindingQuote
	}
	return ""
}

func edgeSeed(partition, strategyID string) uint64 {
	h := fnv.New64a()
	h.Write([]byte("edge-check\x00" + partition + "\x00" + strategyID))
	return h.Sum64()
}

func edgeMaxDiagClose(diags []TradeDiagnosticsRow) time.Time {
	var out time.Time
	for _, d := range diags {
		if d.ClosedAt.After(out) {
			out = d.ClosedAt
		}
	}
	return out
}

func edgeAllRows(ev *edgeKeyEvidence) []Trade {
	all := append(append([]Trade(nil), ev.fills...), ev.unsupported...)
	sort.SliceStable(all, func(i, j int) bool { return attributionLess(all[i], all[j]) })
	return all
}

type edgeAccumulator struct {
	audit    *edgeAudit
	sumAudit float64
}

func (a *edgeAccumulator) row(bucket string, t Trade) {
	d := tradeLedgerDelta(t)
	a.audit.AuditedRows++
	finite := attributionFinite(d)
	if !finite {
		a.audit.UnreadableRows++
	}
	unresolved := bucket == "funding" || bucket == "correction" || bucket == "other"
	if unresolved && (!finite || d != 0) {
		a.audit.MaterialUnresolvedRows++
	}
	switch bucket {
	case "eligible":
		a.audit.EligibleRows++
	case "excluded":
		a.audit.ExcludedRows++
	case "outside":
		a.audit.OutsideSampleRows++
	case "funding":
		a.audit.UnboundFundingRows++
	case "correction":
		a.audit.FeeCorrectionRows++
	case "other":
		a.audit.OtherUnreconciledRows++
	}
	if !finite {
		return
	}
	a.sumAudit += d
	switch bucket {
	case "eligible":
		a.audit.EligibleNet += d
	case "excluded":
		a.audit.ExcludedNet += d
	case "outside":
		a.audit.OutsideSampleNet += d
	case "funding":
		a.audit.UnboundFunding += d
	case "correction":
		a.audit.FeeCorrections += d
	case "other":
		a.audit.OtherUnreconciled += d
	}
}

type edgeEligibility struct {
	reason   string
	net      float64
	notional float64
	openFees float64
	closeFee float64
	legacy   bool
	scaleIn  bool
	residue  bool
	funding  int
	fundSum  float64
	closedAt time.Time
	sources  map[string]int
}

func edgeClassifyCandidate(ev *edgeKeyEvidence, trustedFunding []Trade) edgeEligibility {
	out := edgeEligibility{}
	for _, d := range ev.diags {
		if diagExcludedReason(d.CloseReason) {
			out.reason = edgeExcludeSynthetic
			return out
		}
	}
	if len(ev.unsupported) > 0 {
		out.reason = edgeExcludeUnsupported
		return out
	}
	if len(ev.fills) == 0 {
		out.reason = edgeExcludeMissingClose
		return out
	}
	fills := append([]Trade(nil), ev.fills...)
	sort.SliceStable(fills, func(i, j int) bool { return attributionLess(fills[i], fills[j]) })
	fv := analyzeAttributionFills(fills)
	if fv.problem != "" {
		out.reason = edgeExcludeInvalidFills
		return out
	}
	residue := len(ev.diags) == 1 && fv.finalIsClose && (fv.remaining > fv.tol || fv.finalOverClose)
	if fv.closes == 0 || (fv.remaining > fv.tol && !residue) {
		out.reason = edgeExcludeMissingClose
		return out
	}
	if fv.finalOverClose && !residue {
		out.reason = edgeExcludeInvalidFills
		return out
	}
	switch len(ev.diags) {
	case 0:
		out.reason = edgeExcludeNoDiag
		return out
	case 1:
	default:
		out.reason = edgeExcludeDupDiag
		return out
	}
	if d := ev.diags[0]; d.Symbol != fv.symbol || d.Side != fv.side {
		out.reason = edgeExcludeInvalidFills
		return out
	}
	provisional, modeled := false, false
	for _, t := range fills {
		if !t.IsClose && t.Manual {
			out.reason = edgeExcludeManual
			return out
		}
		if t.FeeSource == FeeSourceUserFillsPending {
			provisional = true
		}
		if t.FeeSource == FeeSourceReconcileAdjustment {
			modeled = true
		}
	}
	if provisional {
		out.reason = edgeExcludeProvisional
		return out
	}
	if modeled {
		out.reason = edgeExcludeModeledRecon
		return out
	}
	instrument := attributionInstrument(fv.opens)
	econ, ok := attributionEconomicQuantities(instrument, fills)
	if !ok {
		out.reason = edgeExcludeUnits
		return out
	}
	out.sources = map[string]int{}
	for i, t := range fills {
		out.net += tradeLedgerDelta(t)
		src := t.FeeSource
		if src == "" {
			src = attributionUnknownLabel
		}
		out.sources[src]++
		if t.IsClose {
			if t.PnLGross {
				out.closeFee += t.ExchangeFee
			} else {
				out.legacy = true
			}
			continue
		}
		out.notional += econ[i] * t.Price
		out.openFees += t.ExchangeFee
		if t.TradeType == scaleInTradeType {
			out.scaleIn = true
		}
	}
	if len(fv.opens) > 1 {
		out.scaleIn = true
	}
	for _, f := range trustedFunding {
		d := tradeLedgerDelta(f)
		out.net += d
		out.fundSum += d
		out.funding++
	}
	if !attributionFinite(out.net) || !attributionFinite(out.notional) || !(out.notional > 0) || !attributionFinite(out.openFees) || !attributionFinite(out.closeFee) {
		out.reason = edgeExcludeUnits
		return out
	}
	out.residue = residue
	out.closedAt = fv.lastClose
	return out
}

func edgeStrategyShell(sc StrategyConfig) edgeStrategyResult {
	res := edgeStrategyResult{
		StrategyID:       sc.ID,
		Type:             sc.Type,
		Platform:         sc.Platform,
		Paused:           sc.Paused,
		AllowNoEdge:      sc.AllowNoEdge != nil && *sc.AllowNoEdge,
		FundingWriter:    fundingWriterFor(sc),
		RegistryEdgeRefs: []string{},
		VerdictReasons:   []string{},
		Shortfalls:       []edgeShortfall{},
		CoverageReasons:  []string{},
	}
	for _, ref := range noEdgeReferences(sc) {
		res.RegistryEdgeLabel = edgeStatusNoEdge
		res.RegistryEdgeRefs = append(res.RegistryEdgeRefs, ref.String())
	}
	return res
}

type edgeStrategyRows struct {
	keys        map[string]*edgeKeyEvidence
	funding     []Trade
	corrections []Trade
	keyless     []Trade
	keylessDiag []TradeDiagnosticsRow
}

func edgeGroupRows(read *attributionFileRead, ids map[string]bool) map[string]*edgeStrategyRows {
	out := map[string]*edgeStrategyRows{}
	get := func(id string) *edgeStrategyRows {
		r := out[id]
		if r == nil {
			r = &edgeStrategyRows{keys: map[string]*edgeKeyEvidence{}}
			out[id] = r
		}
		return r
	}
	key := func(r *edgeStrategyRows, pid string) *edgeKeyEvidence {
		ev := r.keys[pid]
		if ev == nil {
			ev = &edgeKeyEvidence{pid: pid}
			r.keys[pid] = ev
		}
		return ev
	}
	if read == nil {
		return out
	}
	for _, t := range read.Trades {
		if !ids[t.StrategyID] {
			continue
		}
		r := get(t.StrategyID)
		switch {
		case t.TradeType == quoteFeeAdjustmentType:
			r.corrections = append(r.corrections, t)
		case t.TradeType == TradeTypeFunding:
			r.funding = append(r.funding, t)
		case t.PositionID == "":
			r.keyless = append(r.keyless, t)
		case attributionFillRole(t) == "unsupported":
			ev := key(r, t.PositionID)
			ev.unsupported = append(ev.unsupported, t)
		default:
			ev := key(r, t.PositionID)
			ev.fills = append(ev.fills, t)
		}
	}
	for _, d := range read.Diagnostics {
		if !ids[d.StrategyID] {
			continue
		}
		r := get(d.StrategyID)
		if d.PositionID == "" {
			r.keylessDiag = append(r.keylessDiag, d)
			continue
		}
		ev := key(r, d.PositionID)
		ev.diags = append(ev.diags, d)
	}
	for _, b := range read.Book {
		if !ids[b.StrategyID] || b.PositionID == "" || b.Quantity == 0 {
			continue
		}
		key(get(b.StrategyID), b.PositionID).book = true
	}
	return out
}

func edgeAddUnique(list []string, set map[string]bool, v string) []string {
	if set[v] {
		return list
	}
	set[v] = true
	return append(list, v)
}

func computeEdgeStrategy(partition string, sc StrategyConfig, rows *edgeStrategyRows, diagTable bool, q edgeQuery) edgeStrategyResult {
	res := edgeStrategyShell(sc)
	if sc.Type == "options" || sc.Type == "manual" {
		res.Verdict = edgeVerdictUnsupported
		res.VerdictReasons = []string{edgeReasonUnsupportedType}
		return res
	}
	if rows == nil {
		rows = &edgeStrategyRows{keys: map[string]*edgeKeyEvidence{}}
	}
	sample := &edgeSample{Exclusions: map[string]int{}}
	for _, r := range edgeExclusionOrder {
		sample.Exclusions[r] = 0
	}
	audit := &edgeAudit{}
	booked := &edgeBooked{FeeSources: map[string]int{}}
	res.Sample, res.Audit, res.Booked = sample, audit, booked
	coverage := map[string]bool{}
	addCoverage := func(v string) { res.CoverageReasons = edgeAddUnique(res.CoverageReasons, coverage, v) }
	if !diagTable {
		addCoverage(edgeCoverageNoDiagTable)
	}

	pids := make([]string, 0, len(rows.keys))
	for pid := range rows.keys {
		pids = append(pids, pid)
	}
	sort.Strings(pids)
	var terminal []edgeCandidate
	var conflicts []time.Time
	for _, pid := range pids {
		ev := rows.keys[pid]
		all := edgeAllRows(ev)
		fv := analyzeAttributionFills(all)
		hasDiag := len(ev.diags) > 0
		switch {
		case ev.book && hasDiag:
			conflicts = append(conflicts, edgeMaxDiagClose(ev.diags))
		case ev.book:
			sample.OpenOrPartial++
		case hasDiag:
			at := edgeMaxDiagClose(ev.diags)
			if fv.closes > 0 {
				at = fv.lastClose
			}
			terminal = append(terminal, edgeCandidate{ev: ev, closed: at})
		case len(all) == 0:
		case fv.closes == 0 || fv.remaining > fv.tol:
			sample.OpenOrPartial++
		default:
			terminal = append(terminal, edgeCandidate{ev: ev, closed: fv.lastClose})
		}
	}
	if sample.OpenOrPartial > 0 {
		addCoverage(edgeCoverageOpen)
	}

	var inWindow []edgeCandidate
	for _, c := range terminal {
		if c.closed.IsZero() {
			sample.UnresolvedCloses.Untimed++
			continue
		}
		if !q.Since.IsZero() && c.closed.Before(q.Since) {
			continue
		}
		inWindow = append(inWindow, c)
	}
	sort.SliceStable(inWindow, func(i, j int) bool {
		if !inWindow[i].closed.Equal(inWindow[j].closed) {
			return inWindow[i].closed.After(inWindow[j].closed)
		}
		return inWindow[i].ev.pid < inWindow[j].ev.pid
	})
	sample.CandidatesInWindow = len(inWindow)
	retained := inWindow
	var closeStart time.Time
	if !q.Since.IsZero() {
		closeStart = q.Since
	}
	if len(inWindow) > edgeCheckCandidateCap {
		retained = inWindow[:edgeCheckCandidateCap]
		sample.Capped = true
		sample.OmittedOlder = len(inWindow) - edgeCheckCandidateCap
		cut := retained[len(retained)-1].closed
		sample.CutoffClose = &cut
		closeStart = cut
		addCoverage(edgeCoverageCapped)
	}
	sample.TerminalCandidates = len(retained)
	if !closeStart.IsZero() {
		cs := closeStart
		audit.CloseWindowStart = &cs
	}
	inCloseWindow := func(at time.Time) bool {
		return at.IsZero() || closeStart.IsZero() || !at.Before(closeStart)
	}
	for _, at := range conflicts {
		if inCloseWindow(at) {
			sample.UnresolvedCloses.Conflicting++
		}
	}

	retainedSet := map[string]bool{}
	lowerOpen := false
	var lower, upper time.Time
	for _, c := range retained {
		retainedSet[c.ev.pid] = true
		var firstOpen time.Time
		for _, t := range edgeAllRows(c.ev) {
			if !t.IsClose && !t.Timestamp.IsZero() && (firstOpen.IsZero() || t.Timestamp.Before(firstOpen)) {
				firstOpen = t.Timestamp
			}
		}
		if firstOpen.IsZero() {
			lowerOpen = true
		} else if lower.IsZero() || firstOpen.Before(lower) {
			lower = firstOpen
		}
		if c.closed.After(upper) {
			upper = c.closed
		}
	}
	haveRetained := len(retained) > 0
	if haveRetained {
		u := upper
		audit.FundingUpperBound = &u
		if lowerOpen {
			audit.FundingLowerBoundOpen = true
		} else {
			l := lower
			audit.FundingLowerBound = &l
		}
	}
	inFundingWindow := func(at time.Time) bool {
		if !haveRetained {
			return false
		}
		if at.IsZero() {
			return true
		}
		return (lowerOpen || !at.Before(lower)) && !at.After(upper)
	}
	atOrAfterLower := func(at time.Time) bool {
		if !haveRetained {
			return false
		}
		return at.IsZero() || lowerOpen || !at.Before(lower)
	}

	acc := &edgeAccumulator{audit: audit}
	trusted := map[string][]Trade{}
	for _, f := range rows.funding {
		if retainedSet[f.PositionID] {
			if edgeFundingBinding(f) != "" {
				trusted[f.PositionID] = append(trusted[f.PositionID], f)
			} else {
				acc.row("funding", f)
			}
			continue
		}
		if !inFundingWindow(f.Timestamp) {
			continue
		}
		if edgeFundingBinding(f) != "" {
			acc.row("outside", f)
		} else {
			acc.row("funding", f)
		}
	}
	for _, t := range rows.corrections {
		if atOrAfterLower(t.Timestamp) {
			acc.row("correction", t)
		}
	}
	for _, t := range rows.keyless {
		closeIn := t.IsClose && inCloseWindow(t.Timestamp)
		if closeIn {
			sample.UnresolvedCloses.KeylessCloseFills++
		}
		if closeIn || inFundingWindow(t.Timestamp) {
			acc.row("other", t)
		}
	}
	for _, d := range rows.keylessDiag {
		if inCloseWindow(d.ClosedAt) {
			sample.UnresolvedCloses.KeylessDiagnostics++
		}
	}

	dayIndex := map[string]int{}
	var first, last time.Time
	fundingUnproven := 0
	for _, c := range retained {
		el := edgeClassifyCandidate(c.ev, trusted[c.ev.pid])
		bucket := "eligible"
		if el.reason != "" {
			bucket = "excluded"
			sample.Exclusions[el.reason]++
			sample.ExcludedTerminal++
		}
		for _, t := range c.ev.fills {
			acc.row(bucket, t)
		}
		for _, t := range c.ev.unsupported {
			acc.row(bucket, t)
		}
		for _, t := range trusted[c.ev.pid] {
			acc.row(bucket, t)
		}
		if el.reason != "" {
			continue
		}
		sample.EligiblePositions++
		booked.NetUSD += el.net
		booked.OpeningNotionalUSD += el.notional
		booked.OpeningFeesUSD += el.openFees
		booked.ClosingFeesUSD += el.closeFee
		booked.BoundFundingUSD += el.fundSum
		booked.BoundFundingRows += el.funding
		if el.legacy {
			booked.FeeSplitUnknown++
		}
		if el.scaleIn {
			booked.ScaleInPositions++
		}
		if el.residue {
			booked.CloseResiduePositions++
		}
		if el.net > 0 {
			booked.Wins++
		}
		for k, v := range el.sources {
			booked.FeeSources[k] += v
		}
		if sc.Type == "perps" && res.FundingWriter != attributionFundingWriterNone {
			fundingUnproven++
		}
		ret := 10000 * el.net / el.notional
		day := el.closedAt.UTC().Format("2006-01-02")
		i, ok := dayIndex[day]
		if !ok {
			i = len(res.days)
			dayIndex[day] = i
			res.days = append(res.days, edgeDay{Day: day})
		}
		res.days[i].Sum += ret
		res.days[i].N++
		if first.IsZero() || el.closedAt.Before(first) {
			first = el.closedAt
		}
		if el.closedAt.After(last) {
			last = el.closedAt
		}
	}
	sort.Slice(res.days, func(i, j int) bool { return res.days[i].Day < res.days[j].Day })
	sample.CloseDays = len(res.days)
	sample.FundingUnprovenRows = fundingUnproven
	if !first.IsZero() {
		f, l := first, last
		sample.FirstClose, sample.LastClose = &f, &l
	}
	denom := sample.EligiblePositions + sample.ExcludedTerminal
	if denom > 0 {
		sample.ExclusionShare = float64(sample.ExcludedTerminal) / float64(denom)
	}
	if sample.EligiblePositions > 0 {
		n := float64(sample.EligiblePositions)
		mean := booked.NetUSD / n
		booked.MeanNetUSD = &mean
		wr := float64(booked.Wins) / n
		booked.WinRate = &wr
		total, count := 0.0, 0
		for _, d := range res.days {
			total += d.Sum
			count += d.N
		}
		m := total / float64(count)
		booked.MeanReturnBps = &m
	}
	audit.UnresolvedNet = audit.UnboundFunding + audit.FeeCorrections + audit.OtherUnreconciled
	if audit.UnreadableRows == 0 {
		v := acc.sumAudit
		audit.AuditedNet = &v
	}

	if sample.ExcludedTerminal > 0 {
		addCoverage(edgeCoverageExcluded)
	}
	if sample.UnresolvedCloses.KeylessCloseFills+sample.UnresolvedCloses.KeylessDiagnostics > 0 {
		addCoverage(edgeCoverageKeylessClose)
	}
	if sample.UnresolvedCloses.Untimed > 0 {
		addCoverage(edgeCoverageUntimedClose)
	}
	if sample.UnresolvedCloses.Conflicting > 0 {
		addCoverage(edgeCoverageClosureConflict)
	}
	if audit.UnboundFundingRows > 0 {
		addCoverage(edgeCoverageUnboundFunding)
	}
	if audit.FeeCorrectionRows > 0 {
		addCoverage(edgeCoverageFeeCorrections)
	}
	if audit.OtherUnreconciledRows > 0 {
		addCoverage(edgeCoverageOtherRows)
	}
	if audit.UnreadableRows > 0 {
		addCoverage(edgeCoverageUnreadable)
	}
	if booked.FeeSplitUnknown > 0 {
		addCoverage(edgeCoverageFeeSplit)
	}
	if sc.Type == "perps" {
		if res.FundingWriter == attributionFundingWriterNone {
			addCoverage(edgeCoverageFundingNotBooked)
		} else if fundingUnproven > 0 {
			addCoverage(edgeCoverageFundingUnproven)
		}
	}

	if sample.EligiblePositions < edgeCheckMinPositions {
		res.Shortfalls = append(res.Shortfalls, edgeShortfall{Metric: "eligible_positions", Have: sample.EligiblePositions, Need: edgeCheckMinPositions})
		res.VerdictReasons = append(res.VerdictReasons, edgeReasonShortPositions)
	}
	if sample.CloseDays < edgeCheckMinCloseDays {
		res.Shortfalls = append(res.Shortfalls, edgeShortfall{Metric: "close_days", Have: sample.CloseDays, Need: edgeCheckMinCloseDays})
		res.VerdictReasons = append(res.VerdictReasons, edgeReasonShortDays)
	}
	if len(res.Shortfalls) > 0 {
		res.Verdict = edgeVerdictNotEnough
		return res
	}
	if sample.ExclusionShare > edgeCheckMaxExclusionShare {
		res.VerdictReasons = append(res.VerdictReasons, edgeReasonExclusionShare)
	}
	if sample.UnresolvedCloses.total() > 0 {
		res.VerdictReasons = append(res.VerdictReasons, edgeReasonUnresolvedClose)
	}
	if audit.MaterialUnresolvedRows > 0 {
		res.VerdictReasons = append(res.VerdictReasons, edgeReasonUnresolvedBooked)
	}
	if len(res.VerdictReasons) > 0 {
		res.Verdict = edgeVerdictIncomplete
		return res
	}
	if reason := edgeDayEvidenceProblem(res.days); reason != "" {
		res.Verdict = edgeVerdictInconclusive
		res.VerdictReasons = []string{reason}
		return res
	}
	res.seed = edgeSeed(partition, sc.ID)
	return res
}

func edgeDayEvidenceProblem(days []edgeDay) string {
	if len(days) == 0 {
		return edgeReasonDegenerate
	}
	lo, hi := math.Inf(1), math.Inf(-1)
	for _, d := range days {
		if !attributionFinite(d.Sum) || d.N <= 0 {
			return edgeReasonNonFinite
		}
		mean := d.Sum / float64(d.N)
		if !attributionFinite(mean) {
			return edgeReasonNonFinite
		}
		lo = math.Min(lo, mean)
		hi = math.Max(hi, mean)
	}
	if attributionClose(lo, hi) {
		return edgeReasonDegenerate
	}
	return ""
}

func edgeQuantile(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return math.NaN()
	}
	h := p * float64(len(sorted)-1)
	lo := int(math.Floor(h))
	if lo >= len(sorted)-1 {
		return sorted[len(sorted)-1]
	}
	return sorted[lo] + (h-float64(lo))*(sorted[lo+1]-sorted[lo])
}

func edgeBootstrap(days []edgeDay, threshold float64, seed uint64) (edgeStats, bool) {
	total, count := 0.0, 0
	for _, d := range days {
		total += d.Sum
		count += d.N
	}
	m := total / float64(count)
	rng := rand.New(rand.NewPCG(seed, seed^edgeSeedMix))
	reps := make([]float64, edgeCheckReplicates)
	below, above := 0, 0
	gap := m - threshold
	n := len(days)
	for r := range reps {
		sum, cnt := 0.0, 0
		for i := 0; i < n; i++ {
			d := days[rng.IntN(n)]
			sum += d.Sum
			cnt += d.N
		}
		b := sum / float64(cnt)
		if !attributionFinite(b) {
			return edgeStats{}, false
		}
		reps[r] = b
		if b-m <= gap {
			below++
		}
		if b-m >= gap {
			above++
		}
	}
	sort.Float64s(reps)
	return edgeStats{
		MeanBps:    m,
		CILowBps:   edgeQuantile(reps, edgeCheckIntervalLowerShare),
		CIHighBps:  edgeQuantile(reps, edgeCheckIntervalUpperShare),
		PBelow:     float64(1+below) / float64(edgeCheckReplicates+1),
		PAbove:     float64(1+above) / float64(edgeCheckReplicates+1),
		Replicates: edgeCheckReplicates,
		Seed:       fmt.Sprintf("%016x", seed),
	}, true
}

type edgeHypothesis struct {
	idx   int
	below bool
	p     float64
	id    string
}

func benjaminiYekutieli(ps []float64) []float64 {
	m := len(ps)
	out := make([]float64, m)
	if m == 0 {
		return out
	}
	harmonic := 0.0
	for i := 1; i <= m; i++ {
		harmonic += 1 / float64(i)
	}
	order := make([]int, m)
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool { return ps[order[a]] < ps[order[b]] })
	adj := make([]float64, m)
	for rank := m - 1; rank >= 0; rank-- {
		v := math.Min(1, float64(m)*harmonic*ps[order[rank]]/float64(rank+1))
		if rank < m-1 && adj[rank+1] < v {
			v = adj[rank+1]
		}
		adj[rank] = v
	}
	for rank, i := range order {
		out[i] = adj[rank]
	}
	return out
}

func completeEdgePartition(part *edgePartitionResult, q edgeQuery) {
	threshold := float64(q.MinEdgeBps)
	var hyps []edgeHypothesis
	for i := range part.Strategies {
		s := &part.Strategies[i]
		if s.Verdict != "" {
			continue
		}
		st, ok := edgeBootstrap(s.days, threshold, s.seed)
		if !ok {
			s.Verdict = edgeVerdictInconclusive
			s.VerdictReasons = []string{edgeReasonNonFinite}
			continue
		}
		s.Stats = &st
		hyps = append(hyps, edgeHypothesis{idx: i, below: true, p: st.PBelow, id: s.StrategyID}, edgeHypothesis{idx: i, below: false, p: st.PAbove, id: s.StrategyID})
	}
	sort.SliceStable(hyps, func(a, b int) bool {
		if hyps[a].id != hyps[b].id {
			return hyps[a].id < hyps[b].id
		}
		return hyps[a].below && !hyps[b].below
	})
	ps := make([]float64, len(hyps))
	for i, h := range hyps {
		ps[i] = h.p
	}
	qs := benjaminiYekutieli(ps)
	for i, h := range hyps {
		if h.below {
			part.Strategies[h.idx].Stats.QBelow = qs[i]
		} else {
			part.Strategies[h.idx].Stats.QAbove = qs[i]
		}
	}
	part.FamilySize = len(hyps)
	part.TestedStrategyCount = len(hyps) / 2
	for i := range part.Strategies {
		s := &part.Strategies[i]
		if s.Verdict != "" {
			continue
		}
		switch {
		case s.Stats.MeanBps < threshold && s.Stats.QBelow <= edgeCheckAlpha:
			s.Verdict = edgeVerdictBelow
		case s.Stats.MeanBps > threshold && s.Stats.QAbove <= edgeCheckAlpha:
			s.Verdict = edgeVerdictAbove
		default:
			s.Verdict = edgeVerdictInconclusive
			s.VerdictReasons = []string{edgeReasonNotSignificant}
		}
	}
	sort.SliceStable(part.Strategies, func(a, b int) bool {
		ra, rb := edgeVerdictRank[part.Strategies[a].Verdict], edgeVerdictRank[part.Strategies[b].Verdict]
		if ra != rb {
			return ra < rb
		}
		return part.Strategies[a].StrategyID < part.Strategies[b].StrategyID
	})
}

func computeEdgePartition(p RiskPartition, cfgs []StrategyConfig, read *attributionFileRead, q edgeQuery) edgePartitionResult {
	part := edgePartitionResult{
		Partition:  p.String(),
		Scope:      string(p.Scope),
		Rule:       newEdgeRule(q),
		Strategies: []edgeStrategyResult{},
	}
	if read != nil {
		part.SourceRole = string(read.Role)
		part.DiagnosticsTable = read.DiagnosticsTable
	}
	ids := map[string]bool{}
	for _, sc := range cfgs {
		ids[sc.ID] = true
	}
	grouped := edgeGroupRows(read, ids)
	for _, sc := range cfgs {
		part.Strategies = append(part.Strategies, computeEdgeStrategy(part.Partition, sc, grouped[sc.ID], part.DiagnosticsTable, q))
	}
	completeEdgePartition(&part, q)
	return part
}
