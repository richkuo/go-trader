package main

import (
	"fmt"
	"math"
	"time"
)

func diMomentumOutcomeStopFor(stop *diMomentumStopView, pos diMomentumPositionCopy, close, atr float64, dir string) diMomentumOutcomeStop {
	if stop == nil || !diMomentumFinitePositive(stop.TriggerPx) {
		return diMomentumOutcomeStop{Omitted: diMomentumReachStopNone}
	}
	out := diMomentumOutcomeStop{Kind: stop.Kind, TriggerPx: stop.TriggerPx}
	if !pos.CopiedAt.IsZero() {
		out.CopiedAtMs = pos.CopiedAt.UTC().UnixMilli()
	}
	if !diMomentumFinitePositive(close) || !diMomentumFinitePositive(atr) {
		out.Omitted = "anchor_unavailable"
		return out
	}
	d := (close - stop.TriggerPx) / atr
	if dir == "up" {
		d = (stop.TriggerPx - close) / atr
	}
	switch {
	case math.IsNaN(d) || math.IsInf(d, 0) || d < 0:
		out.Omitted = diMomentumReachStopNotAdverse
	case d == 0:
		out.Omitted = diMomentumReachStopZeroDistance
	default:
		out.DistanceATR = &d
	}
	return out
}

func diMomentumOutcomeHistoryFor(table *diMomentumReachTable, policy *DIMomentumOutcomeConfig, calc diMomentumCalc, p DIMomentumProfile, side string,
	stopATR *float64, now time.Time) diMomentumOutcomeHistory {
	if table == nil {
		return diMomentumOutcomeHistory{Reason: "no reach artifact was loaded at reservation"}
	}
	if !table.fresh(now.UTC().UnixMilli()) {
		return diMomentumOutcomeHistory{Reason: "the reach artifact was outside its publication window at reservation"}
	}
	if table.HorizonBars != policy.HorizonBars || table.PullbackATR != policy.PullbackATR {
		return diMomentumOutcomeHistory{Reason: fmt.Sprintf("the artifact measures horizon %d and pullback %g ATR; the outcome policy uses horizon %d and pullback %g ATR",
			table.HorizonBars, table.PullbackATR, policy.HorizonBars, policy.PullbackATR)}
	}
	if stopATR == nil {
		return diMomentumOutcomeHistory{Reason: "no eligible recorded stop distance"}
	}
	key, _, why := diMomentumReachKeyFor(calc, p, side, table.MeasurementSHA256)
	if why != "" {
		return diMomentumOutcomeHistory{Reason: why}
	}
	cell, ok := table.lookup(key)
	if !ok {
		return diMomentumOutcomeHistory{Reason: "no artifact cell matches this market, timeframe, direction and calculation"}
	}
	n, ok := cell.shareAt(*stopATR)
	if !ok {
		return diMomentumOutcomeHistory{Reason: "the stop distance is outside the artifact's supported range"}
	}
	det := cell.Counts.Full.Determinate
	return diMomentumOutcomeHistory{ArtifactSHA256: table.SHA256, MeasurementSHA256: table.MeasurementSHA256, CellJSON: diMomentumOutcomeJSON(key),
		ReachN: &n, Determinate: &det}
}

func buildDIMomentumOutcomeDraft(policy *DIMomentumOutcomeConfig, table *diMomentumReachTable, calc diMomentumCalc, p DIMomentumProfile,
	pos diMomentumPositionCopy, stop *diMomentumStopView, now time.Time) *diMomentumOutcomeDraft {
	if policy == nil {
		return nil
	}
	r := calc.Result
	dir := diMomentumReachDirection(pos.Side)
	interval, _ := hlCandleIntervalMs(p.Timeframe)
	d := &diMomentumOutcomeDraft{
		SignalJSON: diMomentumOutcomeJSON(diMomentumReachSignalKey{CalcVersion: r.CalcVersion, ClosureRule: r.ClosureRule, Period: p.Period,
			ADXThreshold: p.threshold(), ATRPeriod: r.ATRPeriod, ATRMethod: r.ATRMethod, Rows: r.Rows}),
		FeedKey: calc.FeedKey, IntervalMs: interval, SourceClass: calc.SourceClass, SourceDetail: calc.SourceDetail,
		AnchorOpenMs: r.BarOpenMs, AnchorClose: r.BoundaryMs, ClosePx: r.Close, ATR: r.ATR, Direction: dir,
		RuleVersion: diMomentumOutcomeRuleVersion, HorizonBars: policy.HorizonBars, PullbackATR: policy.PullbackATR,
	}
	if math.IsNaN(d.ClosePx) || math.IsInf(d.ClosePx, 0) {
		d.ClosePx = 0
	}
	if math.IsNaN(d.ATR) || math.IsInf(d.ATR, 0) {
		d.ATR = 0
	}
	d.Stop = diMomentumOutcomeStopFor(stop, pos, r.Close, r.ATR, dir)
	if id, ok := candleIdentityForFeedKey(calc.FeedKey); ok {
		d.SeriesJSON = diMomentumOutcomeJSON(id)
	}
	switch {
	case dir == "":
		d.Unavailable = "the position side is not long or short"
	case calc.ReachReason != "":
		d.Unavailable = "the anchor is not proved: " + calc.ReachReason
	case d.SeriesJSON == "":
		d.Unavailable = "the feed has no Hyperliquid market identity"
	case interval <= 0 || r.BoundaryMs != r.BarOpenMs+interval:
		d.Unavailable = "the anchor bar does not match the profile interval"
	case calc.SourceClass == diMomentumSourceSharedBackup:
		d.Unavailable = "the anchor came from the backup shared feed (full failover); outcome evidence needs the primary or embedded source"
	case calc.SourceClass != diMomentumSourceEmbedded && calc.SourceClass != diMomentumSourceSharedPrimary:
		d.Unavailable = "the anchor source cannot be proved"
	}
	if d.Unavailable == "" {
		d.History = diMomentumOutcomeHistoryFor(table, policy, calc, p, pos.Side, d.Stop.DistanceATR, now)
	} else {
		d.History = diMomentumOutcomeHistory{Reason: "the outcome is unavailable"}
	}
	return d
}
