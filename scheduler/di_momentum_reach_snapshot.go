package main

import (
	"fmt"
	"math"
	"strings"
	"time"
)

const (
	diMomentumReachSnapshotVersion = 1

	diMomentumReachStopNone         = "no_recorded_stop"
	diMomentumReachStopNotAdverse   = "not_adverse_side"
	diMomentumReachStopZeroDistance = "zero_distance"
	diMomentumReachStopOutOfRange   = "outside_supported_range"
)

type diMomentumReachLevel struct {
	RatePct     int64   `json:"rate_pct"`
	DistanceATR float64 `json:"distance_atr"`
	Price       float64 `json:"price"`
	Count       int64   `json:"count"`
	SharePct    float64 `json:"share_pct"`
}

type diMomentumReachStop struct {
	Kind        string   `json:"kind,omitempty"`
	Label       string   `json:"label,omitempty"`
	TriggerPx   float64  `json:"trigger_px,omitempty"`
	CopiedAtMs  int64    `json:"copied_at_ms,omitempty"`
	DistanceATR *float64 `json:"distance_atr,omitempty"`
	Count       *int64   `json:"count,omitempty"`
	SharePct    *float64 `json:"share_pct,omitempty"`
	Omitted     string   `json:"omitted,omitempty"`
}

type diMomentumReachSnapshot struct {
	SnapshotVersion     int                    `json:"snapshot_version"`
	EventID             string                 `json:"event_id"`
	ArtifactSHA256      string                 `json:"artifact_sha256"`
	ArtifactExpiresAtMs int64                  `json:"artifact_expires_at_ms"`
	MeasurementVersion  string                 `json:"measurement_version"`
	MeasurementSHA256   string                 `json:"measurement_sha256"`
	BarOpenMs           int64                  `json:"bar_open_ms"`
	BarCloseMs          int64                  `json:"bar_close_ms"`
	AnchorClose         float64                `json:"anchor_close"`
	ATR                 float64                `json:"atr"`
	Direction           string                 `json:"direction"`
	Identity            candleIdentity         `json:"identity"`
	Selected            int64                  `json:"selected"`
	Determinate         int64                  `json:"determinate"`
	SupportedMaxATR     float64                `json:"supported_max_atr"`
	Levels              []diMomentumReachLevel `json:"levels"`
	Stop                diMomentumReachStop    `json:"stop"`
}

func (s *diMomentumReachSnapshot) clone() *diMomentumReachSnapshot {
	if s == nil {
		return nil
	}
	cp := *s
	cp.Levels = append([]diMomentumReachLevel(nil), s.Levels...)
	if s.Stop.DistanceATR != nil {
		v := *s.Stop.DistanceATR
		cp.Stop.DistanceATR = &v
	}
	if s.Stop.Count != nil {
		v := *s.Stop.Count
		cp.Stop.Count = &v
	}
	if s.Stop.SharePct != nil {
		v := *s.Stop.SharePct
		cp.Stop.SharePct = &v
	}
	return &cp
}

func diMomentumReachDirection(side string) string {
	if side == "long" {
		return "down"
	}
	if side == "short" {
		return "up"
	}
	return ""
}

func diMomentumReachInputReason(r diMomentumCalcResult, frame marketFrame) string {
	if !diMomentumFinitePositive(r.Close) {
		return "the calculation returned no finite positive close"
	}
	if !diMomentumFinitePositive(r.ATR) {
		return "the ATR is zero"
	}
	if frame.Timing == nil || len(frame.Timing.Bars) != len(frame.Rows) {
		return "the frame carries no per-row timing to verify the close"
	}
	for i, b := range frame.Timing.Bars {
		open, ok := b[0].(int64)
		if !ok || open != r.BarOpenMs {
			continue
		}
		if hasClose, _ := b[2].(bool); !hasClose {
			return "the selected bar is not closed in the frame"
		}
		if frame.Rows[i].Close != r.Close {
			return "the close does not match the selected bar"
		}
		return ""
	}
	return "the selected bar is not in the frame"
}

func diMomentumReachKeyFor(calc diMomentumCalc, p DIMomentumProfile, side, measurementSHA string) (diMomentumReachCellKey, candleIdentity, string) {
	id, ok := candleIdentityForFeedKey(calc.FeedKey)
	if !ok || id.Venue != candleVenueHyperliquid {
		return diMomentumReachCellKey{}, candleIdentity{}, "the feed has no Hyperliquid market identity"
	}
	dir := diMomentumReachDirection(side)
	if dir == "" {
		return diMomentumReachCellKey{}, candleIdentity{}, "the position side is not long or short"
	}
	r := calc.Result
	return diMomentumReachCellKey{
		Venue: id.Venue, Network: id.Network, InstrumentClass: id.InstrumentClass, Symbol: id.Symbol, Timeframe: id.Timeframe,
		Direction: dir,
		Signal: diMomentumReachSignalKey{CalcVersion: r.CalcVersion, ClosureRule: r.ClosureRule, Period: p.Period, ADXThreshold: p.threshold(),
			ATRPeriod: r.ATRPeriod, ATRMethod: r.ATRMethod, Rows: r.Rows},
		MeasurementSHA256: measurementSHA,
	}, id, ""
}

func diMomentumReachPrice(close, atr, d float64, dir string) float64 {
	if dir == "down" {
		return close - d*atr
	}
	return close + d*atr
}

func diMomentumSharePct(count, n int64) float64 {
	if n <= 0 {
		return 0
	}
	return float64(count) * 100 / float64(n)
}

func buildDIMomentumReachDraft(table *diMomentumReachTable, calc diMomentumCalc, p DIMomentumProfile, pos diMomentumPositionCopy,
	stop *diMomentumStopView, now time.Time) (*diMomentumReachSnapshot, string) {
	if table == nil {
		return nil, "no reach artifact is loaded"
	}
	if !table.fresh(now.UTC().UnixMilli()) {
		return nil, "the reach artifact is outside its publication window"
	}
	if calc.ReachReason != "" {
		return nil, calc.ReachReason
	}
	key, id, why := diMomentumReachKeyFor(calc, p, pos.Side, table.MeasurementSHA256)
	if why != "" {
		return nil, why
	}
	cell, ok := table.lookup(key)
	if !ok {
		return nil, "no artifact cell matches this market, timeframe, direction and calculation"
	}
	r := calc.Result
	snap := &diMomentumReachSnapshot{
		SnapshotVersion: diMomentumReachSnapshotVersion, ArtifactSHA256: table.SHA256, ArtifactExpiresAtMs: table.ExpiresAtMs,
		MeasurementVersion: diMomentumReachMeasurementVersion, MeasurementSHA256: table.MeasurementSHA256,
		BarOpenMs: r.BarOpenMs, BarCloseMs: r.BoundaryMs, AnchorClose: r.Close, ATR: r.ATR, Direction: key.Direction, Identity: id,
		Selected: cell.Counts.Full.Selected, Determinate: cell.Counts.Full.Determinate, SupportedMaxATR: cell.SupportedMaxATR,
	}
	for _, rate := range diMomentumReachRates {
		e, ok := cell.levelFor(rate[0], rate[1])
		if !ok {
			continue
		}
		price := diMomentumReachPrice(r.Close, r.ATR, e.D, key.Direction)
		if !diMomentumFinitePositive(price) {
			continue
		}
		snap.Levels = append(snap.Levels, diMomentumReachLevel{RatePct: rate[0] * 100 / rate[1], DistanceATR: e.D, Price: price, Count: e.N,
			SharePct: diMomentumSharePct(e.N, snap.Determinate)})
	}
	if len(snap.Levels) == 0 {
		return nil, "no supported level for this cell"
	}
	snap.Stop = diMomentumReachStopRow(cell, stop, pos, r.Close, r.ATR, key.Direction, snap.Determinate)
	return snap, ""
}

func diMomentumReachStopRow(cell *diMomentumReachCell, stop *diMomentumStopView, pos diMomentumPositionCopy, close, atr float64, dir string, n int64) diMomentumReachStop {
	if stop == nil || !diMomentumFinitePositive(stop.TriggerPx) {
		return diMomentumReachStop{Omitted: diMomentumReachStopNone}
	}
	row := diMomentumReachStop{Kind: stop.Kind, Label: "stop recorded at the warning", TriggerPx: stop.TriggerPx}
	if !pos.CopiedAt.IsZero() {
		row.CopiedAtMs = pos.CopiedAt.UTC().UnixMilli()
	}
	d := (close - stop.TriggerPx) / atr
	if dir == "up" {
		d = (stop.TriggerPx - close) / atr
	}
	switch {
	case math.IsNaN(d) || math.IsInf(d, 0) || d < 0:
		row.Omitted = diMomentumReachStopNotAdverse
		return row
	case d == 0:
		row.Omitted = diMomentumReachStopZeroDistance
		return row
	}
	row.DistanceATR = &d
	count, ok := cell.shareAt(d)
	if !ok {
		row.Omitted = diMomentumReachStopOutOfRange
		return row
	}
	share := diMomentumSharePct(count, n)
	row.Count, row.SharePct = &count, &share
	return row
}

func formatDIMomentumReachLines(s *diMomentumReachSnapshot) string {
	if s == nil {
		return ""
	}
	var b strings.Builder
	against := "down"
	if s.Direction == "up" {
		against = "up"
	}
	fmt.Fprintf(&b, "Past reach (artifact %s, %s; %s %s bar closed %s UTC, close %s, ATR %s):\n",
		s.ArtifactSHA256[:12], s.MeasurementVersion, s.Identity.Symbol, s.Identity.Timeframe,
		time.UnixMilli(s.BarCloseMs).UTC().Format("2006-01-02 15:04"), formatDIMomentumPrice(s.AnchorClose), formatDIMomentumPrice(s.ATR))
	for _, l := range s.Levels {
		fmt.Fprintf(&b, "- %d%% level: %.2f ATR %s at %s; observed in %d of %d past samples (%.1f%%)\n",
			l.RatePct, l.DistanceATR, against, formatDIMomentumPrice(l.Price), l.Count, s.Determinate, l.SharePct)
	}
	switch {
	case s.Stop.Omitted == diMomentumReachStopNone:
	case s.Stop.Count != nil && s.Stop.DistanceATR != nil:
		fmt.Fprintf(&b, "- Stop recorded at the warning %s: %.2f ATR %s; observed in %d of %d past samples (%.1f%%)\n",
			formatDIMomentumPrice(s.Stop.TriggerPx), *s.Stop.DistanceATR, against, *s.Stop.Count, s.Determinate, *s.Stop.SharePct)
	default:
		fmt.Fprintf(&b, "- Stop recorded at the warning %s: no past share (%s)\n", formatDIMomentumPrice(s.Stop.TriggerPx), strings.ReplaceAll(s.Stop.Omitted, "_", " "))
	}
	b.WriteString("Past observations only: no forecast, target price or stop advice.")
	return b.String()
}

func diMomentumEnrichedMessage(base string, s *diMomentumReachSnapshot) string {
	return base + "\n" + formatDIMomentumReachLines(s)
}
