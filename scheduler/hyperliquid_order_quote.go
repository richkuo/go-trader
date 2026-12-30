package main

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"trading-scheduler/internal/hlsign"
)

func quoteOrderTimeout(ctx context.Context) time.Duration {
	timeout := quoteVenueScriptTimeout
	if ctx != nil {
		if deadline, ok := ctx.Deadline(); ok {
			timeout = max(min(timeout, time.Until(deadline)), 0)
		}
	}
	return timeout
}

func quoteOrderReason(role string) (feedRestReason, error) {
	switch role {
	case quoteRoleStop:
		return feedRestHLSignedStop, nil
	case quoteRoleClose:
		return feedRestHLSignedClose, nil
	case quoteRoleBid, quoteRoleAsk:
		return feedRestHLSignedEntry, nil
	}
	return "", fmt.Errorf("unknown quote role %q", role)
}

func (v *quoteLiveVenue) beginQuoteOrder(ctx context.Context, req quoteOrderRequest, reason feedRestReason) (*hlOrderOp, error) {
	op, err := beginHLOrderOp(req.auth, req.Coin, reason, quoteOrderTimeout(ctx))
	if err != nil {
		return nil, err
	}
	if op.Key != v.account {
		op.end()
		return nil, fmt.Errorf("the configured account is %q, not %q", op.Key, v.account)
	}
	return op, nil
}

func (v *quoteLiveVenue) goPlace(ctx context.Context, req quoteOrderRequest) quoteOrderOutcome {
	refuse := func(detail string) quoteOrderOutcome {
		return quoteOrderOutcome{Status: quoteOutcomeRejected, VenueTimeMs: hlReadNow().UnixMilli(), Detail: redactHLKeyLike(detail)}
	}
	if hlReadNow().UnixMilli() >= req.ExpiryMs {
		return refuse("the request expired before submission; nothing was sent")
	}
	reason, err := quoteOrderReason(req.Role)
	if err != nil {
		return refuse("refused before submission: " + err.Error())
	}
	op, err := v.beginQuoteOrder(ctx, req, reason)
	if err != nil {
		return refuse("refused before submission: " + err.Error())
	}
	defer op.end()
	order, err := op.quoteOrder(req)
	if err != nil {
		return refuse("refused before submission: " + err.Error())
	}
	placed := op.place(order, hlSendOptions{Reason: reason, ExpiresAfterMs: req.ExpiryMs})
	out := quoteOrderOutcome{VenueTimeMs: hlReadNow().UnixMilli(), Detail: placed.Detail}
	switch {
	case placed.Resting:
		out.Status, out.VenueOrderID, out.AcceptedAtMs, out.Detail = quoteOutcomeResting, strconv.FormatInt(placed.OID, 10), out.VenueTimeMs, ""
	case placed.Filled:
		out.Status, out.VenueOrderID, out.Detail = quoteOutcomeFilled, strconv.FormatInt(placed.OID, 10), ""
		out.FilledQty = strconv.FormatFloat(placed.TotalSz, 'f', -1, 64)
	case placed.Class == hlSendUnknown:
		out.Status, out.Detail = quoteOutcomeUnknown, "quote placement outcome is unknown: "+placed.Detail
	default:
		out.Status = quoteOutcomeRejected
	}
	return out
}

func (op *hlOrderOp) quoteOrder(req quoteOrderRequest) (hlsign.Order, error) {
	asset, lot, err := op.assetAndLot()
	if err != nil {
		return hlsign.Order{}, err
	}
	if req.Side != "buy" && req.Side != "sell" {
		return hlsign.Order{}, fmt.Errorf("quote side %q is neither buy nor sell", req.Side)
	}
	if err := newQuotePriceRule(hlLotLookup{Known: true, SzDecimals: lot, Coin: req.Coin}).check(req); err != nil {
		return hlsign.Order{}, err
	}
	size, err := strconv.ParseFloat(req.Size, 64)
	if err != nil {
		return hlsign.Order{}, fmt.Errorf("quote size %q is not a number", req.Size)
	}
	isBuy := req.Side == "buy"
	if req.Role == quoteRoleStop {
		trigger, err := strconv.ParseFloat(req.TriggerPx, 64)
		if err != nil {
			return hlsign.Order{}, fmt.Errorf("quote trigger %q is not a number", req.TriggerPx)
		}
		return hlStopOrder(asset, lot, size, trigger, isBuy, req.ClientOrderID)
	}
	px, err := strconv.ParseFloat(req.Px, 64)
	if err != nil {
		return hlsign.Order{}, fmt.Errorf("quote price %q is not a number", req.Px)
	}
	tif := req.TIF
	if tif == "" {
		tif = hlsign.TifAlo
	}
	return hlsign.Order{Asset: asset, IsBuy: isBuy, Px: px, Size: size, ReduceOnly: req.ReduceOnly, Tif: tif, Cloid: req.ClientOrderID}, nil
}

func (v *quoteLiveVenue) goCancel(ctx context.Context, req quoteOrderRequest) quoteOrderOutcome {
	unknown := func(detail string) quoteOrderOutcome {
		return quoteOrderOutcome{Status: quoteOutcomeUnknown, VenueTimeMs: hlReadNow().UnixMilli(), Detail: redactHLKeyLike(detail)}
	}
	op, err := v.beginQuoteOrder(ctx, req, feedRestHLSignedCancel)
	if err != nil {
		return unknown("the cancel was not sent: " + err.Error())
	}
	defer op.end()
	detail := "success"
	if asset, err := op.asset(); err != nil {
		detail = "not sent: " + redactHLKeyLike(err.Error())
	} else if class, why := op.cancelReply(op.send(hlsign.CancelByCloid{Asset: asset, Cloid: req.ClientOrderID}, hlSendOptions{Reason: feedRestHLSignedCancel})); class != hlSendAcked {
		detail = why
	}
	reply, err := op.orderStatus(req.ClientOrderID)
	switch {
	case err != nil:
		return unknown(fmt.Sprintf("the post-cancel status read failed: %v | cancel: %s", err, detail))
	case reply.Known && reply.Coin != req.Coin:
		return unknown(fmt.Sprintf("orderStatus names coin %q, not the requested %q | cancel: %s", reply.Coin, req.Coin, detail))
	}
	out := hlQuoteOutcome(reply, hlReadNow().UnixMilli())
	if out.Detail != "" {
		out.Detail += " | "
	}
	out.Detail += "cancel: " + detail
	return out
}
