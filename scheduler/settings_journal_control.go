package main

import (
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	controlCBDrawdown      = "cb_drawdown"
	controlCBLossStreak    = "cb_loss_streak"
	controlCBCooldown      = "cb_cooldown"
	controlCBPendingClose  = "cb_pending_close"
	controlKillSwitch      = "kill_switch"
	controlKillSwitchReset = "kill_switch_reset"
	controlDailyLoss       = "daily_loss"
	controlNotional        = "notional"
	controlExposure        = "exposure"
	controlPause           = "pause"
)

var settingsJournalControls = []string{
	controlCBCooldown, controlCBDrawdown, controlCBLossStreak, controlCBPendingClose, controlDailyLoss,
	controlExposure, controlKillSwitch, controlKillSwitchReset, controlNotional, controlPause,
}

const (
	controlOutcomeActed         = "acted"
	controlOutcomeMissing       = "missing"
	controlOutcomeUnverified    = "unverified"
	controlOutcomeClear         = "clear"
	controlOutcomeNoOpportunity = "no_opportunity"
	controlOutcomeDisabled      = "disabled"
)

const (
	controlSpanComplete   = "complete"
	controlSpanIncomplete = "incomplete"
)

const (
	controlBreakReload          = "reload"
	controlBreakGeneration      = "generation_changed"
	controlBreakOverflow        = "overflow"
	controlBreakNoPass          = "no_pass_observed"
	controlBreakOwnerAdded      = "owner_added_mid_run"
	controlBreakPartition       = "partition_changed"
	controlBreakLanePrefix      = "unobserved_lane:"
	controlBreakPlatform        = "unobserved_lane:unsupported_platform"
	controlBreakQuote           = "unobserved_lane:quote_owner"
	controlBreakMirror          = "unobserved_lane:replay_mirror"
	controlBreakManual          = "unobserved_lane:manual_action"
	controlBreakLimitReconcile  = "unobserved_lane:limit_order_reconcile"
	controlBreakPersistenceHold = "unobserved_lane:persistence_hold"
	controlBreakPriceHold       = "unobserved_lane:price_hold"
	controlBreakFeedHold        = "unobserved_lane:market_feed_hold"
	controlBreakDecisionHold    = "unobserved_lane:closed_bar_decision_hold"
	controlBreakRegimeReadiness = "unobserved_lane:regime_readiness_hold"
	controlBreakRegimeOverride  = "unobserved_lane:regime_override"
	controlBreakLiveATRStop     = "unobserved_lane:live_atr_stop"
)

const (
	controlRiskAllowed  = "allowed"
	controlRiskUnknown  = "unknown"
	controlSpanMaxPass  = 20000
	controlSpanMaxActs  = 64
	controlSpanMaxWhy   = 16
	controlEventRolled  = "event_history_not_contiguous"
	controlNotEvaluated = "check_not_evaluated"
)

func controlOutcomeRank(o string) int {
	switch o {
	case controlOutcomeMissing:
		return 5
	case controlOutcomeUnverified:
		return 4
	case controlOutcomeClear:
		return 3
	case controlOutcomeNoOpportunity:
		return 2
	case controlOutcomeDisabled:
		return 1
	}
	return 0
}

type controlOwnerSnap struct {
	cb      bool
	pending bool
	quote   bool
}

type controlPartSnap struct {
	present bool
	latched bool
	pending bool
	events  []KillSwitchEvent
}

type controlSnapshot struct {
	at     time.Time
	owners map[string]controlOwnerSnap
	parts  map[string]controlPartSnap
}

type controlPartNote struct {
	measured          bool
	ksUncertain       bool
	dailyBasisMiss    bool
	exposureBasisMiss bool
}

type controlOwnerPass struct {
	due        bool
	risk       string
	riskDetail string
	evaluated  bool
	holds      map[string]string
	lanes      []string
}

type controlPass struct {
	from   time.Time
	cycle  int64
	base   controlSnapshot
	start  controlSnapshot
	owners map[string]*controlOwnerPass
	parts  map[string]controlPartNote
}

type controlAction struct {
	From   string `json:"from"`
	To     string `json:"to"`
	Detail string `json:"detail"`
}

type controlAgg struct {
	Status  string          `json:"status"`
	Counts  map[string]int  `json:"counts"`
	Reasons []string        `json:"reasons,omitempty"`
	Actions []controlAction `json:"actions,omitempty"`
}

type controlSpanAcc struct {
	from      time.Time
	runStart  bool
	gen       int64
	partition string
	fromCycle int64
	toCycle   int64
	passes    int
	breaks    map[string]bool
	aggs      map[string]*controlAgg
}

type settingsJournalControlSpan struct {
	SpanSeq     int64
	Partition   string
	Generation  int64
	FromCycle   int64
	CoveredFrom time.Time
	RunStart    bool
	Passes      int
	Breaks      []string
	Controls    map[string]*controlAgg
}

func (c *settingsJournalControlSpan) status() string {
	if c == nil || c.Passes == 0 || len(c.Breaks) > 0 {
		return controlSpanIncomplete
	}
	return controlSpanComplete
}

func (c *settingsJournalControlSpan) acted() []string {
	if c == nil {
		return nil
	}
	var out []string
	for _, name := range settingsJournalControls {
		if a := c.Controls[name]; a != nil && len(a.Actions) > 0 {
			out = append(out, name)
		}
	}
	return out
}

type controlObserver struct {
	mu      sync.Mutex
	pass    *controlPass
	prevEnd *controlSnapshot
	spans   map[string]*controlSpanAcc
	spanSeq map[string]int64
	passes  int64
	gen     int64
}

func newControlObserver() *controlObserver {
	return &controlObserver{spans: make(map[string]*controlSpanAcc), spanSeq: make(map[string]int64)}
}

func controlSnapshotOf(cfg *Config, state *AppState, at time.Time) controlSnapshot {
	snap := controlSnapshot{at: at, owners: make(map[string]controlOwnerSnap), parts: make(map[string]controlPartSnap)}
	if cfg == nil || state == nil {
		return snap
	}
	for _, sc := range cfg.Strategies {
		os := controlOwnerSnap{}
		if s := state.Strategies[sc.ID]; s != nil {
			os.cb = s.RiskState.CircuitBreaker
			os.pending = len(s.RiskState.PendingCircuitCloses) > 0
			os.quote = s.Quote != nil || quoteFundingOwned(sc, s)
		}
		snap.owners[sc.ID] = os
		part := partitionFor(sc)
		key := part.String()
		if _, ok := snap.parts[key]; ok {
			continue
		}
		ps := controlPartSnap{}
		if prs := state.partitionRiskIfPresent(part); prs != nil {
			ps.present = true
			ps.latched = prs.KillSwitchActive
			ps.pending = prs.PeakRebaselinePending
			ps.events = append([]KillSwitchEvent(nil), prs.Events...)
		}
		snap.parts[key] = ps
	}
	return snap
}

func controlNewEvents(base, end []KillSwitchEvent) ([]KillSwitchEvent, bool) {
	if len(base) == 0 {
		return end, true
	}
	last := base[len(base)-1]
	for i := len(end) - 1; i >= 0; i-- {
		if end[i] == last {
			return end[i+1:], true
		}
	}
	return nil, false
}

func controlLaneBreak(sc StrategyConfig, quote bool) string {
	switch {
	case sc.Platform != "hyperliquid" || sc.Type != "perps":
		return controlBreakPlatform
	case quote || quoteDispatchRefusal(sc) != "":
		return controlBreakQuote
	case replayMirrorPaperActive(sc):
		return controlBreakMirror
	}
	return ""
}

func controlRiskOutcome(allowed bool, reason string) string {
	if allowed {
		return controlRiskAllowed
	}
	switch {
	case strings.HasPrefix(reason, RiskReasonCircuitBreakerActive), strings.HasPrefix(reason, RiskReasonUnpricedBook):
		return controlCBCooldown
	case strings.HasPrefix(reason, RiskReasonMaxDrawdownExceeded):
		return controlCBDrawdown
	case strings.HasPrefix(reason, RiskReasonConsecutiveLosses):
		return controlCBLossStreak
	}
	return controlRiskUnknown
}

func (o *controlObserver) newAcc(sc StrategyConfig, from time.Time, runStart bool) *controlSpanAcc {
	acc := &controlSpanAcc{from: from, runStart: runStart, gen: o.gen, partition: partitionFor(sc).String(),
		breaks: make(map[string]bool), aggs: make(map[string]*controlAgg)}
	return acc
}

func (o *controlObserver) beginPass(cfg *Config, state *AppState, gen int64, at time.Time) {
	if o == nil || cfg == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.gen = gen
	snap := controlSnapshotOf(cfg, state, at)
	if o.pass != nil {
		o.closePassLocked(cfg, snap)
	}
	first := o.passes == 0
	for _, sc := range cfg.Strategies {
		if o.spans[sc.ID] != nil {
			continue
		}
		acc := o.newAcc(sc, at, first)
		if !first {
			acc.breaks[controlBreakOwnerAdded] = true
		}
		o.spans[sc.ID] = acc
	}
	base := snap
	if o.prevEnd != nil {
		base = *o.prevEnd
	}
	o.pass = &controlPass{from: at, base: base, start: snap, owners: make(map[string]*controlOwnerPass), parts: make(map[string]controlPartNote)}
	o.passes++
}

func (o *controlObserver) ownerPassLocked(id string) *controlOwnerPass {
	if o.pass == nil {
		return nil
	}
	op := o.pass.owners[id]
	if op == nil {
		op = &controlOwnerPass{holds: make(map[string]string)}
		o.pass.owners[id] = op
	}
	return op
}

func (o *controlObserver) noteDue(cycle int64, due ...[]StrategyConfig) {
	if o == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.pass == nil {
		return
	}
	o.pass.cycle = cycle
	for _, list := range due {
		for _, sc := range list {
			if op := o.ownerPassLocked(sc.ID); op != nil {
				op.due = true
			}
		}
	}
}

func (o *controlObserver) noteLane(id, lane string) {
	if o == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if op := o.ownerPassLocked(id); op != nil {
		op.lanes = append(op.lanes, lane)
		return
	}
	if acc := o.spans[id]; acc != nil {
		acc.breaks[lane] = true
	}
}

func (o *controlObserver) notePartition(sr *scopeCycleRisk) {
	if o == nil || sr == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.pass == nil {
		return
	}
	note := controlPartNote{measured: true}
	note.ksUncertain = !sr.EquityAvailable || !sr.EquityTrusted || len(sr.EquityGaps) > 0 || len(sr.MarginGaps) > 0
	note.dailyBasisMiss = sr.DailyLossStatus.PctBasisMiss
	note.exposureBasisMiss = sr.ExposureCapStatus.PVBasisMiss || len(sr.ExposureCapStatus.SkippedPositions) > 0 || len(sr.ExposureCapStatus.Gaps) > 0
	o.pass.parts[sr.Partition.String()] = note
}

func (o *controlObserver) noteRisk(id string, allowed bool, reason string) {
	if o == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if op := o.ownerPassLocked(id); op != nil {
		op.risk = controlRiskOutcome(allowed, reason)
		op.riskDetail = reason
	}
}

func (o *controlObserver) noteHold(id, control, detail string) {
	if o == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if op := o.ownerPassLocked(id); op != nil {
		op.holds[control] = detail
	}
}

func (o *controlObserver) noteEvaluated(id string) {
	if o == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if op := o.ownerPassLocked(id); op != nil {
		op.evaluated = true
	}
}

func (o *controlObserver) noteReload() {
	if o == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, acc := range o.spans {
		acc.breaks[controlBreakReload] = true
	}
}

func (o *controlObserver) endPass(cfg *Config, state *AppState, at time.Time) {
	if o == nil || cfg == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.pass == nil {
		return
	}
	o.closePassLocked(cfg, controlSnapshotOf(cfg, state, at))
}

type controlPassResult struct {
	outcome string
	detail  string
}

func (o *controlObserver) closePassLocked(cfg *Config, end controlSnapshot) {
	p := o.pass
	o.pass = nil
	endCopy := end
	o.prevEnd = &endCopy
	from, to := formatTime(p.from), formatTime(end.at)
	for _, sc := range cfg.Strategies {
		acc := o.spans[sc.ID]
		if acc == nil {
			acc = o.newAcc(sc, p.from, false)
			acc.breaks[controlBreakOwnerAdded] = true
			o.spans[sc.ID] = acc
		}
		part := partitionFor(sc)
		if acc.partition != part.String() {
			acc.breaks[controlBreakPartition] = true
		}
		acc.passes++
		if acc.passes > controlSpanMaxPass {
			acc.breaks[controlBreakOverflow] = true
		}
		if acc.fromCycle == 0 {
			acc.fromCycle = p.cycle
		}
		acc.toCycle = p.cycle
		op := p.owners[sc.ID]
		if op == nil {
			op = &controlOwnerPass{holds: map[string]string{}}
		}
		if lane := controlLaneBreak(sc, p.start.owners[sc.ID].quote || end.owners[sc.ID].quote); lane != "" {
			acc.breaks[lane] = true
		}
		for _, lane := range op.lanes {
			acc.breaks[lane] = true
		}
		results := controlPassOutcomes(cfg, sc, p, op, end)
		for _, name := range settingsJournalControls {
			r := results[name]
			agg := acc.aggs[name]
			if agg == nil {
				agg = &controlAgg{Counts: map[string]int{}}
				acc.aggs[name] = agg
			}
			agg.Counts[r.outcome]++
			if r.outcome == controlOutcomeActed {
				if len(agg.Actions) >= controlSpanMaxActs {
					acc.breaks[controlBreakOverflow] = true
					continue
				}
				agg.Actions = append(agg.Actions, controlAction{From: from, To: to, Detail: r.detail})
				continue
			}
			if controlOutcomeRank(r.outcome) > controlOutcomeRank(agg.Status) {
				agg.Status = r.outcome
			}
			if r.detail != "" && !sjContainsString(agg.Reasons, r.detail) {
				if len(agg.Reasons) >= controlSpanMaxWhy {
					acc.breaks[controlBreakOverflow] = true
					continue
				}
				agg.Reasons = append(agg.Reasons, r.detail)
				sort.Strings(agg.Reasons)
			}
		}
	}
}

func sjContainsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func controlPassOutcomes(cfg *Config, sc StrategyConfig, p *controlPass, op *controlOwnerPass, end controlSnapshot) map[string]controlPassResult {
	out := make(map[string]controlPassResult, len(settingsJournalControls))
	part := partitionFor(sc)
	key := part.String()
	pr := partitionRiskConfig(cfg, part)
	note := p.parts[key]
	startO, endO := p.start.owners[sc.ID], end.owners[sc.ID]
	startP, endP := p.start.parts[key], end.parts[key]
	baseP, ok := p.base.parts[key]
	if !ok || !baseP.present {
		baseP = startP
	}
	due := op.due
	cbOn := sc.CircuitBreakerEnabled()
	set := func(name, outcome, detail string) {
		out[name] = controlPassResult{outcome: outcome, detail: detail}
	}
	onOff := func(on bool) string {
		if on {
			return controlOutcomeClear
		}
		return controlOutcomeDisabled
	}

	switch {
	case startO.cb || endO.cb:
		set(controlCBCooldown, controlOutcomeActed, "circuit breaker active")
	case due && op.risk == controlCBCooldown:
		set(controlCBCooldown, controlOutcomeActed, op.riskDetail)
	case due && op.risk == "":
		set(controlCBCooldown, controlOutcomeMissing, "risk check not observed")
	case due && op.risk == controlRiskUnknown:
		set(controlCBCooldown, controlOutcomeUnverified, "risk check refused for an unmapped reason")
	default:
		set(controlCBCooldown, onOff(cbOn), "")
	}
	for _, name := range []string{controlCBDrawdown, controlCBLossStreak} {
		switch {
		case due && op.risk == name:
			set(name, controlOutcomeActed, op.riskDetail)
		case !due:
			set(name, controlOutcomeNoOpportunity, "")
		case op.risk == "":
			set(name, controlOutcomeMissing, "risk check not observed")
		case op.risk == controlRiskUnknown:
			set(name, controlOutcomeUnverified, "risk check refused for an unmapped reason")
		default:
			set(name, onOff(cbOn), "")
		}
	}
	if startO.pending || endO.pending {
		set(controlCBPendingClose, controlOutcomeActed, "circuit breaker close outstanding")
	} else {
		set(controlCBPendingClose, onOff(cbOn), "")
	}

	ksOn := pr != nil && pr.MaxDrawdownPct > 0
	events, contiguous := controlNewEvents(baseP.events, endP.events)
	var triggered, reset, uncertain []string
	for _, ev := range events {
		switch ev.Type {
		case "warning":
		case "triggered":
			triggered = append(triggered, ev.Type)
		case "reset", "auto_reset", "reset_rebaseline":
			reset = append(reset, ev.Type)
		default:
			uncertain = append(uncertain, ev.Type)
		}
	}
	switch {
	case startP.latched || endP.latched:
		set(controlKillSwitch, controlOutcomeActed, "portfolio kill switch latched")
	case len(triggered) > 0:
		set(controlKillSwitch, controlOutcomeActed, "portfolio kill switch triggered")
	case !contiguous:
		set(controlKillSwitch, controlOutcomeUnverified, controlEventRolled)
	case len(uncertain) > 0:
		sort.Strings(uncertain)
		set(controlKillSwitch, controlOutcomeUnverified, "kill switch event "+strings.Join(uncertain, ","))
	case ksOn && note.measured && note.ksUncertain:
		set(controlKillSwitch, controlOutcomeUnverified, "partition equity untrusted or unavailable")
	default:
		set(controlKillSwitch, onOff(ksOn), "")
	}
	switch {
	case startP.pending || endP.pending:
		set(controlKillSwitchReset, controlOutcomeActed, "kill switch peak rebaseline pending after a reset")
	case len(reset) > 0:
		sort.Strings(reset)
		set(controlKillSwitchReset, controlOutcomeActed, "kill switch "+strings.Join(reset, ","))
	case !contiguous:
		set(controlKillSwitchReset, controlOutcomeUnverified, controlEventRolled)
	default:
		set(controlKillSwitchReset, onOff(ksOn), "")
	}

	holds := []struct {
		name       string
		configured bool
		basisMiss  bool
	}{
		{controlDailyLoss, dailyLossLimitConfigured(pr), note.dailyBasisMiss && pr != nil && pr.DailyMaxLossPct > 0},
		{controlNotional, pr != nil && pr.MaxNotionalUSD > 0, false},
		{controlExposure, exposureCapConfigured(pr), note.exposureBasisMiss && exposureCapConfigured(pr)},
		{controlPause, sc.Paused, false},
	}
	for _, h := range holds {
		detail, held := op.holds[h.name]
		switch {
		case !due:
			set(h.name, controlOutcomeNoOpportunity, "")
		case held:
			set(h.name, controlOutcomeActed, detail)
		case !op.evaluated && op.risk == "":
			set(h.name, controlOutcomeMissing, "signal holds not observed")
		case !op.evaluated:
			set(h.name, controlOutcomeUnverified, controlNotEvaluated)
		case h.basisMiss:
			set(h.name, controlOutcomeUnverified, "control basis unavailable")
		default:
			set(h.name, onOff(h.configured), "")
		}
	}
	return out
}

func (o *controlObserver) freeze(sc StrategyConfig, at time.Time, gen int64) *settingsJournalControlSpan {
	if o == nil {
		return nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	acc := o.spans[sc.ID]
	if acc == nil {
		acc = o.newAcc(sc, at, false)
		acc.breaks[controlBreakNoPass] = true
	}
	o.spanSeq[sc.ID]++
	span := &settingsJournalControlSpan{
		SpanSeq: o.spanSeq[sc.ID], Partition: acc.partition, Generation: acc.gen, FromCycle: acc.fromCycle,
		CoveredFrom: acc.from, RunStart: acc.runStart, Passes: acc.passes, Controls: make(map[string]*controlAgg),
	}
	if acc.gen != gen {
		acc.breaks[controlBreakGeneration] = true
	}
	if acc.passes == 0 {
		acc.breaks[controlBreakNoPass] = true
	}
	for b := range acc.breaks {
		span.Breaks = append(span.Breaks, b)
	}
	sort.Strings(span.Breaks)
	for _, name := range settingsJournalControls {
		agg := acc.aggs[name]
		if agg == nil {
			agg = &controlAgg{Status: controlOutcomeMissing, Counts: map[string]int{}}
		}
		if agg.Status == "" {
			agg.Status = controlOutcomeMissing
			if len(agg.Actions) > 0 {
				agg.Status = controlOutcomeActed
			}
		}
		span.Controls[name] = agg
	}
	next := o.newAcc(sc, at, false)
	next.gen = gen
	o.spans[sc.ID] = next
	return span
}

func (s *settingsJournalControlSpan) breaksJSON() string {
	if s == nil || len(s.Breaks) == 0 {
		return "[]"
	}
	return settingsJournalJSON(s.Breaks)
}

func (s *settingsJournalControlSpan) controlsJSON() string {
	if s == nil {
		return "{}"
	}
	return settingsJournalJSON(s.Controls)
}

func (j *settingsJournal) beginControlPass(cfg *Config, state *AppState) {
	if !j.active() {
		return
	}
	j.cmu.Lock()
	gen := j.generation
	j.cmu.Unlock()
	j.controls.beginPass(cfg, state, gen, settingsJournalNow())
}

func (j *settingsJournal) noteControlDue(cycle int, due ...[]StrategyConfig) {
	if !j.active() {
		return
	}
	j.controls.noteDue(int64(cycle), due...)
}

func (j *settingsJournal) noteControlPartition(sr *scopeCycleRisk) {
	if !j.active() {
		return
	}
	j.controls.notePartition(sr)
}

func (j *settingsJournal) noteControlRisk(id string, allowed bool, reason string) {
	if !j.active() {
		return
	}
	j.controls.noteRisk(id, allowed, reason)
}

func (j *settingsJournal) noteControlHold(id, control, detail string) {
	if !j.active() {
		return
	}
	j.controls.noteHold(id, control, detail)
}

func (j *settingsJournal) noteControlEvaluated(id string) {
	if !j.active() {
		return
	}
	j.controls.noteEvaluated(id)
}

func (j *settingsJournal) noteControlLane(id, lane string) {
	if !j.active() {
		return
	}
	j.controls.noteLane(id, lane)
}
