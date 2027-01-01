package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"trading-scheduler/internal/ordersafety"
)

const (
	hlCloseResendDelay        = scriptTimeout + 5*time.Second
	hlSendIntentQueryInterval = time.Minute
	hlSendIntentLockWait      = 100 * time.Millisecond
	hlRecoveredFlipKind       = "flip"
)

type hlSendIntent struct {
	ID                 string
	StrategyID         string
	AccountKey         string
	Coin               string
	Kind               string
	Side               string
	Cloid              string
	StopCloid          string
	Status             string
	VenueOrderID       string
	ExpiresAfterMs     int64
	StopExpiresAfterMs int64
	RequestJSON        string
	EvidenceJSON       string
	HoldReason         string
	ConfirmedQty       float64
	ConfirmedPx        float64
	ConfirmedFee       float64
	CreatedAtMs        int64
	UpdatedAtMs        int64

	unmapped bool
}

type hlHedgeIntent struct {
	Primary string      `json:"primary"`
	Action  hedgeAction `json:"action"`
	PrevQty float64     `json:"prev_qty"`
}

type hlSendRequest struct {
	Entry    entryIntentRequest   `json:"entry"`
	BookQty  float64              `json:"book_qty,omitempty"`
	Position *float64             `json:"position,omitempty"`
	Manual   *PendingManualAction `json:"manual,omitempty"`
	Hedge    *hlHedgeIntent       `json:"hedge,omitempty"`
	Limit    *PendingLimitOrder   `json:"limit,omitempty"`
}

type hlSendRecord struct {
	store      *StateStore
	notifier   *MultiNotifier
	strategyID string
	kind       string
	request    hlSendRequest
}

func newHLSendRecord(store *StateStore, notifier *MultiNotifier) *hlSendRecord {
	if store == nil {
		return nil
	}
	return &hlSendRecord{store: store, notifier: notifier}
}

func (r *hlSendRecord) attach(auth hlWriteAuth, strategyID, kind string, request hlSendRequest) hlWriteAuth {
	if r == nil || auth.owner == "" {
		return auth
	}
	next := *r
	next.strategyID, next.kind, next.request = strategyID, kind, request
	auth.record = &next
	return auth
}

func (r *hlSendRecord) prepare(request hlSendRequest) {
	if r != nil {
		r.request = request
	}
}

func (r *hlSendRecord) pendingRequest() hlSendRequest {
	if r == nil {
		return hlSendRequest{}
	}
	return r.request
}

func (r *hlSendRecord) bookQty() float64 {
	if r == nil {
		return 0
	}
	return r.request.BookQty
}

func (r *hlSendRecord) side() string {
	if r == nil {
		return ""
	}
	return r.request.Entry.Side
}

func (r *hlSendRecord) critical(format string, args ...any) {
	msg := maskHLKeyLike(fmt.Sprintf("CRITICAL: [hl-intent] "+format, args...))
	fmt.Fprintln(os.Stderr, msg)
	if r != nil && r.notifier != nil && r.notifier.HasOwner() {
		r.notifier.SendOwnerDM(msg)
	}
}

func (m hlCloseMode) operation() ordersafety.Operation {
	switch m {
	case hlCloseModeNone:
		return ordersafety.Entry
	case hlCloseModeReduceOnly:
		return ordersafety.ReduceClose
	}
	return ordersafety.CrossClose
}

func hlIntentState(status string) ordersafety.State {
	switch status {
	case hlIntentSubmitting:
		return ordersafety.Submitting
	case hlIntentUnknown:
		return ordersafety.Waiting
	case hlIntentSettling:
		return ordersafety.Settling
	case hlIntentSettled, hlIntentNoFill, hlIntentCleared:
		return ordersafety.Final
	}
	return ordersafety.StateUnreadable
}

func hlPriorOf(open int, err error) ordersafety.Prior {
	switch {
	case err != nil:
		return ordersafety.PriorUnreadable
	case open == 0:
		return ordersafety.PriorClear
	}
	return ordersafety.PriorUnresolved
}

func (r *hlSendRecord) openRows(coin string) ([]*hlSendIntent, error) {
	rows, err := r.store.unresolvedHLSendIntents()
	if err != nil {
		return nil, err
	}
	var out []*hlSendIntent
	for _, in := range rows {
		if in.unmapped || in.StrategyID != r.strategyID || hlWriteCoinKey(in.Coin) != hlWriteCoinKey(coin) {
			continue
		}
		booked, err := r.store.settleHLSendIntentIfBooked(in, in.VenueOrderID)
		if err != nil {
			return nil, err
		}
		if !booked {
			out = append(out, in)
		}
	}
	return out, nil
}

func (r *hlSendRecord) entryHold(coin string) string {
	if r == nil || r.store == nil {
		return ""
	}
	rows, err := r.openRows(coin)
	if hlOrderRules.Admit(ordersafety.Entry, hlPriorOf(len(rows), err)) == ordersafety.Proceed {
		return ""
	}
	if err != nil {
		return fmt.Sprintf("the unresolved order records of %s are unreadable: %v", r.strategyID, err)
	}
	in := rows[0]
	return fmt.Sprintf("order %s (%s %s %s, client order %s) is still unresolved, so no new entry is sent for %s on %s; closes, stops and cancels continue", in.ID, in.Kind, in.Side, in.Coin, in.Cloid, r.strategyID, coin)
}

func (st *StateStore) settleHLSendIntentIfBooked(in *hlSendIntent, orderID string) (bool, error) {
	db, err := st.liveFile()
	if err != nil {
		return false, err
	}
	return db.settleBookedHLSendIntent(in, orderID, tradingNow().UnixMilli())
}

func (st *StateStore) moveHLSendIntent(in *hlSendIntent, status string, ev *entryIntentEvidence, hold string) error {
	if !hlOrderRules.May(hlIntentState(in.Status), hlIntentState(status)) {
		return fmt.Errorf("order record %s cannot move from %s to %s", in.ID, in.Status, status)
	}
	db, err := st.liveFile()
	if err != nil {
		return err
	}
	next := *in
	next.Status, next.HoldReason, next.UpdatedAtMs = status, redactHLKeyLike(hold), tradingNow().UnixMilli()
	if ev != nil {
		next.EvidenceJSON = maskHLKeyLike(marshalEntryJSON(*ev))
		if ev.VenueOrderID != "" {
			next.VenueOrderID = ev.VenueOrderID
		}
		next.ConfirmedQty, next.ConfirmedPx, next.ConfirmedFee = ev.FilledQty, ev.AvgPx, ev.Fee
	}
	if err := db.updateHLSendIntent(&next, in.Status); err != nil {
		return err
	}
	*in = next
	return nil
}

func settleBookedHLSends(store *StateStore, strategyID string) {
	if store == nil {
		return
	}
	rows, err := store.unresolvedHLSendIntents()
	if err != nil {
		fmt.Fprintf(os.Stderr, "[hl-intent] %s: the open order records are unreadable after a booking: %v\n", strategyID, err)
		return
	}
	for _, in := range rows {
		if in.StrategyID != strategyID || in.unmapped {
			continue
		}
		if _, err := store.settleHLSendIntentIfBooked(in, in.VenueOrderID); err != nil {
			fmt.Fprintf(os.Stderr, "[hl-intent] %s: order record %s could not be settled: %v; it retries next cycle\n", strategyID, in.ID, err)
		}
	}
}

func parseHLSendRequest(in *hlSendIntent) (hlSendRequest, error) {
	var req hlSendRequest
	if err := json.Unmarshal([]byte(in.RequestJSON), &req); err != nil {
		return req, fmt.Errorf("the saved request of order record %s is unreadable: %w", in.ID, err)
	}
	return req, nil
}

func (in *hlSendIntent) entryView() *entryIntent {
	side := entrySideLong
	if in.Side == "sell" {
		side = entrySideShort
	}
	return &entryIntent{IntentID: in.ID, Partition: livePartition, StrategyID: in.StrategyID, Symbol: in.Coin, TargetSide: side, Provider: entryProviderHyperliquid,
		AccountKey: in.AccountKey, ClientOrderID: in.Cloid, InitialStopClientID: in.StopCloid, VenueOrderID: in.VenueOrderID, Status: in.Status,
		EvidenceJSON: in.EvidenceJSON, ConfirmedQty: in.ConfirmedQty, ConfirmedNotional: in.ConfirmedQty * in.ConfirmedPx, ConfirmedFee: in.ConfirmedFee,
		CreatedAtMs: in.CreatedAtMs, UpdatedAtMs: in.UpdatedAtMs}
}

func (in *hlSendIntent) summary() string {
	out := fmt.Sprintf("%s %s %s %s status=%s client_order=%s", in.ID, in.Kind, in.Side, in.Coin, in.Status, in.Cloid)
	if in.VenueOrderID != "" {
		out += " order=" + in.VenueOrderID
	}
	if in.HoldReason != "" {
		out += " hold=" + in.HoldReason
	}
	return out
}

type hlOpenSend struct {
	record *hlSendRecord
	intent *hlSendIntent
}

func (op *hlOrderOp) openSend(side, cloid, stopCloid string, stopLossPct, size float64, operation ordersafety.Operation) (*hlOpenSend, error) {
	r := op.auth.record
	if r == nil || r.store == nil {
		if !hlOrderRules.WithoutRecord(operation) {
			return nil, errors.New("this order needs a durable order record, but no state store is attached; nothing was sent")
		}
		return nil, nil
	}
	now := tradingNow()
	in := &hlSendIntent{StrategyID: r.strategyID, AccountKey: op.Key, Coin: op.coin, Kind: r.kind, Side: side, Cloid: cloid, StopCloid: stopCloid,
		Status: hlIntentSubmitting, CreatedAtMs: now.UnixMilli(), UpdatedAtMs: now.UnixMilli()}
	req := r.request
	req.Entry.Version, req.Entry.Script, req.Entry.SubmittedAtMs = entryIntentRequestVersion, op.auth.script, now.UnixMilli()
	req.Entry.Side, req.Entry.Size, req.Entry.StopLossPct = side, size, stopLossPct
	if r.kind != hlIntentClose || operation != ordersafety.ReduceClose {
		in.ExpiresAfterMs = now.Add(hlEntryOrderExpiry).UnixMilli()
		if stopCloid != "" {
			in.StopExpiresAfterMs = now.Add(hlEntryStopExpiry).UnixMilli()
		}
		req.Entry.ExpiresAfterMs, req.Entry.StopExpiresAfterMs = in.ExpiresAfterMs, in.StopExpiresAfterMs
	} else if pos, _, err := op.position(); err == nil {
		req.Position = &pos.Size
	}
	in.RequestJSON = marshalEntryJSON(req)
	err := func() error {
		if in.RequestJSON == "" {
			return errors.New("the order request cannot be encoded")
		}
		id, err := newEntryIntentID()
		if err != nil {
			return err
		}
		in.ID = "hi-" + strings.TrimPrefix(id, "ei-")
		db, err := r.store.liveFile()
		if err != nil {
			return err
		}
		return db.reserveHLSendIntent(in)
	}()
	if err != nil {
		if !hlOrderRules.WithoutRecord(operation) {
			return nil, fmt.Errorf("the durable order record could not be saved, so nothing was sent: %w", err)
		}
		r.critical("%s %s: the record of a reducing close could not be saved (%v); the close is sent without it", r.strategyID, op.coin, err)
		return nil, nil
	}
	return &hlOpenSend{record: r, intent: in}, nil
}

func (s *hlOpenSend) expiresAfterMs() int64 {
	if s == nil {
		return 0
	}
	return s.intent.ExpiresAfterMs
}

var hlRepliedSends sync.Map

func hlReplyAction(outcome string) ordersafety.Action {
	switch outcome {
	case hlOrderOutcomeNotSent:
		return ordersafety.Conclude(ordersafety.NotSent, ordersafety.Unproven)
	case hlOrderOutcomeRejected:
		return ordersafety.Conclude(ordersafety.Refused, ordersafety.Unproven)
	case "filled":
		return ordersafety.Conclude(ordersafety.Answered, ordersafety.Filled)
	case "resting":
		return ordersafety.Conclude(ordersafety.Answered, ordersafety.Working)
	}
	return ordersafety.Conclude(ordersafety.SendUnknown, ordersafety.Unproven)
}

func (s *hlOpenSend) finish(outcome, detail string, ev entryIntentEvidence) {
	if s == nil {
		return
	}
	in := s.intent
	ev.Outcome, ev.Detail, ev.ObservedAtMs = outcome, detail, tradingNow().UnixMilli()
	status, hold := hlIntentUnknown, "the venue gave no provable outcome: "+detail
	switch hlReplyAction(outcome) {
	case ordersafety.NoFill:
		status, hold = hlIntentNoFill, ""
	case ordersafety.Settle, ordersafety.Track:
		status, hold = hlIntentSettling, ""
		hlRepliedSends.Store(in.ID, true)
	}
	if err := s.record.store.moveHLSendIntent(in, status, &ev, hold); err != nil {
		s.record.critical("%s %s: the outcome %s of order record %s could not be saved: %v; the open record holds new entries until the venue evidence is read", in.StrategyID, in.Coin, outcome, in.ID, err)
	}
}

func (r *hlSendRecord) resumeClose(operation ordersafety.Operation, script, coin, side string, bookQty float64) (*entryIntentEvidence, string) {
	if r == nil || r.store == nil || r.kind != hlIntentClose {
		return nil, ""
	}
	rows, err := r.openRows(coin)
	rows = slices.DeleteFunc(rows, func(in *hlSendIntent) bool { return in.Kind != hlIntentClose })
	switch hlOrderRules.Admit(operation, hlPriorOf(len(rows), err)) {
	case ordersafety.ProveFirst:
	case ordersafety.Proceed:
		if err != nil {
			r.critical("%s %s: the earlier close records are unreadable (%v); the close is sent without them", r.strategyID, coin, err)
		}
		return nil, ""
	default:
		return nil, fmt.Sprintf("the earlier close records of %s on %s hold this order", r.strategyID, coin)
	}
	for _, in := range rows {
		req, err := parseHLSendRequest(in)
		if err != nil {
			return nil, err.Error()
		}
		if !entryRecoveryQtyMatches(bookQty, req.BookQty) {
			if err := r.store.closeBookMoved(in, bookQty); err != nil {
				return nil, fmt.Sprintf("the earlier close record %s could not be settled: %v", in.ID, err)
			}
			continue
		}
		if _, replied := hlRepliedSends.Load(in.ID); replied {
			return nil, fmt.Sprintf("the earlier close %s filled and its booking is not saved yet", in.ID)
		}
		ev, noFill, hold := proveHLClose(in, req, script)
		switch action := hlProofAction(ev, noFill, hold); {
		case action == ordersafety.Hold:
			return nil, fmt.Sprintf("the earlier close %s (client order %s) is unresolved: %s", in.ID, in.Cloid, hold)
		case action == ordersafety.NoFill:
			if err := r.store.moveHLSendIntent(in, hlIntentNoFill, ev, ""); err != nil {
				return nil, err.Error()
			}
			continue
		case in.Side != side:
			return nil, fmt.Sprintf("the earlier close %s filled on the %s side, but this close is a %s", in.ID, in.Side, side)
		}
		if err := r.store.moveHLSendIntent(in, hlIntentSettling, ev, ""); err != nil {
			return nil, err.Error()
		}
		hlRepliedSends.Store(in.ID, true)
		return ev, ""
	}
	return nil, ""
}

func (st *StateStore) closeBookMoved(in *hlSendIntent, bookQty float64) error {
	ev := entryIntentEvidence{Outcome: "book_reconciled", Detail: fmt.Sprintf("the book now holds %.8f, so the account sync already applied this close", bookQty),
		VenueOrderID: in.VenueOrderID, FilledQty: in.ConfirmedQty, AvgPx: in.ConfirmedPx, Fee: in.ConfirmedFee, ObservedAtMs: tradingNow().UnixMilli()}
	return st.moveHLSendIntent(in, hlIntentSettled, &ev, "")
}

func proveHLClose(in *hlSendIntent, req hlSendRequest, script string) (*entryIntentEvidence, bool, string) {
	if in.AccountKey != hyperliquidEntryAccountKey() {
		return nil, false, "the configured account differs from the account that sent it"
	}
	now := tradingNow()
	res, _, err := runHyperliquidRecoverEntryFn(script, in.Coin, in.Cloid, "", in.CreatedAtMs-entryRecoveryFillLookback.Milliseconds(), now.UnixMilli())
	if err != nil {
		return nil, false, "the venue query failed: " + err.Error()
	}
	verdict := classifyEntryRecovery(in.entryView(), req.Entry, res, now)
	switch verdict.Kind {
	case entryRecoveryFilled:
		return &verdict.Evidence, false, ""
	case entryRecoveryNoFill:
		return &verdict.Evidence, true, ""
	}
	if in.ExpiresAfterMs > 0 || res.Order == nil || res.Order.Found || in.ConfirmedQty > 0 {
		return nil, false, verdict.Reason
	}
	sentAt := time.UnixMilli(in.CreatedAtMs)
	if now.Sub(sentAt) < hlCloseResendDelay {
		return nil, false, "the send deadline of the earlier close has not passed"
	}
	if why := entryOrderAbsent(res.Order, "close order", in.CreatedAtMs, in.CreatedAtMs+scriptTimeout.Milliseconds()); why != "" {
		return nil, false, why
	}
	if req.Position == nil {
		return nil, false, "the position before the earlier close is unknown"
	}
	view, err := hlOnChainRefetcher(hyperliquidAccountAddress())()
	if err != nil {
		return nil, false, "the position is unreadable: " + err.Error()
	}
	current := hlCloseViewOf(view, in.Coin, hlCloseViewCycleStart)
	if !current.Known || !entryRecoveryQtyMatches(math.Abs(current.Signed), math.Abs(*req.Position)) || current.Signed*(*req.Position) < 0 {
		return nil, false, "the venue has no such order, but the position changed since it was sent"
	}
	return &entryIntentEvidence{Outcome: "unaccepted", Detail: "no order or fill carries the client order id and the position is unchanged", ObservedAtMs: now.UnixMilli()}, true, ""
}

func hlProofAction(ev *entryIntentEvidence, noFill bool, hold string) ordersafety.Action {
	evidence := ordersafety.Unproven
	switch {
	case hold != "" || ev == nil:
	case noFill:
		evidence = ordersafety.Absent
	default:
		evidence = ordersafety.Filled
	}
	return ordersafety.Conclude(ordersafety.SendUnknown, evidence)
}

func (in *hlSendIntent) recoveryAction(kind entryRecoveryVerdictKind, order *entryRecoveryOrder) ordersafety.Action {
	evidence := ordersafety.Unproven
	switch {
	case kind == entryRecoveryNoFill:
		evidence = ordersafety.Absent
	case in.Kind == hlIntentLimit && order != nil && order.Found:
		evidence = ordersafety.Working
	case kind == entryRecoveryFilled:
		evidence = ordersafety.Filled
	}
	return ordersafety.Conclude(ordersafety.SendUnknown, evidence)
}

func (ev *entryIntentEvidence) orderID() int64 {
	oid, _ := strconv.ParseInt(ev.VenueOrderID, 10, 64)
	return oid
}

func recoverHLSendIntents(cfg *Config, state *AppState, store *StateStore, mu *sync.RWMutex, notifier *MultiNotifier, logMgr *LogManager, now time.Time) {
	if cfg == nil || state == nil || store == nil || !store.hasLiveScope() {
		return
	}
	rows, err := store.unresolvedHLSendIntents()
	if err != nil {
		newHLSendRecord(store, notifier).criticalOnce("read", "the open order records are unreadable: %v; new Go entries stay refused", err)
		return
	}
	for _, in := range rows {
		sc, ok := scByIDLookup(cfg, in.StrategyID)
		r := &hlSendRecord{store: store, notifier: notifier, strategyID: in.StrategyID, kind: in.Kind}
		if in.unmapped || !ok || !hlLiveWriteOwner(sc) {
			r.hold(in, "its strategy is not a configured live Hyperliquid strategy")
			continue
		}
		logger := entryRecoveryLogger(logMgr, sc.ID)
		r.recoverOne(cfg, sc, state, mu, in, logger, now)
		logger.Close()
	}
}

func (r *hlSendRecord) criticalOnce(key, format string, args ...any) {
	if _, loaded := entryRecoveryAlerted.LoadOrStore("hl-intent|"+key, true); !loaded {
		r.critical(format, args...)
	}
}

func (r *hlSendRecord) hold(in *hlSendIntent, reason string) {
	if in.HoldReason != reason {
		if err := r.store.moveHLSendIntent(in, in.Status, nil, reason); err != nil {
			fmt.Fprintf(os.Stderr, "[hl-intent] %s: the hold reason of %s could not be saved: %v\n", in.StrategyID, in.ID, err)
		}
	}
	r.criticalOnce(in.ID, "[%s] %s: the %s order %s (client order %s) is unresolved: %s. New entries of this strategy on this coin stay held; closes, stops and cancels continue. If it stays open, check the order on Hyperliquid and run manual-clear-send-intent %s --flattened.",
		in.StrategyID, in.Coin, in.Kind, in.ID, in.Cloid, reason, in.ID)
}

func (r *hlSendRecord) recoverOne(cfg *Config, sc StrategyConfig, state *AppState, mu *sync.RWMutex, in *hlSendIntent, logger *StrategyLogger, now time.Time) {
	if booked, err := r.store.settleHLSendIntentIfBooked(in, in.VenueOrderID); booked || err != nil {
		if err != nil {
			r.hold(in, "its booking could not be read: "+err.Error())
		}
		return
	}
	req, err := parseHLSendRequest(in)
	if err != nil {
		r.hold(in, err.Error())
		return
	}
	mu.RLock()
	s := state.Strategies[sc.ID]
	pending, bookQty := false, 0.0
	if s != nil {
		pending = in.VenueOrderID != "" && strategyHasTradeForOID(s, in.VenueOrderID)
		if pos := s.Positions[in.Coin]; pos != nil {
			bookQty = pos.Quantity
		}
	}
	mu.RUnlock()
	switch {
	case s == nil:
		r.hold(in, "the strategy has no state")
		return
	case pending:
		return
	case in.Kind == hlIntentClose && !entryRecoveryQtyMatches(bookQty, req.BookQty):
		if err := r.store.closeBookMoved(in, bookQty); err != nil {
			r.hold(in, err.Error())
		}
		return
	}
	if in.Status == hlIntentSubmitting && now.Sub(time.UnixMilli(in.CreatedAtMs)) < hlCloseResendDelay {
		return
	}
	if last, ok := entryRecoveryLastQuery.Load(in.ID); ok && now.Sub(last.(time.Time)) < hlSendIntentQueryInterval {
		return
	}
	entryRecoveryLastQuery.Store(in.ID, now)
	script := req.Entry.Script
	if script == "" {
		script = sc.Script
	}
	if in.Kind == hlIntentClose {
		r.recoverClose(in, req, script)
		return
	}
	until := in.ExpiresAfterMs
	if in.StopExpiresAfterMs > until {
		until = in.StopExpiresAfterMs
	}
	res, _, err := runHyperliquidRecoverEntryFn(script, in.Coin, in.Cloid, in.StopCloid, in.CreatedAtMs-entryRecoveryFillLookback.Milliseconds(), until+entryRecoveryGrace.Milliseconds())
	if err != nil {
		r.hold(in, "the venue recovery query failed: "+err.Error())
		return
	}
	if res.Account != in.AccountKey {
		r.hold(in, "the configured account differs from the account that sent it")
		return
	}
	release, ok := r.lockIntent(in)
	if !ok {
		return
	}
	defer release()
	verdict := classifyEntryRecovery(in.entryView(), req.Entry, res, tradingNow())
	if verdict.Kind != entryRecoveryNoFill && res.Order != nil && res.Order.Found {
		if booked, err := r.store.settleHLSendIntentIfBooked(in, res.Order.OrderID); booked || err != nil {
			if err != nil {
				r.hold(in, "its booking could not be read: "+err.Error())
			}
			return
		}
	}
	switch in.recoveryAction(verdict.Kind, res.Order) {
	case ordersafety.NoFill:
		if err := r.store.moveHLSendIntent(in, hlIntentNoFill, &verdict.Evidence, ""); err != nil {
			r.hold(in, err.Error())
			return
		}
		logger.Info("Order record %s (%s %s) resolved with no fill (%s)", in.ID, in.Kind, in.Coin, verdict.Evidence.Outcome)
	case ordersafety.Track:
		r.queueRecoveredLimit(in, req, res.Order)
	case ordersafety.Settle:
		r.bookRecovered(cfg, sc, state, s, mu, in, req, verdict.Evidence, logger)
	default:
		r.hold(in, verdict.Reason)
	}
}

func (r *hlSendRecord) recoverClose(in *hlSendIntent, req hlSendRequest, script string) {
	ev, noFill, hold := proveHLClose(in, req, script)
	switch hlProofAction(ev, noFill, hold) {
	case ordersafety.NoFill:
		if err := r.store.moveHLSendIntent(in, hlIntentNoFill, ev, ""); err != nil {
			r.hold(in, err.Error())
		}
	case ordersafety.Settle:
		r.hold(in, fmt.Sprintf("the close filled %.8f in order %s, but the book still holds the size from before it; the next close of this position books that fill and sends nothing", ev.FilledQty, ev.VenueOrderID))
	default:
		r.hold(in, hold)
	}
}

func (r *hlSendRecord) lockIntent(in *hlSendIntent) (func(), bool) {
	release := func() {}
	if in.Kind == hlIntentManual || in.Kind == hlIntentLimit {
		db, err := r.store.liveFile()
		if err != nil {
			return nil, false
		}
		if release, err = acquireManualActionFileLockWithWait(db.path, hlSendIntentLockWait); err != nil {
			return nil, false
		}
	}
	fresh, err := r.store.readHLSendIntent(in.ID)
	if err != nil || fresh.Status != in.Status || fresh.UpdatedAtMs != in.UpdatedAtMs {
		release()
		return nil, false
	}
	return release, true
}

func (r *hlSendRecord) queueRecoveredLimit(in *hlSendIntent, req hlSendRequest, order *entryRecoveryOrder) {
	ev := entryIntentEvidence{Outcome: "recovered", VenueOrderID: order.OrderID, OrderStatus: order.Status, ObservedAtMs: tradingNow().UnixMilli(), RecoveredAfter: true}
	oid := ev.orderID()
	if req.Limit == nil || oid <= 0 {
		r.hold(in, "the saved limit order or its venue order id is missing")
		return
	}
	row := *req.Limit
	row.OrderOID = oid
	if err := r.store.moveHLSendIntent(in, hlIntentSettling, &ev, ""); err != nil {
		r.hold(in, err.Error())
		return
	}
	if _, err := r.store.InsertPendingLimitOrder(row); err != nil {
		r.hold(in, "the recovered limit order could not be queued: "+err.Error())
		return
	}
	settleBookedHLSends(r.store, in.StrategyID)
	r.notifyRecovered(in, ev, "its limit order is tracked again")
}

func (r *hlSendRecord) notifyRecovered(in *hlSendIntent, ev entryIntentEvidence, what string) {
	msg := fmt.Sprintf("**LIVE ORDER RECOVERED** [%s] %s %s order %s (venue order %s): %s.", in.StrategyID, in.Coin, in.Kind, in.ID, ev.VenueOrderID, what)
	fmt.Println("[hl-intent] " + msg)
	if r.notifier != nil && r.notifier.HasOwner() {
		r.notifier.SendOwnerDM(msg)
	}
}

func (r *hlSendRecord) bookRecovered(cfg *Config, sc StrategyConfig, state *AppState, s *StrategyState, mu *sync.RWMutex, in *hlSendIntent, req hlSendRequest, ev entryIntentEvidence, logger *StrategyLogger) {
	if err := r.store.moveHLSendIntent(in, hlIntentSettling, &ev, ""); err != nil {
		r.hold(in, err.Error())
		return
	}
	if in.Kind == hlIntentManual {
		if req.Manual == nil {
			r.hold(in, "the saved manual action is missing")
			return
		}
		row, stop := recoveredManualAction(cfg, sc, in, req, ev, r.notifier)
		if open := ev.FilledQty - stop.FillQty; open > hlStopSizeTolerance(ev.FilledQty) {
			view, err := hlOnChainRefetcher(hyperliquidAccountAddress())()
			held := hlCloseViewOf(view, in.Coin, hlCloseViewCycleStart)
			mu.RLock()
			booked := hyperliquidBookedSignedNetForCoin(cfg.Strategies, state, in.Coin)
			mu.RUnlock()
			unbooked := held.Signed - booked
			if in.Side == "sell" {
				unbooked = -unbooked
			}
			if err != nil || !held.Known || unbooked < open-hlSharedCloseQtyTolerance {
				r.hold(in, fmt.Sprintf("the order filled %.8f, but the account position does not show it beside the size that the books hold on this coin, so nothing is queued", ev.FilledQty))
				return
			}
		}
		if err := r.store.InsertPendingManualAction(row); err != nil {
			r.hold(in, "the recovered fill could not be queued: "+err.Error())
			return
		}
		if row.StopOverride != nil && stop.Outcome != manualStopResting && stop.Outcome != manualStopFilledFull {
			r.criticalOnce(in.ID+"|stop", "[%s] %s: the recovered open is queued, but its percent stop (%s) is %s: %s. No second stop is placed.", in.StrategyID, in.Coin, stopHoldLabel(row.StopOverride), row.StopOverride.Hold, stop.Reason)
		}
		r.notifyRecovered(in, ev, fmt.Sprintf("%.8f at $%.4f is queued and books next cycle", ev.FilledQty, ev.AvgPx))
		return
	}
	mu.Lock()
	before := len(s.TradeHistory)
	endDefer := deferHLTradePersist(s)
	conflict := r.applyRecovered(cfg, sc, s, in, req, ev, logger)
	endDefer()
	trades := len(s.TradeHistory) - before
	if conflict == "" && trades == 0 {
		conflict = "the book did not apply it"
	}
	var err error
	if conflict == "" {
		err = r.store.SaveStrategyBook(s)
	}
	mu.Unlock()
	switch {
	case conflict != "":
		r.hold(in, "a fill was proven but "+conflict)
		return
	case err != nil:
		r.critical("[%s] %s: the recovered order %s is booked in memory, but the save failed: %v; it retries with the next save", sc.ID, in.Coin, in.ID, err)
	default:
		settleBookedHLSends(r.store, sc.ID)
		r.notifyRecovered(in, ev, fmt.Sprintf("%.8f at $%.4f is booked once", ev.FilledQty, ev.AvgPx))
	}
	sendTradeAlerts(sc, s, trades, mu, r.notifier, cfg.Regime)
}

func dropFlattenedHLSends(store *StateStore, strategyID, coin string) {
	if store == nil {
		return
	}
	rows, err := store.unresolvedHLSendIntents()
	for _, in := range rows {
		if in.StrategyID != strategyID || in.Coin != coin || in.Kind != hlIntentManual {
			continue
		}
		ev := entryIntentEvidence{Outcome: "flattened", Detail: "the fill was closed at once because it could not be queued", VenueOrderID: in.VenueOrderID,
			FilledQty: in.ConfirmedQty, AvgPx: in.ConfirmedPx, Fee: in.ConfirmedFee, ObservedAtMs: tradingNow().UnixMilli()}
		if moveErr := store.moveHLSendIntent(in, hlIntentSettled, &ev, ""); moveErr != nil {
			err = moveErr
		}
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "CRITICAL: [hl-intent] %s: the record of the flattened order could not be settled: %v; it holds new entries until manual-clear-send-intent\n", strategyID, err)
	}
}

func beginHLSendBookingLocked(store *StateStore, s *StrategyState, res *HyperliquidExecuteResult, logger *StrategyLogger) func() {
	if s == nil || store == nil || res == nil || !res.Recorded {
		return func() {}
	}
	endDefer := deferHLTradePersist(s)
	return func() {
		endDefer()
		if err := store.SaveStrategyBook(s); err != nil {
			if logger != nil {
				logger.Error("CRITICAL: a live order is booked in memory, but its save failed: %v; it retries with the next save, and new entries stay held", err)
			}
			return
		}
		settleBookedHLSends(store, s.ID)
	}
}

func deferHLTradePersist(s *StrategyState) func() {
	prev := s.deferTradePersist
	s.deferTradePersist = true
	return func() { s.deferTradePersist = prev }
}

func (r *hlSendRecord) applyRecovered(cfg *Config, sc StrategyConfig, s *StrategyState, in *hlSendIntent, req hlSendRequest, ev entryIntentEvidence, logger *StrategyLogger) string {
	pos := s.Positions[in.Coin]
	if in.Kind == hlIntentHedge {
		if req.Hedge == nil {
			return "the saved hedge action is missing"
		}
		held := 0.0
		if pos != nil {
			held = pos.Quantity
		}
		if !entryRecoveryQtyMatches(held, req.Hedge.PrevQty) {
			return fmt.Sprintf("the hedge leg changed since it was sent (book %.8f, before %.8f)", held, req.Hedge.PrevQty)
		}
		applyHedgeFill(sc, s, req.Hedge.Primary, req.Hedge.Action, ev.FilledQty, ev.AvgPx, ev.Fee, true, ev.VenueOrderID, logger)
		return ""
	}
	view := in.entryView()
	conflict, restore := recoveredEntryConflict(pos, view, req.Entry, ev, logger)
	if conflict != "" {
		return conflict
	}
	if applyRecoveredHyperliquidEntry(cfg, sc, s, view, req.Entry, ev, StrategyDecisionFields{}, logger) == 0 {
		restore()
	}
	return ""
}

func recoveredManualAction(cfg *Config, sc StrategyConfig, in *hlSendIntent, req hlSendRequest, ev entryIntentEvidence, notifier *MultiNotifier) (PendingManualAction, manualStopVerdict) {
	a := *req.Manual
	a.Quantity, a.FillPrice, a.FillFee, a.ExchangeOrderID, a.CreatedAt = ev.FilledQty, ev.AvgPx, ev.Fee, ev.VenueOrderID, time.Now().UTC()
	if a.Action != "open" {
		return a, manualStopVerdict{}
	}
	a.EntryATR = resolveLimitFillEntryATR(sc, cfg, a.EntryATR, ev.AvgPx, notifier)
	if oid, err := strconv.ParseInt(ev.StopOrderID, 10, 64); err == nil && oid > 0 && ev.StopStatus != "filled" {
		a.StopLossOID, a.StopLossTriggerPx = oid, ev.StopTriggerPx
	}
	if req.Entry.StopLossPct <= 0 {
		return a, manualStopVerdict{}
	}
	var stop manualStopVerdict
	a.StopOverride, stop = manualStopFromRecovery(newManualStopOverride(a.Symbol, a.Side, req.Entry.StopLossPct), in, ev)
	a.StopLossOID, a.StopLossTriggerPx = manualStopBookFields(a.StopOverride, stop)
	return a, stop
}

func strategyHasTradeForOID(s *StrategyState, oid string) bool {
	for i := len(s.TradeHistory) - 1; i >= 0; i-- {
		if s.TradeHistory[i].ExchangeOrderID == oid {
			return true
		}
	}
	return false
}

func runManualClearSendIntent(args []string) int {
	fs := flag.NewFlagSet("manual-clear-send-intent", flag.ContinueOnError)
	configPath := fs.String("config", "scheduler/config.json", "Path to config file")
	flattened := fs.Bool("flattened", false, "Assert you confirmed on the Hyperliquid UI that no position size from this order remains open outside the scheduler's book")
	dryRun := fs.Bool("dry-run", false, "Print the record that would be cleared without changing it")
	args = reorderArgsForPositional(args, collectBoolFlagNames(fs))
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 1 || strings.TrimSpace(fs.Arg(0)) == "" {
		fmt.Fprintln(os.Stderr, "Usage: go-trader manual-clear-send-intent <intent-id> --flattened [--dry-run]")
		return 2
	}
	fail := func(format string, a ...any) int {
		fmt.Fprintln(os.Stderr, maskHLKeyLike(fmt.Sprintf(format, a...)))
		return 1
	}
	cfg, err := LoadConfig(*configPath)
	if err != nil {
		return fail("Failed to load config: %v", err)
	}
	applyProcessVenueWritePolicy(cfg)
	startHLReadsForCommand(cfg)
	store, err := openToolStateStore(cfg)
	if err != nil {
		return fail("Failed to open state DB: %v", err)
	}
	defer store.Close()
	unlock, err := acquireManualActionFileLock(cfg.DBFile)
	if err != nil {
		return fail("error: %v; refusing to clear an order record under a concurrent manual action", err)
	}
	defer unlock()
	in, err := store.readHLSendIntent(fs.Arg(0))
	if err != nil {
		return fail("error: %v", err)
	}
	fmt.Printf("Order record: %s/%s\n", in.StrategyID, in.summary())
	switch in.Status {
	case hlIntentSubmitting, hlIntentUnknown, hlIntentSettling:
	default:
		return fail("record %s is already %s; nothing to clear", in.ID, in.Status)
	}
	if !*flattened {
		return fail("refused: check the %s position and orders on Hyperliquid, flatten by hand any size of this order that the book does not hold, then pass --flattened", in.Coin)
	}
	script := hyperliquidCheckScript
	if sc, ok := scByIDLookup(cfg, in.StrategyID); ok && sc.Script != "" {
		script = sc.Script
	}
	now := tradingNow()
	res, _, err := runHyperliquidRecoverEntryFn(script, in.Coin, in.Cloid, in.StopCloid, in.CreatedAtMs-entryRecoveryFillLookback.Milliseconds(), now.UnixMilli())
	switch {
	case err != nil:
		return fail("refused: the venue does not answer for this order: %v", err)
	case res.Order == nil || res.Account != in.AccountKey:
		return fail("refused: the configured account differs from the account that sent this order")
	case res.Order.Found && !res.Order.Terminal:
		return fail("refused: order %s is still %s on Hyperliquid; cancel it first", res.Order.OrderID, res.Order.Status)
	case !res.Order.Found && now.UnixMilli() <= max(in.ExpiresAfterMs, in.CreatedAtMs+hlCloseResendDelay.Milliseconds()):
		return fail("refused: Hyperliquid can still accept this order; try again in a few minutes")
	}
	if *dryRun {
		fmt.Printf("[dry-run] would clear record %s; nothing is booked\n", in.ID)
		return 0
	}
	ev := entryIntentEvidence{Outcome: "operator_cleared", Detail: "the operator asserted that no size of this order stays open outside the book", VenueOrderID: res.Order.OrderID, OrderStatus: res.Order.Status,
		FilledQty: res.Order.FillQty, AvgPx: res.Order.FillAvgPx, Fee: res.Order.FillFee, ObservedAtMs: now.UnixMilli()}
	if err := store.moveHLSendIntent(in, hlIntentCleared, &ev, ""); err != nil {
		return fail("error clearing record %s: %v", in.ID, err)
	}
	fmt.Printf("Cleared order record %s; nothing was booked, and new entries of %s on %s are allowed again\n", in.ID, in.StrategyID, in.Coin)
	return 0
}

func hlSendIntentStartupLines(store *StateStore) ([]string, error) {
	rows, err := store.unresolvedHLSendIntents()
	if err != nil {
		return nil, err
	}
	var out []string
	for _, in := range rows {
		out = append(out, fmt.Sprintf("[hl-intent] %s: unresolved live order held until venue evidence resolves it: %s", in.StrategyID, in.summary()))
	}
	return out, nil
}
