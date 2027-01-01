package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptrace"
	"regexp"
	"sync"
	"sync/atomic"
	"time"

	"trading-scheduler/internal/hlsign"
	"trading-scheduler/internal/ordersafety"
)

const (
	hlExchangeMaxBytes       = 1 << 20
	hlExchangeResolveReserve = 3 * time.Second
	hlExchangeMinTimeout     = time.Second
)

type hlNonceKey struct {
	Mainnet bool
	Signer  string
}

var (
	hlNonceCounters sync.Map
	hlNonceNow      = time.Now
)

func nextHLNonce(key hlNonceKey) uint64 {
	slot, _ := hlNonceCounters.LoadOrStore(key, new(atomic.Uint64))
	counter := slot.(*atomic.Uint64)
	for {
		last := counter.Load()
		next := max(uint64(max(hlNonceNow().UnixMilli(), 1)), last+1)
		if counter.CompareAndSwap(last, next) {
			return next
		}
	}
}

type hlNonceEvidence struct {
	Pattern  *regexp.Regexp
	Evidence string
	Date     string
	Mainnet  bool
	Testnet  bool
}

var hlUsedNonceEvidence []hlNonceEvidence

func hlUsedNonceRefusal(text string, mainnet bool) bool {
	for _, e := range hlUsedNonceEvidence {
		if (mainnet && !e.Mainnet) || (!mainnet && !e.Testnet) || e.Pattern == nil {
			continue
		}
		if loc := e.Pattern.FindStringIndex(text); loc != nil && loc[0] == 0 && loc[1] == len(text) {
			return true
		}
	}
	return false
}

type hlSendClass = ordersafety.Send

const (
	hlSendNotSent  = ordersafety.NotSent
	hlSendUnknown  = ordersafety.SendUnknown
	hlSendRejected = ordersafety.Refused
	hlSendAcked    = ordersafety.Answered
)

var hlOrderRules = ordersafety.Rules{SendsBeforeConnection: 1, SendsAfterProvenRefusal: 2, CloseProvesPrior: true, ReduceWithoutRecord: true, SettlesAgain: true}

type hlSendReply struct {
	Class     hlSendClass
	Detail    string
	Response  map[string]any
	usedNonce bool
}

type hlSendOptions struct {
	Reason         feedRestReason
	ExpiresAfterMs int64
	KeepTime       time.Duration
}

func (op *hlOrderOp) send(action hlsign.Action, opts hlSendOptions) hlSendReply {
	reply := op.sendOnce(action, opts)
	if hlOrderRules.SendAgain(reply.Class, reply.usedNonce, 1) {
		if op.remaining() < hlReadRequestTimeout+opts.KeepTime {
			op.warnf("%s: the venue refused a used nonce and too little time remains for a new nonce", action.Type())
			return reply
		}
		again := op.sendOnce(action, opts)
		if again.Class == hlSendNotSent {
			op.warnf("%s: the venue refused a used nonce and the second send was refused before it left: %s", action.Type(), again.Detail)
			return reply
		}
		op.warnf("%s: the venue refused a used nonce; the action was sent one more time with a new nonce", action.Type())
		reply = again
	}
	if reply.Class == hlSendRejected {
		op.rejections = append(op.rejections, reply.Detail)
	}
	return reply
}

func (op *hlOrderOp) sendOnce(action hlsign.Action, opts hlSendOptions) hlSendReply {
	refuse := func(err error) hlSendReply {
		return hlSendReply{Class: hlSendNotSent, Detail: redactHLKeyLike(op.failure(err).Error())}
	}
	if err := op.ctx.Err(); err != nil {
		return refuse(err)
	}
	if err := op.hostPause(); err != nil {
		return refuse(err)
	}
	request := hlsign.Request{Action: action, Nonce: 1, ExpiresAfterMs: opts.ExpiresAfterMs, Mainnet: op.mainnet}
	if _, err := hlsign.ActionHash(request); err != nil {
		return refuse(fmt.Errorf("encode %s: %w", action.Type(), err))
	}
	timeout := op.remaining() - max(hlExchangeResolveReserve, opts.KeepTime)
	if timeout < hlExchangeMinTimeout {
		return refuse(fmt.Errorf("too little time remains to send %s", action.Type()))
	}
	permit, err := op.takePermit(opts.Reason)
	if err != nil {
		return refuse(err)
	}
	defer permit.closeOpen()
	if err := permit.beginSend(); err != nil {
		return refuse(err)
	}
	request.Nonce = nextHLNonce(hlNonceKey{Mainnet: op.mainnet, Signer: op.signer.Address()})
	signed, err := hlsign.Sign(op.signer, request)
	if err != nil {
		permit.finish(0, "")
		return refuse(err)
	}
	return op.dispatch(action, signed.Body, timeout, permit)
}

func (op *hlOrderOp) dispatch(action hlsign.Action, body []byte, timeout time.Duration, permit *feedRequestPermit) hlSendReply {
	var connected atomic.Bool
	ctx, cancel := context.WithTimeout(httptrace.WithClientTrace(op.ctx, &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) { connected.Store(true) },
	}), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, op.Endpoint+"/exchange", bytes.NewReader(body))
	if err != nil {
		permit.finish(0, "")
		return hlSendReply{Class: hlSendNotSent, Detail: fmt.Sprintf("build %s request: %v", action.Type(), err)}
	}
	req.GetBody = nil
	req.Header.Set("Content-Type", "application/json")
	unknown := func(format string, args ...any) hlSendReply {
		op.moved = true
		return hlSendReply{Class: hlSendUnknown, Detail: redactHLKeyLike(fmt.Sprintf(format, args...))}
	}
	resp, err := egressExchangeClient(timeout).Do(req)
	if err != nil {
		permit.finish(0, "")
		if class := ordersafety.TransportFailure(connected.Load()); class == hlSendNotSent {
			return hlSendReply{Class: class, Detail: redactHLKeyLike(fmt.Sprintf("%s was not sent: %v", action.Type(), err))}
		}
		return unknown("the %s request left and no reply arrived: %v", action.Type(), err)
	}
	defer resp.Body.Close()
	permit.finish(resp.StatusCode, resp.Header.Get("Retry-After"))
	data, readErr := io.ReadAll(io.LimitReader(resp.Body, hlExchangeMaxBytes+1))
	switch {
	case resp.StatusCode != http.StatusOK:
		return unknown("the venue answered %s with http %d", action.Type(), resp.StatusCode)
	case readErr != nil:
		return unknown("the %s reply could not be read: %v", action.Type(), readErr)
	case len(data) > hlExchangeMaxBytes:
		return unknown("the %s reply exceeds %d bytes", action.Type(), hlExchangeMaxBytes)
	}
	permit.settle(0)
	reply, err := decodeHLReply(data)
	if err != nil {
		return unknown("the %s reply is unreadable: %v", action.Type(), err)
	}
	top, _ := reply.(map[string]any)
	switch top["status"] {
	case "err":
		text, ok := top["response"].(string)
		if !ok {
			return unknown("the %s refusal carries no text: %s", action.Type(), hlReplyText(reply))
		}
		return hlSendReply{Class: hlSendRejected, Detail: redactHLKeyLike(text), usedNonce: hlUsedNonceRefusal(text, op.mainnet)}
	case "ok":
		response, ok := top["response"].(map[string]any)
		if !ok {
			return unknown("the %s reply carries no response object: %s", action.Type(), hlReplyText(reply))
		}
		op.moved = true
		return hlSendReply{Class: hlSendAcked, Response: response, Detail: redactHLKeyLike(hlReplyText(reply))}
	}
	return unknown("the %s reply has no usable status: %s", action.Type(), hlReplyText(reply))
}

func hlExchangeStatus(reply hlSendReply, types ...string) (any, error) {
	kind, _ := reply.Response["type"].(string)
	known := false
	for _, t := range types {
		known = known || kind == t
	}
	if !known {
		return nil, fmt.Errorf("the venue reply has the unexpected type %q: %s", kind, reply.Detail)
	}
	data, _ := reply.Response["data"].(map[string]any)
	statuses, ok := data["statuses"].([]any)
	if !ok || len(statuses) != 1 {
		return nil, fmt.Errorf("the venue returned no single order status: %s", reply.Detail)
	}
	return statuses[0], nil
}

type hlPlacement struct {
	Class   hlSendClass
	Resting bool
	Filled  bool
	Zero    bool
	OID     int64
	AvgPx   float64
	TotalSz float64
	Fee     float64
	Status  string
	Detail  string
}

func (p hlPlacement) outcome() string {
	switch p.Class {
	case hlSendNotSent:
		return "not_sent"
	case hlSendRejected:
		return "rejected"
	case hlSendAcked:
		if p.Filled {
			return "filled"
		}
	}
	return "unknown"
}

func (op *hlOrderOp) placement(reply hlSendReply, types ...string) hlPlacement {
	out := hlPlacement{Class: reply.Class, Detail: reply.Detail}
	if reply.Class != hlSendAcked {
		return out
	}
	unknown := func(detail string) hlPlacement {
		return hlPlacement{Class: hlSendUnknown, Detail: redactHLKeyLike(detail)}
	}
	raw, err := hlExchangeStatus(reply, types...)
	if err != nil {
		return unknown(err.Error())
	}
	status, _ := raw.(map[string]any)
	if text, present := status["error"]; present {
		msg, ok := text.(string)
		if !ok {
			return unknown("the venue returned an unreadable order error: " + reply.Detail)
		}
		out = hlPlacement{Class: hlSendRejected, Detail: redactHLKeyLike(msg)}
		op.rejections = append(op.rejections, out.Detail)
		return out
	}
	if resting, ok := status["resting"].(map[string]any); ok && status["filled"] == nil {
		oid, exact := hlExactInt(resting["oid"])
		if !exact || oid <= 0 {
			return unknown("the venue returned a resting order with no exact order id: " + reply.Detail)
		}
		out.Resting, out.OID = true, oid
		return out
	}
	filled, ok := status["filled"].(map[string]any)
	if !ok || status["resting"] != nil {
		return unknown("the venue returned no usable order status: " + reply.Detail)
	}
	size, sizeErr := hlFloatNumber(filled["totalSz"], "fill size")
	px, pxErr := hlFloatNumber(filled["avgPx"], "fill price")
	if err := errors.Join(sizeErr, pxErr); err != nil {
		return unknown("the venue returned malformed fill values: " + err.Error())
	}
	if size == 0 {
		return hlPlacement{Class: hlSendRejected, Zero: true, Detail: fmt.Sprintf("exchange returned no confirmed fill (sz=%.8f px=%.8f)", size, px)}
	}
	oid, exact := hlExactInt(filled["oid"])
	if !(size > 0) || !(px > 0) || !exact || oid <= 0 {
		return unknown(fmt.Sprintf("the venue returned no confirmed fill (sz=%.8f px=%.8f): %s", size, px, reply.Detail))
	}
	out.Filled, out.OID, out.AvgPx, out.TotalSz = true, oid, px, size
	if filled["fee"] != nil {
		if fee, err := hlFloatNumber(filled["fee"], "fill fee"); err == nil && !math.IsNaN(fee) {
			out.Fee = fee
		}
	}
	return out
}

func (op *hlOrderOp) place(order hlsign.Order, opts hlSendOptions) hlPlacement {
	return op.placement(op.send(order, opts), "order")
}

func (op *hlOrderOp) placeResolved(order hlsign.Order, opts hlSendOptions) hlPlacement {
	out := op.place(order, opts)
	if out.Class != hlSendUnknown {
		return out
	}
	found, err := op.orderStatus(order.Cloid)
	if err != nil {
		out.Detail += "; the order could not be resolved by its client id: " + redactHLKeyLike(err.Error())
		return out
	}
	if !found.Known {
		out.Detail += "; the venue does not show the client id yet"
		return out
	}
	switch hlVenueOrderState(found.Status) {
	case "live":
		op.warnf("an unreadable placement reply was resolved to resting order %d by its client id", found.OID)
		return hlPlacement{Class: hlSendAcked, Resting: true, OID: found.OID, Status: found.Status}
	case "filled", "triggered":
		op.warnf("an unreadable placement reply was resolved to filled order %d by its client id", found.OID)
		return hlPlacement{Class: hlSendAcked, Filled: true, OID: found.OID, Status: found.Status}
	case "rejected", "cancelled":
		if _, executed, err := hlLimitExecution(found, found.Coin, "cancelled"); err == nil && executed.Sign() == 0 {
			return hlPlacement{Class: hlSendRejected, OID: found.OID, Status: found.Status, Detail: fmt.Sprintf("the venue shows order %d as %s", found.OID, found.Status)}
		}
	}
	out.OID, out.Status = found.OID, found.Status
	out.Detail += fmt.Sprintf("; the venue shows order %d as %s", found.OID, found.Status)
	return out
}

func (op *hlOrderOp) cancelOrder(oid int64, keepTime time.Duration) (hlSendClass, string) {
	asset, err := op.asset()
	if err != nil {
		return hlSendNotSent, err.Error()
	}
	return op.cancelReply(op.send(hlsign.Cancel{Asset: asset, OID: oid}, hlSendOptions{Reason: op.cancelReason(), KeepTime: keepTime}))
}

func (op *hlOrderOp) cancelReply(reply hlSendReply) (hlSendClass, string) {
	if reply.Class != hlSendAcked {
		return reply.Class, reply.Detail
	}
	raw, err := hlExchangeStatus(reply, "cancel")
	if err != nil {
		return hlSendUnknown, redactHLKeyLike(err.Error())
	}
	if raw == "success" {
		return hlSendAcked, ""
	}
	if status, ok := raw.(map[string]any); ok {
		if text, ok := status["error"].(string); ok {
			op.rejections = append(op.rejections, text)
			return hlSendRejected, redactHLKeyLike(text)
		}
	}
	return hlSendUnknown, "the venue did not acknowledge the cancel: " + reply.Detail
}

func (op *hlOrderOp) updateLeverage(leverage int, cross bool) (hlSendClass, string) {
	asset, err := op.asset()
	if err != nil {
		return hlSendNotSent, err.Error()
	}
	reply := op.send(hlsign.UpdateLeverage{Asset: asset, IsCross: cross, Leverage: leverage}, hlSendOptions{Reason: feedRestReason(op.Reason)})
	if reply.Class != hlSendAcked {
		return reply.Class, reply.Detail
	}
	if kind, _ := reply.Response["type"].(string); kind != "default" {
		return hlSendUnknown, "the venue did not acknowledge the leverage change: " + reply.Detail
	}
	return hlSendAcked, ""
}
