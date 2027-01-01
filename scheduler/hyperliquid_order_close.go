package main

import (
	"errors"
	"fmt"
	"strconv"
	"time"

	"trading-scheduler/internal/hlsign"
	"trading-scheduler/internal/ordersafety"
)

func hlCloseFailure(symbol, outcome string, err error) *HyperliquidCloseResult {
	return &HyperliquidCloseResult{Close: &HyperliquidClose{Symbol: symbol, Fill: &HyperliquidCloseFill{}}, Platform: "hyperliquid", Timestamp: hlOrderTimestamp(),
		Error: redactHLKeyLike(err.Error()), OrderOutcome: outcome}
}

func (r *HyperliquidCloseResult) setCancels(c hlCancelResults) {
	r.CancelStopLossError, r.CancelStopLossSucceeded = c.text(), c.AnySucceeded
	r.CancelStopLossSucceededOIDs, r.CancelStopLossFailedOIDs = c.Succeeded, c.Failed
	r.CancelStopLossUnacknowledgedOIDs = c.Unacknowledged
}

func hlCloseReply(res *HyperliquidCloseResult, op *hlOrderOp) (*HyperliquidCloseResult, string, error) {
	if res.Error != "" {
		return res, op.stderr(), fmt.Errorf("close failed: %s", res.Error)
	}
	return res, op.stderr(), nil
}

func hlFillCovers(total, threshold float64) bool {
	return finitePositive(total) && finitePositive(threshold) && total >= threshold-1e-9
}

func goHLSizedClose(req hlSizedCloseRequest) (*HyperliquidCloseResult, string, error) {
	notSent := func(op *hlOrderOp, err error) (*HyperliquidCloseResult, string, error) {
		return hlCloseReply(hlCloseFailure(req.Symbol, "not_sent",
			fmt.Errorf("sized close %s preflight failed (%w); no order sent and no protection cancelled", req.Symbol, err)), op)
	}
	op, err := beginHLOrderOp(req.Auth, req.Symbol, feedRestHLSignedClose, scriptTimeout)
	if err != nil {
		return notSent(nil, err)
	}
	defer op.end()
	defer func() {
		if op.moved {
			hlNoteCoinSubmission(req.Symbol)
		}
	}()
	asset, lot, err := op.assetAndLot()
	if err != nil {
		return notSent(op, err)
	}
	size := hlFloorLotSize(req.Size, lot)
	if !finitePositive(size) {
		return hlCloseReply(hlCloseFailure(req.Symbol, "not_sent",
			fmt.Errorf("sized close %v for %s floors to zero lots; no order sent and no protection cancelled", req.Size, req.Symbol)), op)
	}
	mid, err := op.midPrice()
	if err != nil {
		return notSent(op, err)
	}
	isBuy := req.Side == "buy"
	px, err := hlSizedClosePrice(mid, isBuy, lot)
	if err != nil {
		return notSent(op, err)
	}
	cloid := req.ClientOrderID
	if cloid == "" {
		if cloid, err = newHyperliquidCloid(); err != nil {
			return notSent(op, err)
		}
	}
	cancelOIDs := positiveInt64s(req.CancelOIDs)
	if err := op.reserve(append(repeatHLReason(feedRestHLSignedCancel, len(cancelOIDs)), feedRestHLSignedClose)...); err != nil {
		return notSent(op, err)
	}
	send, err := op.openSend(req.Side, cloid, "", 0, size, req.Mode.operation())
	if err != nil {
		return notSent(op, err)
	}
	fillsSince := time.Now().Add(-hlFeeLookupLead).UnixMilli()
	placed := op.place(hlsign.Order{Asset: asset, IsBuy: isBuy, Px: px, Size: size, ReduceOnly: req.Mode == hlCloseModeReduceOnly, Tif: hlsign.TifIoc, Cloid: cloid},
		hlSendOptions{Reason: feedRestHLSignedClose, ExpiresAfterMs: send.expiresAfterMs()})
	send.finish(placed.outcome(), placed.Detail, placed.evidence())
	if !placed.Filled {
		res := hlCloseFailure(req.Symbol, placed.outcome(), errors.New(hlOrderFailureText(placed)))
		res.Close.SubmittedSz = size
		return hlCloseReply(res, op)
	}
	res := &HyperliquidCloseResult{Platform: "hyperliquid", Timestamp: hlOrderTimestamp(), OrderOutcome: "filled",
		Close: &HyperliquidClose{Symbol: req.Symbol, SubmittedSz: size, Fill: placed.closeFill()}}
	threshold := size
	if len(cancelOIDs) > 0 {
		threshold = req.CancelMinFill
	}
	if len(cancelOIDs) > 0 && hlFillCovers(placed.TotalSz, threshold) {
		res.setCancels(op.cancelEach(cancelOIDs, 0))
	}
	if fee, ok := op.lookupFee(placed.OID, fillsSince); ok {
		res.Close.Fill.Fee = fee
	}
	return hlCloseReply(res, op)
}

func (p hlPlacement) evidence() entryIntentEvidence {
	ev := entryIntentEvidence{FilledQty: p.TotalSz, AvgPx: p.AvgPx, Fee: p.Fee}
	if p.OID > 0 {
		ev.VenueOrderID = strconv.FormatInt(p.OID, 10)
	}
	return ev
}

func (p hlPlacement) closeFill() *HyperliquidCloseFill {
	return &HyperliquidCloseFill{AvgPx: p.AvgPx, TotalSz: p.TotalSz, OID: p.OID, Fee: p.Fee}
}

func goHLClose(auth hlWriteAuth, symbol string, partialSz *float64, cancelStopLossOIDs []int64, cancelAfterFill bool) (*HyperliquidCloseResult, string, error) {
	notSent := func(op *hlOrderOp, err error) (*HyperliquidCloseResult, string, error) {
		return hlCloseReply(hlCloseFailure(symbol, "not_sent", fmt.Errorf("the close of %s was not sent: %w; no protection was cancelled", symbol, err)), op)
	}
	partial := 0.0
	if partialSz != nil {
		if partial = *partialSz; !finitePositive(partial) {
			return notSent(nil, fmt.Errorf("the close size %v is not a positive finite quantity", partial))
		}
	}
	op, err := beginHLOrderOp(auth, symbol, feedRestHLSignedClose, scriptTimeout)
	if err != nil {
		return notSent(nil, err)
	}
	defer op.end()
	defer func() {
		if op.moved {
			hlNoteCoinSubmission(symbol)
		}
	}()
	plan, err := op.prepareWholeClose()
	if err != nil {
		return notSent(op, err)
	}
	planned, err := plan.order(partial, "")
	if err != nil {
		return notSent(op, err)
	}
	cloid, err := newHyperliquidCloid()
	if err != nil {
		return notSent(op, err)
	}
	cancelOIDs := positiveInt64s(cancelStopLossOIDs)
	if err := op.reserve(append(repeatHLReason(feedRestHLSignedCancel, len(cancelOIDs)), feedRestHLSignedClose)...); err != nil {
		return notSent(op, err)
	}
	var send *hlOpenSend
	if partialSz != nil {
		side := "sell"
		if planned.IsBuy {
			side = "buy"
		}
		if send, err = op.openSend(side, cloid, "", 0, planned.Size, ordersafety.ReduceClose); err != nil {
			return notSent(op, err)
		}
	}
	var cancels hlCancelResults
	if !cancelAfterFill {
		cancels = op.cancelEach(cancelOIDs, hlReadRequestTimeout)
	}
	fillsSince := time.Now().Add(-hlFeeLookupLead).UnixMilli()
	placed := op.sendWholeClose(plan, partial, cloid)
	send.finish(placed.outcome(), placed.Detail, placed.evidence())
	if !placed.Filled {
		res := hlCloseFailure(symbol, placed.outcome(), errors.New(hlOrderFailureText(placed)))
		res.setCancels(cancels)
		return hlCloseReply(res, op)
	}
	if cancelAfterFill && (partialSz == nil || hlFillCovers(placed.TotalSz, partial)) {
		cancels = op.cancelEach(cancelOIDs, 0)
	}
	res := &HyperliquidCloseResult{Platform: "hyperliquid", Timestamp: hlOrderTimestamp(), OrderOutcome: "filled",
		Close: &HyperliquidClose{Symbol: symbol, Fill: placed.closeFill()}}
	res.setCancels(cancels)
	if fee, ok := op.lookupFee(placed.OID, fillsSince); ok {
		res.Close.Fill.Fee = fee
	}
	return hlCloseReply(res, op)
}
