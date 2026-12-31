package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"trading-scheduler/strategyengine"
)

const (
	strategyEnginePython = "python"
	strategyEngineShadow = "shadow"
	strategyEngineGo     = "go"
	strategyEngineMixed  = "mixed"
)

func normalizeStrategyEngine(raw string) string { return strings.ToLower(strings.TrimSpace(raw)) }

func strategyEngineEligible(sc StrategyConfig) bool {
	return sc.Platform == "hyperliquid" && (sc.Type == "perps" || sc.Type == "manual")
}

func strategyEngineLive(sc StrategyConfig) bool {
	return strategyEngineEligible(sc) && portfolioScopeFor(sc) == ScopeLive
}

// strategyEngineMode is the configured engine: the own value, then the root value, then Go. A strategy that has no Go check runs Python.
func strategyEngineMode(sc StrategyConfig) string {
	if strategyEngineRobinhood(sc) {
		return strategyEngineGo
	}
	if !strategyEngineEligible(sc) && !strategyEngineVenueReader(sc) {
		return strategyEnginePython
	}
	return firstNonEmpty(normalizeStrategyEngine(sc.StrategyEngine), sc.strategyEngineRoot, strategyEngineGo)
}

func strategyEngineVenueReader(sc StrategyConfig) bool {
	return strategyEngineSpot(sc) || strategyEngineIBKROptions(sc) || strategyEngineRobinhood(sc)
}

func strategyEngineVenueUnsupported(sc StrategyConfig, rc *RegimeConfig) string {
	switch {
	case strategyEngineRobinhood(sc):
		return strategyEngineRobinhoodUnsupported(sc, rc)
	case sc.binanceUSGoHold != "":
		return sc.binanceUSGoHold
	case strategyEngineSpot(sc):
		return strategyEngineSpotUnsupported(sc, rc)
	}
	return strategyEngineIBKROptionsUnsupported(sc)
}

func strategyEngineVenueInGo(sc StrategyConfig, rc *RegimeConfig) bool {
	return strategyEngineVenueReader(sc) && strategyEngineSelect(sc, rc, nil).Engine == strategyEngineGo
}

func strategyEngineIsDefault(sc StrategyConfig) bool {
	return strategyEngineRobinhood(sc) || normalizeStrategyEngine(sc.StrategyEngine) == "" && sc.strategyEngineRoot == ""
}

func strategyEngineConfigErrors(cfg *Config) []string {
	const shadowScope = `"shadow" is valid only as the own value of one live Hyperliquid perps or manual strategy`
	var errs []string
	switch normalizeStrategyEngine(cfg.StrategyEngine) {
	case "", strategyEnginePython, strategyEngineGo:
	case strategyEngineShadow:
		errs = append(errs, "strategy_engine: "+shadowScope+", so the root value refuses it")
	default:
		errs = append(errs, fmt.Sprintf(`strategy_engine must be "python" or "go", got %q`, cfg.StrategyEngine))
	}
	for _, sc := range cfg.Strategies {
		mode := normalizeStrategyEngine(sc.StrategyEngine)
		switch {
		case mode == "" || mode == strategyEnginePython:
		case strategyEngineRobinhood(sc) && (mode == strategyEngineGo || mode == strategyEngineShadow):
			errs = append(errs, fmt.Sprintf("strategy[%s].strategy_engine: %q is refused, because Robinhood has no engine setting; remove the value", sc.ID, mode))
		case strategyEngineSpot(sc):
			if why := strategyEngineSpotConfigError(sc, cfg); why != "" {
				errs = append(errs, fmt.Sprintf("strategy[%s].strategy_engine: %s", sc.ID, why))
			}
		case strategyEngineIBKROptions(sc):
			if why := strategyEngineIBKROptionsConfigError(sc, cfg); why != "" {
				errs = append(errs, fmt.Sprintf("strategy[%s].strategy_engine: %s", sc.ID, why))
			}
		case mode != strategyEngineGo && mode != strategyEngineShadow:
			errs = append(errs, fmt.Sprintf(`strategy[%s].strategy_engine must be "python", "shadow" or "go", got %q`, sc.ID, sc.StrategyEngine))
		case !strategyEngineEligible(sc):
			errs = append(errs, fmt.Sprintf("strategy[%s].strategy_engine %q is for Hyperliquid perps and manual strategies, IBKR options and Binance US spot paper strategies only (got platform=%s type=%s)", sc.ID, mode, sc.Platform, sc.Type))
		case mode == strategyEngineShadow && !strategyEngineLive(sc):
			errs = append(errs, fmt.Sprintf("strategy[%s].strategy_engine: %s, and this strategy is paper", sc.ID, shadowScope))
		}
	}
	return errs
}

// strategyEngineUnsupported is the reason that the Go engine cannot run this check, or empty. The check then runs Python.
func strategyEngineUnsupported(sc StrategyConfig, rc *RegimeConfig, feed *marketFeedContext) string {
	switch {
	case quoteOwnedStrategy(sc):
		return "a quote-owned strategy has no candle check"
	case strings.TrimSpace(sc.Script) != hyperliquidCheckScript:
		return fmt.Sprintf("script %q is not the built-in check", sc.Script)
	case !hyperliquidBatchArgsSupported(sc.Args):
		return "args carry an option that only the Python check reads"
	case !feed.covers(sc):
		return `the check has no sealed candles (market_feed must be "websocket" or "shared")`
	case rc != nil && rc.Enabled && regimeConfigHasSpans(regimeConfigForStrategy(sc, rc)):
		return "a regime window span is not resolved"
	}
	return strategyEngineNamesUnsupported(sc, rc)
}

var engineParamChecks sync.Map

// acceptedByEngine keeps the answer for each strategy and parameter set, because every check asks. The count of candles is part of the key.
func acceptedByEngine(name, platform string, params map[string]interface{}, candles int) error {
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}
	key := fmt.Sprintf("%s %s %d %s", name, platform, candles, raw)
	if cached, ok := engineParamChecks.Load(key); ok {
		err, _ := cached.(error)
		return err
	}
	err = strategyengine.AcceptsParams(name, platform, params, candles)
	if err == nil {
		engineParamChecks.Store(key, true)
		return nil
	}
	engineParamChecks.Store(key, err)
	return err
}

func strategyEngineNamesUnsupported(sc StrategyConfig, rc *RegimeConfig) string {
	candles := engineCandleLimit(sc, rc)
	catalog, err := strategyengine.DefaultCatalog()
	if err != nil {
		return err.Error()
	}
	_, timeframe := strategyArgSymbolTimeframe(sc.Args)
	open := effectiveOpenStrategy(sc)
	platform, explicitPaper := hyperliquidEngineMarket.platform, strategyEngineExplicitPaper(sc.Args)
	if strategyEngineSpot(sc) || strategyEngineRobinhood(sc) {
		platform, explicitPaper = spotEngineMarket.platform, edgeGateModeForStrategy(sc).Kind == edgeGateModePaper
	}
	check := func(role, name string, params map[string]interface{}) string {
		entry, err := catalog.Entry(strategyengine.KindOpen, name)
		switch {
		case err != nil:
			return fmt.Sprintf("%s strategy %s: %v", role, name, err)
		case entry.EdgeStatus == edgeStatusNoEdge && !explicitPaper && !sc.AllowNoEdgeAcknowledged():
			return fmt.Sprintf("%s strategy %s needs an explicit --mode=paper", role, name)
		case entry.ProductionRefused && (!explicitPaper || name != open):
			return fmt.Sprintf("%s strategy %s is research-only and this use of it is refused", role, name)
		}
		resolved, err := strategyengine.ResolveParams(name, platform, params)
		if err != nil {
			return fmt.Sprintf("%s strategy %v", role, err)
		}
		if err := acceptedByEngine(name, platform, params, candles); err != nil {
			return fmt.Sprintf("%s strategy %v", role, err)
		}
		if want, ok := resolved[fixedIntervalParam]; ok {
			if interval, isNumber := strategyengine.PythonFloat(want); !isNumber || interval != float64(strategyengine.FixedDurationMS(timeframe)) {
				return fmt.Sprintf("%s strategy %s: %s=%v does not match timeframe %s", role, name, fixedIntervalParam, want, timeframe)
			}
		}
		return ""
	}
	if why := check("open", open, sc.OpenStrategy.Params); why != "" {
		return why
	}
	if positional := strategyNameFromArgs(sc.Args); positional != open {
		if entry, err := catalog.Entry(strategyengine.KindOpen, positional); err == nil && entry.ProductionRefused {
			return fmt.Sprintf("args strategy %s is research-only", positional)
		}
	}
	for _, ref := range sc.closeRefs() {
		name := canonicalCloseEvalName(ref.Name)
		if _, registered := closeEvaluators[name]; registered {
			continue
		}
		params := ref.Params
		if len(params) == 0 && name == open {
			params = sc.OpenStrategy.Params
		}
		if why := check("close", name, params); why != "" {
			return why
		}
	}
	return ""
}

func strategyEngineExplicitPaper(args []string) bool {
	var modes []string
	for i := 3; i < len(args); i++ {
		if args[i] == "--mode" && i+1 < len(args) {
			modes = append(modes, args[i+1])
			i++
		} else if value, ok := strings.CutPrefix(args[i], "--mode="); ok {
			modes = append(modes, value)
		}
	}
	return len(modes) == 1 && modes[0] == string(ScopePaper)
}

type strategyEngineChoice struct {
	Configured string
	Engine     string
	Compare    bool
	Reason     string
}

func (c strategyEngineChoice) shadow() bool { return c.Configured == strategyEngineShadow }

func strategyEngineSelect(sc StrategyConfig, rc *RegimeConfig, feed *marketFeedContext) strategyEngineChoice {
	choice := strategyEngineChoice{Configured: strategyEngineMode(sc), Engine: strategyEnginePython}
	if choice.Configured == strategyEnginePython {
		return choice
	}
	switch {
	case !strategyEngineVenueReader(sc):
		choice.Reason = strategyEngineUnsupported(sc, rc, feed)
	case strategyEngineRobinhood(sc) || normalizeStrategyEngine(sc.StrategyEngine) == "":
		choice.Reason = strategyEngineVenueUnsupported(sc, rc)
	}
	if choice.Reason == "" {
		choice.Compare = choice.shadow()
		if !choice.Compare {
			choice.Engine = strategyEngineGo
		}
	}
	return choice
}

type strategyEngineProfile struct {
	Name   string
	Choice strategyEngineChoice
}

// strategyEnginePlan is the engine of each parameter set that a check of one strategy can use. Own is the choice for the strategy's own
// parameters: a check uses them when there is no regime profile allocation, or when its stored profile has no parameter set.
type strategyEnginePlan struct {
	Configured string
	Engine     string
	Comparison string
	Reason     string
	Own        strategyEngineChoice
	Profiles   []strategyEngineProfile
}

func strategyEnginePlanFor(sc StrategyConfig, rc *RegimeConfig, feed *marketFeedContext) strategyEnginePlan {
	own := strategyEngineSelect(sc, rc, feed)
	plan := strategyEnginePlan{Configured: own.Configured, Engine: strategyEnginePython, Comparison: strategyEngineComparisonOff, Own: own}
	if sc.Platform == "hyperliquid" && sc.RegimeProfileAllocation.IsConfigured() {
		for _, name := range sortedKeys(sc.RegimeProfileAllocation.ParamSets) {
			active := sc
			applyRegimeProfileParams(&active, sc.RegimeProfileAllocation, name)
			plan.Profiles = append(plan.Profiles, strategyEngineProfile{name, strategyEngineSelect(active, rc, feed)})
		}
	}
	used := plan.used()
	decides, compares := 0, 0
	var reasons []string
	for _, p := range used {
		if p.Choice.Engine == strategyEngineGo {
			decides++
		}
		if p.Choice.Compare {
			compares++
		}
		if p.Choice.Reason != "" {
			reasons = append(reasons, fmt.Sprintf("regime profile %s: %s", p.Name, p.Choice.Reason))
		}
	}
	switch decides {
	case 0:
	case len(used):
		plan.Engine = strategyEngineGo
	default:
		plan.Engine = strategyEngineMixed
	}
	if own.shadow() {
		switch compares {
		case 0:
			plan.Comparison = strategyEngineComparisonUnsupported
		case len(used):
			plan.Comparison = strategyEngineComparisonOn
		default:
			plan.Comparison = strategyEngineComparisonPartial
		}
	}
	plan.Reason = strings.Join(reasons, "; ")
	if plan.uniform() {
		plan.Reason = used[0].Choice.Reason
	}
	return plan
}

func (p strategyEnginePlan) used() []strategyEngineProfile {
	if len(p.Profiles) == 0 {
		return []strategyEngineProfile{{Choice: p.Own}}
	}
	return p.Profiles
}

func (p strategyEnginePlan) uniform() bool {
	used := p.used()
	for _, other := range used[1:] {
		if other.Choice != used[0].Choice {
			return false
		}
	}
	return true
}

func (p strategyEnginePlan) canDecideInGo() bool {
	return p.Engine != strategyEnginePython || p.Own.Engine == strategyEngineGo
}

func (p strategyEnginePlan) alwaysDecidesInGo() bool {
	return p.Engine == strategyEngineGo && p.Own.Engine == strategyEngineGo
}

func (p strategyEnginePlan) compares() bool {
	return p.Comparison == strategyEngineComparisonOn || p.Comparison == strategyEngineComparisonPartial
}

type strategyEngineView struct {
	Configured     string `json:"configured"`
	Running        string `json:"running,omitempty"`
	FallbackReason string `json:"fallback_reason,omitempty"`
	GoChecks       int64  `json:"go_checks"`
	GoErrors       int64  `json:"go_errors"`

	Comparison *engineComparisonView `json:"comparison,omitempty"`
}

type strategyEngineTracker struct {
	mu    sync.Mutex
	since time.Time
	views map[string]*strategyEngineView
	lots  map[string]string
}

var strategyEngineStatus = &strategyEngineTracker{}

func (t *strategyEngineTracker) update(id string, f func(v *strategyEngineView)) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.views == nil {
		t.views, t.since = map[string]*strategyEngineView{}, time.Now().UTC()
	}
	v := t.views[id]
	if v == nil {
		v = &strategyEngineView{}
		t.views[id] = v
	}
	f(v)
}

// observe records the engine of one check and reports whether the pair of engine and reason is new.
func (t *strategyEngineTracker) observe(id, configured, running, fallback string) (changed bool) {
	t.update(id, func(v *strategyEngineView) {
		changed = v.Configured != configured || v.Running != running || v.FallbackReason != fallback
		v.Configured, v.Running, v.FallbackReason = configured, running, fallback
	})
	return changed
}

func (t *strategyEngineTracker) known(id string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.views[id] != nil
}

func (t *strategyEngineTracker) observeLot(id string, lot hlLotLookup) (changed bool) {
	state := lot.state()
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.lots == nil {
		t.lots = map[string]string{}
	}
	previous, seen := t.lots[id]
	t.lots[id] = state
	return previous != state && (seen || !lot.Known)
}

func (t *strategyEngineTracker) checked(id string, failed bool) {
	t.update(id, func(v *strategyEngineView) {
		v.GoChecks++
		if failed {
			v.GoErrors++
		}
	})
}

// view joins the counts of a strategy with the engine that the current config selects. Running is empty until the first check after a change to go.
func (t *strategyEngineTracker) view(sc StrategyConfig) *strategyEngineView {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.viewLocked(sc)
}

func (t *strategyEngineTracker) viewLocked(sc StrategyConfig) *strategyEngineView {
	configured, v := strategyEngineMode(sc), t.views[sc.ID]
	comparison := strategyEngineShadows.view(sc.ID)
	if v == nil {
		if configured == strategyEnginePython && comparison == nil && !strategyEngineLive(sc) {
			return nil
		}
		v = &strategyEngineView{}
	}
	out := *v
	if out.Configured != configured {
		out.Configured, out.Running, out.FallbackReason = configured, "", ""
	}
	if configured != strategyEngineGo {
		out.Running = strategyEnginePython
	}
	out.Comparison = comparison
	return &out
}

type strategyEngineSummary struct {
	Since     time.Time      `json:"since,omitzero"`
	Running   map[string]int `json:"running"`
	Fallbacks int            `json:"fallbacks"`
	GoChecks  int64          `json:"go_checks"`
	GoErrors  int64          `json:"go_errors"`
	RegimeGo  int64          `json:"regime_go"`

	Shadow *strategyEngineShadowSummary `json:"shadow,omitempty"`
}

type strategyEngineShadowSummary struct {
	Strategies int   `json:"strategies"`
	Compared   int64 `json:"compared"`
	Differing  int64 `json:"differing"`
	Incomplete int64 `json:"incomplete"`
}

// strategyEngineRegimeID holds the counts of the shared regime bundles. A strategy ID never contains a space.
const strategyEngineRegimeID = "regime bundles"

// summary adds the counts of the configured strategies and of the regime bundles, because go replaces both outputs.
func (t *strategyEngineTracker) summary(strategies []StrategyConfig) *strategyEngineSummary {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := &strategyEngineSummary{Since: t.since, Running: map[string]int{}}
	add := func(v *strategyEngineView) {
		out.GoChecks += v.GoChecks
		out.GoErrors += v.GoErrors
	}
	for _, sc := range strategies {
		v := t.viewLocked(sc)
		if v == nil {
			continue
		}
		running := v.Running
		if running == "" {
			running = "not_checked_yet"
		}
		out.Running[running]++
		if v.FallbackReason != "" && v.Configured == strategyEngineGo {
			out.Fallbacks++
		}
		if v.Configured == strategyEngineShadow && v.Comparison != nil {
			if out.Shadow == nil {
				out.Shadow = &strategyEngineShadowSummary{}
			}
			out.Shadow.Strategies++
			for _, c := range []engineComparisonCounts{v.Comparison.engineComparisonCounts, v.Comparison.Regime} {
				out.Shadow.Compared += c.Compared
				out.Shadow.Differing += c.Differing
				out.Shadow.Incomplete += c.incomplete()
			}
		}
		add(v)
	}
	if v := t.views[strategyEngineRegimeID]; v != nil {
		out.RegimeGo = v.GoChecks
		add(v)
	}
	if len(out.Running) == 0 && out.GoChecks == 0 {
		return nil
	}
	return out
}

// observeStrategyEngine selects the engine of this check and logs a new engine or a new fallback reason once.
func observeStrategyEngine(sc StrategyConfig, rc *RegimeConfig, feed *marketFeedContext, logger *StrategyLogger) strategyEngineChoice {
	choice := strategyEngineSelect(sc, rc, feed)
	if choice.Configured == strategyEnginePython && !strategyEngineStatus.known(sc.ID) {
		return choice
	}
	if !strategyEngineStatus.observe(sc.ID, choice.Configured, choice.Engine, choice.Reason) || logger == nil {
		return choice
	}
	switch {
	case choice.shadow() && choice.Reason != "":
		logger.Warn("Strategy engine: shadow is configured and Python decides, but no comparison runs: %s", choice.Reason)
	case choice.shadow():
		logger.Info("Strategy engine: shadow - Python decides and the Go engine is compared in the background")
	case choice.Reason != "" && strategyEngineIsDefault(sc):
		logger.Info("Strategy engine: this check runs Python: %s", choice.Reason)
	case choice.Reason != "":
		logger.Warn("Strategy engine: %s is configured, but this check runs Python: %s", choice.Configured, choice.Reason)
	default:
		logger.Info("Strategy engine: %s", choice.Engine)
	}
	return choice
}

func observeStrategyEngineLot(sc StrategyConfig, lot hlLotLookup, logger *StrategyLogger) {
	if !strategyEngineLive(sc) || !strategyEngineStatus.observeLot(sc.ID, lot) || logger == nil {
		return
	}
	if lot.Known {
		logger.Info("Strategy engine: the lot size of %s is known again (szDecimals=%d), so the live minimum rule for partial closes applies", lot.Coin, lot.SzDecimals)
		return
	}
	logger.Warn("Strategy engine: the lot size of %s is unknown (%s), so a live partial close is not checked against the venue minimum", lot.Coin, lot.Reason)
}

// strategyEngineByConfig is strategyEnginePlanFor for a scheduler that runs this config and has a healthy market feed.
func strategyEngineByConfig(sc StrategyConfig, cfg *Config) strategyEnginePlan {
	feed := &marketFeedContext{}
	if cfg != nil && cfg.marketFeedDeadlineScheduled() {
		feed.Enabled, feed.Snapshot = true, &marketSnapshot{}
	}
	if feedScopedStrategy(sc) {
		feed.Requirements.Strategies = map[string]feedStrategyRequirement{sc.ID: {}}
	}
	return strategyEnginePlanFor(sc, regimeConfigOf(cfg), feed)
}

func strategyEngineNeedsLiveLots(cfg *Config) bool {
	for _, sc := range cfg.Strategies {
		if strategyEngineLive(sc) && strategyEngineByConfig(sc, cfg).canDecideInGo() {
			return true
		}
	}
	return false
}

var strategyEngineLotsNeeded atomic.Bool

func refreshStrategyEngineLots(cfg *Config) {
	needed := hlPaperNeedsLots(cfg) || strategyEngineNeedsLiveLots(cfg)
	strategyEngineLotsNeeded.Store(needed)
	if needed {
		hlLotMetadata.RefreshInBackground()
	}
}

func keepStrategyEngineLots(ctx context.Context, lots *hlLotMetadataCache, every time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if strategyEngineLotsNeeded.Load() {
				lots.RefreshInBackground()
			}
		}
	}
}

const (
	strategyEngineComparisonOff         = "off"
	strategyEngineComparisonOn          = "on"
	strategyEngineComparisonPartial     = "partial"
	strategyEngineComparisonUnsupported = "unsupported"
)

func (c strategyEngineChoice) comparison() string {
	switch {
	case c.Compare:
		return strategyEngineComparisonOn
	case c.shadow():
		return strategyEngineComparisonUnsupported
	}
	return strategyEngineComparisonOff
}

func (p strategyEnginePlan) describe() string {
	return p.text(strategyEngineChoice.describe)
}

func (p strategyEnginePlan) text(line func(strategyEngineChoice) string) string {
	used := p.used()
	if p.uniform() {
		return line(used[0].Choice)
	}
	lines := make([]string, len(used))
	for i, profile := range used {
		lines[i] = "regime profile " + profile.Name + ": " + line(profile.Choice)
	}
	return strings.Join(lines, "; ")
}

func (c strategyEngineChoice) describe() string {
	out := fmt.Sprintf("%s decides, comparison %s", c.Engine, c.comparison())
	if c.Reason != "" {
		out += ": " + c.Reason
	}
	return out
}

func strategyEngineSource(sc StrategyConfig) string {
	switch {
	case strategyEngineRobinhood(sc):
		return robinhoodNoEngineSetting
	case normalizeStrategyEngine(sc.StrategyEngine) != "":
		return "per-strategy"
	case sc.strategyEngineRoot != "":
		return "inherited from global"
	}
	return "default"
}

func formatStrategyEngineInspect(sc StrategyConfig, cfg *Config) string {
	if !strategyEngineEligible(sc) && !strategyEngineVenueReader(sc) {
		return ""
	}
	plan := strategyEngineByConfig(sc, cfg)
	line := fmt.Sprintf("%s (%s)", plan.Configured, strategyEngineSource(sc))
	if plan.uniform() && plan.Reason == "" && !plan.Own.shadow() {
		return line
	}
	return line + "; " + plan.text(strategyEngineChoice.inspect)
}

func (c strategyEngineChoice) inspect() string {
	switch {
	case c.shadow() && c.Reason != "":
		return "the check runs Python; no comparison runs: " + c.Reason
	case c.shadow():
		return "the check runs Python; the Go comparison is on"
	case c.Reason != "":
		return "the check runs Python: " + c.Reason
	}
	return "the check runs Go"
}

func strategyEngineStartupLine(cfg *Config) string {
	counts := map[string]map[string]int{}
	for _, sc := range cfg.Strategies {
		if !strategyEngineEligible(sc) && !strategyEngineVenueReader(sc) {
			continue
		}
		scope := string(portfolioScopeFor(sc))
		if counts[scope] == nil {
			counts[scope] = map[string]int{}
		}
		counts[scope][strategyEngineByConfig(sc, cfg).Engine]++
	}
	line := "[strategy-engine] checks:"
	for _, scope := range []PortfolioScope{ScopeLive, ScopePaper} {
		n := counts[string(scope)]
		line += fmt.Sprintf(" %s go=%d python=%d mixed=%d;", scope, n[strategyEngineGo], n[strategyEnginePython], n[strategyEngineMixed])
	}
	return strings.TrimSuffix(line, ";")
}

func strategyEngineSummaryTag(sc StrategyConfig, cfg *Config) string {
	if !strategyEngineEligible(sc) && !strategyEngineVenueReader(sc) {
		return ""
	}
	plan := strategyEngineByConfig(sc, cfg)
	if plan.Reason == "" {
		return "engine=" + plan.Engine
	}
	return fmt.Sprintf("engine=%s (%s)", plan.Engine, plan.Reason)
}

func strategyEngineInspectJSON(sc StrategyConfig, cfg *Config, out map[string]interface{}) {
	if !strategyEngineEligible(sc) && !strategyEngineVenueReader(sc) {
		return
	}
	plan := strategyEngineByConfig(sc, cfg)
	out["strategy_engine"] = plan.Configured
	out["strategy_engine_effective"] = plan.Engine
	out["strategy_engine_fallback_reason"] = plan.Reason
	out["strategy_engine_comparison"] = plan.Comparison
}
