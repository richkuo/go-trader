package main

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
)

const (
	regimeClassifierADX       = "adx"
	regimeClassifierComposite = "composite"
)

var defaultCompositeThresholds = RegimeCompositeThresholds{
	ReturnEff:  0.05,
	RangeEff:   0.03,
	ADX:        25.0,
	Efficiency: 0.5,
}

type RegimeCompositeThresholds struct {
	ReturnEff  float64 `json:"return_eff"`
	RangeEff   float64 `json:"range_eff"`
	ADX        float64 `json:"adx"`
	Efficiency float64 `json:"efficiency"`
}

func (t *RegimeCompositeThresholds) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	var out RegimeCompositeThresholds
	var oldReturn, newReturn *float64
	var oldRange, newRange *float64
	for key, blob := range raw {
		v, err := decodeCompositeThresholdValue(key, blob)
		if err != nil {
			return err
		}
		switch key {
		case "return_eff":
			newReturn = &v
		case "return_pct":
			oldReturn = &v
		case "range_eff":
			newRange = &v
		case "range_pct":
			oldRange = &v
		case "adx":
			out.ADX = v
		case "efficiency":
			out.Efficiency = v
		default:
			return fmt.Errorf("thresholds: unknown key %q", key)
		}
	}
	if oldReturn != nil {
		out.ReturnEff = *oldReturn
	}
	if newReturn != nil {
		out.ReturnEff = *newReturn
	}
	if oldRange != nil {
		out.RangeEff = *oldRange
	}
	if newRange != nil {
		out.RangeEff = *newRange
	}
	*t = out
	return nil
}

func decodeCompositeThresholdValue(key string, data json.RawMessage) (float64, error) {
	var v float64
	if err := json.Unmarshal(data, &v); err != nil {
		return 0, fmt.Errorf("thresholds.%s: must be a number: %w", key, err)
	}
	return v, nil
}

func (t RegimeCompositeThresholds) withDefaults() RegimeCompositeThresholds {
	out := defaultCompositeThresholds
	if t.ReturnEff > 0 {
		out.ReturnEff = t.ReturnEff
	}
	if t.RangeEff > 0 {
		out.RangeEff = t.RangeEff
	}
	if t.ADX > 0 {
		out.ADX = t.ADX
	}
	if t.Efficiency > 0 {
		out.Efficiency = t.Efficiency
	}
	return out
}

type RegimeWindowSpec struct {
	Classifier   string                     `json:"classifier,omitempty"`
	Period       int                        `json:"period"`
	ADXThreshold float64                    `json:"adx_threshold,omitempty"`
	Thresholds   *RegimeCompositeThresholds `json:"thresholds,omitempty"`
	Span         string                     `json:"-"`
	spanMinutes  int64
}

type regimeWindowSpecWire struct {
	Classifier   string                     `json:"classifier,omitempty"`
	Period       int                        `json:"period"`
	ADXThreshold float64                    `json:"adx_threshold,omitempty"`
	Thresholds   *RegimeCompositeThresholds `json:"thresholds,omitempty"`
}

type regimeWindowSpecSpanWire struct {
	Classifier   string                     `json:"classifier,omitempty"`
	Span         string                     `json:"span"`
	ADXThreshold float64                    `json:"adx_threshold,omitempty"`
	Thresholds   *RegimeCompositeThresholds `json:"thresholds,omitempty"`
}

func (s RegimeWindowSpec) MarshalJSON() ([]byte, error) {
	if s.Span != "" {
		return json.Marshal(regimeWindowSpecSpanWire{Classifier: s.Classifier, Span: s.Span, ADXThreshold: s.ADXThreshold, Thresholds: s.Thresholds})
	}
	return json.Marshal(regimeWindowSpecWire{Classifier: s.Classifier, Period: s.Period, ADXThreshold: s.ADXThreshold, Thresholds: s.Thresholds})
}

func (s *RegimeWindowSpec) UnmarshalJSON(data []byte) error {
	spec, err := parseRegimeWindowSpecBlob(data)
	if err != nil {
		return err
	}
	*s = spec
	return nil
}

func (s RegimeWindowSpec) hasSpan() bool {
	return s.Span != ""
}

const (
	regimeSpanMinutesPerHour = 60
	regimeSpanMinutesPerDay  = 24 * 60
	regimeSpanMinutesPerWeek = 7 * 24 * 60
)

func regimeSpanUnitMinutes(unit byte) (int64, bool) {
	switch unit {
	case 'm':
		return 1, true
	case 'h':
		return regimeSpanMinutesPerHour, true
	case 'd':
		return regimeSpanMinutesPerDay, true
	case 'w':
		return regimeSpanMinutesPerWeek, true
	}
	return 0, false
}

func regimeDurationLooksCalendar(text string) bool {
	return strings.ContainsRune(text, 'M') || strings.Contains(strings.ToLower(text), "mo") || strings.HasSuffix(strings.ToLower(text), "y")
}

func parseRegimeDurationMinutes(raw string) (int64, error) {
	text := strings.TrimSpace(raw)
	if text == "" {
		return 0, fmt.Errorf("must be a positive whole number followed by m, h, d or w (for example \"7d\"), got %q", raw)
	}
	if regimeDurationLooksCalendar(text) {
		return 0, fmt.Errorf("%q is a calendar duration; months and years have no fixed length, so use m, h, d or w", raw)
	}
	unit, ok := regimeSpanUnitMinutes(text[len(text)-1])
	digits := text[:len(text)-1]
	if !ok || digits == "" {
		return 0, fmt.Errorf("must be a positive whole number followed by m, h, d or w (for example \"7d\"), got %q", raw)
	}
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return 0, fmt.Errorf("must be a positive whole number followed by m, h, d or w (for example \"7d\"), got %q", raw)
		}
	}
	n, err := strconv.ParseInt(digits, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%q is too large", raw)
	}
	if n <= 0 {
		return 0, fmt.Errorf("must be greater than zero, got %q", raw)
	}
	if n > math.MaxInt64/unit {
		return 0, fmt.Errorf("%q is too large", raw)
	}
	return n * unit, nil
}

func regimeTimeframeFixedMinutes(timeframe string) (int64, error) {
	text := strings.TrimSpace(timeframe)
	if text == "" {
		return 0, fmt.Errorf("the candle timeframe is unknown")
	}
	if regimeDurationLooksCalendar(text) {
		return 0, fmt.Errorf("candle timeframe %q is a calendar interval with no fixed length", timeframe)
	}
	minutes, err := parseRegimeDurationMinutes(text)
	if err != nil {
		return 0, fmt.Errorf("candle timeframe %q has no fixed length", timeframe)
	}
	return minutes, nil
}

func regimeSpanBars(spanMinutes, timeframeMinutes int64) int64 {
	bars := spanMinutes / timeframeMinutes
	if spanMinutes%timeframeMinutes != 0 {
		bars++
	}
	return bars
}

func (s RegimeWindowSpec) resolveSpanForTimeframe(timeframe string) (RegimeWindowSpec, error) {
	if !s.hasSpan() {
		return s, nil
	}
	tfMinutes, err := regimeTimeframeFixedMinutes(timeframe)
	if err != nil {
		return s, err
	}
	bars := regimeSpanBars(s.spanMinutes, tfMinutes)
	if bars < 2 {
		return s, fmt.Errorf("span %q is %d bar(s) on %s candles; a window needs at least 2 bars", s.Span, bars, timeframe)
	}
	if bars > int64(regimeSpanMaxBars) {
		return s, fmt.Errorf("span %q is %d bars on %s candles, above the %d-bar limit", s.Span, bars, timeframe, regimeSpanMaxBars)
	}
	out := s
	out.Span = ""
	out.spanMinutes = 0
	out.Period = int(bars)
	return out, nil
}

const regimeSpanMaxBars = 1 << 20

var regimeWindowObjectKeys = map[string]bool{
	"classifier": true, "period": true, "span": true, "adx_threshold": true, "thresholds": true,
}

func parseRegimeWindowSpecBlob(data []byte) (RegimeWindowSpec, error) {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		return RegimeWindowSpec{}, fmt.Errorf("must be a period, a span or an object, not null")
	}
	switch trimmed[0] {
	case '"':
		var text string
		if err := json.Unmarshal(data, &text); err != nil {
			return RegimeWindowSpec{}, err
		}
		minutes, err := parseRegimeDurationMinutes(text)
		if err != nil {
			return RegimeWindowSpec{}, fmt.Errorf("span: %w", err)
		}
		return RegimeWindowSpec{Classifier: regimeClassifierADX, Span: strings.TrimSpace(text), spanMinutes: minutes}, nil
	case '{':
	default:
		var asInt int
		if err := json.Unmarshal(data, &asInt); err != nil {
			return RegimeWindowSpec{}, fmt.Errorf("must be a whole-number period, a span string or an object: %w", err)
		}
		return RegimeWindowSpec{Classifier: regimeClassifierADX, Period: asInt}, nil
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return RegimeWindowSpec{}, err
	}
	keys := make([]string, 0, len(raw))
	for key := range raw {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var out RegimeWindowSpec
	for _, key := range keys {
		blob := raw[key]
		if !regimeWindowObjectKeys[key] {
			return RegimeWindowSpec{}, fmt.Errorf("unknown field %q (valid: adx_threshold, classifier, period, span, thresholds)", key)
		}
		if strings.TrimSpace(string(blob)) == "null" {
			return RegimeWindowSpec{}, fmt.Errorf("%s: must not be null", key)
		}
		var err error
		switch key {
		case "classifier":
			err = json.Unmarshal(blob, &out.Classifier)
		case "period":
			err = json.Unmarshal(blob, &out.Period)
		case "span":
			var text string
			if err = json.Unmarshal(blob, &text); err == nil {
				out.spanMinutes, err = parseRegimeDurationMinutes(text)
				out.Span = strings.TrimSpace(text)
			}
		case "adx_threshold":
			err = json.Unmarshal(blob, &out.ADXThreshold)
		case "thresholds":
			var th RegimeCompositeThresholds
			if err = json.Unmarshal(blob, &th); err == nil {
				out.Thresholds = &th
			}
		}
		if err != nil {
			return RegimeWindowSpec{}, fmt.Errorf("%s: %w", key, err)
		}
	}
	_, hasPeriod := raw["period"]
	_, hasSpan := raw["span"]
	if hasPeriod == hasSpan {
		return RegimeWindowSpec{}, fmt.Errorf("set exactly one of period or span")
	}
	return out, nil
}

func (s RegimeWindowSpec) effectiveClassifier() string {
	c := strings.TrimSpace(strings.ToLower(s.Classifier))
	if c == "" {
		return regimeClassifierADX
	}
	return c
}

func (s RegimeWindowSpec) adxThreshold(rc *RegimeConfig) float64 {
	if s.ADXThreshold > 0 {
		return s.ADXThreshold
	}
	if rc != nil && rc.ADXThreshold > 0 {
		return rc.ADXThreshold
	}
	return 20.0
}

func (s RegimeWindowSpec) compositeThresholds() RegimeCompositeThresholds {
	if s.Thresholds == nil {
		return defaultCompositeThresholds
	}
	return s.Thresholds.withDefaults()
}

func (s RegimeWindowSpec) resolvedForEmit(rc *RegimeConfig) RegimeWindowSpec {
	out := s
	out.Classifier = out.effectiveClassifier()
	if !out.hasSpan() && out.Period <= 0 && rc != nil && rc.Period > 0 {
		out.Period = rc.Period
	}
	if out.effectiveClassifier() == regimeClassifierADX {
		out.ADXThreshold = out.adxThreshold(rc)
	} else if out.effectiveClassifier() == regimeClassifierComposite {
		th := out.compositeThresholds()
		out.Thresholds = &th
	}
	return out
}

type RegimeWindowsMap map[string]RegimeWindowSpec

func (m *RegimeWindowsMap) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	out := make(RegimeWindowsMap, len(raw))
	for name, blob := range raw {
		trimmed := strings.TrimSpace(name)
		if trimmed == "" {
			return fmt.Errorf("regime.windows: window names must be non-empty")
		}
		spec, err := parseRegimeWindowSpecBlob(blob)
		if err != nil {
			return fmt.Errorf("regime.windows[%q]: %w", trimmed, err)
		}
		out[trimmed] = spec
	}
	*m = out
	return nil
}

func regimeLabelsForClassifier(classifier string) []string {
	switch strings.TrimSpace(strings.ToLower(classifier)) {
	case regimeClassifierComposite:
		return []string{
			"trending_up_clean",
			"trending_up_choppy",
			"trending_down_clean",
			"trending_down_choppy",
			"ranging_quiet",
			"ranging_volatile",
			"ranging_directional",
			"ranging_directional_up",
			"ranging_directional_down",
		}
	default:
		return append([]string(nil), canonicalTrendRegimeLabels...)
	}
}

func regimeClassifierForWindow(rc *RegimeConfig, windowKey string) string {
	if rc == nil || len(rc.Windows) == 0 {
		return regimeClassifierADX
	}
	key := normalizeRegimeWindowKey(windowKey)
	if key == "" || key == regimeWindowDefaultKey {
		key = primaryRegimeWindowKey(rc)
	}
	for name, spec := range rc.Windows {
		if normalizeRegimeWindowKey(name) == key {
			return spec.effectiveClassifier()
		}
	}
	return regimeClassifierADX
}

func regimeLabelsForStrategyWindow(sc StrategyConfig, rc *RegimeConfig, field string) []string {
	key := resolveStrategyRegimeWindow(sc, field, rc)
	return regimeLabelsForClassifier(regimeClassifierForWindow(rc, key))
}

func validateRegimeWindowSpec(name string, spec RegimeWindowSpec, rc *RegimeConfig) []string {
	var errs []string
	prefix := fmt.Sprintf("regime.windows[%q]", name)
	if !spec.hasSpan() && spec.Period < 2 {
		errs = append(errs, fmt.Sprintf("%s: period must be >= 2, got %d", prefix, spec.Period))
	}
	switch spec.effectiveClassifier() {
	case regimeClassifierADX:
		th := spec.adxThreshold(rc)
		if th <= 0 || th > 100 {
			errs = append(errs, fmt.Sprintf("%s: adx_threshold must be in (0, 100], got %g", prefix, th))
		}
	case regimeClassifierComposite:
		th := spec.compositeThresholds()
		if th.ReturnEff <= 0 {
			errs = append(errs, fmt.Sprintf("%s: thresholds.return_eff must be > 0", prefix))
		}
		if th.RangeEff <= 0 {
			errs = append(errs, fmt.Sprintf("%s: thresholds.range_eff must be > 0", prefix))
		}
		if th.ADX <= 0 || th.ADX > 100 {
			errs = append(errs, fmt.Sprintf("%s: thresholds.adx must be in (0, 100], got %g", prefix, th.ADX))
		}
		if th.Efficiency <= 0 || th.Efficiency > 1 {
			errs = append(errs, fmt.Sprintf("%s: thresholds.efficiency must be in (0, 1], got %g", prefix, th.Efficiency))
		}
	default:
		errs = append(errs, fmt.Sprintf("%s: classifier must be %q or %q, got %q", prefix, regimeClassifierADX, regimeClassifierComposite, spec.Classifier))
	}
	return errs
}

func regimeWindowsSpecJSON(rc *RegimeConfig) string {
	if rc == nil || !rc.Enabled {
		return ""
	}
	ordered := make(map[string]RegimeWindowSpec)
	if len(rc.Windows) > 0 {
		for name, spec := range rc.Windows {
			if spec.hasSpan() {
				return ""
			}
			ordered[name] = spec.resolvedForEmit(rc)
		}
	} else {
		period := rc.Period
		if period <= 0 {
			period = 14
		}
		ordered[regimeWindowDefaultKey] = RegimeWindowSpec{
			Classifier:   regimeClassifierADX,
			Period:       period,
			ADXThreshold: rc.ADXThreshold,
		}.resolvedForEmit(rc)
	}
	blob, err := json.Marshal(ordered)
	if err != nil {
		return ""
	}
	return string(blob)
}

func openPositionsReferenceRegimeWindow(state *AppState, windowKey string) bool {
	if state == nil || windowKey == "" {
		return false
	}
	key := normalizeRegimeWindowKey(windowKey)
	for _, strat := range state.Strategies {
		for _, pos := range strat.Positions {
			if pos == nil {
				continue
			}
			if len(pos.RegimeWindows) > 0 {
				if _, ok := pos.RegimeWindows[key]; ok {
					return true
				}
				for wname := range pos.RegimeWindows {
					if normalizeRegimeWindowKey(wname) == key {
						return true
					}
				}
			}
			if key == regimeWindowDefaultKey && pos.Regime != "" {
				return true
			}
		}
	}
	return false
}

func validateStrategyRegimeVocabulary(cfg *Config) []string {
	if cfg == nil {
		return nil
	}
	rc := cfg.Regime
	var errs []string
	for _, sc := range cfg.Strategies {
		prefix := fmt.Sprintf("strategy[%s]", sc.ID)
		gateLabels := canonicalTrendRegimeLabels
		if rc != nil && rc.Enabled {
			gateLabels = regimeLabelsForStrategyWindow(sc, rc, "gate")
		}
		gateSet := make(map[string]bool, len(gateLabels))
		for _, l := range gateLabels {
			gateSet[l] = true
		}
		for j, label := range sc.AllowedRegimes {
			if !gateSet[label] {
				win := resolveStrategyRegimeWindow(sc, "gate", rc)
				cls := regimeClassifierForWindow(rc, win)
				errs = append(errs, fmt.Sprintf("%s: allowed_regimes[%d] label %q invalid for regime_gate_window %q (classifier %q; valid: %s)",
					prefix, j, label, win, cls, strings.Join(gateLabels, ", ")))
			}
		}
		if sc.RegimeDirectionalPolicy.IsConfigured() {
			dirLabels := canonicalTrendRegimeLabels
			if rc != nil && rc.Enabled {
				dirLabels = regimeLabelsForStrategyWindow(sc, rc, "directional")
			}
			polErrs := sc.RegimeDirectionalPolicy.ResolveRawWithLabels(prefix+".regime_directional_policy", dirLabels)
			errs = append(errs, polErrs...)
		}
		if sc.RegimeWindowDivergence.IsConfigured() {
			divErrs := sc.RegimeWindowDivergence.ResolveRaw(prefix + ".regime_window_divergence")
			errs = append(errs, divErrs...)
			if len(divErrs) == 0 && rc != nil && rc.Enabled {
				for _, pair := range []struct {
					field string
					value string
				}{
					{"short_window", sc.RegimeWindowDivergence.ShortWindow},
					{"medium_window", sc.RegimeWindowDivergence.MediumWindow},
				} {
					key := normalizeRegimeWindowKey(pair.value)
					if key == "" || key == regimeWindowDefaultKey {
						continue
					}
					if !regimeMultiWindowEnabled(rc) {
						errs = append(errs, fmt.Sprintf("%s: regime_window_divergence.%s=%q requires regime.windows to be configured", prefix, pair.field, pair.value))
						continue
					}
					if !regimeWindowExists(rc, key) {
						errs = append(errs, fmt.Sprintf("%s: regime_window_divergence.%s=%q not found in regime.windows (valid: %s)", prefix, pair.field, pair.value, strings.Join(sortedRegimeWindowNamesFromConfig(rc.Windows), ", ")))
					}
				}
				mode := sc.RegimeWindowDivergence.OnDivergence
				if (mode == onDivergenceTrustShort || mode == onDivergenceTrustMedium) &&
					EffectiveDirection(sc) != DirectionBoth &&
					!sc.RegimeDirectionalPolicy.IsConfigured() {
					fmt.Printf("[WARN] %s: regime_window_divergence on_divergence=%q with direction=%q acts as a stand-aside gate, not a flip — it can block %s entries but cannot open the opposite side. Use direction=\"both\" for full divergence-driven flipping.\n",
						prefix, mode, EffectiveDirection(sc), EffectiveDirection(sc))
				}
			}
		}
		if sc.RegimeProfileAllocation.IsConfigured() {
			windowRaw := regimeProfileAllocationWindow(sc)
			windowKey := normalizeRegimeWindowKey(windowRaw)
			windowOK := true
			if rc != nil && rc.Enabled && windowKey != "" && windowKey != regimeWindowDefaultKey {
				if !regimeMultiWindowEnabled(rc) {
					errs = append(errs, fmt.Sprintf("%s: regime_profile_allocation.window=%q requires regime.windows to be configured", prefix, windowRaw))
					windowOK = false
				} else if !regimeWindowExists(rc, windowKey) {
					errs = append(errs, fmt.Sprintf("%s: regime_profile_allocation.window=%q not found in regime.windows (valid: %s)", prefix, windowRaw, strings.Join(sortedRegimeWindowNamesFromConfig(rc.Windows), ", ")))
					windowOK = false
				}
			}
			var labels []string
			if windowOK && rc != nil && rc.Enabled {
				labels = regimeLabelsForClassifier(regimeClassifierForWindow(rc, windowKey))
			}
			errs = append(errs, sc.RegimeProfileAllocation.ResolveRaw(prefix+".regime_profile_allocation", labels)...)
		}
	}
	return errs
}

func formatRegimeWindowSpecInspect(name string, spec RegimeWindowSpec, rc *RegimeConfig) string {
	return formatRegimeWindowSpecInspectAt(name, spec, rc, "")
}

func formatRegimeWindowSpecInspectAt(name string, spec RegimeWindowSpec, rc *RegimeConfig, timeframe string) string {
	resolved := spec.resolvedForEmit(rc)
	cls := resolved.effectiveClassifier()
	length := fmt.Sprintf("period=%d", resolved.Period)
	if spec.hasSpan() {
		length = fmt.Sprintf("span=%s period=unresolved", spec.Span)
		if timeframe != "" {
			if bars, err := spec.resolveSpanForTimeframe(timeframe); err == nil {
				length = fmt.Sprintf("span=%s period=%d (%s bars)", spec.Span, bars.Period, timeframe)
			} else {
				length = fmt.Sprintf("span=%s period=refused on %s (%v)", spec.Span, timeframe, err)
			}
		}
	}
	if cls == regimeClassifierComposite && resolved.Thresholds != nil {
		th := resolved.Thresholds
		return fmt.Sprintf("%s: classifier=%s %s thresholds(return_eff=%g range_eff=%g adx=%g efficiency=%g)",
			name, cls, length, th.ReturnEff, th.RangeEff, th.ADX, th.Efficiency)
	}
	return fmt.Sprintf("%s: classifier=%s %s adx_threshold=%g", name, cls, length, resolved.ADXThreshold)
}

func regimeDisplayWindowAllowSet(rc *RegimeConfig) map[string]bool {
	if rc == nil || len(rc.DisplayWindows) == 0 {
		return nil
	}
	allow := make(map[string]bool, len(rc.DisplayWindows))
	for _, name := range rc.DisplayWindows {
		key := normalizeRegimeWindowKey(name)
		if key == "" {
			continue
		}
		allow[key] = true
	}
	if len(allow) == 0 {
		return nil
	}
	return allow
}

func formatStrategyRegimeDisplay(ss *StrategyState, rc *RegimeConfig) string {
	if ss == nil {
		return ""
	}
	if regimeMultiWindowEnabled(rc) && len(ss.RegimeWindows) > 0 {
		allow := regimeDisplayWindowAllowSet(rc)
		names := make([]string, 0, len(ss.RegimeWindows))
		for name := range ss.RegimeWindows {
			names = append(names, name)
		}
		sort.Strings(names)
		parts := make([]string, 0, len(names))
		for _, name := range names {
			if allow != nil && !allow[normalizeRegimeWindowKey(name)] {
				continue
			}
			label := strings.TrimSpace(ss.RegimeWindows[name])
			if snap, ok := ss.RegimeSnapshots[name]; ok {
				label = snap.Display()
			}
			if label == "" {
				label = "unavailable"
			}
			parts = append(parts, fmt.Sprintf("%s=%s", name, label))
		}
		if len(parts) > 0 {
			return strings.Join(parts, "; ")
		}
	}
	if snap, ok := ss.RegimeSnapshots[regimeWindowDefaultKey]; ok {
		return snap.Display()
	}
	return strings.TrimSpace(ss.Regime)
}

func formatRegimeWindowsInspectMap(windows RegimeWindowsMap, rc *RegimeConfig) string {
	return formatRegimeWindowsInspectMapAt(windows, rc, "")
}

func formatRegimeWindowsInspectMapAt(windows RegimeWindowsMap, rc *RegimeConfig, timeframe string) string {
	if len(windows) == 0 {
		return "(none)"
	}
	names := make([]string, 0, len(windows))
	for name := range windows {
		names = append(names, name)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, name := range names {
		parts = append(parts, formatRegimeWindowSpecInspectAt(name, windows[name], rc, timeframe))
	}
	return strings.Join(parts, "; ")
}
