package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"trading-scheduler/internal/ordersafety"
	"trading-scheduler/strategyengine"
)

const (
	rhCancelReserve      = 12 * time.Second
	rhCancelReserveShare = 0.4
	rhFinalMargin        = time.Second
	rhWatchdogMargin     = 250 * time.Millisecond
	rhPollStart          = 500 * time.Millisecond
	rhPollMax            = 2 * time.Second
	rhPollGrowth         = 1.5
	rhSettleWindowMs     = 10 * 60 * 1000
)

var (
	errRobinhoodNoConfirmedFill = errors.New("the Robinhood operation ended without a confirmed fill")

	rhRefID           = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	rhRefusalStatuses = []int{400, 401, 403, 404, 422}
	rhRefusalKeys     = []string{"detail", "non_field_errors"}
)

var rhOrderRules = ordersafety.Rules{SendsBeforeConnection: 3}

type rhOrderResult struct {
	outcome, detail string
	order           RobinhoodOrderEvidence
	refID           string
	requested       float64
	accountID       string
	cancel          RobinhoodOrderCancel
	sizing          *RobinhoodSellSizing
	buySizing       *RobinhoodBuySizing
	sellPrice       *RobinhoodSellPrice
	fill            *RobinhoodFill
}

func (r *rhOrderResult) end(outcome, format string, args ...any) {
	r.outcome, r.fill = outcome, nil
	r.detail = format
	if len(args) > 0 {
		r.detail = fmt.Sprintf(format, args...)
	}
}

func (r *rhOrderResult) confirmed() bool {
	return r.outcome == robinhoodOutcomeFilled || r.outcome == robinhoodOutcomePartiallyFilled
}

func (r *rhOrderResult) settle(outcome, detail string, order map[string]any) {
	r.end(outcome, "%s", detail)
	if order == nil {
		return
	}
	r.order = rhOrderEvidence(order)
	if r.confirmed() {
		price, _ := parseRHFloat(order["average_price"])
		quantity, _ := parseRHFloat(order["cumulative_quantity"])
		r.fill = &RobinhoodFill{AvgPx: price, Quantity: quantity, OID: rhEvidenceText(order["id"]), Fee: rhOrderFee(order)}
	}
}

type rhOrderOp struct {
	*rhReader
	session  *rhSession
	ctx      context.Context
	stop     context.CancelFunc
	deadline time.Time
	engine   ordersafety.Engine
	result   rhOrderResult
}

func beginRHOrderOp(session *rhSession, refID string) *rhOrderOp {
	sideEffectWG.Add(1)
	limit := min(time.Duration(robinhoodOrderBudgetMs())*time.Millisecond, robinhoodOrderScriptTimeout)
	op := &rhOrderOp{session: session, deadline: time.Now().Add(limit), engine: ordersafety.EngineGo, result: rhOrderResult{refID: refID}}
	op.ctx, op.stop = context.WithDeadline(shutdownSideEffectCtx, op.deadline.Add(-rhWatchdogMargin))
	return op
}

func (op *rhOrderOp) finish() {
	op.stop()
	sideEffectWG.Done()
}

func (op *rhOrderOp) login() error {
	reader, err := newRHReader(op.ctx, op.session)
	op.rhReader = reader
	return err
}

func (op *rhOrderOp) post(ctx context.Context, address string, payload []byte) (rhReply, ordersafety.Send, string) {
	contentType := rhFormContent
	if payload != nil {
		contentType = rhJSONContent
	}
	reply, failed := op.client.roundTrip(ctx, rhCall{method: "POST", url: address, contentType: contentType, authorization: op.token.authorization(), body: payload})
	if reply.status == 401 {
		op.session.refuse(op.token)
	}
	if failed == nil {
		return reply, ordersafety.Answered, ""
	}
	return reply, ordersafety.TransportFailure(failed.connected), failed.class
}

func (op *rhOrderOp) ordersURL() string { return op.client.nummus.base + "/orders/" }

func (op *rhOrderOp) orderURL(id string) string { return op.ordersURL() + url.PathEscape(id) + "/" }

func (op *rhOrderOp) sendOrder(payload []byte) (rhReply, ordersafety.Send, string) {
	var reply rhReply
	class, detail := ordersafety.NotSent, "no budget"
	if op.engine != ordersafety.EngineGo {
		return reply, class, "the operation has no order engine"
	}
	for sends := 0; rhOrderRules.SendAgain(class, false, sends) && op.ctx.Err() == nil; sends++ {
		reply, class, detail = op.post(op.ctx, op.ordersURL(), payload)
	}
	return reply, class, detail
}

func (op *rhOrderOp) reserve() time.Duration {
	return min(rhCancelReserve, time.Duration(float64(max(time.Until(op.deadline), 0))*rhCancelReserveShare))
}

type rhPlannedOrder struct {
	account, pair, kind string
	price, quantity     float64
}

func (o rhPlannedOrder) body(refID, side string) []byte {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, field := range []struct {
		key   string
		value any
	}{
		{"account_id", o.account}, {"currency_pair_id", o.pair}, {"price", o.price}, {"quantity", o.quantity},
		{"ref_id", refID}, {"side", side}, {"time_in_force", "gtc"}, {"type", o.kind},
	} {
		if i > 0 {
			b.WriteString(", ")
		}
		b.Write(strategyengine.PythonJSON(field.key))
		b.WriteString(": ")
		b.Write(strategyengine.PythonJSON(field.value))
	}
	b.WriteByte('}')
	return b.Bytes()
}

type rhSell struct {
	asked     rhDecimal
	closeKind string
	soleOwner bool
}

func (op *rhOrderOp) plan(symbol, side string, budget float64, sell rhSell, expectedAccountID string) (rhPlannedOrder, error) {
	var out rhPlannedOrder
	pairID, row, err := op.pair(op.ctx, symbol)
	if err != nil {
		return out, err
	}
	out.pair = pairID
	if out.account, err = op.accountID(op.ctx, expectedAccountID); err != nil {
		return out, err
	}
	op.result.accountID = out.account
	price, rawPrice, err := op.orderPrice(op.ctx, pairID, side)
	if err != nil {
		return out, err
	}
	increment, problem := rhPairPriceIncrement(row)
	if side == "buy" {
		amount, ok := parseRHDecimal(budget)
		if !ok || amount.sign() <= 0 {
			return out, fmt.Errorf("buy refused before sending: the budget %s is not a bounded finite positive decimal", rhFloatText(budget))
		}
		ask, ok := parseRHDecimal(rawPrice)
		if !ok || ask.sign() <= 0 {
			return out, fmt.Errorf("buy refused before sending: the ask_price %s is not a bounded finite positive decimal", strategyengine.PythonRepr(rawPrice))
		}
		if increment == nil {
			return out, fmt.Errorf("buy refused before sending: currency pairs: %s", problem)
		}
		rules, err := rhPairQuantityRules(row, symbol)
		if err != nil {
			return out, err
		}
		if op.result.buySizing, err = planRobinhoodBuy(amount, ask, rules, *increment); err != nil {
			return out, err
		}
		out.kind, out.price, out.quantity = "limit", op.result.buySizing.LimitPrice, op.result.buySizing.SentQuantity
	} else {
		op.result.sellPrice = planRobinhoodSellPrice(rawPrice, price, increment, problem, rhRoundPrice(price))
		rules, err := rhPairQuantityRules(row, symbol)
		if err != nil {
			return out, err
		}
		held, err := op.held(op.ctx, symbol)
		if err != nil {
			return out, err
		}
		sizing, err := planRobinhoodSell(sell.asked, held.available, rules, sell.closeKind, sell.soleOwner)
		if err != nil {
			return out, err
		}
		sizing.AccountQuantity = held.quantity.float()
		op.result.sizing = sizing
		out.kind, out.price, out.quantity = "market", op.result.sellPrice.SentPrice, sizing.SentQuantity
	}
	if left := time.Until(op.deadline); left-op.reserve() < rhPollStart {
		op.result.sizing = nil
		return out, fmt.Errorf("too little of the time budget is left after the account reads (%.2fs); no order was sent", left.Seconds())
	}
	if !(out.price > 0) || math.IsInf(out.price, 0) || !(out.quantity > 0) || math.IsInf(out.quantity, 0) {
		return out, fmt.Errorf("order price %v or quantity %v is not a finite positive number", out.price, out.quantity)
	}
	return out, nil
}

func (op *rhOrderOp) place(symbol, side string, budget float64, sell rhSell, expectedAccountID string) {
	result := &op.result
	if !rhRefID.MatchString(result.refID) {
		result.end(robinhoodOutcomeNotSent, "ref_id %q is not a UUID", result.refID)
		return
	}
	order, err := op.plan(symbol, side, budget, sell, expectedAccountID)
	if err != nil {
		if op.ctx.Err() != nil {
			err = fmt.Errorf("%w; the time budget ended or the scheduler stops; no order was sent", err)
		}
		result.end(robinhoodOutcomeNotSent, "%s", err.Error())
		return
	}
	result.requested = order.quantity
	reply, class, detail := op.sendOrder(order.body(result.refID, side))
	switch class {
	case ordersafety.Answered:
	case ordersafety.NotSent:
		result.end(robinhoodOutcomeNotSent, "every order submit failed before the request was sent (%s)", detail)
		return
	default:
		result.end(robinhoodOutcomeUnknown, "order submit failed after the request was sent (%s); the outcome is unknown", detail)
		return
	}
	body := reply.object()
	if reply.status >= 200 && reply.status < 300 {
		if body == nil {
			result.end(robinhoodOutcomeUnknown, "order submit returned HTTP %d without a JSON object; the outcome is unknown", reply.status)
			return
		}
		result.order = rhOrderEvidence(body)
		id := rhText(body, "id")
		if strings.TrimSpace(id) == "" {
			result.end(robinhoodOutcomeUnknown, "order submit returned HTTP %d with no order id; the outcome is unknown", reply.status)
			return
		}
		for _, want := range [][2]string{{"ref_id", result.refID}, {"currency_pair_id", order.pair}} {
			if got, present := body[want[0]]; present && got != any(want[1]) {
				result.end(robinhoodOutcomeUnknown, "order submit returned %s %s, expected '%s'", want[0], strategyengine.PythonRepr(got), want[1])
				return
			}
		}
		if got, present := body["side"]; present && rhState(got) != side {
			result.end(robinhoodOutcomeUnknown, "order submit returned side %s, expected '%s'", strategyengine.PythonRepr(got), side)
			return
		}
		if err := rhSameAccount(body, order.account); err != nil {
			result.end(robinhoodOutcomeUnknown, "%s", err.Error())
			return
		}
		op.follow(id, side, order.quantity, body)
		return
	}
	if slices.Contains(rhRefusalStatuses, reply.status) && !rhTruthy(body["id"]) {
		var reasons []string
		for _, key := range rhRefusalKeys {
			if rhTruthy(body[key]) {
				reasons = append(reasons, key+"="+strategyengine.PythonRepr(body[key]))
			}
		}
		if len(reasons) > 0 {
			result.order = rhOrderEvidence(body)
			result.end(robinhoodOutcomeRejected, "Robinhood refused the order (HTTP %d): %s", reply.status, strings.Join(reasons, "; "))
			return
		}
	}
	result.end(robinhoodOutcomeUnknown, "order submit returned HTTP %d; the outcome is unknown", reply.status)
}

func rhTruthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case json.Number:
		f, ok := parseRHFloat(x)
		return !ok || f != 0
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	}
	return true
}

func rhSameAccount(order map[string]any, accountID string) error {
	if got := order["account_id"]; got != nil && got != any(accountID) {
		return errors.New("the order belongs to another account, not the logged-in crypto account")
	}
	return nil
}

type rhEvidenceError struct{ text string }

func (e rhEvidenceError) Error() string { return e.text }

func (op *rhOrderOp) poll(ctx context.Context, id, side string) (map[string]any, error) {
	reply, err := op.fetch(ctx, op.orderURL(id))
	if err != nil {
		return nil, fmt.Errorf("order read failed (%v)", err)
	}
	if reply.status != 200 {
		return nil, fmt.Errorf("order read returned HTTP status %d", reply.status)
	}
	v, ok := reply.document()
	if !ok {
		return nil, errors.New("order read returned invalid JSON")
	}
	body, ok := v.(map[string]any)
	if !ok {
		return nil, errors.New("order read did not return a JSON object")
	}
	if got := body["id"]; got != any(id) {
		return nil, rhEvidenceError{fmt.Sprintf("order read returned id %s, expected '%s'", strategyengine.PythonRepr(got), id)}
	}
	if got, present := body["ref_id"]; present && got != any(op.result.refID) {
		return nil, rhEvidenceError{fmt.Sprintf("order read returned ref_id %s, expected '%s'", strategyengine.PythonRepr(got), op.result.refID)}
	}
	if got, present := body["side"]; present && rhState(got) != side {
		return nil, rhEvidenceError{fmt.Sprintf("order read returned side %s, expected '%s'", strategyengine.PythonRepr(got), side)}
	}
	return body, nil
}

func rhTerminalOutcome(order map[string]any, requested float64) (string, string) {
	state := rhState(order["state"])
	filled := state == "filled"
	canceled := state == "canceled" || state == "cancelled"
	if !filled && !canceled && state != "rejected" && state != "failed" {
		return "", ""
	}
	rawCumulative, rawAverage := order["cumulative_quantity"], order["average_price"]
	cumulative, ok := parseRHFloat(rawCumulative)
	if !ok || cumulative < 0 {
		return robinhoodOutcomeUnknown, fmt.Sprintf("order %s with an unreadable cumulative_quantity %s", state, strategyengine.PythonRepr(rawCumulative))
	}
	average, ok := parseRHFloat(rawAverage)
	if rawAverage != nil && !ok {
		return robinhoodOutcomeUnknown, fmt.Sprintf("order %s with an unreadable average_price %s", state, strategyengine.PythonRepr(rawAverage))
	}
	amount := rhFloatText(cumulative)
	switch {
	case requested > 0 && cumulative > requested*(1+rhQuantityTolerance):
		return robinhoodOutcomeInconsistent, fmt.Sprintf("order %s reports cumulative_quantity %s above the requested %s", state, amount, rhFloatText(requested))
	case filled && cumulative > 0 && average > 0:
		return robinhoodOutcomeFilled, ""
	case filled:
		return robinhoodOutcomeUnknown, fmt.Sprintf("order filled without a positive cumulative_quantity and average_price (%s, %s)", amount, strategyengine.PythonRepr(rawAverage))
	case canceled && cumulative == 0:
		return robinhoodOutcomeNoFill, "order canceled with no fill"
	case canceled && average > 0:
		return robinhoodOutcomePartiallyFilled, "order canceled after a partial fill of " + amount
	case canceled:
		return robinhoodOutcomeUnknown, fmt.Sprintf("order canceled after a fill of %s with no usable average_price", amount)
	case cumulative == 0:
		return robinhoodOutcomeRejected, fmt.Sprintf("order %s with no fill", state)
	}
	return robinhoodOutcomeUnknown, fmt.Sprintf("order %s after a fill of %s", state, amount)
}

func (op *rhOrderOp) follow(id, side string, requested float64, first map[string]any) {
	result, last := &op.result, first
	var lastErr error
	ended := func(order map[string]any) bool {
		outcome, detail := rhTerminalOutcome(order, requested)
		if outcome != "" {
			result.settle(outcome, detail, order)
		}
		return outcome != ""
	}
	pollUntil := func(end time.Time) bool {
		ctx, cancel := context.WithDeadline(op.ctx, end)
		defer cancel()
		for pause := rhPollStart; ctx.Err() == nil; pause = min(time.Duration(float64(pause)*rhPollGrowth), rhPollMax) {
			body, err := op.poll(ctx, id, side)
			var evidence rhEvidenceError
			if errors.As(err, &evidence) {
				result.end(robinhoodOutcomeUnknown, "%s", evidence.text)
				return true
			}
			if err == nil {
				if err := rhSameAccount(body, result.accountID); err != nil {
					result.end(robinhoodOutcomeUnknown, "%s", err.Error())
					return true
				}
			}
			if lastErr = err; err == nil {
				last, result.order = body, rhOrderEvidence(body)
				if ended(body) {
					return true
				}
			}
			if time.Until(end) <= pause {
				return false
			}
			select {
			case <-ctx.Done():
			case <-time.After(pause):
			}
		}
		return false
	}
	if ended(first) || pollUntil(op.deadline.Add(-op.reserve())) {
		return
	}
	end := op.deadline.Add(-rhFinalMargin)
	result.cancel.Requested = true
	ctx, cancel := context.WithDeadline(op.ctx, end)
	reply, class, detail := op.post(ctx, op.orderURL(id)+"cancel/", nil)
	cancel()
	switch {
	case class != ordersafety.Answered:
		result.cancel.Detail = fmt.Sprintf("cancel request failed (%s)", detail)
	case reply.status < 200 || reply.status > 299:
		result.cancel.Detail = fmt.Sprintf("HTTP status %d", reply.status)
	default:
		result.cancel.Acknowledged = true
	}
	if pollUntil(end) {
		return
	}
	if lastErr != nil {
		result.settle(robinhoodOutcomeUnknown, fmt.Sprintf("order %s state is unreadable after the cancel request: %v", id, lastErr), last)
		return
	}
	result.settle(robinhoodOutcomeOpen, fmt.Sprintf("order %s is still %s after the cancel request; cancel completion is unconfirmed", id, rhStateLabel(last)), last)
}

func rhStateLabel(order map[string]any) string {
	if state := rhState(order["state"]); state != "" {
		return state
	}
	return "in an unknown state"
}

func (op *rhOrderOp) resolve(req RobinhoodResolveRequest) {
	result := &op.result
	unknown := func(err error) { result.end(robinhoodOutcomeUnknown, "%s", err.Error()) }
	account, err := op.accountID(op.ctx, req.ExpectedAccountID)
	if err != nil {
		unknown(err)
		return
	}
	result.accountID = account
	found := func(id string, order map[string]any) {
		if err := rhSameAccount(order, account); err != nil {
			unknown(err)
			return
		}
		result.order = rhOrderEvidence(order)
		if outcome, detail := rhTerminalOutcome(order, result.requested); outcome != "" {
			result.settle(outcome, detail, order)
			return
		}
		if !req.CancelOpen {
			result.settle(robinhoodOutcomeOpen, fmt.Sprintf("order %s is still %s", id, rhStateLabel(order)), order)
			return
		}
		op.follow(id, req.Side, result.requested, order)
	}
	read := func(id string) (map[string]any, bool) {
		order, err := op.poll(op.ctx, id, req.Side)
		var evidence rhEvidenceError
		if err != nil && !errors.As(err, &evidence) {
			err = fmt.Errorf("order %s: %w", id, err)
		}
		if err != nil {
			unknown(err)
		}
		return order, err == nil
	}
	if req.OrderID != "" {
		order, ok := read(req.OrderID)
		if !ok {
			return
		}
		if req.VerifyFields && order["ref_id"] != any(result.refID) {
			pairID, _, err := op.pair(op.ctx, req.Symbol)
			if err == nil {
				err = rhVerifyFields(order, pairID, req)
			}
			if err != nil {
				unknown(err)
				return
			}
		}
		found(req.OrderID, order)
		return
	}
	pairID, _, err := op.pair(op.ctx, req.Symbol)
	if err != nil {
		unknown(err)
		return
	}
	var byRef, byFields []map[string]any
	complete, readable := false, true
	list := rhListing{what: "crypto orders", host: op.client.nummus, path: "/orders/", cap: rhPageCap,
		tooBig: fmt.Sprintf("crypto orders: more than %d pages", rhPageCap), repeat: "crypto orders: page %d repeats a next link"}
	err = op.pages(op.ctx, list, func(_ int, rows []any, last bool) (bool, error) {
		for _, raw := range rows {
			row, ok := raw.(map[string]any)
			if !ok {
				readable = false
				continue
			}
			created, dated := rhCreatedAtMs(row["created_at"])
			readable = readable && dated
			if row["ref_id"] == any(result.refID) {
				byRef = append(byRef, row)
				continue
			}
			if rhTruthy(row["ref_id"]) || !dated || !rhInWindow(created, req) || rhSameAccount(row, account) != nil {
				continue
			}
			_, sided := row["side"]
			if row["currency_pair_id"] == nil || !sided || row["quantity"] == nil {
				readable = false
				continue
			}
			if row["currency_pair_id"] != any(pairID) || rhState(row["side"]) != req.Side {
				continue
			}
			quantity, ok := parseRHFloat(row["quantity"])
			if !ok || !(result.requested > 0) {
				readable = false
				continue
			}
			if rhSameQuantity(quantity, result.requested) {
				byFields = append(byFields, row)
			}
		}
		complete = last
		return len(byRef) > 0, nil
	})
	if err != nil {
		unknown(fmt.Errorf("order list read failed: %w", err))
		return
	}
	matches := byRef
	if len(matches) == 0 {
		matches = byFields
	}
	if len(matches) > 1 {
		result.end(robinhoodOutcomeUnknown, "%d orders match the attempt; the order is ambiguous", len(matches))
		return
	}
	if len(matches) == 1 {
		id := rhText(matches[0], "id")
		if strings.TrimSpace(id) == "" {
			result.end(robinhoodOutcomeUnknown, "the matching order has no id")
			return
		}
		if order, ok := read(id); ok {
			found(id, order)
		}
		return
	}
	switch {
	case !complete:
		result.end(robinhoodOutcomeUnknown, "no matching order on the pages read, and the order list was not read to its end")
	case !readable:
		result.end(robinhoodOutcomeUnknown, "no matching order, but some order rows in the settle window are unreadable")
	case time.Now().UnixMilli() < req.SubmittedBeforeMs+rhSettleWindowMs:
		result.end(robinhoodOutcomeUnknown, "no matching order yet; the settle window has not passed")
	default:
		result.end(robinhoodOutcomeNotFound, "no order with this ref_id or matching fields exists after the settle window")
	}
}

func rhSameQuantity(a, b float64) bool {
	return math.Abs(a-b)/max(math.Abs(a), math.Abs(b), 1e-18) <= rhQuantityTolerance
}

func rhInWindow(created int64, req RobinhoodResolveRequest) bool {
	return created >= req.SubmittedAfterMs-rhSettleWindowMs && created <= req.SubmittedBeforeMs+rhSettleWindowMs
}

func rhVerifyFields(order map[string]any, pairID string, req RobinhoodResolveRequest) error {
	if got := order["currency_pair_id"]; got != any(pairID) {
		return fmt.Errorf("order pair %s is not '%s'", strategyengine.PythonRepr(got), pairID)
	}
	if rhState(order["side"]) != req.Side {
		return fmt.Errorf("order side %s is not '%s'", strategyengine.PythonRepr(order["side"]), req.Side)
	}
	quantity, ok := parseRHFloat(order["quantity"])
	if !ok || !(req.RequestedQuantity > 0) || !rhSameQuantity(quantity, req.RequestedQuantity) {
		return fmt.Errorf("order quantity %s does not match the attempt's %s", strategyengine.PythonRepr(order["quantity"]), rhFloatText(req.RequestedQuantity))
	}
	if created, ok := rhCreatedAtMs(order["created_at"]); !ok || !rhInWindow(created, req) {
		return fmt.Errorf("order created_at %s is outside the attempt's submit window", strategyengine.PythonRepr(order["created_at"]))
	}
	return nil
}

func rhRawEcho(v any) json.RawMessage {
	raw, _ := json.Marshal(v)
	return raw
}

func (op *rhOrderOp) executeResult(action, symbol string, amountUSD, quantity float64) (*RobinhoodExecuteResult, string, error) {
	r := &op.result
	out := &RobinhoodExecuteResult{
		Execution:    &RobinhoodExecution{Action: action, Symbol: symbol, AmountUSD: amountUSD, Quantity: quantity, Fill: r.fill},
		OrderOutcome: r.outcome, Order: r.order, RefID: r.refID, RequestedQuantity: r.requested, AccountID: r.accountID,
		Cancel: r.cancel, Sizing: r.sizing, Platform: "robinhood", Timestamp: robinhoodTimestamp(),
		BuySizingRaw: rhRawEcho(r.buySizing), SellPriceRaw: rhRawEcho(r.sellPrice),
	}
	if out.Sizing != nil {
		out.Sizing.AccountQuantity = 0
	}
	out.BuySizing, out.SellPrice, out.EchoProblems = decodeRobinhoodPricingEchoes(out.BuySizingRaw, out.SellPriceRaw)
	if r.confirmed() {
		return out, op.note("order"), nil
	}
	out.Error = op.problem("order")
	return out, op.note("order"), fmt.Errorf("%w (error: %s)", errRobinhoodNoConfirmedFill, out.Error)
}

func (op *rhOrderOp) problem(what string) string {
	if op.result.detail == "" {
		return fmt.Sprintf("Robinhood %s outcome %s", what, op.result.outcome)
	}
	return op.session.redact(op.result.detail)
}

func (op *rhOrderOp) note(what string) string {
	if op.result.detail == "" {
		return ""
	}
	return fmt.Sprintf("[robinhood] %s %s: %s\n", what, op.result.outcome, op.session.redact(op.result.detail))
}

func rhPaperOnlyRefusal(what string) error {
	if !processPaperOnlyWrites.Load() {
		return nil
	}
	return &venueWriteRefusedError{script: what, detail: "this process runs with paper_only, which permits no live venue write"}
}

func executeRobinhoodOrder(_, symbol, side string, amountUSD, quantity float64, refID string, sell RobinhoodSellArgs) (*RobinhoodExecuteResult, string, error) {
	if err := rhPaperOnlyRefusal("the Robinhood order client"); err != nil {
		return nil, "", err
	}
	op := beginRHOrderOp(robinhoodSession, refID)
	defer op.finish()
	expected := strings.TrimSpace(sell.ExpectedAccountID)
	policy := rhSell{closeKind: robinhoodCloseKindPartial, soleOwner: sell.SoleOwner}
	if sell.CloseKind == robinhoodCloseKindWhole {
		policy.closeKind = robinhoodCloseKindWhole
	}
	size, valid := amountUSD, true
	if side == "sell" {
		amountUSD, size = 0, quantity
		policy.asked, valid = parseRHDecimal(quantity)
	} else {
		quantity = 0
	}
	switch {
	case side != "buy" && side != "sell":
		op.result.end(robinhoodOutcomeNotSent, "side must be buy or sell, got %q", side)
	case !valid || !(size > 0) || math.IsInf(size, 0):
		op.result.end(robinhoodOutcomeNotSent, "the order size %s is not a bounded finite positive decimal", strconv.FormatFloat(size, 'g', -1, 64))
	case side == "sell" && expected == "":
		op.result.end(robinhoodOutcomeNotSent, "the sell has no expected Robinhood account id: a live sell is sent only from the account that owns the go-trader book")
	default:
		if err := op.login(); err != nil {
			op.result.end(robinhoodOutcomeNotSent, "%s", err.Error())
		} else {
			op.place(symbol, side, amountUSD, policy, expected)
		}
	}
	return op.executeResult(side, symbol, amountUSD, quantity)
}

func resolveRobinhoodOrder(_ string, req RobinhoodResolveRequest) (*RobinhoodExecuteResult, string, error) {
	if req.CancelOpen {
		if err := rhPaperOnlyRefusal("the Robinhood order client"); err != nil {
			return nil, "", err
		}
	}
	op := beginRHOrderOp(robinhoodSession, req.RefID)
	defer op.finish()
	if req.RequestedQuantity > 0 && !math.IsInf(req.RequestedQuantity, 0) {
		op.result.requested = req.RequestedQuantity
	}
	switch {
	case req.Side != "buy" && req.Side != "sell":
		op.result.end(robinhoodOutcomeUnknown, "side must be buy or sell, got %q", req.Side)
	case !rhRefID.MatchString(req.RefID):
		op.result.end(robinhoodOutcomeUnknown, "ref_id %q is not a UUID", req.RefID)
	default:
		if err := op.login(); err != nil {
			op.result.end(robinhoodOutcomeUnknown, "resolution failed: %s", err.Error())
		} else {
			op.resolve(req)
		}
	}
	return op.executeResult(req.Side, req.Symbol, 0, 0)
}

func closeRobinhoodPosition(_, symbol, refID string, quantity float64, expectedAccountID string) (*RobinhoodCloseResult, string, error) {
	asked, ok := parseRHDecimal(quantity)
	if !ok || asked.sign() <= 0 {
		return nil, "", fmt.Errorf("the close quantity %v is not a finite positive number; no order was sent", quantity)
	}
	expected := strings.TrimSpace(expectedAccountID)
	if expected == "" {
		return nil, "", errors.New("the close has no expected Robinhood account id; no order was sent")
	}
	if err := rhPaperOnlyRefusal("the Robinhood order client"); err != nil {
		return nil, "", err
	}
	op := beginRHOrderOp(robinhoodSession, refID)
	defer op.finish()
	r, position := &op.result, &RobinhoodClose{Symbol: symbol}
	var held rhHeldAmounts
	err := op.login()
	if err == nil {
		_, err = op.accountID(op.ctx, expected)
	}
	if err == nil {
		held, err = op.held(op.ctx, symbol)
	}
	if err == nil {
		position.HeldQty, position.AvailableQty = held.quantity.float(), held.available.float()
	}
	switch {
	case err != nil:
		r.end(robinhoodOutcomeNotSent, "%s", err.Error())
	case held.quantity.sign() == 0:
		position.AlreadyFlat, position.Fill = true, &RobinhoodCloseFill{}
		r.end(robinhoodOutcomeAlreadyFlat, "")
	case refID == "":
		r.end(robinhoodOutcomeNotSent, "a ref_id is required to sell the held %s", symbol)
	default:
		op.place(symbol, "sell", 0, rhSell{asked: asked, closeKind: robinhoodCloseKindEmergency}, expected)
	}
	if r.fill != nil {
		position.Fill = &RobinhoodCloseFill{AvgPx: r.fill.AvgPx, TotalSz: r.fill.Quantity, OID: r.fill.OID, Fee: r.fill.Fee}
	}
	out := &RobinhoodCloseResult{
		Close: position, OrderOutcome: r.outcome, Order: r.order, RefID: r.refID, RequestedQuantity: r.requested, Sizing: r.sizing,
		SellPriceRaw: rhRawEcho(r.sellPrice), AccountID: r.accountID, Cancel: r.cancel, Platform: "robinhood", Timestamp: robinhoodTimestamp(),
	}
	_, out.SellPrice, out.EchoProblems = decodeRobinhoodPricingEchoes(nil, out.SellPriceRaw)
	if r.confirmed() || position.AlreadyFlat {
		return out, op.note("close"), nil
	}
	out.Error, out.RunErr = op.problem("close"), errRobinhoodNoConfirmedFill
	return out, op.note("close"), fmt.Errorf("close failed: %s", out.Error)
}
