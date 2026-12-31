package main

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

const (
	riskCheckGapCycles = 3
	riskCheckGapWait   = untrustedEquityLatchDeferral
	riskCheckGapShown  = 8
)

type riskCheckGapState struct {
	Since     time.Time
	Cycles    int
	AlertedAt time.Time
}

var riskCheckGaps = map[RiskPartition]riskCheckGapState{}

func portfolioDrawdownUnread(equityAvailable, equityComplete, marginComplete bool) bool {
	return equityAvailable && !equityComplete || !equityAvailable && !marginComplete
}

func (sr *scopeCycleRisk) drawdownCheckGaps() []string {
	if sr.Config == nil || sr.Config.MaxDrawdownPct <= 0 || sr.KillSwitchFired || !portfolioDrawdownUnread(sr.EquityAvailable, len(sr.EquityGaps) == 0, len(sr.MarginGaps) == 0) {
		return nil
	}
	if sr.EquityAvailable {
		return sr.EquityGaps
	}
	return sr.MarginGaps
}

func (sr *scopeCycleRisk) marginGuardRuns() bool {
	return !sr.EquityGuardArmed && len(sr.MarginGaps) == 0 && sr.PerpsMargin > 0
}

func riskCheckGapMessage(sr *scopeCycleRisk, cfgStrategies []StrategyConfig, prev riskCheckGapState, now time.Time) (string, riskCheckGapState) {
	gaps := sr.drawdownCheckGaps()
	if len(gaps) == 0 {
		if prev.AlertedAt.IsZero() || sr.KillSwitchFired {
			return "", riskCheckGapState{}
		}
		return fmt.Sprintf("**Portfolio drawdown check active again** (%s UTC)\nIt did not run for %s. The kill switch operates again.",
			now.UTC().Format("2006-01-02 15:04"), formatWarningDuration(now.Sub(prev.Since))), riskCheckGapState{}
	}
	next := prev
	if next.Since.IsZero() || now.Before(next.Since) {
		next = riskCheckGapState{Since: now}
	}
	next.Cycles++
	if next.Cycles < riskCheckGapCycles || now.Sub(next.Since) < riskCheckGapWait || !alertThrottleDue(next.AlertedAt, now) {
		return "", next
	}
	next.AlertedAt = now

	var b strings.Builder
	fmt.Fprintf(&b, "**KILL SWITCH NOT ACTIVE: no portfolio drawdown check for %s** (%s UTC)\n", formatWarningDuration(now.Sub(next.Since)), now.UTC().Format("2006-01-02 15:04"))
	fmt.Fprintf(&b, "The portfolio value is not complete, so the %.1f%% drawdown limit cannot stop this partition.\n", sr.Config.MaxDrawdownPct)
	if sr.marginGuardRuns() {
		b.WriteString("No peak is saved yet, so the perps margin limit still operates.\n")
	} else if len(sr.MarginGaps) == 0 && sr.PerpsMargin > 0 {
		fmt.Fprintf(&b, "Open perps positions: unrealized loss $%.2f on $%.2f margin.\n", sr.PerpsLoss, sr.PerpsMargin)
	}
	b.WriteString("Missing prices:\n")
	for _, gap := range gaps[:min(len(gaps), riskCheckGapShown)] {
		b.WriteString("- " + gap + "\n")
	}
	if more := len(gaps) - riskCheckGapShown; more > 0 {
		fmt.Fprintf(&b, "- and %d more\n", more)
	}
	if ids := sr.drawdownBreakersUnread(cfgStrategies); len(ids) > 0 {
		fmt.Fprintf(&b, "No drawdown breaker check for: %s\n", strings.Join(ids, ", "))
	}
	b.WriteString("Held: new entries of this partition. Still active: closes, stops, loss-streak breakers, and the drawdown breakers of strategies with a price.\n")
	b.WriteString("Restore the price source, or close the position by hand.")
	return b.String(), next
}

func (sr *scopeCycleRisk) drawdownBreakersUnread(cfgStrategies []StrategyConfig) []string {
	var ids []string
	for _, sc := range strategiesInPartition(cfgStrategies, sr.Partition) {
		if len(sr.OwnGaps[sc.ID]) > 0 && sc.Type != "manual" && sc.CircuitBreakerEnabled() {
			ids = append(ids, sc.ID)
		}
	}
	slices.Sort(ids)
	return ids
}
