package main

import (
	"fmt"
	"math"
	"sort"
	"sync"
)

const (
	liveATRStopActionNone    = "none"
	liveATRStopActionHold    = "hold"
	liveATRStopActionTighten = "tighten"
	liveATRStopActionWiden   = "widen"

	liveATRStopIntentSubmitting = "submitting"
	liveATRStopIntentUnknown    = "unknown"

	liveATRStopFrozenEntryATR     = "entry_atr_missing"
	liveATRStopFrozenUnexplained  = "initial_trigger_unexplained"
	liveATRStopNoWidenProtective  = "stop_moved_by_protective_owner"
	liveATRStopNoWidenInitClamp   = "initial_liquidation_clamp"
	liveATRStopNoWidenLost        = "stop_lost_during_atr_replace"
	liveATRStopNoWidenUnconfirmed = "replacement_unconfirmed_after_restart"
)

type liveATRStopState struct {
	PositionID               string
	Side                     string
	AccountKey               string
	Policy                   string
	MaxWidenRatio            float64
	Owner                    string
	ATRMethod                string
	Timeframe                string
	EntryATR                 float64
	FrozenReason             string
	BasisATR                 float64
	InitialTriggerPx         float64
	InitialDistance          float64
	BookedTriggerPx          float64
	BookedOID                int64
	NoWiden                  bool
	NoWidenReason            string
	LastBarCloseMs           int64
	LastATR                  float64
	LastDecision             string
	HoldReason               string
	IntentStatus             string
	IntentKind               string
	IntentBarCloseMs         int64
	IntentOldOID             int64
	IntentOldTriggerPx       float64
	IntentRequestedTriggerPx float64
	IntentQty                float64
	IntentBasisATR           float64
	Version                  int64
	CreatedAtMs              int64
	UpdatedAtMs              int64
	Conflict                 string
}

func (s *liveATRStopState) engaged() bool {
	return s != nil && s.FrozenReason == "" && s.Conflict == ""
}

func stopBasisATR(pos *Position) float64 {
	if pos == nil {
		return 0
	}
	if st := pos.LiveATRStop; st != nil && st.FrozenReason == "" && finitePositive(st.BasisATR) {
		return st.BasisATR
	}
	return pos.EntryATR
}

func admitLiveATRStopAtOpen(sc StrategyConfig, method string, pos *Position) {
	if pos == nil || pos.Quantity <= 0 || pos.StopOverride != nil || !liveATRStopActive(sc) {
		return
	}
	if pos.LiveATRStop != nil && pos.LiveATRStop.PositionID == pos.TradePositionID {
		return
	}
	owner, why := resolveLiveATRStopOwner(sc)
	if why != "" {
		return
	}
	now := liveATRStopNowMs()
	st := &liveATRStopState{
		PositionID:    pos.TradePositionID,
		Side:          pos.Side,
		AccountKey:    pos.AccountKey,
		Policy:        liveATRStopPolicy(sc),
		MaxWidenRatio: liveATRStopRatio(sc),
		Owner:         owner,
		ATRMethod:     normalizeATRMethod(method),
		Timeframe:     liveATRStopTimeframe(sc),
		EntryATR:      pos.EntryATR,
		BasisATR:      pos.EntryATR,
		LastDecision:  "admitted",
		Version:       1,
		CreatedAtMs:   now,
		UpdatedAtMs:   now,
	}
	if st.ATRMethod == "" {
		st.ATRMethod = ATRMethodSimple
	}
	if !finitePositive(pos.EntryATR) {
		st.FrozenReason = liveATRStopFrozenEntryATR
		st.BasisATR = 0
	}
	pos.LiveATRStop = st
}

func liveATRStopTick(px float64) float64 {
	if !finitePositive(px) {
		return 0
	}
	return math.Pow(10, math.Floor(math.Log10(px))-4)
}

func liveATRStopTriggerMatches(listed, requested float64) bool {
	if !finitePositive(listed) || !finitePositive(requested) {
		return false
	}
	return math.Abs(listed-requested) <= liveATRStopTick(requested)+requested*1e-9
}

func liveATRStopFixedMult(sc StrategyConfig, pos *Position, owner string) float64 {
	switch owner {
	case liveATRStopOwnerFixed:
		if sc.StopLossATRMult != nil && *sc.StopLossATRMult > 0 {
			return *sc.StopLossATRMult
		}
	case liveATRStopOwnerFixedReg:
		if sc.StopLossATRMultRegime != nil && !sc.StopLossATRMultRegime.IsZero() && pos != nil {
			if v, ok := resolveRegimeATR(*sc.StopLossATRMultRegime, positionATRRegimeLabel(pos, sc)); ok {
				return v
			}
		}
	}
	return 0
}

func liveATRStopFixedTrigger(side string, anchor, mult, atr float64) float64 {
	if !finitePositive(anchor) || !finitePositive(mult) || !finitePositive(atr) {
		return 0
	}
	dist := mult * atr
	if capDist := anchor * MaxAutoStopLossPct / 100.0; dist > capDist {
		dist = capDist
	}
	switch side {
	case "long":
		return anchor - dist
	case "short":
		return anchor + dist
	}
	return 0
}

func liveATRStopTrailTrigger(side string, highWater, pct float64) float64 {
	if !finitePositive(highWater) || !finitePositive(pct) {
		return 0
	}
	switch side {
	case "long":
		return highWater * (1.0 - pct/100.0)
	case "short":
		return highWater * (1.0 + pct/100.0)
	}
	return 0
}

func liveATRStopAdverseDistance(side string, anchor, trigger float64) float64 {
	switch side {
	case "long":
		return anchor - trigger
	case "short":
		return trigger - anchor
	}
	return 0
}

func liveATRStopMaxAdversePx(side string, anchor, maxDist float64) float64 {
	if !finitePositive(anchor) || !finitePositive(maxDist) {
		return 0
	}
	switch side {
	case "long":
		return anchor - maxDist
	case "short":
		return anchor + maxDist
	}
	return 0
}

func liveATRStopLooser(side string, candidate, incumbent float64) bool {
	switch side {
	case "long":
		return candidate < incumbent
	case "short":
		return candidate > incumbent
	}
	return false
}

func liveATRStopClampInward(side string, candidate, bound float64) float64 {
	if !finitePositive(bound) {
		return candidate
	}
	switch side {
	case "long":
		return math.Max(candidate, bound)
	case "short":
		return math.Min(candidate, bound)
	}
	return candidate
}

func liveATRStopInsideBuffer(side string, candidate, liqPx float64) bool {
	if !finitePositive(liqPx) || !finitePositive(candidate) {
		return false
	}
	tick := liveATRStopTick(candidate)
	switch side {
	case "long":
		return candidate-tick >= liqPx*(1.0+hlLiquidationStopBufferPct/100.0)
	case "short":
		return candidate+tick <= liqPx*(1.0-hlLiquidationStopBufferPct/100.0)
	}
	return false
}

type liveATRStopInput struct {
	Policy           string
	Ratio            float64
	Owner            string
	Side             string
	Anchor           float64
	Mark             float64
	HighWater        float64
	EntryATR         float64
	BasisATR         float64
	ClosedATR        float64
	FixedMult        float64
	TrailPctAt       func(basis float64) float64
	IncumbentTrigger float64
	InitialDistance  float64
	NoWiden          bool
	Live             bool
	LiqPx            float64
	StateFetched     bool
}

type liveATRStopDecision struct {
	Action       string
	BasisATR     float64
	TriggerPx    float64
	MaxAdversePx float64
	Consume      bool
	Reason       string
}

func liveATRStopHold(reason string) liveATRStopDecision {
	return liveATRStopDecision{Action: liveATRStopActionHold, Reason: reason}
}

func liveATRStopNoChange(reason string) liveATRStopDecision {
	return liveATRStopDecision{Action: liveATRStopActionNone, Consume: true, Reason: reason}
}

func decideLiveATRStop(in liveATRStopInput) liveATRStopDecision {
	if !finitePositive(in.EntryATR) || !finitePositive(in.BasisATR) || !finitePositive(in.ClosedATR) || !finitePositive(in.Anchor) {
		return liveATRStopHold("geometry_inputs_missing")
	}
	if in.Side != "long" && in.Side != "short" {
		return liveATRStopHold("side_unknown")
	}
	var candidate float64
	switch in.Policy {
	case liveATRStopPolicyTighten:
		candidate = math.Min(in.BasisATR, math.Min(in.ClosedATR, in.EntryATR))
	case liveATRStopPolicyBounded:
		if !(in.Ratio > liveATRStopMinWidenRatio && in.Ratio <= liveATRStopMaxWidenRatio) {
			return liveATRStopHold("ratio_invalid")
		}
		candidate = math.Min(in.ClosedATR, in.EntryATR*in.Ratio)
	default:
		return liveATRStopHold("policy_inactive")
	}
	if math.Abs(candidate-in.BasisATR) <= in.BasisATR*1e-9 {
		return liveATRStopNoChange("basis_unchanged")
	}
	wider := candidate > in.BasisATR
	var candidatePx float64
	switch {
	case liveATRStopOwnerFixedKind(in.Owner):
		candidatePx = liveATRStopFixedTrigger(in.Side, in.Anchor, in.FixedMult, candidate)
	case liveATRStopOwnerTrailing(in.Owner):
		if in.TrailPctAt == nil {
			return liveATRStopHold("trail_geometry_missing")
		}
		hw := in.HighWater
		if !finitePositive(hw) {
			hw = in.Anchor
		}
		if in.Mark > 0 && ((in.Side == "long" && in.Mark > hw) || (in.Side == "short" && in.Mark < hw)) {
			hw = in.Mark
		}
		candidatePx = liveATRStopTrailTrigger(in.Side, hw, in.TrailPctAt(candidate))
	default:
		return liveATRStopHold("owner_unknown")
	}
	if !finitePositive(candidatePx) {
		return liveATRStopHold("candidate_unresolved")
	}
	if !finitePositive(in.IncumbentTrigger) {
		return liveATRStopHold("incumbent_unconfirmed")
	}
	if !wider {
		if liveATRStopOwnerFixedKind(in.Owner) && !hlTriggerStrictlyTighter(in.Side, candidatePx, in.IncumbentTrigger) {
			return liveATRStopNoChange("candidate_not_tighter")
		}
		if trailingStopBreached(in.Side, in.Mark, candidatePx) {
			return liveATRStopNoChange("candidate_crossed_by_mark")
		}
		return liveATRStopDecision{Action: liveATRStopActionTighten, BasisATR: candidate, TriggerPx: candidatePx, Consume: true}
	}
	if in.NoWiden {
		return liveATRStopNoChange("no_widen_latched")
	}
	if !finitePositive(in.InitialDistance) {
		return liveATRStopNoChange("initial_distance_missing")
	}
	maxAdverse := liveATRStopMaxAdversePx(in.Side, in.Anchor, in.Ratio*in.InitialDistance)
	if !finitePositive(maxAdverse) {
		return liveATRStopNoChange("adverse_bound_unresolved")
	}
	widenedPx := liveATRStopClampInward(in.Side, candidatePx, maxAdverse)
	if !liveATRStopLooser(in.Side, widenedPx, in.IncumbentTrigger) || liveATRStopTriggerMatches(widenedPx, in.IncumbentTrigger) {
		return liveATRStopNoChange("widen_cap_reached")
	}
	if in.Live {
		if !in.StateFetched || !finitePositive(in.LiqPx) {
			return liveATRStopHold("liquidation_data_missing")
		}
		if !liveATRStopInsideBuffer(in.Side, widenedPx, in.LiqPx) {
			return liveATRStopNoChange("liquidation_buffer")
		}
	}
	return liveATRStopDecision{Action: liveATRStopActionWiden, BasisATR: candidate, TriggerPx: widenedPx, MaxAdversePx: maxAdverse, Consume: true}
}

type liveATRStopPlanned struct {
	Owner        string
	Action       string
	BasisATR     float64
	TriggerPx    float64
	MaxAdversePx float64
	BarCloseMs   int64
	ATR          float64
	PositionID   string
	Live         bool
	wrote        bool
	beforeWrite  func(trigger, qty float64, oldOID int64, oldTrigger float64) bool
}

func (p *liveATRStopPlanned) widen() bool {
	return p != nil && p.Action == liveATRStopActionWiden
}

func (p *liveATRStopPlanned) trailing() bool {
	return p != nil && liveATRStopOwnerTrailing(p.Owner)
}

func (p *liveATRStopPlanned) fixed() bool {
	return p != nil && liveATRStopOwnerFixedKind(p.Owner)
}

func mutateLiveATRStopLocked(s *StrategyState, symbol, positionID string, fn func(next *liveATRStopState)) bool {
	if s == nil {
		return false
	}
	pos := s.Positions[symbol]
	if pos == nil || pos.Quantity <= 0 || pos.LiveATRStop == nil || pos.TradePositionID != positionID {
		return false
	}
	next := *pos.LiveATRStop
	fn(&next)
	next.UpdatedAtMs = liveATRStopNowMs()
	pos.LiveATRStop = &next
	return true
}

func mutateLiveATRStop(s *StrategyState, symbol, positionID string, mu *sync.RWMutex, fn func(next *liveATRStopState)) bool {
	mu.Lock()
	defer mu.Unlock()
	return mutateLiveATRStopLocked(s, symbol, positionID, fn)
}

type liveATRStopStepIn struct {
	SC           StrategyConfig
	State        *StrategyState
	Store        *StateStore
	Symbol       string
	Mu           *sync.RWMutex
	Sent         *stopATRRequest
	Echo         *StopATREcho
	CheckHold    string
	Mark         float64
	Live         bool
	LiqPx        float64
	StateFetched bool
	Notifier     *MultiNotifier
	Logger       *StrategyLogger
	Journal      *settingsJournal
}

func liveATRStopLog(logger *StrategyLogger, topic, value, format string, args ...interface{}) {
	if logger == nil {
		return
	}
	logger.InfoOnChange("live-atr-stop-"+topic, value, format, args...)
}

func liveATRStopIncumbent(pos *Position, live bool) (float64, bool) {
	if pos == nil || !finitePositive(pos.StopLossTriggerPx) {
		return 0, false
	}
	if live && pos.StopLossOID <= 0 {
		return 0, false
	}
	return pos.StopLossTriggerPx, true
}

func liveATRStopTrailPctFor(sc StrategyConfig, pos *Position) func(float64) float64 {
	return func(basis float64) float64 {
		return effectiveTrailingStopPctBasis(sc, pos, basis)
	}
}

func liveATRStopTrailCandidates(sc StrategyConfig, pos *Position, basis float64) []float64 {
	pct := effectiveTrailingStopPctBasis(sc, pos, basis)
	out := []float64{liveATRStopTrailTrigger(pos.Side, pos.riskAnchorPrice(), pct)}
	if finitePositive(pos.StopLossHighWaterPx) {
		out = append(out, liveATRStopTrailTrigger(pos.Side, pos.StopLossHighWaterPx, pct))
	}
	return out
}

func liveATRStopExpectedInitial(sc StrategyConfig, pos *Position, st *liveATRStopState) []float64 {
	if liveATRStopOwnerFixedKind(st.Owner) {
		return []float64{liveATRStopFixedTrigger(pos.Side, pos.riskAnchorPrice(), liveATRStopFixedMult(sc, pos, st.Owner), st.EntryATR)}
	}
	return liveATRStopTrailCandidates(sc, pos, st.EntryATR)
}

func liveATRStopMatchesAny(incumbent float64, expected []float64) bool {
	for _, px := range expected {
		if liveATRStopTriggerMatches(incumbent, px) {
			return true
		}
	}
	return false
}

func liveATRStopMatchesAnyClamped(side string, incumbent float64, expected []float64, liqPx float64) bool {
	for _, px := range expected {
		if clamped, ok := clampStopInsideLiquidation(side, px, liqPx); ok && liveATRStopTriggerMatches(incumbent, clamped) {
			return true
		}
	}
	return false
}

func runLiveATRStopStep(in liveATRStopStepIn) *liveATRStopPlanned {
	sc := in.SC
	if in.State == nil || in.Mu == nil {
		return nil
	}
	in.Mu.RLock()
	pos := in.State.Positions[in.Symbol]
	if pos == nil || pos.Quantity <= 0 || pos.LiveATRStop == nil {
		in.Mu.RUnlock()
		return nil
	}
	snap := *pos
	st := *pos.LiveATRStop
	in.Mu.RUnlock()
	if st.FrozenReason != "" {
		liveATRStopLog(in.Logger, "frozen", st.PositionID+"|"+st.FrozenReason, "live_atr_stop frozen for %s: %s; the stop keeps its existing behavior until flat (#2216)", in.Symbol, st.FrozenReason)
		return nil
	}
	if in.Live || sc.Type == "manual" {
		in.Journal.noteControlLane(sc.ID, controlBreakLiveATRStop)
	}
	if st.Conflict != "" {
		in.Journal.noteControlLane(sc.ID, controlBreakLiveATRStop)
		liveATRStopLog(in.Logger, "conflict", st.PositionID+"|"+st.Conflict, "live_atr_stop conflict for %s: %s; ATR updates and new exposure hold (#2216)", in.Symbol, st.Conflict)
		return nil
	}
	if st.IntentStatus != "" {
		if !in.Live {
			mutateLiveATRStop(in.State, in.Symbol, st.PositionID, in.Mu, func(n *liveATRStopState) { clearLiveATRStopIntent(n) })
		} else if !reconcileLiveATRStopIntent(in, st) {
			return nil
		}
		in.Mu.RLock()
		pos = in.State.Positions[in.Symbol]
		if pos == nil || pos.LiveATRStop == nil || pos.TradePositionID != st.PositionID {
			in.Mu.RUnlock()
			return nil
		}
		snap = *pos
		st = *pos.LiveATRStop
		in.Mu.RUnlock()
		if st.IntentStatus != "" {
			return nil
		}
	}
	incumbent, confirmed := liveATRStopIncumbent(&snap, in.Live)
	if st.InitialTriggerPx <= 0 {
		if !confirmed || snap.RatchetFallbackNormalizePending {
			liveATRStopLog(in.Logger, "await", st.PositionID, "live_atr_stop for %s waits for a confirmed incumbent stop before admission (#2216)", in.Symbol)
			return nil
		}
		expected := liveATRStopExpectedInitial(sc, &snap, &st)
		noWidenReason := ""
		frozen := ""
		switch {
		case liveATRStopMatchesAny(incumbent, expected):
		case in.Live && finitePositive(in.LiqPx):
			if liveATRStopMatchesAnyClamped(snap.Side, incumbent, expected, in.LiqPx) {
				noWidenReason = liveATRStopNoWidenInitClamp
			} else {
				frozen = liveATRStopFrozenUnexplained
			}
		default:
			frozen = liveATRStopFrozenUnexplained
		}
		anchor := snap.riskAnchorPrice()
		mutateLiveATRStop(in.State, in.Symbol, st.PositionID, in.Mu, func(n *liveATRStopState) {
			if frozen != "" {
				n.FrozenReason = frozen
				n.BasisATR = n.EntryATR
				n.LastDecision = "frozen:" + frozen
				return
			}
			n.InitialTriggerPx = incumbent
			if d := liveATRStopAdverseDistance(snap.Side, anchor, incumbent); d > 0 {
				n.InitialDistance = d
			}
			n.BookedTriggerPx = incumbent
			n.BookedOID = snap.StopLossOID
			if noWidenReason != "" {
				n.NoWiden = true
				n.NoWidenReason = noWidenReason
			}
		})
		if frozen != "" {
			msg := fmt.Sprintf("[%s] %s live_atr_stop frozen for this position: the first confirmed stop $%.6g does not match the %s geometry $%.6g, so an operator-set or unexplained stop stays as it is until flat (#2216)", sc.ID, in.Symbol, incumbent, st.Owner, expected[0])
			if in.Logger != nil {
				in.Logger.Warn("%s", msg)
			}
			return nil
		}
		in.Mu.RLock()
		if p := in.State.Positions[in.Symbol]; p != nil && p.LiveATRStop != nil {
			st = *p.LiveATRStop
		}
		in.Mu.RUnlock()
	}
	if confirmed && !liveATRStopTriggerMatches(incumbent, st.BookedTriggerPx) {
		trailGeometry := false
		if liveATRStopOwnerTrailing(st.Owner) {
			trailGeometry = liveATRStopMatchesAny(incumbent, liveATRStopTrailCandidates(sc, &snap, stopBasisATR(&snap)))
		}
		mutateLiveATRStop(in.State, in.Symbol, st.PositionID, in.Mu, func(n *liveATRStopState) {
			n.BookedTriggerPx = incumbent
			n.BookedOID = snap.StopLossOID
			if !trailGeometry && !n.NoWiden {
				n.NoWiden = true
				n.NoWidenReason = liveATRStopNoWidenProtective
			}
		})
		if !trailGeometry && !st.NoWiden && in.Logger != nil {
			in.Logger.Info("live_atr_stop for %s: the stop moved to $%.6g outside the ATR-aware paths; widening is latched off for this position (#2216)", in.Symbol, incumbent)
		}
		st.NoWiden = st.NoWiden || !trailGeometry
		st.BookedTriggerPx = incumbent
	}
	holdReason := ""
	switch {
	case snap.SLAfterMoved:
		holdReason = "sl_after_moved"
	case snap.PostTPTrailingATRMult != nil:
		holdReason = "post_tp_trail_uses_entry_atr"
	case snap.RatchetFallbackNormalizePending:
		holdReason = "ratchet_fallback_normalize_pending"
	case snap.ScaleInResizePending:
		holdReason = "scale_in_resize_pending"
	case !confirmed:
		holdReason = "incumbent_unconfirmed"
	}
	if holdReason != "" {
		setLiveATRStopHold(in, st.PositionID, holdReason)
		return nil
	}
	status, why := stopATRHold, in.CheckHold
	if why == "" {
		status, why = validateStopATREcho(in.Sent, in.Echo, in.Mark, st.LastBarCloseMs)
	}
	switch status {
	case stopATRHold:
		in.Journal.noteControlLane(sc.ID, controlBreakLiveATRStop)
		noteLiveATRStopObservationHold(sc, in.Symbol, st.PositionID, why, in.Notifier, in.Logger)
		setLiveATRStopHold(in, st.PositionID, why)
		return nil
	case stopATRRepeat:
		clearLiveATRStopObservationHold(sc.ID, st.PositionID)
		return nil
	}
	clearLiveATRStopObservationHold(sc.ID, st.PositionID)
	dec := decideLiveATRStop(liveATRStopInput{
		Policy:           st.Policy,
		Ratio:            st.MaxWidenRatio,
		Owner:            st.Owner,
		Side:             snap.Side,
		Anchor:           snap.riskAnchorPrice(),
		Mark:             in.Mark,
		HighWater:        snap.StopLossHighWaterPx,
		EntryATR:         st.EntryATR,
		BasisATR:         stopBasisATR(&snap),
		ClosedATR:        in.Echo.ATR,
		FixedMult:        liveATRStopFixedMult(sc, &snap, st.Owner),
		TrailPctAt:       liveATRStopTrailPctFor(sc, &snap),
		IncumbentTrigger: incumbent,
		InitialDistance:  st.InitialDistance,
		NoWiden:          st.NoWiden,
		Live:             in.Live,
		LiqPx:            in.LiqPx,
		StateFetched:     in.StateFetched,
	})
	bar, atr := in.Echo.BarCloseMs, in.Echo.ATR
	switch dec.Action {
	case liveATRStopActionHold:
		if in.Live {
			in.Journal.noteControlLane(sc.ID, controlBreakLiveATRStop)
		}
		setLiveATRStopHold(in, st.PositionID, dec.Reason)
		return nil
	case liveATRStopActionNone:
		if in.Live && (dec.Reason == "liquidation_buffer") {
			in.Journal.noteControlLane(sc.ID, controlBreakLiveATRStop)
		}
		mutateLiveATRStop(in.State, in.Symbol, st.PositionID, in.Mu, func(n *liveATRStopState) {
			n.LastBarCloseMs = bar
			n.LastATR = atr
			n.LastDecision = "none:" + dec.Reason
			n.HoldReason = ""
		})
		if in.Logger != nil {
			in.Logger.Info("live_atr_stop %s: closed ATR %.6g (bar %s) gives no stop change (%s) (#2216)", in.Symbol, atr, formatClosedBarMs(bar), dec.Reason)
		}
		return nil
	}
	planned := &liveATRStopPlanned{
		Owner:        st.Owner,
		Action:       dec.Action,
		BasisATR:     dec.BasisATR,
		TriggerPx:    dec.TriggerPx,
		MaxAdversePx: dec.MaxAdversePx,
		BarCloseMs:   bar,
		ATR:          atr,
		PositionID:   st.PositionID,
		Live:         in.Live,
	}
	if in.Live {
		planned.beforeWrite = liveATRStopBeforeWrite(in, planned)
	}
	if in.Logger != nil {
		in.Logger.Info("live_atr_stop %s: closed ATR %.6g (bar %s) plans a %s of the %s stop to basis ATR %.6g (candidate $%.6g) (#2216)",
			in.Symbol, atr, formatClosedBarMs(bar), dec.Action, st.Owner, dec.BasisATR, dec.TriggerPx)
	}
	return planned
}

func setLiveATRStopHold(in liveATRStopStepIn, positionID, reason string) {
	mutateLiveATRStop(in.State, in.Symbol, positionID, in.Mu, func(n *liveATRStopState) {
		n.HoldReason = reason
	})
	liveATRStopLog(in.Logger, "hold", positionID+"|"+reason, "live_atr_stop update held for %s: %s (#2216)", in.Symbol, reason)
}

func clearLiveATRStopIntent(n *liveATRStopState) {
	n.IntentStatus = ""
	n.IntentKind = ""
	n.IntentBarCloseMs = 0
	n.IntentOldOID = 0
	n.IntentOldTriggerPx = 0
	n.IntentRequestedTriggerPx = 0
	n.IntentQty = 0
	n.IntentBasisATR = 0
}

func liveATRStopBeforeWrite(in liveATRStopStepIn, planned *liveATRStopPlanned) func(trigger, qty float64, oldOID int64, oldTrigger float64) bool {
	return func(trigger, qty float64, oldOID int64, oldTrigger float64) bool {
		in.Mu.Lock()
		defer in.Mu.Unlock()
		pos := in.State.Positions[in.Symbol]
		if pos == nil || pos.LiveATRStop == nil || pos.TradePositionID != planned.PositionID {
			return false
		}
		cur := pos.LiveATRStop
		if cur.IntentStatus != "" {
			return false
		}
		next := *cur
		next.IntentStatus = liveATRStopIntentSubmitting
		next.IntentKind = planned.Action
		next.IntentBarCloseMs = planned.BarCloseMs
		next.IntentOldOID = oldOID
		next.IntentOldTriggerPx = oldTrigger
		next.IntentRequestedTriggerPx = trigger
		next.IntentQty = qty
		next.IntentBasisATR = planned.BasisATR
		next.Version = cur.Version + 1
		next.UpdatedAtMs = liveATRStopNowMs()
		if in.Store == nil {
			if in.Logger != nil {
				in.Logger.Error("live_atr_stop %s: no state store, so the replacement intent cannot be saved before the venue write; the ATR update holds (#2216)", in.Symbol)
			}
			return false
		}
		db, err := in.Store.dbForStrategy(in.SC.ID)
		if err == nil {
			err = db.persistLiveATRStop(in.State, portfolioScopeFor(in.SC), in.Symbol, pos, &next, cur.Version)
		}
		if err != nil {
			if in.Logger != nil {
				in.Logger.Error("live_atr_stop %s: the replacement intent could not be saved before the venue write (%v); the ATR update holds and the bar retries (#2216)", in.Symbol, err)
			}
			return false
		}
		pos.LiveATRStop = &next
		planned.wrote = true
		return true
	}
}

type liveATRStopWriteOutcome int

const (
	liveATRStopWriteNotApplied liveATRStopWriteOutcome = iota
	liveATRStopWriteApplied
	liveATRStopWriteUnknown
	liveATRStopWriteLost
)

func commitLiveATRStopOutcomeLocked(s *StrategyState, symbol string, planned *liveATRStopPlanned, outcome liveATRStopWriteOutcome, logger *StrategyLogger) {
	if planned == nil || s == nil {
		return
	}
	pos := s.Positions[symbol]
	if pos == nil || pos.Quantity <= 0 || pos.LiveATRStop == nil || pos.TradePositionID != planned.PositionID {
		return
	}
	trigger, oid := pos.StopLossTriggerPx, pos.StopLossOID
	mutateLiveATRStopLocked(s, symbol, planned.PositionID, func(n *liveATRStopState) {
		switch outcome {
		case liveATRStopWriteApplied:
			clearLiveATRStopIntent(n)
			n.BasisATR = planned.BasisATR
			n.BookedTriggerPx = trigger
			n.BookedOID = oid
			n.LastBarCloseMs = planned.BarCloseMs
			n.LastATR = planned.ATR
			n.LastDecision = planned.Action
			n.HoldReason = ""
		case liveATRStopWriteUnknown:
			n.IntentStatus = liveATRStopIntentUnknown
			n.HoldReason = "replacement_outcome_unknown"
		case liveATRStopWriteLost:
			clearLiveATRStopIntent(n)
			n.NoWiden = true
			if n.NoWidenReason == "" {
				n.NoWidenReason = liveATRStopNoWidenLost
			}
			n.LastBarCloseMs = planned.BarCloseMs
			n.LastATR = planned.ATR
			n.LastDecision = "lost:" + planned.Action
			n.BookedTriggerPx = trigger
			n.BookedOID = oid
		default:
			clearLiveATRStopIntent(n)
			n.HoldReason = "replacement_not_applied"
		}
	})
	if logger != nil {
		switch outcome {
		case liveATRStopWriteApplied:
			logger.Info("live_atr_stop %s: %s applied, stop $%.6g basis ATR %.6g (#2216)", symbol, planned.Action, trigger, planned.BasisATR)
		case liveATRStopWriteUnknown:
			logger.Warn("live_atr_stop %s: the %s replacement outcome is unknown; the open orders are reconciled before any new ATR write (#2216)", symbol, planned.Action)
		case liveATRStopWriteLost:
			logger.Error("live_atr_stop %s: the %s replacement cancelled the old stop and the new one did not rest; widening is latched off and the existing recovery re-places the stop (#2216)", symbol, planned.Action)
		default:
			logger.Info("live_atr_stop %s: the %s was not applied; the bar may retry (#2216)", symbol, planned.Action)
		}
	}
}

func commitLiveATRStopNoWriteLocked(s *StrategyState, symbol string, planned *liveATRStopPlanned) {
	if planned == nil {
		return
	}
	mutateLiveATRStopLocked(s, symbol, planned.PositionID, func(n *liveATRStopState) {
		if planned.Action == liveATRStopActionTighten {
			n.BasisATR = planned.BasisATR
			n.LastDecision = "tighten_basis"
		} else {
			n.LastDecision = "none:no_replacement"
		}
		n.LastBarCloseMs = planned.BarCloseMs
		n.LastATR = planned.ATR
		n.HoldReason = ""
	})
}

func classifyLiveATRStopTrailWrite(planned *liveATRStopPlanned, confirmed bool, res *HyperliquidStopLossUpdateResult) (liveATRStopWriteOutcome, bool) {
	if planned == nil {
		return liveATRStopWriteNotApplied, false
	}
	if !planned.Live {
		return liveATRStopWriteApplied, true
	}
	if !planned.wrote {
		if confirmed && res == nil {
			return liveATRStopWriteNotApplied, false
		}
		return liveATRStopWriteNotApplied, true
	}
	switch {
	case res == nil:
		return liveATRStopWriteUnknown, true
	case res.StopLossOutcomeUnknown:
		return liveATRStopWriteUnknown, true
	case res.StopLossOID > 0 && confirmed:
		return liveATRStopWriteApplied, true
	case res.CancelStopLossSucceeded && res.StopLossOID <= 0 && !res.StopLossFilledImmediately:
		return liveATRStopWriteLost, true
	}
	return liveATRStopWriteNotApplied, true
}

func finishLiveATRStopTrailLive(s *StrategyState, symbol string, planned *liveATRStopPlanned, confirmed bool, res *HyperliquidStopLossUpdateResult, logger *StrategyLogger) {
	if planned == nil {
		return
	}
	outcome, wrote := classifyLiveATRStopTrailWrite(planned, confirmed, res)
	if !wrote {
		commitLiveATRStopNoWriteLocked(s, symbol, planned)
		return
	}
	commitLiveATRStopOutcomeLocked(s, symbol, planned, outcome, logger)
}

func finishLiveATRStopTrailPaper(s *StrategyState, symbol string, planned *liveATRStopPlanned, replaced bool, logger *StrategyLogger) {
	if planned == nil {
		return
	}
	if replaced {
		commitLiveATRStopOutcomeLocked(s, symbol, planned, liveATRStopWriteApplied, logger)
		return
	}
	commitLiveATRStopNoWriteLocked(s, symbol, planned)
}

func applyLiveATRStopPaperFixedLocked(s *StrategyState, symbol, side string, mark float64, planned *liveATRStopPlanned, logger *StrategyLogger) {
	if !planned.fixed() || planned.Live || s == nil {
		return
	}
	pos := s.Positions[symbol]
	if pos == nil || pos.Quantity <= 0 || pos.Side != side || pos.TradePositionID != planned.PositionID || !finitePositive(pos.StopLossTriggerPx) {
		return
	}
	if trailingStopBreached(side, mark, pos.StopLossTriggerPx) || trailingStopBreached(side, mark, planned.TriggerPx) {
		mutateLiveATRStopLocked(s, symbol, planned.PositionID, func(n *liveATRStopState) {
			n.LastBarCloseMs = planned.BarCloseMs
			n.LastATR = planned.ATR
			n.LastDecision = "none:candidate_crossed_by_mark"
		})
		return
	}
	pos.StopLossTriggerPx = planned.TriggerPx
	commitLiveATRStopOutcomeLocked(s, symbol, planned, liveATRStopWriteApplied, logger)
}

func classifyLiveATRStopSyncWrite(ok bool, res *HyperliquidProtectionSyncResult) liveATRStopWriteOutcome {
	switch {
	case res == nil:
		if ok {
			return liveATRStopWriteNotApplied
		}
		return liveATRStopWriteUnknown
	case res.StopLossOutcomeUnknown:
		return liveATRStopWriteUnknown
	case res.CancelStopLossSucceeded && res.StopLossOID > 0:
		return liveATRStopWriteApplied
	case res.CancelStopLossSucceeded && res.StopLossOID <= 0 && !res.StopLossFilledImmediately:
		return liveATRStopWriteLost
	case !res.CancelStopLossSucceeded && res.StopLossOID > 0 && res.StopLossTriggerPx > 0 && res.CancelStopLossError == "" && res.StopLossError == "":
		return liveATRStopWriteApplied
	}
	return liveATRStopWriteNotApplied
}

func reconcileLiveATRStopIntent(in liveATRStopStepIn, st liveATRStopState) bool {
	orders, readErr, err := runHyperliquidListOpenOrderOIDsFunc(in.SC.Script, in.Symbol)
	if err != nil || readErr != "" {
		reason := readErr
		if err != nil {
			reason = err.Error()
		}
		setLiveATRStopHold(in, st.PositionID, "intent_reconcile_unreadable: "+reason)
		return false
	}
	oldOpen := false
	oldModified := false
	var oldOrder hlListedOpenOrder
	var matches []hlListedOpenOrder
	for _, order := range orders {
		if st.IntentOldOID > 0 && order.OID == st.IntentOldOID {
			oldOpen = true
			oldOrder = order
			oldModified = liveATRStopListedMatches(order, st.Side, st.IntentQty, st.IntentRequestedTriggerPx) &&
				!liveATRStopTriggerMatches(order.TriggerPx, st.IntentOldTriggerPx)
			continue
		}
		if liveATRStopListedMatches(order, st.Side, st.IntentQty, st.IntentRequestedTriggerPx) {
			matches = append(matches, order)
		}
	}
	if oldModified && len(matches) == 0 {
		matches = []hlListedOpenOrder{oldOrder}
		oldOpen = false
	}
	switch {
	case len(matches) > 1 || (oldOpen && len(matches) == 1):
		key := in.SC.ID + "|atr-intent-ambiguous|" + in.Symbol + "|" + st.PositionID
		msg := fmt.Sprintf("**HL LIVE ATR STOP CRITICAL** [%s] %s: after an ATR stop replacement the open orders hold the old stop OID %d (open=%t) and %d order(s) at the requested trigger $%.6g. Nothing is cancelled and ATR updates hold; verify the stops on Hyperliquid (#2216).",
			in.SC.ID, in.Symbol, st.IntentOldOID, oldOpen, len(matches), st.IntentRequestedTriggerPx)
		if _, loaded := hlStopReplaceAlertOnce.LoadOrStore(key, struct{}{}); !loaded {
			if in.Logger != nil {
				in.Logger.Error("%s", msg)
			}
			sendLiveATRStopAlert(in.SC, in.Notifier, msg)
		}
		setLiveATRStopHold(in, st.PositionID, "intent_reconcile_ambiguous")
		return false
	case len(matches) == 1:
		m := matches[0]
		in.Mu.Lock()
		if pos := in.State.Positions[in.Symbol]; pos != nil && pos.TradePositionID == st.PositionID {
			pos.StopLossOID = m.OID
			pos.StopLossTriggerPx = m.TriggerPx
			mutateLiveATRStopLocked(in.State, in.Symbol, st.PositionID, func(n *liveATRStopState) {
				n.BasisATR = n.IntentBasisATR
				n.LastBarCloseMs = n.IntentBarCloseMs
				n.LastDecision = n.IntentKind + ":adopted_after_reconcile"
				n.BookedTriggerPx = m.TriggerPx
				n.BookedOID = m.OID
				n.HoldReason = ""
				clearLiveATRStopIntent(n)
			})
		}
		in.Mu.Unlock()
		if in.Logger != nil {
			in.Logger.Warn("live_atr_stop %s: reconciled the unresolved replacement; adopted stop OID %d at $%.6g (#2216)", in.Symbol, m.OID, m.TriggerPx)
		}
		return true
	case oldOpen:
		mutateLiveATRStop(in.State, in.Symbol, st.PositionID, in.Mu, func(n *liveATRStopState) {
			clearLiveATRStopIntent(n)
			n.HoldReason = ""
			n.LastDecision = "intent_not_applied"
		})
		if in.Logger != nil {
			in.Logger.Info("live_atr_stop %s: the unresolved replacement did not apply (old stop OID %d still rests); the bar may retry (#2216)", in.Symbol, st.IntentOldOID)
		}
		return true
	}
	mutateLiveATRStop(in.State, in.Symbol, st.PositionID, in.Mu, func(n *liveATRStopState) {
		n.LastBarCloseMs = n.IntentBarCloseMs
		n.NoWiden = true
		n.NoWidenReason = liveATRStopNoWidenUnconfirmed
		n.LastDecision = "intent_unconfirmed"
		clearLiveATRStopIntent(n)
	})
	if in.Logger != nil {
		in.Logger.Warn("live_atr_stop %s: the old stop OID %d is gone and no stop rests at the requested trigger; widening is latched off and the existing missing-order recovery re-places the stop (#2216)", in.Symbol, st.IntentOldOID)
	}
	return true
}

func liveATRStopListedMatches(order hlListedOpenOrder, side string, qty, trigger float64) bool {
	if !order.ReduceOnly || !order.IsTrigger || order.Sz <= 0 || qty <= 0 {
		return false
	}
	wantSide := "A"
	if side == "short" {
		wantSide = "B"
	}
	if order.Side != wantSide {
		return false
	}
	if math.Abs(order.Sz-qty) > 1e-6 && math.Abs(order.Sz-qty)/qty > 1e-4 {
		return false
	}
	probe := order
	probe.TriggerPx = trigger
	if !hlListedStopMatches(probe, side, qty, trigger) {
		return false
	}
	return liveATRStopTriggerMatches(order.TriggerPx, trigger)
}

func liveATRStopConflictHold(s *StrategyState, symbol string) string {
	if s == nil {
		return ""
	}
	pos := s.Positions[symbol]
	if pos == nil || pos.Quantity <= 0 || pos.LiveATRStop == nil {
		return ""
	}
	return pos.LiveATRStop.Conflict
}

func liveATRStopIntentOpen(s *StrategyState, symbol string, mu *sync.RWMutex) bool {
	if s == nil || mu == nil {
		return false
	}
	mu.RLock()
	defer mu.RUnlock()
	pos := s.Positions[symbol]
	return pos != nil && pos.Quantity > 0 && pos.LiveATRStop != nil && pos.LiveATRStop.IntentStatus != ""
}

func liveATRStopStrategyConflict(s *StrategyState) string {
	if s == nil {
		return ""
	}
	for _, pos := range s.Positions {
		if pos != nil && pos.Quantity > 0 && pos.LiveATRStop != nil && pos.LiveATRStop.Conflict != "" {
			return pos.LiveATRStop.Conflict
		}
	}
	return ""
}

func liveATRStopTrailingPlan(p *liveATRStopPlanned) *liveATRStopPlanned {
	if p.trailing() {
		return p
	}
	return nil
}

func liveATRStopFixedPlan(p *liveATRStopPlanned) *liveATRStopPlanned {
	if p.fixed() {
		return p
	}
	return nil
}

func liveATRStopInspectPositions(sc StrategyConfig, state *AppState) []*Position {
	if state == nil {
		return nil
	}
	s := state.Strategies[sc.ID]
	if s == nil {
		return nil
	}
	syms := make([]string, 0, len(s.Positions))
	for sym := range s.Positions {
		syms = append(syms, sym)
	}
	sort.Strings(syms)
	var out []*Position
	for _, sym := range syms {
		if pos := s.Positions[sym]; pos != nil && pos.Quantity > 0 {
			out = append(out, pos)
		}
	}
	return out
}

func liveATRStopHoldText(st *liveATRStopState) string {
	switch {
	case st.FrozenReason != "":
		return "frozen: " + st.FrozenReason
	case st.Conflict != "":
		return "conflict: " + st.Conflict
	case st.IntentStatus != "":
		return "intent " + st.IntentStatus
	}
	return st.HoldReason
}

func liveATRStopInspectLines(sc StrategyConfig, state *AppState) []string {
	if sc.LiveATRStop == nil {
		return nil
	}
	owner, why := resolveLiveATRStopOwner(sc)
	eligible := "eligible"
	if liveATRStopPolicy(sc) == liveATRStopPolicyFrozen {
		eligible = "inactive"
	} else if why != "" {
		eligible = "ineligible: " + why
	}
	lines := []string{
		fmt.Sprintf("  %s:", liveATRStopKey),
		fmt.Sprintf("    policy:            %s", liveATRStopPolicy(sc)),
	}
	if r := liveATRStopRatio(sc); r > 0 {
		lines = append(lines, fmt.Sprintf("    max_widen_ratio:   %g", r))
	}
	lines = append(lines, fmt.Sprintf("    owner:             %s (%s)", owner, eligible))
	for _, pos := range liveATRStopInspectPositions(sc, state) {
		st := pos.LiveATRStop
		if st == nil && pos.StopOverride != nil {
			lines = append(lines, fmt.Sprintf("    %s: not applied; the position has its own percent stop", pos.Symbol))
			continue
		}
		if st == nil {
			lines = append(lines, fmt.Sprintf("    %s: no state (opened before the policy or not admitted); the stop stays frozen until flat", pos.Symbol))
			continue
		}
		distance := liveATRStopAdverseDistance(pos.Side, pos.riskAnchorPrice(), pos.StopLossTriggerPx)
		lines = append(lines, fmt.Sprintf("    %s: entry_atr=%.6g basis_atr=%.6g last_closed_atr=%.6g bar=%s stop=$%.6g distance=%.6g initial_distance=%.6g no_widen=%t %s last=%s hold=%q",
			pos.Symbol, st.EntryATR, st.BasisATR, st.LastATR, formatClosedBarMs(st.LastBarCloseMs), pos.StopLossTriggerPx, distance, st.InitialDistance, st.NoWiden, st.NoWidenReason, st.LastDecision, liveATRStopHoldText(st)))
	}
	return lines
}

func liveATRStopInspectJSON(sc StrategyConfig, state *AppState) map[string]interface{} {
	if sc.LiveATRStop == nil {
		return nil
	}
	owner, why := resolveLiveATRStopOwner(sc)
	out := map[string]interface{}{
		"policy":          liveATRStopPolicy(sc),
		"max_widen_ratio": liveATRStopRatio(sc),
		"owner":           owner,
		"eligible":        why == "" && liveATRStopActive(sc),
	}
	if why != "" {
		out["ineligible_reason"] = why
	}
	positions := map[string]interface{}{}
	for _, pos := range liveATRStopInspectPositions(sc, state) {
		st := pos.LiveATRStop
		if st == nil && pos.StopOverride != nil {
			positions[pos.Symbol] = map[string]interface{}{"state": "none", "hold_reason": "percent_stop"}
			continue
		}
		if st == nil {
			positions[pos.Symbol] = map[string]interface{}{"state": "none", "hold_reason": "not_admitted"}
			continue
		}
		positions[pos.Symbol] = map[string]interface{}{
			"position_id":        st.PositionID,
			"entry_atr":          st.EntryATR,
			"basis_atr":          st.BasisATR,
			"last_closed_atr":    st.LastATR,
			"last_bar_close_ms":  st.LastBarCloseMs,
			"stop_trigger_px":    pos.StopLossTriggerPx,
			"trigger_distance":   liveATRStopAdverseDistance(pos.Side, pos.riskAnchorPrice(), pos.StopLossTriggerPx),
			"initial_trigger_px": st.InitialTriggerPx,
			"initial_distance":   st.InitialDistance,
			"no_widen":           st.NoWiden,
			"no_widen_reason":    st.NoWidenReason,
			"last_decision":      st.LastDecision,
			"hold_reason":        liveATRStopHoldText(st),
			"intent_status":      st.IntentStatus,
		}
	}
	if len(positions) > 0 {
		out["positions"] = positions
	}
	return out
}
