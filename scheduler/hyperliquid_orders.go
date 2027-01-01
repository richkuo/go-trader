package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"trading-scheduler/internal/hlsign"
	"trading-scheduler/internal/ordersafety"
)

type hlOrderOp struct {
	hlReadOp
	auth       hlWriteAuth
	signer     *hlsign.Key
	mainnet    bool
	coin       string
	snapshot   *hlLotSnapshot
	permits    []*feedRequestPermit
	warnings   []string
	rejections []string
	moved      bool
	stop       context.CancelFunc
}

func (sel hlReadSelection) ordersInGo() bool {
	return sel.Mode == hlReadsGo && sel.Orders == hlReadsGo
}

func routeHLOrder(auth hlWriteAuth, script string) (hlWriteAuth, bool) {
	sel := auth.selection()
	auth.engine = &sel
	auth.sender = auth.sender.Fix(auth.orderEngine(script))
	return auth, auth.sender == ordersafety.EngineGo
}

func (a hlWriteAuth) orderEngine(script string) ordersafety.Engine {
	if !a.selection().ordersInGo() {
		return ordersafety.EnginePython
	}
	for _, candidate := range []string{a.script, strings.TrimSpace(script)} {
		if candidate != "" && candidate != hyperliquidLiveCloseScript && hlReadScriptCustom(candidate) {
			noteHLReadException(hlReadExceptionScript, candidate)
			return ordersafety.EnginePython
		}
	}
	if !hlReadAccountReady(hyperliquidCheckScript) {
		return ordersafety.EnginePython
	}
	return ordersafety.EngineGo
}

func beginHLOrderOp(auth hlWriteAuth, coin string, reason feedRestReason, timeout time.Duration) (*hlOrderOp, error) {
	sideEffectWG.Add(1)
	op := &hlOrderOp{auth: auth, coin: strings.TrimSpace(coin), mainnet: os.Getenv("HYPERLIQUID_TESTNET") != "1", stop: func() {}}
	fail := func(err error) (*hlOrderOp, error) {
		op.end()
		return nil, errors.New(redactHLKeyLike(err.Error()))
	}
	read, cancel, err := beginHLReadOp(shutdownSideEffectCtx, auth.selection(), string(reason), true, timeout)
	op.hlReadOp, op.stop = read, cancel
	if err != nil {
		return fail(err)
	}
	secret := os.Getenv("HYPERLIQUID_SECRET_KEY")
	if strings.TrimSpace(secret) == "" {
		return fail(errors.New("HYPERLIQUID_SECRET_KEY is not set"))
	}
	if op.signer, err = hlsign.ParseKey(secret); err != nil {
		return fail(errors.New("HYPERLIQUID_SECRET_KEY is not a valid private key"))
	}
	return op, nil
}

func (op *hlOrderOp) end() {
	for _, p := range op.permits {
		p.closeOpen()
	}
	op.permits = nil
	op.stop()
	if op.signer != nil {
		op.signer.Clear()
	}
	sideEffectWG.Done()
	for _, text := range op.rejections {
		if isHLAgentMissingRejection(text) {
			observeHLAgentScriptOutput([]byte(text), nil)
			break
		}
	}
}

func (op *hlOrderOp) remaining() time.Duration {
	deadline, ok := op.ctx.Deadline()
	if !ok {
		return op.timeout
	}
	return time.Until(deadline)
}

func (op *hlOrderOp) warnf(format string, args ...any) {
	op.warnings = append(op.warnings, "[WARN] "+redactHLKeyLike(fmt.Sprintf(format, args...)))
}

func (op *hlOrderOp) stderr() string {
	if op == nil || len(op.warnings) == 0 {
		return ""
	}
	return strings.Join(op.warnings, "\n") + "\n"
}

func (op *hlOrderOp) withReason(reason feedRestReason) hlReadOp {
	read := op.hlReadOp
	read.Reason = string(reason)
	read.ctx = withFeedInput(withFeedReason(read.ctx, read.Reason), read.Reason)
	return read
}

func (op *hlOrderOp) reserve(reasons ...feedRestReason) error {
	for _, reason := range reasons {
		permit, err := op.acquirePermit(reason)
		if err != nil {
			return op.failure(err)
		}
		op.permits = append(op.permits, permit)
	}
	return nil
}

func (op *hlOrderOp) acquirePermit(reason feedRestReason) (*feedRequestPermit, error) {
	permit, err := feedBudgetAcquireBounded(op.withReason(reason).ctx, op.Endpoint, hlExchangeWeightType, 0)
	if err == nil && permit == nil {
		err = errHLReadBudgetNotReady
	}
	return permit, err
}

func (op *hlOrderOp) takePermit(reason feedRestReason) (*feedRequestPermit, error) {
	for i, p := range op.permits {
		if p.reason == string(reason) {
			op.permits = append(op.permits[:i:i], op.permits[i+1:]...)
			return p, nil
		}
	}
	return op.acquirePermit(reason)
}

func (op *hlOrderOp) cancelReason() feedRestReason {
	if op.Reason == string(feedRestHLSignedEntry) {
		return feedRestHLSignedEntry
	}
	return feedRestHLSignedCancel
}

func repeatHLReason(reason feedRestReason, n int) []feedRestReason {
	out := make([]feedRestReason, 0, max(n, 0))
	for range max(n, 0) {
		out = append(out, reason)
	}
	return out
}

func (op *hlOrderOp) metadata() (*hlLotSnapshot, error) {
	if op.snapshot != nil {
		return op.snapshot, nil
	}
	snap, err := op.lots(op.coin)
	if err != nil {
		return nil, fmt.Errorf("the asset metadata of %s is unavailable: %w", op.coin, err)
	}
	op.snapshot = snap
	return snap, nil
}

func (op *hlOrderOp) asset() (int, error) {
	snap, err := op.metadata()
	if err != nil {
		return 0, err
	}
	return snap.assetIndex(op.coin)
}

func (op *hlOrderOp) assetAndLot() (asset, decimals int, err error) {
	if asset, err = op.asset(); err != nil {
		return 0, 0, err
	}
	decimals, err = op.snapshot.lotDecimals(op.coin)
	return asset, decimals, err
}

func (op *hlOrderOp) midPrice() (float64, error) {
	var mid float64
	err := op.post("allMids", map[string]any{}, 0, func(reply any) (int, error) {
		mids, ok := reply.(map[string]any)
		if !ok {
			return 0, fmt.Errorf("allMids returned no object: %s", hlReplyText(reply))
		}
		px, err := hlFloatNumber(mids[op.coin], "mid price of "+op.coin)
		if err != nil {
			return 0, err
		}
		if !(px > 0) {
			return 0, fmt.Errorf("no usable mid price for %s", op.coin)
		}
		mid = px
		return 0, nil
	})
	return mid, err
}

func (op *hlOrderOp) position() (HLPosition, bool, error) {
	snap, err := readHyperliquidPositionsStrictFor(op.ctx, hlPositionTarget{Account: op.Account, Endpoint: op.Endpoint}, feedRestReason(op.Reason))
	if err != nil {
		return HLPosition{}, false, op.failure(err)
	}
	for _, p := range snap.Positions {
		if p.Coin == op.coin && p.Size != 0 {
			return p, true, nil
		}
	}
	return HLPosition{}, false, nil
}

func hlRoundDecimals(x float64, decimals int) float64 {
	out, _ := strconv.ParseFloat(strconv.FormatFloat(x, 'f', max(decimals, 0), 64), 64)
	return out
}

func hlPerpsPriceDecimals(px float64, szDecimals int) int {
	return min(max(0, 6-szDecimals), max(0, 4-floorLog10(math.Abs(px))))
}

func hlRoundPerpsPrice(px float64, szDecimals int) float64 {
	if !(px > 0) {
		return px
	}
	return hlRoundDecimals(px, hlPerpsPriceDecimals(px, szDecimals))
}

func hlMarketPrice(mid float64, isBuy bool, slippage float64, szDecimals int) (float64, error) {
	if szDecimals > 6 {
		return 0, fmt.Errorf("the lot precision %d leaves no price decimals", szDecimals)
	}
	factor := 1 - slippage
	if isBuy {
		factor = 1 + slippage
	}
	significant, err := strconv.ParseFloat(strconv.FormatFloat(mid*factor, 'g', 5, 64), 64)
	if err != nil {
		return 0, err
	}
	px := hlRoundDecimals(significant, 6-szDecimals)
	if !finitePositive(px) {
		return 0, fmt.Errorf("the mid price %v gives no usable order price", mid)
	}
	return px, nil
}

func hlSizedClosePrice(mid float64, isBuy bool, szDecimals int) (float64, error) {
	factor := 0.99
	if isBuy {
		factor = 1.01
	}
	px := hlRoundPerpsPrice(mid*factor, szDecimals)
	if !finitePositive(px) {
		return 0, fmt.Errorf("the mid price %v gives no usable order price", mid)
	}
	return px, nil
}

const hlStopLimitSlippage = 0.05

func hlStopOrder(asset, szDecimals int, size, triggerPx float64, isBuy bool, cloid string) (hlsign.Order, error) {
	size = hlFloorLotSize(size, szDecimals)
	if size <= 0 {
		return hlsign.Order{}, fmt.Errorf("the stop size floors to zero (sz_decimals=%d)", szDecimals)
	}
	if !finitePositive(triggerPx) {
		return hlsign.Order{}, fmt.Errorf("the stop trigger must be > 0, got %v", triggerPx)
	}
	factor := 1 - hlStopLimitSlippage
	if isBuy {
		factor = 1 + hlStopLimitSlippage
	}
	limit, trigger := hlRoundPerpsPrice(triggerPx*factor, szDecimals), hlRoundPerpsPrice(triggerPx, szDecimals)
	if !finitePositive(limit) || !finitePositive(trigger) {
		return hlsign.Order{}, fmt.Errorf("the stop trigger %v rounds to zero", triggerPx)
	}
	return hlsign.Order{Asset: asset, IsBuy: isBuy, Px: limit, Size: size, ReduceOnly: true, Cloid: cloid,
		Trigger: &hlsign.Trigger{Px: trigger, IsMarket: true, Tpsl: "sl"}}, nil
}

const (
	hlFeeLookupTries  = 4
	hlFeeLookupLead   = 10 * time.Second
	hlStopFillHistory = 7 * 24 * time.Hour
)

var hlFeeLookupDelay = 500 * time.Millisecond

type hlOrderFills struct {
	Qty      float64
	Notional float64
	Fee      float64
}

func (f hlOrderFills) avgPx() float64 {
	if !(f.Qty > 0) {
		return 0
	}
	return f.Notional / f.Qty
}

func (op *hlOrderOp) lookupFee(oid, sinceMs int64) (float64, bool) {
	fills, ok := op.lookupOrderFills(oid, sinceMs, 0)
	return fills.Fee, ok
}

func (op *hlOrderOp) lookupOrderFills(oid, sinceMs int64, want float64) (hlOrderFills, bool) {
	read := op.withReason(feedRestHLFeeLookup)
	var best hlOrderFills
	seen := false
	for try := 1; ; try++ {
		fills, err := read.userFills(sinceMs, nil)
		if err == nil {
			total, matched := hlOrderFills{}, false
			for _, f := range fills {
				if f.OID != oid {
					continue
				}
				size, px, fee, ferr := hlFillFloats(f)
				if ferr != nil {
					op.warnf("the fill history returned malformed fill data for order %d: %v", oid, ferr)
					return hlOrderFills{}, false
				}
				total.Qty, total.Notional, total.Fee, matched = total.Qty+size, total.Notional+float64(size*px), total.Fee+fee, true
			}
			if matched {
				if best, seen = total, true; total.Qty >= want-hlStopSizeTolerance(want) {
					return best, true
				}
			}
		} else if feedRateLimitErr(err) || errors.Is(err, errFeedBudgetExhausted) {
			op.warnf("the fill fee lookup of order %d is not repeated: %v", oid, err)
			return best, seen
		}
		if try == hlFeeLookupTries || op.remaining() < hlExchangeMinTimeout {
			if seen {
				op.warnf("the fill history shows %v of the %v expected for order %d", best.Qty, want, oid)
			} else {
				op.warnf("the fill fee lookup found no fill of order %d (last error: %v)", oid, err)
			}
			return best, seen
		}
		select {
		case <-op.ctx.Done():
			op.warnf("the fill fee lookup of order %d ended: %v", oid, op.failure(op.ctx.Err()))
			return best, seen
		case <-time.After(hlFeeLookupDelay):
		}
	}
}

type hlOldStopState uint8

const (
	hlOldStopGone hlOldStopState = iota
	hlOldStopFilled
	hlOldStopLive
)

func (op *hlOrderOp) missingOrder(oid int64, filled map[int64]bool) (hlOldStopState, error) {
	if filled[oid] {
		return hlOldStopFilled, nil
	}
	reply, err := op.orderStatus(oid)
	if err != nil {
		return hlOldStopGone, fmt.Errorf("order %d is not in the open orders and its status is unreadable: %w", oid, err)
	}
	if !reply.Known {
		return op.missingOrderFills(oid)
	}
	if reply.Coin != op.coin {
		return hlOldStopGone, fmt.Errorf("order %d belongs to %s, not to %s", oid, reply.Coin, op.coin)
	}
	switch hlVenueOrderState(reply.Status) {
	case "live":
		return hlOldStopLive, nil
	case "filled", "triggered":
		return hlOldStopFilled, nil
	case "cancelled", "rejected":
		_, executed, err := hlLimitExecution(reply, op.coin, "cancelled")
		if err != nil {
			return hlOldStopGone, fmt.Errorf("order %d ended as %s with unusable sizes: %w", oid, reply.Status, err)
		}
		if executed.Sign() > 0 {
			return hlOldStopFilled, nil
		}
		return hlOldStopGone, nil
	}
	return hlOldStopGone, fmt.Errorf("order %d has the unfamiliar state %q", oid, reply.Status)
}

func (op *hlOrderOp) missingOrderFills(oid int64) (hlOldStopState, error) {
	fills, err := op.userFills(time.Now().Add(-hlStopFillHistory).UnixMilli(), nil)
	if err != nil {
		return hlOldStopGone, fmt.Errorf("the venue does not know order %d and the fill history is unreadable: %w", oid, err)
	}
	for _, f := range fills {
		if f.OID == oid {
			return hlOldStopFilled, nil
		}
	}
	if len(fills) >= hlFillsMinPage {
		return hlOldStopGone, fmt.Errorf("the venue does not know order %d and its fill history is longer than one page", oid)
	}
	return hlOldStopGone, nil
}
