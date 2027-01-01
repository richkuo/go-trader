package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"trading-scheduler/internal/ordersafety"
)

const (
	robinhoodAttemptSubmitting = "submitting"
	robinhoodAttemptOpen       = "open"
	robinhoodAttemptUnknown    = "unknown"
	robinhoodAttemptSettling   = "settling"
	robinhoodAttemptSettled    = "settled"
	robinhoodAttemptNoFill     = "no_fill"
)

const (
	robinhoodOriginSignal         = "signal"
	robinhoodOriginCircuitBreaker = "circuit_breaker"
	robinhoodOriginKillSwitch     = "kill_switch"
)

const (
	robinhoodOutcomeFilled           = "filled"
	robinhoodOutcomePartiallyFilled  = "partially_filled"
	robinhoodOutcomeNoFill           = "no_fill"
	robinhoodOutcomeRejected         = "rejected"
	robinhoodOutcomeNotSent          = "not_sent"
	robinhoodOutcomeNotFound         = "not_found"
	robinhoodOutcomeOpen             = "open"
	robinhoodOutcomeUnknown          = "unknown"
	robinhoodOutcomeInconsistent     = "inconsistent"
	robinhoodOutcomeAlreadyFlat      = "already_flat"
	robinhoodOutcomeOperatorAttested = "operator_attested_no_order"
)

const robinhoodOrderRequestVersion = 1

const robinhoodSizedSellRequestVersion = 2

const robinhoodEmergencySellRequestVersion = 3

const robinhoodQtyTolerance = 1e-9

const robinhoodHoldReminderInterval = time.Hour

var robinhoodResolveFn = resolveRobinhoodOrder

type robinhoodOrderAttempt struct {
	AttemptID      string
	StrategyID     string
	AccountKey     string
	Symbol         string
	Origin         string
	Side           string
	RefID          string
	VenueOrderID   string
	VenueAccountID string
	Status         string
	RequestJSON    string
	EvidenceJSON   string
	HoldReason     string
	ConfirmedQty   float64
	ConfirmedAvgPx float64
	ConfirmedFee   float64
	AppliedQty     float64
	AppliedFee     float64
	SettlementSeq  int64
	CreatedAtMs    int64
	UpdatedAtMs    int64

	durableStatus string
	multiBook     bool
}

func (a *robinhoodOrderAttempt) unresolved() bool {
	return a != nil && robinhoodAttemptState(a.Status).Unresolved()
}

func robinhoodAttemptState(status string) ordersafety.State {
	switch status {
	case robinhoodAttemptSubmitting:
		return ordersafety.Submitting
	case robinhoodAttemptOpen, robinhoodAttemptUnknown:
		return ordersafety.Waiting
	case robinhoodAttemptSettling:
		return ordersafety.Settling
	case robinhoodAttemptSettled, robinhoodAttemptNoFill:
		return ordersafety.Final
	}
	return ordersafety.StateUnreadable
}

func robinhoodAttemptStatusRank(status string) int {
	switch robinhoodAttemptState(status) {
	case ordersafety.Submitting:
		return 0
	case ordersafety.Waiting:
		return 1
	case ordersafety.Settling:
		return 2
	case ordersafety.Final:
		return 3
	}
	return -1
}

func robinhoodOrderOperation(side string) ordersafety.Operation {
	if side == "sell" {
		return ordersafety.ReduceClose
	}
	return ordersafety.Entry
}

func (a *robinhoodOrderAttempt) admits(side string) bool {
	prior := ordersafety.PriorClear
	if a != nil {
		prior = ordersafety.PriorUnresolved
	}
	return rhOrderRules.Admit(robinhoodOrderOperation(side), prior) == ordersafety.Proceed
}

func robinhoodAttemptSummary(a *robinhoodOrderAttempt) string {
	if a == nil {
		return ""
	}
	out := fmt.Sprintf("%s %s %s %s status=%s ref_id=%s", a.AttemptID, a.Origin, a.Side, a.Symbol, a.Status, a.RefID)
	if a.VenueOrderID != "" {
		out += " order=" + a.VenueOrderID
	}
	if a.HoldReason != "" {
		out += " hold=" + a.HoldReason
	}
	return out
}

type robinhoodOrderGuard struct {
	Attempts map[string]*robinhoodOrderAttempt
}

func newRobinhoodOrderGuard() *robinhoodOrderGuard {
	return &robinhoodOrderGuard{Attempts: make(map[string]*robinhoodOrderAttempt)}
}

func (g *robinhoodOrderGuard) sortedAttemptIDs() []string {
	if g == nil {
		return nil
	}
	ids := make([]string, 0, len(g.Attempts))
	for id := range g.Attempts {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

type robinhoodOrderRequest struct {
	Version           int               `json:"version"`
	Origin            string            `json:"origin"`
	Side              string            `json:"side"`
	Signal            int               `json:"signal,omitempty"`
	SignalStr         string            `json:"signal_str,omitempty"`
	CloseFraction     float64           `json:"close_fraction,omitempty"`
	AmountUSD         float64           `json:"amount_usd,omitempty"`
	Quantity          float64           `json:"quantity,omitempty"`
	Price             float64           `json:"price,omitempty"`
	PrevPositionID    string            `json:"prev_position_id,omitempty"`
	PrevPosSide       string            `json:"prev_pos_side,omitempty"`
	PrevPosQty        float64           `json:"prev_pos_qty,omitempty"`
	ExpectedAccountID string            `json:"expected_account_id,omitempty"`
	CloseKind         string            `json:"close_kind,omitempty"`
	SoleOwner         bool              `json:"sole_owner,omitempty"`
	Result            json.RawMessage   `json:"result,omitempty"`
	Hurst             HurstGateDecision `json:"hurst"`
	Peers             []string          `json:"peers,omitempty"`
	BudgetMs          int64             `json:"budget_ms"`
	SpawnedAtMs       int64             `json:"spawned_at_ms,omitempty"`
	Script            string            `json:"script"`
}

type robinhoodOrderEvidenceRecord struct {
	Outcome           string                        `json:"outcome"`
	Detail            string                        `json:"detail,omitempty"`
	Order             RobinhoodOrderEvidence        `json:"order"`
	Cancel            RobinhoodOrderCancel          `json:"cancel"`
	RequestedQuantity float64                       `json:"requested_quantity,omitempty"`
	Sizing            *RobinhoodSellSizing          `json:"sizing,omitempty"`
	BuySizing         *RobinhoodBuySizing           `json:"buy_sizing,omitempty"`
	SellPrice         *RobinhoodSellPrice           `json:"sell_price,omitempty"`
	AccountID         string                        `json:"account_id,omitempty"`
	ObservedAtMs      int64                         `json:"observed_at_ms"`
	Operator          *robinhoodOperatorAttestation `json:"operator,omitempty"`
}

type robinhoodOperatorAttestation struct {
	OperatorID      string          `json:"operator_id"`
	Command         string          `json:"command"`
	PriorStatus     string          `json:"prior_status"`
	PriorHoldReason string          `json:"prior_hold_reason,omitempty"`
	PriorEvidence   json.RawMessage `json:"prior_evidence,omitempty"`
}

func marshalRobinhoodJSON(v interface{}) string {
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(b)
}

func parseRobinhoodOrderRequest(a *robinhoodOrderAttempt) (robinhoodOrderRequest, error) {
	var req robinhoodOrderRequest
	if a == nil || strings.TrimSpace(a.RequestJSON) == "" {
		return req, fmt.Errorf("attempt has no frozen request")
	}
	if err := json.Unmarshal([]byte(a.RequestJSON), &req); err != nil {
		return req, fmt.Errorf("frozen request is unreadable: %w", err)
	}
	switch req.Version {
	case robinhoodOrderRequestVersion:
	case robinhoodSizedSellRequestVersion:
		if req.Side != "sell" || req.Origin != robinhoodOriginSignal || (a.Side != "" && a.Side != req.Side) || (a.Origin != "" && a.Origin != req.Origin) {
			return req, fmt.Errorf("frozen request version %d is for a signal sell, not %s %s", req.Version, req.Origin, req.Side)
		}
		if req.CloseKind != robinhoodCloseKindWhole && req.CloseKind != robinhoodCloseKindPartial {
			return req, fmt.Errorf("frozen request version %d has close kind %q, not whole or partial", req.Version, req.CloseKind)
		}
	case robinhoodEmergencySellRequestVersion:
		if req.Side != "sell" || (req.Origin != robinhoodOriginCircuitBreaker && req.Origin != robinhoodOriginKillSwitch) || (a.Side != "" && a.Side != req.Side) || (a.Origin != "" && a.Origin != req.Origin) {
			return req, fmt.Errorf("frozen request version %d is for an emergency sell, not %s %s", req.Version, req.Origin, req.Side)
		}
		if req.CloseKind != robinhoodCloseKindEmergency || req.SoleOwner {
			return req, fmt.Errorf("frozen request version %d has close kind %q and sole owner %v, not an emergency close", req.Version, req.CloseKind, req.SoleOwner)
		}
		if !(req.Quantity > 0) || !robinhoodFinite(req.Quantity) {
			return req, fmt.Errorf("frozen request version %d asks %v, not a finite positive quantity", req.Version, req.Quantity)
		}
	default:
		return req, fmt.Errorf("frozen request version %d is not %d, %d or %d", req.Version, robinhoodOrderRequestVersion, robinhoodSizedSellRequestVersion, robinhoodEmergencySellRequestVersion)
	}
	return req, nil
}

func robinhoodIsSizedSell(a *robinhoodOrderAttempt) bool {
	req, err := parseRobinhoodOrderRequest(a)
	return err == nil && (req.Version == robinhoodSizedSellRequestVersion || req.Version == robinhoodEmergencySellRequestVersion)
}

func robinhoodQtyClose(a, b float64) bool {
	return math.Abs(a-b) <= robinhoodQtyTolerance*math.Max(math.Max(math.Abs(a), math.Abs(b)), 1e-18)
}

func robinhoodFinite(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0)
}

func checkRobinhoodSellSizing(sz *RobinhoodSellSizing, req robinhoodOrderRequest, res *RobinhoodExecuteResult) (*RobinhoodSellSizing, error) {
	if sz == nil {
		return nil, fmt.Errorf("the sell result has no sizing echo")
	}
	for _, v := range []float64{sz.AskedQuantity, sz.AccountQuantity, sz.AccountAvailable, sz.SentQuantity, sz.MinOrderSize, sz.QuantityIncrement, sz.MaxOrderSize, sz.ResidueQuantity} {
		if !robinhoodFinite(v) {
			return nil, fmt.Errorf("the sizing echo holds a non-finite number")
		}
	}
	r, a, sent, m, inc, x := req.Quantity, sz.AccountAvailable, sz.SentQuantity, sz.MinOrderSize, sz.QuantityIncrement, sz.MaxOrderSize
	tol := robinhoodQtyTolerance
	switch {
	case !(r > 0) || !robinhoodFinite(r):
		return nil, fmt.Errorf("the frozen ask %v is not a finite positive quantity", r)
	case !(sz.AskedQuantity > 0) || !robinhoodQtyClose(sz.AskedQuantity, r):
		return nil, fmt.Errorf("the sizing asked %.10g, the frozen request %.10g", sz.AskedQuantity, r)
	case sz.CloseKind != req.CloseKind:
		return nil, fmt.Errorf("the sizing close kind %q differs from the frozen %q", sz.CloseKind, req.CloseKind)
	case sz.SoleOwner != req.SoleOwner:
		return nil, fmt.Errorf("the sizing sole-owner flag %v differs from the frozen %v", sz.SoleOwner, req.SoleOwner)
	case a < 0 || !(sent > 0) || m < 0 || !(inc > 0) || x < 0:
		return nil, fmt.Errorf("the sizing has an out-of-range value (available %.10g, sent %.10g, min %.10g, increment %.10g, max %.10g)", a, sent, m, inc, x)
	case req.Version == robinhoodEmergencySellRequestVersion && !(sz.AccountQuantity > 0):
		return nil, fmt.Errorf("the emergency sizing has no total account quantity")
	case sz.AccountQuantity > 0 && a > sz.AccountQuantity*(1+tol):
		return nil, fmt.Errorf("the available %.10g is above the total account quantity %.10g", a, sz.AccountQuantity)
	case sent > a*(1+tol):
		return nil, fmt.Errorf("the sent %.10g is above the available %.10g", sent, a)
	case sent < m*(1-tol):
		return nil, fmt.Errorf("the sent %.10g is below the venue minimum %.10g", sent, m)
	case x > 0 && sent > x*(1+tol):
		return nil, fmt.Errorf("the sent %.10g is above the venue maximum %.10g", sent, x)
	}
	if sz.Swept {
		if !req.SoleOwner || req.CloseKind != robinhoodCloseKindWhole || !(sent > r) || !(sent-r < m+tol*sent) {
			return nil, fmt.Errorf("the sizing reports a sweep of %.10g over the ask %.10g that the sole-owner whole-close rule (minimum %.10g) does not allow", sent, r, m)
		}
	} else if sent > r*(1+tol) {
		return nil, fmt.Errorf("the sent %.10g is above the ask %.10g without a sweep", sent, r)
	}
	if res != nil {
		if !robinhoodQtyClose(res.RequestedQuantity, sent) {
			return nil, fmt.Errorf("the result's requested_quantity %.10g differs from the sent %.10g", res.RequestedQuantity, sent)
		}
		if raw := strings.TrimSpace(res.Order.Quantity); raw != "" {
			q, err := strconv.ParseFloat(raw, 64)
			if err != nil || !robinhoodFinite(q) || !robinhoodQtyClose(q, sent) {
				return nil, fmt.Errorf("the venue order quantity %q differs from the sent %.10g", raw, sent)
			}
		}
	}
	out := *sz
	out.Capped = !robinhoodQtyClose(sent, r)
	out.AccountShort = a < r*(1-tol)
	return &out, nil
}

func robinhoodEvidenceRecordOf(a *robinhoodOrderAttempt) (robinhoodOrderEvidenceRecord, bool) {
	var ev robinhoodOrderEvidenceRecord
	if a == nil || strings.TrimSpace(a.EvidenceJSON) == "" {
		return ev, false
	}
	if json.Unmarshal([]byte(a.EvidenceJSON), &ev) != nil {
		return robinhoodOrderEvidenceRecord{}, false
	}
	return ev, true
}

func robinhoodEvidenceSizing(a *robinhoodOrderAttempt) *RobinhoodSellSizing {
	ev, ok := robinhoodEvidenceRecordOf(a)
	if !ok {
		return nil
	}
	return ev.Sizing
}

func robinhoodEvidencePricing(a *robinhoodOrderAttempt) (*RobinhoodBuySizing, *RobinhoodSellPrice) {
	ev, ok := robinhoodEvidenceRecordOf(a)
	if !ok {
		return nil, nil
	}
	return ev.BuySizing, ev.SellPrice
}

func sanitizeHurstForJSON(d HurstGateDecision) HurstGateDecision {
	if math.IsNaN(d.H) || math.IsInf(d.H, 0) {
		d.H = 0
		d.HKnown = false
	}
	if math.IsNaN(d.SizeMult) || math.IsInf(d.SizeMult, 0) {
		d.SizeMult = 0
	}
	return d
}

var robinhoodUsername = func() string {
	return os.Getenv("ROBINHOOD_USERNAME")
}

func robinhoodAccountKey() string {
	return robinhoodAccountKeyFor(robinhoodUsername())
}

func robinhoodAccountKeyFor(username string) string {
	user := strings.ToLower(strings.TrimSpace(username))
	if user == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("go-trader/robinhood-username/v1:" + user))
	return "robinhood:user-" + hex.EncodeToString(sum[:8])
}

func newRobinhoodAttemptID() (string, error) {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "rh-" + hex.EncodeToString(b[:]), nil
}

func newRobinhoodRefID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32], nil
}

var robinhoodCoinLocks sync.Map

func tryLockRobinhoodCoin(accountKey, coin string) (func(), bool) {
	v, _ := robinhoodCoinLocks.LoadOrStore(accountKey+"|"+coin, &sync.Mutex{})
	m := v.(*sync.Mutex)
	if !m.TryLock() {
		return nil, false
	}
	var once sync.Once
	return func() { once.Do(m.Unlock) }, true
}

func isRobinhoodLiveSpot(sc StrategyConfig) bool {
	return sc.Platform == "robinhood" && sc.Type == "spot" && robinhoodIsLive(sc.Args)
}

func robinhoodUnresolvedForCoinLocked(state *AppState, accountKey, coin string) *robinhoodOrderAttempt {
	if state == nil {
		return nil
	}
	ids := make([]string, 0, len(state.Strategies))
	for id := range state.Strategies {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		s := state.Strategies[id]
		if s == nil || s.RobinhoodOrders == nil {
			continue
		}
		for _, aid := range s.RobinhoodOrders.sortedAttemptIDs() {
			a := s.RobinhoodOrders.Attempts[aid]
			if a.unresolved() && a.Symbol == coin {
				return a
			}
		}
	}
	return nil
}

func robinhoodUnresolvedAttemptsLocked(state *AppState) []*robinhoodOrderAttempt {
	var out []*robinhoodOrderAttempt
	if state == nil {
		return nil
	}
	for _, s := range state.Strategies {
		if s == nil || s.RobinhoodOrders == nil {
			continue
		}
		for _, a := range s.RobinhoodOrders.Attempts {
			if a.unresolved() {
				out = append(out, a)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAtMs != out[j].CreatedAtMs {
			return out[i].CreatedAtMs < out[j].CreatedAtMs
		}
		return out[i].AttemptID < out[j].AttemptID
	})
	return out
}

type robinhoodOrderClass int

const (
	robinhoodOrderConfirmed robinhoodOrderClass = iota
	robinhoodOrderNoFill
	robinhoodOrderOpen
	robinhoodOrderUnknown
	robinhoodOrderInconsistent
)

func (c robinhoodOrderClass) String() string {
	switch c {
	case robinhoodOrderConfirmed:
		return "confirmed fill"
	case robinhoodOrderNoFill:
		return "no fill"
	case robinhoodOrderOpen:
		return "open"
	case robinhoodOrderInconsistent:
		return "inconsistent"
	}
	return "unknown"
}

func (c robinhoodOrderClass) evidence() ordersafety.Evidence {
	switch c {
	case robinhoodOrderConfirmed:
		return ordersafety.Filled
	case robinhoodOrderNoFill:
		return ordersafety.Absent
	case robinhoodOrderOpen:
		return ordersafety.Working
	}
	return ordersafety.Unproven
}

func confirmRobinhoodFill(fill *RobinhoodFill, requestedQty float64) error {
	if fill == nil {
		return fmt.Errorf("venue returned no confirmed fill")
	}
	if !(fill.AvgPx > 0) || math.IsInf(fill.AvgPx, 0) {
		return fmt.Errorf("venue fill price %v is not a finite positive number", fill.AvgPx)
	}
	if !(fill.Quantity > 0) || math.IsInf(fill.Quantity, 0) {
		return fmt.Errorf("venue fill quantity %v is not a finite positive number", fill.Quantity)
	}
	if strings.TrimSpace(fill.OID) == "" {
		return fmt.Errorf("venue fill has no order id")
	}
	if math.IsNaN(fill.Fee) || math.IsInf(fill.Fee, 0) || fill.Fee < 0 {
		return fmt.Errorf("venue fill fee %v is not a finite non-negative number", fill.Fee)
	}
	if requestedQty > 0 && fill.Quantity > requestedQty*(1+robinhoodQtyTolerance) {
		return fmt.Errorf("venue fill quantity %.10g is above the requested %.10g", fill.Quantity, requestedQty)
	}
	return nil
}

func classifyRobinhoodOrderOutcome(res *RobinhoodExecuteResult, runErr error, a *robinhoodOrderAttempt, requestedQty float64) (robinhoodOrderClass, string) {
	if res == nil {
		if runErr != nil {
			return robinhoodOrderUnknown, fmt.Sprintf("the order operation gave no readable result: %v", runErr)
		}
		return robinhoodOrderUnknown, "the order operation gave no result"
	}
	if a != nil {
		if res.RefID != "" && res.RefID != a.RefID {
			return robinhoodOrderUnknown, fmt.Sprintf("the result names ref_id %q, the attempt %q", res.RefID, a.RefID)
		}
		if res.Order.RefID != "" && res.Order.RefID != a.RefID {
			return robinhoodOrderUnknown, fmt.Sprintf("the venue order carries ref_id %q, the attempt %q", res.Order.RefID, a.RefID)
		}
		if a.VenueOrderID != "" && res.Order.ID != "" && res.Order.ID != a.VenueOrderID {
			return robinhoodOrderUnknown, fmt.Sprintf("the venue order id %q differs from the recorded %q", res.Order.ID, a.VenueOrderID)
		}
		if a.VenueAccountID != "" && res.AccountID != "" && res.AccountID != a.VenueAccountID {
			return robinhoodOrderUnknown, "the venue account differs from the attempt's account"
		}
		if req, err := parseRobinhoodOrderRequest(a); err == nil && req.ExpectedAccountID != "" && res.AccountID != "" && res.AccountID != req.ExpectedAccountID {
			return robinhoodOrderUnknown, "the venue account differs from the account the attempt was frozen for"
		}
	}
	sizedSell := robinhoodIsSizedSell(a)
	detail := strings.TrimSpace(res.Error)
	switch res.OrderOutcome {
	case robinhoodOutcomeFilled, robinhoodOutcomePartiallyFilled:
		if runErr != nil || res.Error != "" {
			return robinhoodOrderUnknown, fmt.Sprintf("outcome %s arrived with an error (%v %s)", res.OrderOutcome, runErr, res.Error)
		}
		var fill *RobinhoodFill
		if res.Execution != nil {
			fill = res.Execution.Fill
		}
		req := res.RequestedQuantity
		if !(req > 0) {
			req = requestedQty
		}
		if err := confirmRobinhoodFill(fill, req); err != nil {
			return robinhoodOrderUnknown, fmt.Sprintf("outcome %s without a usable fill: %v", res.OrderOutcome, err)
		}
		if res.Order.ID != "" && fill.OID != res.Order.ID {
			return robinhoodOrderUnknown, fmt.Sprintf("the fill order id %q differs from the venue order %q", fill.OID, res.Order.ID)
		}
		if a != nil && a.VenueOrderID != "" && fill.OID != a.VenueOrderID {
			return robinhoodOrderUnknown, fmt.Sprintf("the fill order id %q differs from the recorded %q", fill.OID, a.VenueOrderID)
		}
		if sizedSell {
			if raw := strings.TrimSpace(res.Order.Quantity); raw != "" {
				q, err := strconv.ParseFloat(raw, 64)
				if err == nil && robinhoodFinite(q) && q > 0 && fill.Quantity > q*(1+robinhoodQtyTolerance) {
					return robinhoodOrderUnknown, fmt.Sprintf("the fill of %.10g is above the venue order quantity %q", fill.Quantity, raw)
				}
			}
		}
		return robinhoodOrderConfirmed, ""
	case robinhoodOutcomeRejected, robinhoodOutcomeNotSent, robinhoodOutcomeNoFill, robinhoodOutcomeNotFound:
		if !errors.Is(runErr, errRobinhoodNoConfirmedFill) {
			return robinhoodOrderUnknown, fmt.Sprintf("outcome %s arrived without the no-fill error (%v)", res.OrderOutcome, runErr)
		}
		if res.Execution != nil && res.Execution.Fill != nil {
			return robinhoodOrderUnknown, fmt.Sprintf("outcome %s arrived with a fill", res.OrderOutcome)
		}
		if raw := strings.TrimSpace(res.Order.CumulativeQuantity); raw != "" {
			cum, err := strconv.ParseFloat(raw, 64)
			if err != nil || math.IsNaN(cum) || math.IsInf(cum, 0) || cum != 0 {
				return robinhoodOrderUnknown, fmt.Sprintf("outcome %s with cumulative quantity %q", res.OrderOutcome, raw)
			}
		}
		if detail == "" {
			detail = res.OrderOutcome
		}
		return robinhoodOrderNoFill, detail
	case robinhoodOutcomeOpen:
		if detail == "" {
			detail = "the venue order is still open"
		}
		return robinhoodOrderOpen, detail
	case robinhoodOutcomeInconsistent:
		if detail == "" {
			detail = "the venue evidence is inconsistent"
		}
		return robinhoodOrderInconsistent, detail
	case robinhoodOutcomeUnknown:
		if detail == "" {
			detail = "the order outcome is unknown"
		}
		return robinhoodOrderUnknown, detail
	}
	if res.OrderOutcome == "" {
		return robinhoodOrderUnknown, fmt.Sprintf("the result has no order_outcome (exit %v, error %q)", runErr, res.Error)
	}
	return robinhoodOrderUnknown, fmt.Sprintf("unlisted order_outcome %q", res.OrderOutcome)
}

func robinhoodVenueOrderQty(a *robinhoodOrderAttempt) float64 {
	if a == nil {
		return 0
	}
	ev, _ := robinhoodEvidenceRecordOf(a)
	req, err := parseRobinhoodOrderRequest(a)
	if err == nil && (req.Version == robinhoodSizedSellRequestVersion || req.Version == robinhoodEmergencySellRequestVersion) {
		if ev.Sizing != nil && ev.Sizing.SentQuantity > 0 && robinhoodFinite(ev.Sizing.SentQuantity) {
			return ev.Sizing.SentQuantity
		}
		if ev.RequestedQuantity > 0 && robinhoodFinite(ev.RequestedQuantity) {
			return ev.RequestedQuantity
		}
		return 0
	}
	if ev.RequestedQuantity > 0 {
		return ev.RequestedQuantity
	}
	if err == nil && a.Side == "sell" && req.Quantity > 0 {
		return req.Quantity
	}
	return 0
}

func reserveRobinhoodAttempt(store *StateStore, state *AppState, s *StrategyState, mu *sync.RWMutex, symbol, origin, side string, req robinhoodOrderRequest, now time.Time) (*robinhoodOrderAttempt, error) {
	return reserveRobinhoodAttemptChecked(store, state, s, mu, symbol, origin, side, req, now, nil)
}

func reserveRobinhoodAttemptChecked(store *StateStore, state *AppState, s *StrategyState, mu *sync.RWMutex, symbol, origin, side string, req robinhoodOrderRequest, now time.Time, recheck func() error) (*robinhoodOrderAttempt, error) {
	if store == nil {
		return nil, fmt.Errorf("state store unavailable")
	}
	if s == nil {
		return nil, fmt.Errorf("strategy state unavailable")
	}
	version := robinhoodOrderRequestVersion
	if origin == robinhoodOriginSignal && side == "sell" {
		version = robinhoodSizedSellRequestVersion
	}
	a, err := newRobinhoodAttemptRecord(s, symbol, origin, side, version, req, now)
	if err != nil {
		return nil, err
	}
	mu.Lock()
	defer mu.Unlock()
	if recheck != nil {
		if err := recheck(); err != nil {
			return nil, err
		}
	}
	if err := persistRobinhoodAttemptLocked(store, state, s, a); err != nil {
		return nil, err
	}
	return a, nil
}

func newRobinhoodAttemptRecord(s *StrategyState, symbol, origin, side string, version int, req robinhoodOrderRequest, now time.Time) (*robinhoodOrderAttempt, error) {
	accountKey := robinhoodAccountKey()
	if accountKey == "" {
		return nil, fmt.Errorf("ROBINHOOD_USERNAME is not set, so the attempt cannot be bound to an account")
	}
	id, err := newRobinhoodAttemptID()
	if err != nil {
		return nil, fmt.Errorf("generate attempt id: %w", err)
	}
	refID, err := newRobinhoodRefID()
	if err != nil {
		return nil, fmt.Errorf("generate ref_id: %w", err)
	}
	req.Version = version
	req.Origin = origin
	req.Side = side
	req.Hurst = sanitizeHurstForJSON(req.Hurst)
	req.BudgetMs = robinhoodOrderBudgetMs()
	req.SpawnedAtMs = now.UnixMilli()
	requestJSON := marshalRobinhoodJSON(req)
	if requestJSON == "" {
		return nil, fmt.Errorf("the order request could not be frozen")
	}
	return &robinhoodOrderAttempt{
		AttemptID:   id,
		StrategyID:  s.ID,
		AccountKey:  accountKey,
		Symbol:      symbol,
		Origin:      origin,
		Side:        side,
		RefID:       refID,
		Status:      robinhoodAttemptSubmitting,
		RequestJSON: requestJSON,
		CreatedAtMs: now.UnixMilli(),
		UpdatedAtMs: now.UnixMilli(),
	}, nil
}

func persistRobinhoodAttemptLocked(store *StateStore, state *AppState, s *StrategyState, a *robinhoodOrderAttempt) error {
	if prev := robinhoodUnresolvedForCoinLocked(state, a.AccountKey, a.Symbol); !prev.admits(a.Side) {
		return fmt.Errorf("Robinhood order attempt %s for %s is still unresolved", prev.AttemptID, a.Symbol)
	}
	db, err := store.dbForStrategy(s.ID)
	if err != nil {
		return err
	}
	if err := db.reserveRobinhoodAttempt(a); err != nil && !rhOrderRules.WithoutRecord(robinhoodOrderOperation(a.Side)) {
		return err
	}
	if s.RobinhoodOrders == nil {
		s.RobinhoodOrders = newRobinhoodOrderGuard()
	}
	s.RobinhoodOrders.Attempts[a.AttemptID] = a
	return nil
}

var errRobinhoodNoBookToSell = errors.New("no go-trader book quantity remains to sell")

func robinhoodBookFlat(qty float64) bool {
	return !(qty > robinhoodQtyTolerance)
}

func robinhoodEligibleLongBooksLocked(state *AppState, owners []StrategyConfig, coin, currentKey, readAccountID string) ([]StrategyConfig, float64) {
	var eligible []StrategyConfig
	total := 0.0
	if state == nil {
		return nil, 0
	}
	for _, sc := range owners {
		s := state.Strategies[sc.ID]
		if s == nil {
			continue
		}
		pos := s.Positions[coin]
		if pos == nil || pos.Side != "long" || !(pos.Quantity > 0) || !robinhoodFinite(pos.Quantity) {
			continue
		}
		if robinhoodBookAccountState(pos, currentKey, readAccountID) != robinhoodAccountCurrent {
			continue
		}
		eligible = append(eligible, sc)
		total += pos.Quantity
	}
	return eligible, total
}

func reserveRobinhoodEmergencyAttempt(store *StateStore, state *AppState, owners []StrategyConfig, mu *sync.RWMutex, symbol, origin string, requested float64, expectedAccountID string, now time.Time) (*robinhoodOrderAttempt, robinhoodOrderRequest, error) {
	var req robinhoodOrderRequest
	if store == nil {
		return nil, req, fmt.Errorf("state store unavailable")
	}
	if len(owners) == 0 {
		return nil, req, fmt.Errorf("no configured live Robinhood strategy owns %s", symbol)
	}
	if strings.TrimSpace(expectedAccountID) == "" {
		return nil, req, fmt.Errorf("the emergency close of %s names no venue account, so no book can be matched to it (#1921)", symbol)
	}
	if !(requested > 0) || !robinhoodFinite(requested) {
		return nil, req, errRobinhoodNoBookToSell
	}
	currentKey := robinhoodAccountKey()
	mu.Lock()
	defer mu.Unlock()
	if prev := robinhoodUnresolvedForCoinLocked(state, "", symbol); !prev.admits("sell") {
		return nil, req, fmt.Errorf("Robinhood attempt %s for %s is unresolved", prev.AttemptID, symbol)
	}
	eligible, total := robinhoodEligibleLongBooksLocked(state, owners, symbol, currentKey, expectedAccountID)
	asked := math.Min(requested, total)
	if robinhoodBookFlat(asked) {
		return nil, req, errRobinhoodNoBookToSell
	}
	s := state.Strategies[eligible[0].ID]
	if s == nil {
		return nil, req, fmt.Errorf("strategy %s has no state", eligible[0].ID)
	}
	peers := make([]string, 0, len(eligible))
	for _, o := range eligible {
		peers = append(peers, o.ID)
	}
	frozen := robinhoodOrderRequest{Quantity: asked, CloseKind: robinhoodCloseKindEmergency, Peers: peers, ExpectedAccountID: expectedAccountID, Script: robinhoodLiveCloseScript}
	a, err := newRobinhoodAttemptRecord(s, symbol, origin, "sell", robinhoodEmergencySellRequestVersion, frozen, now)
	if err != nil {
		return nil, req, err
	}
	if err := persistRobinhoodAttemptLocked(store, state, s, a); err != nil {
		return nil, req, err
	}
	req, err = parseRobinhoodOrderRequest(a)
	if err != nil {
		return nil, req, fmt.Errorf("the saved emergency request is unreadable: %w", err)
	}
	return a, req, nil
}

func robinhoodEvidenceFor(res *RobinhoodExecuteResult, class robinhoodOrderClass, detail string, sizing *RobinhoodSellSizing, buySizing *RobinhoodBuySizing, sellPrice *RobinhoodSellPrice, now time.Time) string {
	ev := robinhoodOrderEvidenceRecord{Outcome: class.String(), Detail: detail, Sizing: sizing, BuySizing: buySizing, SellPrice: sellPrice, ObservedAtMs: now.UnixMilli()}
	if res != nil {
		if res.OrderOutcome != "" {
			ev.Outcome = res.OrderOutcome
		}
		ev.Order = res.Order
		ev.Cancel = res.Cancel
		if res.RequestedQuantity > 0 && !math.IsInf(res.RequestedQuantity, 0) {
			ev.RequestedQuantity = res.RequestedQuantity
		}
		ev.AccountID = res.AccountID
	}
	return marshalRobinhoodJSON(ev)
}

func recordRobinhoodOrderOutcomeLocked(store *StateStore, s *StrategyState, a *robinhoodOrderAttempt, res *RobinhoodExecuteResult, class robinhoodOrderClass, detail string, sizing *RobinhoodSellSizing, now time.Time) error {
	if store == nil || s == nil || a == nil {
		return fmt.Errorf("attempt, strategy or store unavailable")
	}
	db, err := store.dbForStrategy(s.ID)
	if err != nil {
		return err
	}
	next := *a
	if prior := robinhoodEvidenceSizing(a); prior != nil {
		sizing = prior
	}
	buySizing, sellPrice := robinhoodEvidencePricing(a)
	if res != nil {
		if buySizing == nil {
			buySizing = res.BuySizing
		}
		if sellPrice == nil {
			sellPrice = res.SellPrice
		}
	}
	next.EvidenceJSON = robinhoodEvidenceFor(res, class, detail, sizing, buySizing, sellPrice, now)
	if res != nil {
		if res.Order.ID != "" {
			next.VenueOrderID = res.Order.ID
		}
		if res.AccountID != "" {
			next.VenueAccountID = res.AccountID
		}
	}
	from := []string{robinhoodAttemptSubmitting, robinhoodAttemptOpen, robinhoodAttemptUnknown}
	var to string
	switch ordersafety.Conclude(ordersafety.SendUnknown, class.evidence()) {
	case ordersafety.Settle:
		fill := res.Execution.Fill
		next.ConfirmedQty = fill.Quantity
		next.ConfirmedAvgPx = fill.AvgPx
		next.ConfirmedFee = fill.Fee
		next.VenueOrderID = fill.OID
		next.HoldReason = ""
		to = robinhoodAttemptSettling
	case ordersafety.NoFill:
		next.HoldReason = ""
		to = robinhoodAttemptNoFill
	case ordersafety.Track:
		next.HoldReason = detail
		to = robinhoodAttemptOpen
	default:
		next.HoldReason = detail
		to = robinhoodAttemptUnknown
	}
	if rhOrderRules.May(robinhoodAttemptState(a.Status), robinhoodAttemptState(to)) {
		err = db.transitionRobinhoodAttempt(&next, from, to)
	} else {
		err = fmt.Errorf("robinhood order attempt %s cannot move from %s to %s", a.AttemptID, a.Status, to)
	}
	if err != nil {
		if class != robinhoodOrderConfirmed && class != robinhoodOrderNoFill {
			a.HoldReason = detail
		}
		return err
	}
	next.Status = to
	next.durableStatus = to
	next.UpdatedAtMs = now.UnixMilli()
	*a = next
	if to == robinhoodAttemptNoFill && s.RobinhoodOrders != nil {
		delete(s.RobinhoodOrders.Attempts, a.AttemptID)
	}
	return nil
}

type robinhoodDiagLine struct {
	Level string
	Msg   string
}

func robinhoodPricingDiagnostics(side, coin, attemptID string, amountUSD, requestedQty float64, buy *RobinhoodBuySizing, sell *RobinhoodSellPrice, problems []string) []robinhoodDiagLine {
	var out []robinhoodDiagLine
	for _, p := range problems {
		out = append(out, robinhoodDiagLine{"WARN", fmt.Sprintf("Robinhood %s %s: the optional pricing echo was discarded: %s (attempt %s) (#1910)", side, coin, p, attemptID)})
	}
	if side == "buy" && buy != nil {
		cost := buy.SentQuantity * buy.LimitPrice
		out = append(out, robinhoodDiagLine{"INFO", fmt.Sprintf("Robinhood buy %s limit: budget $%.10g, ask %.10g, limit %.10g, quantity %.10g, max pre-fee notional $%.10g, capped_by_max=%v (attempt %s) (#1910)", coin, buy.BudgetUSD, buy.AskPrice, buy.LimitPrice, buy.SentQuantity, buy.MaxCostUSD, buy.CappedByMax, attemptID)})
		if amountUSD > 0 && cost > amountUSD*(1+robinhoodQtyTolerance) {
			out = append(out, robinhoodDiagLine{"CRITICAL", fmt.Sprintf("Robinhood buy %s limit order notional $%.10g (quantity %.10g x limit %.10g) is above the $%.10g budget (attempt %s) (#1910)", coin, cost, buy.SentQuantity, buy.LimitPrice, amountUSD, attemptID)})
		}
		if requestedQty > 0 && !robinhoodQtyClose(buy.SentQuantity, requestedQty) {
			out = append(out, robinhoodDiagLine{"CRITICAL", fmt.Sprintf("Robinhood buy %s sent quantity %.10g differs from the requested quantity %.10g (attempt %s) (#1910)", coin, buy.SentQuantity, requestedQty, attemptID)})
		}
	}
	if side == "sell" && sell != nil {
		msg := fmt.Sprintf("Robinhood sell %s price: bid %.10g, sent %.10g, rule %s, prior rounded %.10g (attempt %s) (#1910)", coin, sell.BidPrice, sell.SentPrice, sell.Rule, sell.TodayPrice, attemptID)
		if sell.FallbackReason != "" {
			msg += "; fallback: " + sell.FallbackReason
		}
		switch sell.Rule {
		case robinhoodSellPriceRoundFallback, robinhoodSellPriceOneStep, robinhoodSellPriceWireFloor:
			out = append(out, robinhoodDiagLine{"WARN", msg})
		default:
			out = append(out, robinhoodDiagLine{"INFO", msg})
		}
	}
	return out
}

var robinhoodHoldAlerts sync.Map

func formatRobinhoodOrderHoldAlert(strategyID string, a *robinhoodOrderAttempt, reason string) string {
	order := "unknown"
	if a.VenueOrderID != "" {
		order = a.VenueOrderID
	}
	return fmt.Sprintf("**ROBINHOOD ORDER UNRESOLVED** [%s] %s %s attempt %s (origin %s, ref_id %s, venue order %s): %s. No Robinhood order for %s is sent until this order is resolved; recovery retries every cycle, or run /%sresolve-rh-order %s %s with the venue order id; when the order history shows no order for this attempt, add release:%s.",
		strategyID, a.Side, a.Symbol, a.AttemptID, a.Origin, a.RefID, order, reason, a.Symbol, commandPrefix, strategyID, a.AttemptID, robinhoodAttestReleaseChoice) + slashCommandOffNote()
}

func notifyRobinhoodOrderHold(notifier *MultiNotifier, strategyID string, a *robinhoodOrderAttempt, reason string, now time.Time) {
	if a == nil {
		return
	}
	msg := formatRobinhoodOrderHoldAlert(strategyID, a, reason)
	fmt.Printf("[CRITICAL] %s\n", msg)
	if v, ok := robinhoodHoldAlerts.Load(a.AttemptID); ok {
		if last, _ := v.(time.Time); now.Sub(last) < robinhoodHoldReminderInterval {
			return
		}
	}
	robinhoodHoldAlerts.Store(a.AttemptID, now)
	if notifier == nil || !notifier.HasBackends() {
		return
	}
	notifier.SendToAllChannels(msg)
	notifier.SendOwnerDM(msg)
}

func robinhoodSnapshotStale(s *StrategyState, a *robinhoodOrderAttempt, req robinhoodOrderRequest) string {
	pos := s.Positions[a.Symbol]
	switch a.Side {
	case "sell":
		if pos == nil || pos.Side != "long" {
			return "the long position the sell was sized from is gone"
		}
		if req.PrevPositionID != "" && pos.TradePositionID != "" && pos.TradePositionID != req.PrevPositionID {
			return fmt.Sprintf("the position changed from %s to %s", req.PrevPositionID, pos.TradePositionID)
		}
		if req.PrevPosQty > 0 && math.Abs(pos.Quantity-req.PrevPosQty) > robinhoodQtyTolerance*math.Max(math.Abs(req.PrevPosQty), 1e-18) {
			return fmt.Sprintf("the position quantity changed from %.10g to %.10g", req.PrevPosQty, pos.Quantity)
		}
	case "buy":
		if pos != nil && pos.Side == "long" {
			return "a long position already exists for the bought coin"
		}
	}
	return ""
}

func robinhoodTradeHasOrderID(s *StrategyState, oid string) bool {
	if s == nil || oid == "" {
		return false
	}
	for i := range s.TradeHistory {
		if s.TradeHistory[i].ExchangeOrderID == oid {
			return true
		}
	}
	return false
}

type robinhoodSellBooking struct {
	CloseFraction float64
	Shortfall     bool
	ResidueClosed bool
}

func robinhoodSignalSellBooking(bookQty, filled float64, req robinhoodOrderRequest, sz *RobinhoodSellSizing) (robinhoodSellBooking, string) {
	var out robinhoodSellBooking
	tol := robinhoodQtyTolerance
	if !(bookQty > 0) {
		return out, "the book holds no long quantity to close"
	}
	if sz == nil {
		frac, ok := robinhoodSellCloseFraction(bookQty, filled, 0)
		if !ok {
			return out, fmt.Sprintf("the confirmed sell of %.10g is above the book quantity %.10g; inconsistent", filled, bookQty)
		}
		out.CloseFraction = frac
		return out, ""
	}
	if filled > sz.SentQuantity*(1+tol) {
		return out, fmt.Sprintf("the confirmed sell of %.10g is above the sent quantity %.10g; inconsistent", filled, sz.SentQuantity)
	}
	if filled > bookQty*(1+tol) {
		if sz.Swept {
			return out, ""
		}
		return out, fmt.Sprintf("the confirmed sell of %.10g is above the book quantity %.10g without a dust sweep; inconsistent", filled, bookQty)
	}
	if filled >= bookQty*(1-tol) {
		return out, ""
	}
	if sz.CloseKind == robinhoodCloseKindWhole && sz.AccountAvailable >= req.Quantity*(1-tol) && filled >= sz.SentQuantity*(1-tol) && bookQty-filled < sz.QuantityIncrement {
		out.ResidueClosed = true
		return out, ""
	}
	out.CloseFraction = filled / bookQty
	out.Shortfall = sz.AccountAvailable < sz.AskedQuantity*(1-tol)
	return out, ""
}

var robinhoodShortfallAlerts sync.Map

func formatRobinhoodBookShortfall(strategyID string, a *robinhoodOrderAttempt, sz *RobinhoodSellSizing, filled, kept float64, lagging bool) string {
	msg := fmt.Sprintf("**ROBINHOOD BOOK SHORTFALL** [%s] sell %s attempt %s: asked %.10g, the account could sell %.10g, sent %.10g, filled %.10g. The book keeps %.10g %s that the account may not hold; later sells of %s are capped at the account quantity, and the kept part is not written off automatically.",
		strategyID, a.Symbol, a.AttemptID, sz.AskedQuantity, sz.AccountAvailable, sz.SentQuantity, filled, kept, a.Symbol, a.Symbol)
	if lagging {
		msg += fmt.Sprintf(" The position opened within %s, so the holdings read may lag the opening buy.", robinhoodHoldingsLagWindow)
	}
	return msg
}

func notifyRobinhoodBookShortfall(notifier *MultiNotifier, attemptID, msg string) {
	if attemptID == "" || msg == "" {
		return
	}
	fmt.Printf("[WARN] %s\n", msg)
	if _, seen := robinhoodShortfallAlerts.LoadOrStore(attemptID, true); seen {
		return
	}
	if notifier == nil || !notifier.HasBackends() {
		return
	}
	notifier.SendToAllChannels(msg)
	notifier.SendOwnerDM(msg)
}

func robinhoodSellCloseFraction(bookQty, filled, requested float64) (float64, bool) {
	if !(bookQty > 0) {
		return 0, false
	}
	if filled > bookQty*(1+robinhoodQtyTolerance) {
		return 0, false
	}
	if filled >= bookQty*(1-robinhoodQtyTolerance) {
		return 0, true
	}
	return filled / bookQty, true
}

type robinhoodSettlement struct {
	Trades    int
	Detail    string
	CashAlert string
	Settled   bool
	Hold      string
	Shortfall string
}

func settleRobinhoodSignalAttemptLocked(store *StateStore, sc StrategyConfig, s *StrategyState, db *StateDB, a *robinhoodOrderAttempt, duplicate bool, cfg *Config, logger *StrategyLogger) robinhoodSettlement {
	var out robinhoodSettlement
	if a == nil || s == nil || a.Origin != robinhoodOriginSignal {
		return out
	}
	if a.Status == robinhoodAttemptSettled || a.SettlementSeq > 0 || a.Status != robinhoodAttemptSettling {
		return out
	}
	hold := func(reason string) robinhoodSettlement {
		a.HoldReason = reason
		a.UpdatedAtMs = time.Now().UnixMilli()
		if logger != nil {
			logger.Error("CRITICAL: Robinhood attempt %s holds: %s — nothing booked (#1815)", a.AttemptID, reason)
		}
		out.Hold = reason
		return out
	}
	if duplicate || robinhoodTradeHasOrderID(s, a.VenueOrderID) {
		return hold(fmt.Sprintf("a trade with venue order %s is already booked; refusing a second booking", a.VenueOrderID))
	}
	currentKey := robinhoodAccountKey()
	if why := robinhoodAttemptAccountHold(a, currentKey); why != "" {
		return hold(why)
	}
	req, err := parseRobinhoodOrderRequest(a)
	if err != nil {
		return hold(err.Error())
	}
	var result RobinhoodResult
	if len(req.Result) == 0 || json.Unmarshal(req.Result, &result) != nil {
		return hold("the frozen signal result is unreadable")
	}
	fill := &RobinhoodFill{AvgPx: a.ConfirmedAvgPx, Quantity: a.ConfirmedQty, Fee: a.ConfirmedFee, OID: a.VenueOrderID}
	if err := confirmRobinhoodFill(fill, robinhoodVenueOrderQty(a)); err != nil {
		return hold(err.Error())
	}
	if why := robinhoodSnapshotStale(s, a, req); why != "" {
		return hold("the book changed since the order was sent: " + why)
	}
	result.Symbol = a.Symbol
	shortfall := ""
	switch a.Side {
	case "sell":
		result.Signal = -1
		pos := s.Positions[a.Symbol]
		if why := robinhoodSellBookAccountHold(pos, a, currentKey); why != "" {
			return hold(why)
		}
		var sizing *RobinhoodSellSizing
		if req.Version == robinhoodSizedSellRequestVersion {
			if saved := robinhoodEvidenceSizing(a); saved != nil {
				checked, err := checkRobinhoodSellSizing(saved, req, nil)
				if err != nil {
					return hold("the saved sell sizing is invalid: " + err.Error())
				}
				sizing = checked
			}
		}
		booking, why := robinhoodSignalSellBooking(pos.Quantity, fill.Quantity, req, sizing)
		if why != "" {
			return hold(why)
		}
		result.CloseFraction = booking.CloseFraction
		if booking.ResidueClosed && logger != nil {
			logger.Warn("Robinhood attempt %s closes a book residue of %.10g %s below one increment %.10g at zero proceeds (#1819)", a.AttemptID, pos.Quantity-fill.Quantity, a.Symbol, sizing.QuantityIncrement)
		}
		if booking.Shortfall {
			lagging := !pos.OpenedAt.IsZero() && time.Since(pos.OpenedAt) < robinhoodHoldingsLagWindow
			shortfall = formatRobinhoodBookShortfall(s.ID, a, sizing, fill.Quantity, pos.Quantity-fill.Quantity, lagging)
		}
	case "buy":
		result.Signal = 1
		result.CloseFraction = 0
	default:
		return hold(fmt.Sprintf("unknown side %q", a.Side))
	}
	signalStr := req.SignalStr
	if signalStr == "" {
		signalStr = strings.ToUpper(a.Side)
	}
	price := req.Price
	if !(price > 0) {
		price = fill.AvgPx
	}
	exec := &RobinhoodExecuteResult{Execution: &RobinhoodExecution{Action: a.Side, Symbol: a.Symbol, Fill: fill}}
	prevDefer := s.deferTradePersist
	s.deferTradePersist = true
	before := len(s.TradeHistory)
	var regime *RegimeConfig
	if cfg != nil {
		regime = cfg.Regime
	}
	trades, detail, cashAlert := executeRobinhoodResult(sc, s, db, &result, exec, signalStr, price, regime, cfg, req.Hurst, logger)
	s.deferTradePersist = prevDefer
	if trades <= 0 || len(s.TradeHistory) == before {
		return hold("the confirmed fill booked no trade")
	}
	if a.Side == "buy" {
		if pos := s.Positions[a.Symbol]; pos != nil && pos.AccountKey == "" && pos.VenueAccountID == "" {
			pos.AccountKey = a.AccountKey
			pos.VenueAccountID = a.VenueAccountID
			pos.AccountBindingSource = robinhoodBindingSourceSettlement
			if a.VenueAccountID == "" && logger != nil {
				logger.Error("CRITICAL: Robinhood attempt %s bought %s with no venue account id in its evidence; the new book stays held until the owner binds it (#1921)", a.AttemptID, a.Symbol)
			}
		}
	}
	now := time.Now()
	a.Status = robinhoodAttemptSettled
	a.HoldReason = ""
	a.AppliedQty = fill.Quantity
	a.AppliedFee = fill.Fee
	a.SettlementSeq = 1
	a.UpdatedAtMs = now.UnixMilli()
	out.Trades = trades
	out.Detail = detail
	out.CashAlert = cashAlert
	out.Settled = true
	out.Shortfall = shortfall
	if store != nil {
		if err := store.SaveStrategyBook(s); err != nil && logger != nil {
			logger.Error("CRITICAL: Robinhood attempt %s booked in memory but the settlement save failed: %v — the book, trades and attempt retry with the next save (#1815)", a.AttemptID, err)
		}
	}
	if logger != nil {
		logger.Info("Robinhood attempt %s settled: %s %.10g %s at $%.6f (order %s) (#1815)", a.AttemptID, a.Side, fill.Quantity, a.Symbol, fill.AvgPx, a.VenueOrderID)
	}
	return out
}

func robinhoodAttemptAccountHold(a *robinhoodOrderAttempt, currentKey string) string {
	switch {
	case currentKey == "":
		return "ROBINHOOD_USERNAME is not set, so the confirmed fill cannot be matched to an account; it waits with its evidence (#1921)"
	case a.AccountKey == "":
		return "the attempt carries no account key; it waits with its evidence (#1921)"
	case a.AccountKey != currentKey:
		return fmt.Sprintf("the attempt was sent from account %s, and the configured account is %s; it waits with its evidence until the original account is configured (#1921)", robinhoodKeyFingerprint(a.AccountKey), robinhoodKeyFingerprint(currentKey))
	}
	return ""
}

func robinhoodSellBookAccountHold(pos *Position, a *robinhoodOrderAttempt, currentKey string) string {
	if pos == nil {
		return ""
	}
	state := robinhoodBookAccountState(pos, currentKey, a.VenueAccountID)
	switch {
	case state != robinhoodAccountCurrent:
		return fmt.Sprintf("the book is %s: %s (#1921)", state, robinhoodAccountHoldReason(state, pos.AccountKey, pos.VenueAccountID, currentKey, a.VenueAccountID))
	case a.VenueAccountID == "":
		return "the confirmed sale names no venue account, so the book cannot be proven to own it (#1921)"
	case pos.AccountKey != a.AccountKey || pos.VenueAccountID != a.VenueAccountID:
		return "the book and the sale name different accounts (#1921)"
	}
	return ""
}

func robinhoodLiveOwnersForCoin(coin string, cfgs []StrategyConfig) []StrategyConfig {
	var out []StrategyConfig
	for _, sc := range cfgs {
		if isRobinhoodLiveSpot(sc) && robinhoodSymbol(sc.Args) == coin {
			out = append(out, sc)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func robinhoodEmergencyResidueClose(a *robinhoodOrderAttempt, filled, total float64) (*RobinhoodSellSizing, bool) {
	req, err := parseRobinhoodOrderRequest(a)
	if err != nil || req.Version != robinhoodEmergencySellRequestVersion {
		return nil, false
	}
	saved := robinhoodEvidenceSizing(a)
	if saved == nil {
		return nil, false
	}
	sz, err := checkRobinhoodSellSizing(saved, req, nil)
	if err != nil {
		return nil, false
	}
	tol := robinhoodQtyTolerance
	left := total - filled
	if !(left > total*tol) || !(left < sz.QuantityIncrement) {
		return nil, false
	}
	if filled < sz.SentQuantity*(1-tol) || sz.AccountAvailable < req.Quantity*(1-tol) {
		return nil, false
	}
	return sz, true
}

func formatRobinhoodEmergencyExcess(a *robinhoodOrderAttempt, excess float64) string {
	return fmt.Sprintf("**ROBINHOOD SALE ABOVE THE BOOK** %s attempt %s (%s) sold %.10g %s more than every go-trader book held for that coin (order %s). The excess was coin outside every go-trader book; nothing was booked for it. Reconcile %s by hand.",
		a.Side, a.AttemptID, a.Origin, excess, a.Symbol, a.VenueOrderID, a.Symbol)
}

func settleRobinhoodEmergencyAttemptsLocked(state *AppState, cfgs []StrategyConfig, checks robinhoodBookingCheck, logger func(string)) ([]string, []string) {
	var settledIDs, alerts []string
	if state == nil {
		return nil, nil
	}
	logf := func(format string, args ...interface{}) {
		line := fmt.Sprintf(format, args...)
		if logger != nil {
			logger(line)
		} else {
			fmt.Println(line)
		}
	}
	currentKey := robinhoodAccountKey()
	for _, a := range robinhoodUnresolvedAttemptsLocked(state) {
		if a.Origin == robinhoodOriginSignal || a.Status != robinhoodAttemptSettling || a.SettlementSeq > 0 {
			continue
		}
		if why := robinhoodAttemptAccountHold(a, currentKey); why != "" {
			a.HoldReason = why
			logf("[CRITICAL] rh-settle: attempt %s holds: %s", a.AttemptID, why)
			continue
		}
		if a.VenueAccountID == "" {
			a.HoldReason = "the confirmed sale names no venue account, so no book can be proven to own it (#1921)"
			logf("[CRITICAL] rh-settle: attempt %s holds: %s", a.AttemptID, a.HoldReason)
			continue
		}
		owners := robinhoodLiveOwnersForCoin(a.Symbol, cfgs)
		fill := &RobinhoodFill{AvgPx: a.ConfirmedAvgPx, Quantity: a.ConfirmedQty, Fee: a.ConfirmedFee, OID: a.VenueOrderID}
		if err := confirmRobinhoodFill(fill, robinhoodVenueOrderQty(a)); err != nil {
			a.HoldReason = err.Error()
			logf("[CRITICAL] rh-settle: attempt %s holds: %v", a.AttemptID, err)
			continue
		}
		if err := checks.Unreadable[a.VenueOrderID]; err != nil {
			logf("[CRITICAL] rh-settle: attempt %s waits: the duplicate-booking check failed (%v); it retries next cycle", a.AttemptID, err)
			continue
		}
		dup := checks.Booked[a.VenueOrderID]
		type share struct {
			sc  StrategyConfig
			s   *StrategyState
			qty float64
		}
		var books []share
		total := 0.0
		heldQty := 0.0
		for _, sc := range owners {
			s := state.Strategies[sc.ID]
			if s == nil {
				continue
			}
			if robinhoodTradeHasOrderID(s, a.VenueOrderID) {
				dup = true
			}
			pos := s.Positions[a.Symbol]
			if pos == nil || pos.Side != "long" || !(pos.Quantity > 0) {
				continue
			}
			if robinhoodBookAccountState(pos, currentKey, a.VenueAccountID) != robinhoodAccountCurrent || pos.AccountKey != a.AccountKey || pos.VenueAccountID != a.VenueAccountID {
				heldQty += pos.Quantity
				continue
			}
			books = append(books, share{sc: sc, s: s, qty: pos.Quantity})
			total += pos.Quantity
		}
		if dup {
			a.HoldReason = fmt.Sprintf("a trade with venue order %s is already booked; refusing a second booking", a.VenueOrderID)
			logf("[CRITICAL] rh-settle: attempt %s holds: %s", a.AttemptID, a.HoldReason)
			continue
		}
		if heldQty > 0 && fill.Quantity > total*(1+robinhoodQtyTolerance) {
			a.HoldReason = fmt.Sprintf("the confirmed sale of %.10g %s is above the %.10g in books bound to its account, and %.10g %s sits in books whose account is not proven; it waits for the owner to bind or release those books (#1921)", fill.Quantity, a.Symbol, total, heldQty, a.Symbol)
			logf("[CRITICAL] rh-settle: attempt %s holds: %s", a.AttemptID, a.HoldReason)
			continue
		}
		residueSizing, residueClose := robinhoodEmergencyResidueClose(a, fill.Quantity, total)
		remaining := fill.Quantity
		feeLeft := fill.Fee
		booked := map[string]bool{}
		for i, b := range books {
			qty := fill.Quantity * b.qty / total
			if i == len(books)-1 {
				qty = remaining
			}
			if qty > b.qty {
				qty = b.qty
			}
			if qty > remaining {
				qty = remaining
			}
			if !(qty > 0) {
				continue
			}
			fee := fill.Fee * qty / fill.Quantity
			if i == len(books)-1 || fee > feeLeft {
				fee = feeLeft
			}
			frac, _ := robinhoodSellCloseFraction(b.qty, qty, 0)
			soldQty := 0.0
			if residueClose {
				frac, soldQty = 0, qty
			}
			prevDefer := b.s.deferTradePersist
			b.s.deferTradePersist = true
			before := len(b.s.TradeHistory)
			bookLogger := &StrategyLogger{stratID: b.sc.ID, writer: os.Stdout}
			_, err := ExecuteSpotSignalWithFillFeeSoldDeferredOpen(b.s, -1, a.Symbol, fill.AvgPx, qty, fee, fill.OID, frac, 1.0, soldQty, bookLogger)
			b.s.deferTradePersist = prevDefer
			if err != nil || len(b.s.TradeHistory) == before {
				logf("[CRITICAL] rh-settle: attempt %s could not book %.10g %s for %s: %v", a.AttemptID, qty, a.Symbol, b.sc.ID, err)
				continue
			}
			t := &b.s.TradeHistory[len(b.s.TradeHistory)-1]
			t.Details = fmt.Sprintf("%s [%s venue close, attempt %s]", t.Details, a.Origin, a.AttemptID)
			booked[b.sc.ID] = true
			remaining -= qty
			feeLeft -= fee
		}
		if residueClose {
			logf("[CRITICAL] rh-settle: attempt %s closed a book residue of %.10g %s below one increment %.10g at zero proceeds (#1825)", a.AttemptID, total-fill.Quantity, a.Symbol, residueSizing.QuantityIncrement)
		}
		if remaining > fill.Quantity*robinhoodQtyTolerance {
			logf("[CRITICAL] rh-settle: attempt %s sold %.10g %s beyond the live books (untracked coin on the account)", a.AttemptID, remaining, a.Symbol)
			alerts = append(alerts, formatRobinhoodEmergencyExcess(a, remaining))
		}
		a.Status = robinhoodAttemptSettled
		a.HoldReason = ""
		a.AppliedQty = fill.Quantity - remaining
		a.AppliedFee = fill.Fee - feeLeft
		a.SettlementSeq = 1
		a.UpdatedAtMs = time.Now().UnixMilli()
		a.multiBook = len(booked) > 1 || (len(booked) == 1 && !booked[a.StrategyID])
		if a.multiBook {
			for _, b := range books {
				if booked[b.sc.ID] {
					b.s.robinhoodPartitionSavePending = true
				}
			}
		}
		settledIDs = append(settledIDs, a.AttemptID)
		logf("[CRITICAL] rh-settle: attempt %s (%s) applied the venue sell of %.10g %s at $%.6f (order %s) to %d book(s)", a.AttemptID, a.Origin, a.AppliedQty, a.Symbol, fill.AvgPx, a.VenueOrderID, len(booked))
	}
	return settledIDs, alerts
}

type robinhoodBookingCheck struct {
	Booked     map[string]bool
	Unreadable map[string]error
}

func robinhoodDuplicateOrderIDs(store *StateStore, state *AppState, mu *sync.RWMutex, cfgs []StrategyConfig) robinhoodBookingCheck {
	out := robinhoodBookingCheck{Booked: map[string]bool{}, Unreadable: map[string]error{}}
	if store == nil || state == nil {
		return out
	}
	live := map[string]bool{}
	for _, sc := range cfgs {
		if isRobinhoodLiveSpot(sc) {
			live[sc.ID] = true
		}
	}
	type probe struct{ strategyID, oid string }
	var probes []probe
	mu.RLock()
	for _, a := range robinhoodUnresolvedAttemptsLocked(state) {
		if a.Status != robinhoodAttemptSettling || a.VenueOrderID == "" {
			continue
		}
		seen := map[string]bool{}
		ids := []string{a.StrategyID}
		if req, err := parseRobinhoodOrderRequest(a); err == nil {
			ids = append(ids, req.Peers...)
		}
		for _, id := range ids {
			if seen[id] || !live[id] {
				continue
			}
			seen[id] = true
			probes = append(probes, probe{strategyID: id, oid: a.VenueOrderID})
		}
	}
	mu.RUnlock()
	for _, p := range probes {
		found, err := store.HasTradeWithExchangeOrderID(p.strategyID, p.oid)
		if err != nil {
			fmt.Printf("[CRITICAL] rh-settle: duplicate check for order %s (%s) failed: %v — settlement retries next cycle\n", p.oid, p.strategyID, err)
			out.Unreadable[p.oid] = err
			continue
		}
		if found {
			out.Booked[p.oid] = true
		}
	}
	return out
}
