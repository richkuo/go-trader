package main

import (
	"fmt"
	"sort"
	"strings"
	"sync"
)

var (
	hlProtectionSyncLocksMu sync.Mutex
	hlProtectionSyncLocks   = map[string]*sync.Mutex{}
)

func lockHyperliquidProtectionSync(symbol string) func() {
	hlProtectionSyncLocksMu.Lock()
	m := hlProtectionSyncLocks[symbol]
	if m == nil {
		m = &sync.Mutex{}
		hlProtectionSyncLocks[symbol] = m
	}
	hlProtectionSyncLocksMu.Unlock()
	m.Lock()
	return m.Unlock
}

// hlProtectionGuardMode names how an owner of the protection sync reacts to a
// queued manual action. The default skips the whole sync so the daemon never
// plans from a book the queued row has not repaired yet. The failed-close owner
// re-arms the stop-loss leg regardless: its cycle just cancelled the stop and
// cleared the cancelled ids from memory, so it cannot duplicate a queued row's
// orders, and leaving the position with no exchange-side stop for a whole cycle
// is the worse outcome.
type hlProtectionGuardMode int

const (
	hlProtectionGuardFull hlProtectionGuardMode = iota
	hlProtectionGuardStopLegAfterFailedClose
	hlProtectionGuardFullHoldRegime
)

// hlProtectionGuardAlertAfterBlocks is the number of consecutive blocked syncs
// for one strategy and symbol that turns the skip into an operator alert. One
// skip is the ordinary hand-off from an operator command whose row the next
// cycle-top drain adopts; a run of them means the row is not being adopted and
// the position is going unmaintained.
const hlProtectionGuardAlertAfterBlocks = 3

var (
	hlProtectionGuardMu      sync.Mutex
	hlProtectionGuardBlocks  = map[string]int{}
	hlProtectionGuardAlerted = map[string]bool{}
)

func hlProtectionGuardKey(strategyID, symbol string) string {
	return strategyID + "|" + symbol
}

func recordHLProtectionGuardBlock(strategyID, symbol string) (int, bool) {
	key := hlProtectionGuardKey(strategyID, symbol)
	hlProtectionGuardMu.Lock()
	defer hlProtectionGuardMu.Unlock()
	hlProtectionGuardBlocks[key]++
	count := hlProtectionGuardBlocks[key]
	if count < hlProtectionGuardAlertAfterBlocks || hlProtectionGuardAlerted[key] {
		return count, false
	}
	hlProtectionGuardAlerted[key] = true
	return count, true
}

func clearHLProtectionGuardBlocks(strategyID, symbol string) {
	key := hlProtectionGuardKey(strategyID, symbol)
	hlProtectionGuardMu.Lock()
	delete(hlProtectionGuardBlocks, key)
	delete(hlProtectionGuardAlerted, key)
	hlProtectionGuardMu.Unlock()
}

func notifyHLProtectionGuardStall(notifier *MultiNotifier, sc StrategyConfig, symbol, reason string, blocks int) string {
	msg := fmt.Sprintf("CRITICAL: [%s] %s: reduce-only stop-loss and take-profit placement has been skipped for %d consecutive protection syncs because %s. The position holds no maintained exchange-side protection. Drain or clear the queued manual action, then verify the open orders on Hyperliquid.",
		sc.ID, symbol, blocks, reason)
	if notifier != nil && notifier.HasBackends() {
		notifier.SendToAllChannels(msg)
		notifier.SendOwnerDM(msg)
	}
	return msg
}

func guardHyperliquidProtectionSync(db *StateDB, strategyID, symbol string) (func(), string) {
	if db == nil {
		return func() {}, ""
	}
	unlock, err := acquireManualActionFileLockWithWait(db.path, 0)
	if err != nil {
		return nil, fmt.Sprintf("the manual-action lock could not be taken (%v)", err)
	}
	pending, err := pendingManualActionExists(singleFileStore(db), strategyID, symbol, "open", "add", "close", "update-sl", "cancel-sl", "restore-tp")
	if err != nil {
		unlock()
		return nil, fmt.Sprintf("the queued manual actions could not be read (%v)", err)
	}
	if pending {
		unlock()
		return nil, "a position-changing manual action is queued and not yet applied"
	}
	return unlock, ""
}

type hlProtectionPlan struct {
	Symbol            string
	Side              string
	Size              float64
	AvgCost           float64
	EntryATR          float64
	StopLossATRMult   float64
	StopLossTriggerPx float64
	PreserveMovedStop bool
	StopLossOID       int64
	Tiers             []hlProtectionTier
	TPOIDs            []int64
	TPArmedTiers      []bool
	ForceSLReplace    bool
	OwnStop           bool
	ForceTPReplace    []bool
	CancelTPOIDs      []int64
}

func buildHyperliquidProtectionPlan(sc StrategyConfig, pos *Position, liquidationPx float64) (hlProtectionPlan, bool) {
	if (sc.Type != "perps" && sc.Type != "manual") || sc.Platform != "hyperliquid" || pos == nil {
		return hlProtectionPlan{}, false
	}
	if pos.Symbol == "" || pos.Quantity <= 0 || pos.AvgCost <= 0 || pos.EntryATR <= 0 {
		return hlProtectionPlan{}, false
	}
	if pos.Side != "long" && pos.Side != "short" {
		return hlProtectionPlan{}, false
	}
	atrRegime := protectionATRRegimeLabel(pos, sc)
	slMult := 0.0
	if v, ok := unifiedCloseStopLossATR(sc, atrRegime); ok {
		slMult = v
	} else if sc.StopLossATRMult != nil && *sc.StopLossATRMult > 0 {
		slMult = *sc.StopLossATRMult
	} else if sc.StopLossATRMultRegime != nil && !sc.StopLossATRMultRegime.IsZero() {
		if v, ok := resolveRegimeATR(*sc.StopLossATRMultRegime, positionATRRegimeLabel(pos, sc)); ok {
			slMult = v
		}
	}
	ownStop := pos.StopOverride != nil
	if ownStop {
		slMult = 0
	}
	tiers := strategyTPTiersForRegime(sc, atrRegime)
	if slMult <= 0 && len(tiers) == 0 {
		return hlProtectionPlan{}, false
	}
	configuredSLMult := slMult
	forceSLPastLiquidation := false
	if liquidationPx > 0 && !ownStop {
		if clampedMult, clamped := hlClampProtectionSLMult(pos.Side, pos.riskAnchorPrice(), pos.EntryATR, slMult, liquidationPx); clamped {
			slMult = clampedMult
			if clampedPx := hlProtectionSLTriggerPx(pos.Side, pos.riskAnchorPrice(), pos.EntryATR, slMult); hlTriggerStrictlyTighter(pos.Side, clampedPx, pos.StopLossTriggerPx) {
				forceSLPastLiquidation = true
			}
		}
		if stopPastLiquidation(pos.Side, pos.StopLossTriggerPx, liquidationPx) &&
			hlProtectionSLTriggerReachable(pos.Side, pos.riskAnchorPrice(), pos.EntryATR, slMult, liquidationPx) {
			forceSLPastLiquidation = true
		}
	}
	if pos.StopLossOID == 0 && pos.StopLossTriggerPx > 0 {
		slMult = 0
		forceSLPastLiquidation = false
	}
	tierCount := len(tiers)
	plan := hlProtectionPlan{
		ForceSLReplace:  forceSLPastLiquidation,
		OwnStop:         ownStop,
		Symbol:          pos.Symbol,
		Side:            pos.Side,
		Size:            pos.Quantity,
		AvgCost:         pos.riskAnchorPrice(),
		EntryATR:        pos.EntryATR,
		StopLossATRMult: slMult,
		StopLossOID:     pos.StopLossOID,
		Tiers:           tiers,
		TPOIDs:          tpOIDsForTierCount(pos.TPOIDs, tierCount),
		TPArmedTiers:    tpArmedTiersForTierCount(pos.TPArmedTiers, tierCount),
	}
	if slMult > 0 && pos.SLAfterMoved {
		trigger, force := hlMovedStopTrigger(pos, slMult, liquidationPx)
		plan.PreserveMovedStop = true
		plan.StopLossTriggerPx = trigger
		plan.ForceSLReplace = plan.ForceSLReplace || force
	} else if slMult > 0 && regimeOverrideTighterOnlyStop(sc, pos) {
		trigger, force := hlMovedStopTrigger(pos, slMult, liquidationPx)
		plan.PreserveMovedStop = true
		plan.StopLossTriggerPx = trigger
		plan.ForceSLReplace = plan.ForceSLReplace || force || hlTriggerStrictlyTighter(pos.Side, trigger, pos.StopLossTriggerPx)
	} else if slMult > 0 && pos.LiveATRStop != nil && pos.LiveATRStop.FrozenReason == "" {
		trigger, force := liveATRStopPreservedFixedTrigger(pos, configuredSLMult, liquidationPx)
		if finitePositive(trigger) {
			plan.PreserveMovedStop = true
			plan.StopLossTriggerPx = trigger
			plan.ForceSLReplace = force
		}
	}
	return plan, true
}

func liveATRStopPreservedFixedTrigger(pos *Position, slMult, liquidationPx float64) (float64, bool) {
	trigger := 0.0
	if pos.StopLossOID > 0 && finitePositive(pos.StopLossTriggerPx) {
		trigger = pos.StopLossTriggerPx
	} else {
		trigger = liveATRStopFixedTrigger(pos.Side, pos.riskAnchorPrice(), slMult, stopBasisATR(pos))
	}
	if !finitePositive(trigger) {
		return 0, false
	}
	force := false
	if clamped, ok := clampStopInsideLiquidation(pos.Side, trigger, liquidationPx); ok {
		force = pos.StopLossOID > 0 && hlTriggerStrictlyTighter(pos.Side, clamped, pos.StopLossTriggerPx)
		trigger = clamped
	}
	return trigger, force
}

func hlMovedStopTrigger(pos *Position, slMult, liquidationPx float64) (float64, bool) {
	preserved := pos.SLAfterTriggerPx
	if pos.StopLossOID > 0 && finitePositive(pos.StopLossTriggerPx) {
		preserved = pos.StopLossTriggerPx
	}
	if !finitePositive(preserved) {
		return 0, false
	}
	selected := preserved
	if label := hlProtectionSLTriggerPx(pos.Side, pos.riskAnchorPrice(), pos.EntryATR, slMult); hlTriggerStrictlyTighter(pos.Side, label, preserved) {
		selected = label
	}
	force := false
	if clamped, ok := clampStopInsideLiquidation(pos.Side, selected, liquidationPx); ok {
		selected = clamped
		force = pos.StopLossOID > 0 && hlTriggerStrictlyTighter(pos.Side, selected, pos.StopLossTriggerPx)
	}
	if !finitePositive(selected) {
		return 0, false
	}
	return selected, force
}

func strategyTPTiers(sc StrategyConfig) []hlProtectionTier {
	return strategyTPTiersForRegime(sc, "")
}

func strategyTPTiersForRegime(sc StrategyConfig, regime string) []hlProtectionTier {
	if !strategyUsesTieredTPATRClose(sc) {
		return nil
	}
	var raw interface{}
	regimeAware := false
	for _, ref := range sc.closeRefs() {
		n := strings.ToLower(strings.TrimSpace(ref.Name))
		if !isTieredTPATRCloseName(n) {
			continue
		}
		if n == "tiered_tp_atr_regime" || n == "tiered_tp_atr_live_regime" || n == dynamicCloseStrategyName {
			regimeAware = true
		}
		if regimeAware && closeParamsAreUnifiedRegime(ref.Params) {
			scalar, _, ok := unifiedRegimeScalarParams(ref.Params, regime)
			if !ok {
				return nil
			}
			sel, _ := closeTierListParam(scalar)
			tiers := parseHLProtectionTiers(sel)
			if len(tiers) < 2 {
				return nil
			}
			return finalizeProtectionTiers(tiers)
		}
		if v, ok := closeTierListParam(ref.Params); ok {
			raw = v
			break
		}
		if regimeAware {
			if useDefaults, ok := ref.Params["use_defaults"].(bool); ok && useDefaults {
				return defaultRegimeTPTiersForRegime(regime)
			}
			break
		}
	}
	if regimeAware {
		tiers := resolveRegimeTPTiers(raw, regime)
		if len(tiers) < 2 {
			return nil
		}
		return finalizeProtectionTiers(tiers)
	}
	tiers := parseHLProtectionTiers(raw)
	if len(tiers) == 0 {
		tiers = defaultHLProtectionTiers()
	}
	if len(tiers) < 2 {
		return nil
	}
	return finalizeProtectionTiers(tiers)
}

func defaultHLProtectionTiers() []hlProtectionTier {
	return []hlProtectionTier{
		{Multiple: 1.5, Fraction: 0.40},
		{Multiple: 3.0, Fraction: 0.80},
		{Multiple: 5.0, Fraction: 1.00},
	}
}

func finalizeProtectionTiers(tiers []hlProtectionTier) []hlProtectionTier {
	prevFraction := 0.0
	for _, tier := range tiers {
		if tier.Multiple <= 0 || tier.Fraction <= prevFraction {
			return nil
		}
		prevFraction = tier.Fraction
	}
	tiers[len(tiers)-1].Fraction = 1
	return tiers
}

type hlProtectionTier struct {
	Multiple float64
	Fraction float64
}

func tieredTPATRPrices(sc StrategyConfig, side string, entryPrice, entryATR float64) []float64 {
	return tieredTPATRPricesFromTiers(strategyTPTiers(sc), side, entryPrice, entryATR)
}

func tieredTPATRPricesForRegime(sc StrategyConfig, side string, entryPrice, entryATR float64, regime string) []float64 {
	return tieredTPATRPricesFromTiers(strategyTPTiersForRegime(sc, regime), side, entryPrice, entryATR)
}

func tieredTPATRPricesFromTiers(tiers []hlProtectionTier, side string, entryPrice, entryATR float64) []float64 {
	if len(tiers) == 0 || entryATR <= 0 || entryPrice <= 0 {
		return nil
	}
	sideLower := strings.ToLower(strings.TrimSpace(side))
	prices := make([]float64, len(tiers))
	for i, t := range tiers {
		offset := t.Multiple * entryATR
		switch sideLower {
		case "short":
			prices[i] = entryPrice - offset
		case "long":
			prices[i] = entryPrice + offset
		default:
			return nil
		}
	}
	return prices
}

func parseHLProtectionTiers(raw interface{}) []hlProtectionTier {
	items, ok := raw.([]interface{})
	if !ok {
		return nil
	}
	tiers := make([]hlProtectionTier, 0, len(items))
	for idx, item := range items {
		m, ok := item.(map[string]interface{})
		if !ok {
			fmt.Printf("[WARN] hl-protection: tier[%d] is not an object, skipping (got %T)\n", idx, item)
			continue
		}
		multiple, mErr := floatFromAnyChecked(m["atr_multiple"])
		if mErr != nil {
			fmt.Printf("[WARN] hl-protection: tier[%d] atr_multiple invalid: %v — tier skipped\n", idx, mErr)
			continue
		}
		fraction, fErr := floatFromAnyChecked(m["close_fraction"])
		if fErr != nil {
			fmt.Printf("[WARN] hl-protection: tier[%d] close_fraction/fraction invalid: %v — tier skipped\n", idx, fErr)
			continue
		}
		if multiple <= 0 || fraction <= 0 {
			fmt.Printf("[WARN] hl-protection: tier[%d] non-positive multiple=%g fraction=%g — tier skipped\n", idx, multiple, fraction)
			continue
		}
		if fraction > 1 {
			fraction = 1
		}
		tiers = append(tiers, hlProtectionTier{Multiple: multiple, Fraction: fraction})
	}
	sort.SliceStable(tiers, func(i, j int) bool { return tiers[i].Multiple < tiers[j].Multiple })
	return tiers
}

func tpOIDsForTierCount(oids []int64, tierCount int) []int64 {
	if tierCount <= 0 {
		return nil
	}
	out := make([]int64, tierCount)
	copy(out, oids)
	return out
}

func tpArmedTiersForTierCount(armed []bool, tierCount int) []bool {
	if tierCount <= 0 {
		return nil
	}
	out := make([]bool, tierCount)
	copy(out, armed)
	return out
}

func cloneInt64s(vals []int64) []int64 {
	if len(vals) == 0 {
		return nil
	}
	out := make([]int64, len(vals))
	copy(out, vals)
	return out
}

func firstPresent(m map[string]interface{}, keys ...string) interface{} {
	for _, key := range keys {
		if v, ok := m[key]; ok {
			return v
		}
	}
	return nil
}

func floatFromAnyChecked(v interface{}) (float64, error) {
	switch x := v.(type) {
	case nil:
		return 0, fmt.Errorf("missing value")
	case float64:
		return x, nil
	case float32:
		return float64(x), nil
	case int:
		return float64(x), nil
	case int64:
		return float64(x), nil
	case jsonNumber:
		f, err := x.Float64()
		if err != nil {
			return 0, fmt.Errorf("jsonNumber: %w", err)
		}
		return f, nil
	case string:
		return 0, fmt.Errorf("string %q is not a number; quote-strip the value in config.json", x)
	default:
		return 0, fmt.Errorf("unsupported type %T", v)
	}
}

type jsonNumber interface {
	Float64() (float64, error)
}

var syncHyperliquidProtection = func(sc StrategyConfig, plan hlProtectionPlan, notifier *MultiNotifier, logger *StrategyLogger, reconcileFillHintsJSON []byte) (*HyperliquidProtectionSyncResult, bool) {
	result, stderr, err := RunHyperliquidSyncProtection(hlStrategyWriteAuth(sc, plan.Symbol, hlWriteProtection), sc.Script, plan, reconcileFillHintsJSON)
	if stderr != "" && logger != nil {
		logger.Info("protection sync stderr: %s", stderr)
	}
	if err != nil {
		if logger != nil {
			logger.Error("HL protection sync failed: %v", err)
		}
		notifyHLProtectionFailure(notifier, sc, plan.Symbol, err.Error())
		return result, false
	}
	if result == nil {
		return nil, false
	}
	if result.Error != "" {
		if logger != nil {
			logger.Error("HL protection sync returned error: %s", result.Error)
		}
		notifyHLProtectionFailure(notifier, sc, plan.Symbol, result.Error)
		return result, false
	}
	warnings := formatProtectionSyncWarnings(result)
	if len(warnings) > 0 {
		msg := fmt.Sprintf("%s %s protection partially failed: %v", sc.ID, plan.Symbol, warnings)
		if logger != nil {
			logger.Warn("%s", msg)
		}
		notifyHLProtectionFailure(notifier, sc, plan.Symbol, msg)
	}
	if hlProtectionLostExchangeStop(result) {
		msg := fmt.Sprintf("**HL PROTECTION CRITICAL** [%s] %s force-replace cancelled the resting stop-loss but the replacement did NOT rest — the position has NO exchange-side stop; recorded state cleared, next sync re-places", sc.ID, plan.Symbol)
		if plan.PreserveMovedStop {
			msg += " at the moved stop's preserved trigger, never at the looser configured stop"
		}
		if logger != nil {
			logger.Error("%s", msg)
		}
		if notifier != nil && notifier.HasBackends() {
			notifier.SendToAllChannels(msg)
			notifier.SendOwnerDM(msg)
		}
	}
	if hlProtectionStopOutcomeUnknown(result) {
		msg := fmt.Sprintf("**HL PROTECTION CRITICAL** [%s] %s force-replace cancelled the resting stop-loss and the replacement's outcome could NOT be read (open-order diff inconclusive) — a reduce-only stop may be resting untracked; recorded state kept, verify the order book on Hyperliquid", sc.ID, plan.Symbol)
		if logger != nil {
			logger.Error("%s", msg)
		}
		if notifier != nil && notifier.HasBackends() {
			notifier.SendToAllChannels(msg)
			notifier.SendOwnerDM(msg)
		}
	}
	return result, true
}

func hlProtectionLostExchangeStop(result *HyperliquidProtectionSyncResult) bool {
	return result != nil &&
		result.CancelStopLossSucceeded &&
		result.StopLossOID <= 0 &&
		!result.StopLossFilledImmediately &&
		!result.StopLossOutcomeUnknown
}

func hlProtectionStopOutcomeUnknown(result *HyperliquidProtectionSyncResult) bool {
	return result != nil &&
		result.CancelStopLossSucceeded &&
		result.StopLossOID <= 0 &&
		!result.StopLossFilledImmediately &&
		result.StopLossOutcomeUnknown
}

func applyHyperliquidProtectionSync(pos *Position, result *HyperliquidProtectionSyncResult, cancelTPOIDs []int64) {
	if pos == nil || result == nil {
		return
	}
	if result.StopLossOID > 0 {
		pos.StopLossOID = result.StopLossOID
	} else if result.CancelStopLossSucceeded && !result.StopLossOutcomeUnknown {
		clearRecordedStopLoss(pos)
	}
	if result.StopLossTriggerPx > 0 {
		pos.StopLossTriggerPx = result.StopLossTriggerPx
	}
	noteMovedStopTrigger(pos)
	if result.TPOIDs != nil {
		pos.TPOIDs = cloneInt64s(result.TPOIDs)
	} else if result.TP1OID > 0 || result.TP2OID > 0 {
		pos.TPOIDs = []int64{result.TP1OID, result.TP2OID}
	}
	if len(pos.TPOIDs) > 0 {
		if len(pos.TPArmedTiers) < len(pos.TPOIDs) {
			extended := make([]bool, len(pos.TPOIDs))
			copy(extended, pos.TPArmedTiers)
			pos.TPArmedTiers = extended
		}
		for i, oid := range pos.TPOIDs {
			if oid > 0 {
				pos.TPArmedTiers[i] = true
			}
		}
	}
	if len(result.TPFilledExternally) > 0 {
		if len(pos.TPOIDs) < len(result.TPFilledExternally) {
			pos.TPOIDs = tpOIDsForTierCount(pos.TPOIDs, len(result.TPFilledExternally))
		}
		if len(pos.TPArmedTiers) < len(result.TPFilledExternally) {
			extended := make([]bool, len(result.TPFilledExternally))
			copy(extended, pos.TPArmedTiers)
			pos.TPArmedTiers = extended
		}
		for idx, filled := range result.TPFilledExternally {
			if filled {
				pos.TPOIDs[idx] = 0
				pos.TPArmedTiers[idx] = true
			}
		}
	} else if result.TP1FilledExternally || result.TP2FilledExternally {
		if len(pos.TPOIDs) < 2 {
			pos.TPOIDs = tpOIDsForTierCount(pos.TPOIDs, 2)
		}
		if len(pos.TPArmedTiers) < 2 {
			extended := make([]bool, 2)
			copy(extended, pos.TPArmedTiers)
			pos.TPArmedTiers = extended
		}
		if result.TP1FilledExternally {
			pos.TPOIDs[0] = 0
			pos.TPArmedTiers[0] = true
		}
		if result.TP2FilledExternally {
			pos.TPOIDs[1] = 0
			pos.TPArmedTiers[1] = true
		}
	}
	if len(result.TPFilledImmediately) > 0 {
		if len(pos.TPOIDs) < len(result.TPFilledImmediately) {
			pos.TPOIDs = tpOIDsForTierCount(pos.TPOIDs, len(result.TPFilledImmediately))
		}
		if len(pos.TPArmedTiers) < len(result.TPFilledImmediately) {
			extended := make([]bool, len(result.TPFilledImmediately))
			copy(extended, pos.TPArmedTiers)
			pos.TPArmedTiers = extended
		}
		for idx, filled := range result.TPFilledImmediately {
			if filled {
				pos.TPOIDs[idx] = 0
				pos.TPArmedTiers[idx] = true
			}
		}
	}
	applyUnknownTPPlacementOutcome(pos, result)
	applySurplusTPCancelOutcome(pos, result, cancelTPOIDs)
}

// applyUnknownTPPlacementOutcome arms a tier whose placement outcome the venue
// never resolved. The order may be resting untracked, so the tier keeps id 0 and
// is marked armed: the next cycle must not place a second order at the same
// price. The caller raises the operator alert that names the tier.
func applyUnknownTPPlacementOutcome(pos *Position, result *HyperliquidProtectionSyncResult) {
	if pos == nil || result == nil || len(result.TPOutcomeUnknown) == 0 {
		return
	}
	if len(pos.TPOIDs) < len(result.TPOutcomeUnknown) {
		pos.TPOIDs = tpOIDsForTierCount(pos.TPOIDs, len(result.TPOutcomeUnknown))
	}
	if len(pos.TPArmedTiers) < len(result.TPOutcomeUnknown) {
		extended := make([]bool, len(result.TPOutcomeUnknown))
		copy(extended, pos.TPArmedTiers)
		pos.TPArmedTiers = extended
	}
	for idx, unknown := range result.TPOutcomeUnknown {
		if !unknown {
			continue
		}
		pos.TPOIDs[idx] = 0
		pos.TPArmedTiers[idx] = true
	}
}

func unknownTPPlacementTiers(result *HyperliquidProtectionSyncResult) []int {
	if result == nil {
		return nil
	}
	var tiers []int
	for idx, unknown := range result.TPOutcomeUnknown {
		if unknown {
			tiers = append(tiers, idx+1)
		}
	}
	return tiers
}

func notifyHLProtectionTPOutcomeUnknown(notifier *MultiNotifier, logger *StrategyLogger, sc StrategyConfig, symbol string, tiers []int) {
	if len(tiers) == 0 {
		return
	}
	msg := fmt.Sprintf("CRITICAL: [%s] %s: the venue never resolved the placement of take-profit tier(s) %v and an open-order re-read could not settle it. A reduce-only order may be resting untracked. The tiers are marked armed so no second order is placed; verify the open orders on Hyperliquid and reconcile.",
		sc.ID, symbol, tiers)
	if logger != nil {
		logger.Error("%s", msg)
	}
	if notifier != nil && notifier.HasBackends() {
		notifier.SendToAllChannels(msg)
		notifier.SendOwnerDM(msg)
	}
}

func applySurplusTPCancelOutcome(pos *Position, result *HyperliquidProtectionSyncResult, cancelTPOIDs []int64) {
	if pos == nil || result == nil {
		return
	}
	for _, oid := range result.TPCancelFailedOIDs {
		if oid <= 0 {
			continue
		}
		found := false
		for _, existing := range pos.TPOIDs {
			if existing == oid {
				found = true
				break
			}
		}
		if found {
			continue
		}
		pos.TPOIDs = append(pos.TPOIDs, oid)
		if len(pos.TPArmedTiers) < len(pos.TPOIDs) {
			extended := make([]bool, len(pos.TPOIDs))
			copy(extended, pos.TPArmedTiers)
			pos.TPArmedTiers = extended
		}
		pos.TPArmedTiers[len(pos.TPOIDs)-1] = true
	}
	if len(cancelTPOIDs) == 0 {
		return
	}
	failed := make(map[int64]struct{}, len(result.TPCancelFailedOIDs))
	for _, oid := range result.TPCancelFailedOIDs {
		if oid > 0 {
			failed[oid] = struct{}{}
		}
	}
	clear := make(map[int64]struct{})
	for _, oid := range result.TPCancelFilledOIDs {
		if oid > 0 {
			clear[oid] = struct{}{}
		}
	}
	for _, oid := range cancelTPOIDs {
		if oid <= 0 {
			continue
		}
		if _, isFailed := failed[oid]; isFailed {
			continue
		}
		clear[oid] = struct{}{}
	}
	if len(clear) == 0 || len(pos.TPOIDs) == 0 {
		return
	}
	if len(pos.TPArmedTiers) < len(pos.TPOIDs) {
		extended := make([]bool, len(pos.TPOIDs))
		copy(extended, pos.TPArmedTiers)
		pos.TPArmedTiers = extended
	}
	for i, oid := range pos.TPOIDs {
		if _, ok := clear[oid]; ok {
			pos.TPOIDs[i] = 0
			pos.TPArmedTiers[i] = true
		}
	}
}

func runHyperliquidProtectionSync(
	sc StrategyConfig,
	stratState *StrategyState,
	db *StateDB,
	symbol string,
	mu *sync.RWMutex,
	notifier *MultiNotifier,
	logger *StrategyLogger,
	logTag string,
	reconcileFillHintsJSON []byte,
	liqPxByCoin map[string]float64,
	netSideByCoin map[string]string,
	guardMode hlProtectionGuardMode,
	share *hlCycleShare,
) (bool, float64) {
	return runHyperliquidProtectionSyncPlanned(sc, stratState, db, symbol, mu, notifier, logger, logTag, reconcileFillHintsJSON, liqPxByCoin, netSideByCoin, guardMode, share, nil)
}

func runHyperliquidProtectionSyncPlanned(
	sc StrategyConfig,
	stratState *StrategyState,
	db *StateDB,
	symbol string,
	mu *sync.RWMutex,
	notifier *MultiNotifier,
	logger *StrategyLogger,
	logTag string,
	reconcileFillHintsJSON []byte,
	liqPxByCoin map[string]float64,
	netSideByCoin map[string]string,
	guardMode hlProtectionGuardMode,
	share *hlCycleShare,
	planned *liveATRStopPlanned,
) (bool, float64) {
	if quoteOwnedStrategy(sc) || (stratState != nil && stratState.Quote != nil) {
		return false, 0
	}
	stopQty := 0.0
	if share != nil && stratState != nil && symbol != "" && mu != nil {
		mu.RLock()
		var book float64
		var side string
		armed := false
		if pos, ok := stratState.Positions[symbol]; ok && pos != nil {
			book = pos.Quantity
			side = pos.Side
			armed = hlBookArmed(pos)
		}
		peers, opp := share.peers(symbol, sc.ID, side)
		mu.RUnlock()
		if book > hlSharedCloseQtyTolerance {
			q := share.StopQty(sc, symbol, side, book, armed, peers, opp)
			qty, _, place := hlReplaceQty(q, book)
			if q.Fresh && q.Known && !place {
				if logger != nil {
					logger.Info("%s skipped: the chain share for %s is zero, so nothing is placed", logTag, symbol)
				}
				return false, 0
			}
			if q.Fresh && q.Known && qty < book-hlSharedCloseQtyTolerance {
				stopQty = qty
			}
		}
	}
	synced, fillPx, _, _ := runHyperliquidProtectionSyncCore(sc, stratState, db, symbol, mu, notifier, logger, logTag, reconcileFillHintsJSON, liqPxByCoin, netSideByCoin, guardMode, stopQty, false, 0, hlCloseUnconfirmed{}, planned)
	return synced, fillPx
}

func runHyperliquidProtectionSyncForRemainder(
	sc StrategyConfig,
	stratState *StrategyState,
	db *StateDB,
	symbol string,
	mu *sync.RWMutex,
	notifier *MultiNotifier,
	logger *StrategyLogger,
	logTag string,
	reconcileFillHintsJSON []byte,
	liqPxByCoin map[string]float64,
	netSideByCoin map[string]string,
	guardMode hlProtectionGuardMode,
	stopQty float64,
	afterFill bool,
	prevStopOID int64,
	u hlCloseUnconfirmed,
) (bool, float64, hlStopRearmResult, hlTPRearmResult) {
	return runHyperliquidProtectionSyncCore(sc, stratState, db, symbol, mu, notifier, logger, logTag, reconcileFillHintsJSON, liqPxByCoin, netSideByCoin, guardMode, stopQty, afterFill, prevStopOID, u, nil)
}

func runHyperliquidProtectionSyncCore(
	sc StrategyConfig,
	stratState *StrategyState,
	db *StateDB,
	symbol string,
	mu *sync.RWMutex,
	notifier *MultiNotifier,
	logger *StrategyLogger,
	logTag string,
	reconcileFillHintsJSON []byte,
	liqPxByCoin map[string]float64,
	netSideByCoin map[string]string,
	guardMode hlProtectionGuardMode,
	stopQty float64,
	afterFill bool,
	prevStopOID int64,
	u hlCloseUnconfirmed,
	planned *liveATRStopPlanned,
) (bool, float64, hlStopRearmResult, hlTPRearmResult) {
	if stratState == nil || symbol == "" {
		return false, 0, hlStopRearmResult{}, hlTPRearmResult{}
	}
	unlockManual, blocked := guardHyperliquidProtectionSync(db, sc.ID, symbol)
	stopLegOnly := false
	switch {
	case blocked == "":
		clearHLProtectionGuardBlocks(sc.ID, symbol)
	case guardMode == hlProtectionGuardStopLegAfterFailedClose:
		stopLegOnly = true
		if logger != nil {
			logger.Warn("%s: %s — re-arming the stop-loss leg only so the position is not left without an exchange-side stop; the take-profit tiers wait for the queued action to be adopted", logTag, blocked)
		}
	default:
		blocks, alert := recordHLProtectionGuardBlock(sc.ID, symbol)
		if alert {
			msg := notifyHLProtectionGuardStall(notifier, sc, symbol, blocked, blocks)
			if logger != nil {
				logger.Error("%s", msg)
			}
		} else if logger != nil {
			logger.Info("%s skipped: %s", logTag, blocked)
		}
		return false, 0, hlStopRearmResult{}, hlTPRearmResult{}
	}
	if unlockManual != nil {
		defer unlockManual()
	}
	unlockSymbol := lockHyperliquidProtectionSync(symbol)
	defer unlockSymbol()
	var plan hlProtectionPlan
	var syncOK bool
	var discoveryLabel string
	var placedLabel string
	unifiedClose := strategyUsesUnifiedRegimeClose(sc)
	if strategyUsesDynamicRegimeClose(sc) {
		mu.Lock()
		if pos, ok := stratState.Positions[symbol]; ok {
			oldAppliedRegime := pos.RegimeAppliedLabel
			regimeChanged := false
			if guardMode != hlProtectionGuardFullHoldRegime && !tpConsumptionHoldsRegime(pos) {
				regimeChanged = advanceDynamicCloseRegime(pos, stratState, sc)
			} else if tpConsumptionHoldsRegime(pos) && logger != nil {
				logger.InfoOnChange("tp-consumption-hold", symbol, "dynamic close regime held for %s: confirmed take-profit consumption is still unprocessed", symbol)
			}
			if unifiedClose {
				placedLabel = protectionATRRegimeLabel(pos, sc)
				if regimeChanged {
					discoveryLabel = oldAppliedRegime
				} else {
					discoveryLabel = placedLabel
				}
			}
			plan, syncOK = buildHyperliquidProtectionPlan(sc, pos, hlLiquidationPxForSide(liqPxByCoin, netSideByCoin, symbol, pos.Side))
			if syncOK {
				plan.CancelTPOIDs = dynamicProtectionSurplusTPOIDs(pos.TPOIDs, len(plan.Tiers))
				if regimeChanged {
					forceSL, forceTP := dynamicProtectionForceReplace(sc, pos, plan, oldAppliedRegime, true)
					plan.ForceSLReplace = plan.ForceSLReplace || forceSL
					plan.ForceTPReplace = orForceReplace(plan.ForceTPReplace, forceTP)
				}
				if pos.ScaleInResizePending {
					fSL, fTP := scaleInProtectionForceReplace(pos, plan)
					plan.ForceSLReplace = plan.ForceSLReplace || fSL
					plan.ForceTPReplace = orForceReplace(plan.ForceTPReplace, fTP)
				}
			}
		}
		mu.Unlock()
	} else {
		mu.RLock()
		if pos, ok := stratState.Positions[symbol]; ok {
			if unifiedClose {
				discoveryLabel = protectionATRRegimeLabel(pos, sc)
				placedLabel = discoveryLabel
			}
			plan, syncOK = buildHyperliquidProtectionPlan(sc, pos, hlLiquidationPxForSide(liqPxByCoin, netSideByCoin, symbol, pos.Side))
			if syncOK && pos.ScaleInResizePending {
				fSL, fTP := scaleInProtectionForceReplace(pos, plan)
				plan.ForceSLReplace = plan.ForceSLReplace || fSL
				plan.ForceTPReplace = orForceReplace(plan.ForceTPReplace, fTP)
			}
		}
		mu.RUnlock()
	}
	if !syncOK {
		return false, 0, hlStopRearmResult{}, hlTPRearmResult{}
	}
	if plan.OwnStop {
		plan.ForceSLReplace = false
	}
	if hlShareTakeForceTP(sc.ID, symbol) && len(plan.Tiers) > 0 {
		flags := make([]bool, len(plan.Tiers))
		for i := range plan.Tiers {
			if i < len(plan.TPOIDs) && plan.TPOIDs[i] > 0 {
				flags[i] = true
			}
		}
		plan.ForceTPReplace = orForceReplace(plan.ForceTPReplace, flags)
	}
	sizedToRemainder := stopQty > 0 && stopQty < plan.Size-1e-9
	resizeUnconfirmedTPs := (afterFill || sizedToRemainder) && len(u.TPOIDs) > 0
	var removedTPOIDs []int64
	if stopLegOnly {
		plan = stopLegOnlyProtectionPlan(plan)
		if resizeUnconfirmedTPs {
			plan.CancelTPOIDs = cloneInt64s(u.TPOIDs)
			removedTPOIDs = plan.CancelTPOIDs
		}
		if plan.StopLossATRMult <= 0 && len(plan.CancelTPOIDs) == 0 {
			if logger != nil {
				logger.Info("%s skipped: the queued manual action gates the take-profit tiers and this strategy has no protection-sync stop-loss leg to re-arm", logTag)
			}
			return false, 0, hlStopRearmResult{}, hlTPRearmResult{}
		}
	} else if resizeUnconfirmedTPs {
		for i, oid := range plan.TPOIDs {
			if i >= len(plan.Tiers) || !containsInt64(u.TPOIDs, oid) {
				continue
			}
			if len(plan.ForceTPReplace) < len(plan.Tiers) {
				extended := make([]bool, len(plan.Tiers))
				copy(extended, plan.ForceTPReplace)
				plan.ForceTPReplace = extended
			}
			plan.ForceTPReplace[i] = true
		}
	}
	if sizedToRemainder {
		plan.Size = stopQty
	}
	if (afterFill || sizedToRemainder) && plan.StopLossATRMult > 0 && prevStopOID > 0 && plan.StopLossOID == prevStopOID {
		plan.ForceSLReplace = true
	}
	syncNotifier := notifier
	if guardMode == hlProtectionGuardStopLegAfterFailedClose {
		syncNotifier = nil
	}
	movedTriggerLost := plan.StopLossATRMult > 0 && plan.PreserveMovedStop && !finitePositive(plan.StopLossTriggerPx)
	if movedTriggerLost {
		plan = refuseMovedStopLeg(sc, plan, syncNotifier, logger)
	}
	stopOutcome := func(protection *HyperliquidProtectionSyncResult) hlStopRearmResult {
		if movedTriggerLost {
			return hlStopRearmResult{Status: hlStopRearmMovedTriggerLost, Owner: hlRearmOwnerATR, Qty: plan.Size, OID: plan.StopLossOID}
		}
		if plan.StopLossATRMult <= 0 {
			return hlStopRearmResult{}
		}
		return classifyProtectionSyncStopRearm(plan.Size, protection)
	}
	tpOutcome := func(protection *HyperliquidProtectionSyncResult) hlTPRearmResult {
		return classifyProtectionSyncTPRearm(plan, protection)
	}
	if movedTriggerLost && len(plan.Tiers) == 0 && len(plan.CancelTPOIDs) == 0 {
		return false, 0, stopOutcome(nil), tpOutcome(nil)
	}
	if plan.StopLossATRMult > 0 && !afterFill && !sizedToRemainder && prevStopOID == 0 {
		mu.RLock()
		intentOpen := ""
		if p := stratState.Positions[symbol]; p != nil && p.LiveATRStop != nil {
			intentOpen = p.LiveATRStop.IntentStatus
		}
		mu.RUnlock()
		if intentOpen != "" {
			if logger != nil {
				logger.InfoOnChange("live-atr-stop-intent-sync", symbol+"|"+intentOpen, "%s: the stop leg for %s holds while a live_atr_stop replacement outcome is %s; the reconcile resolves it before any stop write (#2216)", logTag, symbol, intentOpen)
			}
			plan.StopLossATRMult = 0
			plan.StopLossTriggerPx = 0
			plan.PreserveMovedStop = false
			plan.ForceSLReplace = false
			planned = nil
			if len(plan.Tiers) == 0 && len(plan.CancelTPOIDs) == 0 {
				return false, 0, hlStopRearmResult{}, tpOutcome(nil)
			}
		}
	}
	if !planned.fixed() || stopLegOnly || movedTriggerLost {
		planned = nil
	}
	atrApplied := false
	atrOldOID := plan.StopLossOID
	if planned != nil && plan.StopLossATRMult > 0 && plan.PreserveMovedStop && plan.StopLossOID > 0 && finitePositive(planned.TriggerPx) {
		target := planned.TriggerPx
		if planned.widen() || hlTriggerStrictlyTighter(plan.Side, target, plan.StopLossTriggerPx) {
			if clamped, c := clampStopInsideLiquidation(plan.Side, target, hlLiquidationPxForSide(liqPxByCoin, netSideByCoin, symbol, plan.Side)); c {
				target = clamped
			}
			restingTrigger, restingForce := plan.StopLossTriggerPx, plan.ForceSLReplace
			plan.StopLossTriggerPx = target
			plan.ForceSLReplace = true
			atrApplied = true
			if planned.beforeWrite != nil && !planned.beforeWrite(target, plan.Size, plan.StopLossOID, restingTrigger) {
				plan.StopLossTriggerPx = restingTrigger
				plan.ForceSLReplace = restingForce
				atrApplied = false
				planned = nil
			}
		}
	}
	protection, ok := syncHyperliquidProtection(sc, plan, syncNotifier, logger, reconcileFillHintsJSON)
	if !ok || protection == nil {
		if atrApplied {
			mu.Lock()
			commitLiveATRStopOutcomeLocked(stratState, symbol, planned, classifyLiveATRStopSyncWrite(ok, protection), logger)
			mu.Unlock()
		}
		return false, 0, stopOutcome(protection), tpOutcome(protection)
	}
	mu.Lock()
	defer mu.Unlock()
	if planned != nil {
		defer func() {
			switch {
			case !atrApplied:
				commitLiveATRStopNoWriteLocked(stratState, symbol, planned)
			default:
				outcome := classifyLiveATRStopSyncWrite(true, protection)
				if outcome == liveATRStopWriteApplied && protection.StopLossOID == atrOldOID {
					outcome = liveATRStopWriteNotApplied
				}
				commitLiveATRStopOutcomeLocked(stratState, symbol, planned, outcome, logger)
			}
		}()
	}
	pos, ok := stratState.Positions[symbol]
	if !ok || pos == nil || pos.Quantity <= 0 || pos.Side != plan.Side {
		return false, 0, stopOutcome(protection), tpOutcome(protection)
	}
	if protection.StopLossFilledImmediately && protection.StopLossTriggerPx > 0 {
		if sizedToRemainder {
			if recordPerpsStopLossCloseQty(stratState, symbol, hlPlacedStopQty(plan.Size, protection.StopLossSize), protection.StopLossTriggerPx, "protection_sync_sl_immediate", logger) {
				if residue, ok := stratState.Positions[symbol]; ok && residue != nil {
					clearRecordedStopLoss(residue)
				}
				return true, protection.StopLossTriggerPx, stopOutcome(protection), tpOutcome(protection)
			}
		} else if recordPerpsStopLossClose(stratState, symbol, protection.StopLossTriggerPx, "protection_sync_sl_immediate", logger) {
			return true, protection.StopLossTriggerPx, stopOutcome(protection), tpOutcome(protection)
		}
	}
	if pos.StopLossOID > 0 && protection.StopLossFilledExternally && protection.StopLossOID <= 0 {
		markHLProtectionSyncStopFilled(sc.ID, symbol, pos.StopLossOID)
	}
	clearHyperliquidProtectionOIDsMatching(pos, hlSurplusTPCancelsRemoved(removedTPOIDs, protection))
	if unifiedClose {
		recordDiscoveredTPConsumptions(pos, discoveryLabel, placedLabel, plan.TPOIDs, protection)
	}
	applyHyperliquidProtectionSync(pos, protection, plan.CancelTPOIDs)
	if plan.PreserveMovedStop && pos.StopLossOID > 0 {
		hlStopReplaceAlertOnce.Delete(sc.ID + "|moved-trigger-lost|" + symbol)
	}
	notifyHLProtectionTPOutcomeUnknown(syncNotifier, logger, sc, symbol, unknownTPPlacementTiers(protection))
	if effectiveTrailingStopPct(sc, pos) <= 0 {
		pos.ScaleInResizePending = false
	}
	if logger != nil && len(protection.TPCancelFilledOIDs) > 0 {
		logger.Info("surplus TP OIDs filled on-chain (reconciler will book): %v", protection.TPCancelFilledOIDs)
	}
	stampOpenTradeWithProtectionSnapshot(stratState, db, sc, symbol, pos)
	logHyperliquidProtectionSynced(logger, logTag, pos.StopLossOID, pos.TPOIDs)
	return true, 0, stopOutcome(protection), tpOutcome(protection)
}

func hlSurplusTPCancelsRemoved(cancelTPOIDs []int64, result *HyperliquidProtectionSyncResult) []int64 {
	if result == nil || result.Error != "" {
		return nil
	}
	var out []int64
	for _, oid := range cancelTPOIDs {
		if oid <= 0 || containsInt64(result.TPCancelFailedOIDs, oid) || containsInt64(result.TPCancelFilledOIDs, oid) {
			continue
		}
		out = append(out, oid)
	}
	return out
}

// logHyperliquidProtectionSynced prints the sync result. The two per-cycle
// tags ("HL protection synced" on a quiet perps hold, "HL manual protection
// synced" on every check of a live manual position) print only when the order
// ids change. Every other tag is an event — after a trade, a limit fill, or a
// failed-close re-arm — and prints every time: those callers share this
// strategy's protection key, so an on-change gate would hide the event when
// the ids match the last per-cycle sync.
func logHyperliquidProtectionSynced(logger *StrategyLogger, logTag string, slOID int64, tpOIDs []int64) {
	if logger == nil {
		return
	}
	format := "%s (sl_oid=%d tp_oids=%v)"
	switch logTag {
	case "HL protection synced", "HL manual protection synced":
		logger.InfoOnChange("protection", fmt.Sprintf("%d|%v", slOID, tpOIDs), format, logTag, slOID, tpOIDs)
	default:
		logger.Info(format, logTag, slOID, tpOIDs)
	}
}

func refuseMovedStopLeg(sc StrategyConfig, plan hlProtectionPlan, notifier *MultiNotifier, logger *StrategyLogger) hlProtectionPlan {
	msg := fmt.Sprintf("CRITICAL: [%s] %s: a take-profit rule moved this stop, but its last confirmed trigger is not recorded. The protection sync did not place or replace the stop, because the configured stop price is looser than the moved stop. Verify the stop on Hyperliquid and set it with a manual stop edit.",
		sc.ID, plan.Symbol)
	if logger != nil {
		logger.Error("%s", msg)
	}
	if notifier != nil {
		hlStopReplaceNotifyOnce(sc.ID+"|moved-trigger-lost|"+plan.Symbol, notifier, msg)
	}
	plan.StopLossATRMult = 0
	plan.StopLossTriggerPx = 0
	plan.PreserveMovedStop = false
	plan.ForceSLReplace = false
	return plan
}

// stopLegOnlyProtectionPlan strips every take-profit input so the sync places
// and maintains the stop alone. The queued manual action still owns the tier
// ids, so the daemon must not plan, replace, or cancel a tier from a book the
// row has not repaired yet.
func stopLegOnlyProtectionPlan(plan hlProtectionPlan) hlProtectionPlan {
	plan.Tiers = nil
	plan.TPOIDs = nil
	plan.TPArmedTiers = nil
	plan.ForceTPReplace = nil
	plan.CancelTPOIDs = nil
	return plan
}

func hyperliquidPlacesOnChainTPs(sc StrategyConfig) bool {
	if (sc.Type != "perps" && sc.Type != "manual") || sc.Platform != "hyperliquid" {
		return false
	}
	if !hyperliquidIsLive(sc.Args) {
		return false
	}
	return strategyUsesTieredTPATRClose(sc)
}

var closeStrategiesSuppressedByOnChainProtection = map[string]struct{}{
	"tiered_tp_atr":                     {},
	"tiered_tp_atr_live":                {},
	"tiered_tp_atr_regime":              {},
	"tiered_tp_atr_live_regime":         {},
	"tiered_tp_atr_live_regime_dynamic": {},
}

func isTieredTPATRCloseName(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "tiered_tp_atr", "tiered_tp_atr_live",
		"tiered_tp_atr_regime", "tiered_tp_atr_live_regime",
		dynamicCloseStrategyName:
		return true
	}
	return false
}

func closeStrategySuppressedByOnChainProtection(sc StrategyConfig) bool {
	if !hyperliquidPlacesOnChainTPs(sc) || sc.CloseStrategy == nil {
		return false
	}
	_, suppress := closeStrategiesSuppressedByOnChainProtection[strings.TrimSpace(sc.CloseStrategy.Name)]
	return suppress
}

const (
	hlCloseOwnerOnChainTP           = "on_chain_tp"
	hlOnChainTPBlockedEntryATR      = "entry_atr_missing"
	hlOnChainTPBlockedTiersUnplaced = "tiers_unresolved"
)

func hlOnChainTPState(sc StrategyConfig, pos *Position) (bool, string) {
	if pos == nil || !strategyUsesTieredTPATRClose(sc) {
		return false, ""
	}
	resting := false
	for _, oid := range pos.TPOIDs {
		if oid > 0 {
			resting = true
			break
		}
	}
	if !resting {
		for _, armed := range pos.TPArmedTiers {
			if armed {
				resting = true
				break
			}
		}
	}
	if pos.EntryATR <= 0 {
		return resting, hlOnChainTPBlockedEntryATR
	}
	if !strategyUsesDynamicRegimeClose(sc) && len(strategyTPTiersForRegime(sc, protectionATRRegimeLabel(pos, sc))) == 0 {
		return resting, hlOnChainTPBlockedTiersUnplaced
	}
	return resting, ""
}

func hlCloseOwnerForCheck(sc StrategyConfig, pos PositionCtx) string {
	if !closeStrategySuppressedByOnChainProtection(sc) {
		return ""
	}
	if pos.Quantity > 0 && !pos.OnChainTPResting && pos.OnChainTPBlocked != "" {
		return ""
	}
	return hlCloseOwnerOnChainTP
}

var (
	hlOnChainTPUnplaceableMu      sync.Mutex
	hlOnChainTPUnplaceableAlerted = map[string]bool{}
)

func notifyHLOnChainTPUnplaceable(notifier *MultiNotifier, logger *StrategyLogger, sc StrategyConfig, symbol, reason string) bool {
	key := hlProtectionGuardKey(sc.ID, symbol)
	hlOnChainTPUnplaceableMu.Lock()
	if hlOnChainTPUnplaceableAlerted[key] {
		hlOnChainTPUnplaceableMu.Unlock()
		return false
	}
	hlOnChainTPUnplaceableAlerted[key] = true
	hlOnChainTPUnplaceableMu.Unlock()
	closeName := closeStrategySummaryName(sc)
	why := "its take-profit tiers resolve to no placeable ladder of two or more tiers for the position's regime"
	scope := ""
	if reason == hlOnChainTPBlockedEntryATR {
		why = "the position has no recorded entry ATR"
		scope = " With no entry ATR only a tiered_tp_atr_live* ref on the default atr_source=live can fire, because it reads live ATR; every other tiered ref holds."
	}
	msg := fmt.Sprintf("**HL ON-CHAIN TP UNPLACEABLE** [%s] %s: no take-profit order rests on Hyperliquid and the protection sync cannot place the %s tiers because %s (%s). The in-process %s evaluator now owns the take-profit for this position, the same way paper runs it.%s The stop-loss is unaffected.",
		sc.ID, symbol, closeName, why, reason, closeName, scope)
	if logger != nil {
		logger.Warn("%s", msg)
	}
	if notifier != nil && notifier.HasBackends() {
		notifier.SendToAllChannels(msg)
		notifier.SendOwnerDM(msg)
	}
	return true
}

func clearHLOnChainTPUnplaceable(strategyID, symbol string) {
	hlOnChainTPUnplaceableMu.Lock()
	delete(hlOnChainTPUnplaceableAlerted, hlProtectionGuardKey(strategyID, symbol))
	hlOnChainTPUnplaceableMu.Unlock()
}

func notifyHLProtectionFailure(notifier *MultiNotifier, sc StrategyConfig, symbol, reason string) {
	if notifier == nil || !notifier.HasBackends() {
		return
	}
	msg := fmt.Sprintf("**HL PROTECTION WARNING** [%s] %s reduce-only SL/TP sync failed: %s", sc.ID, symbol, reason)
	notifier.SendToAllChannels(msg)
	notifier.SendOwnerDM(msg)
}
