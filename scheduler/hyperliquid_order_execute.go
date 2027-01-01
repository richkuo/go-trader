package main

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"trading-scheduler/internal/hlsign"
)

func hlOrderTimestamp() string {
	return time.Now().UTC().Format(time.RFC3339Nano)
}

func (op *hlOrderOp) leverageMatches(marginMode string, leverage int, snapshot hlExecuteSnapshot) bool {
	if snapshot.AccountLeverage > 0 && (snapshot.AccountMarginMode == "isolated" || snapshot.AccountMarginMode == "cross") {
		return snapshot.AccountMarginMode == marginMode && snapshot.AccountLeverage == leverage
	}
	pos, found, err := op.position()
	if err != nil {
		op.warnf("the position leverage of %s is unreadable: %v; the leverage is set", op.coin, err)
		return false
	}
	return found && pos.MarginMode == marginMode && pos.Leverage == float64(leverage)
}

func hlMarginModeError(marginMode string, leverage float64) string {
	switch {
	case marginMode == "":
		return ""
	case marginMode != "isolated" && marginMode != "cross":
		return fmt.Sprintf("invalid margin_mode %q, expected isolated or cross", marginMode)
	case !(leverage >= 1):
		return fmt.Sprintf("margin mode %s requires leverage >= 1, got %v", marginMode, leverage)
	}
	return ""
}

type hlCancelResults struct {
	Succeeded      []int64
	Failed         []int64
	Unacknowledged []int64
	Errors         []string
	AnySucceeded   bool
}

func (c hlCancelResults) text() string { return strings.Join(c.Errors, "; ") }

func (op *hlOrderOp) cancelEach(oids []int64, keepTime time.Duration) hlCancelResults {
	var out hlCancelResults
	for _, oid := range oids {
		class, detail := op.cancelOrder(oid, keepTime)
		if class == hlSendAcked {
			out.Succeeded = append(out.Succeeded, oid)
			out.AnySucceeded = true
			continue
		}
		out.Failed = append(out.Failed, oid)
		out.Errors = append(out.Errors, fmt.Sprintf("%d: %s", oid, detail))
		op.warnf("the cancel of order %d on %s was not acknowledged: %s", oid, op.coin, detail)
	}
	return out
}

func uniquePositiveOIDs(oids ...int64) []int64 {
	seen := map[int64]bool{}
	var out []int64
	for _, oid := range oids {
		if oid > 0 && !seen[oid] {
			seen[oid] = true
			out = append(out, oid)
		}
	}
	return out
}

type hlWholeClose struct {
	position HLPosition
	mid      float64
	asset    int
	lot      int
}

func (op *hlOrderOp) prepareWholeClose() (hlWholeClose, error) {
	var out hlWholeClose
	var err error
	if out.asset, out.lot, err = op.assetAndLot(); err != nil {
		return out, err
	}
	pos, found, err := op.position()
	if err != nil {
		return out, fmt.Errorf("the %s position is unreadable: %w", op.coin, err)
	}
	if !found {
		return out, fmt.Errorf("the account shows no open %s position to close", op.coin)
	}
	out.position = pos
	if out.mid, err = op.midPrice(); err != nil {
		return out, err
	}
	_, err = out.order(0, "")
	return out, err
}

const hlWholeCloseSlippage = 0.05

func (w hlWholeClose) order(partial float64, cloid string) (hlsign.Order, error) {
	isBuy := w.position.Size < 0
	px, err := hlMarketPrice(w.mid, isBuy, hlWholeCloseSlippage, w.lot)
	if err != nil {
		return hlsign.Order{}, err
	}
	size := math.Abs(w.position.Size)
	if partial != 0 {
		if size = hlRoundDecimals(partial, w.lot); !(size > 0) {
			return hlsign.Order{}, fmt.Errorf("the close size %v rounds to zero (sz_decimals=%d)", partial, w.lot)
		}
	}
	return hlsign.Order{Asset: w.asset, IsBuy: isBuy, Px: px, Size: size, ReduceOnly: true, Tif: hlsign.TifIoc, Cloid: cloid}, nil
}

func (op *hlOrderOp) sendWholeClose(plan hlWholeClose, partial float64, cloid string) hlPlacement {
	pos, found, err := op.position()
	switch {
	case err != nil:
		op.warnf("the second %s position read failed: %v; the close uses the first read and stays reduce-only", op.coin, err)
	case !found:
		return hlPlacement{Class: hlSendNotSent, Detail: fmt.Sprintf("the account shows no open %s position after the cancels", op.coin)}
	default:
		plan.position = pos
	}
	order, err := plan.order(partial, cloid)
	if err != nil {
		return hlPlacement{Class: hlSendNotSent, Detail: err.Error()}
	}
	return op.place(order, hlSendOptions{Reason: feedRestHLSignedClose})
}

type hlExecuteCall struct {
	Symbol      string
	Side        string
	Size        float64
	StopLossPct float64
	CancelOIDs  []int64
	PrevPosQty  float64
	MarginMode  string
	Leverage    float64
	CloseMode   hlCloseMode
	Snapshot    hlExecuteSnapshot
	Guarded     bool
}

func (c hlExecuteCall) problem() string {
	closing := c.CloseMode != hlCloseModeNone
	tags := c.Snapshot.Entry
	switch {
	case c.Side != "buy" && c.Side != "sell":
		return fmt.Sprintf("invalid side %q, expected buy or sell", c.Side)
	case c.CloseMode != hlCloseModeWhole && !finitePositive(c.Size):
		return fmt.Sprintf("the order size %v is not a positive finite quantity", c.Size)
	case closing && c.StopLossPct > 0:
		return "a close cannot place a stop-loss"
	case closing && c.PrevPosQty > 0:
		return "a close cannot carry a previous position size"
	case closing && c.MarginMode != "" && c.CloseMode != hlCloseModeWhole:
		return "a sized close cannot set the margin mode"
	case tags.Cloid == "" && (tags.StopCloid != "" || tags.ExpiresAfterMs != 0):
		return "a stop client id and an expiry need an entry client id"
	case tags.Cloid != "" && !hlCloidPattern.MatchString(tags.Cloid), tags.StopCloid != "" && !hlCloidPattern.MatchString(tags.StopCloid):
		return "a client order id is not a 16-byte hex value"
	case tags.Cloid != "" && closing && tags.ExpiresAfterMs != 0:
		return "a close carries no expiry"
	case tags.Cloid != "" && !closing && tags.ExpiresAfterMs <= 0:
		return "a tagged entry needs an expiry, so an unreachable order can be proven never accepted"
	}
	return hlMarginModeError(c.MarginMode, c.Leverage)
}

type hlExecutePlan struct {
	order hlsign.Order
	whole hlWholeClose
	asset int
	lot   int
}

func (op *hlOrderOp) prepareExecute(c hlExecuteCall) (hlExecutePlan, error) {
	var plan hlExecutePlan
	var err error
	if c.CloseMode == hlCloseModeWhole {
		if plan.whole, err = op.prepareWholeClose(); err != nil {
			return plan, err
		}
		plan.asset, plan.lot = plan.whole.asset, plan.whole.lot
		plan.order.Cloid, err = newHyperliquidCloid()
		return plan, err
	}
	if plan.asset, plan.lot, err = op.assetAndLot(); err != nil {
		return plan, err
	}
	isBuy := c.Side == "buy"
	size, reduceOnly := hlRoundDecimals(c.Size, plan.lot), false
	if c.CloseMode != hlCloseModeNone {
		size, reduceOnly = hlFloorLotSize(c.Size, plan.lot), c.CloseMode == hlCloseModeReduceOnly
		if !(size > 0) {
			return plan, fmt.Errorf("sized close %v for %s floors to zero lots; no order sent and no protection cancelled", c.Size, c.Symbol)
		}
	}
	if !(size > 0) {
		return plan, fmt.Errorf("the order size %v rounds to zero for %s (sz_decimals=%d)", c.Size, c.Symbol, plan.lot)
	}
	mid, err := op.midPrice()
	if err != nil {
		return plan, err
	}
	var px float64
	if c.CloseMode == hlCloseModeNone {
		px, err = hlMarketPrice(mid, isBuy, 0.01, plan.lot)
	} else {
		px, err = hlSizedClosePrice(mid, isBuy, plan.lot)
	}
	if err != nil {
		return plan, err
	}
	cloid := c.Snapshot.Entry.Cloid
	if cloid == "" {
		if cloid, err = newHyperliquidCloid(); err != nil {
			return plan, err
		}
	}
	plan.order = hlsign.Order{Asset: plan.asset, IsBuy: isBuy, Px: px, Size: size, ReduceOnly: reduceOnly, Tif: hlsign.TifIoc, Cloid: cloid}
	return plan, nil
}

func (c hlExecuteCall) reason() feedRestReason {
	if c.CloseMode != hlCloseModeNone || c.PrevPosQty > 0 {
		return feedRestHLSignedClose
	}
	return feedRestHLSignedEntry
}

func goHLExecute(auth hlWriteAuth, c hlExecuteCall) (*HyperliquidExecuteResult, string) {
	res := &HyperliquidExecuteResult{Platform: "hyperliquid", Timestamp: hlOrderTimestamp(), ClientOrderID: c.Snapshot.Entry.Cloid}
	refuse := func(op *hlOrderOp, err error) (*HyperliquidExecuteResult, string) {
		res.Error, res.OrderOutcome = redactHLKeyLike(err.Error()), "not_sent"
		return res, op.stderr()
	}
	c.Side, c.Guarded = strings.ToLower(c.Side), c.Snapshot.Entry.Cloid != ""
	if msg := c.problem(); msg != "" {
		return refuse(nil, errors.New(msg))
	}
	if c.CloseMode == hlCloseModeWhole {
		c.Size = 0
	}
	op, err := beginHLOrderOp(auth, c.Symbol, c.reason(), scriptTimeout)
	if err != nil {
		return refuse(nil, err)
	}
	defer op.end()
	defer func() {
		if op.moved {
			hlNoteCoinSubmission(c.Symbol)
		}
	}()
	plan, err := op.prepareExecute(c)
	if err != nil {
		return refuse(op, err)
	}
	setLeverage := c.MarginMode != "" && !op.leverageMatches(c.MarginMode, int(c.Leverage), c.Snapshot)
	planned := append(repeatHLReason(op.cancelReason(), len(c.CancelOIDs)), c.reason())
	if setLeverage {
		planned = append(planned, c.reason())
	}
	if c.StopLossPct > 0 {
		planned = append(planned, feedRestHLSignedStop)
	}
	if err := op.reserve(planned...); err != nil {
		return refuse(op, err)
	}
	if !c.Guarded && c.CloseMode != hlCloseModeWhole {
		stopCloid := ""
		if c.StopLossPct > 0 {
			if stopCloid, err = newHyperliquidCloid(); err != nil {
				return refuse(op, err)
			}
		}
		send, err := op.openSend(c.Side, plan.order.Cloid, stopCloid, c.StopLossPct, plan.order.Size, c.CloseMode != hlCloseModeReduceOnly)
		if err != nil {
			return refuse(op, err)
		}
		if send != nil {
			res.Recorded, res.ClientOrderID, res.SubmittedAtMs, res.StopExpiresAfterMs = true, send.intent.Cloid, send.intent.CreatedAtMs, send.intent.StopExpiresAfterMs
			c.Snapshot.Entry = hlEntryOrderTags{Cloid: send.intent.Cloid, StopCloid: stopCloid, ExpiresAfterMs: send.intent.ExpiresAfterMs, StopExpiresAfterMs: send.intent.StopExpiresAfterMs}
			defer func() { send.finish(res.OrderOutcome, res.Error, hyperliquidEntryEvidence(res)) }()
		}
	}
	if setLeverage {
		if class, detail := op.updateLeverage(int(c.Leverage), c.MarginMode == "cross"); class != hlSendAcked {
			return refuse(op, fmt.Errorf("update_leverage failed (margin_mode=%s, leverage=%v): %s", c.MarginMode, c.Leverage, detail))
		}
	}
	cancels := op.cancelEach(c.CancelOIDs, hlReadRequestTimeout)
	res.CancelStopLossError, res.CancelStopLossSucceeded = cancels.text(), cancels.AnySucceeded
	res.CancelStopLossSucceededOIDs, res.CancelStopLossFailedOIDs = cancels.Succeeded, cancels.Failed

	fillsSince := time.Now().Add(-hlFeeLookupLead).UnixMilli()
	var placed hlPlacement
	if c.CloseMode == hlCloseModeWhole {
		placed = op.sendWholeClose(plan.whole, 0, plan.order.Cloid)
	} else {
		placed = op.place(plan.order, hlSendOptions{Reason: c.reason(), ExpiresAfterMs: c.Snapshot.Entry.ExpiresAfterMs})
	}
	res.OrderOutcome = placed.outcome()
	if !placed.Filled {
		res.Error = hlOrderFailureText(placed)
		return res, op.stderr()
	}
	fill := &HyperliquidFill{AvgPx: placed.AvgPx, TotalSz: placed.TotalSz, OID: placed.OID, Fee: placed.Fee}
	res.Execution = &HyperliquidExecution{Action: c.Side, Symbol: c.Symbol, Size: c.Size, Fill: fill}
	if c.StopLossPct > 0 {
		op.initialStop(c, plan, res, fillsSince)
	}
	if fee, ok := op.lookupFee(placed.OID, fillsSince); ok {
		fill.Fee = fee
	}
	return res, op.stderr()
}

func hlOrderFailureText(p hlPlacement) string {
	switch {
	case p.Class == hlSendRejected && !p.Zero:
		return "exchange rejected order: " + p.Detail
	case p.Class == hlSendNotSent:
		return "the order was not sent: " + p.Detail
	case p.Class == hlSendAcked:
		return "exchange returned no filled status"
	}
	return p.Detail
}

func (op *hlOrderOp) initialStop(c hlExecuteCall, plan hlExecutePlan, res *HyperliquidExecuteResult, fillsSince int64) {
	fill := res.Execution.Fill
	size := max(fill.TotalSz-max(c.PrevPosQty, 0), 0)
	if !(size > 0) {
		return
	}
	isLong := c.Side == "buy"
	factor := 1 + c.StopLossPct/100
	if isLong {
		factor = 1 - c.StopLossPct/100
	}
	trigger := hlRoundPerpsPrice(fill.AvgPx*factor, plan.lot)
	tags := c.Snapshot.Entry
	cloid, expiry := tags.StopCloid, int64(0)
	if cloid != "" {
		expiry, res.StopClientOrderID = tags.StopExpiresAfterMs, cloid
	}
	evidence := &hlStopEvidence{Outcome: hlStopNotSent, RequestedSize: size, RequestedTriggerPx: trigger}
	res.StopLoss = evidence
	if cloid == "" {
		var err error
		if cloid, err = newHyperliquidCloid(); err != nil {
			res.StopLossError, evidence.Detail = err.Error(), err.Error()
			return
		}
	}
	evidence.ClientOrderID = cloid
	order, err := hlStopOrder(plan.asset, plan.lot, size, trigger, !isLong, cloid)
	if err != nil {
		res.StopLossError, evidence.Detail = err.Error(), err.Error()
		op.warnf("the initial stop of %s was not sent: %v", c.Symbol, err)
		return
	}
	evidence.RequestedSize = order.Size
	stop := op.placeResolved(order, hlSendOptions{Reason: feedRestHLSignedStop, ExpiresAfterMs: expiry})
	evidence.OrderID, evidence.Status = stop.OID, stop.Status
	switch {
	case stop.Resting:
		evidence.Outcome = hlStopResting
		fill.StopLossOID, fill.StopLossTriggerPx = stop.OID, trigger
	case stop.Filled:
		evidence.Outcome = hlStopFilled
		want := order.Size
		if stop.TotalSz > 0 {
			want = min(want, stop.TotalSz)
		}
		if proven, ok := op.lookupOrderFills(stop.OID, fillsSince, want); ok {
			evidence.FillQty, evidence.FillAvgPx, evidence.FillFee, evidence.FillProven = proven.Qty, proven.avgPx(), proven.Fee, true
		}
		res.StopLossFilledImmediately, fill.StopLossTriggerPx = true, trigger
		op.warnf("the stop-loss filled at submit (the price is already through %v)", trigger)
	default:
		res.StopLossError = "place_stop_loss: " + stop.Detail
		switch {
		case stop.Class == hlSendUnknown || stop.Zero:
			evidence.Outcome = hlStopUnknown
			if !stop.Zero {
				res.StopLossError = "place_stop_loss outcome unknown: " + stop.Detail
			}
		case stop.Class == hlSendRejected:
			evidence.Outcome = hlStopRejected
		}
		evidence.Detail = stop.Detail
		op.warnf("%s", res.StopLossError)
	}
}
