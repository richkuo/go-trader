package main

import (
	"fmt"
	"strings"
)

func notionalCapSkipsStrategyCycle(notionalBlocked bool) bool {
	_ = notionalBlocked
	return false
}

func notionalCapHoldDetail(totalNotional, capUSD float64) string {
	return fmt.Sprintf("portfolio notional $%.2f exceeds cap $%.2f — new opens blocked, exits continue",
		totalNotional, capUSD)
}

func notionalCapGapDetail(gaps []string) string {
	return "the portfolio notional cap cannot be checked, because a price is missing: " + strings.Join(gaps, "; ")
}

func evaluateNotionalCapHold(pr *PortfolioRiskConfig, strategies map[string]*StrategyState, marks strategyMarks) (held bool, detail string) {
	if pr == nil || pr.MaxNotionalUSD <= 0 {
		return false, ""
	}
	total, gaps := portfolioNotional(strategies, marks)
	if total > pr.MaxNotionalUSD {
		return true, notionalCapHoldDetail(total, pr.MaxNotionalUSD)
	}
	if len(gaps) > 0 {
		return true, notionalCapGapDetail(gaps)
	}
	return false, ""
}
