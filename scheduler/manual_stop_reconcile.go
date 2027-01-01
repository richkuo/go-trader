package main

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"time"
)

type stopFindingKind string

const (
	stopFindingWait      stopFindingKind = "wait"
	stopFindingResting   stopFindingKind = "resting"
	stopFindingTriggered stopFindingKind = "triggered"
	stopFindingFilled    stopFindingKind = "filled"
	stopFindingEnded     stopFindingKind = "ended"
)

type stopFinding struct {
	Kind      stopFindingKind
	Code      string
	Reason    string
	OrderID   int64
	TriggerPx float64
	FillQty   float64
	FillAvgPx float64
	FillFee   float64
	FullFill  bool
}

func (f stopFinding) verdict() manualStopVerdict {
	return manualStopVerdict{OrderID: f.OrderID, TriggerPx: f.TriggerPx, FillQty: f.FillQty, FillAvgPx: f.FillAvgPx, FillFee: f.FillFee}
}

const stopHoldQueryInterval = time.Minute

var (
	stopHoldLastQuery sync.Map
	stopHoldAlerted   sync.Map
	stopHoldNoticeMu  sync.Mutex
	stopHoldNotices   []string
)

func stopHoldKey(strategyID string, pos *Position) string {
	return strategyID + "|" + pos.Symbol + "|" + pos.TradePositionID
}

func stopHoldLabel(o *manualStopOverride) string {
	if o == nil || o.StopCloid == "" {
		return "no client order id"
	}
	return "client order " + o.StopCloid
}

func noteStopHoldClosed(strategyID string, pos *Position) {
	if stopOverrideHold(pos) != stopHoldUnresolved {
		return
	}
	msg := fmt.Sprintf("CRITICAL: [%s] %s: the position closed while its percent stop (%s) was still unresolved: %s. The stop may still rest on Hyperliquid. Check the open orders and cancel it there.",
		strategyID, pos.Symbol, stopHoldLabel(pos.StopOverride), stopDetailText(pos.StopOverride.HoldReason))
	fmt.Println("[stop-hold] " + msg)
	stopHoldNoticeMu.Lock()
	stopHoldNotices = append(stopHoldNotices, msg)
	stopHoldNoticeMu.Unlock()
}

func sendStopHoldNotices(notifier *MultiNotifier) {
	stopHoldNoticeMu.Lock()
	out := stopHoldNotices
	stopHoldNotices = nil
	stopHoldNoticeMu.Unlock()
	for _, msg := range out {
		notifyCloseRearm(notifier, msg)
	}
}

func stopHoldStartupLines(state *AppState) []string {
	if state == nil {
		return nil
	}
	var lines []string
	for id, s := range state.Strategies {
		if s == nil {
			continue
		}
		for symbol, pos := range s.Positions {
			if pos == nil || pos.Quantity <= 0 || stopOverrideHold(pos) == "" {
				continue
			}
			lines = append(lines, fmt.Sprintf("[stop-hold] %s %s: percent stop is %s (%s): %s", id, symbol, pos.StopOverride.Hold, stopHoldLabel(pos.StopOverride), stopDetailText(pos.StopOverride.HoldReason)))
		}
	}
	sort.Strings(lines)
	return lines
}

func findManualStop(script, symbol string, o *manualStopOverride, now time.Time) stopFinding {
	wait := func(code, format string, args ...any) stopFinding {
		return stopFinding{Kind: stopFindingWait, Code: code, Reason: stopDetailText(fmt.Sprintf(format, args...))}
	}
	since := o.SubmittedAtMs - entryRecoveryFillLookback.Milliseconds()
	until := max(o.StopDeadlineMs, o.SubmittedAtMs) + entryRecoveryGrace.Milliseconds()
	res, _, err := runHyperliquidRecoverEntryFn(script, symbol, o.EntryCloid, o.StopCloid, since, until)
	switch {
	case err != nil:
		return wait("query", "the venue lookup failed: %v", err)
	case res == nil || res.Stop == nil:
		return wait("query", "the venue lookup returned no evidence for the stop")
	case res.Account != o.AccountKey:
		return wait("account", "the configured account differs from the account that sent the stop")
	}
	s := res.Stop
	if !s.Found {
		if o.StopDeadlineMs <= 0 || now.UnixMilli() <= until {
			return wait("deadline", "the venue does not show the stop yet, and its send deadline has not passed")
		}
		if why := entryOrderAbsent(s, "stop order", since, until); why != "" {
			return wait("coverage", "%s", why)
		}
		return stopFinding{Kind: stopFindingEnded, Code: "absent", Reason: "the venue never accepted the stop: no order or fill carries its client id after its deadline"}
	}
	oid, err := parseInt64(s.OrderID)
	if err != nil || oid <= 0 {
		return wait("order", "the venue names no usable order id for the stop")
	}
	wantSide := "sell"
	if o.Side == "short" {
		wantSide = "buy"
	}
	if (s.Side != "" && s.Side != wantSide) || math.Abs(s.OrigSz-o.RequestedSize) > hlStopSizeTolerance(o.RequestedSize) || !liveATRStopTriggerMatches(s.TriggerPx, o.RequestedTriggerPx) {
		return wait("mismatch", "order %d carries the stop's client id, but its side, size or trigger differs (%s %v at %v)", oid, s.Side, s.OrigSz, s.TriggerPx)
	}
	found := stopFinding{OrderID: oid, TriggerPx: s.TriggerPx}
	executed := s.ExecutedSz > 0 || s.FillQty > 0
	state := hlVenueOrderState(s.Status)
	switch {
	case state == "live" && !executed:
		found.Kind = stopFindingResting
		return found
	case state == "triggered":
		found.Kind, found.Code, found.Reason = stopFindingTriggered, "triggered", fmt.Sprintf("stop order %d has triggered, and its fill is not proven yet", oid)
		return found
	case !s.Terminal || state == "unknown":
		w := wait("open", "stop order %d is still %s", oid, s.Status)
		w.OrderID = oid
		return w
	case !executed:
		if c := s.Coverage; c != nil && (c.MatchedCount != 0 || c.MatchedQty != 0 || c.QueryError != "") {
			return wait("coverage", "stop order %d ended %s with no execution, but the fill history does not confirm it %s", oid, s.Status, c.QueryError)
		}
		found.Kind, found.Code, found.Reason = stopFindingEnded, "ended", fmt.Sprintf("stop order %d ended %s with no execution", oid, stopDetailText(s.Status))
		return found
	case !s.FillsComplete || !finitePositive(s.FillQty) || !finitePositive(s.FillAvgPx) || math.IsNaN(s.FillFee) || math.IsInf(s.FillFee, 0) || s.FillQty > s.OrigSz+hlStopSizeTolerance(s.OrigSz):
		w := wait("fills", "stop order %d executed %v, but its fill history (%v) does not cover it", oid, s.ExecutedSz, s.FillQty)
		w.OrderID = oid
		return w
	}
	found.Kind, found.FillQty, found.FillAvgPx, found.FillFee = stopFindingFilled, s.FillQty, s.FillAvgPx, s.FillFee
	found.FullFill = s.FillQty >= o.RequestedSize-hlStopSizeTolerance(o.RequestedSize)
	return found
}

func bookStopOverrideFill(s *StrategyState, symbol string, logger *StrategyLogger) bool {
	pos := s.Positions[symbol]
	if pos == nil || pos.Quantity <= 0 || pos.StopOverride == nil {
		return false
	}
	o := pos.StopOverride
	oid := stopFillOrderID(o)
	if oid == "" || !finitePositive(o.FillQty) || !finitePositive(o.FillAvgPx) {
		return false
	}
	qty, notional, fee := o.FillQty, o.FillQty*o.FillAvgPx, o.FillFee
	first := true
	for i := range s.TradeHistory {
		t := &s.TradeHistory[i]
		if t.PositionID != pos.TradePositionID || !t.IsClose || (t.ExchangeOrderID != oid && !tradeHasModelOnlySliceOID(t, oid)) {
			continue
		}
		first = false
		qty, notional, fee = qty-t.Quantity, notional-t.Quantity*t.Price, fee-t.ExchangeFee
	}
	if qty <= hlStopSizeTolerance(o.FillQty) {
		return false
	}
	px := notional / qty
	if !finitePositive(px) || math.Abs(px-o.FillAvgPx) > 0.05*o.FillAvgPx {
		px = o.FillAvgPx
	}
	if first && qty >= pos.Quantity-hlStopSizeTolerance(pos.Quantity) {
		return recordPerpsStopLossCloseWithFillFee(s, symbol, px, fee, true, oid, "stop_loss_immediate", logger)
	}
	return bookPerpsPartialCloseWithFillFee(s, symbol, qty, px, fee, true, oid, "stop_loss_immediate", stopLossCloseDetailsPrefix("stop_loss_immediate"), "SL partial close reconciled", logger)
}

func bindManualStopOverride(pos *Position, a PendingManualAction) string {
	o := a.StopOverride
	if o == nil {
		return ""
	}
	why := ""
	switch {
	case o.unreadable():
		why = o.HoldReason
	case o.Symbol != a.Symbol || o.Side != a.Side:
		why = fmt.Sprintf("the percent stop record names %s %s, but the queued open is %s %s", o.Side, o.Symbol, a.Side, a.Symbol)
	case o.EntryOrderID != a.ExchangeOrderID:
		why = "the percent stop record names a different entry order than the queued open"
	case o.AccountKey != hyperliquidEntryAccountKey():
		why = "the percent stop was sent from a different Hyperliquid account than the configured one"
	}
	if why == "" {
		pos.StopOverride = o.with(func(next *manualStopOverride) { next.PositionID = pos.TradePositionID })
		return ""
	}
	pos.StopOverride = o.held(stopHoldUnresolved, why)
	return fmt.Sprintf("CRITICAL: [%s] %s: %s. The position is booked at its full size, no stop fill is booked, and no stop is placed. Check the position and its orders on Hyperliquid, then set the stop with `go-trader manual-update-sl %s --trigger <price>` or close the position.",
		a.StrategyID, a.Symbol, why, a.StrategyID)
}

func applyStopFinding(s *StrategyState, pos *Position, f stopFinding, logger *StrategyLogger) (alert string) {
	o := pos.StopOverride
	label := fmt.Sprintf("[%s] %s: the percent stop (%s)", s.ID, pos.Symbol, stopHoldLabel(o))
	repair := fmt.Sprintf("No stop is placed automatically. Set one with `go-trader manual-update-sl %s --trigger <price>` or close the position.", s.ID)
	refuse := func(reason string) {
		pos.StopOverride = o.held(stopHoldRefused, reason)
		pos.StopLossOID, pos.StopLossTriggerPx = 0, 0
	}
	switch f.Kind {
	case stopFindingResting:
		pos.StopLossOID, pos.StopLossTriggerPx = f.OrderID, f.TriggerPx
		pos.StopOverride = o.adopted(f.OrderID, f.TriggerPx)
		return fmt.Sprintf("**HL STOP FOUND** %s rests as order %d at $%.4f. The book tracks it now.", label, f.OrderID, f.TriggerPx)
	case stopFindingEnded:
		if o.FillQty > 0 {
			refuse(fmt.Sprintf("the stop filled %v, and the rest of it ended: %s", o.FillQty, f.Reason))
		} else {
			refuse(f.Reason)
		}
		return fmt.Sprintf("CRITICAL: %s does not protect the position: %s. %s", label, pos.StopOverride.HoldReason, repair)
	case stopFindingFilled:
		o = o.proveFill(f.verdict()).held("", "")
		pos.StopOverride = o
		pos.StopLossOID, pos.StopLossTriggerPx = 0, 0
		bookStopOverrideFill(s, pos.Symbol, logger)
		if s.Positions[pos.Symbol] != pos || pos.Quantity <= 0 {
			return fmt.Sprintf("**HL STOP FILLED** %s filled %v at $%.4f in order %d. The position is closed in the book.", label, f.FillQty, f.FillAvgPx, f.OrderID)
		}
		refuse(fmt.Sprintf("stop order %d filled %v and ended", f.OrderID, f.FillQty))
		return fmt.Sprintf("CRITICAL: %s filled %v at $%.4f in order %d and ended. The other %v units have no stop. %s", label, f.FillQty, f.FillAvgPx, f.OrderID, pos.Quantity, repair)
	}
	next := o.held(stopHoldUnresolved, f.Reason)
	if f.OrderID > 0 {
		next.StopOrderID = f.OrderID
		if o.FillQty <= 0 {
			pos.StopLossOID, pos.StopLossTriggerPx = f.OrderID, o.RequestedTriggerPx
		}
	}
	pos.StopOverride = next
	return fmt.Sprintf("CRITICAL: %s is unresolved: %s. No second stop is placed. The scheduler checks again each minute; closes and take-profits continue.", label, f.Reason)
}

type stopHoldLane struct {
	cfg      *Config
	state    *AppState
	store    *StateStore
	mu       *sync.RWMutex
	notifier *MultiNotifier
	logMgr   *LogManager
}

func (l stopHoldLane) run(now time.Time) {
	sendStopHoldNotices(l.notifier)
	if l.cfg == nil || l.state == nil || l.store == nil {
		return
	}
	for _, sc := range l.cfg.Strategies {
		if sc.Type == "manual" && hyperliquidIsLive(sc.Args) {
			l.resolve(sc, sc.Symbol, now, false)
		}
	}
	sendStopHoldNotices(l.notifier)
}

func (l stopHoldLane) finish() {
	sendStopHoldNotices(l.notifier)
	if l.cfg == nil || l.state == nil || l.store == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, sc := range l.cfg.Strategies {
		s := l.state.Strategies[sc.ID]
		if sc.Type != "manual" || s == nil || s.Positions[sc.Symbol] == nil || s.Positions[sc.Symbol].StopOverride == nil {
			continue
		}
		if db, err := l.store.dbForStrategy(sc.ID); err == nil {
			stampOpenTradeStopOverride(s, db, s.Positions[sc.Symbol])
		}
	}
}

func (l stopHoldLane) resolve(sc StrategyConfig, symbol string, now time.Time, force bool) {
	l.mu.RLock()
	s := l.state.Strategies[sc.ID]
	var pos *Position
	var o *manualStopOverride
	if s != nil {
		pos = s.Positions[symbol]
	}
	provable, key, holdReason := false, "", ""
	if stopOverrideHold(pos) == stopHoldUnresolved && pos.Quantity > 0 {
		o, provable, key, holdReason = pos.StopOverride, pos.StopOverride.provable(pos), stopHoldKey(sc.ID, pos), pos.StopOverride.HoldReason
	}
	l.mu.RUnlock()
	if o == nil {
		l.recoverMissing(sc, symbol, now)
		return
	}
	if !provable {
		l.alertOnce(key+"|unprovable", fmt.Sprintf("CRITICAL: [%s] %s: the percent stop (%s) cannot be looked up: %s. No stop is placed automatically. Check the open orders on Hyperliquid, then set the stop with `go-trader manual-update-sl %s --trigger <price>` or close the position.",
			sc.ID, symbol, stopHoldLabel(o), stopDetailText(holdReason), sc.ID))
		return
	}
	if last, ok := stopHoldLastQuery.Load(key); ok && !force && now.Sub(last.(time.Time)) < stopHoldQueryInterval {
		return
	}
	stopHoldLastQuery.Store(key, now)
	finding := findManualStop(sc.Script, symbol, o, tradingNow())
	db, err := l.store.dbForStrategy(sc.ID)
	if err != nil {
		return
	}
	release, err := acquireManualActionFileLockWithWait(db.path, hlSendIntentLockWait)
	if err != nil {
		return
	}
	defer release()
	if pending, err := pendingManualActionExists(l.store, sc.ID, symbol, "open", "add", "close", "update-sl", "cancel-sl"); err != nil || pending {
		return
	}
	logger := entryRecoveryLogger(l.logMgr, sc.ID)
	defer logger.Close()
	l.mu.Lock()
	if l.state.Strategies[sc.ID] != s || s.Positions[symbol] != pos || pos.StopOverride != o {
		l.mu.Unlock()
		return
	}
	before := len(s.TradeHistory)
	oldOID, oldTrigger := pos.StopLossOID, pos.StopLossTriggerPx
	endDefer := deferHLTradePersist(s)
	alert := applyStopFinding(s, pos, finding, logger)
	endDefer()
	trades := len(s.TradeHistory) - before
	var saveErr error
	if *pos.StopOverride != *o || pos.StopLossOID != oldOID || pos.StopLossTriggerPx != oldTrigger || trades > 0 {
		if saveErr = l.store.SaveStrategyBook(s); saveErr == nil {
			stampOpenTradeStopOverride(s, db, pos)
		}
	}
	l.mu.Unlock()
	if saveErr != nil {
		l.alertOnce(key+"|save", fmt.Sprintf("CRITICAL: [%s] %s: the resolved percent stop is in memory, but the save failed: %s. It retries with the next save.", sc.ID, symbol, stopDetailText(saveErr.Error())))
	}
	l.alertOnce(key+"|"+string(finding.Kind)+"|"+finding.Code, alert)
	sendTradeAlerts(sc, s, trades, l.mu, l.notifier, l.cfg.Regime)
}

func (l stopHoldLane) recoverMissing(sc StrategyConfig, symbol string, now time.Time) {
	l.mu.RLock()
	s := l.state.Strategies[sc.ID]
	var pos *Position
	if s != nil {
		pos = s.Positions[symbol]
	}
	key, oid, side := "", int64(0), ""
	if pos != nil && pos.Quantity > 0 && pos.StopOverride != nil {
		key, oid, side = stopHoldKey(sc.ID, pos), pos.StopLossOID, pos.Side
	}
	held := stopOverrideHold(pos) != ""
	l.mu.RUnlock()
	raw, flagged := missingPercentStops.Load(key)
	if key == "" || !flagged {
		return
	}
	missing := raw.(missingPercentStop)
	if held || oid <= 0 || missing.OID != oid {
		missingPercentStops.Delete(key)
		return
	}
	if hlStopPlaceUnread(symbol, oid) {
		return
	}
	if last, ok := stopHoldLastQuery.Load(key); ok && now.Sub(last.(time.Time)) < stopHoldQueryInterval {
		return
	}
	db, err := l.store.liveFile()
	if err != nil {
		return
	}
	release, err := acquireManualActionFileLockWithWait(db.path, hlSendIntentLockWait)
	if err != nil {
		return
	}
	defer release()
	if queued, err := manualActionQueuedOnSymbol(db, symbol); err != nil || queued {
		return
	}
	stopHoldLastQuery.Store(key, now)
	label := fmt.Sprintf("[%s] %s: percent stop order %d", sc.ID, symbol, oid)
	state, detail := findMissingStop(sc.Script, symbol, oid)
	if state == missingStopGone {
		if extra := l.untrackedStops(sc.Script, symbol, side); extra != "" {
			state, detail = missingStopUnproven, detail+", and "+extra
		}
	}
	switch state {
	case missingStopLive:
		missingPercentStops.Delete(key)
		return
	case missingStopFilled:
		missing.Checks++
		missingPercentStops.Store(key, missing)
		fmt.Printf("[stop-hold] %s left the open orders: %s. It is not placed again; the account sync books the fill.\n", label, detail)
		if missing.Checks >= missingStopAlertChecks {
			markHLProtectionSyncStopFilled(sc.ID, symbol, oid)
		}
		if missing.Checks >= 2*missingStopAlertChecks {
			l.alertOnce(fmt.Sprintf("%s|filled|%d", key, oid), fmt.Sprintf("CRITICAL: %s ended on the exchange: %s. The account sync did not book that fill yet, so no new stop is placed. Check the position on Hyperliquid, then set the stop with `go-trader manual-update-sl %s --trigger <price>` or close the position.",
				label, detail, sc.ID))
		}
		return
	case missingStopUnproven:
		missing.Checks++
		missingPercentStops.Store(key, missing)
		if missing.Checks >= missingStopAlertChecks {
			l.alertOnce(fmt.Sprintf("%s|missing|%d", key, oid), fmt.Sprintf("CRITICAL: %s is not in the open orders, and no new stop is placed: %s. The position may have no stop. The scheduler checks again each minute. Check the open orders on Hyperliquid and cancel any stop that the book does not name, then set the stop with `go-trader manual-update-sl %s --trigger <price>` or close the position.",
				label, detail, sc.ID))
		}
		return
	}
	l.mu.Lock()
	if l.state.Strategies[sc.ID] != s || s.Positions[symbol] != pos || pos.StopLossOID != oid || stopOverrideHold(pos) != "" {
		l.mu.Unlock()
		return
	}
	clearRecordedStopLoss(pos)
	trigger := pos.StopOverride.LastTriggerPx
	saveErr := l.store.SaveStrategyBook(s)
	l.mu.Unlock()
	missingPercentStops.Delete(key)
	if saveErr != nil {
		l.alertOnce(key+"|save", fmt.Sprintf("CRITICAL: %s is removed from the book in memory, but the save failed: %s. It retries with the next save.", label, stopDetailText(saveErr.Error())))
	}
	l.alertOnce(fmt.Sprintf("%s|gone|%d", key, oid), fmt.Sprintf("CRITICAL: %s left the exchange: %s. The position has no stop now. The next liquidation audit sets it again at $%.4f. To keep the position with no stop, use `go-trader manual-cancel-sl %s` after that.",
		label, detail, trigger, sc.ID))
}

func lostStopRecoveryText(pos *Position) string {
	if pos == nil || pos.StopOverride == nil || pos.StopOverride.Hold != "" || pos.StopLossOID <= 0 || !finitePositive(pos.StopLossTriggerPx) {
		return ""
	}
	return fmt.Sprintf(" The scheduler checks the recorded stop (OID=%d) after its next cycle. When it is gone and no other stop rests, the scheduler sets the stop again at $%.4f.", pos.StopLossOID, pos.StopLossTriggerPx)
}

type missingPercentStop struct {
	OID    int64
	Checks int
}

const missingStopAlertChecks = 2

var missingPercentStops sync.Map

func notePercentStopMissing(key string, oid int64) {
	if raw, ok := missingPercentStops.Load(key); ok && raw.(missingPercentStop).OID == oid {
		return
	}
	missingPercentStops.Store(key, missingPercentStop{OID: oid})
}

type missingStopState int

const (
	missingStopUnproven missingStopState = iota
	missingStopLive
	missingStopFilled
	missingStopGone
)

func findMissingStop(script, symbol string, oid int64) (missingStopState, string) {
	res, _, err := runHyperliquidLimitStatusFn(feedRestHLLimitStatus, script, symbol, []int64{oid}, 0)
	switch {
	case err != nil:
		return missingStopUnproven, stopDetailText(fmt.Sprintf("the order status is unreadable: %v", err))
	case res == nil || res.Error != "" || len(res.Orders) != 1 || res.Orders[0].OID != oid || res.Orders[0].Coin != symbol:
		detail := "the venue returned no status for this order"
		if res != nil && res.Error != "" {
			detail = "the order status is unreadable: " + res.Error
		}
		return missingStopUnproven, stopDetailText(detail)
	}
	o := res.Orders[0]
	ended := o.OrderState == "cancelled" || o.OrderState == "rejected"
	executed := o.ExecutedSize != nil && *o.ExecutedSize > 0
	switch {
	case o.OrderStatus == "triggered":
		return missingStopUnproven, "the stop has triggered, and its fill is not proven yet"
	case o.OrderState == "live":
		return missingStopLive, ""
	case o.StatusError != "":
		return missingStopUnproven, stopDetailText(o.StatusError)
	case o.OrderState == "filled" || (ended && executed):
		return missingStopFilled, stopDetailText(fmt.Sprintf("the venue shows it as %s with an executed size", o.OrderStatus))
	case ended && o.ExecutedSize != nil && o.Resting != nil && !*o.Resting:
		return missingStopGone, stopDetailText(fmt.Sprintf("the venue shows it as %s with no execution", o.OrderStatus))
	}
	detail := "the order status and the open orders do not prove that it ended"
	if res.OpenOrdersError != "" {
		detail = "the open orders are unreadable: " + res.OpenOrdersError
	}
	return missingStopUnproven, stopDetailText(detail)
}

func (l stopHoldLane) untrackedStops(script, symbol, side string) string {
	orders, readErr, err := runHyperliquidListOpenOrderOIDsFunc(script, symbol)
	if err != nil {
		readErr = err.Error()
	}
	if readErr != "" {
		return stopDetailText("the open orders are unreadable: " + readErr)
	}
	closing := "A"
	if side == "short" {
		closing = "B"
	}
	tracked := map[int64]bool{}
	l.mu.RLock()
	for _, s := range l.state.Strategies {
		if s == nil {
			continue
		}
		if pos := s.Positions[symbol]; pos != nil {
			tracked[pos.StopLossOID] = true
			tracked[stopOverrideOrderID(pos)] = true
		}
	}
	l.mu.RUnlock()
	for _, o := range orders {
		kind := strings.ToLower(o.OrderType)
		if o.Coin == symbol && o.ReduceOnly && o.IsTrigger && o.Side == closing && strings.Contains(kind, "stop") && !strings.Contains(kind, "take") && !tracked[o.OID] {
			return fmt.Sprintf("stop order %d at $%.4f rests on this coin and no book names it", o.OID, o.TriggerPx)
		}
	}
	return ""
}

func (l stopHoldLane) alertOnce(key, msg string) {
	if _, loaded := stopHoldAlerted.LoadOrStore(key, true); loaded || msg == "" {
		return
	}
	fmt.Println("[stop-hold] " + msg)
	notifyCloseRearm(l.notifier, msg)
}

func stopHoldBlocksResync(pos *Position, venueQty float64) bool {
	return stopOverrideHold(pos) == stopHoldUnresolved && pos.StopOverride.provable(pos) && pos.StopLossOID <= 0 && venueQty > 0 && venueQty < pos.Quantity
}

func nextStopOwnerText(pos *Position) string {
	if pos == nil || pos.StopOverride == nil {
		return "the next protection sync places a stop"
	}
	if pos.StopOverride.Hold != "" {
		return "no stop is placed automatically (" + pos.StopOverride.Hold + " percent stop)"
	}
	return "the liquidation audit sets the stop again at its recorded trigger"
}

func settleStopForCleanup(script, symbol string, o *manualStopOverride, v manualStopVerdict) (out manualStopVerdict, unproven string) {
	if !o.sentFromThisAccount() {
		return v, stopHoldLabel(o)
	}
	f := findManualStop(script, symbol, o, tradingNow())
	found := f.verdict()
	switch {
	case f.Kind == stopFindingResting && v.FillQty <= 0:
		found.Outcome = manualStopResting
		return found, ""
	case f.Kind == stopFindingEnded && v.FillQty <= 0:
		return manualStopVerdict{Outcome: manualStopRefused, Reason: f.Reason}, ""
	case f.Kind == stopFindingFilled && f.FillQty >= v.FillQty-hlStopSizeTolerance(v.FillQty):
		found.Outcome = manualStopFilledPartial
		if f.FullFill {
			found.Outcome = manualStopFilledFull
		}
		return found, ""
	}
	if v.OrderID <= 0 {
		v.OrderID = f.OrderID
	}
	return v, stopHoldLabel(o)
}

func settleStopHoldForClose(res *manualCoreResult, sc StrategyConfig, pos *Position) string {
	o := pos.StopOverride
	unproven := func(reason string) {
		res.warnf("warning: the percent stop of %s/%s (%s) is not resolved: %s. The close continues. Check the open orders on Hyperliquid after it.", sc.ID, pos.Symbol, stopHoldLabel(o), stopDetailText(reason))
	}
	if !o.provable(pos) {
		unproven(o.HoldReason)
		return ""
	}
	f := findManualStop(sc.Script, pos.Symbol, o, tradingNow())
	switch f.Kind {
	case stopFindingResting:
		pos.StopLossOID, pos.StopLossTriggerPx = f.OrderID, f.TriggerPx
		pos.StopOverride = o.adopted(f.OrderID, f.TriggerPx)
	case stopFindingEnded:
		pos.StopLossOID, pos.StopLossTriggerPx = 0, 0
		pos.StopOverride = o.held(stopHoldRefused, f.Reason)
	case stopFindingFilled:
		if f.FillQty > o.FillQty+hlStopSizeTolerance(o.FillQty) {
			return fmt.Sprintf("the percent stop of %s/%s already closed %v at $%.4f (order %d); no close was sent. The scheduler books that fill on the next cycle. Run manual-close again after it if a position remains", sc.ID, pos.Symbol, f.FillQty, f.FillAvgPx, f.OrderID)
		}
		pos.StopOverride = o.held(stopHoldRefused, "the stop filled in part and ended")
	default:
		if f.OrderID > 0 && pos.StopLossOID == 0 {
			pos.StopLossOID = f.OrderID
		}
		unproven(f.Reason)
	}
	return ""
}

func settleStopHoldForEdit(res *manualCoreResult, sc StrategyConfig, pos *Position, cmdName string) error {
	if stopOverrideHold(pos) != stopHoldUnresolved {
		return nil
	}
	o := pos.StopOverride
	if !o.provable(pos) {
		res.warnf("warning: the earlier percent stop of %s/%s (%s) cannot be looked up: %s. It may still rest on Hyperliquid. Check the open orders and cancel it there.", sc.ID, pos.Symbol, stopHoldLabel(o), stopDetailText(o.HoldReason))
		return nil
	}
	f := findManualStop(sc.Script, pos.Symbol, o, tradingNow())
	switch f.Kind {
	case stopFindingResting:
		pos.StopLossOID, pos.StopLossTriggerPx = f.OrderID, f.TriggerPx
		return nil
	case stopFindingEnded:
		pos.StopLossOID, pos.StopLossTriggerPx = 0, 0
		return nil
	case stopFindingFilled:
		if f.FillQty <= o.FillQty+hlStopSizeTolerance(o.FillQty) {
			pos.StopLossOID, pos.StopLossTriggerPx = 0, 0
			return nil
		}
		return manualFailf("error: the percent stop of %s/%s already closed %v at $%.4f (order %d); %s changed nothing. The scheduler books that fill on the next cycle; run the command again after it if a position remains", sc.ID, pos.Symbol, f.FillQty, f.FillAvgPx, f.OrderID, cmdName)
	}
	return manualFailf("error: the percent stop of %s/%s (%s) is not resolved: %s; %s changed nothing, because a second stop could rest beside the first. Run it again in one minute, or close the position", sc.ID, pos.Symbol, stopHoldLabel(o), f.Reason, cmdName)
}
