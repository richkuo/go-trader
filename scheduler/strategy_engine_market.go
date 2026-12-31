package main

import (
	"fmt"
	"slices"
	"strings"

	"trading-scheduler/strategyengine"
)

type engineMarket struct {
	platform      string
	closureRule   string
	textColumns   []string
	fullPrecision []string
	restingLimit  bool
	namedHolds    bool
	currentTiming func(timeframe string, closedBar bool) strategyengine.Timing
	closedFrame   func(selection *strategyengine.ClosedSelection) (*strategyengine.Frame, error)
	checkTiming   func(rows [][]float64, timing *strategyengine.SealedTiming, timeframe string) error
	barTime       func(ms int64) string
	historySource string
	closedRefused map[string]string
	closedGap     string
	freshClosed   func(selection *strategyengine.ClosedSelection, timeframe string, atMs, cutoffMs int64) error
}

var hyperliquidEngineMarket = &engineMarket{
	platform:    "futures",
	closureRule: strategyengine.RuleHyperliquidNative,
	textColumns: []string{"eom_reason", "ama_reason", "dt_reason", "erp_reason", "stc_reason", "rcr_reason",
		"trix_reason", "cpr_reason", "mir_reason", "cce_reason", "smi_reason", "efp_reason",
		"tsi_reason", "klinger_reason", "cvd_reason", "meb_reason", "bll_reason", "vpr_reason",
		"ppr_reason", "obi_reason", "vsb_reason", "sai_reason", "invfvg_reason"},
	fullPrecision: []string{"eom_", "mfi_", "ama_", "dt_", "erp_", "stc_", "rcr_", "trix_", "cpr_", "mir_",
		"cce_", "smi_", "efp_", "tsi_", "klinger_", "vsb_", "sai_", "invfvg_"},
	restingLimit: true,
	namedHolds:   true,
	currentTiming: func(timeframe string, _ bool) strategyengine.Timing {
		return strategyengine.Timing{IntervalMS: strategyengine.FixedDurationMS(timeframe), Decision: &strategyengine.DecisionTime{}}
	},
	closedFrame: (*strategyengine.ClosedSelection).Frame,
	checkTiming: strategyengine.CheckSealedTiming,
	barTime:     pythonISOTime,
}

func (c *engineCycle) selectClosed(f *engineFrame, timeframe string, atMs int64, limit, minRows int) (*strategyengine.ClosedSelection, error) {
	m := c.market
	if why, refused := m.closedRefused[timeframe]; refused {
		return nil, fmt.Errorf("closed_bar_decisions does not support %s on %s: %s", timeframe, m.historySource, why)
	}
	rows, timing := f.tail(limit + 1)
	if err := m.checkTiming(rows, timing, timeframe); err != nil {
		return nil, err
	}
	return m.fresh(rows, timing, timeframe, atMs, c.cutoffMs(), limit, minRows)
}

func (m *engineMarket) fresh(rows [][]float64, timing *strategyengine.SealedTiming, timeframe string, atMs, cutoffMs int64, limit, minRows int) (*strategyengine.ClosedSelection, error) {
	selection, err := strategyengine.SelectClosed(rows, timing.Bars, timeframe, atMs, limit, minRows)
	if err == nil && m.freshClosed != nil {
		err = m.freshClosed(selection, timeframe, atMs, cutoffMs)
	}
	if err != nil {
		return nil, err
	}
	return selection, nil
}

func (m *engineMarket) hold(role, timeframe, reason string) string {
	if !m.namedHolds {
		return reason
	}
	return fmt.Sprintf("%s %s: %s", role, timeframe, reason)
}

func (m *engineMarket) keepsFullPrecision(column string) bool {
	return slices.ContainsFunc(m.fullPrecision, func(prefix string) bool { return strings.HasPrefix(column, prefix) })
}
