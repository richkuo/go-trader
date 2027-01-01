package main

import (
	"fmt"
	"math"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

const limitFillExposureEpsilon = 1e-9

type limitFillExposureVerdict int

const (
	limitFillExposureUnreadable limitFillExposureVerdict = iota
	limitFillExposureUnbacked
	limitFillExposureLive
	limitFillExposureHeld
)

type limitFillExposureDecision struct {
	Verdict     limitFillExposureVerdict
	Reason      string
	BookedNet   float64
	SignedDelta float64
	RequiredNet float64
	OnChainNet  float64
	Owners      int
	Legs        int
}

func (d limitFillExposureDecision) adopts() bool {
	return d.Verdict == limitFillExposureLive
}

func hlSignedQty(side string, qty float64) float64 {
	if side == "short" {
		return -qty
	}
	return qty
}

func hyperliquidOnChainNetForCoin(positions []HLPosition, coin string) float64 {
	if coin == "" {
		return 0
	}
	net := 0.0
	for _, p := range positions {
		if p.Coin == coin {
			net += p.Size
		}
	}
	return net
}

func hyperliquidLiveExposureStrategies(strategies []StrategyConfig) []StrategyConfig {
	out := make([]StrategyConfig, 0, len(strategies))
	seen := make(map[string]bool, len(strategies))
	for _, sc := range strategies {
		if sc.Platform != "hyperliquid" {
			continue
		}
		if sc.Type != "perps" && sc.Type != "manual" {
			continue
		}
		if !hyperliquidIsLive(sc.Args) {
			continue
		}
		if seen[sc.ID] {
			continue
		}
		seen[sc.ID] = true
		out = append(out, sc)
	}
	return out
}

func hyperliquidBookedSignedNetForCoin(strategies []StrategyConfig, state *AppState, coin string) float64 {
	if state == nil || coin == "" {
		return 0
	}
	net := 0.0
	for _, sc := range hyperliquidLiveExposureStrategies(strategies) {
		ss := state.Strategies[sc.ID]
		if ss == nil {
			continue
		}
		pos := ss.Positions[coin]
		if pos == nil || pos.Quantity <= 0 {
			continue
		}
		net += hlSignedQty(pos.Side, pos.Quantity)
	}
	return net
}

func hyperliquidLiveOwnersForCoin(strategies []StrategyConfig, coin string) int {
	if coin == "" {
		return 0
	}
	owners := 0
	for _, sc := range hyperliquidLiveExposureStrategies(strategies) {
		if sc.Symbol == coin || hyperliquidSymbol(sc.Args) == coin {
			owners++
		}
	}
	return owners
}

func classifyLimitFillLiveExposure(coin string, bookedNet, signedDelta, onChainNet float64, readErr error, owners int) limitFillExposureDecision {
	d := limitFillExposureDecision{
		BookedNet:   bookedNet,
		SignedDelta: signedDelta,
		OnChainNet:  onChainNet,
		RequiredNet: bookedNet + signedDelta,
		Owners:      owners,
	}
	if readErr != nil {
		d.Verdict = limitFillExposureUnreadable
		d.Reason = fmt.Sprintf("the live Hyperliquid account state could not be read (%v), so the fill has no evidence of live exposure", readErr)
		return d
	}
	if math.Abs(signedDelta) <= limitFillExposureEpsilon {
		d.Verdict = limitFillExposureUnreadable
		d.Reason = "the fill delta is zero, so there is nothing to confirm"
		return d
	}
	if math.Abs(onChainNet) <= limitFillExposureEpsilon {
		d.Verdict = limitFillExposureUnbacked
		d.Reason = fmt.Sprintf("the account holds no %s position at all, so the order's fill of %+.6f is no longer on the exchange", coin, signedDelta)
		return d
	}
	if math.Abs(d.RequiredNet) <= limitFillExposureEpsilon || (d.RequiredNet > 0) != (onChainNet > 0) {
		d.Verdict = limitFillExposureUnbacked
		d.Reason = fmt.Sprintf("the account holds %+.6f where the book would hold %+.6f after this fill, and the two do not agree on direction", onChainNet, d.RequiredNet)
		return d
	}
	if math.Abs(d.RequiredNet) > math.Abs(onChainNet)+limitFillExposureEpsilon {
		d.Verdict = limitFillExposureUnbacked
		d.Reason = fmt.Sprintf("the account holds %+.6f where the book would hold %+.6f after this fill, so the exchange does not carry the exposure the fill claims", onChainNet, d.RequiredNet)
		return d
	}
	d.Verdict = limitFillExposureLive
	return d
}

type hlLiveExposureReader struct {
	held      bool
	fetchedAt time.Time
	positions []HLPosition
	err       error
}

var fetchHyperliquidStateFn = fetchHyperliquidState

func (r *hlLiveExposureReader) fetch() ([]HLPosition, error) {
	r.held = true
	r.fetchedAt = time.Now()
	if sel, use := selectHLBuiltinRead(hyperliquidCheckScript, true); use {
		r.positions, r.err = goHyperliquidExposure(sel)
		return r.positions, r.err
	}
	addr := os.Getenv("HYPERLIQUID_ACCOUNT_ADDRESS")
	if addr == "" {
		r.positions, r.err = nil, fmt.Errorf("HYPERLIQUID_ACCOUNT_ADDRESS is not set")
		return nil, r.err
	}
	_, positions, err := fetchHyperliquidStateFn(addr, feedRestHLLimitExposure)
	if err != nil {
		r.positions, r.err = nil, err
		return nil, err
	}
	r.positions, r.err = positions, nil
	return r.positions, nil
}

func (r *hlLiveExposureReader) snapshotNewerThan(t time.Time) ([]HLPosition, error) {
	if r.held && r.err == nil && r.fetchedAt.After(t) {
		return r.positions, r.err
	}
	return r.fetch()
}

type limitFillExposureKey struct {
	strategyID string
	symbol     string
	orderOID   int64
}

type limitFillExposureSlot struct {
	lastNotifiedAt   time.Time
	notifiedSeverity int
}

type limitFillExposureTracker struct {
	mu      sync.Mutex
	entries map[limitFillExposureKey]*limitFillExposureSlot
}

var limitFillExposureAlerts = &limitFillExposureTracker{}

func limitFillExposureKeyFor(o PendingLimitOrder) limitFillExposureKey {
	return limitFillExposureKey{strategyID: o.StrategyID, symbol: o.Symbol, orderOID: o.OrderOID}
}

func limitFillExposureSeverity(v limitFillExposureVerdict) int {
	switch v {
	case limitFillExposureUnbacked:
		return 2
	case limitFillExposureUnreadable, limitFillExposureHeld:
		return 1
	default:
		return 0
	}
}

func (t *limitFillExposureTracker) Record(k limitFillExposureKey, v limitFillExposureVerdict, now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.entries == nil {
		t.entries = make(map[limitFillExposureKey]*limitFillExposureSlot)
	}
	e := t.entries[k]
	if e == nil {
		e = &limitFillExposureSlot{}
		t.entries[k] = e
	}
	severity := limitFillExposureSeverity(v)
	windowOpen := !e.lastNotifiedAt.IsZero() && now.Sub(e.lastNotifiedAt) < effectiveAlertThrottleInterval()
	if windowOpen && severity <= e.notifiedSeverity {
		return false
	}
	e.lastNotifiedAt = now
	e.notifiedSeverity = severity
	return true
}

func (t *limitFillExposureTracker) Retain(orders []PendingLimitOrder) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.entries) == 0 {
		return
	}
	live := make(map[limitFillExposureKey]bool, len(orders))
	for _, o := range orders {
		live[limitFillExposureKeyFor(o)] = true
	}
	for k := range t.entries {
		if !live[k] {
			delete(t.entries, k)
		}
	}
}

func (t *limitFillExposureTracker) Clear(k limitFillExposureKey) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.entries, k)
}

func (t *limitFillExposureTracker) reset() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.entries = make(map[limitFillExposureKey]*limitFillExposureSlot)
}

func limitFillExposureHeadline(v limitFillExposureVerdict) string {
	switch v {
	case limitFillExposureUnbacked:
		return "limit-order fill NOT booked: the exchange no longer carries it"
	case limitFillExposureHeld:
		return "limit-order fill NOT booked yet: its proof is incomplete"
	}
	return "limit-order fill NOT booked: the account state is unreadable"
}

func limitOperatorMarkerNote(o PendingLimitOrder, markerNew bool) string {
	if !markerNew {
		return ""
	}
	return fmt.Sprintf("• The scheduler recorded durable terminal, off-book proof on this row and marked it as needing an operator. `go-trader manual-clear-limit-row %d --flattened` now accepts it after you flatten the position by hand, and it books nothing\n", o.OrderOID)
}

func limitProofWatermarkUnproven(o PendingLimitOrder, p limitRowProof) bool {
	return p.WatermarkUnproven || limitWatermarkUnproven(o) != ""
}

func limitUnbookableFlattenInstruction(o PendingLimitOrder, p limitRowProof) string {
	if limitProofWatermarkUnproven(o, p) {
		venue := "This pass did not read an executed size for the order from the venue"
		if p.ExecKnown {
			venue = fmt.Sprintf("The venue reports an executed size of %.6f for the order, and the scheduler cannot tell how much of that its book holds", p.Executed)
		}
		return fmt.Sprintf("• The scheduler cannot prove that the %.6f %s fill this row records reached its book, so it states no booked size for this order. %s. Do NOT close the position the scheduler's book holds. Compare the %s position on Hyperliquid with the book: if they match, nothing needs flattening; flatten ONLY size the book does not hold. Then clear the record with `go-trader manual-clear-limit-row %d --flattened` — the command discards the record, books nothing and leaves the ledger as it is\n",
			o.FilledSize, o.Symbol, venue, o.Symbol, o.OrderOID)
	}
	if p.ProvenAboveBooked() {
		unbooked := p.Executed - o.FilledSize
		return fmt.Sprintf("• This order executed %.6f %s and the scheduler booked %.6f of it, so %.6f was never booked. Flatten on Hyperliquid ONLY that unbooked %.6f if it is still open, and do NOT close size the scheduler's book holds. Then clear the record with `go-trader manual-clear-limit-row %d --flattened` — the command books nothing\n",
			p.Executed, o.Symbol, o.FilledSize, unbooked, unbooked, o.OrderOID)
	}
	if p.Proven && p.Settled {
		return fmt.Sprintf("• The venue confirms the %.6f %s fill this row records, so no size from this order is known to be outside the book. Do NOT close the position the scheduler's book holds. Compare the %s position on Hyperliquid with the book: if they match, nothing needs flattening; flatten ONLY size the book does not hold. Then clear the record with `go-trader manual-clear-limit-row %d --flattened` — the command books nothing\n",
			o.FilledSize, o.Symbol, o.Symbol, o.OrderOID)
	}
	return fmt.Sprintf("• This pass did not confirm from the venue the %.6f %s fill this row records. Do NOT close the position the scheduler's book holds. Compare the %s position on Hyperliquid with the book: if they match, nothing needs flattening; flatten ONLY size the book does not hold. Then clear the record with `go-trader manual-clear-limit-row %d --flattened` — the command books nothing\n",
		o.FilledSize, o.Symbol, o.Symbol, o.OrderOID)
}

func limitUnbookableOperatorNote(o PendingLimitOrder, p limitRowProof, markerNew bool) string {
	marked := !o.OperatorRequiredSince.IsZero() && o.OperatorEvidenceJSON != ""
	if !marked && !markerNew {
		return fmt.Sprintf("• The row becomes clearable with `go-trader manual-clear-limit-row %d --flattened` only after the scheduler proves the order is terminal and off the book — cancel the order with `go-trader manual-cancel %s` if it still rests\n", o.OrderOID, o.StrategyID)
	}
	note := ""
	if markerNew {
		note = "• The scheduler recorded durable terminal, off-book proof on this row and marked it as needing an operator\n"
	}
	return note + limitUnbookableFlattenInstruction(o, p)
}

func formatLimitFillExposureDM(o PendingLimitOrder, exchangeFill float64, d limitFillExposureDecision, markerNew bool) string {
	var b strings.Builder
	if d.Verdict == limitFillExposureUnbacked {
		fmt.Fprintf(&b, "🚨 **LIMIT FILL REFUSED — NO LIVE EXPOSURE: %s**\n", killSwitchLimitOrderLabel(o))
		fmt.Fprintf(&b, "The order reports a filled size of %.6f %s and the book holds %.6f, but %s.\n",
			exchangeFill, o.Symbol, o.FilledSize, d.Reason)
		b.WriteString("• Order fill history never changes after a fill, so it is NOT evidence that the position is still open — the live account state is\n")
		b.WriteString("• The scheduler booked NOTHING and armed NO protection, so it does not report a position that is not on the exchange\n")
		b.WriteString("• The queue row is KEPT as the recovery record, because no automatic path may delete a row carrying an unbooked fill\n")
		if d.Owners > 1 {
			fmt.Fprintf(&b, "• %d live strategies share %s, so the account's net size cannot be attributed to this order on its own and the check refuses rather than guesses\n", d.Owners, o.Symbol)
		}
		b.WriteString(limitOperatorMarkerNote(o, markerNew))
		if !o.OperatorRequiredSince.IsZero() && o.OperatorEvidenceJSON != "" {
			fmt.Fprintf(&b, "• If you already flattened this position by hand, clear the record with `go-trader manual-clear-limit-row %d --flattened` — the row carries terminal, off-book proof, so the command accepts it and books nothing. Until you run it, this alert repeats every %s\n",
				o.OrderOID, effectiveAlertThrottleInterval())
		} else {
			fmt.Fprintf(&b, "• The row becomes clearable with `go-trader manual-clear-limit-row %d --flattened` only after the scheduler proves the order is terminal and off the book; until then this alert repeats every %s\n",
				o.OrderOID, effectiveAlertThrottleInterval())
		}
		if d.Legs > 1 {
			fmt.Fprintf(&b, "• %d pending limit fills on %s are decided TOGETHER, because the account's net size for a coin cannot be attributed to one order — the exchange must back every one of them or the scheduler books none, so the outcome never depends on the order the rows are read in\n", d.Legs, o.Symbol)
			fmt.Fprintf(&b, "• If these positions ARE open on Hyperliquid, check that the account holds %+.6f or more of %s in the same direction across every live leg — the scheduler adopts them all on the next cycle once it does",
				d.RequiredNet, o.Symbol)
		} else {
			fmt.Fprintf(&b, "• If the position IS open on Hyperliquid, check that the account holds %+.6f or more of %s in the same direction — the scheduler adopts the fill on the next cycle once it does",
				d.RequiredNet, o.Symbol)
		}
		return b.String()
	}
	fmt.Fprintf(&b, "⚠️ **Limit fill deferred — account state unreadable: %s**\n", killSwitchLimitOrderLabel(o))
	fmt.Fprintf(&b, "The order reports a filled size of %.6f %s and the book holds %.6f, but %s.\n",
		exchangeFill, o.Symbol, o.FilledSize, d.Reason)
	b.WriteString("• The scheduler booked NOTHING and deleted NOTHING — the queue row is kept and the decision is deferred\n")
	b.WriteString("• The reconciler retries every cycle and adopts the fill as soon as it can confirm the exposure on the exchange\n")
	b.WriteString(limitOperatorMarkerNote(o, markerNew))
	b.WriteString("• Check that HYPERLIQUID_ACCOUNT_ADDRESS is set and that the Hyperliquid info endpoint is reachable")
	return b.String()
}

func reportLimitFillExposureRefusal(notifier *MultiNotifier, o PendingLimitOrder, exchangeFill float64, d limitFillExposureDecision, now time.Time, markerNew bool) string {
	fmt.Printf("[CRITICAL] limit: %s %s: exchange fill %.6f, book %.6f — %s\n",
		limitFillExposureHeadline(d.Verdict), killSwitchLimitOrderLabel(o), exchangeFill, o.FilledSize, d.Reason)
	if !limitFillExposureAlerts.Record(limitFillExposureKeyFor(o), d.Verdict, now) && !markerNew {
		return ""
	}
	msg := formatLimitFillExposureDM(o, exchangeFill, d, markerNew)
	if notifier != nil && notifier.HasBackends() {
		notifier.SendOwnerDM(msg)
	}
	return msg
}

func formatLimitFillHeldDM(o PendingLimitOrder, p limitRowProof, reason string, markerNew bool) string {
	var b strings.Builder
	unproven := limitProofWatermarkUnproven(o, p)
	switch {
	case unproven && p.ExecKnown:
		fmt.Fprintf(&b, "⚠️ **Limit row NOT finalized: %s**\n", killSwitchLimitOrderLabel(o))
		fmt.Fprintf(&b, "Strategy %s, coin %s, order %d: the venue reports an executed size of %.6f and the row records a fill of %.6f that the scheduler cannot prove its book holds, so the scheduler states no booked size and cannot book or finalize the row: %s.\n",
			o.StrategyID, o.Symbol, o.OrderOID, p.Executed, o.FilledSize, reason)
	case unproven:
		fmt.Fprintf(&b, "⚠️ **Limit row NOT finalized: %s**\n", killSwitchLimitOrderLabel(o))
		fmt.Fprintf(&b, "Strategy %s, coin %s, order %d: this pass did not read an executed size for the order from the venue, and the row records a fill of %.6f that the scheduler cannot prove its book holds, so the scheduler cannot book or finalize the row: %s.\n",
			o.StrategyID, o.Symbol, o.OrderOID, o.FilledSize, reason)
	case p.ProvenAboveBooked():
		fmt.Fprintf(&b, "⚠️ **Limit fill NOT booked: %s**\n", killSwitchLimitOrderLabel(o))
		fmt.Fprintf(&b, "Strategy %s, coin %s, order %d: the venue reports an executed size of %.6f where the book holds %.6f, and the scheduler cannot book the difference: %s.\n",
			o.StrategyID, o.Symbol, o.OrderOID, p.Executed, o.FilledSize, reason)
	case p.Proven && p.Settled:
		fmt.Fprintf(&b, "⚠️ **Limit row NOT finalized: %s**\n", killSwitchLimitOrderLabel(o))
		fmt.Fprintf(&b, "Strategy %s, coin %s, order %d: the venue proves an executed size of %.6f, equal to the fill the row records, but the scheduler cannot finalize the row: %s.\n",
			o.StrategyID, o.Symbol, o.OrderOID, p.Executed, reason)
	case p.ExecKnown:
		fmt.Fprintf(&b, "⚠️ **Limit row NOT finalized: %s**\n", killSwitchLimitOrderLabel(o))
		fmt.Fprintf(&b, "Strategy %s, coin %s, order %d: the venue reports an executed size of %.6f where the row records a fill of %.6f, and the scheduler cannot finalize the row: %s.\n",
			o.StrategyID, o.Symbol, o.OrderOID, p.Executed, o.FilledSize, reason)
	default:
		fmt.Fprintf(&b, "⚠️ **Limit row NOT finalized: %s**\n", killSwitchLimitOrderLabel(o))
		fmt.Fprintf(&b, "Strategy %s, coin %s, order %d: this pass did not read an executed size for the order from the venue, the row records a fill of %.6f, and the scheduler cannot finalize the row: %s.\n",
			o.StrategyID, o.Symbol, o.OrderOID, o.FilledSize, reason)
	}
	b.WriteString("• The scheduler booked NOTHING and deleted NOTHING — the queue row stays as the recovery record\n")
	switch {
	case p.Permanent:
		b.WriteString("• The venue no longer retains the fills of this order, so automatic booking cannot succeed\n")
	case p.Unbookable != "":
		if p.Proven {
			b.WriteString("• Retrying cannot change this while the book stays as it is: the venue proof is complete and the scheduler's own book refuses the row, so no automatic path books or finalizes it\n")
		} else {
			b.WriteString("• Retrying cannot change this while the book stays as it is: the scheduler's own book refuses the row whatever the venue reports, so no automatic path books or finalizes it\n")
		}
		if p.Hold != "" {
			fmt.Fprintf(&b, "• Until the row is resolved, no other limit fill on %s is booked\n", o.Symbol)
		} else {
			fmt.Fprintf(&b, "• This row does not hold the other limit fills on %s: each still books when live exposure backs every pending fill on the coin\n", o.Symbol)
		}
		b.WriteString(limitUnbookableOperatorNote(o, p, markerNew))
	default:
		b.WriteString("• The reconciler retries every cycle and books the fill once its complete history matches the order and live exposure supports it\n")
	}
	if p.Unbookable == "" {
		b.WriteString(limitOperatorMarkerNote(o, markerNew))
	}
	fmt.Fprintf(&b, "This alert repeats at most once every %s for this order.", effectiveAlertThrottleInterval())
	return b.String()
}

func reportLimitFillHeld(notifier *MultiNotifier, o PendingLimitOrder, p limitRowProof, reason string, now time.Time, markerNew bool) string {
	headline := limitFillExposureHeadline(limitFillExposureHeld)
	if p.Unbookable != "" {
		headline = "limit-order row held for an operator: the scheduler's own book refuses it"
	}
	venue := "venue executed size not read this pass"
	if p.ExecKnown {
		venue = fmt.Sprintf("venue executed %.6f", p.Executed)
	}
	recorded := fmt.Sprintf("book %.6f", o.FilledSize)
	if limitProofWatermarkUnproven(o, p) {
		recorded = fmt.Sprintf("row records an unproven %.6f", o.FilledSize)
	}
	fmt.Printf("[WARN] limit: %s %s: %s, %s — %s\n",
		headline, killSwitchLimitOrderLabel(o), venue, recorded, reason)
	if !limitFillExposureAlerts.Record(limitFillExposureKeyFor(o), limitFillExposureHeld, now) && !markerNew {
		return ""
	}
	msg := formatLimitFillHeldDM(o, p, reason, markerNew)
	if notifier != nil && notifier.HasBackends() {
		notifier.SendOwnerDM(msg)
	}
	return msg
}

type limitFillCandidate struct {
	order           PendingLimitOrder
	sc              StrategyConfig
	logger          *StrategyLogger
	status          HyperliquidLimitOrderStatus
	proof           limitRowProof
	polledAt        time.Time
	hasFill         bool
	avgPx           float64
	signedDelta     float64
	resolveATR      bool
	entryATR        float64
	refused         bool
	refusalDecision limitFillExposureDecision
	applyFailed     bool
	blocked         string
	adopted         bool
	booked          int
	finalized       bool
	committed       bool
	binding         string
	commitFailed    bool
	review          bool
	positions       []HLPosition
	readErr         error
}

func applyLimitExposureOperatorRequired(store *StateStore, c *limitFillCandidate, now time.Time) bool {
	if c == nil || store == nil || c.finalized {
		return false
	}
	unbacked := c.refused && c.refusalDecision.Verdict == limitFillExposureUnbacked
	unbookable := c.proof.Unbookable != ""
	if limitOperatorRequiredWarranted(c.proof) && (c.proof.Permanent || unbacked || unbookable) {
		reason := c.proof.Hold
		if unbookable {
			reason = c.proof.Unbookable
		}
		if unbacked {
			reason = c.refusalDecision.Reason
		}
		return recordLimitOperatorRequired(store, &c.order, c.proof, reason, now)
	}
	if c.adopted || c.proof.CertainForPeers() {
		clearLimitOperatorRequired(store, &c.order)
	}
	return false
}

func applyCoinLimitFills(
	state *AppState,
	cfg *Config,
	store *StateStore,
	mu *sync.RWMutex,
	coin string,
	rows []*limitFillCandidate,
	totalDelta, onChainNet float64,
	readErr error,
	owners int,
	now time.Time,
) (limitFillExposureDecision, []int, []error, error) {
	mu.Lock()
	defer mu.Unlock()
	decision := classifyLimitFillLiveExposure(coin,
		hyperliquidBookedSignedNetForCoin(cfg.Strategies, state, coin),
		totalDelta, onChainNet, readErr, owners)
	decision.Legs = len(rows)
	if !decision.adopts() {
		return decision, nil, nil, nil
	}
	trades := make([]int, len(rows))
	errs := make([]error, len(rows))
	staged := make(map[string]*StrategyState)
	captured := make(map[string]*[]ReplayDecision)
	var bookIDs []string
	var marks []limitFillWatermark
	var markRows []*limitFillCandidate
	for i, r := range rows {
		id := r.order.StrategyID
		st := staged[id]
		if st == nil {
			live := state.Strategies[id]
			if live == nil {
				errs[i] = fmt.Errorf("strategy state for %q not found", id)
				continue
			}
			st = cloneQuoteStrategy(live)
			st.deferTradePersist = true
			buf := []ReplayDecision{}
			st.replayCapture = &buf
			staged[id] = st
			captured[id] = &buf
		}
		trades[i], errs[i] = applyLimitFillProgressTo(st, r.sc, r.order, r.proof.Executed,
			r.avgPx, r.status.Fee, r.entryATR, resolveATRMethod(r.sc, cfg), now)
		if errs[i] != nil {
			continue
		}
		marks = append(marks, limitFillWatermark{
			ID: r.order.ID, OrderOID: r.order.OrderOID, StrategyID: id, Symbol: r.order.Symbol, Side: r.order.Side,
			PriorFilled: r.order.FilledSize, PriorAvgPx: r.order.AvgFillPrice, PriorFee: r.order.FillFee,
			PriorVersion: r.order.FillProofVersion, PriorBinding: r.order.FillProofBinding,
			Filled: r.proof.Executed, AvgPx: r.avgPx, Fee: r.status.Fee,
		})
		markRows = append(markRows, r)
		r.committed = true
		if !containsString(bookIDs, id) {
			bookIDs = append(bookIDs, id)
		}
	}
	if len(marks) == 0 {
		return decision, trades, errs, nil
	}
	sort.Strings(bookIDs)
	books := make([]*StrategyState, 0, len(bookIDs))
	for _, id := range bookIDs {
		books = append(books, staged[id])
	}
	if err := store.CommitLimitFillAdoption(books, marks); err != nil {
		for _, r := range rows {
			r.committed = false
		}
		for _, r := range markRows {
			r.commitFailed = true
		}
		return decision, trades, errs, err
	}
	for i, r := range markRows {
		r.binding = marks[i].Binding
		fmt.Printf("[limit] committed fill: %s %s %.6f %s (was %.6f) @ $%.4f fee $%.4f (oid=%d)\n",
			r.order.StrategyID, r.order.Side, marks[i].Filled, r.order.Symbol, marks[i].PriorFilled, marks[i].AvgPx, marks[i].Fee, r.order.OrderOID)
	}
	for _, id := range bookIDs {
		live := state.Strategies[id]
		st := staged[id]
		st.deferTradePersist = live.deferTradePersist
		st.replayCapture = live.replayCapture
		*live = *st
		for _, d := range *captured[id] {
			recordReplayDecision(live, d.DecisionType, d.Symbol, d.Side, d.Quantity, d.ReferencePrice, d.CloseReason, d.DecidedAt, d.EntryATR, d.Regime)
		}
	}
	return decision, trades, errs, nil
}
