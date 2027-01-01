package main

import (
	"fmt"
	"math"
	"os"
	"strings"
)

var runHLSyncProtectionFn = RunHyperliquidSyncProtection

func formatProtectionSyncWarnings(result *HyperliquidProtectionSyncResult) []string {
	var warns []string
	if result.StopLossError != "" {
		warns = append(warns, "SL: "+result.StopLossError)
	}
	for i, e := range result.TPErrors {
		if e != "" {
			warns = append(warns, fmt.Sprintf("TP%d: %s", i+1, e))
		}
	}
	if len(result.TPErrors) == 0 {
		if result.TP1Error != "" {
			warns = append(warns, "TP1: "+result.TP1Error)
		}
		if result.TP2Error != "" {
			warns = append(warns, "TP2: "+result.TP2Error)
		}
	}
	for _, oid := range result.TPCancelFailedOIDs {
		if oid > 0 {
			warns = append(warns, fmt.Sprintf("surplus TP cancel OID=%d failed (will retry)", oid))
		}
	}
	for _, oid := range result.TPCancelFilledOIDs {
		if oid > 0 {
			warns = append(warns, fmt.Sprintf("surplus TP OID=%d filled on-chain (reconciler)", oid))
		}
	}
	return warns
}

func computeFallbackATR(fillPrice, leverage float64) (float64, bool) {
	if leverage <= 0 || fillPrice <= 0 {
		return 0, false
	}
	return 0.1 * fillPrice / leverage, true
}

func placeManualProtectionInline(
	engine *hlReadSelection,
	sc StrategyConfig,
	side string,
	fillQty, fillPrice, entryATR, effectiveSLATRMult float64,
	stopLossOID int64,
) ([]int64, string, error) {
	tiers := strategyTPTiers(sc)
	if len(tiers) == 0 {
		return nil, "", nil
	}

	result, stderr, err := runHLSyncProtectionFn(hlStrategyWriteAuth(sc, sc.Symbol, hlWriteProtection).withEngine(engine), sc.Script, hlProtectionPlan{
		Symbol:          sc.Symbol,
		Side:            side,
		Size:            fillQty,
		AvgCost:         fillPrice,
		EntryATR:        entryATR,
		StopLossATRMult: effectiveSLATRMult,
		StopLossOID:     stopLossOID,
		Tiers:           tiers,
	}, nil)
	if stderr != "" {
		fmt.Fprintf(os.Stderr, "[manual-open] sync-protection stderr: %s\n", stderr)
	}
	if err != nil {
		return nil, "", err
	}
	if result == nil {
		return nil, "nil result from protection sync", nil
	}
	if result.Error != "" {
		return nil, result.Error, nil
	}

	return result.TPOIDs, strings.Join(formatProtectionSyncWarnings(result), "; "), nil
}

var manualOpenCleanupCloseFn hlSizedCloser = defaultHyperliquidSizedCloser

type manualOpenCleanupInput struct {
	StrategyID  string
	Symbol      string
	Side        string
	FillQty     float64
	StopLossOID int64
	TPOIDs      []int64
	StopUnknown string
	View        manualStateView
	ViewKnown   bool
	Refetch     func() (hlOnChainCoinView, error)
	Cfg         *Config
	Auth        hlWriteAuth
}

// manualOpenCleanupSoleCoin reports whether config proves no other live
// Hyperliquid strategy uses symbol as its coin or its hedge coin. A nil
// config is not that proof.
func manualOpenCleanupSoleCoin(cfg *Config, selfID, symbol string) bool {
	if cfg == nil {
		return false
	}
	target := strings.ToUpper(strings.TrimSpace(symbol))
	if target == "" {
		return false
	}
	for _, sc := range hyperliquidCloseScopeStrategies(cfg.Strategies) {
		if sc.ID == selfID {
			continue
		}
		if hyperliquidConfiguredCoin(sc) == target {
			return false
		}
		if h := strings.ToUpper(strings.TrimSpace(hedgeCoin(sc))); h == target {
			return false
		}
	}
	return true
}

func manualOpenCleanupPlanInputs(in manualOpenCleanupInput) (posQty, peerSame, peerOpp float64, reason string) {
	if in.Side != "long" && in.Side != "short" {
		return 0, 0, 0, fmt.Sprintf("the opened side %q is neither long nor short", in.Side)
	}
	if !in.ViewKnown {
		if !manualOpenCleanupSoleCoin(in.Cfg, in.StrategyID, in.Symbol) {
			return 0, 0, 0, "the strategy books could not be read, so the close cannot be sized against the peers on the coin"
		}
		return in.FillQty, 0, 0, ""
	}
	posQty = in.FillQty
	if in.Side == "long" {
		peerSame, peerOpp = in.View.PeerLongQty, in.View.PeerShortQty
	} else {
		peerSame, peerOpp = in.View.PeerShortQty, in.View.PeerLongQty
	}
	if own := in.View.Pos; own != nil && own.Quantity > 0 {
		if own.Side == in.Side {
			posQty += own.Quantity
		} else {
			peerOpp += own.Quantity
		}
	}
	return posQty, peerSame, peerOpp, ""
}

func attemptManualOpenCleanup(in manualOpenCleanupInput) (clean, closed bool, msg string) {
	cancelOIDs := make([]int64, 0, 1+len(in.TPOIDs))
	if in.StopLossOID > 0 {
		cancelOIDs = append(cancelOIDs, in.StopLossOID)
	}
	for _, oid := range in.TPOIDs {
		if oid > 0 {
			cancelOIDs = append(cancelOIDs, oid)
		}
	}
	unresolved := func(remaining float64, why string) (bool, bool, string) {
		return false, false, fmt.Sprintf("%s — %.6f of the %.6f %s fill that was never queued is NOT proven closed; its protection %v was not cancelled", why, remaining, in.FillQty, in.Side, cancelOIDs)
	}
	posQty, peerSame, peerOpp, reason := manualOpenCleanupPlanInputs(in)
	if reason != "" {
		return unresolved(in.FillQty, "no close was sent: "+reason)
	}
	plan := resolveHLCloseOrder(in.Symbol, in.Side, posQty, in.FillQty, hlCloseContext{PeerSameQty: peerSame, PeerOppQty: peerOpp, Refetch: in.Refetch})
	if plan.Action != hlCloseSend {
		return unresolved(in.FillQty, "no close was sent: "+plan.Reason)
	}
	req := hlSizedCloseRequest{Symbol: in.Symbol, Side: closeTradeSide(in.Side), Mode: plan.Mode, Size: plan.Size, Auth: in.Auth}
	if !plan.Capped && len(cancelOIDs) > 0 {
		req.CancelOIDs = cancelOIDs
		req.CancelMinFill = in.FillQty - hlFullCloseTolerance(in.FillQty)
	}
	result, err := manualOpenCleanupCloseFn(req)
	outcome := classifyHLSizedClose(result, err)
	switch {
	case outcome.NotSent:
		return unresolved(in.FillQty, "the close was not sent: "+outcome.Detail)
	case !outcome.Known:
		return unresolved(in.FillQty, fmt.Sprintf("the close outcome is UNKNOWN (%s); no second order was sent", outcome.Detail))
	case outcome.Filled <= 0:
		return unresolved(in.FillQty, "the venue rejected the close: "+outcome.Detail)
	}
	filled := math.Min(outcome.Filled, in.FillQty)
	if filled < in.FillQty-hlFullCloseTolerance(in.FillQty) {
		why := fmt.Sprintf("the %s close filled %.6f of the %.6f fill", operatorSizedCloseLabel(plan.Mode), filled, in.FillQty)
		if plan.Capped {
			why += fmt.Sprintf(" after it was capped to %.6f by the on-chain position (%s)", plan.Size, plan.Reason)
		}
		return unresolved(in.FillQty-filled, why)
	}
	if plan.Capped && len(cancelOIDs) > 0 {
		why := fmt.Sprintf("the %s close filled %.6f of the %.6f fill after it was capped to %.6f by the on-chain position (%s); a capped close does not cancel protection",
			operatorSizedCloseLabel(plan.Mode), filled, in.FillQty, plan.Size, plan.Reason)
		_, _, msg := unresolved(in.FillQty-filled, why)
		return false, true, msg
	}
	cancelled := hyperliquidSucceededCancelOIDs(result, req.CancelOIDs)
	if len(cancelled) < len(req.CancelOIDs) {
		return false, true, fmt.Sprintf("position closed (%.6f %s) but the cancel of the orphan triggers was not confirmed (requested %v, confirmed %v: %s) — cancel them on the Hyperliquid UI", filled, operatorSizedCloseLabel(plan.Mode), req.CancelOIDs, cancelled, result.CancelStopLossError)
	}
	if in.StopUnknown != "" && in.StopLossOID <= 0 {
		return false, true, fmt.Sprintf("position closed (%.6f %s), but the state of its percent stop (%s) is not proven: it can still rest, and then it can close units of another strategy or of a later position on this coin — check the open orders on the Hyperliquid UI and cancel it there", filled, operatorSizedCloseLabel(plan.Mode), in.StopUnknown)
	}
	return true, true, fmt.Sprintf("position flattened (%.6f %s) and orphan triggers cancelled", filled, operatorSizedCloseLabel(plan.Mode))
}

func warnNotifier(notifier *MultiNotifier, msg string) {
	fmt.Fprintln(os.Stderr, "[WARN] "+msg)
	if notifier != nil && notifier.HasBackends() {
		notifier.SendToAllChannels(msg)
		notifier.SendOwnerDM(msg)
	}
}
