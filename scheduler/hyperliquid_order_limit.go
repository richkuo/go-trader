package main

import (
	"errors"
	"fmt"
	"strings"

	"trading-scheduler/internal/hlsign"
	"trading-scheduler/internal/ordersafety"
)

const (
	hlOrderOutcomeNotSent  = "not_sent"
	hlOrderOutcomeRejected = "rejected"
	hlOrderOutcomeUnknown  = "unknown"
)

func goHLLimitOpen(auth hlWriteAuth, symbol, side string, size, limitPx float64, tif, marginMode string, leverage float64, snapshot hlExecuteSnapshot) (*HyperliquidLimitOpenResult, string) {
	res := &HyperliquidLimitOpenResult{Platform: "hyperliquid", Timestamp: hlOrderTimestamp()}
	refuse := func(op *hlOrderOp, err error) (*HyperliquidLimitOpenResult, string) {
		res.Status, res.OrderOutcome, res.Error = "error", hlOrderOutcomeNotSent, redactHLKeyLike(err.Error())
		return res, op.stderr()
	}
	side = strings.ToLower(side)
	if tif == "" {
		tif = hlsign.TifAlo
	}
	switch {
	case side != "buy" && side != "sell":
		return refuse(nil, fmt.Errorf("invalid side %q, expected buy or sell", side))
	case !finitePositive(size) || !finitePositive(limitPx):
		return refuse(nil, fmt.Errorf("the limit order size %v or price %v is not a positive finite number", size, limitPx))
	}
	if msg := hlMarginModeError(marginMode, leverage); msg != "" {
		return refuse(nil, errors.New(msg))
	}
	op, err := beginHLOrderOp(auth, symbol, feedRestHLSignedEntry, scriptTimeout)
	if err != nil {
		return refuse(nil, err)
	}
	defer op.end()
	defer func() {
		if op.moved {
			hlNoteCoinSubmission(symbol)
		}
	}()
	asset, lot, err := op.assetAndLot()
	if err != nil {
		return refuse(op, err)
	}
	cloid := snapshot.Entry.Cloid
	if cloid == "" {
		if cloid, err = newHyperliquidCloid(); err != nil {
			return refuse(op, err)
		}
	}
	order := hlsign.Order{Asset: asset, IsBuy: side == "buy", Px: hlRoundPerpsPrice(limitPx, lot), Size: hlRoundDecimals(size, lot), Tif: tif, Cloid: cloid}
	if _, err := hlsign.ActionHash(hlsign.Request{Action: order, Nonce: 1, Mainnet: op.mainnet}); err != nil {
		return refuse(op, err)
	}
	setLeverage := marginMode != "" && !op.leverageMatches(marginMode, int(leverage), snapshot)
	planned := []feedRestReason{feedRestHLSignedEntry}
	if setLeverage {
		planned = append(planned, feedRestHLSignedEntry)
	}
	if err := op.reserve(planned...); err != nil {
		return refuse(op, err)
	}
	send, err := op.openSend(side, cloid, "", 0, order.Size, ordersafety.Entry)
	if err != nil {
		return refuse(op, err)
	}
	expires := snapshot.Entry.ExpiresAfterMs
	if send != nil {
		expires = send.intent.ExpiresAfterMs
	}
	var placed hlPlacement
	defer func() { send.finish(res.OrderOutcome, res.Error, placed.evidence()) }()
	if setLeverage {
		if class, detail := op.updateLeverage(int(leverage), marginMode == "cross"); class != hlSendAcked {
			return refuse(op, fmt.Errorf("update_leverage failed (margin_mode=%s, leverage=%v): %s", marginMode, leverage, detail))
		}
	}
	placed = op.placeResolved(order, hlSendOptions{Reason: feedRestHLSignedEntry, ExpiresAfterMs: expires})
	res.LimitPrice, res.TIF, res.OrderOID = limitPx, tif, placed.OID
	switch {
	case placed.Resting:
		res.Status, res.OrderOutcome = "resting", "resting"
	case placed.Filled:
		res.Status, res.OrderOutcome = "filled", "filled"
		op.warnf("the limit order filled at submit (the price is already marketable)")
	default:
		res.Status, res.OrderOutcome = "error", placed.outcome()
		res.Error = "limit order rejected: " + placed.Detail
		switch placed.Class {
		case hlSendUnknown:
			res.Error = "limit order outcome unknown: " + placed.Detail
		case hlSendNotSent:
			res.Error = "limit order was not sent: " + placed.Detail
		}
	}
	return res, op.stderr()
}

func goHLCancelOrder(auth hlWriteAuth, symbol string, oid int64) (*HyperliquidCancelOrderResult, string) {
	res := &HyperliquidCancelOrderResult{Platform: "hyperliquid", Timestamp: hlOrderTimestamp(), OID: oid}
	op, err := beginHLOrderOp(auth, symbol, feedRestHLSignedCancel, scriptTimeout)
	if err != nil {
		res.Error = redactHLKeyLike(err.Error())
		res.CancelError = res.Error
		return res, ""
	}
	defer op.end()
	class, detail := op.cancelOrder(oid, 0)
	if class == hlSendAcked {
		res.Cancelled = true
		return res, op.stderr()
	}
	res.CancelError = detail
	res.Error = "the venue did not acknowledge the cancel: " + detail
	op.warnf("the cancel of order %d on %s was not acknowledged: %s", oid, symbol, detail)
	return res, op.stderr()
}
