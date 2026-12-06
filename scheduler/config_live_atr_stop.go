package main

import (
	"fmt"
	"math"
	"path/filepath"
	"strings"
)

const (
	liveATRStopKey            = "live_atr_stop"
	liveATRStopPolicyFrozen   = "frozen"
	liveATRStopPolicyTighten  = "tighten_only"
	liveATRStopPolicyBounded  = "bounded_widen"
	liveATRStopMinWidenRatio  = 1.0
	liveATRStopMaxWidenRatio  = 2.0
	liveATRStopOwnerFixed     = "fixed_atr"
	liveATRStopOwnerFixedReg  = "fixed_atr_regime"
	liveATRStopOwnerTrail     = "trailing_atr"
	liveATRStopOwnerTrailReg  = "trailing_atr_regime"
	liveATRStopATRPeriod      = 14
	liveATRStopRequestVersion = 1
)

type LiveATRStopConfig struct {
	Policy        string   `json:"policy,omitempty"`
	MaxWidenRatio *float64 `json:"max_widen_ratio,omitempty"`
}

func liveATRStopPolicy(sc StrategyConfig) string {
	if sc.LiveATRStop == nil {
		return ""
	}
	p := strings.ToLower(strings.TrimSpace(sc.LiveATRStop.Policy))
	if p == "" {
		return liveATRStopPolicyTighten
	}
	return p
}

func liveATRStopActive(sc StrategyConfig) bool {
	switch liveATRStopPolicy(sc) {
	case liveATRStopPolicyTighten, liveATRStopPolicyBounded:
		return true
	}
	return false
}

func liveATRStopRatio(sc StrategyConfig) float64 {
	if liveATRStopPolicy(sc) != liveATRStopPolicyBounded || sc.LiveATRStop == nil || sc.LiveATRStop.MaxWidenRatio == nil {
		return 0
	}
	return *sc.LiveATRStop.MaxWidenRatio
}

func liveATRStopOwnerTrailing(owner string) bool {
	return owner == liveATRStopOwnerTrail || owner == liveATRStopOwnerTrailReg
}

func liveATRStopOwnerFixedKind(owner string) bool {
	return owner == liveATRStopOwnerFixed || owner == liveATRStopOwnerFixedReg
}

func liveATRStopTimeframe(sc StrategyConfig) string {
	_, tf := strategyArgSymbolTimeframe(sc.Args)
	return tf
}

func liveATRStopTrailingOwner(sc StrategyConfig) (string, string) {
	if sc.TrailingStopPct != nil {
		if *sc.TrailingStopPct > 0 {
			return "", "trailing_stop_pct owns the stop (a percentage trail has no ATR distance)"
		}
		return "", ""
	}
	if sc.TrailingStopATRMult != nil && *sc.TrailingStopATRMult > 0 {
		return liveATRStopOwnerTrail, ""
	}
	if sc.TrailingStopATRMultRegime != nil && !sc.TrailingStopATRMultRegime.IsZero() {
		return liveATRStopOwnerTrailReg, ""
	}
	return "", ""
}

func liveATRStopFixedOwner(sc StrategyConfig) string {
	if sc.StopLossATRMult != nil && *sc.StopLossATRMult > 0 {
		return liveATRStopOwnerFixed
	}
	if sc.Type == "perps" && sc.StopLossATRMultRegime != nil && !sc.StopLossATRMultRegime.IsZero() {
		return liveATRStopOwnerFixedReg
	}
	return ""
}

func resolveLiveATRStopOwner(sc StrategyConfig) (string, string) {
	if sc.Platform != "hyperliquid" {
		return "", fmt.Sprintf("supports only Hyperliquid, got platform=%s", sc.Platform)
	}
	switch sc.Type {
	case "perps":
	case "manual":
		if !hyperliquidIsLive(sc.Args) {
			return "", "does not support a paper manual strategy (it has no fixed or trailing stop maintenance path)"
		}
	default:
		return "", fmt.Sprintf("supports only Hyperliquid perps and live Hyperliquid manual strategies, got type=%s", sc.Type)
	}
	if filepath.Clean(strings.TrimSpace(sc.Script)) != hyperliquidCheckScript {
		return "", fmt.Sprintf("supports only the built-in Hyperliquid check %s, got script %q", hyperliquidCheckScript, sc.Script)
	}
	tf := liveATRStopTimeframe(sc)
	if tf == "" {
		return "", "needs args <strategy> <symbol> <timeframe>"
	}
	if !closedBarIntervalSupported(sc, tf) {
		return "", fmt.Sprintf("does not support timeframe %q (fixed-duration Hyperliquid intervals only: %s)", tf, closedBarSupportedIntervals())
	}
	if quoteOwnedStrategy(sc) {
		return "", "does not support a quote-owned strategy"
	}
	if HedgeEnabled(sc) {
		return "", "does not support a strategy with a hedge leg"
	}
	if replaySharingSourceEnabled(sc) || replayMirrorSourceID(sc) != "" {
		return "", "does not support a replay source or replay mirror strategy"
	}
	if strategyUsesUnifiedRegimeClose(sc) {
		return "", "does not support a unified regime close (it owns the stop)"
	}
	if strategyUsesDynamicRegimeClose(sc) {
		return "", "does not support a dynamic regime close (it changes the stop multiplier while open)"
	}
	if sc.Type == "manual" {
		trail := ""
		if strategyUsesTrailingTPRatchetClose(sc) {
			owner, why := liveATRStopTrailingOwner(sc)
			if why != "" {
				return "", why
			}
			trail = owner
		}
		fixed := ""
		if sc.StopLossATRMult != nil && *sc.StopLossATRMult > 0 {
			fixed = liveATRStopOwnerFixed
		}
		switch {
		case trail != "" && fixed != "":
			return "", "found both a ratchet trail and stop_loss_atr_mult on a manual strategy, so the stop owner is ambiguous"
		case trail != "":
			return trail, ""
		case fixed != "":
			return fixed, ""
		}
		return "", "has no effective ATR stop owner (a manual strategy needs stop_loss_atr_mult or a trailing_tp_ratchet trail with trailing_stop_atr_mult or trailing_stop_atr_mult_regime)"
	}
	owner, why := liveATRStopTrailingOwner(sc)
	if why != "" {
		return "", why
	}
	if owner != "" {
		return owner, ""
	}
	if fixed := liveATRStopFixedOwner(sc); fixed != "" {
		return fixed, ""
	}
	return "", "has no effective ATR stop owner (stop_loss_atr_mult, stop_loss_atr_mult_regime, trailing_stop_atr_mult or trailing_stop_atr_mult_regime)"
}

func liveATRStopOwnerMultKey(sc StrategyConfig, owner string) string {
	switch owner {
	case liveATRStopOwnerFixed:
		if sc.StopLossATRMult != nil {
			return fmt.Sprintf("%s:%g", owner, *sc.StopLossATRMult)
		}
	case liveATRStopOwnerTrail:
		if sc.TrailingStopATRMult != nil {
			return fmt.Sprintf("%s:%g", owner, *sc.TrailingStopATRMult)
		}
	}
	return owner
}

func liveATRStopStrategyErrors(sc StrategyConfig) []string {
	if sc.LiveATRStop == nil {
		return nil
	}
	prefix := fmt.Sprintf("strategy[%s]: %s", sc.ID, liveATRStopKey)
	policy := liveATRStopPolicy(sc)
	var errs []string
	switch policy {
	case liveATRStopPolicyFrozen, liveATRStopPolicyTighten:
		if sc.LiveATRStop.MaxWidenRatio != nil {
			errs = append(errs, fmt.Sprintf("%s.max_widen_ratio is only valid with policy %q, got policy %q", prefix, liveATRStopPolicyBounded, policy))
		}
	case liveATRStopPolicyBounded:
		r := sc.LiveATRStop.MaxWidenRatio
		if r == nil {
			errs = append(errs, fmt.Sprintf("%s policy %q needs max_widen_ratio greater than %g and at most %g", prefix, policy, liveATRStopMinWidenRatio, liveATRStopMaxWidenRatio))
		} else if math.IsNaN(*r) || math.IsInf(*r, 0) || *r <= liveATRStopMinWidenRatio || *r > liveATRStopMaxWidenRatio {
			errs = append(errs, fmt.Sprintf("%s.max_widen_ratio must be a finite number greater than %g and at most %g, got %g", prefix, liveATRStopMinWidenRatio, liveATRStopMaxWidenRatio, *r))
		}
	default:
		errs = append(errs, fmt.Sprintf("%s.policy must be %q, %q or %q, got %q", prefix, liveATRStopPolicyFrozen, liveATRStopPolicyTighten, liveATRStopPolicyBounded, sc.LiveATRStop.Policy))
		return errs
	}
	if policy == liveATRStopPolicyFrozen {
		return errs
	}
	if _, why := resolveLiveATRStopOwner(sc); why != "" {
		errs = append(errs, fmt.Sprintf("%s %s", prefix, why))
		return errs
	}
	if policy == liveATRStopPolicyBounded {
		if strategyUsesTrailingTPRatchetClose(sc) {
			errs = append(errs, fmt.Sprintf("%s policy %q is refused with a trailing_tp_ratchet close (the ratchet tightens the trail and a widen would undo it)", prefix, policy))
		}
		if sc.RegimeOverrideAllowed {
			errs = append(errs, fmt.Sprintf("%s policy %q is refused with regime_override_allowed (the override keeps a resting stop tighter-only)", prefix, policy))
		}
		if sc.RiskPerTradePct != nil && *sc.RiskPerTradePct > 0 {
			errs = append(errs, fmt.Sprintf("%s policy %q is refused with risk_per_trade_pct (the sized risk assumes the entry stop distance)", prefix, policy))
		}
	}
	return errs
}

func validateLiveATRStopConfigs(cfg *Config) []string {
	if cfg == nil {
		return nil
	}
	var errs []string
	for _, sc := range cfg.Strategies {
		errs = append(errs, liveATRStopStrategyErrors(sc)...)
	}
	return errs
}

func liveATRStopConfigEqual(a, b *LiveATRStopConfig) bool {
	if a == nil || b == nil {
		return a == b
	}
	if strings.ToLower(strings.TrimSpace(a.Policy)) != strings.ToLower(strings.TrimSpace(b.Policy)) {
		return false
	}
	if (a.MaxWidenRatio == nil) != (b.MaxWidenRatio == nil) {
		return false
	}
	return a.MaxWidenRatio == nil || *a.MaxWidenRatio == *b.MaxWidenRatio
}

func liveATRStopReloadErrors(sc, ns StrategyConfig) []string {
	if liveATRStopConfigEqual(sc.LiveATRStop, ns.LiveATRStop) {
		return nil
	}
	return []string{fmt.Sprintf("strategy[%s] %s changed (restart required; an open position keeps the policy it was admitted under until flat)", sc.ID, liveATRStopKey)}
}

func liveATRStopStateReloadErrors(sc, ns StrategyConfig, s *StrategyState) []string {
	if s == nil {
		return nil
	}
	bound := false
	for _, pos := range s.Positions {
		if pos != nil && pos.Quantity > 0 && pos.LiveATRStop != nil {
			bound = true
			break
		}
	}
	if !bound {
		return nil
	}
	oldOwner, _ := resolveLiveATRStopOwner(sc)
	newOwner, _ := resolveLiveATRStopOwner(ns)
	if liveATRStopOwnerMultKey(sc, oldOwner) != liveATRStopOwnerMultKey(ns, newOwner) {
		return []string{fmt.Sprintf("strategy[%s] the resolved %s stop owner or multiplier changed while a position holds %s state (%q -> %q; flatten first or restart after close)",
			sc.ID, liveATRStopKey, liveATRStopKey, liveATRStopOwnerMultKey(sc, oldOwner), liveATRStopOwnerMultKey(ns, newOwner))}
	}
	return nil
}

func liveATRStopStartupLines(cfg *Config) []string {
	if cfg == nil {
		return nil
	}
	var lines []string
	for _, sc := range cfg.Strategies {
		if sc.LiveATRStop == nil {
			continue
		}
		policy := liveATRStopPolicy(sc)
		owner, why := resolveLiveATRStopOwner(sc)
		eligible := "eligible"
		if policy == liveATRStopPolicyFrozen {
			eligible = "inactive (frozen)"
		} else if why != "" {
			eligible = "ineligible: " + why
		}
		ratio := ""
		if r := liveATRStopRatio(sc); r > 0 {
			ratio = fmt.Sprintf(" max_widen_ratio=%g", r)
		}
		lines = append(lines, fmt.Sprintf("[INFO] %s: %s policy=%s%s owner=%s %s (#2216)", sc.ID, liveATRStopKey, policy, ratio, owner, eligible))
	}
	return lines
}
