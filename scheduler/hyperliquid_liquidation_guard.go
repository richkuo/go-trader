package main

import (
	"fmt"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const hlLiquidationStopBufferPct = 0.5

func stopPastLiquidation(side string, triggerPx, liqPx float64) bool {
	if triggerPx <= 0 || liqPx <= 0 {
		return false
	}
	switch side {
	case "long":
		return triggerPx <= liqPx
	case "short":
		return triggerPx >= liqPx
	}
	return false
}

func clampStopInsideLiquidation(side string, triggerPx, liqPx float64) (float64, bool) {
	if !stopPastLiquidation(side, triggerPx, liqPx) {
		return triggerPx, false
	}
	var clamped float64
	switch side {
	case "long":
		clamped = liqPx * (1.0 + hlLiquidationStopBufferPct/100.0)
	case "short":
		clamped = liqPx * (1.0 - hlLiquidationStopBufferPct/100.0)
	default:
		return triggerPx, false
	}
	if clamped <= 0 || math.IsNaN(clamped) || math.IsInf(clamped, 0) {
		return triggerPx, false
	}
	return clamped, true
}

func hlLiquidationPxForSide(liqPxByCoin map[string]float64, netSideByCoin map[string]string, coin, side string) float64 {
	px := liqPxByCoin[coin]
	if px <= 0 {
		return 0
	}
	if netSideByCoin[coin] != side || (side != "long" && side != "short") {
		return 0
	}
	return px
}

func hlBankruptcyStopBoundPct(leverage float64) float64 {
	if leverage < 1 {
		leverage = 1
	}
	return 100.0 / leverage
}

func validateHLStopWithinBankruptcyBound(sc StrategyConfig) []string {
	if sc.Platform != "hyperliquid" || sc.Type != "perps" {
		return nil
	}
	if !isLiveArgs(sc.Args) {
		return nil
	}
	if strings.EqualFold(strings.TrimSpace(sc.MarginMode), "cross") {
		return nil
	}
	lev := EffectiveExchangeLeverage(sc)
	bound := hlBankruptcyStopBoundPct(lev)
	if lev < 1 {
		lev = 1
	}
	var errs []string
	report := func(field string, pct float64) {
		if pct <= 0 || pct < bound {
			return
		}
		errs = append(errs, fmt.Sprintf("%s = %g%% is at or beyond the isolated-margin bankruptcy distance (100 / leverage = %g%% at leverage %g), so Hyperliquid would force-close the position before the stop could ever fill; lower the stop distance or lower the leverage", field, pct, bound, lev))
	}
	if !strategyUsesUnifiedRegimeClose(sc) {
		if sc.StopLossPct != nil {
			report("stop_loss_pct", *sc.StopLossPct)
		}
		if sc.StopLossMarginPct != nil && *sc.StopLossMarginPct > 0 {
			report("derived stop-loss price %% (stop_loss_margin_pct / leverage)", *sc.StopLossMarginPct/lev)
		}
	}
	if hlStopLossResolvesFromMaxDrawdownFallback(sc) {
		fallback := sc.MaxDrawdownPct
		if fallback > MaxAutoStopLossPct {
			fallback = MaxAutoStopLossPct
		}
		report("max_drawdown_pct", fallback)
	}
	return errs
}

func hlStopLossResolvesFromMaxDrawdownFallback(sc StrategyConfig) bool {
	if strategyUsesUnifiedRegimeClose(sc) {
		return false
	}
	if sc.TrailingStopATRMult != nil && *sc.TrailingStopATRMult > 0 {
		return false
	}
	if sc.StopLossATRMult != nil && *sc.StopLossATRMult > 0 {
		return false
	}
	if sc.StopLossATRMultRegime.IsConfigured() {
		return false
	}
	if sc.TrailingStopATRMultRegime.IsConfigured() {
		return false
	}
	return sc.TrailingStopPct == nil &&
		sc.StopLossPct == nil &&
		sc.StopLossMarginPct == nil &&
		sc.MaxDrawdownPct > 0
}

type hlLiquidationAlertState struct {
	Notified       bool
	LastNotifiedAt time.Time
	LastAction     hlLiquidationAlertAction
}

var hlLiquidationAlerts sync.Map

func hlLiquidationAlertKey(strategyID, symbol string) string {
	return strategyID + ":" + symbol
}

func hlLiquidationShouldNotify(prev hlLiquidationAlertState, action hlLiquidationAlertAction, now time.Time) (bool, hlLiquidationAlertState) {
	notify := false
	switch {
	case !prev.Notified:
		notify = true
	case action != prev.LastAction:
		notify = true
	case now.Sub(prev.LastNotifiedAt) >= effectiveAlertThrottleInterval():
		notify = true
	}
	if !notify {
		return false, prev
	}
	return true, hlLiquidationAlertState{
		Notified:       true,
		LastNotifiedAt: now,
		LastAction:     action,
	}
}

func hlLiquidationAlertDue(strategyID, symbol string, action hlLiquidationAlertAction, now time.Time) bool {
	key := hlLiquidationAlertKey(strategyID, symbol)
	var prev hlLiquidationAlertState
	if v, ok := hlLiquidationAlerts.Load(key); ok {
		if s, ok2 := v.(hlLiquidationAlertState); ok2 {
			prev = s
		}
	}
	send, next := hlLiquidationShouldNotify(prev, action, now)
	if send {
		hlLiquidationAlerts.Store(key, next)
	}
	return send
}

func clearHLLiquidationAlert(strategyID, symbol string) {
	hlLiquidationAlerts.Delete(hlLiquidationAlertKey(strategyID, symbol))
}

func clearHLLiquidationAlertOnHLPerpsClose(s *StrategyState, symbol string) {
	if s == nil || s.Platform != "hyperliquid" {
		return
	}
	if s.Type != "perps" && s.Type != "manual" {
		return
	}
	clearHLLiquidationAlert(s.ID, symbol)
}

func clearHLPerpsPositionAlertThrottles(s *StrategyState, symbol string) {
	clearATRMultMissingEntryATRWarningOnHLPerpsClose(s, symbol)
	clearHLLiquidationAlertOnHLPerpsClose(s, symbol)
}

type hlLiquidationAlertAction string

const (
	hlLiquidationActionClamped          hlLiquidationAlertAction = "clamped"
	hlLiquidationActionReplaceDeferred  hlLiquidationAlertAction = "replace deferred"
	hlLiquidationActionProtectionLost   hlLiquidationAlertAction = "protection lost"
	hlLiquidationActionRearmed          hlLiquidationAlertAction = "re-armed"
	hlLiquidationActionRearmFailed      hlLiquidationAlertAction = "re-arm failed"
	hlLiquidationActionUnreconciled     hlLiquidationAlertAction = "not reconciled"
	hlLiquidationActionExited           hlLiquidationAlertAction = "exited"
	hlLiquidationActionFilledOnChain    hlLiquidationAlertAction = "SL filled"
	hlLiquidationActionOutcomeUnknown   hlLiquidationAlertAction = "outcome unknown"
	hlLiquidationActionPlacementUnknown hlLiquidationAlertAction = "placement unknown"
	hlLiquidationActionStopRefused      hlLiquidationAlertAction = "percent stop refused"
	hlLiquidationActionStopUnresolved   hlLiquidationAlertAction = "percent stop unresolved"
)

func hlLiquidationActionUnprotected(a hlLiquidationAlertAction) bool {
	return a == hlLiquidationActionProtectionLost || a == hlLiquidationActionRearmFailed || a == hlLiquidationActionStopRefused
}

func hlLiquidationUnprotectedRecovery(sc StrategyConfig) string {
	if !scaleInLiveProtectionResizable(sc) {
		return "The scheduler re-arms it on the next cycle"
	}
	if sc.IntervalSeconds > 0 {
		return fmt.Sprintf("This strategy's own stop management re-arms it on its next due manage-only cycle (interval %s)", (time.Duration(sc.IntervalSeconds) * time.Second).String())
	}
	return "This strategy's own stop management re-arms it on its next due manage-only cycle"
}

const hlPercentStopRecovery = "The liquidation audit sets the percent stop again at its recorded trigger on the next cycle"

func notifyHLStopPastLiquidation(sc StrategyConfig, symbol, side string, triggerPx, clampedPx, liqPx float64, action hlLiquidationAlertAction, notifier *MultiNotifier, logger *StrategyLogger, now time.Time) {
	notifyHLStopPastLiquidationAs(sc, symbol, side, triggerPx, clampedPx, liqPx, action, hlLiquidationUnprotectedRecovery(sc), notifier, logger, now)
}

func notifyHLStopPastLiquidationAs(sc StrategyConfig, symbol, side string, triggerPx, clampedPx, liqPx float64, action hlLiquidationAlertAction, recovery string, notifier *MultiNotifier, logger *StrategyLogger, now time.Time) {
	_, detail, unprotected := hlLiquidationAlertMessage(triggerPx, clampedPx, liqPx, action, recovery)
	due := hlLiquidationAlertDue(sc.ID, symbol, action, now)
	if logger != nil && (due || unprotected) {
		if unprotected {
			logger.Error("CRITICAL: %s (%s) has no exchange-side stop: %s", symbol, side, detail)
		} else {
			logger.Warn("SL past liquidation for %s (%s): %s", symbol, side, detail)
		}
	}
	if !due {
		return
	}
	if notifier != nil && notifier.HasBackends() {
		msg := hlLiquidationAlertFullMessageAs(sc, symbol, side, triggerPx, clampedPx, liqPx, action, recovery)
		notifier.SendToAllChannels(msg)
		notifier.SendOwnerDM(msg)
	}
}

func hlLiquidationAlertFullMessage(sc StrategyConfig, symbol, side string, triggerPx, clampedPx, liqPx float64, action hlLiquidationAlertAction) string {
	return hlLiquidationAlertFullMessageAs(sc, symbol, side, triggerPx, clampedPx, liqPx, action, hlLiquidationUnprotectedRecovery(sc))
}

func hlLiquidationAlertFullMessageAs(sc StrategyConfig, symbol, side string, triggerPx, clampedPx, liqPx float64, action hlLiquidationAlertAction, recovery string) string {
	headline, detail, _ := hlLiquidationAlertMessage(triggerPx, clampedPx, liqPx, action, recovery)
	msg := fmt.Sprintf("%s [%s] %s %s — %s.", headline, sc.ID, symbol, side, detail)
	if triggerPx > 0 && liqPx > 0 &&
		action != hlLiquidationActionRearmed &&
		action != hlLiquidationActionExited &&
		action != hlLiquidationActionFilledOnChain {
		msg += " A stop past liquidation can never fill: Hyperliquid force-closes first, at liquidation-engine pricing. Lower the leverage or tighten the stop distance so the configured geometry is reachable."
	}
	return msg
}

func hlLiquidationAlertMessage(triggerPx, clampedPx, liqPx float64, action hlLiquidationAlertAction, recovery string) (headline, detail string, unprotected bool) {
	headline = "**HL STOP PAST LIQUIDATION**"
	geometryKnown := triggerPx > 0 && liqPx > 0
	preamble := "the position has NO exchange-side stop"
	if geometryKnown {
		preamble = fmt.Sprintf("configured trigger $%.4f is past the exchange liquidation price $%.4f", triggerPx, liqPx)
	}
	unprotected = hlLiquidationActionUnprotected(action)
	switch action {
	case hlLiquidationActionRearmed:
		headline = "**HL STOP RE-ARMED**"
		if liqPx > 0 {
			detail = fmt.Sprintf("the position had NO exchange-side stop; re-armed at $%.4f (liquidation $%.4f)", clampedPx, liqPx)
		} else {
			detail = fmt.Sprintf("the position had NO exchange-side stop; re-armed at $%.4f", clampedPx)
		}
	case hlLiquidationActionRearmFailed:
		headline = "**HL POSITION UNPROTECTED**"
		if geometryKnown {
			detail = fmt.Sprintf("%s — the clamped stop at $%.4f did NOT rest: the position has no exchange-side stop right now. %s.", preamble, clampedPx, recovery)
		} else {
			detail = fmt.Sprintf("the position has NO exchange-side stop and the re-arm at $%.4f did not rest; %s", clampedPx, strings.ToLower(recovery[:1])+recovery[1:])
		}
	case hlLiquidationActionClamped:
		detail = preamble + fmt.Sprintf(" — tightened to $%.4f (%.2f%% inside liquidation)", clampedPx, hlLiquidationStopBufferPct)
	case hlLiquidationActionReplaceDeferred:
		detail = preamble + fmt.Sprintf(" — could not re-place at $%.4f; the ORIGINAL stop is still resting and the scheduler will retry next cycle", clampedPx)
	case hlLiquidationActionProtectionLost:
		headline = "**HL POSITION UNPROTECTED**"
		detail = preamble + fmt.Sprintf(" — the old trigger was CANCELLED but the replacement at $%.4f did NOT rest: the position has no exchange-side stop right now. %s.", clampedPx, recovery)
	case hlLiquidationActionUnreconciled:
		if !geometryKnown {
			headline = "**HL POSITION UNPROTECTED**"
			unprotected = true
		}
		detail = preamble + " — the audit did NOT touch the order: this coin's recorded size does not match the on-chain snapshot, so moving a reduce-only trigger could close a peer strategy's real position. Reconcile the coin, then the audit heals it."
	case hlLiquidationActionExited:
		headline = "**HL STOP FILLED — POSITION FLAT**"
		detail = fmt.Sprintf("the replacement trigger at $%.4f FILLED at submit — the position exited immediately, at a price inside the old liquidation price. No stop is needed; nothing is unprotected.", clampedPx)
	case hlLiquidationActionFilledOnChain:
		headline = "**HL STOP ALREADY FILLED**"
		detail = "the ORIGINAL stop already fired on-chain before it could be replaced — nothing was cancelled and there is no order left to replace; the reconciler books the close."
	case hlLiquidationActionOutcomeUnknown:
		headline = "**HL STOP OUTCOME UNKNOWN**"
		detail = preamble + fmt.Sprintf(" — the old trigger was CANCELLED and the replacement at $%.4f returned an outcome that could NOT be read: it may be resting untracked. Recorded state is KEPT and no re-place is attempted; verify the order book on Hyperliquid.", clampedPx)
	case hlLiquidationActionPlacementUnknown:
		detail = fmt.Sprintf("a fresh stop placement at $%.4f returned an outcome that could NOT be read: it may be resting untracked. Nothing was cancelled and nothing will be re-placed automatically; verify the order book on Hyperliquid.", clampedPx)
	case hlLiquidationActionStopRefused:
		headline = "**HL POSITION UNPROTECTED**"
		detail = "the percent stop of the open did not rest, so the position has NO exchange-side stop. No stop is placed automatically; set one with manual-update-sl or close the position"
	case hlLiquidationActionStopUnresolved:
		headline = "**HL PERCENT STOP UNRESOLVED**"
		detail = "the outcome of the percent stop is not proven: it may rest untracked, or the position may have no stop. No second stop is placed; the scheduler looks it up by its client id each minute"
	default:
		detail = preamble
	}
	return headline, detail, unprotected
}

func hlLiquidationArmClampAction(result *HyperliquidStopLossUpdateResult, armOK bool) hlLiquidationAlertAction {
	if armOK && result != nil {
		if result.StopLossOID > 0 {
			return hlLiquidationActionClamped
		}
		if result.StopLossFilledImmediately && result.StopLossTriggerPx > 0 {
			return hlLiquidationActionExited
		}
		if result.StopLossOutcomeUnknown {
			return hlLiquidationActionPlacementUnknown
		}
	}
	return hlLiquidationActionRearmFailed
}

const hlTriggerRoundingTolerancePct = 0.05

func hlTriggerStrictlyTighter(side string, candidate, resting float64) bool {
	if candidate <= 0 || resting <= 0 {
		return false
	}
	slack := resting * (hlTriggerRoundingTolerancePct / 100.0)
	switch side {
	case "long":
		return candidate > resting+slack
	case "short":
		return candidate < resting-slack
	}
	return false
}

func hlProtectionSLTriggerPx(side string, anchor, entryATR, slMult float64) float64 {
	return atrStopLossTriggerPx(side, anchor, entryATR, slMult)
}

func hlClampProtectionSLMult(side string, anchor, entryATR, slMult, liqPx float64) (float64, bool) {
	if liqPx <= 0 || slMult <= 0 || entryATR <= 0 || anchor <= 0 {
		return slMult, false
	}
	if side != "long" && side != "short" {
		return slMult, false
	}
	wouldBe := hlProtectionSLTriggerPx(side, anchor, entryATR, slMult)
	clamped, ok := clampStopInsideLiquidation(side, wouldBe, liqPx)
	if !ok {
		if side == "long" && wouldBe <= 0 {
			clamped = liqPx * (1.0 + hlLiquidationStopBufferPct/100.0)
		} else {
			return slMult, false
		}
	}
	var delta float64
	switch side {
	case "long":
		delta = anchor - clamped
	case "short":
		delta = clamped - anchor
	}
	newMult := delta / entryATR
	if newMult <= 0 || math.IsNaN(newMult) || math.IsInf(newMult, 0) {
		return slMult, false
	}
	if newMult > slMult {
		return slMult, false
	}
	return newMult, true
}

func hlProtectionSLTriggerReachable(side string, anchor, entryATR, slMult, liqPx float64) bool {
	if slMult <= 0 || entryATR <= 0 || anchor <= 0 {
		return false
	}
	if liqPx <= 0 {
		return true
	}
	wouldBe := hlProtectionSLTriggerPx(side, anchor, entryATR, slMult)
	if wouldBe <= 0 {
		return false
	}
	return !stopPastLiquidation(side, wouldBe, liqPx)
}

type hlLiquidationAuditCandidate struct {
	StrategyID          string
	Script              string
	Symbol              string
	Side                string
	Qty                 float64
	VirtualQty          float64
	QtyCapped           bool
	StopLossOID         int64
	StopLossTriggerPx   float64
	LiquidationPx       float64
	StaticScalarOwner   bool
	RearmTriggerPx      float64
	Unprotected         bool
	UnresolvedPlacement bool
	BookConsistent      bool
	PercentStop         bool
	Hold                string
	Auth                hlWriteAuth
}

type hlLiquidationAuditActionKind int

const (
	hlAuditTighten hlLiquidationAuditActionKind = iota
	hlAuditRearm
	hlAuditRefuse
	hlAuditReport
)

type hlLiquidationAuditAction struct {
	Candidate        hlLiquidationAuditCandidate
	Kind             hlLiquidationAuditActionKind
	ClampedTriggerPx float64
}

func planHyperliquidLiquidationAudit(candidates []hlLiquidationAuditCandidate) []hlLiquidationAuditAction {
	var actions []hlLiquidationAuditAction
	for _, c := range candidates {
		if c.Qty <= 0 {
			continue
		}
		switch {
		case c.Hold == stopHoldOperatorCancelled:
		case c.UnresolvedPlacement, c.Hold != "":
			actions = append(actions, hlLiquidationAuditAction{
				Candidate: c, Kind: hlAuditReport, ClampedTriggerPx: c.StopLossTriggerPx,
			})
		case c.Unprotected:
			if !c.StaticScalarOwner || c.RearmTriggerPx <= 0 {
				continue
			}
			kind := hlAuditRearm
			if !c.BookConsistent {
				kind = hlAuditRefuse
			}
			actions = append(actions, hlLiquidationAuditAction{
				Candidate: c, Kind: kind, ClampedTriggerPx: c.RearmTriggerPx,
			})
		default:
			if c.StopLossTriggerPx <= 0 || c.LiquidationPx <= 0 {
				continue
			}
			clamped, ok := clampStopInsideLiquidation(c.Side, c.StopLossTriggerPx, c.LiquidationPx)
			if !ok {
				continue
			}
			kind := hlAuditTighten
			if !c.BookConsistent {
				kind = hlAuditRefuse
			}
			actions = append(actions, hlLiquidationAuditAction{
				Candidate: c, Kind: kind, ClampedTriggerPx: clamped,
			})
		}
	}
	sort.SliceStable(actions, func(i, j int) bool {
		if actions[i].Candidate.StrategyID != actions[j].Candidate.StrategyID {
			return actions[i].Candidate.StrategyID < actions[j].Candidate.StrategyID
		}
		return actions[i].Candidate.Symbol < actions[j].Candidate.Symbol
	})
	return actions
}

func hlLiquidationScalarRearmTriggerPx(sc StrategyConfig, side string, anchor, liqPx float64) float64 {
	trigger := percentStopLossTriggerPx(sc, side, anchor)
	if trigger <= 0 {
		return 0
	}
	if clamped, ok := clampStopInsideLiquidation(side, trigger, liqPx); ok {
		return clamped
	}
	return trigger
}

func hlLiquidationCoinBookConsistent(netVirtualByCoin map[string]float64, ownersByCoin map[string]int, onChainAbsQty map[string]float64) map[string]bool {
	out := make(map[string]bool, len(netVirtualByCoin))
	for coin, netVirtual := range netVirtualByCoin {
		onChain, ok := onChainAbsQty[coin]
		if !ok || onChain <= 1e-9 {
			out[coin] = false
			continue
		}
		out[coin] = math.Abs(netVirtual) <= onChain+1e-9 || ownersByCoin[coin] <= 1
	}
	return out
}

func collectHLLiquidationAuditCandidates(
	strategies []StrategyConfig,
	state *AppState,
	hlLiquidationPx map[string]float64,
	hlNetSideByCoin map[string]string,
	hlOnChainAbsQty map[string]float64,
	mu *sync.RWMutex,
) []hlLiquidationAuditCandidate {
	if state == nil {
		return nil
	}
	var liveHL []StrategyConfig
	for _, sc := range withoutQuoteOwned(strategies, nil) {
		if sc.Platform != "hyperliquid" || (sc.Type != "perps" && sc.Type != "manual") || !hyperliquidIsLive(sc.Args) {
			continue
		}
		liveHL = append(liveHL, sc)
	}
	var out []hlLiquidationAuditCandidate
	type hlAuditPeerSnap struct {
		peers []hlShareBook
		opp   float64
		armed bool
	}
	var snaps []hlAuditPeerSnap
	virtualByCoin := make(map[string]float64)
	ownersByCoin := make(map[string]int)
	mu.RLock()
	for _, sc := range strategies {
		if sc.Platform != "hyperliquid" {
			continue
		}
		if sc.Type != "perps" && sc.Type != "manual" {
			continue
		}
		if !hyperliquidIsLive(sc.Args) {
			continue
		}
		ss, ok := state.Strategies[sc.ID]
		if !ok || ss == nil {
			continue
		}
		for symbol, pos := range ss.Positions {
			if pos == nil || pos.Quantity <= 0 {
				continue
			}
			if pos.Side != "long" && pos.Side != "short" {
				continue
			}
			if pos.HedgeFor != "" {
				continue
			}
			if pos.Side == "short" {
				virtualByCoin[symbol] -= pos.Quantity
			} else {
				virtualByCoin[symbol] += pos.Quantity
			}
			ownersByCoin[symbol]++

			percentStop, hold := pos.StopOverride != nil, stopOverrideHold(pos)
			staticScalar := !scaleInLiveProtectionResizable(sc) || percentStop
			armed := pos.StopLossTriggerPx > 0
			unprotected := pos.StopLossOID == 0 && pos.StopLossTriggerPx <= 0
			unresolvedPlacement := (pos.StopLossOID == 0 && armed) || hold == stopHoldRefused || hold == stopHoldUnresolved
			if hold == stopHoldOperatorCancelled && unprotected {
				continue
			}
			if !armed && !unprotected {
				continue
			}
			if unprotected && !staticScalar {
				continue
			}
			peers, opp := hlPeerBookListOnCoin(state.Strategies, liveHL, symbol, sc.ID, pos.Side)
			snap := hlAuditPeerSnap{peers: peers, opp: opp, armed: hlBookArmed(pos)}
			if unresolvedPlacement {
				out = append(out, hlLiquidationAuditCandidate{
					StrategyID:          sc.ID,
					Script:              sc.Script,
					Auth:                hlStrategyWriteAuth(sc, symbol, hlWriteStop),
					Symbol:              symbol,
					Side:                pos.Side,
					Qty:                 pos.Quantity,
					VirtualQty:          pos.Quantity,
					QtyCapped:           false,
					StopLossOID:         0,
					StopLossTriggerPx:   pos.StopLossTriggerPx,
					StaticScalarOwner:   staticScalar,
					UnresolvedPlacement: true,
					PercentStop:         percentStop,
					Hold:                hold,
				})
				snaps = append(snaps, snap)
				continue
			}
			liqPx := hlLiquidationPxForSide(hlLiquidationPx, hlNetSideByCoin, symbol, pos.Side)
			if armed && liqPx <= 0 {
				continue
			}
			sideConfirmed := hlNetSideByCoin[symbol] == pos.Side
			if unprotected && !sideConfirmed {
				continue
			}
			rearmPx := 0.0
			if unprotected {
				rearmPx = hlLiquidationScalarRearmTriggerPx(sc, pos.Side, pos.riskAnchorPrice(), liqPx)
			}
			if unprotected && percentStop {
				rearmPx, _ = clampStopInsideLiquidation(pos.Side, pos.StopOverride.LastTriggerPx, liqPx)
			}
			out = append(out, hlLiquidationAuditCandidate{
				StrategyID:        sc.ID,
				Script:            sc.Script,
				Auth:              hlStrategyWriteAuth(sc, symbol, hlWriteStop),
				Symbol:            symbol,
				Side:              pos.Side,
				Qty:               pos.Quantity,
				VirtualQty:        pos.Quantity,
				QtyCapped:         false,
				StopLossOID:       pos.StopLossOID,
				StopLossTriggerPx: pos.StopLossTriggerPx,
				LiquidationPx:     liqPx,
				StaticScalarOwner: staticScalar,
				RearmTriggerPx:    rearmPx,
				PercentStop:       percentStop,
				Unprotected:       unprotected,
			})
			snaps = append(snaps, snap)
		}
	}
	mu.RUnlock()

	consistent := hlLiquidationCoinBookConsistent(virtualByCoin, ownersByCoin, hlOnChainAbsQty)
	share := currentHLCycleShare()
	kept := out[:0]
	for i := range out {
		out[i].BookConsistent = consistent[out[i].Symbol]
		var q hlStopQty
		if share != nil {
			q = share.StopQty(StrategyConfig{ID: out[i].StrategyID}, out[i].Symbol, out[i].Side, out[i].VirtualQty, snaps[i].armed, snaps[i].peers, snaps[i].opp)
		} else {
			q = hlQtyFromAccountMaps(out[i].Symbol, out[i].Side, out[i].VirtualQty, snaps[i].armed, snaps[i].peers, snaps[i].opp, hlOnChainAbsQty, hlNetSideByCoin)
		}
		if (out[i].Unprotected || out[i].UnresolvedPlacement) && q.Known && q.Fresh && q.Qty <= hlSharedCloseQtyTolerance {
			continue
		}
		if q.Known && q.Fresh {
			out[i].Qty = q.Qty
			out[i].QtyCapped = q.Capped
		}
		kept = append(kept, out[i])
	}
	return kept
}

type hlLiquidationReplaceOutcome int

const (
	hlReplaceDeferred hlLiquidationReplaceOutcome = iota
	hlReplacePlaced
	hlReplaceFilled
	hlReplaceFilledExternally
	hlReplaceProtectionLost
	hlReplaceOutcomeUnknown
)

func hlLiquidationClampReplace(candidate hlLiquidationAuditCandidate, clampedTriggerPx float64, logger *StrategyLogger, notifier *MultiNotifier, book func(oid int64, trigger float64)) (*HyperliquidStopLossUpdateResult, hlLiquidationReplaceOutcome) {
	if clampedTriggerPx <= 0 || candidate.Qty <= 0 {
		return nil, hlReplaceDeferred
	}
	if candidate.StopLossOID > 0 && hlStopPlaceUnread(candidate.Symbol, candidate.StopLossOID) {
		released, adopted, alert := hlReleaseUnreadableStop(candidate.Script, candidate.Symbol, candidate.Side, candidate.StopLossOID, candidate.Qty, clampedTriggerPx)
		if alert != "" {
			if logger != nil {
				logger.Error("CRITICAL: %s", alert)
			}
			hlStopReplaceNotifyOnce(candidate.StrategyID+"|unread-end|"+candidate.Symbol+"|"+strconv.FormatInt(candidate.StopLossOID, 10), notifier, alert)
		}
		if !released {
			return &HyperliquidStopLossUpdateResult{StopLossOutcomeUnknown: true, StopLossOldStillOpen: true}, hlReplaceOutcomeUnknown
		}
		if adopted != nil && !hlTriggerStrictlyTighter(candidate.Side, clampedTriggerPx, adopted.StopLossTriggerPx) {
			return adopted, hlReplacePlaced
		}
		if adopted != nil {
			oldOID := candidate.StopLossOID
			if adopted.CancelStopLossError != "" {
				msg := fmt.Sprintf("**HL STOP CANCEL FAILED** [%s] %s old trigger OID %d may still be resting while new trigger OID %d was placed. Error: %s",
					candidate.StrategyID, candidate.Symbol, oldOID, adopted.StopLossOID, adopted.CancelStopLossError)
				hlStopReplaceNotifyOnce(candidate.StrategyID+"|cancel|"+candidate.Symbol+"|"+strconv.FormatInt(oldOID, 10), notifier, msg)
			}
			candidate.StopLossOID = adopted.StopLossOID
			if book != nil {
				book(adopted.StopLossOID, adopted.StopLossTriggerPx)
			}
		}
	}
	cancelSent := candidate.StopLossOID
	stamp := func(r *HyperliquidStopLossUpdateResult, o hlLiquidationReplaceOutcome) (*HyperliquidStopLossUpdateResult, hlLiquidationReplaceOutcome) {
		if r != nil {
			r.SentCancelOID = cancelSent
		}
		return r, o
	}
	unlock := lockHyperliquidTrailingUpdate(candidate.Symbol)
	defer unlock()

	result, stderr, err := runHyperliquidUpdateStopLossFunc(candidate.Auth, candidate.Script, candidate.Symbol, candidate.Side, candidate.Qty, clampedTriggerPx, candidate.StopLossOID)
	if stderr != "" && logger != nil {
		logger.Info("liquidation-clamp SL replace stderr: %s", stderr)
	}
	if err != nil {
		if logger != nil {
			logger.Error("Liquidation-clamp SL replace failed for %s: %v", candidate.Symbol, err)
		}
		return stamp(result, hlReplaceDeferred)
	}
	if result == nil {
		if logger != nil {
			logger.Error("Liquidation-clamp SL replace returned no result for %s", candidate.Symbol)
		}
		return stamp(nil, hlReplaceDeferred)
	}
	if result.Error != "" {
		if result.CancelStopLossSucceeded {
			if result.StopLossOutcomeUnknown {
				if logger != nil {
					logger.Error("CRITICAL: liquidation-clamp cancelled SL OID=%d for %s and the replacement's outcome could NOT be read — it may be resting untracked: %s", candidate.StopLossOID, candidate.Symbol, result.Error)
				}
				return stamp(result, hlReplaceOutcomeUnknown)
			}
			if logger != nil {
				logger.Error("CRITICAL: liquidation-clamp cancelled SL OID=%d for %s and the subprocess failed before placing — the position has NO exchange-side stop: %s", candidate.StopLossOID, candidate.Symbol, result.Error)
			}
			return stamp(result, hlReplaceProtectionLost)
		}
		if result.StopLossOutcomeUnknown {
			if logger != nil {
				logger.Error("CRITICAL: liquidation-clamp placement for %s returned an error and its outcome could NOT be read — it may be resting untracked: %s", candidate.Symbol, result.Error)
			}
			return stamp(result, hlReplaceOutcomeUnknown)
		}
		if logger != nil {
			logger.Error("Liquidation-clamp SL replace returned error for %s: %s", candidate.Symbol, result.Error)
		}
		return stamp(result, hlReplaceDeferred)
	}
	if result.OpenOrderCheckError != "" {
		if logger != nil {
			logger.Warn("Liquidation-clamp SL replace deferred for %s (open-order lookup failed): %s", candidate.Symbol, result.OpenOrderCheckError)
		}
		return stamp(result, hlReplaceDeferred)
	}
	if result.StopLossFilledExternally {
		if logger != nil {
			logger.Warn("Liquidation-clamp: SL OID=%d for %s already filled on-chain — reconciler will book the close", candidate.StopLossOID, candidate.Symbol)
		}
		return stamp(result, hlReplaceFilledExternally)
	}
	if result.StopLossError != "" {
		if isHLOpenOrderCapRejection(result.StopLossError) {
			if logger != nil {
				logger.Error("CRITICAL: HL open-order-cap rejected the liquidation-clamp SL replace for %s: %s", candidate.Symbol, result.StopLossError)
			}
		} else if logger != nil {
			logger.Warn("Liquidation-clamp SL placement failed (non-fatal) for %s: %s", candidate.Symbol, result.StopLossError)
		}
	}
	switch {
	case result.StopLossFilledImmediately && result.StopLossTriggerPx > 0:
		if logger != nil {
			logger.Warn("Liquidation-clamp SL filled at submit for %s — position exited inside the liquidation price", candidate.Symbol)
		}
		return stamp(result, hlReplaceFilled)
	case result.StopLossOID > 0:
		return stamp(result, hlReplacePlaced)
	case result.StopLossOutcomeUnknown:
		if logger != nil {
			logger.Error("CRITICAL: liquidation-clamp SL for %s (old OID=%d) could not read the placement's outcome — it may be resting untracked; recorded state kept", candidate.Symbol, candidate.StopLossOID)
		}
		return stamp(result, hlReplaceOutcomeUnknown)
	case result.CancelStopLossSucceeded:
		if logger != nil {
			logger.Error("CRITICAL: liquidation-clamp cancelled SL OID=%d for %s but the replacement did not rest — the position has NO exchange-side stop", candidate.StopLossOID, candidate.Symbol)
		}
		return stamp(result, hlReplaceProtectionLost)
	}
	return stamp(result, hlReplaceDeferred)
}

func hlLiquidationMayRetryReplace(result *HyperliquidStopLossUpdateResult) bool {
	return result != nil && !result.StopLossOutcomeUnknown
}

func hlLiquidationRetryPlace(candidate hlLiquidationAuditCandidate, clampedTriggerPx float64, logger *StrategyLogger) (*HyperliquidStopLossUpdateResult, hlLiquidationReplaceOutcome) {
	if clampedTriggerPx <= 0 || candidate.Qty <= 0 {
		return nil, hlReplaceDeferred
	}
	unlock := lockHyperliquidTrailingUpdate(candidate.Symbol)
	defer unlock()
	return hlLiquidationPlaceFresh(candidate.Auth, candidate.Script, candidate.Symbol, candidate.Side, candidate.Qty, clampedTriggerPx, logger)
}

func hlLiquidationPlaceFresh(auth hlWriteAuth, script, symbol, side string, qty, triggerPx float64, logger *StrategyLogger) (*HyperliquidStopLossUpdateResult, hlLiquidationReplaceOutcome) {
	if triggerPx <= 0 || qty <= 0 {
		return nil, hlReplaceDeferred
	}
	result, stderr, err := runHyperliquidUpdateStopLossFunc(auth, script, symbol, side, qty, triggerPx, 0)
	if stderr != "" && logger != nil {
		logger.Info("liquidation-clamp SL retry stderr: %s", stderr)
	}
	if err != nil {
		if logger != nil {
			logger.Error("Liquidation-clamp SL retry failed for %s: %v", symbol, err)
		}
		return result, hlReplaceDeferred
	}
	if result == nil {
		return nil, hlReplaceDeferred
	}
	switch {
	case result.StopLossFilledImmediately && result.StopLossTriggerPx > 0:
		return result, hlReplaceFilled
	case result.StopLossOID > 0:
		if logger != nil {
			logger.Warn("Liquidation-clamp SL retry rested for %s at $%.4f after the first placement was rejected", symbol, result.StopLossTriggerPx)
		}
		return result, hlReplacePlaced
	case result.StopLossOutcomeUnknown:
		if logger != nil {
			logger.Error("CRITICAL: liquidation-clamp SL retry's outcome could NOT be read for %s — it may be resting untracked", symbol)
		}
		return result, hlReplaceOutcomeUnknown
	case result.Error != "", result.OpenOrderCheckError != "", result.StopLossError != "":
		if logger != nil && result.StopLossError != "" {
			logger.Error("CRITICAL: liquidation-clamp SL retry did not rest for %s: %s — the position has NO exchange-side stop", symbol, result.StopLossError)
		}
		return result, hlReplaceDeferred
	}
	return result, hlReplaceDeferred
}

type hlLiquidationPendingAlert struct {
	sc        StrategyConfig
	symbol    string
	side      string
	triggerPx float64
	clampedPx float64
	liqPx     float64
	action    hlLiquidationAlertAction
	logger    *StrategyLogger

	percentStop bool
}

type hlLiquidationAuditResult struct {
	ImmediateFills int
	CloseDetails   []hlLiquidationCloseDetail
	StateMutations int
}

type hlLiquidationCloseDetail struct {
	SC     StrategyConfig
	Symbol string
	FillPx float64
	Detail string
}

func sendAuditCloseAlerts(details []hlLiquidationCloseDetail, state map[string]*StrategyState, mu *sync.RWMutex, notifier *MultiNotifier, rc *RegimeConfig) {
	counts := make(map[string]int, len(details))
	scByID := make(map[string]StrategyConfig, len(details))
	order := make([]string, 0, len(details))
	for _, cd := range details {
		if _, seen := counts[cd.SC.ID]; !seen {
			order = append(order, cd.SC.ID)
			scByID[cd.SC.ID] = cd.SC
		}
		counts[cd.SC.ID]++
	}
	for _, id := range order {
		sendTradeAlerts(scByID[id], state[id], counts[id], mu, notifier, rc)
	}
}

func applyAuditStopUpdate(res *hlLiquidationAuditResult, ss *StrategyState, symbol, side string, prevSLOID int64, placedQty float64, result *HyperliquidStopLossUpdateResult, logger *StrategyLogger) (bool, float64) {
	var beforeOID int64
	var beforeTriggerPx float64
	var beforeNormalizePending bool
	if ss != nil {
		if pos, ok := ss.Positions[symbol]; ok && pos != nil {
			beforeOID = pos.StopLossOID
			beforeTriggerPx = pos.StopLossTriggerPx
			beforeNormalizePending = pos.RatchetFallbackNormalizePending
		}
	}
	immediateFill, fillPx := applyTrailingStopUpdateResult(ss, symbol, side, prevSLOID, 0, true, result, "liquidation_clamp_sl_immediate", logger, placedQty)
	if immediateFill {
		res.StateMutations++
		return true, fillPx
	}
	if ss != nil {
		if pos, ok := ss.Positions[symbol]; ok && pos != nil {
			if pos.StopLossOID != beforeOID || pos.StopLossTriggerPx != beforeTriggerPx || pos.RatchetFallbackNormalizePending != beforeNormalizePending {
				res.StateMutations++
			}
		}
	}
	return false, fillPx
}

func runHyperliquidLiquidationAudit(
	strategies []StrategyConfig,
	state *AppState,
	hlLiquidationPx map[string]float64,
	hlNetSideByCoin map[string]string,
	hlOnChainAbsQty map[string]float64,
	snapshotFetched bool,
	mu *sync.RWMutex,
	notifier *MultiNotifier,
	now time.Time,
) hlLiquidationAuditResult {
	var res hlLiquidationAuditResult
	if !snapshotFetched {
		return res
	}
	candidates := collectHLLiquidationAuditCandidates(strategies, state, hlLiquidationPx, hlNetSideByCoin, hlOnChainAbsQty, mu)
	for _, c := range candidates {
		if !c.Unprotected && !c.UnresolvedPlacement && !stopPastLiquidation(c.Side, c.StopLossTriggerPx, c.LiquidationPx) {
			clearHLLiquidationAlert(c.StrategyID, c.Symbol)
		}
	}
	actions := planHyperliquidLiquidationAudit(candidates)
	if len(actions) == 0 {
		return res
	}
	for _, c := range candidates {
		if c.QtyCapped {
			(&StrategyLogger{stratID: c.StrategyID, writer: os.Stderr}).Warn("Liquidation-clamp SL re-arm: %s capped by on-chain size (virtual %.6f > on-chain %.6f)", c.Symbol, c.VirtualQty, c.Qty)
		}
	}
	byID := make(map[string]StrategyConfig, len(strategies))
	for _, sc := range strategies {
		byID[sc.ID] = sc
	}

	var pending []hlLiquidationPendingAlert
	for _, act := range actions {
		c := act.Candidate
		sc, ok := byID[c.StrategyID]
		if !ok {
			continue
		}
		logger := &StrategyLogger{stratID: sc.ID, writer: os.Stderr}
		if act.Kind == hlAuditRefuse {
			logger.Error("CRITICAL: #1450 audit refused to touch %s — recorded size across live strategies exceeds the on-chain snapshot", c.Symbol)
			pending = append(pending, hlLiquidationPendingAlert{
				sc: sc, symbol: c.Symbol, side: c.Side,
				triggerPx: c.StopLossTriggerPx, clampedPx: act.ClampedTriggerPx, liqPx: c.LiquidationPx,
				action: hlLiquidationActionUnreconciled, logger: logger,
			})
			continue
		}
		if act.Kind == hlAuditReport {
			report := hlLiquidationActionPlacementUnknown
			switch c.Hold {
			case stopHoldRefused:
				report = hlLiquidationActionStopRefused
			case stopHoldUnresolved:
				report = hlLiquidationActionStopUnresolved
			}
			pending = append(pending, hlLiquidationPendingAlert{
				sc: sc, symbol: c.Symbol, side: c.Side,
				triggerPx: c.StopLossTriggerPx, clampedPx: act.ClampedTriggerPx, liqPx: c.LiquidationPx,
				action: report, logger: logger, percentStop: c.PercentStop,
			})
			continue
		}
		mutationsBefore := res.StateMutations
		booked := false
		result, outcome := hlLiquidationClampReplace(c, act.ClampedTriggerPx, logger, notifier, func(oid int64, trigger float64) {
			mu.Lock()
			if ss := state.Strategies[c.StrategyID]; ss != nil {
				if p := ss.Positions[c.Symbol]; p != nil {
					p.StopLossOID = oid
					if trigger > 0 {
						p.StopLossTriggerPx = trigger
					}
					noteMovedStopTrigger(p)
					booked = true
				}
			}
			mu.Unlock()
		})
		cancelOID := c.StopLossOID
		if result != nil && result.SentCancelOID > 0 {
			cancelOID = result.SentCancelOID
		}
		action := hlLiquidationActionClamped
		if act.Kind == hlAuditRearm {
			action = hlLiquidationActionRearmed
		}
		switch outcome {
		case hlReplaceDeferred:
			action = hlLiquidationActionReplaceDeferred
			if act.Kind == hlAuditRearm {
				action = hlLiquidationActionRearmFailed
			}
		case hlReplaceFilledExternally:
			action = hlLiquidationActionFilledOnChain
		case hlReplaceOutcomeUnknown:
			action = hlLiquidationActionOutcomeUnknown
			if c.StopLossOID == 0 || (result != nil && result.StopLossOldStillOpen) {
				action = hlLiquidationActionPlacementUnknown
			}
			mu.Lock()
			if immediateFill, fillPx := applyAuditStopUpdate(&res, state.Strategies[c.StrategyID], c.Symbol, c.Side, cancelOID, c.Qty, result, logger); immediateFill {
				res.ImmediateFills++
				action = hlLiquidationActionExited
				logger.Warn("Liquidation-clamp SL booked an immediate close for %s @ $%.4f", c.Symbol, fillPx)
				res.CloseDetails = append(res.CloseDetails, hlLiquidationCloseDetail{
					SC: sc, Symbol: c.Symbol, FillPx: fillPx,
					Detail: fmt.Sprintf("[%s] LIQUIDATION-CLAMP SL %s @ $%.2f", sc.ID, c.Symbol, fillPx),
				})
			}
			mu.Unlock()
		case hlReplaceProtectionLost:
			action = hlLiquidationActionProtectionLost
			clearDeadState := true
			if hlLiquidationMayRetryReplace(result) {
				retryResult, retryOutcome := hlLiquidationRetryPlace(c, act.ClampedTriggerPx, logger)
				switch retryOutcome {
				case hlReplacePlaced, hlReplaceFilled:
					if retryOutcome == hlReplaceFilled {
						action = hlLiquidationActionExited
					} else {
						action = hlLiquidationActionClamped
					}
					clearDeadState = false
					mu.Lock()
					immediateFill, fillPx := applyAuditStopUpdate(&res, state.Strategies[c.StrategyID], c.Symbol, c.Side, c.StopLossOID, c.Qty, retryResult, logger)
					mu.Unlock()
					if immediateFill {
						res.ImmediateFills++
						logger.Warn("Liquidation-clamp SL retry booked an immediate close for %s @ $%.4f", c.Symbol, fillPx)
						res.CloseDetails = append(res.CloseDetails, hlLiquidationCloseDetail{
							SC: sc, Symbol: c.Symbol, FillPx: fillPx,
							Detail: fmt.Sprintf("[%s] LIQUIDATION-CLAMP SL %s @ $%.2f", sc.ID, c.Symbol, fillPx),
						})
					}
				case hlReplaceOutcomeUnknown:
					action = hlLiquidationActionOutcomeUnknown
					clearDeadState = false
				default:
				}
			}
			if clearDeadState {
				mu.Lock()
				if immediateFill, fillPx := applyAuditStopUpdate(&res, state.Strategies[c.StrategyID], c.Symbol, c.Side, cancelOID, c.Qty, result, logger); immediateFill {
					res.ImmediateFills++
					logger.Warn("Liquidation-clamp SL booked an immediate close for %s @ $%.4f", c.Symbol, fillPx)
					res.CloseDetails = append(res.CloseDetails, hlLiquidationCloseDetail{
						SC: sc, Symbol: c.Symbol, FillPx: fillPx,
						Detail: fmt.Sprintf("[%s] LIQUIDATION-CLAMP SL %s @ $%.2f", sc.ID, c.Symbol, fillPx),
					})
				}
				mu.Unlock()
			}
		case hlReplacePlaced, hlReplaceFilled:
			if outcome == hlReplaceFilled {
				action = hlLiquidationActionExited
			}
			if result != nil && result.CancelStopLossError != "" && (result.StopLossOID > 0 || (result.StopLossFilledImmediately && result.StopLossTriggerPx > 0)) {
				msg := fmt.Sprintf("**HL STOP CANCEL FAILED** [%s] %s old trigger OID %d may still be resting while the replacement filled or rested (new OID %d). Error: %s",
					sc.ID, c.Symbol, cancelOID, result.StopLossOID, result.CancelStopLossError)
				hlStopReplaceNotifyOnce(sc.ID+"|cancel|"+c.Symbol+"|"+strconv.FormatInt(cancelOID, 10), notifier, msg)
			}
			mu.Lock()
			ss := state.Strategies[c.StrategyID]
			immediateFill, fillPx := applyAuditStopUpdate(&res, ss, c.Symbol, c.Side, cancelOID, c.Qty, result, logger)
			mu.Unlock()
			if immediateFill {
				res.ImmediateFills++
				logger.Warn("Liquidation-clamp SL booked an immediate close for %s @ $%.4f", c.Symbol, fillPx)
				res.CloseDetails = append(res.CloseDetails, hlLiquidationCloseDetail{
					SC: sc, Symbol: c.Symbol, FillPx: fillPx,
					Detail: fmt.Sprintf("[%s] LIQUIDATION-CLAMP SL %s @ $%.2f", sc.ID, c.Symbol, fillPx),
				})
			}
		}
		if act.Kind == hlAuditRearm && c.PercentStop && result != nil && result.StopLossError != "" && result.StopLossOID <= 0 && !result.StopLossFilledImmediately && !result.StopLossOutcomeUnknown {
			mu.Lock()
			if ss := state.Strategies[c.StrategyID]; ss != nil {
				if p := ss.Positions[c.Symbol]; p != nil && p.StopOverride != nil && p.StopLossOID == 0 {
					p.StopOverride = p.StopOverride.held(stopHoldRefused, result.StopLossError)
					booked = true
					action = hlLiquidationActionStopRefused
				}
			}
			mu.Unlock()
		}
		if booked && res.StateMutations == mutationsBefore {
			res.StateMutations++
		}
		pending = append(pending, hlLiquidationPendingAlert{
			sc: sc, symbol: c.Symbol, side: c.Side,
			triggerPx: c.StopLossTriggerPx, clampedPx: act.ClampedTriggerPx, liqPx: c.LiquidationPx,
			action: action, logger: logger, percentStop: c.PercentStop,
		})
	}

	for _, p := range pending {
		recovery := hlLiquidationUnprotectedRecovery(p.sc)
		if p.percentStop {
			recovery = hlPercentStopRecovery
		}
		notifyHLStopPastLiquidationAs(p.sc, p.symbol, p.side, p.triggerPx, p.clampedPx, p.liqPx, p.action, recovery, notifier, p.logger, now)
	}
	return res
}

func buildHLLiquidationMaps(hlPositions []HLPosition) (onChainAbsQty map[string]float64, liquidationPx map[string]float64, netSideByCoin map[string]string) {
	onChainAbsQty = make(map[string]float64, len(hlPositions))
	liquidationPx = make(map[string]float64, len(hlPositions))
	netSideByCoin = make(map[string]string, len(hlPositions))
	for _, p := range hlPositions {
		sz := p.Size
		if sz < 0 {
			sz = -sz
		}
		if sz > 1e-9 {
			onChainAbsQty[p.Coin] = sz
			if p.Size < 0 {
				netSideByCoin[p.Coin] = "short"
			} else {
				netSideByCoin[p.Coin] = "long"
			}
			if p.LiquidationPx > 0 {
				liquidationPx[p.Coin] = p.LiquidationPx
			}
		}
	}
	return onChainAbsQty, liquidationPx, netSideByCoin
}

const liquidationAuditMinIntervalSeconds = 60

func liquidationAuditIntervalSeconds(strategies []StrategyConfig, intervals map[string]int) int {
	best := 0
	for _, sc := range strategies {
		if sc.Platform != "hyperliquid" {
			continue
		}
		if sc.Type != "perps" && sc.Type != "manual" {
			continue
		}
		if !hyperliquidIsLive(sc.Args) {
			continue
		}
		if iv := intervals[sc.ID]; iv > 0 && (best == 0 || iv < best) {
			best = iv
		}
	}
	if best == 0 {
		return 0
	}
	if half := best / 2; half > liquidationAuditMinIntervalSeconds {
		return half
	}
	return liquidationAuditMinIntervalSeconds
}

func flushOffCycleLiquidationAuditState(state *AppState, cfg *Config, store *StateStore, mu *sync.RWMutex, mutations int, dirty bool, force bool) bool {
	if mutations <= 0 && !dirty && !force {
		return dirty
	}
	mu.Lock()
	outcomes := store.SaveAll(state)
	mu.Unlock()
	failed := false
	for _, out := range sortedPartitionErrors(outcomes) {
		if out.err == nil {
			continue
		}
		failed = true
		fmt.Printf("[CRITICAL] Save state failed after off-cycle liquidation audit for the %s scope (%d/3): %v\n",
			partitionLabel(out.part), store.saveFailures(out.part), out.err)
	}
	return failed
}

func runOffCycleLiquidationAudit(strategies []StrategyConfig, state *AppState, store *StateStore, mu *sync.RWMutex, notifier *MultiNotifier, logMgr *LogManager, rc *RegimeConfig) int {
	hlAddr := os.Getenv("HYPERLIQUID_ACCOUNT_ADDRESS")
	if hlAddr == "" {
		return 0
	}
	_, hlPositions, err := fetchHyperliquidState(hlAddr)
	if err != nil {
		fmt.Printf("[WARN] #1450 off-cycle liquidation audit: clearinghouseState fetch failed: %v\n", err)
		return 0
	}
	hlOnChainAbsQty, hlLiquidationPx, hlNetSideByCoin := buildHLLiquidationMaps(hlPositions)
	auditRes := runHyperliquidLiquidationAudit(strategies, state, hlLiquidationPx, hlNetSideByCoin, hlOnChainAbsQty, true, mu, notifier, time.Now().UTC())
	if auditRes.ImmediateFills == 0 {
		return auditRes.StateMutations
	}
	fmt.Printf("[WARN] #1450 liquidation audit: %d position(s) exited on a clamped stop this cycle\n", auditRes.ImmediateFills)
	priceCoins := make(map[string]bool)
	for _, cd := range auditRes.CloseDetails {
		if chKey := notifier.resolveChannelKey(cd.SC.Platform, cd.SC.Type, isLiveArgs(cd.SC.Args), cd.SC.PaperSource); chKey != "" {
			notifier.SendToChannel(cd.SC.Platform, cd.SC.Type, fmt.Sprintf("**#1450 off-cycle liquidation audit**\n%s", cd.Detail))
		}
		priceCoins[cd.Symbol] = true
		if HedgeEnabled(cd.SC) && hedgeCoin(cd.SC) != "" {
			priceCoins[hedgeCoin(cd.SC)] = true
		}
	}
	sendAuditCloseAlerts(auditRes.CloseDetails, state.Strategies, mu, notifier, rc)
	prices := make(map[string]float64)
	coins := make([]string, 0, len(priceCoins))
	for c := range priceCoins {
		coins = append(coins, c)
	}
	sort.Strings(coins)
	if marks, err := fetchHyperliquidMids(coins); err != nil {
		fmt.Printf("[WARN] #1450 off-cycle liquidation audit: mark fetch failed for %v — hedge sync will use fallback pricing\n", coins)
	} else {
		prices = marks
	}
	if n := convergeHedgesAfterAuditClose(auditRes.CloseDetails, state.Strategies, mu, store, prices, notifier, logMgr.GetStrategyLogger); n > 0 {
		fmt.Printf("[WARN] #1450 liquidation audit: converged %d hedge leg(s) post-close\n", n)
	}
	return auditRes.StateMutations
}
