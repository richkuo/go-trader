package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"
)

func runInspect(args []string) int {
	fs := flag.NewFlagSet("inspect", flag.ContinueOnError)
	configPath := fs.String("config", "scheduler/config.json", "Path to config file")
	jsonOut := fs.Bool("json", false, "Emit the effective view as JSON (machine-readable)")
	all := fs.Bool("all", false, "Inspect every configured strategy")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	rest := fs.Args()
	target := "--all"
	if !*all {
		if len(rest) == 0 {
			fmt.Fprintln(os.Stderr, "inspect: missing <strategy-id>")
			fmt.Fprintln(os.Stderr, "usage: go-trader inspect [--config <path>] [--json] <strategy-id>|--all")
			return 2
		}
		target = rest[0]
	}

	cfg, err := loadConfigQuietForJSON(*configPath, *jsonOut)
	if err != nil {
		fmt.Fprintf(os.Stderr, "inspect: failed to load config %s: %v\n", *configPath, err)
		return 1
	}
	setDirectionalCertStore(LoadDirectionalCertSetFailClosed(directionalCertPath(), func(f string, a ...interface{}) {
		fmt.Fprintf(os.Stderr, f+"\n", a...)
	}))
	explicit, err := loadStrategyExplicitKeys(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "inspect: failed to read raw config for explicit-key detection: %v\n", err)
		return 1
	}

	var targets []StrategyConfig
	if target == "--all" {
		targets = append(targets, cfg.Strategies...)
		sort.Slice(targets, func(i, j int) bool { return targets[i].ID < targets[j].ID })
	} else {
		for _, sc := range cfg.Strategies {
			if sc.ID == target {
				targets = append(targets, sc)
				break
			}
		}
		if len(targets) == 0 {
			fmt.Fprintf(os.Stderr, "inspect: strategy %q not found in %s\n", target, *configPath)
			return 1
		}
	}

	var inspectState *AppState
	var python pythonContractSet
	if *jsonOut {
		saved := os.Stdout
		os.Stdout = os.Stderr
		inspectState = loadInspectState(cfg)
		python = inspectPythonContracts(cfg)
		os.Stdout = saved
	} else {
		inspectState = loadInspectState(cfg)
		python = inspectPythonContracts(cfg)
	}

	if *jsonOut {
		out := make([]map[string]interface{}, 0, len(targets))
		for _, sc := range targets {
			view := buildStrategyInspectionJSON(sc, explicit[sc.ID], cfg, inspectState)
			view["python"] = inspectPython(python, sc.ID)
			out = append(out, view)
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(out); err != nil {
			fmt.Fprintf(os.Stderr, "inspect: encode JSON: %v\n", err)
			return 1
		}
		return 0
	}

	for i, sc := range targets {
		if i > 0 {
			fmt.Println()
		}
		fmt.Print(formatStrategyInspection(sc, explicit[sc.ID], cfg, inspectState))
	}
	ids := make([]string, len(targets))
	for i, sc := range targets {
		ids[i] = sc.ID
	}
	fmt.Print("\n" + inspectPython(python, ids...).text())
	return 0
}

// loadInspectState reads every configured state file read-only: inspect never
// migrates and never writes.
func loadInspectState(cfg *Config) *AppState {
	if cfg == nil || cfg.DBFile == "" {
		return nil
	}
	store, err := openToolStateStoreReadOnly(cfg)
	if err != nil {
		return nil
	}
	defer store.Close()
	state, _, err := LoadStateWithStore(cfg, store)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[inspect] state DB unavailable: %v\n", err)
		return nil
	}
	if state == nil {
		return NewAppState()
	}
	if _, err := store.LoadLiveATRStops(state, cfg); err != nil {
		fmt.Fprintf(os.Stderr, "[inspect] %s state unavailable: %v\n", liveATRStopKey, err)
	}
	return state
}

func loadStrategyExplicitKeys(path string) (map[string]map[string]bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var envelope struct {
		Strategies []map[string]json.RawMessage `json:"strategies"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		return nil, err
	}
	out := make(map[string]map[string]bool, len(envelope.Strategies))
	for i, s := range envelope.Strategies {
		id := fmt.Sprintf("strategy[%d]", i)
		if raw, ok := s["id"]; ok {
			var v string
			if json.Unmarshal(raw, &v) == nil && v != "" {
				id = v
			}
		}
		keys := make(map[string]bool, len(s))
		for k := range s {
			keys[k] = true
		}
		if keys["close_strategies"] {
			keys["close_strategy"] = true
		}
		out[id] = keys
	}
	return out, nil
}

type stopLossResolution struct {
	Source   string
	Value    string
	Explicit bool
	PriceTag float64
	Detail   []string
}

func resolveStopLoss(sc StrategyConfig, explicit map[string]bool) stopLossResolution {
	if sc.Platform != "hyperliquid" || (sc.Type != "perps" && sc.Type != "manual") {
		return stopLossResolution{Source: "n/a", Value: "—"}
	}
	if sc.TrailingStopATRMult != nil && *sc.TrailingStopATRMult > 0 {
		return stopLossResolution{
			Source:   "trailing_stop_atr_mult",
			Value:    fmt.Sprintf("%g× ATR (trailing, deferred until EntryATR stamped)", *sc.TrailingStopATRMult),
			Explicit: explicit["trailing_stop_atr_mult"],
		}
	}
	if sc.StopLossATRMult != nil && *sc.StopLossATRMult > 0 {
		return stopLossResolution{
			Source:   "stop_loss_atr_mult",
			Value:    fmt.Sprintf("%g× ATR (fixed, deferred until EntryATR stamped)", *sc.StopLossATRMult),
			Explicit: explicit["stop_loss_atr_mult"],
		}
	}
	if sc.StopLossATRMultRegime != nil && !sc.StopLossATRMultRegime.IsZero() {
		return stopLossResolution{
			Source:   "stop_loss_atr_mult_regime",
			Value:    fmt.Sprintf("regime-aware fixed ATR (deferred until EntryATR + %s stamped)", regimeClassifierKey),
			Explicit: explicit["stop_loss_atr_mult_regime"],
			Detail:   formatRegimeATRInspectDetail("stop_loss_atr_mult_regime", *sc.StopLossATRMultRegime, explicit["stop_loss_atr_mult_regime"]),
		}
	}
	if sc.TrailingStopATRMultRegime != nil && !sc.TrailingStopATRMultRegime.IsZero() {
		return stopLossResolution{
			Source:   "trailing_stop_atr_mult_regime",
			Value:    fmt.Sprintf("regime-aware trailing ATR (deferred until EntryATR + %s stamped)", regimeClassifierKey),
			Explicit: explicit["trailing_stop_atr_mult_regime"],
			Detail:   formatRegimeATRInspectDetail("trailing_stop_atr_mult_regime", *sc.TrailingStopATRMultRegime, explicit["trailing_stop_atr_mult_regime"]),
		}
	}
	if sc.TrailingStopPct != nil {
		if *sc.TrailingStopPct > 0 {
			return stopLossResolution{
				Source:   "trailing_stop_pct",
				Value:    fmt.Sprintf("%g%% trailing", *sc.TrailingStopPct),
				Explicit: explicit["trailing_stop_pct"],
				PriceTag: *sc.TrailingStopPct,
			}
		}
		return stopLossResolution{Source: "trailing_stop_pct", Value: "disabled (explicit 0)", Explicit: true}
	}
	if sc.StopLossPct != nil {
		if *sc.StopLossPct > 0 {
			return stopLossResolution{
				Source:   "stop_loss_pct",
				Value:    fmt.Sprintf("%g%% from entry", *sc.StopLossPct),
				Explicit: explicit["stop_loss_pct"],
				PriceTag: *sc.StopLossPct,
			}
		}
		return stopLossResolution{Source: "stop_loss_pct", Value: "disabled (explicit 0)", Explicit: true}
	}
	if sc.StopLossMarginPct != nil {
		if *sc.StopLossMarginPct > 0 && sc.Leverage > 0 {
			derived := *sc.StopLossMarginPct / sc.Leverage
			return stopLossResolution{
				Source:   "stop_loss_margin_pct",
				Value:    fmt.Sprintf("%g%% margin → %.3g%% from entry (÷ leverage %g)", *sc.StopLossMarginPct, derived, sc.Leverage),
				Explicit: explicit["stop_loss_margin_pct"],
				PriceTag: derived,
			}
		}
		return stopLossResolution{Source: "stop_loss_margin_pct", Value: "disabled (explicit 0 or zero leverage)", Explicit: true}
	}
	if sc.MaxDrawdownPct > 0 {
		v := sc.MaxDrawdownPct
		if v > MaxAutoStopLossPct {
			v = MaxAutoStopLossPct
		}
		return stopLossResolution{
			Source:   "max_drawdown_pct (fallback)",
			Value:    fmt.Sprintf("%g%% from entry (capped at %g%%)", v, MaxAutoStopLossPct),
			Explicit: false,
			PriceTag: v,
		}
	}
	return stopLossResolution{Source: "none", Value: "no exchange-side stop"}
}

type tpResolution struct {
	OK          bool
	CloseIndex  int
	CloseName   string
	RegimeTP    bool
	Tiers       []hlProtectionTier
	TiersFrom   string
	DetailLines []string
	TierCount   int
}

func resolveTP(sc StrategyConfig, explicit map[string]bool) tpResolution {
	res := tpResolution{}
	for i, ref := range sc.closeRefs() {
		n := strings.ToLower(strings.TrimSpace(ref.Name))
		if !isTieredTPATRCloseName(n) {
			continue
		}
		res.OK = true
		res.CloseIndex = i
		res.CloseName = ref.Name
		_, hasTiers := closeTierListParam(ref.Params)
		useDefaults := false
		if ud, ok := ref.Params["use_defaults"].(bool); ok && ud {
			useDefaults = true
		}
		switch n {
		case "tiered_tp_atr_regime", "tiered_tp_atr_live_regime":
			res.RegimeTP = true
			res.DetailLines = formatInspectRegimeTPDetailLines(ref.Name, ref, hasTiers, useDefaults, explicit["close_strategy"])
			if tiers := strategyTPTiersForRegime(sc, canonicalTrendRegimeLabels[0]); len(tiers) > 0 {
				res.Tiers = tiers
			}
			res.TierCount = inferRegimeTPTierCount(ref, hasTiers, useDefaults)
			switch {
			case hasTiers:
				res.TiersFrom = "explicit tier list on close ref"
			case useDefaults:
				res.TiersFrom = "fleet baseline (use_defaults)"
			default:
				res.TiersFrom = "incomplete (needs tiers or use_defaults:true)"
			}
		default:
			res.Tiers = strategyTPTiers(sc)
			res.TierCount = len(res.Tiers)
			if hasTiers {
				res.TiersFrom = "explicit on close ref"
			} else {
				res.TiersFrom = "default (canonical [1.5×@40%, 3×@80%, 5×@100%])"
			}
		}
		if sc.closeProfile != nil {
			if src, ok := sc.closeProfile.Fields[closeProfileFieldTPTiers]; ok && src.Source == closeProfileSourceProfile {
				res.TiersFrom = fmt.Sprintf("user_defaults.close_profiles %q", src.Profile)
			}
		}
		return res
	}
	return res
}

func inferRegimeTPTierCount(ref StrategyRef, hasTiers, useDefaults bool) int {
	if hasTiers {
		if raw, ok := closeTierListParam(ref.Params); ok {
			if items, ok := raw.([]interface{}); ok {
				return len(items)
			}
		}
	}
	if useDefaults {
		return len(InspectRegimeTPFleetDefaultBlocks())
	}
	return 0
}

func formatRegimeATRInspectDetail(field string, block RegimeATRBlock, operatorExplicit bool) []string {
	tag := explicitTag(operatorExplicit)
	if block.UseDefaults {
		return []string{fmt.Sprintf(
			"%s: %s (from use_defaults baseline, classifier=%s)%s",
			field, summarizeRegimeATRBlockATRs(block.TrendRegime), regimeClassifierKey, tag,
		)}
	}
	labels := sortedTrendRegimeLabels(block.TrendRegime)
	out := make([]string, 0, len(labels))
	for _, label := range labels {
		e := block.TrendRegime[label]
		out = append(out, fmt.Sprintf(
			"%s: %g×ATR (from %s.%s.%s.atr)%s",
			field, e.ATR, field, regimeClassifierKey, label, tag,
		))
	}
	return out
}

func summarizeRegimeATRBlockATRs(m map[string]RegimeATREntry) string {
	labels := sortedTrendRegimeLabels(m)
	parts := make([]string, 0, len(labels))
	for _, label := range labels {
		parts = append(parts, fmt.Sprintf("%s=%g×", label, m[label].ATR))
	}
	return strings.Join(parts, ", ")
}

func sortedTrendRegimeLabels(m map[string]RegimeATREntry) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func formatInspectRegimeTPDetailLines(closeName string, ref StrategyRef, hasTiers, useDefaults, closeExplicit bool) []string {
	tag := explicitTag(closeExplicit)
	if !hasTiers {
		if !useDefaults {
			return []string{fmt.Sprintf(
				"%s: incomplete regime TP config (needs tiers or use_defaults:true)%s",
				closeName, tag,
			)}
		}
		blocks := InspectRegimeTPFleetDefaultBlocks()
		specs := make([]regimeTierSpec, len(blocks))
		for i, b := range blocks {
			specs[i] = regimeTierSpec{Block: b}
		}
		return summarizeInspectRegimeTPSpecs(closeName, specs, tag)
	}
	tiersRaw, _ := closeTierListParam(ref.Params)
	specs, errs := parseRegimeTPTiers(tiersRaw, closeName+".params", regimeLabelsFromTierRaw(tiersRaw))
	if len(errs) > 0 || len(specs) == 0 {
		return []string{fmt.Sprintf("%s: regime tiers: parse error — fix config (%v)", closeName, errs)}
	}
	return summarizeInspectRegimeTPSpecs(closeName, specs, tag)
}

func summarizeInspectRegimeTPSpecs(closeName string, specs []regimeTierSpec, closeExplicitTag string) []string {
	out := make([]string, 0, len(specs))
	for idx, spec := range specs {
		prov := inspectRegimeTPTierProvenance(spec.Block, closeExplicitTag)
		out = append(out, fmt.Sprintf("%s tier[%d]: %s%s", closeName, idx, summarizeRegimeTierSpecInspect(spec), prov))
	}
	return out
}

func summarizeRegimeTierSpecInspect(spec regimeTierSpec) string {
	labels := sortedTrendRegimeLabels(spec.Block.TrendRegime)
	parts := make([]string, 0, len(labels))
	for _, label := range labels {
		e, ok := spec.Block.TrendRegime[label]
		if !ok {
			continue
		}
		frac := 0.0
		switch {
		case spec.HasTierCloseFraction:
			frac = spec.TierCloseFraction
		case e.HasCloseFrac:
			frac = e.CloseFraction
		}
		if frac <= 0 {
			continue
		}
		parts = append(parts, fmt.Sprintf("%s=%g×@%g%%", label, e.ATR, frac*100))
	}
	return strings.Join(parts, ", ")
}

func inspectRegimeTPTierProvenance(block RegimeATRBlock, closeExplicitTag string) string {
	if block.UseDefaults {
		return fmt.Sprintf(" (from use_defaults baseline, classifier=%s)%s", regimeClassifierKey, closeExplicitTag)
	}
	return fmt.Sprintf(" (explicit %s per label)%s", regimeClassifierKey, closeExplicitTag)
}

func formatStrategyInspection(sc StrategyConfig, explicit map[string]bool, cfg *Config, state *AppState) string {
	var b strings.Builder
	fmt.Fprintf(&b, "strategy %s\n", sc.ID)
	fmt.Fprintf(&b, "  type:                %s\n", sc.Type)
	fmt.Fprintf(&b, "  platform:            %s%s\n", sc.Platform, markIfDefault(explicit, "platform"))
	if sc.Symbol != "" {
		fmt.Fprintf(&b, "  symbol:              %s\n", sc.Symbol)
	}
	if sc.Timeframe != "" {
		fmt.Fprintf(&b, "  timeframe:           %s\n", sc.Timeframe)
	}
	fmt.Fprintf(&b, "  script:              %s%s\n", sc.Script, markIfDefault(explicit, "script"))
	if len(sc.Args) > 0 {
		fmt.Fprintf(&b, "  args:                %v\n", sc.Args)
	}

	fmt.Fprintf(&b, "  open_strategy:       %s%s\n", strategyRefDisplayName(sc.OpenStrategy), markIfDefault(explicit, "open_strategy"))
	if len(sc.OpenStrategy.Params) > 0 {
		fmt.Fprintf(&b, "    params:            %s\n", stableParamSummary(sc.OpenStrategy.Params))
	}
	fmt.Fprintf(&b, "  close_strategy:      %s%s\n", formatCloseStrategyList(sc.closeRefs()), markIfDefault(explicit, "close_strategy"))
	for i, ref := range sc.closeRefs() {
		if len(ref.Params) == 0 {
			continue
		}
		fmt.Fprintf(&b, "    [%d] %s params: %s\n", i, ref.Name, stableParamSummary(ref.Params))
	}

	if sc.Type == "perps" || sc.Type == "manual" {
		appendDirectionInspectLines(&b, sc, explicit, cfg, state)
		appendRegimeSideInspectLines(&b, sc, cfg, state)
		fmt.Fprintf(&b, "  leverage:            %g%s\n", EffectiveExchangeLeverage(sc), markIfDefault(explicit, "leverage"))
		fmt.Fprintf(&b, "  sizing_leverage:     %g%s\n", EffectiveSizingLeverage(sc), sizingLeverageProvenance(sc, explicit))
		if m := EffectiveMarginPerTradeUSD(sc); m > 0 {
			fmt.Fprintf(&b, "  margin_per_trade:    $%.2f%s\n", m, markIfDefault(explicit, "margin_per_trade_usd"))
		}
		if sc.MarginMode != "" {
			fmt.Fprintf(&b, "  margin_mode:         %s%s\n", sc.MarginMode, markIfDefault(explicit, "margin_mode"))
		}
	}

	if sc.Platform == "hyperliquid" && (sc.Type == "perps" || sc.Type == "manual") {
		sl := resolveStopLoss(sc, explicit)
		fmt.Fprintf(&b, "  stop_loss:\n")
		fmt.Fprintf(&b, "    source:            %s%s\n", sl.Source, explicitTag(sl.Explicit))
		fmt.Fprintf(&b, "    value:             %s\n", sl.Value)
		for _, line := range sl.Detail {
			fmt.Fprintf(&b, "%s%s\n", inspectHLDetailIndent, line)
		}
		for _, line := range liveATRStopInspectLines(sc, state) {
			fmt.Fprintf(&b, "%s\n", line)
		}

		tp := resolveTP(sc, explicit)
		fmt.Fprintf(&b, "  take_profit:\n")
		if !tp.OK {
			fmt.Fprintf(&b, "    source:            none (no tiered_tp_atr* close_strategy)\n")
		} else {
			fmt.Fprintf(&b, "    source:            close_strategy %s\n", tp.CloseName)
			for _, line := range tp.DetailLines {
				fmt.Fprintf(&b, "    %s\n", line)
			}
			if tp.RegimeTP && len(tp.Tiers) > 0 {
				fmt.Fprintf(&b, "    tiers (example: %s=%s): %s — %s\n", regimeClassifierKey, canonicalTrendRegimeLabels[0], formatTiers(tp.Tiers), tp.TiersFrom)
			} else {
				fmt.Fprintf(&b, "    tiers:             %s — %s\n", formatTiers(tp.Tiers), tp.TiersFrom)
			}
		}
		for _, line := range formatCloseProfileInspectLines(sc) {
			fmt.Fprintf(&b, "%s\n", line)
		}
	}

	fmt.Fprintf(&b, "  max_drawdown_pct:    %g%s\n", sc.MaxDrawdownPct, markIfDefault(explicit, "max_drawdown_pct"))
	if sc.Type != "manual" {
		if !sc.CircuitBreakerEnabled() {
			source := "explicit"
			if sc.CircuitBreaker == nil && sc.paperCircuitBreakerOff {
				source = "paper_circuit_breakers is not true"
			}
			fmt.Fprintf(&b, "  circuit_breaker:     off (%s) — drawdown + consecutive-loss halt disabled\n", source)
		} else if ov := circuitBreakerOverrideSummary(sc); ov != "" {
			fmt.Fprintf(&b, "  circuit_breaker:     on — %s\n", ov)
		}
	}
	if sc.Paused {
		fmt.Fprintf(&b, "  paused:              true — position-increasing signals held; closes and SL/TP management still run\n")
	}
	if sc.Hedge != nil {
		state := "disabled"
		if sc.Hedge.Enabled {
			state = "enabled"
		}
		fmt.Fprintf(&b, "  hedge:               %s — %s inverse ×%.4g, margin=%s leverage=%gx (auto-managed, coupled to the primary; no independent SL/TP)\n",
			state, normalizeHedgeCoin(sc.Hedge.Symbol), hedgeRatio(sc), hedgeMarginMode(sc), hedgeLeverage(sc))
	}
	if sc.IntervalSeconds > 0 {
		fmt.Fprintf(&b, "  interval_seconds:    %d\n", sc.IntervalSeconds)
	} else if cfg != nil {
		fmt.Fprintf(&b, "  interval_seconds:    %d (inherited from global)\n", cfg.IntervalSeconds)
	}
	if tag := edgeStatusSummaryTag(sc); tag != "" {
		fmt.Fprintf(&b, "  edge:                %s\n", tag)
		for _, ref := range noEdgeReferences(sc) {
			ev, _ := noEdgeEvidenceFor(ref.Name)
			fmt.Fprintf(&b, "    %s: source=%s evidence=%s\n", ref.String(), ev.Source, ev.Ref)
		}
	}
	if len(sc.AllowedRegimes) > 0 {
		fmt.Fprintf(&b, "  allowed_regimes:     %v\n", sc.AllowedRegimes)
	}
	if cfg != nil && cfg.Regime != nil && len(cfg.Regime.Windows) > 0 {
		inspectTF := ""
		if sc.Type != "options" {
			inspectTF = regimeEffectiveTimeframe(sc, cfg.Regime)
		}
		fmt.Fprintf(&b, "  regime_windows:      %s\n", formatRegimeWindowsInspectMapAt(cfg.Regime.Windows, cfg.Regime, inspectTF))
		fmt.Fprintf(&b, "  regime_gate_window:  %s\n", formatRegimeWindowSelectorInspect(sc, "gate", cfg.Regime))
		fmt.Fprintf(&b, "  regime_atr_window:   %s\n", formatRegimeWindowSelectorInspect(sc, "atr", cfg.Regime))
		fmt.Fprintf(&b, "  regime_directional_window: %s\n", formatRegimeWindowSelectorInspect(sc, "directional", cfg.Regime))
	}
	if sc.HTFFilter {
		fmt.Fprintf(&b, "  htf_filter:          true\n")
	}
	if sc.ClosedBarDecisions {
		fmt.Fprintf(&b, "  closed_bar_decisions: true (signals, entry ATR and entry sizing use the last closed bar)\n")
	}
	if line := formatStrategyEngineInspect(sc, cfg); line != "" {
		fmt.Fprintf(&b, "  strategy_engine:     %s\n", line)
	}
	if line := formatHLReadsInspect(sc, cfg); line != "" {
		fmt.Fprintf(&b, "  hyperliquid_reads:   %s\n", line)
	}
	if line := formatHLOrdersInspect(sc, cfg); line != "" {
		fmt.Fprintf(&b, "  hyperliquid_orders:  %s\n", line)
	}
	if diMomentumPlatform(sc) {
		fmt.Fprintf(&b, "  di_momentum_engine:  %s\n", cfg.diMomentumEngine())
	}
	if sc.LLMEntryAnalysisEnabled() {
		fmt.Fprintf(&b, "  model_calls:         %s\n", formatModelCallsInspect(sc, cfg))
	}
	fmt.Fprintf(&b, "  dashboard_analyses:  %s\n", modelCallsSelectionFor(cfg).dashboard())
	if binanceUSReadingStrategy(sc) {
		use := ""
		if sc.Platform == markVenueRobinhood {
			use = " (paper close and account release only)"
		}
		fmt.Fprintf(&b, "  binanceus_reads:     %s%s\n", hlHeldText(binanceUSClientReads(cfg), binanceUSClientDefaultHold(cfg)), use)
	}
	sources := strategyMarkSources(sc)
	for _, instrument := range sortedStringKeys(sources) {
		fmt.Fprintf(&b, "  mark_source:         %s: %s\n", instrument, sources[instrument])
	}
	if sc.RestingTPTradeThrough {
		fmt.Fprintf(&b, "  resting_tp_trade_through: true (paper tier take-profits fill only after a completed bar trades %d tick past the rounded limit)\n", restingTPTradeThroughTicks)
	}
	if sc.Type != "options" {
		if m := resolveATRMethod(sc, cfg); m != ATRMethodSimple {
			src := "inherited from global"
			if normalizeATRMethod(sc.ATRMethod) != "" {
				src = "per-strategy"
			}
			fmt.Fprintf(&b, "  atr_method:          %s (%s)\n", m, src)
		}
	}
	if sc.ThetaHarvest != nil {
		fmt.Fprintf(&b, "  theta_harvest:       enabled=%v profit=%g%% stop=%g%% min_dte=%g%s\n",
			sc.ThetaHarvest.Enabled, sc.ThetaHarvest.ProfitTargetPct, sc.ThetaHarvest.StopLossPct, sc.ThetaHarvest.MinDTEClose,
			markIfDefault(explicit, "theta_harvest"))
	}
	return b.String()
}

func formatStrategySummaryLine(sc StrategyConfig, explicit map[string]bool, cfg *Config) string {
	parts := []string{fmt.Sprintf("type=%s", sc.Type)}
	if sc.OpenStrategy.Name != "" {
		parts = append(parts, fmt.Sprintf("open=%s", sc.OpenStrategy.Name))
	}
	if sc.CloseStrategy != nil {
		parts = append(parts, fmt.Sprintf("close=%s", sc.CloseStrategy.Name))
	} else {
		parts = append(parts, "close=open-as-close")
	}
	if sc.Platform == "hyperliquid" && (sc.Type == "perps" || sc.Type == "manual") {
		sl := resolveStopLoss(sc, explicit)
		parts = append(parts, fmt.Sprintf("sl=%s%s", sl.Source, explicitTag(sl.Explicit)))
		tp := resolveTP(sc, explicit)
		if tp.OK {
			n := tp.TierCount
			if n <= 0 {
				n = len(tp.Tiers)
			}
			parts = append(parts, fmt.Sprintf("tp=%s[%d-tier]", tp.CloseName, n))
		} else {
			parts = append(parts, "tp=none")
		}
	}
	if sc.Type != "manual" {
		if !sc.CircuitBreakerEnabled() {
			parts = append(parts, "cb=off")
		} else if ov := circuitBreakerOverrideSummary(sc); ov != "" {
			parts = append(parts, "cb["+ov+"]")
		}
	}
	if sc.Paused {
		parts = append(parts, "paused")
	}
	if sc.Type != "options" {
		if m := resolveATRMethod(sc, cfg); m != ATRMethodSimple {
			parts = append(parts, "atr="+m)
		}
	}
	if tag := edgeStatusSummaryTag(sc); tag != "" {
		parts = append(parts, tag)
	}
	if tag := strategyEngineSummaryTag(sc, cfg); tag != "" {
		parts = append(parts, tag)
	}
	if line := hedgeStatusLine(sc, nil); line != "" {
		parts = append(parts, line)
	}
	return fmt.Sprintf("[config] %s: %s", sc.ID, strings.Join(parts, " "))
}

func circuitBreakerOverrideSummary(sc StrategyConfig) string {
	var parts []string
	if sc.CBLossStreakThreshold != nil {
		parts = append(parts, fmt.Sprintf("losses>=%d", sc.CircuitBreakerLossStreakThreshold()))
	}
	if sc.CBLossStreakCooldownMinutes != nil {
		parts = append(parts, "loss_cooldown="+formatCBDuration(sc.CircuitBreakerLossStreakCooldown()))
	}
	if sc.CBDrawdownCooldownMinutes != nil {
		parts = append(parts, "dd_cooldown="+formatCBDuration(sc.CircuitBreakerDrawdownCooldown()))
	}
	return strings.Join(parts, ", ")
}

func buildStrategyInspectionJSON(sc StrategyConfig, explicit map[string]bool, cfg *Config, state *AppState) map[string]interface{} {
	if explicit == nil {
		explicit = map[string]bool{}
	}
	var closeRefJSON interface{}
	if sc.CloseStrategy != nil {
		closeRefJSON = map[string]interface{}{
			"name":   sc.CloseStrategy.Name,
			"params": sc.CloseStrategy.Params,
		}
	}
	out := map[string]interface{}{
		"id":       sc.ID,
		"type":     sc.Type,
		"platform": sc.Platform,
		"open_strategy": map[string]interface{}{
			"name":     sc.OpenStrategy.Name,
			"params":   sc.OpenStrategy.Params,
			"explicit": explicit["open_strategy"],
		},
		"close_strategy":            closeRefJSON,
		"close_strategy_explicit":   explicit["close_strategy"],
		"max_drawdown_pct":          sc.MaxDrawdownPct,
		"max_drawdown_pct_explicit": explicit["max_drawdown_pct"],
	}
	if sc.Type != "manual" {
		out["circuit_breaker_enabled"] = sc.CircuitBreakerEnabled()
		out["circuit_breaker_explicit"] = explicit["circuit_breaker"]
		out["cb_drawdown_cooldown_minutes"] = int(sc.CircuitBreakerDrawdownCooldown() / time.Minute)
		out["cb_drawdown_cooldown_minutes_explicit"] = explicit["cb_drawdown_cooldown_minutes"]
		out["cb_loss_streak_threshold"] = sc.CircuitBreakerLossStreakThreshold()
		out["cb_loss_streak_threshold_explicit"] = explicit["cb_loss_streak_threshold"]
		out["cb_loss_streak_cooldown_minutes"] = int(sc.CircuitBreakerLossStreakCooldown() / time.Minute)
		out["cb_loss_streak_cooldown_minutes_explicit"] = explicit["cb_loss_streak_cooldown_minutes"]
	}
	out["paused"] = sc.Paused
	if hs := buildHedgeStatus(sc, nil); hs != nil {
		out["hedge"] = hs
	}
	if cfg != nil && cfg.Regime != nil && len(cfg.Regime.Windows) > 0 {
		out["regime_windows"] = cfg.Regime.Windows
		if regimeConfigHasSpans(cfg.Regime) && sc.Type != "options" {
			tf := regimeEffectiveTimeframe(sc, cfg.Regime)
			resolvedView := map[string]interface{}{"timeframe": tf}
			if resolved, err := regimeConfigForTimeframe(cfg.Regime, tf); err != nil {
				resolvedView["error"] = err.Error()
			} else {
				resolvedView["windows"] = resolved.Windows
				resolvedView["ohlcv_limit"] = regimeRequiredOhlcvLimit(resolved)
			}
			out["regime_windows_resolved"] = resolvedView
		}
		out["regime_gate_window"] = regimeWindowSelectorJSON(sc, "gate", cfg.Regime)
		out["regime_atr_window"] = regimeWindowSelectorJSON(sc, "atr", cfg.Regime)
		out["regime_directional_window"] = regimeWindowSelectorJSON(sc, "directional", cfg.Regime)
	}
	if sc.Type == "perps" || sc.Type == "manual" {
		if side := regimeSideInspectJSON(sc, cfg, state); side != nil {
			out["regime_side"] = side
		}
		for k, v := range directionInspectJSON(sc, cfg, state) {
			out[k] = v
		}
		out["leverage"] = EffectiveExchangeLeverage(sc)
		out["sizing_leverage"] = EffectiveSizingLeverage(sc)
		out["margin_mode"] = sc.MarginMode
	}
	if sc.Platform == "hyperliquid" && (sc.Type == "perps" || sc.Type == "manual") {
		sl := resolveStopLoss(sc, explicit)
		slMap := map[string]interface{}{
			"source":   sl.Source,
			"value":    sl.Value,
			"explicit": sl.Explicit,
		}
		if len(sl.Detail) > 0 {
			slMap["detail"] = sl.Detail
		}
		out["stop_loss"] = slMap
		if v := liveATRStopInspectJSON(sc, state); v != nil {
			out[liveATRStopKey] = v
		}
		tp := resolveTP(sc, explicit)
		tpMap := map[string]interface{}{"configured": tp.OK}
		if tp.OK {
			tiers := make([]map[string]interface{}, len(tp.Tiers))
			for i, t := range tp.Tiers {
				tiers[i] = map[string]interface{}{"atr_multiple": t.Multiple, "close_fraction": t.Fraction}
			}
			tpMap["close_index"] = tp.CloseIndex
			tpMap["close_name"] = tp.CloseName
			tpMap["tp_tiers"] = tiers
			tpMap["tiers_source"] = tp.TiersFrom
			tpMap["tier_count"] = tp.TierCount
			if len(tp.DetailLines) > 0 {
				tpMap["detail"] = tp.DetailLines
			}
			if tp.RegimeTP && len(tp.Tiers) > 0 {
				tpMap["example_classifier_label"] = canonicalTrendRegimeLabels[0]
			}
		}
		out["take_profit"] = tpMap
		if cp := closeProfileInspectJSON(sc); cp != nil {
			out["close_profile"] = cp
		}
	}
	if sc.IntervalSeconds > 0 {
		out["interval_seconds"] = sc.IntervalSeconds
		out["interval_seconds_explicit"] = true
	} else if cfg != nil {
		out["interval_seconds"] = cfg.IntervalSeconds
		out["interval_seconds_explicit"] = false
	}
	if refs := noEdgeReferences(sc); len(refs) > 0 {
		entries := make([]map[string]interface{}, 0, len(refs))
		for _, ref := range refs {
			ev, _ := noEdgeEvidenceFor(ref.Name)
			entries = append(entries, map[string]interface{}{
				"role":   ref.Role,
				"name":   ref.Name,
				"status": edgeStatusNoEdge,
				"source": ev.Source,
				"ref":    ev.Ref,
			})
		}
		out["edge"] = map[string]interface{}{
			"tag":           edgeStatusSummaryTag(sc),
			"references":    entries,
			"allow_no_edge": sc.AllowNoEdgeAcknowledged(),
		}
	}
	for k, v := range strategyScopeInspectJSON(sc, cfg) {
		out[k] = v
	}
	return out
}

func strategyScopeInspectJSON(sc StrategyConfig, cfg *Config) map[string]interface{} {
	scope := portfolioScopeFor(sc)
	part := partitionFor(sc)
	out := map[string]interface{}{
		"scope":                  scope,
		"partition":              part.String(),
		"paper_source":           sc.PaperSource,
		"storage_strategy_id":    effectiveStorageStrategyID(sc),
		"capital":                sc.Capital,
		"capital_pct":            sc.CapitalPct,
		"initial_capital":        sc.InitialCapital,
		"margin_per_trade_usd":   EffectiveMarginPerTradeUSD(sc),
		"htf_filter":             sc.HTFFilter,
		"allowed_regimes":        append([]string{}, sc.AllowedRegimes...),
		"hurst_gate_enabled":     hurstGateConfigured(sc),
		"regime_gate_on_failure": resolveRegimeGateOnFailure(sc, regimeConfigOf(cfg)),
	}
	if sc.ClosedBarDecisions {
		out["closed_bar_decisions"] = true
	}
	if sc.RestingTPTradeThrough {
		out["resting_tp_trade_through"] = true
	}
	strategyEngineInspectJSON(sc, cfg, out)
	hlReadsInspectJSON(sc, cfg, out)
	if diMomentumPlatform(sc) {
		v := cfg.diMomentumEngine()
		out["di_momentum_engine"], out["di_momentum_engine_source"] = v.Engine, v.Source
	}
	if sc.LLMEntryAnalysisEnabled() {
		view, effective, reason := modelCallsInspect(sc, cfg)
		out["model_calls"], out["model_calls_source"], out["model_calls_effective"], out["model_calls_reason"] = view.Engine, view.Source, effective, reason
	}
	dashboard := modelCallsSelectionFor(cfg).dashboard()
	out["dashboard_analyses_engine"], out["dashboard_analyses_engine_reason"] = dashboard.Engine, dashboard.Reason
	out["mark_sources"] = strategyMarkSources(sc)
	if binanceUSReadingStrategy(sc) {
		out["binanceus_client_reads"] = binanceUSClientReads(cfg)
		out["binanceus_client_default_hold_reason"] = binanceUSClientDefaultHold(cfg)
	}
	if sc.RiskPerTradePct != nil {
		out["risk_per_trade_pct"] = *sc.RiskPerTradePct
	} else {
		out["risk_per_trade_pct"] = nil
	}
	if sc.Type != "options" {
		out["atr_method"] = resolveATRMethod(sc, cfg)
	}
	out["replay"] = map[string]interface{}{
		"sharing":          normalizeReplaySharing(sc.ReplaySharing),
		"source_id":        strings.TrimSpace(sc.ReplaySourceID),
		"effective_source": replayMirrorSourceID(sc),
	}
	out["notification"] = notificationRoutingJSON(sc, cfg, scope == ScopeLive)
	out["scope_risk"] = scopeRiskInspectJSON(cfg, part)
	return out
}

func regimeConfigOf(cfg *Config) *RegimeConfig {
	if cfg == nil {
		return nil
	}
	return cfg.Regime
}

func notificationRoutingJSON(sc StrategyConfig, cfg *Config, isLive bool) map[string]interface{} {
	var channels, alerts, dms []map[string]string
	if cfg != nil {
		channels = append(channels, cfg.Discord.Channels, cfg.Telegram.Channels)
		alerts = append(alerts, cfg.Discord.TradeAlertChannels, cfg.Telegram.TradeAlertChannels)
		dms = append(dms, cfg.Discord.DMChannels, cfg.Telegram.DMChannels)
	}
	chKey, chVal := resolveChannelKeyOverMaps(channels, sc.Platform, sc.Type, isLive, sc.PaperSource)
	alertKey, alertVal := resolveTradeAlertKeyOverMaps(alerts, channels, sc.Platform, sc.Type, isLive, sc.PaperSource)
	dmKey, dmVal := resolveDMKeyOverMaps(dms, sc.Platform, isLive, sc.PaperSource)
	return map[string]interface{}{
		"channel_key":         chKey,
		"channel":             chVal,
		"trade_alert_key":     alertKey,
		"trade_alert_channel": alertVal,
		"dm_key":              dmKey,
		"dm_channel":          dmVal,
	}
}

func resolveChannelKeyOverMaps(maps []map[string]string, platform, stratType string, isLive bool, source string) (string, string) {
	if !isLive {
		for _, key := range paperChannelKeys(platform, source) {
			for _, m := range maps {
				if ch, ok := m[key]; ok && ch != "" {
					return key, ch
				}
			}
		}
	}
	for _, m := range maps {
		if ch, ok := m[platform]; ok && ch != "" {
			return platform, ch
		}
		if ch, ok := m[stratType]; ok && ch != "" {
			return stratType, ch
		}
	}
	return "", ""
}

// resolveDMKeyOverMaps mirrors tradeAlertRoutes exactly: one literal key, no
// fallback, so inspect never reports a DM route the send path disagrees with.
func resolveDMKeyOverMaps(maps []map[string]string, platform string, isLive bool, source string) (string, string) {
	key := platform
	if !isLive {
		key = paperChannelKeys(platform, source)[0]
	}
	for _, m := range maps {
		if ch, ok := m[key]; ok && ch != "" {
			return key, ch
		}
	}
	return "", ""
}

func resolveTradeAlertKeyOverMaps(overrides, channels []map[string]string, platform, stratType string, isLive bool, source string) (string, string) {
	modeKeys := []string{platform + "-live"}
	if !isLive {
		modeKeys = paperChannelKeys(platform, source)
	}
	for _, m := range overrides {
		if len(m) == 0 {
			continue
		}
		for _, key := range append(append([]string{}, modeKeys...), platform, stratType) {
			if ch, ok := m[key]; ok && ch != "" {
				return key, ch
			}
		}
	}
	return resolveChannelKeyOverMaps(channels, platform, stratType, isLive, source)
}

var scopeRiskInspectFields = []struct {
	Key string
	Get func(*PortfolioRiskConfig) float64
}{
	{"max_drawdown_pct", func(r *PortfolioRiskConfig) float64 { return r.MaxDrawdownPct }},
	{"max_notional_usd", func(r *PortfolioRiskConfig) float64 { return r.MaxNotionalUSD }},
	{"warn_threshold_pct", func(r *PortfolioRiskConfig) float64 { return r.WarnThresholdPct }},
	{"daily_max_loss_usd", func(r *PortfolioRiskConfig) float64 { return r.DailyMaxLossUSD }},
	{"daily_max_loss_pct", func(r *PortfolioRiskConfig) float64 { return r.DailyMaxLossPct }},
	{"max_same_direction_notional_usd", func(r *PortfolioRiskConfig) float64 { return r.MaxSameDirectionNotionalUSD }},
	{"max_asset_concentration_pct", func(r *PortfolioRiskConfig) float64 { return r.MaxAssetConcentrationPct }},
}

func scopeRiskInspectJSON(cfg *Config, part RiskPartition) interface{} {
	merged := partitionRiskConfig(cfg, part)
	if merged == nil {
		return nil
	}
	out := make(map[string]interface{}, len(scopeRiskInspectFields)+2)
	for _, f := range scopeRiskInspectFields {
		out[f.Key] = f.Get(merged)
	}
	// A zero in the innermost override that names this partition inherits the
	// layer above; the handoff proof compares this list per source.
	inherits := []string{}
	if part.Scope == ScopePaper {
		override := cfg.PortfolioRisk.Paper
		above := cfg.PortfolioRisk
		if part.Source != "" {
			if src, ok := cfg.paperSource(part.Source); ok && src.PortfolioRisk != nil {
				override = src.PortfolioRisk
				above = partitionRiskConfig(cfg, defaultPaperPartition)
			}
		}
		if override != nil && above != nil {
			for _, f := range scopeRiskInspectFields {
				if f.Get(override) == 0 && f.Get(above) != 0 {
					inherits = append(inherits, f.Key)
				}
			}
		}
	}
	out["zero_override_inherits"] = inherits
	if part.Source != "" {
		out["paper_source"] = part.Source
	}
	return out
}

const inspectHLDetailIndent = "                       "

func markIfDefault(explicit map[string]bool, key string) string {
	if explicit[key] {
		return ""
	}
	return " (default)"
}

func explicitTag(explicit bool) string {
	if explicit {
		return " (explicit)"
	}
	return " (default)"
}

func strategyRefDisplayName(ref StrategyRef) string {
	if ref.Name == "" {
		return "(unset)"
	}
	return ref.Name
}

func formatCloseStrategyList(refs []StrategyRef) string {
	if len(refs) == 0 {
		return "[] (falls back to open-as-close)"
	}
	names := make([]string, len(refs))
	for i, r := range refs {
		names[i] = r.Name
	}
	return "[" + strings.Join(names, ", ") + "]"
}

func formatTiers(tiers []hlProtectionTier) string {
	if len(tiers) == 0 {
		return "(none)"
	}
	parts := make([]string, len(tiers))
	for i, t := range tiers {
		parts[i] = fmt.Sprintf("%g× ATR @ %g%%", t.Multiple, t.Fraction*100)
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

func stableParamSummary(params map[string]interface{}) string {
	if len(params) == 0 {
		return "{}"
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
	return "{" + strings.Join(parts, ", ") + "}"
}

func appendDirectionInspectLines(b *strings.Builder, sc StrategyConfig, explicit map[string]bool, cfg *Config, state *AppState) {
	baseDir := EffectiveDirection(sc)
	prov := directionProvenance(sc, explicit)
	policyConfigured := sc.RegimeDirectionalPolicy != nil && sc.RegimeDirectionalPolicy.IsConfigured()
	if policyConfigured {
		fmt.Fprintf(b, "  base_direction:      %s (%s)\n", baseDir, prov)
	} else {
		fmt.Fprintf(b, "  direction:           %s (%s)\n", baseDir, prov)
	}
	if policyConfigured {
		fmt.Fprintf(b, "  regime_directional_policy:\n")
		certStatus, certCell := directionalCertInspectStatus(sc, cfg)
		fmt.Fprintf(b, "    certification:     %s %s (#1085)\n", certStatus, certCell)
		for _, label := range canonicalTrendRegimeLabels {
			dir := EffectiveDirectionForRegime(sc, label)
			inv := false
			if entry, ok := sc.RegimeDirectionalPolicy.Resolve(label); ok {
				inv = entry.InvertSignal
			}
			fmt.Fprintf(b, "    %s: direction=%s invert_signal=%v (configured)\n", label, dir, inv)
		}
	}
	var stratState *StrategyState
	if state != nil {
		stratState = state.Strategies[sc.ID]
	}
	if stratState != nil {
		syms := make([]string, 0, len(stratState.Positions))
		for sym, pos := range stratState.Positions {
			if pos == nil || pos.Quantity <= 0 {
				continue
			}
			syms = append(syms, sym)
		}
		sort.Strings(syms)
		for _, sym := range syms {
			pos := stratState.Positions[sym]
			currentDirRegime := stratState.Regime
			if cfg != nil && cfg.Regime != nil {
				currentDirRegime = regimeLabelFromWindows(stratState.RegimeWindows, sc.RegimeDirectionalWindow, cfg.Regime)
				if currentDirRegime == "" {
					currentDirRegime = stratState.Regime
				}
			}
			posDirRegime := positionDirectionalRegimeLabel(pos, sc)
			effRegime := effectiveRegimeForPolicy(currentDirRegime, posDirRegime, pos.Quantity)
			effDir := EffectiveDirectionForPositionGated(sc, currentDirRegime, posDirRegime, pos.Quantity, pos.DirectionCertifiedStatesAtOpen)
			regimeSrc := "stamped at open"
			if strings.TrimSpace(posDirRegime) == "" {
				regimeSrc = "current cycle (position regime unknown)"
			}
			certSrc := "uncertified at open → base"
			if pos.DirectionCertifiedAtOpen {
				certSrc = "certified at open → policy"
			}
			fmt.Fprintf(b, "  position %s:         side=%s effective_direction=%s (regime=%s, %s; %s)\n", sym, pos.Side, effDir, effRegime, regimeSrc, certSrc)
			if len(pos.RegimeWindows) > 0 {
				fmt.Fprintf(b, "    regime_windows:    %v\n", pos.RegimeWindows)
			}
		}
	}
}

func directionInspectJSON(sc StrategyConfig, cfg *Config, state *AppState) map[string]interface{} {
	out := map[string]interface{}{
		"direction":      EffectiveDirection(sc),
		"base_direction": EffectiveDirection(sc),
	}
	if sc.RegimeDirectionalPolicy != nil && sc.RegimeDirectionalPolicy.IsConfigured() {
		byRegime := make(map[string]interface{}, len(canonicalTrendRegimeLabels))
		for _, label := range canonicalTrendRegimeLabels {
			entry := map[string]interface{}{
				"direction": EffectiveDirectionForRegime(sc, label),
			}
			if e, ok := sc.RegimeDirectionalPolicy.Resolve(label); ok {
				entry["invert_signal"] = e.InvertSignal
			}
			byRegime[label] = entry
		}
		out["regime_directional_policy"] = byRegime
		certStatus, certCell := directionalCertInspectStatus(sc, cfg)
		out["regime_directional_certification"] = map[string]interface{}{
			"status": certStatus,
			"cell":   certCell,
		}
	}
	var stratState *StrategyState
	if state != nil {
		stratState = state.Strategies[sc.ID]
	}
	if stratState != nil {
		currentDirRegime := strategyCurrentDirectionalRegime(stratState, sc)
		if cfg != nil && cfg.Regime != nil {
			if label := regimeLabelFromWindows(stratState.RegimeWindows, sc.RegimeDirectionalWindow, cfg.Regime); label != "" {
				currentDirRegime = label
			}
		}
		positions := make([]map[string]interface{}, 0)
		for sym, pos := range stratState.Positions {
			if pos == nil || pos.Quantity <= 0 {
				continue
			}
			posDirRegime := positionDirectionalRegimeLabel(pos, sc)
			positions = append(positions, map[string]interface{}{
				"symbol":                      sym,
				"side":                        pos.Side,
				"quantity":                    pos.Quantity,
				"regime":                      pos.Regime,
				"regime_windows":              pos.RegimeWindows,
				"effective_direction":         EffectiveDirectionForPositionGated(sc, currentDirRegime, posDirRegime, pos.Quantity, pos.DirectionCertifiedStatesAtOpen),
				"effective_policy_regime":     effectiveRegimeForPolicy(currentDirRegime, posDirRegime, pos.Quantity),
				"direction_certified_at_open": pos.DirectionCertifiedAtOpen,
			})
		}
		if len(positions) > 0 {
			sort.Slice(positions, func(i, j int) bool {
				return positions[i]["symbol"].(string) < positions[j]["symbol"].(string)
			})
			out["open_positions"] = positions
		}
	}
	return out
}

func directionProvenance(sc StrategyConfig, explicit map[string]bool) string {
	switch {
	case explicit["direction"]:
		return "explicit"
	case explicit["allow_shorts"]:
		return "legacy allow_shorts (pre-v14)"
	default:
		return "default long"
	}
}

func sizingLeverageProvenance(sc StrategyConfig, explicit map[string]bool) string {
	switch {
	case explicit["sizing_leverage"]:
		return ""
	case explicit["leverage"]:
		return " (inherited from leverage)"
	default:
		return " (default)"
	}
}
