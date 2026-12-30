package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"

	"trading-scheduler/internal/hlsign"
)

func sortedOIDs(set map[int64]bool) []int64 {
	out := make([]int64, 0, len(set))
	for oid := range set {
		out = append(out, oid)
	}
	slices.Sort(out)
	return out
}

func (op *hlOrderOp) resolveModifyOnBook(pre map[int64]bool, isBuy bool, size, trigger float64, oldOID int64) (int64, bool) {
	orders, err := op.frontendOpenOrders(op.coin)
	if err != nil {
		op.warnf("the open orders of %s are unreadable after the stop change: %v", op.coin, err)
		return 0, false
	}
	side := "A"
	if isBuy {
		side = "B"
	}
	for _, o := range orders {
		kind := strings.ToLower(o.OrderType)
		if !o.ReduceOnly || !o.IsTrigger || o.Side != side || !strings.Contains(kind, "stop") || strings.Contains(kind, "take") {
			continue
		}
		if math.Abs(o.Sz-size) > 1e-6 && math.Abs(o.Sz-size)/size > 1e-4 {
			continue
		}
		if math.Abs(o.TriggerPx-trigger) > trigger*1e-6 || (pre[o.OID] && o.OID != oldOID) {
			continue
		}
		return o.OID, true
	}
	return 0, false
}

func goHLUpdateStop(auth hlWriteAuth, symbol, side string, size, triggerPx float64, oldOID int64) (*HyperliquidStopLossUpdateResult, string) {
	res := &HyperliquidStopLossUpdateResult{Platform: "hyperliquid", Timestamp: hlOrderTimestamp()}
	fail := func(op *hlOrderOp, err error) (*HyperliquidStopLossUpdateResult, string) {
		res.Error = redactHLKeyLike(err.Error())
		return res, op.stderr()
	}
	side = strings.ToLower(side)
	if side != "long" && side != "short" {
		return fail(nil, fmt.Errorf("invalid side %q, expected long or short", side))
	}
	cancelOnly := !(size > 0)
	if cancelOnly {
		res.CancelOnly = true
		if oldOID <= 0 {
			return fail(nil, errors.New("size 0 is the cancel-only mode and needs the order id of the stop"))
		}
	} else if !finitePositive(triggerPx) || math.IsInf(size, 0) {
		return fail(nil, fmt.Errorf("the stop size %v or trigger %v is not a positive finite number", size, triggerPx))
	}
	op, err := beginHLOrderOp(auth, symbol, feedRestHLSignedStop, scriptTimeout)
	if err != nil {
		return fail(nil, err)
	}
	defer op.end()
	if cancelOnly {
		op.cancelOnlyStop(oldOID, res)
		return res, op.stderr()
	}
	asset, lot, err := op.assetAndLot()
	if err != nil {
		return fail(op, err)
	}
	cloid, err := newHyperliquidCloid()
	if err != nil {
		return fail(op, err)
	}
	trigger := hlRoundPerpsPrice(triggerPx, lot)
	order, err := hlStopOrder(asset, lot, size, trigger, side == "short", cloid)
	if err != nil {
		return fail(op, err)
	}
	res.StopLossTriggerPx = trigger
	var open map[int64]bool
	if oldOID > 0 {
		if open, err = op.openOrderOIDs(symbol); err != nil {
			res.OpenOrderCheckError = redactHLKeyLike(err.Error())
			op.warnf("the open orders of %s are unreadable: %v; the stop is not replaced", symbol, err)
			return res, op.stderr()
		}
		if open[oldOID] {
			op.modifyStop(oldOID, order, trigger, res)
			return res, op.stderr()
		}
		state, err := op.missingOrder(oldOID, nil)
		switch {
		case err != nil:
			res.OpenOrderCheckError = redactHLKeyLike(err.Error())
			res.StopLossError = "the old stop is not proven gone, so no stop was placed: " + res.OpenOrderCheckError
			op.warnf("%s", res.StopLossError)
			return res, op.stderr()
		case state == hlOldStopFilled:
			res.StopLossFilledExternally = true
			op.warnf("the stop-loss %d already filled on-chain; it is not placed again and the reconciler books the close", oldOID)
			return res, op.stderr()
		case state == hlOldStopLive:
			res.StopLossOldStillOpen = true
			res.StopLossError = fmt.Sprintf("the order status shows stop %d live but the open orders omit it, so no stop was placed", oldOID)
			op.warnf("%s", res.StopLossError)
			return res, op.stderr()
		}
	}
	op.finishStop(op.placeResolved(order, hlSendOptions{Reason: feedRestHLSignedStop}), order.Size, "place_stop_loss", res)
	if res.StopLossOutcomeUnknown && open != nil {
		res.PrePlaceOpenOIDs = sortedOIDs(open)
	}
	return res, op.stderr()
}

func (op *hlOrderOp) finishStop(placed hlPlacement, size float64, label string, res *HyperliquidStopLossUpdateResult) {
	switch {
	case placed.Resting:
		res.StopLossOID = placed.OID
	case placed.Filled:
		res.StopLossFilledImmediately, res.StopLossSize = true, size
		op.warnf("the stop-loss filled at submit (the price is already through %v)", res.StopLossTriggerPx)
	case placed.Class == hlSendUnknown:
		res.StopLossOutcomeUnknown = true
		res.StopLossError = label + " returned no usable status: " + placed.Detail
	default:
		res.StopLossError = label + ": " + placed.Detail
	}
	if res.StopLossError != "" {
		op.warnf("%s", res.StopLossError)
	}
}

func (op *hlOrderOp) modifyStop(oldOID int64, order hlsign.Order, trigger float64, res *HyperliquidStopLossUpdateResult) {
	res.StopLossOldStillOpen = true
	listed, err := op.frontendOpenOrders(op.coin)
	if err != nil {
		res.OpenOrderCheckError = redactHLKeyLike(err.Error())
		res.StopLossError = "open orders unreadable before modify: " + res.OpenOrderCheckError
		op.warnf("%s", res.StopLossError)
		return
	}
	open := make(map[int64]bool, len(listed))
	for _, o := range listed {
		open[o.OID] = true
	}
	reply := op.send(hlsign.Modify{OID: oldOID, Order: order}, hlSendOptions{Reason: feedRestHLSignedStop})
	placed := op.placement(reply, "order", "batchModify")
	if placed.Class == hlSendUnknown {
		if found, err := op.orderStatus(order.Cloid); err == nil && found.Known {
			switch hlVenueOrderState(found.Status) {
			case "live":
				placed = hlPlacement{Class: hlSendAcked, Resting: true, OID: found.OID}
			case "filled", "triggered":
				placed = hlPlacement{Class: hlSendAcked, Filled: true, OID: found.OID}
			}
		} else if oid, ok := op.resolveModifyOnBook(open, order.IsBuy, order.Size, trigger, oldOID); ok {
			placed = hlPlacement{Class: hlSendAcked, Resting: true, OID: oid}
		}
	}
	op.finishStop(placed, order.Size, "modify_stop_loss", res)
	if res.StopLossOutcomeUnknown {
		res.PrePlaceOpenOIDs = sortedOIDs(open)
	}
}

func (op *hlOrderOp) cancelOnlyStop(oid int64, res *HyperliquidStopLossUpdateResult) {
	if _, err := op.asset(); err != nil {
		res.Error = redactHLKeyLike(err.Error())
		return
	}
	open, err := op.openOrderOIDs(op.coin)
	if err != nil {
		res.OpenOrderCheckError = redactHLKeyLike(err.Error())
		res.Error = fmt.Sprintf("open orders unreadable, stop-loss OID=%d not verified: %s", oid, res.OpenOrderCheckError)
		op.warnf("%s", res.Error)
		return
	}
	if open[oid] {
		if class, detail := op.cancelOrder(oid, 0); class != hlSendAcked {
			res.CancelStopLossError = detail
			res.Error = fmt.Sprintf("cancel of stop-loss OID=%d failed: %s", oid, detail)
			op.warnf("%s", res.Error)
			return
		}
		res.CancelStopLossSucceeded = true
		return
	}
	state, err := op.missingOrder(oid, nil)
	switch {
	case err != nil:
		res.OpenOrderCheckError = redactHLKeyLike(err.Error())
		res.Error = fmt.Sprintf("stop-loss OID=%d is not proven gone: %s", oid, res.OpenOrderCheckError)
		op.warnf("%s", res.Error)
	case state == hlOldStopFilled:
		res.StopLossFilledExternally = true
		op.warnf("the stop-loss %d already filled on-chain; the reconciler books the close", oid)
	case state == hlOldStopLive:
		res.Error = fmt.Sprintf("the order status shows stop %d live but the open orders omit it", oid)
		op.warnf("%s", res.Error)
	default:
		res.StopLossNotOpen = true
	}
}

func hlFillHintOIDs(raw []byte) map[int64]bool {
	var rows []struct {
		OID    int64 `json:"oid"`
		Filled bool  `json:"filled"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &rows) != nil {
		return nil
	}
	out := map[int64]bool{}
	for _, r := range rows {
		if r.Filled {
			out[r.OID] = true
		}
	}
	return out
}

func hlStopTriggerLooser(side string, candidate, requested float64) bool {
	eps := math.Abs(requested) * 1e-9
	if side == "long" {
		return candidate < requested-eps
	}
	return candidate > requested+eps
}

func hlPreservedStopTrigger(side string, requested float64, preserve bool, lot int) float64 {
	rounded := hlRoundPerpsPrice(requested, lot)
	if finitePositive(rounded) && !(preserve && hlStopTriggerLooser(side, rounded, requested)) {
		return rounded
	}
	if !preserve || !finitePositive(requested) {
		return 0
	}
	tick := math.Pow10(-hlPerpsPriceDecimals(requested, lot))
	stepped := requested - tick
	if side == "long" {
		stepped = requested + tick
	}
	nudged := hlRoundPerpsPrice(stepped, lot)
	if !finitePositive(nudged) || hlStopTriggerLooser(side, nudged, requested) {
		return 0
	}
	return nudged
}

func hlNormalizedTiers(tiers []hlProtectionTier) []hlProtectionTier {
	var out []hlProtectionTier
	for _, t := range tiers {
		t.Fraction = min(max(t.Fraction, 0), 1)
		if t.Multiple > 0 && t.Fraction > 0 {
			out = append(out, t)
		}
	}
	slices.SortStableFunc(out, func(a, b hlProtectionTier) int {
		switch {
		case a.Multiple < b.Multiple:
			return -1
		case a.Multiple > b.Multiple:
			return 1
		}
		return 0
	})
	prev := 0.0
	for _, t := range out {
		if t.Fraction <= prev {
			return nil
		}
		prev = t.Fraction
	}
	if len(out) < 2 {
		return nil
	}
	out[len(out)-1].Fraction = 1
	return out
}

func hlTierSizes(size float64, tiers []hlProtectionTier, lot int) []float64 {
	out := make([]float64, len(tiers))
	total, placed, prev := hlFloorLotSize(size, lot), 0.0, 0.0
	for i, t := range tiers {
		if i == len(tiers)-1 {
			out[i] = max(total-placed, 0)
			break
		}
		out[i] = hlFloorLotSize(size*max(t.Fraction-prev, 0), lot)
		placed += out[i]
		prev = t.Fraction
	}
	return out
}

type hlProtectionSync struct {
	op      *hlOrderOp
	plan    hlProtectionPlan
	res     *HyperliquidProtectionSyncResult
	open    map[int64]bool
	filled  map[int64]bool
	asset   int
	lot     int
	closing bool
}

func hlProtectionPlanProblem(plan hlProtectionPlan) string {
	switch {
	case plan.StopLossATRMult > 0 && (plan.PreserveMovedStop || plan.StopLossTriggerPx != 0) && !finitePositive(plan.StopLossTriggerPx):
		return fmt.Sprintf("the stop trigger must be a positive finite price (got %v, preserve_moved_stop=%t); no stop was cancelled or placed", plan.StopLossTriggerPx, plan.PreserveMovedStop)
	case plan.Side != "long" && plan.Side != "short":
		return fmt.Sprintf("invalid side %q", plan.Side)
	case !finitePositive(plan.AvgCost) || !finitePositive(plan.EntryATR):
		return "the average cost and the entry ATR must be > 0"
	case !finitePositive(plan.Size) && len(plan.CancelTPOIDs) == 0:
		return "the size must be > 0"
	}
	return ""
}

func goHLSyncProtection(auth hlWriteAuth, plan hlProtectionPlan, hintsJSON []byte) (*HyperliquidProtectionSyncResult, string) {
	res := &HyperliquidProtectionSyncResult{Platform: "hyperliquid", Timestamp: hlOrderTimestamp()}
	fail := func(op *hlOrderOp, err error) (*HyperliquidProtectionSyncResult, string) {
		res.Error = redactHLKeyLike(err.Error())
		return res, op.stderr()
	}
	plan.Side = strings.ToLower(plan.Side)
	if msg := hlProtectionPlanProblem(plan); msg != "" {
		return fail(nil, errors.New(msg))
	}
	op, err := beginHLOrderOp(auth, plan.Symbol, feedRestHLSignedStop, scriptTimeout)
	if err != nil {
		return fail(nil, err)
	}
	defer op.end()
	s := &hlProtectionSync{op: op, plan: plan, res: res, filled: hlFillHintOIDs(hintsJSON), closing: plan.Side == "short"}
	if s.asset, s.lot, err = op.assetAndLot(); err != nil {
		return fail(op, err)
	}
	if s.open, err = op.openOrderOIDs(plan.Symbol); err != nil {
		s.open = nil
		res.OpenOrderCheckError = redactHLKeyLike(err.Error())
		op.warnf("the open orders of %s are unreadable: %v; only protection with no saved order id is placed", plan.Symbol, err)
	}
	tiers := hlNormalizedTiers(plan.Tiers)
	if err := op.reserve(s.plannedActions(tiers)...); err != nil {
		return fail(op, err)
	}
	s.cancelSurplus()
	if plan.StopLossATRMult > 0 {
		s.syncStop()
	}
	switch {
	case res.StopLossFilledImmediately:
		op.warnf("the take-profit orders of %s are skipped: the stop filled at submit, so the position is flat on-chain", plan.Symbol)
	case len(tiers) > 0:
		s.syncTiers(tiers)
	}
	return res, op.stderr()
}

func (s *hlProtectionSync) plannedActions(tiers []hlProtectionTier) []feedRestReason {
	cancels, places := 0, 0
	for _, oid := range s.plan.CancelTPOIDs {
		if s.open[oid] {
			cancels++
		}
	}
	add := func(oid int64, armed, force bool) {
		switch {
		case s.open[oid] && force:
			cancels++
			places++
		case !s.open[oid] && !armed:
			places++
		}
	}
	if s.plan.StopLossATRMult > 0 && s.plan.Size > 0 {
		add(s.plan.StopLossOID, false, s.plan.ForceSLReplace)
	}
	for i := range tiers {
		oid := int64(0)
		if i < len(s.plan.TPOIDs) {
			oid = s.plan.TPOIDs[i]
		}
		add(oid, oid <= 0 && hlFlagAt(s.plan.TPArmedTiers, i), hlFlagAt(s.plan.ForceTPReplace, i))
	}
	return append(repeatHLReason(feedRestHLSignedCancel, cancels), repeatHLReason(feedRestHLSignedStop, places)...)
}

func (s *hlProtectionSync) cancelSurplus() {
	for _, oid := range s.plan.CancelTPOIDs {
		if oid <= 0 {
			continue
		}
		if s.open == nil {
			s.res.TPCancelFailedOIDs = append(s.res.TPCancelFailedOIDs, oid)
			continue
		}
		if s.open[oid] {
			if class, detail := s.op.cancelOrder(oid, 0); class != hlSendAcked {
				s.res.TPCancelFailedOIDs = append(s.res.TPCancelFailedOIDs, oid)
				s.op.warnf("the cancel of surplus take-profit %d was not acknowledged: %s", oid, detail)
			}
			continue
		}
		state, err := s.op.missingOrder(oid, s.filled)
		switch {
		case err != nil || state == hlOldStopLive:
			s.res.TPCancelFailedOIDs = append(s.res.TPCancelFailedOIDs, oid)
			s.op.warnf("the surplus take-profit %d is not proven gone (error: %v)", oid, err)
		case state == hlOldStopFilled:
			s.res.TPCancelFilledOIDs = append(s.res.TPCancelFilledOIDs, oid)
			s.op.warnf("the surplus take-profit %d already filled on-chain; the reconciler books the close", oid)
		default:
			s.res.TPCancelNotOpenOIDs = append(s.res.TPCancelNotOpenOIDs, oid)
		}
	}
}

func (s *hlProtectionSync) stopTrigger() float64 {
	p := s.plan
	if p.PreserveMovedStop || p.StopLossTriggerPx != 0 {
		return hlPreservedStopTrigger(p.Side, p.StopLossTriggerPx, p.PreserveMovedStop, s.lot)
	}
	offset := float64(p.StopLossATRMult * p.EntryATR)
	if p.Side == "long" {
		return hlRoundPerpsPrice(p.AvgCost-offset, s.lot)
	}
	return hlRoundPerpsPrice(p.AvgCost+offset, s.lot)
}

func (s *hlProtectionSync) syncStop() {
	oid, res := s.plan.StopLossOID, s.res
	open := oid > 0 && s.open[oid]
	replace := s.plan.ForceSLReplace && s.plan.Size > 0
	trigger := s.stopTrigger()
	if open && !replace {
		res.StopLossOID = oid
		if !finitePositive(trigger) {
			res.StopLossError = fmt.Sprintf("the supplied stop trigger %v cannot be rounded to a venue price without loosening it; no stop was cancelled or placed", s.plan.StopLossTriggerPx)
		}
		return
	}
	var order hlsign.Order
	if s.plan.Size > 0 {
		var err error
		if order, err = s.stopOrder(trigger); err != nil {
			res.StopLossError = fmt.Sprintf("the stop trigger %v cannot be placed: %v; no stop was cancelled or placed", trigger, err)
			if open {
				res.CancelStopLossError = "the forced replace was refused before the cancel: " + res.StopLossError
			}
			return
		}
	}
	if open {
		class, detail := s.op.cancelOrder(oid, hlReadRequestTimeout)
		res.CancelStopLossSucceeded = class == hlSendAcked
		if class != hlSendAcked {
			res.StopLossError = "force replace cancel: " + detail
			res.CancelStopLossError = res.StopLossError
			return
		}
		s.placeStop(order, trigger)
		return
	}
	if oid > 0 {
		if s.open == nil {
			return
		}
		state, err := s.op.missingOrder(oid, s.filled)
		switch {
		case err != nil:
			res.StopLossError = "the old stop is not proven gone, so no stop was placed: " + redactHLKeyLike(err.Error())
			s.op.warnf("%s", res.StopLossError)
			return
		case state == hlOldStopFilled:
			res.StopLossFilledExternally = true
			s.op.warnf("the stop-loss %d already filled on-chain; it is not placed again and the reconciler books the close", oid)
			return
		case state == hlOldStopLive:
			res.StopLossOID = oid
			s.op.warnf("the order status shows stop %d live but the open orders omit it; it is kept", oid)
			return
		}
	}
	if s.plan.Size > 0 {
		s.placeStop(order, trigger)
	}
}

func (s *hlProtectionSync) stopOrder(trigger float64) (hlsign.Order, error) {
	cloid, err := newHyperliquidCloid()
	if err != nil {
		return hlsign.Order{}, err
	}
	return hlStopOrder(s.asset, s.lot, s.plan.Size, trigger, s.closing, cloid)
}

func (s *hlProtectionSync) placeStop(order hlsign.Order, trigger float64) {
	placed := s.op.placeResolved(order, hlSendOptions{Reason: feedRestHLSignedStop})
	switch {
	case placed.Resting:
		s.res.StopLossOID, s.res.StopLossTriggerPx = placed.OID, trigger
	case placed.Filled:
		s.res.StopLossFilledImmediately, s.res.StopLossTriggerPx, s.res.StopLossSize = true, trigger, order.Size
	case placed.Class == hlSendUnknown:
		s.res.StopLossOutcomeUnknown = true
		s.op.warnf("the stop placement on %s has an unknown outcome: %s", s.plan.Symbol, placed.Detail)
	default:
		s.res.StopLossError = "place_stop_loss: " + placed.Detail
	}
}

func hlFlagAt(flags []bool, i int) bool { return i < len(flags) && flags[i] }

func (s *hlProtectionSync) syncTiers(tiers []hlProtectionTier) {
	n, res := len(tiers), s.res
	size := hlFloorLotSize(s.plan.Size, s.lot)
	if size <= 0 {
		res.TPSizeSkipped = slices.Repeat([]bool{true}, n)
		return
	}
	sizes := hlTierSizes(size, tiers, s.lot)
	oids, pxs, errs := make([]int64, n), make([]float64, n), make([]string, n)
	copy(oids, s.plan.TPOIDs)
	external, immediate, skipped, unknown := make([]bool, n), make([]bool, n), make([]bool, n), make([]bool, n)
	for i, tier := range tiers {
		offset := float64(tier.Multiple * s.plan.EntryATR)
		if s.plan.Side == "long" {
			pxs[i] = hlRoundPerpsPrice(s.plan.AvgCost+offset, s.lot)
		} else {
			pxs[i] = hlRoundPerpsPrice(s.plan.AvgCost-offset, s.lot)
		}
		prev := oids[i]
		if sizes[i] <= 0 {
			skipped[i] = true
			continue
		}
		open, force := prev > 0 && s.open[prev], hlFlagAt(s.plan.ForceTPReplace, i)
		switch {
		case open && !force:
			continue
		case !open && prev <= 0 && hlFlagAt(s.plan.TPArmedTiers, i):
			oids[i] = 0
			continue
		case !open && prev > 0 && s.open == nil:
			continue
		}
		order, err := s.tierOrder(sizes[i], pxs[i])
		if err != nil {
			errs[i] = err.Error()
			continue
		}
		if open {
			if class, detail := s.op.cancelOrder(prev, hlReadRequestTimeout); class != hlSendAcked {
				errs[i] = "force replace cancel: " + detail
				continue
			}
		} else if prev > 0 {
			state, err := s.op.missingOrder(prev, s.filled)
			if err != nil {
				errs[i] = "the old take-profit is not proven gone, so none was placed: " + redactHLKeyLike(err.Error())
				continue
			}
			if state == hlOldStopLive {
				continue
			}
			if state == hlOldStopFilled {
				oids[i], external[i] = 0, true
				s.op.warnf("take-profit %d order %d already filled on-chain; the reconciler books the close", i+1, prev)
				continue
			}
		}
		placed := s.op.placeResolved(order, hlSendOptions{Reason: feedRestHLSignedStop})
		switch {
		case placed.Resting:
			oids[i] = placed.OID
		case placed.Filled:
			immediate[i] = true
		default:
			errs[i] = "place_take_profit_limit: " + placed.Detail
			unknown[i] = placed.Class == hlSendUnknown
		}
	}
	res.TPOIDs, res.TPPxs = oids, pxs
	if slices.ContainsFunc(errs, func(e string) bool { return e != "" }) {
		res.TPErrors = errs
	}
	for _, set := range []struct {
		from []bool
		to   *[]bool
	}{{external, &res.TPFilledExternally}, {immediate, &res.TPFilledImmediately}, {skipped, &res.TPSizeSkipped}, {unknown, &res.TPOutcomeUnknown}} {
		if slices.Contains(set.from, true) {
			*set.to = set.from
		}
	}
	res.TP1OID, res.TP1Px, res.TP1Error, res.TP1FilledExternally = oids[0], pxs[0], errs[0], external[0]
	res.TP2OID, res.TP2Px, res.TP2Error, res.TP2FilledExternally = oids[1], pxs[1], errs[1], external[1]
}

func (s *hlProtectionSync) tierOrder(size, px float64) (hlsign.Order, error) {
	size = hlFloorLotSize(size, s.lot)
	if !(size > 0) || !finitePositive(px) {
		return hlsign.Order{}, fmt.Errorf("the take-profit size %v or price %v is not usable", size, px)
	}
	cloid, err := newHyperliquidCloid()
	if err != nil {
		return hlsign.Order{}, err
	}
	return hlsign.Order{Asset: s.asset, IsBuy: s.closing, Px: px, Size: size, ReduceOnly: true, Tif: hlsign.TifGtc, Cloid: cloid}, nil
}
