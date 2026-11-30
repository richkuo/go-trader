package main

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

func regimeConfigHasSpans(rc *RegimeConfig) bool {
	if rc == nil {
		return false
	}
	for _, spec := range rc.Windows {
		if spec.hasSpan() {
			return true
		}
	}
	return false
}

func regimeConfigForTimeframe(rc *RegimeConfig, timeframe string) (*RegimeConfig, error) {
	if !regimeConfigHasSpans(rc) {
		return rc, nil
	}
	resolved := make(RegimeWindowsMap, len(rc.Windows))
	var errs []string
	for _, name := range sortedRegimeWindowNamesFromConfig(rc.Windows) {
		spec, err := rc.Windows[name].resolveSpanForTimeframe(timeframe)
		if err != nil {
			errs = append(errs, fmt.Sprintf("regime.windows[%q]: %v", name, err))
			continue
		}
		resolved[name] = spec
	}
	if len(errs) > 0 {
		return rc, fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	out := *rc
	out.Windows = resolved
	return &out, nil
}

func regimeSpanStrategy(sc StrategyConfig) StrategyConfig {
	if sc.Type == "manual" {
		return manualRegimeStrategy(sc)
	}
	return sc
}

func regimeEffectiveTimeframe(sc StrategyConfig, rc *RegimeConfig) string {
	_, timeframe := strategyRegimeSymbolTimeframe(regimeSpanStrategy(sc).Args, rc)
	return timeframe
}

var regimeSpanUnresolvedWarned sync.Map

func regimeConfigForStrategy(sc StrategyConfig, rc *RegimeConfig) *RegimeConfig {
	if sc.Type == "options" || !regimeConfigHasSpans(rc) {
		return rc
	}
	timeframe := regimeEffectiveTimeframe(sc, rc)
	resolved, err := regimeConfigForTimeframe(rc, timeframe)
	if err != nil {
		key := sc.ID + "\x00" + timeframe
		if _, seen := regimeSpanUnresolvedWarned.LoadOrStore(key, true); !seen {
			fmt.Printf("[WARN] strategy[%s]: regime span windows cannot resolve on timeframe %q (%v); regime evidence stays unavailable\n", sc.ID, timeframe, err)
		}
		return rc
	}
	return resolved
}

func regimeSpanDataSourceVerified(platform string) bool {
	return platform == "hyperliquid"
}

func regimeSpanFramePad(sc StrategyConfig) int {
	if sc.ClosedBarDecisions || needsTimedSignalFrame(sc) {
		return 1
	}
	return 0
}

func regimeSpanSourcePath(cfg *Config) string {
	switch cfg.marketFeedMode() {
	case marketFeedWebsocket:
		return "embedded market feed history request"
	case marketFeedShared:
		return "shared market feed history request"
	default:
		return "check script candle request"
	}
}

func regimeSpanFrameCapacityError(frame, timeframe string, demand int) error {
	maxSpan, err := hlCandleMaxSpanBars(timeframe)
	if err != nil {
		return fmt.Errorf("%s frame %q is not a Hyperliquid candle interval", frame, timeframe)
	}
	if int64(demand)+hlCandleGapMargin > maxSpan {
		return fmt.Errorf("%s frame %s needs %d bars plus a %d-bar fetch margin, above the %d bars one Hyperliquid candle response holds",
			frame, timeframe, demand, hlCandleGapMargin, maxSpan)
	}
	return nil
}

func validateRegimeWindowSpans(cfg *Config) []string {
	if cfg == nil || cfg.Regime == nil || !cfg.Regime.Enabled || !regimeConfigHasSpans(cfg.Regime) {
		return nil
	}
	rc := cfg.Regime
	var errs []string
	if tf := normalizeRegimeTimeframe(rc.Timeframe); tf != "" {
		if _, err := regimeConfigForTimeframe(rc, tf); err != nil {
			errs = append(errs, fmt.Sprintf("regime.timeframe %q: %v", tf, err))
		}
	}
	spanNames := make([]string, 0, len(rc.Windows))
	for _, name := range sortedRegimeWindowNamesFromConfig(rc.Windows) {
		if rc.Windows[name].hasSpan() {
			spanNames = append(spanNames, fmt.Sprintf("%s=%q", name, rc.Windows[name].Span))
		}
	}
	spanList := strings.Join(spanNames, ", ")
	path := regimeSpanSourcePath(cfg)
	for _, raw := range cfg.Strategies {
		if raw.Type == "options" {
			continue
		}
		sc := regimeSpanStrategy(raw)
		prefix := fmt.Sprintf("strategy[%s]", sc.ID)
		platform := strategyRegimeDataPlatform(sc)
		symbol, timeframe := strategyRegimeSymbolTimeframe(sc.Args, rc)
		_, signalTimeframe := strategyArgSymbolTimeframe(sc.Args)
		if platform == "" || symbol == "" || timeframe == "" {
			errs = append(errs, fmt.Sprintf("%s: regime span windows (%s) need a regime candle route with a known timeframe, but this strategy's check has none; use period windows or set the strategy args", prefix, spanList))
			continue
		}
		where := fmt.Sprintf("%s (source %s, regime timeframe %s)", prefix, platform, timeframe)
		if !regimeSpanDataSourceVerified(platform) {
			errs = append(errs, fmt.Sprintf("%s: regime span windows (%s) are not supported on this source because its candle interval and row capacity are not verified; use period windows", where, spanList))
			continue
		}
		resolved, err := regimeConfigForTimeframe(rc, timeframe)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", where, err))
			continue
		}
		demand := regimeRequiredOhlcvLimit(resolved) + regimeSpanFramePad(raw)
		frames := []struct{ name, tf string }{{"regime", timeframe}}
		if signalTimeframe != "" && signalTimeframe != timeframe {
			frames = append(frames, struct{ name, tf string }{"signal", signalTimeframe})
		}
		for _, frame := range frames {
			if ferr := regimeSpanFrameCapacityError(frame.name, frame.tf, demand); ferr != nil {
				errs = append(errs, fmt.Sprintf("%s: regime span windows (%s): %s: %v", where, spanList, path, ferr))
			}
		}
	}
	return errs
}

type regimeSpanConsumer struct {
	ID        string
	Timeframe string
	SpecJSON  string
	Lookback  int
}

func regimeSpanConsumers(cfg *Config) ([]regimeSpanConsumer, []string) {
	if cfg == nil || cfg.Regime == nil || !cfg.Regime.Enabled {
		return nil, nil
	}
	var out []regimeSpanConsumer
	var errs []string
	for _, raw := range cfg.Strategies {
		if raw.Type == "options" {
			continue
		}
		timeframe := regimeEffectiveTimeframe(raw, cfg.Regime)
		resolved, err := regimeConfigForTimeframe(cfg.Regime, timeframe)
		if err != nil {
			errs = append(errs, fmt.Sprintf("strategy[%s]: %v", raw.ID, err))
			continue
		}
		out = append(out, regimeSpanConsumer{
			ID:        raw.ID,
			Timeframe: timeframe,
			SpecJSON:  regimeWindowsSpecJSON(resolved),
			Lookback:  regimeRequiredOhlcvLimit(resolved),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, errs
}

func regimeWindowsWithoutWindows(rc *RegimeConfig) *RegimeConfig {
	if rc == nil {
		return nil
	}
	out := *rc
	out.Windows = nil
	return &out
}

func regimeWindowsRepresentationChange(cfg, next *Config) (bool, string) {
	if cfg == nil || next == nil || cfg.Regime == nil || next.Regime == nil {
		return false, ""
	}
	a, b := cfg.Regime, next.Regime
	if !regimeConfigEqualIgnoringReloadableFields(regimeWindowsWithoutWindows(a), regimeWindowsWithoutWindows(b)) {
		return false, ""
	}
	if normalizeRegimeTimeframe(a.Timeframe) != normalizeRegimeTimeframe(b.Timeframe) {
		return false, "regime.timeframe and a window definition changed together"
	}
	if len(a.Windows) != len(b.Windows) {
		return false, ""
	}
	changed := false
	for name, oldSpec := range a.Windows {
		newSpec, ok := b.Windows[name]
		if !ok {
			return false, ""
		}
		if regimeWindowSpecsIdentical(oldSpec, newSpec) {
			continue
		}
		if !oldSpec.hasSpan() && !newSpec.hasSpan() {
			return false, ""
		}
		changed = true
	}
	if !changed {
		return false, ""
	}
	oldConsumers, oldErrs := regimeSpanConsumers(cfg)
	newConsumers, newErrs := regimeSpanConsumers(next)
	if len(oldErrs) > 0 || len(newErrs) > 0 {
		return false, "a consuming strategy cannot resolve the windows"
	}
	if len(oldConsumers) == 0 || len(oldConsumers) != len(newConsumers) {
		return false, "no consuming strategy proves the new windows resolve to the same periods"
	}
	for i := range oldConsumers {
		o, n := oldConsumers[i], newConsumers[i]
		if o.ID != n.ID || o.Timeframe != n.Timeframe || o.SpecJSON == "" || o.SpecJSON != n.SpecJSON || o.Lookback != n.Lookback {
			return false, fmt.Sprintf("strategy[%s] resolves the windows to different periods or candle demand", o.ID)
		}
	}
	nextByID := strategyConfigByID(next.Strategies)
	now := time.Now().UTC()
	for _, sc := range cfg.Strategies {
		ns, ok := nextByID[sc.ID]
		if !ok || sc.Type == "options" {
			continue
		}
		if !sc.RegimeDirectionalPolicy.IsConfigured() && !sc.RegimeSide && !ns.RegimeDirectionalPolicy.IsConfigured() && !ns.RegimeSide {
			continue
		}
		oldStates, oldOK := strategyDirectionalCertified(sc, a, now)
		newStates, newOK := strategyDirectionalCertified(ns, b, now)
		if oldOK != newOK || !stringMapsEqual(oldStates, newStates) ||
			strategyDirectionalCertStatus(sc, a, now) != strategyDirectionalCertStatus(ns, b, now) {
			return false, fmt.Sprintf("strategy[%s] directional certification would change (%s -> %s)",
				sc.ID, strategyDirectionalCertStatus(sc, a, now), strategyDirectionalCertStatus(ns, b, now))
		}
	}
	return true, ""
}

func regimeWindowSpecsIdentical(a, b RegimeWindowSpec) bool {
	ab, aerr := a.MarshalJSON()
	bb, berr := b.MarshalJSON()
	return aerr == nil && berr == nil && string(ab) == string(bb)
}

func stringMapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if bv, ok := b[k]; !ok || bv != v {
			return false
		}
	}
	return true
}
