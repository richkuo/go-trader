package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"trading-scheduler/strategyengine"
)

const (
	engineFundingContract  = 1       // FUNDING_RECORDS_CONTRACT in market_payload.py
	engineFundingMaxAgeMs  = 300_000 // FUNDING_RECORDS_MAX_AGE_MS in market_payload.py
	engineAbsorptionHTF    = "1h"
	engineLeadLagContextV1 = "bitcoin_lead_lag_inputs/v1"
	engineBookGroup        = "l2_books"
)

// sealedSections decodes the market sections that a strategy reads, from the same JSON text that a Python check gets.
func (c *engineCycle) sealedSections(entry feedStrategyRequirement) (map[string]any, error) {
	intervalMs, _ := hlCandleIntervalMs(entry.Signal.Timeframe)
	observations, macros, books := entry.observationNeeds(), entry.macroNeeds(), entry.bookNeeds()
	key := fmt.Sprintf("%v %v %v %d", observations, macros, books, intervalMs)
	c.mu.Lock()
	defer c.mu.Unlock()
	if cached, ok := c.sections[key]; ok {
		return cached, nil
	}
	payload := &marketPayload{}
	attachObservationPayloads(payload, c.snapshot, observations, intervalMs)
	attachMacroPayloads(payload, c.snapshot, macros)
	attachL2BookPayloads(payload, c.snapshot, books, feedBookSingleReserveBytes)
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	decoded, err := strategyengine.DecodeSealed(raw)
	if err != nil {
		return nil, err
	}
	sections, _ := decoded.(map[string]any)
	c.sections[key] = sections
	return sections, nil
}

func (e *engineCheck) bookSections() (map[string]any, error) {
	if e.books == nil {
		return e.cycle.sealedSections(e.entry)
	}
	return decodeEngineBooks(*e.books)
}

func decodeEngineBooks(books engineBooks) (map[string]any, error) {
	raw, err := json.Marshal(&marketPayload{L2Books: books.Sections, L2BooksRefused: books.Refused})
	if err != nil {
		return nil, err
	}
	decoded, err := strategyengine.DecodeSealed(raw)
	if err != nil {
		return nil, err
	}
	sections, _ := decoded.(map[string]any)
	return sections, nil
}

func (e *engineCheck) section(group, id, kind string) (any, error) {
	read := func() (map[string]any, error) { return e.cycle.sealedSections(e.entry) }
	if group == engineBookGroup {
		read = e.bookSections
	}
	sections, err := read()
	if err != nil {
		return nil, err
	}
	if refused, _ := sections["l2_books_refused"].(string); group == engineBookGroup && refused != "" {
		return map[string]any{"available": false, "kind": kind, "coin": e.symbol, "reason": refused}, nil
	}
	entries, _ := sections[group].(map[string]any)
	if section, ok := entries[id]; ok {
		return section, nil
	}
	return map[string]any{"available": false, "kind": kind, "coin": e.symbol, "reason": fmt.Sprintf("market payload carries no %s records", id)}, nil
}

func (e *engineCheck) funding() (marketFundingPayload, error) {
	payload, err := marketPayloadFor(e.cycle.snapshot, nil, []string{e.symbol})
	if err != nil {
		return marketFundingPayload{}, err
	}
	entry, ok := payload.Funding[e.symbol]
	switch {
	case !ok:
		return entry, fmt.Errorf("market payload carries no funding for %s", e.symbol)
	case entry.Error != "":
		return entry, fmt.Errorf("market payload funding for %s failed: %s", e.symbol, entry.Error)
	}
	return entry, nil
}

func (e *engineCheck) fundingScalar() (map[string]any, error) {
	entry, err := e.funding()
	switch {
	case err != nil:
		return nil, err
	case entry.ScalarError != "":
		return nil, fmt.Errorf("market payload funding scalar for %s failed: %s", e.symbol, entry.ScalarError)
	case !entry.HasScalar:
		return nil, fmt.Errorf("market payload carries no current funding rate for %s", e.symbol)
	}
	return map[string]any{"current_funding_rate": entry.Current, "avg_funding_rate_7d": entry.Avg7d}, nil
}

// fundingRecords gives the proven funding history from startMs. boundaryMs is the closed decision time, or 0 for a check that is not closed-bar.
func (e *engineCheck) fundingRecords(startMs, boundaryMs int64) ([]any, error) {
	entry, err := e.funding()
	from, to, through := entry.RecordsFromMs, entry.RecordsToMs, entry.RecordsThroughMs
	sealedAt := e.cycle.snapshot.SealedAt.UnixMilli()
	switch {
	case err != nil:
		return nil, err
	case entry.RecordsError != "":
		return nil, fmt.Errorf("market payload funding records for %s failed: %s", e.symbol, entry.RecordsError)
	case !entry.HasRecords:
		return nil, fmt.Errorf("market payload carries no funding history for %s", e.symbol)
	case entry.RecordsContract != engineFundingContract:
		return nil, fmt.Errorf("market payload funding for %s carries record coverage contract %d, want %d", e.symbol, entry.RecordsContract, engineFundingContract)
	case from <= 0 || to < from || through < to:
		return nil, fmt.Errorf("market payload funding coverage for %s is malformed: [%d, %d, %d]", e.symbol, from, to, through)
	case startMs < from:
		return nil, fmt.Errorf("the selected frame for %s starts at %d, before the proved funding range that starts at %d", e.symbol, startMs, from)
	case boundaryMs > 0 && through < boundaryMs:
		return nil, fmt.Errorf("the funding records for %s are proved through %d, before the closed decision boundary %d", e.symbol, through, boundaryMs)
	case boundaryMs == 0 && sealedAt-to > engineFundingMaxAgeMs:
		return nil, fmt.Errorf("the proved funding read for %s ended %d ms before the seal, over the %d ms limit", e.symbol, sealedAt-to, engineFundingMaxAgeMs)
	}
	var out []any
	last := from - 1
	for _, r := range entry.Records {
		if r.TimeMs <= last || r.TimeMs > to {
			return nil, fmt.Errorf("market payload funding record for %s at %d is out of order or outside the proved range [%d, %d]", e.symbol, r.TimeMs, from, to)
		}
		if last = r.TimeMs; r.TimeMs >= startMs && (boundaryMs == 0 || r.TimeMs <= boundaryMs) {
			out = append(out, map[string]any{"time": r.TimeMs, "rate": r.Rate})
		}
	}
	return out, nil
}

// hourlyCandles gives the one-hour bars that had closed at the cutoff.
func (e *engineCheck) hourlyCandles(cutoffMs int64) any {
	unavailable := map[string]any{"available": false}
	f := e.frames[feedKeyFor(e.symbol, engineAbsorptionHTF)]
	if f == nil {
		return unavailable
	}
	if err := strategyengine.CheckSealedTiming(f.rows, f.timing, engineAbsorptionHTF); err != nil {
		return unavailable
	}
	selection, err := strategyengine.SelectClosed(f.rows, f.timing.Bars, engineAbsorptionHTF, cutoffMs, 0, 1)
	if err != nil {
		return unavailable
	}
	rows := make([]any, len(selection.Rows))
	for i, row := range selection.Rows {
		rows[i] = []any{selection.Timings[i].OpenMS, row[1], row[2], row[3], row[4], row[5]}
	}
	return map[string]any{"available": true, "kind": "htf_candles", "interval_ms": int64(time.Hour / time.Millisecond), "timestamp_kind": strategyengine.TimestampOpen, "rows": rows}
}

// sealedInputs gives the market sections that the open strategy reads. boundaryMs is the closed decision time, or 0.
func (e *engineCheck) sealedInputs(openName string, params map[string]interface{}, boundaryMs int64) (map[string]any, error) {
	out := map[string]any{}
	var err error
	add := func(name, group, id, kind string) {
		if err == nil {
			out[name], err = e.section(group, id, kind)
		}
	}
	digest := func(name string) string {
		text, _ := params[name].(string)
		return text
	}
	switch openName {
	case openInterestBreakoutStrategyName:
		add("open_interest_observations", "observations", openInterestKeyFor(e.symbol).PayloadID(), feedObservationOpenInterest)
	case cumulativeVolumeDeltaStrategyName, sweepAbsorptionStrategyName:
		add("trade_flow_observations", "trade_flows", tradeFlowKeyFor(e.symbol).PayloadID(), feedObservationTradeFlow)
		if openName == sweepAbsorptionStrategyName {
			if boundaryMs == 0 {
				boundaryMs = e.cycle.snapshot.decisionCutoff().UnixMilli()
			}
			out["htf_candles"] = e.hourlyCandles(boundaryMs)
		}
	case volumeProfileReclaimStrategyName:
		add("volume_profile_observations", "volume_profiles", volumeProfileKeyFor(e.symbol).PayloadID(), feedObservationVolumeProfile)
	case perpetualPremiumStrategyName:
		add("premium_observations", "perp_premiums", premiumKeyFor(e.symbol).PayloadID(), feedObservationPerpPremium)
	case orderBookImbalanceStrategyName:
		add("l2_book_observations", engineBookGroup, l2BookKeyFor(e.symbol).PayloadID(), feedObservationL2Book)
	case macroEventBreakoutStrategyName:
		add("event_records", "macro_events", digest("calendar_sha256"), "macro_calendar")
		add("spread_records", "macro_quotes", e.symbol+"|"+digest("quote_sha256"), "macro_quotes")
	}
	return out, err
}

// openInputs completes the parameters of the open strategy. For bitcoin_lead_lag it can also give the frame that the decision reads, which holds
// only the bars that BTC has too.
func (e *engineCheck) openInputs(openName string, frame, decision *strategyengine.Frame) (map[string]interface{}, *strategyengine.Frame, error) {
	params := map[string]interface{}{}
	if e.refs.Open != nil {
		for name, v := range e.refs.Open.Params {
			params[name] = v
		}
	}
	var boundaryMs int64
	if e.slot.ClosedBar && decision != nil {
		boundaryMs = e.signal.selection.BoundaryMS
	}
	inputs, err := e.sealedInputs(openName, params, boundaryMs)
	if err != nil {
		return nil, nil, err
	}
	switch {
	case decision == nil:
	case openName == fundingScalarStrategyName && e.slot.Strategy == openName:
		inputs, err = e.fundingScalar()
	case openName == fundingRecordsStrategyName:
		records := e.closedFunding
		if !e.slot.ClosedBar {
			records, err = e.fundingRecords(frame.TimeMS[0], 0)
		}
		if len(records) > 0 {
			inputs["funding_records"] = records
		}
	case openName == bitcoinLeadLagStrategyName:
		var lead *strategyengine.Frame
		resolved, resolveErr := strategyengine.ResolveParams(openName, "futures", params)
		if resolveErr != nil {
			return nil, nil, resolveErr
		}
		lead, inputs["leader_context"], err = e.leadLagInputs(strategyengine.LeadLagSupportBars(resolved))
		if lead != nil {
			decision = lead
		}
	}
	for name, v := range inputs {
		params[name] = v
	}
	return params, decision, err
}

type leadLagSide struct {
	frame     *engineFrame
	selection *strategyengine.ClosedSelection
}

// selectLeadLag gives the newest closed bars of one coin. It refuses a defect in any closed bar, also in one that the strategy does not read.
func (e *engineCheck) selectLeadLag(coin string, cutoffMs int64, need int) (*leadLagSide, error) {
	key := feedKeyFor(coin, e.tf)
	f := e.frames[key]
	switch {
	case f == nil:
		return nil, fmt.Errorf("frame_missing: frame %s is absent from the sealed payload", key.PayloadID())
	case f.stale:
		return nil, fmt.Errorf("frame_stale: frame %s is stale", key.PayloadID())
	}
	if err := strategyengine.CheckSealedTiming(f.rows, f.timing, e.tf); err != nil {
		return nil, fmt.Errorf("timing_invalid: %w", err)
	}
	selection, err := strategyengine.SelectClosed(f.rows, f.timing.Bars, e.tf, cutoffMs, 0, 1)
	if err != nil {
		return nil, fmt.Errorf("timing_invalid: %w", err)
	}
	for i, row := range selection.Rows {
		if open, high, low, last := row[1], row[2], row[3], row[4]; max(open, last) > high || min(open, last) < low {
			return nil, fmt.Errorf("invalid_row: frame %s closed row %d has inconsistent high/low geometry", key.PayloadID(), i)
		}
	}
	extra := len(selection.Rows) - need
	if extra < 0 {
		return nil, fmt.Errorf("insufficient_history: frame %s has %d closed bars at the cutoff, needs %d", key.PayloadID(), len(selection.Rows), need)
	}
	newest := *selection
	newest.Rows, newest.Timings = selection.Rows[extra:], selection.Timings[extra:]
	return &leadLagSide{f, &newest}, nil
}

func (e *engineCheck) leadLagInputs(need int) (*strategyengine.Frame, any, error) {
	follower := strings.ToUpper(e.symbol)
	unavailable := func(reason, detail string) (*strategyengine.Frame, any, error) {
		return nil, map[string]any{"kind": engineLeadLagContextV1, "available": false, "hold_reason": reason, "detail": detail, "follower": follower}, nil
	}
	if follower == bitcoinLeadLagLeaderCoin {
		return unavailable("follower_is_leader", "the follower is the BTC leader")
	}
	cutoffMs := e.cycle.snapshot.decisionCutoff().UnixMilli()
	var sides [2]*leadLagSide
	for i, coin := range []string{follower, bitcoinLeadLagLeaderCoin} {
		side, err := e.selectLeadLag(coin, cutoffMs, need)
		if err != nil {
			reason, detail, _ := strings.Cut(err.Error(), ": ")
			return unavailable(reason, detail)
		}
		sides[i] = side
	}
	own, leader := sides[0].selection, sides[1].selection
	if own.BoundaryMS != leader.BoundaryMS {
		return unavailable("boundary_mismatch", fmt.Sprintf("follower last closed boundary %d != leader %d", own.BoundaryMS, leader.BoundaryMS))
	}
	opens, closes := make([]any, need), make([]any, need)
	for i, t := range own.Timings {
		if t.OpenMS != leader.Timings[i].OpenMS {
			return unavailable("bar_mismatch", fmt.Sprintf("selected row %d follower opens %d, leader opens %d", i, t.OpenMS, leader.Timings[i].OpenMS))
		}
		if i > 0 && t.OpenMS-own.Timings[i-1].OpenMS != own.IntervalMS {
			return unavailable("bar_gap", fmt.Sprintf("selected rows %d and %d are not adjacent", i-1, i))
		}
		opens[i], closes[i] = t.OpenMS, leader.Rows[i][4]
	}
	frame, err := own.Frame()
	return frame, map[string]any{"kind": engineLeadLagContextV1, "available": true, "basis": "sealed_closed", "leader": bitcoinLeadLagLeaderCoin, "follower": follower,
		"sealed_at_ms": e.cycle.snapshot.SealedAt.UnixMilli(), "cutoff_ms": cutoffMs, "boundary_ms": own.BoundaryMS, "leader_open_ms": opens, "leader_close": closes,
		"leader_last_recv_at_ms": sides[1].frame.lastRecvAtMs, "follower_last_recv_at_ms": sides[0].frame.lastRecvAtMs}, err
}
