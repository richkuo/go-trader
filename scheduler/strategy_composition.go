package main

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type StrategyDecisionFields struct {
	RegimeReadinessHold string                `json:"-"`
	OpenStrategy        string                `json:"open_strategy,omitempty"`
	CloseStrategies     []string              `json:"close_strategies,omitempty"`
	OpenAction          string                `json:"open_action,omitempty"`
	CloseFraction       float64               `json:"close_fraction"`
	CloseStrategy       string                `json:"close_strategy,omitempty"`
	CloseGate           string                `json:"close_gate,omitempty"`
	CloseGateDetail     *venueCloseGateDetail `json:"close_gate_detail,omitempty"`
	CloseGateInput      *venueCloseGateInput  `json:"close_gate_input,omitempty"`
	CloseOwner          string                `json:"close_owner,omitempty"`
	CloseTierFillPrice  float64               `json:"close_tier_fill_price,omitempty"`
	OpenSignalInverted  bool                  `json:"open_signal_inverted,omitempty"`
	OpenSideApplied     *string               `json:"open_side_applied,omitempty"`
	Regime              *RegimePayload        `json:"regime,omitempty"`
	ClosedBar           *ClosedBarDecision    `json:"closed_bar_decision,omitempty"`
	DecisionRegime      *RegimePayload        `json:"decision_regime,omitempty"`
	RestingTPRule       *RestingTPRuleEcho    `json:"resting_tp_rule,omitempty"`
	CloseRestingFill    json.RawMessage       `json:"close_resting_fill,omitempty"`
	HTFFilter           *HTFFilterEcho        `json:"htf_filter,omitempty"`
	RegimeOverride      *RegimeOverrideEcho   `json:"regime_override,omitempty"`
	StopATR             *StopATREcho          `json:"stop_atr,omitempty"`
}

const venueCloseGateBelowMinimum = "below_venue_minimum"

type venueCloseGateDetail struct {
	RequestedQty     float64  `json:"requested_qty"`
	FlooredQty       float64  `json:"floored_qty"`
	LotDecimals      int      `json:"lot_decimals"`
	NotionalUSD      *float64 `json:"notional_usd"`
	MinNotionalUSD   float64  `json:"min_notional_usd"`
	GateThresholdUSD float64  `json:"gate_threshold_usd"`
}

type venueCloseGateInput struct {
	LotDecimals *int `json:"lot_decimals"`
}

type PositionCtx struct {
	Side                            string
	AvgCost                         float64
	Quantity                        float64
	InitialQuantity                 float64
	EntryATR                        float64
	RiskAnchorPrice                 float64
	Regime                          string
	DirectionalRegime               string
	RegimeWindows                   map[string]string
	RegimeSnapshots                 map[string]RegimeSnapshot `json:"regime_snapshots,omitempty"`
	Profile                         string
	DirectionCertifiedAtOpen        bool
	DirectionCertifiedStatesAtOpen  map[string]string
	OnChainTPResting                bool
	OnChainTPBlocked                string
	OpenedAt                        time.Time
	StopLossTriggerPx               float64
	RatchetFallbackNormalizePending bool
	RestingTPScannedOpenMs          int64
	RestingTPReachPx                float64
	RestingTPStopTriggerPx          float64
	RestingTP                       *restingTPRuleRequest
	StopATR                         *stopATRRequest
}

func usesOpenCloseConfig(sc StrategyConfig) bool {
	return strings.TrimSpace(sc.OpenStrategy.Name) != "" || sc.CloseStrategy != nil
}

func strategyNameFromArgs(args []string) string {
	if len(args) == 0 {
		return ""
	}
	return strings.TrimSpace(args[0])
}

func effectiveOpenStrategy(sc StrategyConfig) string {
	if name := strings.TrimSpace(sc.OpenStrategy.Name); name != "" {
		return name
	}
	return strategyNameFromArgs(sc.Args)
}

func validateStrategyConceptName(name string) error {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return fmt.Errorf("must not be empty")
	}
	if strings.ContainsAny(trimmed, " \t\r\n,") {
		return fmt.Errorf("must be a single strategy id, got %q", name)
	}
	if strings.HasPrefix(trimmed, "-") {
		return fmt.Errorf("must not start with '-'")
	}
	return nil
}

func appendOpenCloseArgs(args []string, sc StrategyConfig, pos PositionCtx) []string {
	if !usesOpenCloseConfig(sc) {
		return args
	}
	out := append([]string{}, args...)
	if side := strings.TrimSpace(pos.Side); side != "" {
		out = append(out, "--position-side", side)
	}
	out = appendPositionFloatArg(out, "--position-avg-cost", pos.AvgCost)
	out = appendPositionFloatArg(out, "--position-qty", pos.Quantity)
	out = appendPositionFloatArg(out, "--position-initial-qty", pos.InitialQuantity)
	out = appendPositionFloatArg(out, "--position-entry-atr", pos.EntryATR)
	out = appendPositionFloatArg(out, "--position-risk-anchor-price", pos.RiskAnchorPrice)
	if r := strings.TrimSpace(pos.Regime); r != "" {
		out = append(out, "--position-regime", r)
	}
	return out
}

func sendsStrategyRefs(sc StrategyConfig) bool {
	return effectiveOpenStrategy(sc) != "" || sc.CloseStrategy != nil
}

func buildStrategyRefsArg(sc StrategyConfig, closeOwner string, invertOpen bool) ([]string, error) {
	return buildStrategyRefsArgWithSide(sc, closeOwner, invertOpen, "")
}

func buildStrategyRefsArgWithSide(sc StrategyConfig, closeOwner string, invertOpen bool, openSide string) ([]string, error) {
	if openSide != "" && !validRegimeSideRequest(openSide) {
		return nil, fmt.Errorf("open_side %q must be %q, %q or %q", openSide, regimeSideLong, regimeSideShort, regimeSideNone)
	}
	if openSide != "" && sc.Platform != "hyperliquid" {
		return nil, fmt.Errorf("open_side is only sent to hyperliquid checks (platform %q)", sc.Platform)
	}
	openName := effectiveOpenStrategy(sc)
	if !sendsStrategyRefs(sc) {
		return nil, nil
	}
	payload := map[string]interface{}{}
	if openName != "" {
		payload["open"] = StrategyRef{Name: openName, Params: sc.OpenStrategy.Params}
	}
	if refs := sc.closeRefs(); len(refs) > 0 {
		payload["closes"] = refs
	}
	if closeOwner != "" {
		payload["close_owner"] = closeOwner
	}
	if invertOpen {
		payload["invert_open_signal"] = true
	}
	if openSide != "" {
		payload["open_side"] = openSide
	}
	if ov := regimeOverrideStrategyRefsValue(sc, nil); ov != nil {
		payload["regime_override"] = ov
	}
	blob, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return []string{"--strategy-refs", string(blob)}, nil
}

func appendPositionFloatArg(args []string, flag string, value float64) []string {
	if value == 0 {
		return args
	}
	return append(args, flag+"="+strconv.FormatFloat(value, 'f', -1, 64))
}

func appendRegimeArgs(args []string, sc StrategyConfig, regime *RegimeConfig) []string {
	if regime == nil || !regime.Enabled {
		return args
	}
	regime = regimeConfigForStrategy(sc, regime)
	if regimeConfigHasSpans(regime) {
		return args
	}
	out := append(args, "--regime-enabled")
	if blob := regimeWindowsSpecJSON(regime); blob != "" {
		out = append(out, "--regime-windows-spec-json", blob)
	}
	out = append(out, "--ohlcv-limit", strconv.Itoa(regimeRequiredOhlcvLimit(regime)))
	return out
}

func appendRegimePayloadArg(args []string, sc StrategyConfig, regime *RegimeConfig) []string {
	raw, ok := globalRegimeStore.InjectionJSONForStrategy(sc, regime)
	if !ok {
		return args
	}
	return append(args, "--regime-payload-json", raw)
}

func appendStrategyRegimeWindowArgs(args []string, sc StrategyConfig, regime *RegimeConfig) []string {
	if regime == nil || !regime.Enabled || !regimeMultiWindowEnabled(regime) {
		return args
	}
	out := append([]string{}, args...)
	if key := resolveStrategyRegimeWindow(sc, "atr", regime); key != "" && key != regimeWindowDefaultKey {
		out = append(out, "--regime-atr-window", key)
	}
	return out
}

func positionCtxForSymbol(s *StrategyState, symbol string, sc StrategyConfig, regime *RegimeConfig) PositionCtx {
	if s == nil || strings.TrimSpace(symbol) == "" {
		return PositionCtx{}
	}
	return positionCtxForCheck(sc, s.Positions[symbol], regime)
}

func positionCtxFromPosition(pos *Position) PositionCtx {
	if pos == nil {
		return PositionCtx{}
	}
	return PositionCtx{
		Side:                            pos.Side,
		AvgCost:                         pos.AvgCost,
		Quantity:                        pos.Quantity,
		InitialQuantity:                 pos.InitialQuantity,
		EntryATR:                        pos.EntryATR,
		RiskAnchorPrice:                 pos.RiskAnchorPrice,
		Regime:                          pos.Regime,
		DirectionalRegime:               pos.Regime,
		RegimeWindows:                   cloneStringMap(pos.RegimeWindows),
		RegimeSnapshots:                 cloneRegimeSnapshots(pos.RegimeSnapshots),
		Profile:                         pos.OpenProfile,
		DirectionCertifiedAtOpen:        pos.DirectionCertifiedAtOpen,
		DirectionCertifiedStatesAtOpen:  cloneStringMap(pos.DirectionCertifiedStatesAtOpen),
		OpenedAt:                        pos.OpenedAt,
		StopLossTriggerPx:               pos.StopLossTriggerPx,
		RatchetFallbackNormalizePending: pos.RatchetFallbackNormalizePending,
		RestingTPScannedOpenMs:          pos.RestingTPScannedOpenMs,
		RestingTPReachPx:                pos.RestingTPReachPx,
		RestingTPStopTriggerPx:          pos.RestingTPStopTriggerPx,
	}
}

func formatStrategyRef(ref StrategyRef) string {
	if len(ref.Params) == 0 {
		return strconv.Quote(ref.Name)
	}
	return strconv.Quote(ref.Name) + formatParamsSummary(ref.Params)
}

func formatStrategyRefList(refs []StrategyRef) string {
	out := make([]string, 0, len(refs))
	for _, r := range refs {
		out = append(out, formatStrategyRef(r))
	}
	return "[" + strings.Join(out, ", ") + "]"
}

func formatParamsSummary(params map[string]interface{}) string {
	if len(params) == 0 {
		return ""
	}
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%v", k, params[k]))
	}
	return "{" + strings.Join(parts, ",") + "}"
}

func maxCloseFraction(fractions []float64) float64 {
	max := 0.0
	for _, f := range fractions {
		if f < 0 {
			f = 0
		}
		if f > 1 {
			f = 1
		}
		if f > max {
			max = f
		}
	}
	return max
}

func composeOpenCloseSignal(openAction string, closeFraction float64, positionSide string) int {
	if closeFraction < 0 {
		closeFraction = 0
	}
	if closeFraction > 1 {
		closeFraction = 1
	}
	if closeFraction > 0 {
		switch positionSide {
		case "long":
			return -1
		case "short":
			return 1
		default:
			return 0
		}
	}
	if positionSide != "" {
		return 0
	}
	switch strings.ToLower(strings.TrimSpace(openAction)) {
	case "long":
		return 1
	case "short":
		return -1
	default:
		return 0
	}
}

var sameSideCloseAlerted sync.Map

func guardSameSideClose(sc StrategyConfig, result *HyperliquidResult, posSide string, posQty float64, notifier *MultiNotifier, logger *StrategyLogger) {
	if result == nil {
		return
	}
	symbol := result.Symbol
	if symbol == "" {
		symbol = hyperliquidSymbol(sc.Args)
	}
	key := sc.ID + "|" + symbol
	if posQty <= 0 {
		sameSideCloseAlerted.Delete(key)
		return
	}
	if result.CloseFraction <= 0 {
		return
	}
	sameSide := (posSide == "long" && result.Signal > 0) || (posSide == "short" && result.Signal < 0)
	if !sameSide {
		return
	}
	result.Signal = 0
	result.CloseFraction = 0
	if logger != nil {
		logger.Warn("Same-side close on %s %s zeroed before the gates — a close must not become an add", posSide, symbol)
	}
	if _, loaded := sameSideCloseAlerted.LoadOrStore(key, struct{}{}); loaded {
		return
	}
	if notifier != nil && notifier.HasBackends() {
		msg := fmt.Sprintf("**HL SAME-SIDE CLOSE HELD** [%s] %s — a close signal arrived on the %s side already held, so this cycle takes no order. On-chain stops still rest.", sc.ID, symbol, posSide)
		notifier.SendOwnerDM(msg)
	}
}
