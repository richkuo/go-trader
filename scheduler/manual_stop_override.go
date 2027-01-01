package main

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
)

const (
	hlStopResting  = "resting"
	hlStopRejected = "rejected"
	hlStopNotSent  = "not_sent"
	hlStopUnknown  = "unknown"
	hlStopFilled   = "filled"
)

type hlStopEvidence struct {
	Outcome            string  `json:"outcome"`
	RequestedSize      float64 `json:"requested_size,omitempty"`
	RequestedTriggerPx float64 `json:"requested_trigger_px,omitempty"`
	OrderID            int64   `json:"order_id,omitempty"`
	ClientOrderID      string  `json:"client_order_id,omitempty"`
	Status             string  `json:"status,omitempty"`
	FillQty            float64 `json:"fill_qty,omitempty"`
	FillAvgPx          float64 `json:"fill_avg_px,omitempty"`
	FillFee            float64 `json:"fill_fee,omitempty"`
	FillProven         bool    `json:"fill_proven,omitempty"`
	Detail             string  `json:"detail,omitempty"`
}

type manualStopOutcome string

const (
	manualStopResting       manualStopOutcome = "resting"
	manualStopRefused       manualStopOutcome = "refused"
	manualStopFilledFull    manualStopOutcome = "filled_full"
	manualStopFilledPartial manualStopOutcome = "filled_partial"
	manualStopUnresolved    manualStopOutcome = "unresolved"
)

type manualStopVerdict struct {
	Outcome   manualStopOutcome
	Reason    string
	OrderID   int64
	TriggerPx float64
	FillQty   float64
	FillAvgPx float64
	FillFee   float64
}

func hlStopSizeTolerance(size float64) float64 {
	return math.Max(1e-9, math.Abs(size)*1e-6)
}

func stopDetailText(text string) string {
	return redactHLKeyLike(strings.Join(strings.Fields(text), " "))
}

func classifyManualStopEvidence(ev *hlStopEvidence) manualStopVerdict {
	if ev == nil {
		return manualStopVerdict{Outcome: manualStopUnresolved, Reason: "the order engine returned no stop evidence"}
	}
	out := manualStopVerdict{Outcome: manualStopUnresolved, OrderID: max(ev.OrderID, 0), Reason: stopDetailText(ev.Detail)}
	if finitePositive(ev.RequestedTriggerPx) {
		out.TriggerPx = ev.RequestedTriggerPx
	}
	unresolved := func(reason string) manualStopVerdict {
		if out.Reason == "" {
			out.Reason = reason
		} else {
			out.Reason = stopDetailText(reason + ": " + out.Reason)
		}
		return out
	}
	hasFill := ev.FillProven || ev.FillQty != 0
	switch ev.Outcome {
	case hlStopResting:
		if out.OrderID <= 0 || out.TriggerPx <= 0 || hasFill || ev.Detail != "" {
			return unresolved("the stop is reported as resting, but its order id, trigger or fill data contradicts that")
		}
		out.Outcome = manualStopResting
		return out
	case hlStopRejected, hlStopNotSent:
		if hasFill {
			return unresolved("the stop is reported as refused, but it carries a fill")
		}
		out.Outcome = manualStopRefused
		if out.Reason == "" {
			out.Reason = "the venue refused the stop"
			if ev.Outcome == hlStopNotSent {
				out.Reason = "the stop was not sent"
			}
		}
		return out
	case hlStopFilled:
		switch {
		case !ev.FillProven || out.OrderID <= 0 || !finitePositive(ev.FillQty) || !finitePositive(ev.FillAvgPx) || math.IsNaN(ev.FillFee) || math.IsInf(ev.FillFee, 0):
			return unresolved("the stop is reported as filled, but no fill of its order proves the size, price and fee")
		case !finitePositive(ev.RequestedSize) || ev.FillQty > ev.RequestedSize+hlStopSizeTolerance(ev.RequestedSize):
			return unresolved(fmt.Sprintf("the stop filled %v, which does not agree with its order size %v", ev.FillQty, ev.RequestedSize))
		}
		out.FillQty, out.FillAvgPx, out.FillFee = ev.FillQty, ev.FillAvgPx, ev.FillFee
		out.Outcome = manualStopFilledFull
		if ev.FillQty < ev.RequestedSize-hlStopSizeTolerance(ev.RequestedSize) {
			out.Outcome = manualStopFilledPartial
			out.Reason = fmt.Sprintf("the stop filled %v of %v, and the state of the rest is not proven", ev.FillQty, ev.RequestedSize)
		}
		return out
	}
	return unresolved("the outcome of the stop placement is unknown")
}

func newManualStopOverride(symbol, side string, pct float64) *manualStopOverride {
	return &manualStopOverride{Version: manualStopOverrideVersion, Pct: pct, Side: side, Symbol: symbol, AccountKey: hyperliquidEntryAccountKey(),
		Hold: stopHoldUnresolved, HoldReason: "the outcome of the stop placement is not known"}
}

func manualStopFromExecute(res *HyperliquidExecuteResult, symbol, side string, pct float64) (*manualStopOverride, manualStopVerdict) {
	o := newManualStopOverride(symbol, side, pct)
	ev := executeStopEvidence(res, side, pct)
	if ev != nil {
		if fill := res.Execution.Fill; fill.OID > 0 {
			o.EntryOrderID = strconv.FormatInt(fill.OID, 10)
		}
		o.EntryCloid, o.StopCloid = res.ClientOrderID, res.StopClientOrderID
		o.SubmittedAtMs, o.StopDeadlineMs = res.SubmittedAtMs, res.StopExpiresAfterMs
		o.RequestedSize, o.RequestedTriggerPx = ev.RequestedSize, ev.RequestedTriggerPx
	}
	v := classifyManualStopEvidence(ev)
	return o.apply(v), v
}

func manualStopFromRecovery(o *manualStopOverride, in *hlSendIntent, ev entryIntentEvidence) (*manualStopOverride, manualStopVerdict) {
	orderID, _ := strconv.ParseInt(ev.StopOrderID, 10, 64)
	stop := &hlStopEvidence{Outcome: hlStopUnknown, OrderID: orderID, ClientOrderID: in.StopCloid, Status: ev.StopStatus, RequestedSize: ev.StopSize, RequestedTriggerPx: ev.StopTriggerPx}
	if !finitePositive(stop.RequestedSize) {
		stop.RequestedSize = ev.FilledQty
	}
	if !finitePositive(stop.RequestedTriggerPx) {
		stop.RequestedTriggerPx = ev.AvgPx * (1 - o.Pct/100)
		if o.Side == "short" {
			stop.RequestedTriggerPx = ev.AvgPx * (1 + o.Pct/100)
		}
	}
	state := hlVenueOrderState(ev.StopStatus)
	switch {
	case ev.StopFilledQty > 0:
		stop.Outcome, stop.FillProven = hlStopFilled, true
		stop.FillQty, stop.FillAvgPx, stop.FillFee = ev.StopFilledQty, ev.StopAvgPx, ev.StopFee
	case ev.StopUnproven:
		stop.Detail = fmt.Sprintf("stop order %d executed, but its fill history does not cover the size", orderID)
	case state == "live":
		stop.Outcome = hlStopResting
	case state == "rejected" || state == "cancelled":
		stop.Outcome, stop.Detail = hlStopRejected, fmt.Sprintf("the venue shows stop order %d as %s", orderID, ev.StopStatus)
	case ev.StopStatus == entryStopNotPlaced:
		stop.Outcome, stop.Detail = hlStopNotSent, "no order or fill carries the stop client id after its deadline"
	}
	v := classifyManualStopEvidence(stop)
	return o.with(func(next *manualStopOverride) {
		next.EntryOrderID, next.EntryCloid, next.StopCloid = ev.VenueOrderID, in.Cloid, in.StopCloid
		next.SubmittedAtMs, next.StopDeadlineMs, next.AccountKey = in.CreatedAtMs, in.StopExpiresAfterMs, in.AccountKey
		next.RequestedSize, next.RequestedTriggerPx = stop.RequestedSize, stop.RequestedTriggerPx
	}).apply(v), v
}

func executeStopEvidence(res *HyperliquidExecuteResult, side string, pct float64) *hlStopEvidence {
	if res == nil || res.Execution == nil || res.Execution.Fill == nil {
		return nil
	}
	fill := res.Execution.Fill
	trigger := fill.AvgPx * (1 - pct/100)
	if side == "short" {
		trigger = fill.AvgPx * (1 + pct/100)
	}
	ev := &hlStopEvidence{Outcome: hlStopUnknown, RequestedSize: fill.TotalSz, OrderID: fill.StopLossOID, RequestedTriggerPx: fill.StopLossTriggerPx, Detail: res.StopLossError}
	if res.StopLoss != nil {
		*ev = *res.StopLoss
		if ev.Outcome == hlStopResting && (res.StopLossError != "" || res.StopLossFilledImmediately || fill.StopLossOID != ev.OrderID) {
			ev.Outcome, ev.Detail = hlStopUnknown, "the order engine reports a resting stop and a different result for the same stop"
		}
	} else if ev.OrderID > 0 && finitePositive(ev.RequestedTriggerPx) && res.StopLossError == "" && !res.StopLossFilledImmediately {
		ev.Outcome = hlStopResting
	}
	if !finitePositive(ev.RequestedTriggerPx) {
		ev.RequestedTriggerPx = trigger
	}
	return ev
}

const (
	manualStopOverrideVersion = 1

	stopHoldRefused           = "refused"
	stopHoldUnresolved        = "unresolved"
	stopHoldOperatorCancelled = "operator_cancelled"
)

type manualStopOverride struct {
	Version            int     `json:"version"`
	Pct                float64 `json:"pct"`
	Side               string  `json:"side"`
	Symbol             string  `json:"symbol"`
	Hold               string  `json:"hold,omitempty"`
	HoldReason         string  `json:"hold_reason,omitempty"`
	AccountKey         string  `json:"account_key,omitempty"`
	EntryOrderID       string  `json:"entry_order_id,omitempty"`
	EntryCloid         string  `json:"entry_cloid,omitempty"`
	StopCloid          string  `json:"stop_cloid,omitempty"`
	SubmittedAtMs      int64   `json:"submitted_at_ms,omitempty"`
	StopDeadlineMs     int64   `json:"stop_deadline_ms,omitempty"`
	RequestedSize      float64 `json:"requested_size,omitempty"`
	RequestedTriggerPx float64 `json:"requested_trigger_px,omitempty"`
	LastTriggerPx      float64 `json:"last_trigger_px,omitempty"`
	StopOrderID        int64   `json:"stop_order_id,omitempty"`
	FillQty            float64 `json:"fill_qty,omitempty"`
	FillAvgPx          float64 `json:"fill_avg_px,omitempty"`
	FillFee            float64 `json:"fill_fee,omitempty"`
	PositionID         string  `json:"position_id,omitempty"`

	raw string
}

func (o *manualStopOverride) with(change func(next *manualStopOverride)) *manualStopOverride {
	if o == nil {
		return nil
	}
	next := *o
	change(&next)
	return &next
}

func (o *manualStopOverride) held(hold, reason string) *manualStopOverride {
	return o.with(func(next *manualStopOverride) { next.Hold, next.HoldReason = hold, stopDetailText(reason) })
}

func (o *manualStopOverride) unreadable() bool { return o != nil && o.raw != "" }

func (o *manualStopOverride) boundTo(pos *Position) bool {
	return o != nil && !o.unreadable() && pos != nil && o.PositionID != "" && o.PositionID == pos.TradePositionID
}

func (o *manualStopOverride) provable(pos *Position) bool {
	return o.boundTo(pos) && o.sentFromThisAccount()
}

func (o *manualStopOverride) sentFromThisAccount() bool {
	return o != nil && o.EntryCloid != "" && o.StopCloid != "" && o.SubmittedAtMs > 0 && o.AccountKey == hyperliquidEntryAccountKey()
}

func (o *manualStopOverride) operatorEdited(pos *Position, hold, reason string) *manualStopOverride {
	next := o.held(hold, reason)
	if next == nil {
		return nil
	}
	next.raw, next.Version = "", manualStopOverrideVersion
	next.Side, next.Symbol, next.PositionID = pos.Side, pos.Symbol, pos.TradePositionID
	if hold == "" {
		next.StopOrderID, next.LastTriggerPx = pos.StopLossOID, pos.StopLossTriggerPx
	}
	return next
}

func (o *manualStopOverride) adopted(orderID int64, triggerPx float64) *manualStopOverride {
	return o.with(func(next *manualStopOverride) {
		next.Hold, next.HoldReason = "", ""
		next.StopOrderID, next.LastTriggerPx = orderID, triggerPx
	})
}

func (o *manualStopOverride) proveFill(v manualStopVerdict) *manualStopOverride {
	return o.with(func(next *manualStopOverride) {
		next.StopOrderID, next.FillQty, next.FillAvgPx, next.FillFee = v.OrderID, v.FillQty, v.FillAvgPx, v.FillFee
	})
}

func (o *manualStopOverride) apply(v manualStopVerdict) *manualStopOverride {
	switch v.Outcome {
	case manualStopResting:
		return o.adopted(v.OrderID, v.TriggerPx)
	case manualStopRefused:
		return o.held(stopHoldRefused, v.Reason)
	case manualStopFilledFull:
		return o.proveFill(v).held("", "")
	case manualStopFilledPartial:
		return o.proveFill(v).held(stopHoldUnresolved, v.Reason)
	}
	return o.held(stopHoldUnresolved, v.Reason).with(func(next *manualStopOverride) {
		if v.OrderID > 0 {
			next.StopOrderID = v.OrderID
		}
	})
}

func manualStopBookFields(o *manualStopOverride, v manualStopVerdict) (oid int64, triggerPx float64) {
	switch v.Outcome {
	case manualStopResting:
		return v.OrderID, v.TriggerPx
	case manualStopUnresolved:
		return v.OrderID, o.RequestedTriggerPx
	case manualStopFilledPartial:
		return 0, o.RequestedTriggerPx
	}
	return 0, 0
}

func stopOverrideHold(pos *Position) string {
	if pos == nil || pos.StopOverride == nil {
		return ""
	}
	return pos.StopOverride.Hold
}

func (o *manualStopOverride) statusText() string {
	if o == nil {
		return ""
	}
	switch o.Hold {
	case stopHoldRefused:
		return "NO STOP (percent stop refused)"
	case stopHoldUnresolved:
		return "percent stop NOT CONFIRMED"
	case stopHoldOperatorCancelled:
		return "NO STOP (removed by the operator)"
	}
	return ""
}

func (o manualStopOverride) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Pct        float64 `json:"pct"`
		Hold       string  `json:"hold,omitempty"`
		HoldReason string  `json:"hold_reason,omitempty"`
		Status     string  `json:"status,omitempty"`
	}{o.Pct, o.Hold, stopDetailText(o.HoldReason), o.statusText()})
}

type storedManualStopOverride manualStopOverride

func stopOverrideOrderID(pos *Position) int64 {
	if stopOverrideHold(pos) != stopHoldUnresolved {
		return 0
	}
	return pos.StopOverride.StopOrderID
}

func marshalManualStopOverride(o *manualStopOverride) string {
	if o == nil {
		return ""
	}
	if o.raw != "" {
		return o.raw
	}
	blob, err := json.Marshal((*storedManualStopOverride)(o))
	if err != nil {
		return fmt.Sprintf(`{"version":0,"hold":%q}`, stopHoldUnresolved)
	}
	return string(blob)
}

func parseManualStopOverride(raw string) *manualStopOverride {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var o manualStopOverride
	err := json.Unmarshal([]byte(raw), &o)
	known := o.Hold == "" || o.Hold == stopHoldRefused || o.Hold == stopHoldUnresolved || o.Hold == stopHoldOperatorCancelled
	if err != nil || o.Version != manualStopOverrideVersion || !known || (o.Side != "long" && o.Side != "short") {
		return &manualStopOverride{Hold: stopHoldUnresolved, HoldReason: "the saved percent stop record is unreadable", raw: raw}
	}
	return &o
}

func stopFillOrderID(o *manualStopOverride) string {
	if o == nil || o.StopOrderID <= 0 {
		return ""
	}
	return strconv.FormatInt(o.StopOrderID, 10)
}
