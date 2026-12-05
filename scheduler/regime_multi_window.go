package main

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

const (
	regimeWindowDefaultKey   = "default"
	regimeWindowReservedName = "regime"
	regimeOhlcvBaseLimit     = 200
	regimeOhlcvMargin        = 10
)

type RegimeSnapshot struct {
	Ready     bool               `json:"ready"`
	Bars      int                `json:"bars"`
	Need      int                `json:"need"`
	Available bool               `json:"-"`
	Regime    string             `json:"regime"`
	Score     float64            `json:"score"`
	Metrics   map[string]float64 `json:"metrics,omitempty"`
}

func (s *RegimeSnapshot) UnmarshalJSON(data []byte) error {
	*s = RegimeSnapshot{}
	var raw struct {
		Ready   *bool              `json:"ready"`
		Bars    *int               `json:"bars"`
		Need    *int               `json:"need"`
		Regime  *string            `json:"regime"`
		Score   float64            `json:"score"`
		Metrics map[string]float64 `json:"metrics"`
	}
	if err := json.Unmarshal(data, &raw); err != nil || raw.Ready == nil || raw.Bars == nil || raw.Need == nil || raw.Regime == nil {
		return nil
	}
	if *raw.Bars < 0 || *raw.Need <= 0 || *raw.Ready != (*raw.Bars >= *raw.Need) || *raw.Ready != (strings.TrimSpace(*raw.Regime) != "") {
		return nil
	}
	*s = RegimeSnapshot{Ready: *raw.Ready, Bars: *raw.Bars, Need: *raw.Need, Regime: strings.TrimSpace(*raw.Regime), Score: raw.Score, Metrics: raw.Metrics, Available: true}
	return nil
}

func regimeRequiredBars(period int, classifier string) int {
	if period < 2 {
		period = 14
	}
	classifier = strings.TrimSpace(strings.ToLower(classifier))
	if classifier == "composite" || classifier == "composite7" {
		adxPeriod := min(period, 14)
		return max(period, 2*adxPeriod+1)
	}
	return 2*period + 1
}

func (s RegimeSnapshot) validated(spec RegimeWindowSpec) RegimeSnapshot {
	if !s.Available || s.Need != regimeRequiredBars(spec.Period, spec.Classifier) {
		return RegimeSnapshot{}
	}
	if s.Ready {
		valid := false
		for _, label := range regimeLabelsForClassifier(spec.Classifier) {
			if label == s.Regime {
				valid = true
				break
			}
		}
		if !valid {
			return RegimeSnapshot{}
		}
	}
	return s
}

func (s RegimeSnapshot) Display() string {
	if !s.Available {
		return "unavailable"
	}
	if !s.Ready {
		return fmt.Sprintf("warming (%d/%d)", s.Bars, s.Need)
	}
	return s.Regime
}

type RegimePayload struct {
	Snapshot  *RegimeSnapshot
	Legacy    string
	Windows   map[string]RegimeSnapshot
	MultiMode bool
	Override  *regimeOverrideApplied
}

func (p RegimePayload) IsEmpty() bool {
	if p.MultiMode {
		return len(p.Windows) == 0
	}
	return p.Snapshot == nil && strings.TrimSpace(p.Legacy) == ""
}

func (p RegimePayload) PrimaryLabel(rc *RegimeConfig) string {
	if !p.MultiMode {
		if p.Snapshot != nil {
			return p.Snapshot.Regime
		}
		return strings.TrimSpace(p.Legacy)
	}
	key := primaryRegimeWindowKey(rc)
	if key != "" {
		if snap, ok := p.Windows[key]; ok {
			return strings.TrimSpace(snap.Regime)
		}
	}
	for _, name := range sortedRegimeWindowNames(p.Windows) {
		if snap, ok := p.Windows[name]; ok {
			return strings.TrimSpace(snap.Regime)
		}
	}
	return ""
}

func (p RegimePayload) Label(windowKey string, rc *RegimeConfig) string {
	key := normalizeRegimeWindowKey(windowKey)
	if !p.MultiMode {
		if p.Snapshot != nil {
			return p.Snapshot.Regime
		}
		return strings.TrimSpace(p.Legacy)
	}
	if key == "" || key == regimeWindowDefaultKey {
		if regimeMultiWindowEnabled(rc) {
			key = primaryRegimeWindowKey(rc)
		} else {
			key = regimeWindowDefaultKey
		}
	}
	if key == "" {
		return ""
	}
	if snap, ok := p.Windows[key]; ok {
		return strings.TrimSpace(snap.Regime)
	}
	return ""
}

func (p RegimePayload) Snapshots() map[string]RegimeSnapshot {
	if !p.MultiMode {
		if p.Snapshot == nil {
			return nil
		}
		return map[string]RegimeSnapshot{regimeWindowDefaultKey: *p.Snapshot}
	}
	out := make(map[string]RegimeSnapshot, len(p.Windows))
	for key, snap := range p.Windows {
		out[key] = snap
	}
	return out
}

func (p RegimePayload) WindowLabels() map[string]string {
	if !p.MultiMode && p.Snapshot == nil {
		if p.Legacy == "" {
			return nil
		}
		return map[string]string{regimeWindowDefaultKey: p.Legacy}
	}
	out := make(map[string]string)
	for name, snap := range p.Snapshots() {
		if name != regimeWindowReservedName {
			out[name] = snap.Regime
		}
	}
	return out
}

func (p RegimePayload) WindowSnapshot(key string, rc *RegimeConfig) RegimeSnapshot {
	if !p.MultiMode {
		if p.Snapshot != nil {
			return *p.Snapshot
		}
		return RegimeSnapshot{}
	}
	if key == "" || key == regimeWindowDefaultKey {
		if regimeMultiWindowEnabled(rc) {
			key = primaryRegimeWindowKey(rc)
		} else {
			key = regimeWindowDefaultKey
		}
	}
	return p.Windows[key]
}

func (p RegimePayload) MarshalJSON() ([]byte, error) {
	if p.MultiMode {
		return json.Marshal(p.Windows)
	}
	if p.Snapshot != nil {
		return json.Marshal(p.Snapshot)
	}
	return json.Marshal(p.Legacy)
}

func (p *RegimePayload) UnmarshalJSON(data []byte) error {
	*p = RegimePayload{}
	if len(data) == 0 || string(data) == "null" {
		return nil
	}
	var legacy string
	if err := json.Unmarshal(data, &legacy); err == nil {
		p.Snapshot = &RegimeSnapshot{}
		return nil
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		p.Snapshot = &RegimeSnapshot{}
		return nil
	}
	if _, ok := raw["regime"]; ok {
		var snap RegimeSnapshot
		_ = json.Unmarshal(data, &snap)
		p.Snapshot = &snap
		p.Legacy = snap.Regime
		return nil
	}
	p.MultiMode = true
	p.Windows = make(map[string]RegimeSnapshot, len(raw))
	for name, blob := range raw {
		var snap RegimeSnapshot
		_ = json.Unmarshal(blob, &snap)
		p.Windows[strings.TrimSpace(name)] = snap
	}
	return nil
}

func normalizeRegimeWindowKey(key string) string {
	return strings.TrimSpace(strings.ToLower(key))
}

func primaryRegimeWindowKey(rc *RegimeConfig) string {
	if rc == nil || len(rc.Windows) == 0 {
		return ""
	}
	if _, ok := rc.Windows["medium"]; ok {
		return "medium"
	}
	names := sortedRegimeWindowNamesFromConfig(rc.Windows)
	if len(names) == 0 {
		return ""
	}
	return names[0]
}

func sortedRegimeWindowNames(windows map[string]RegimeSnapshot) []string {
	names := make([]string, 0, len(windows))
	for name := range windows {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func sortedRegimeWindowNamesFromConfig(windows RegimeWindowsMap) []string {
	names := make([]string, 0, len(windows))
	for name := range windows {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func regimeMultiWindowEnabled(rc *RegimeConfig) bool {
	return rc != nil && rc.Enabled && len(rc.Windows) > 0
}

func resolveStrategyRegimeWindow(sc StrategyConfig, field string, rc *RegimeConfig) string {
	var configured string
	switch field {
	case "gate":
		configured = sc.RegimeGateWindow
	case "atr":
		configured = sc.RegimeATRWindow
	case "directional":
		configured = sc.RegimeDirectionalWindow
	default:
		return ""
	}
	key := normalizeRegimeWindowKey(configured)
	if key == "" || key == regimeWindowDefaultKey {
		if regimeMultiWindowEnabled(rc) {
			return primaryRegimeWindowKey(rc)
		}
		return regimeWindowDefaultKey
	}
	return key
}

func strategyRegimeWindowConfigured(sc StrategyConfig, field string) string {
	switch field {
	case "gate":
		return sc.RegimeGateWindow
	case "atr":
		return sc.RegimeATRWindow
	case "directional":
		return sc.RegimeDirectionalWindow
	default:
		return ""
	}
}

func formatRegimeWindowSelectorInspect(sc StrategyConfig, field string, rc *RegimeConfig) string {
	configured := strategyRegimeWindowConfigured(sc, field)
	resolved := resolveStrategyRegimeWindow(sc, field, rc)
	key := normalizeRegimeWindowKey(configured)
	if key == "" || key == regimeWindowDefaultKey {
		if strings.TrimSpace(configured) == "" {
			return fmt.Sprintf("(default) → %q", resolved)
		}
		return fmt.Sprintf("%q (default) → %q", configured, resolved)
	}
	return fmt.Sprintf("%q → %q", configured, resolved)
}

func regimeWindowSelectorJSON(sc StrategyConfig, field string, rc *RegimeConfig) map[string]string {
	return map[string]string{
		"configured": strategyRegimeWindowConfigured(sc, field),
		"resolved":   resolveStrategyRegimeWindow(sc, field, rc),
	}
}

func regimeRequiredOhlcvLimit(rc *RegimeConfig) int {
	maxPeriod := 14
	if rc != nil {
		if rc.Period > maxPeriod {
			maxPeriod = rc.Period
		}
		for _, spec := range rc.Windows {
			if spec.Period > maxPeriod {
				maxPeriod = spec.Period
			}
		}
	}
	warmup := regimeRequiredBars(maxPeriod, "adx")
	limit := warmup + regimeOhlcvMargin
	if limit < regimeOhlcvBaseLimit {
		limit = regimeOhlcvBaseLimit
	}
	return limit
}

func regimeLabelFromWindows(windows map[string]string, windowKey string, rc *RegimeConfig) string {
	if len(windows) == 0 {
		return ""
	}
	key := normalizeRegimeWindowKey(windowKey)
	if key == "" || key == regimeWindowDefaultKey {
		if regimeMultiWindowEnabled(rc) {
			key = primaryRegimeWindowKey(rc)
		}
	}
	if key == regimeWindowDefaultKey {
		if label, ok := windows[regimeWindowDefaultKey]; ok {
			return strings.TrimSpace(label)
		}
		return ""
	}
	if label, ok := windows[key]; ok {
		return strings.TrimSpace(label)
	}
	return ""
}

func validateRegimeWindowsConfig(cfg *Config) []string {
	if cfg == nil || cfg.Regime == nil {
		return nil
	}
	rc := cfg.Regime
	var errs []string
	if len(rc.Windows) > 0 && !rc.Enabled {
		errs = append(errs, "regime.windows requires regime.enabled=true")
	}
	seen := make(map[string]bool)
	for name, spec := range rc.Windows {
		trimmed := strings.TrimSpace(name)
		if trimmed == "" {
			errs = append(errs, "regime.windows: window names must be non-empty")
			continue
		}
		if seen[strings.ToLower(trimmed)] {
			errs = append(errs, fmt.Sprintf("regime.windows: duplicate window name %q", trimmed))
		}
		if normalizeRegimeWindowKey(trimmed) == regimeWindowReservedName {
			errs = append(errs, fmt.Sprintf("regime.windows: window name %q is reserved (conflicts with legacy regime snapshot JSON)", trimmed))
		}
		seen[strings.ToLower(trimmed)] = true
		errs = append(errs, validateRegimeWindowSpec(trimmed, spec, rc)...)
	}
	multi := regimeMultiWindowEnabled(rc)
	if len(rc.DisplayWindows) > 0 {
		if !multi {
			errs = append(errs, "regime.display_windows requires regime.windows to be configured")
		} else {
			for _, name := range rc.DisplayWindows {
				key := normalizeRegimeWindowKey(name)
				if key == "" {
					continue
				}
				if !regimeWindowExists(rc, key) {
					errs = append(errs, fmt.Sprintf("regime.display_windows: %q not found in regime.windows (valid: %s)", name, strings.Join(sortedRegimeWindowNamesFromConfig(rc.Windows), ", ")))
				}
			}
		}
	}
	for _, sc := range cfg.Strategies {
		prefix := fmt.Sprintf("strategy[%s]", sc.ID)
		for _, pair := range []struct {
			field string
			value string
		}{
			{"regime_gate_window", sc.RegimeGateWindow},
			{"regime_atr_window", sc.RegimeATRWindow},
			{"regime_directional_window", sc.RegimeDirectionalWindow},
		} {
			key := normalizeRegimeWindowKey(pair.value)
			if key == "" || key == regimeWindowDefaultKey {
				continue
			}
			if !multi {
				errs = append(errs, fmt.Sprintf("%s: %s=%q requires regime.windows to be configured", prefix, pair.field, pair.value))
				continue
			}
			if !regimeWindowExists(rc, key) {
				errs = append(errs, fmt.Sprintf("%s: %s=%q not found in regime.windows (valid: %s)", prefix, pair.field, pair.value, strings.Join(sortedRegimeWindowNamesFromConfig(rc.Windows), ", ")))
			}
		}
	}
	return errs
}

func regimeWindowSpec(rc *RegimeConfig, key string) (RegimeWindowSpec, bool) {
	if rc == nil {
		return RegimeWindowSpec{}, false
	}
	normalized := normalizeRegimeWindowKey(key)
	for name, spec := range rc.Windows {
		if normalizeRegimeWindowKey(name) == normalized {
			return spec, true
		}
	}
	return RegimeWindowSpec{}, false
}

func regimeWindowExists(rc *RegimeConfig, key string) bool {
	_, ok := regimeWindowSpec(rc, key)
	return ok
}

func syncStrategyRegimeState(stratState *StrategyState, payload RegimePayload, rc *RegimeConfig) {
	if stratState == nil {
		return
	}
	stratState.Regime = payload.PrimaryLabel(rc)
	stratState.RegimeWindows = cloneStringMap(payload.WindowLabels())
	stratState.RegimeSnapshots = payload.Snapshots()
	measured := payload.measured()
	stratState.RegimeMeasured = measured.PrimaryLabel(rc)
	stratState.RegimeMeasuredWindows = cloneStringMap(measured.WindowLabels())
	source, revision := regimeOverrideSourceMeasured, int64(0)
	if payload.Override != nil {
		source, revision = regimeOverrideSourceOverride, payload.Override.Revision
	}
	if (stratState.RegimeSource != "" && stratState.RegimeSource != source) || stratState.RegimeOverrideRevision != revision {
		for _, pos := range stratState.Positions {
			if pos != nil {
				pos.RegimePendingLabel = ""
				pos.RegimePendingCount = 0
			}
		}
	}
	stratState.RegimeSource, stratState.RegimeOverrideRevision = source, revision
}

func strategyRegimeWindowField(sc StrategyConfig, field string) string {
	switch field {
	case "gate":
		return sc.RegimeGateWindow
	case "atr":
		return sc.RegimeATRWindow
	case "directional":
		return sc.RegimeDirectionalWindow
	default:
		return ""
	}
}

func positionFeatureRegimeLabel(pos *Position, sc StrategyConfig, feature string) string {
	if pos == nil {
		return ""
	}
	if feature == "atr" {
		if label, ok := regimeOverrideFrozenProtectionLabel(sc, pos); ok {
			return label
		}
	}
	return positionMeasuredFeatureRegimeLabel(pos, sc, feature)
}

func positionMeasuredATRRegimeLabel(pos *Position, sc StrategyConfig) string {
	if pos == nil {
		return ""
	}
	return positionMeasuredFeatureRegimeLabel(pos, sc, "atr")
}

func positionMeasuredFeatureRegimeLabel(pos *Position, sc StrategyConfig, feature string) string {
	key := normalizeRegimeWindowKey(strategyRegimeWindowField(sc, feature))
	if key == "" || key == regimeWindowDefaultKey {
		if snap, ok := pos.RegimeSnapshots[regimeWindowReservedName]; ok {
			return snap.Regime
		}
	}
	if key != "" && key != regimeWindowDefaultKey && len(pos.RegimeWindows) > 0 {
		if label, ok := pos.RegimeWindows[key]; ok {
			return strings.TrimSpace(label)
		}
	}
	return strings.TrimSpace(pos.Regime)
}

func positionATRRegimeLabel(pos *Position, sc StrategyConfig) string {
	return positionFeatureRegimeLabel(pos, sc, "atr")
}

func positionDirectionalRegimeLabel(pos *Position, sc StrategyConfig) string {
	return positionFeatureRegimeLabel(pos, sc, "directional")
}

func strategyCurrentDirectionalRegime(stratState *StrategyState, sc StrategyConfig) string {
	if stratState == nil {
		return ""
	}
	key := normalizeRegimeWindowKey(sc.RegimeDirectionalWindow)
	if key != "" && key != regimeWindowDefaultKey && len(stratState.RegimeWindows) > 0 {
		if label, ok := stratState.RegimeWindows[key]; ok {
			return strings.TrimSpace(label)
		}
	}
	return strings.TrimSpace(stratState.Regime)
}

func strategyDisplayRegimeLabel(stratState *StrategyState, sc StrategyConfig, rc *RegimeConfig) string {
	if stratState == nil {
		return ""
	}
	if len(stratState.RegimeSnapshots) > 0 {
		return stratState.RegimeSnapshots[resolveStrategyRegimeWindow(sc, "gate", rc)].Display()
	}
	key := normalizeRegimeWindowKey(sc.RegimeGateWindow)
	if key != "" && key != regimeWindowDefaultKey && len(stratState.RegimeWindows) > 0 {
		if label, ok := stratState.RegimeWindows[key]; ok {
			return strings.TrimSpace(label)
		}
	}
	return strings.TrimSpace(stratState.Regime)
}

func positionCtxForCheck(sc StrategyConfig, pos *Position, regime *RegimeConfig) PositionCtx {
	ctx := positionCtxFromPosition(pos)
	if pos == nil {
		return ctx
	}
	ctx.Regime = positionATRRegimeLabel(pos, sc)
	ctx.DirectionalRegime = positionDirectionalRegimeLabel(pos, sc)
	if label := protectionATRRegimeLabel(pos, sc); label != "" {
		ctx.Regime = label
	}
	if sc.Platform == "hyperliquid" {
		ctx.OnChainTPResting, ctx.OnChainTPBlocked = hlOnChainTPState(sc, pos)
	}
	ctx.RestingTP = restingTPRuleRequestFor(sc, pos, ctx)
	ctx.StopATR = liveATRStopRequestFor(sc, pos)
	return ctx
}

func regimePayloadValue(p *RegimePayload) RegimePayload {
	if p == nil {
		return RegimePayload{}
	}
	return *p
}

func regimeGateLabel(sc StrategyConfig, payload RegimePayload, rc *RegimeConfig) string {
	return payload.Label(resolveStrategyRegimeWindow(sc, "gate", rc), rc)
}

func regimeDirectionalLabel(sc StrategyConfig, payload RegimePayload, rc *RegimeConfig) string {
	return payload.Label(resolveStrategyRegimeWindow(sc, "directional", rc), rc)
}

func applyRegimeGate(sc StrategyConfig, payload RegimePayload, rc *RegimeConfig, posQty float64) (gateLabel string, blocked bool) {
	gateLabel = regimeGateLabel(sc, payload, rc)
	failClosed := resolveRegimeGateOnFailure(sc, rc) == RegimeGateOnFailureClosed
	return gateLabel, regimeBlocksOpen(sc.AllowedRegimes, gateLabel, posQty, failClosed)
}

func strategyRegimeStopDependent(sc StrategyConfig) bool {
	return sc.StopLossATRMultRegime.IsConfigured() || sc.TrailingStopATRMultRegime.IsConfigured() || strategyUsesUnifiedRegimeClose(sc)
}

func regimeDependencyHold(sc StrategyConfig, current, decision RegimePayload, rc *RegimeConfig, stopOnly bool) string {
	if hold := regimeOverrideHold(sc); hold != "" {
		return hold
	}
	rc = regimeConfigForStrategy(sc, rc)
	type dependency struct {
		name, key string
		payload   RegimePayload
		required  bool
	}
	deps := []dependency{}
	if strategyRegimeStopDependent(sc) {
		deps = append(deps, dependency{"stop", resolveStrategyRegimeWindow(sc, "atr", rc), current, true})
	}
	if !stopOnly && rc != nil && rc.Enabled {
		if len(sc.AllowedRegimes) > 0 {
			deps = append(deps, dependency{"gate", resolveStrategyRegimeWindow(sc, "gate", rc), decision, false})
		}
		if sc.RegimeProfileAllocation.IsConfigured() {
			deps = append(deps, dependency{"profile", sc.RegimeProfileAllocation.Window, current, true})
		}
		if sc.RegimeDirectionalPolicy.IsConfigured() || sc.RegimeSide {
			deps = append(deps, dependency{"directional", resolveStrategyRegimeWindow(sc, "directional", rc), current, true})
		}
	}
	for _, dep := range deps {
		if dep.payload.IsEmpty() && !dep.required {
			continue
		}
		key, snap := regimeDependencySnapshot(dep.key, dep.payload, rc)
		if !snap.Available {
			return fmt.Sprintf("regime %s window %s unavailable", dep.name, key)
		}
		if !snap.Ready {
			return fmt.Sprintf("regime %s window %s warming (%d/%d)", dep.name, key, snap.Bars, snap.Need)
		}
	}
	return ""
}

func applyRegimeReadinessHold(hold string, signal *int, closeFraction *float64, posQty float64, posSide string, allowsLong, allowsShort bool, logger *StrategyLogger) bool {
	if hold == "" || !pausedBlocksSignal(*signal, *closeFraction, posQty, posSide, allowsLong, allowsShort) {
		return false
	}
	reverses := posQty > 0 && ((*signal == -1 && posSide != "short") || (*signal == 1 && posSide == "short"))
	if reverses {
		*closeFraction = 1.0
		if logger != nil {
			logger.Info("%s; the reversal closes the open %s position and opens no new side", hold, posSide)
		}
		return false
	}
	*signal = 0
	if logger != nil {
		logger.Info("%s", hold)
	}
	return true
}

func regimeDependencySnapshot(windowKey string, payload RegimePayload, rc *RegimeConfig) (string, RegimeSnapshot) {
	key := normalizeRegimeWindowKey(windowKey)
	if key == "" || key == regimeWindowDefaultKey {
		key = primaryRegimeWindowKey(rc)
		if key == "" {
			key = regimeWindowDefaultKey
		}
	}
	snap := payload.WindowSnapshot(key, rc)
	if rc != nil && len(rc.Windows) > 1 && !payload.MultiMode {
		snap = RegimeSnapshot{}
	}
	spec, ok := regimeWindowSpec(rc, key)
	if ok {
		spec = spec.resolvedForEmit(rc)
	} else {
		period := 14
		if rc != nil && rc.Period > 0 {
			period = rc.Period
		}
		spec = RegimeWindowSpec{Period: period, Classifier: "adx"}
	}
	return key, snap.validated(spec)
}

func backfillPositionStopRegimeEvidence(s *StrategyState, sc StrategyConfig, payload RegimePayload, rc *RegimeConfig) bool {
	if s == nil || !strategyRegimeStopDependent(sc) {
		return false
	}
	pos := s.Positions[sc.Symbol]
	if pos == nil || pos.Quantity <= 0 || positionMeasuredATRRegimeLabel(pos, sc) != "" {
		return false
	}
	rc = regimeConfigForStrategy(sc, rc)
	_, snap := regimeDependencySnapshot(resolveStrategyRegimeWindow(sc, "atr", rc), payload, rc)
	if !snap.Available || !snap.Ready || snap.Regime == "" {
		return false
	}
	snapshots := cloneRegimeSnapshots(pos.RegimeSnapshots)
	if snapshots == nil {
		snapshots = map[string]RegimeSnapshot{}
	}
	stopKey := normalizeRegimeWindowKey(sc.RegimeATRWindow)
	if stopKey == "" || stopKey == regimeWindowDefaultKey {
		snapshots[regimeWindowReservedName] = snap
	} else {
		snapshots[stopKey] = snap
		windows := cloneStringMap(pos.RegimeWindows)
		if windows == nil {
			windows = map[string]string{}
		}
		windows[stopKey] = snap.Regime
		pos.RegimeWindows = windows
	}
	pos.RegimeSnapshots = snapshots
	return positionMeasuredATRRegimeLabel(pos, sc) != ""
}

func regimeGateFailClosedActive(sc StrategyConfig, stratState *StrategyState, rc *RegimeConfig) bool {
	if len(sc.AllowedRegimes) == 0 || resolveRegimeGateOnFailure(sc, rc) != RegimeGateOnFailureClosed {
		return false
	}
	if stratState != nil && (len(stratState.Positions) > 0 || len(stratState.OptionPositions) > 0) {
		return false
	}
	payload := globalRegimeStore.PayloadForStrategy(sc, rc)
	return strings.TrimSpace(regimeGateLabel(sc, payload, rc)) == ""
}

func decorateRegimeLabelGateClosed(label string) string {
	if strings.TrimSpace(label) == "" {
		return "? (gate closed)"
	}
	return label + " (gate closed)"
}

func stampPositionRegimeFromPayload(s *StrategyState, symbol string, payload RegimePayload, sc StrategyConfig, rc *RegimeConfig) {
	if s == nil {
		return
	}
	pos, exists := s.Positions[symbol]
	if !exists || pos == nil {
		return
	}
	if pos.RegimeSnapshots != nil || len(pos.RegimeWindows) > 0 || pos.Regime != "" {
		return
	}
	if payload.Override != nil && pos.RegimeOverrideAtOpen == nil {
		pos.RegimeOverrideAtOpen = cloneRegimeOverrideApplied(payload.Override)
	}
	payload = payload.measured()
	pos.RegimeWindows = cloneStringMap(payload.WindowLabels())
	pos.RegimeSnapshots = entryRegimeSnapshots(payload, rc)
	if pos.RegimeSnapshots == nil {
		pos.RegimeSnapshots = map[string]RegimeSnapshot{regimeWindowDefaultKey: {}}
	}
	pos.Regime = payload.Label(resolveStrategyRegimeWindow(sc, "gate", rc), rc)
}

func regimeWindowFieldsEqual(a, b StrategyConfig) bool {
	return normalizeRegimeWindowKey(a.RegimeGateWindow) == normalizeRegimeWindowKey(b.RegimeGateWindow) &&
		normalizeRegimeWindowKey(a.RegimeATRWindow) == normalizeRegimeWindowKey(b.RegimeATRWindow) &&
		normalizeRegimeWindowKey(a.RegimeDirectionalWindow) == normalizeRegimeWindowKey(b.RegimeDirectionalWindow)
}

func tradeAlertRegimeWindowKey(sc StrategyConfig, trade Trade, rc *RegimeConfig) string {
	if trade.TradeType == scaleInTradeType || trade.Manual {
		return resolveStrategyRegimeWindow(sc, "gate", rc)
	}
	return primaryRegimeWindowKey(rc)
}

var optionsAlertRegimeConfig = parseOptionsAlertRegimeConfig()

func parseOptionsAlertRegimeConfig() *RegimeConfig {
	var windows RegimeWindowsMap
	if err := json.Unmarshal([]byte(optionsRegimeWindowsSpecJSON), &windows); err != nil || len(windows) == 0 {
		return nil
	}
	return &RegimeConfig{Enabled: true, Timeframe: optionsRegimeTimeframe, Windows: windows}
}

func tradeAlertRegimeConfig(sc StrategyConfig, rc *RegimeConfig) *RegimeConfig {
	if sc.Type == "options" {
		return optionsAlertRegimeConfig
	}
	return rc
}

func tradeAlertRegimeTimeframe(sc StrategyConfig, rc *RegimeConfig) string {
	if sc.Type == "options" {
		return optionsRegimeTimeframe
	}
	_, timeframe := strategyRegimeSymbolTimeframe(sc.Args, rc)
	return normalizeRegimeTimeframe(timeframe)
}

func tradeAlertRegimeWindowSpan(sc StrategyConfig, trade Trade, rc *RegimeConfig) (string, string) {
	rc = tradeAlertRegimeConfig(sc, rc)
	if rc == nil {
		return "", ""
	}
	rc = regimeConfigForStrategy(sc, rc)
	key := tradeAlertRegimeWindowKey(sc, trade, rc)
	period := rc.Period
	spec, exists := regimeWindowSpec(rc, key)
	if exists && spec.hasSpan() {
		return "", ""
	}
	if exists && spec.Period > 0 {
		period = spec.Period
	}
	if period <= 0 {
		return "", ""
	}
	tfDur, ok := diagTimeframeDuration(tradeAlertRegimeTimeframe(sc, rc))
	if !ok {
		return "", ""
	}
	windowName := ""
	if exists {
		windowName = key
	}
	return windowName, formatRegimeWindowSpan(time.Duration(period) * tfDur)
}

func formatRegimeWindowSpan(d time.Duration) string {
	if d <= 0 {
		return ""
	}
	if d >= 24*time.Hour {
		return fmt.Sprintf("%dd", int(math.Round(d.Hours()/24)))
	}
	if d >= time.Hour {
		return fmt.Sprintf("%dh", int(math.Round(d.Hours())))
	}
	return fmt.Sprintf("%dm", int(math.Round(d.Minutes())))
}

func formatTradeAlertRegimeExtra(sc StrategyConfig, trade Trade, rc *RegimeConfig) string {
	window, span := tradeAlertRegimeWindowSpan(sc, trade, rc)
	switch {
	case window != "" && span != "":
		return fmt.Sprintf("Regime %s (%s): %s", window, span, trade.Regime)
	case span != "":
		return fmt.Sprintf("Regime (%s): %s", span, trade.Regime)
	}
	return "Regime: " + trade.Regime
}

func cloneRegimeSnapshots(src map[string]RegimeSnapshot) map[string]RegimeSnapshot {
	if src == nil {
		return nil
	}
	out := make(map[string]RegimeSnapshot, len(src))
	for key, snap := range src {
		if snap.Metrics != nil {
			metrics := make(map[string]float64, len(snap.Metrics))
			for name, value := range snap.Metrics {
				metrics[name] = value
			}
			snap.Metrics = metrics
		}
		out[key] = snap
	}
	return out
}

func entryRegimeSnapshots(payload RegimePayload, rc *RegimeConfig) map[string]RegimeSnapshot {
	if payload.IsEmpty() {
		return map[string]RegimeSnapshot{}
	}
	snapshots := payload.Snapshots()
	if snapshots == nil {
		return map[string]RegimeSnapshot{regimeWindowReservedName: {}}
	}
	snapshots[regimeWindowReservedName] = payload.WindowSnapshot(resolveStrategyRegimeWindow(StrategyConfig{}, "atr", rc), rc)
	return cloneRegimeSnapshots(snapshots)
}
