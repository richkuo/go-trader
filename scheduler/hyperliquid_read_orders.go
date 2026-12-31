package main

import (
	"errors"
	"fmt"
	"math/big"
	"slices"
	"time"
)

func (op hlReadOp) lots(coins ...string) (*hlLotSnapshot, error) {
	if err := op.hostPause(); err != nil {
		return nil, err
	}
	snap, err := hlLotMetadata.ensureFresh(op.ctx, op.Endpoint, coins...)
	if err != nil {
		return nil, op.failure(err)
	}
	return snap, nil
}

func hlOptionalBool(row map[string]any, key string) (bool, error) {
	v, present := row[key]
	if !present || v == nil {
		return false, nil
	}
	b, ok := v.(bool)
	if !ok {
		return false, fmt.Errorf("frontendOpenOrders returned %s %s, which is not true or false", key, hlReplyText(v))
	}
	return b, nil
}

func hlOptionalText(row map[string]any, keys ...string) string {
	for _, key := range keys {
		if text, _ := row[key].(string); text != "" {
			return text
		}
	}
	return ""
}

func decodeHLListedOrder(v any, parentCoin string) (hlListedOpenOrder, []any, error) {
	var out hlListedOpenOrder
	row, ok := v.(map[string]any)
	if !ok {
		return out, nil, fmt.Errorf("frontendOpenOrders returned a non-object entry: %s", hlReplyText(v))
	}
	bad := func(what string) (hlListedOpenOrder, []any, error) {
		return hlListedOpenOrder{}, nil, fmt.Errorf("frontendOpenOrders returned an entry with %s: %s", what, hlReplyText(row))
	}
	if out.OID, ok = hlExactInt(row["oid"]); !ok || out.OID <= 0 {
		return bad("no exact order id")
	}
	out.Coin = parentCoin
	if raw := row["coin"]; raw != nil {
		out.Coin, _ = raw.(string)
	}
	if out.Coin == "" {
		return bad("no coin")
	}
	out.Side, _ = row["side"].(string)
	if out.Side != "A" && out.Side != "B" {
		return bad("no usable side")
	}
	var err error
	if out.Sz, err = hlFloatNumber(row["sz"], "size"); err != nil || out.Sz < 0 {
		return bad("no usable size")
	}
	if out.ReduceOnly, err = hlOptionalBool(row, "reduceOnly"); err != nil {
		return hlListedOpenOrder{}, nil, err
	}
	if out.IsTrigger, err = hlOptionalBool(row, "isTrigger"); err != nil {
		return hlListedOpenOrder{}, nil, err
	}
	out.OrderType = hlOptionalText(row, "orderType", "origType")
	if raw := row["triggerPx"]; raw != nil && raw != "" {
		if out.TriggerPx, err = hlFloatNumber(raw, "trigger price"); err != nil || out.TriggerPx < 0 {
			return bad("no usable trigger price")
		}
	}
	if out.IsTrigger && out.TriggerPx <= 0 {
		return bad("no usable trigger price")
	}
	var children []any
	if raw := row["children"]; raw != nil {
		if children, ok = raw.([]any); !ok {
			return bad("a child list that is not a list")
		}
	}
	return out, children, nil
}

func (op hlReadOp) frontendOpenOrders(symbol string) ([]hlListedOpenOrder, error) {
	orders := []hlListedOpenOrder{}
	err := op.post("frontendOpenOrders", map[string]any{"user": op.Account, "dex": ""}, 0, func(reply any) (int, error) {
		rows, ok := reply.([]any)
		if !ok {
			return 0, fmt.Errorf("frontendOpenOrders returned no list: %s", hlReplyText(reply))
		}
		for _, row := range rows {
			parent, children, err := decodeHLListedOrder(row, "")
			if err != nil {
				return 0, err
			}
			keep := symbol == "" || parent.Coin == symbol
			if keep {
				orders = append(orders, parent)
			}
			for _, raw := range children {
				child, _, err := decodeHLListedOrder(raw, parent.Coin)
				if err != nil {
					return 0, err
				}
				if keep {
					orders = append(orders, child)
				}
			}
		}
		return len(rows), nil
	})
	if err != nil {
		return nil, err
	}
	return orders, nil
}

func goHyperliquidListOpenOrders(sel hlReadSelection, symbol string) hlAllOpenOrders {
	sideEffectWG.Add(1)
	defer sideEffectWG.Done()
	op, cancel, err := beginHLReadOp(shutdownSideEffectCtx, sel, string(feedRestHLOpenOrders), true, scriptTimeout)
	defer cancel()
	if err != nil {
		return hlAllOpenOrders{ReadErr: err.Error()}
	}
	orders, err := op.frontendOpenOrders(symbol)
	if err != nil {
		return hlAllOpenOrders{ReadErr: err.Error()}
	}
	out := hlAllOpenOrders{Orders: orders, Decimals: map[string]int{}}
	if symbol != "" || len(orders) == 0 {
		return out
	}
	var coins []string
	for _, o := range orders {
		if !slices.Contains(coins, o.Coin) {
			coins = append(coins, o.Coin)
		}
	}
	snap, err := op.lots(coins...)
	if err != nil {
		fmt.Printf("[hl-reads] the lot sizes of the open orders are unknown: %v\n", err)
		return out
	}
	for _, coin := range coins {
		if d, derr := snap.lotDecimals(coin); derr == nil {
			out.Decimals[hlCoinKey(coin)] = d
		}
	}
	return out
}

func (op hlReadOp) openOrderOIDs(symbol string) (map[int64]bool, error) {
	coins := map[int64]string{}
	err := op.post("openOrders", map[string]any{"user": op.Account, "dex": ""}, 0, func(reply any) (int, error) {
		rows, ok := reply.([]any)
		if !ok {
			return 0, fmt.Errorf("openOrders returned no list: %s", hlReplyText(reply))
		}
		for _, v := range rows {
			row, ok := v.(map[string]any)
			if !ok {
				return 0, fmt.Errorf("openOrders returned a non-object entry: %s", hlReplyText(v))
			}
			coin, _ := row["coin"].(string)
			if coin == "" {
				return 0, fmt.Errorf("openOrders returned an entry with no coin: %s", hlReplyText(row))
			}
			oid, ok := hlExactInt(row["oid"])
			if !ok || oid <= 0 {
				return 0, fmt.Errorf("openOrders returned an entry with an invalid order id: %s", hlReplyText(row))
			}
			if prior, seen := coins[oid]; seen && prior != coin {
				return 0, fmt.Errorf("openOrders lists order %d under both %s and %s", oid, prior, coin)
			}
			coins[oid] = coin
		}
		return len(rows), nil
	})
	if err != nil {
		return nil, err
	}
	out := map[int64]bool{}
	for oid, coin := range coins {
		if coin == symbol {
			out[oid] = true
		}
	}
	return out, nil
}

var (
	hlOrderLiveStatuses      = []string{"open", "resting"}
	hlOrderCancelledStatuses = []string{"canceled", "cancelled", "marginCanceled", "vaultWithdrawalCanceled", "openInterestCapCanceled",
		"selfTradeCanceled", "reduceOnlyCanceled", "siblingFilledCanceled", "delistedCanceled",
		"liquidatedCanceled", "scheduledCancel", "tickRejected", "minTradeNtlRejected"}
	hlOrderRejectedStatuses = []string{"rejected", "perpMarginRejected", "reduceOnlyRejected", "badAloPxRejected", "iocCancelRejected",
		"badTriggerPxRejected", "marketOrderNoLiquidityRejected", "positionIncreaseAtOpenInterestCapRejected",
		"positionFlipAtOpenInterestCapRejected", "tooAggressiveAtOpenInterestCapRejected",
		"openInterestIncreaseRejected", "insufficientSpotBalanceRejected", "oracleRejected", "perpMaxPositionRejected"}
)

func hlVenueOrderState(status string) string {
	switch {
	case slices.Contains(hlOrderLiveStatuses, status):
		return "live"
	case status == "triggered":
		return "triggered"
	case status == "filled":
		return "filled"
	case slices.Contains(hlOrderCancelledStatuses, status):
		return "cancelled"
	case slices.Contains(hlOrderRejectedStatuses, status):
		return "rejected"
	}
	return "unknown"
}

type hlLimitEvidence struct {
	status   string
	state    string
	orig     *big.Rat
	executed *big.Rat
	placedMs int64
	statusMs int64
	problem  string
}

func (ev hlLimitEvidence) terminal() bool {
	return ev.state == "filled" || ev.state == "cancelled" || ev.state == "rejected"
}

func hlLimitSize(order map[string]any, key, label string) (*big.Rat, error) {
	raw := order[key]
	if raw == nil || raw == "" {
		return nil, fmt.Errorf("orderStatus carries no %s", label)
	}
	size, err := hlExactNumber(raw, label)
	if err != nil {
		return nil, err
	}
	if size.Sign() < 0 {
		return nil, fmt.Errorf("%s is negative: %s", label, hlReplyText(raw))
	}
	return size, nil
}

func hlLimitExecution(reply hlOrderReply, symbol, state string) (orig, executed *big.Rat, err error) {
	if reply.Coin != symbol {
		return nil, nil, fmt.Errorf("orderStatus names coin %q, not the requested %q", reply.Coin, symbol)
	}
	if state == "unknown" {
		return nil, nil, fmt.Errorf("unfamiliar order state '%s'", reply.Status)
	}
	if orig, err = hlLimitSize(reply.Order, "origSz", "original size"); err != nil {
		return nil, nil, err
	}
	if orig.Sign() <= 0 {
		return nil, nil, fmt.Errorf("original size is not positive: %s", hlReplyText(reply.Order["origSz"]))
	}
	left := reply.Order["sz"]
	if state == "filled" && (left == nil || left == "") {
		return orig, orig, nil
	}
	remaining, err := hlLimitSize(reply.Order, "sz", "remaining size")
	if err != nil {
		return nil, nil, err
	}
	if remaining.Cmp(orig) > 0 {
		return nil, nil, fmt.Errorf("remaining size %s exceeds the original size %s", quoteDecimalText(remaining), quoteDecimalText(orig))
	}
	if state != "filled" {
		return orig, new(big.Rat).Sub(orig, remaining), nil
	}
	if remaining.Sign() != 0 {
		return nil, nil, fmt.Errorf("a filled order reports a remaining size of %s", quoteDecimalText(remaining))
	}
	return orig, orig, nil
}

func (op hlReadOp) limitEvidence(symbol string, oid int64) hlLimitEvidence {
	ev := hlLimitEvidence{state: "unknown"}
	reply, err := op.orderStatus(oid)
	if err != nil {
		ev.problem = fmt.Sprintf("order status unreadable: %v", err)
		return ev
	}
	if !reply.Known {
		ev.problem = "the venue does not know this order id"
		return ev
	}
	ev.status = reply.Status
	state := hlVenueOrderState(reply.Status)
	if state == "triggered" {
		state = "live"
	}
	orig, executed, err := hlLimitExecution(reply, symbol, state)
	if err != nil {
		ev.problem = fmt.Sprintf("order status is not usable evidence: %v", err)
		return ev
	}
	ev.state, ev.orig, ev.executed = state, orig, executed
	ev.placedMs, ev.statusMs = hlPositiveMs(reply.Order["timestamp"]), hlPositiveMs(reply.Wrapper["statusTimestamp"])
	return ev
}

func hlLimitResting(ev hlLimitEvidence, open map[int64]bool, oid int64) (*bool, string) {
	yes, no := true, false
	listed := open[oid]
	switch {
	case ev.state == "live" && open != nil && !listed:
		return &yes, "the order status reports the order live but the open-order list omits it"
	case ev.state == "live":
		return &yes, ""
	case open == nil:
		return nil, ""
	case listed:
		return nil, fmt.Sprintf("the order status reports '%s' but the open-order list still carries it", ev.status)
	}
	return &no, ""
}

func goHyperliquidLimitStatus(sel hlReadSelection, reason feedRestReason, symbol string, oids []int64, sinceMs int64) (*HyperliquidLimitStatusResult, string) {
	sideEffectWG.Add(1)
	defer sideEffectWG.Done()
	res := &HyperliquidLimitStatusResult{Platform: "hyperliquid"}
	op, cancel, err := beginHLReadOp(shutdownSideEffectCtx, sel, string(reason), true, scriptTimeout)
	defer cancel()
	if err != nil {
		res.Error = err.Error()
		return res, ""
	}
	if sinceMs <= 0 {
		sinceMs = hlReadNow().UnixMilli() - 7*24*time.Hour.Milliseconds()
	}
	res.Orders, res.OpenOrdersError = op.limitStatusOrders(symbol, oids, sinceMs)
	res.Timestamp = time.Now().UTC().Format(time.RFC3339Nano)
	warn := ""
	if res.OpenOrdersError != "" {
		warn = fmt.Sprintf("[WARN] the open-order list for %s failed: %s", symbol, res.OpenOrdersError)
	}
	return res, warn
}

func (op hlReadOp) limitStatusOrders(symbol string, oids []int64, sinceMs int64) ([]HyperliquidLimitOrderStatus, string) {
	lots := -1
	lotProblem := ""
	if snap, err := op.lots(symbol); err != nil {
		lotProblem = fmt.Sprintf("lot metadata unreadable: %v", err)
	} else if lots, err = snap.lotDecimals(symbol); err != nil {
		lots, lotProblem = -1, err.Error()
	}
	evidence := make(map[int64]hlLimitEvidence, len(oids))
	for _, oid := range oids {
		if _, done := evidence[oid]; !done {
			evidence[oid] = op.limitEvidence(symbol, oid)
		}
	}
	observedMs := hlReadNow().UnixMilli()
	open, openErr := op.openOrderOIDs(symbol)
	openProblem := ""
	if openErr != nil {
		open, openProblem = nil, openErr.Error()
	}
	out := make([]HyperliquidLimitOrderStatus, len(oids))
	var scanned []int
	start := sinceMs
	for i, oid := range oids {
		ev := evidence[oid]
		proven := false
		st := HyperliquidLimitOrderStatus{OID: oid, Coin: symbol, OrderStatus: ev.status, OrderState: ev.state,
			StatusError: ev.problem, PlacedMs: ev.placedMs, StatusMs: ev.statusMs, FillsProven: &proven}
		if ev.orig != nil {
			orig, executed := quoteRatFloat(ev.orig), quoteRatFloat(ev.executed)
			st.OrigSize, st.ExecutedSize = &orig, &executed
		}
		if lots >= 0 {
			d := lots
			st.SzDecimals = &d
		}
		if ev.problem == "" {
			resting, conflict := hlLimitResting(ev, open, oid)
			st.Resting, st.StatusError = resting, conflict
		}
		switch {
		case st.StatusError != "":
			st.FillsError = fmt.Sprintf("the order status is unproven (%s), so its fills cannot be proven", st.StatusError)
		case openErr != nil:
			st.FillsError = fmt.Sprintf("the open-order list is unreadable (%s), so the order's fills cannot be proven", openProblem)
		case ev.state == "live" && ev.executed.Sign() == 0:
			proven = true
		case lotProblem != "":
			st.FillsError = lotProblem
		case ev.placedMs <= 0:
			st.FillsError = "the order status carries no placement time, so the fill window cannot be bounded"
		default:
			scanned = append(scanned, i)
			start = min(start, ev.placedMs)
		}
		if st.FillsError != "" {
			st.FillsReason = "retryable"
		}
		out[i] = st
	}
	if len(scanned) == 0 {
		return out, openProblem
	}
	scan, scanErr := op.scanFills(start, 0)
	for _, i := range scanned {
		st, ev := &out[i], evidence[out[i].OID]
		totals, permanent, err := hlProveLimitFills(ev, scan, scanErr, symbol, st.OID, lots, observedMs)
		if err != nil {
			st.FillsError, st.FillsReason = err.Error(), "retryable"
			if permanent {
				st.FillsReason = "permanent"
			}
			continue
		}
		*st.FillsProven = true
		st.FilledSize, st.AvgPx, st.Fee, st.Count = quoteRatFloat(ev.executed), totals.avgPx(), quoteRatFloat(totals.fee), totals.count
	}
	return out, openProblem
}

type hlLimitTotals struct {
	qty, notional, fee *big.Rat
	count              int
}

func (t hlLimitTotals) avgPx() float64 {
	if t.qty.Sign() <= 0 {
		return 0
	}
	return hlRatRound(new(big.Rat).Quo(t.notional, t.qty), hlPyDecimalContextPrec)
}

func hlLimitRetentionLost(scan hlFillScan, ev hlLimitEvidence) bool {
	if len(scan.Fills) < hlFillsRecentLimit || !ev.terminal() || ev.executed.Sign() <= 0 || ev.statusMs <= 0 {
		return false
	}
	for _, f := range scan.Fills {
		if !f.Timed || f.TimeMs <= ev.statusMs {
			return false
		}
	}
	return true
}

func hlProveLimitFills(ev hlLimitEvidence, scan hlFillScan, scanErr error, symbol string, oid int64, lots int, observedMs int64) (hlLimitTotals, bool, error) {
	totals := hlLimitTotals{qty: new(big.Rat), notional: new(big.Rat), fee: new(big.Rat)}
	if scanErr != nil {
		return totals, false, fmt.Errorf("fill history unreadable: %w", scanErr)
	}
	if !scan.Complete {
		if hlLimitRetentionLost(scan, ev) {
			return totals, true, fmt.Errorf("the venue retains only its most recent %d fills and the retained history starts after this order ended, so its executed size can never be matched to fills", hlFillsRecentLimit)
		}
		return totals, false, fmt.Errorf("the fill history is incomplete: %s", scan.Reason)
	}
	if scan.ThroughMs < observedMs {
		return totals, false, errors.New("the fill history does not reach the order status read")
	}
	if len(scan.Conflicts) > 0 {
		return totals, false, fmt.Errorf("the fill history returned %d conflicting duplicate fill row(s)", len(scan.Conflicts))
	}
	for _, f := range scan.Fills {
		if f.OID != oid {
			continue
		}
		if f.Coin != symbol {
			return totals, false, fmt.Errorf("a fill of order %d names coin %q, not %q", oid, f.Coin, symbol)
		}
		size, px, fee, err := hlFillAmounts(f)
		if err != nil {
			return totals, false, err
		}
		if !f.Timed || f.TimeMs > scan.ThroughMs {
			return totals, false, fmt.Errorf("a fill of order %d carries a time outside the scanned window: %s", oid, hlReplyText(f.Raw["time"]))
		}
		totals.qty.Add(totals.qty, size)
		totals.notional.Add(totals.notional, new(big.Rat).Mul(size, px))
		totals.fee.Add(totals.fee, fee)
		totals.count++
	}
	halfLot := new(big.Rat).SetFrac(big.NewInt(1), new(big.Int).Mul(big.NewInt(2), pow10Big(lots)))
	gap := new(big.Rat).Sub(totals.qty, ev.executed)
	if new(big.Rat).Abs(gap).Cmp(halfLot) >= 0 {
		have, want := quoteDecimalText(totals.qty), quoteDecimalText(ev.executed)
		if gap.Sign() < 0 {
			return totals, false, fmt.Errorf("the fill history shows %s of the %s the order executed (fill index lag or a missing fill)", have, want)
		}
		return totals, false, fmt.Errorf("the fill history shows %s, more than the %s the order executed", have, want)
	}
	return totals, false, nil
}

func goHyperliquidExposure(sel hlReadSelection) ([]HLPosition, error) {
	op, cancel, err := beginHLReadOp(shutdownSideEffectCtx, sel, string(feedRestHLLimitExposure), true, hlStrictPositionReadTimeout)
	defer cancel()
	if err != nil {
		return nil, err
	}
	if err := op.hostPause(); err != nil {
		return nil, err
	}
	snap, err := readHyperliquidPositionsStrictFor(op.ctx, hlPositionTarget{Account: op.Account, Endpoint: op.Endpoint}, feedRestHLLimitExposure)
	if err != nil {
		return nil, op.failure(err)
	}
	return snap.Positions, nil
}
