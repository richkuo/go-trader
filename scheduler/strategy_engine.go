package main

import (
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	"trading-scheduler/strategyengine"
)

const (
	strategyEnginePython = "python"
	strategyEngineShadow = "shadow"
	strategyEngineGo     = "go"
)

func normalizeStrategyEngine(raw string) string { return strings.ToLower(strings.TrimSpace(raw)) }

func validStrategyEngine(raw string) bool {
	switch normalizeStrategyEngine(raw) {
	case "", strategyEnginePython, strategyEngineShadow, strategyEngineGo:
		return true
	}
	return false
}

func strategyEngineApplies(sc StrategyConfig) bool {
	return sc.Platform == "hyperliquid" && (sc.Type == "perps" || sc.Type == "manual") && portfolioScopeFor(sc) == ScopePaper
}

// strategyEngineMode is the configured engine, Go when the config names none. The root value and this default reach Hyperliquid paper checks
// only, so a live check always runs Python.
func strategyEngineMode(sc StrategyConfig) string {
	if !strategyEngineApplies(sc) {
		return strategyEnginePython
	}
	if mode := normalizeStrategyEngine(sc.StrategyEngine); mode != "" {
		return mode
	}
	if sc.strategyEngineRoot != "" {
		return sc.strategyEngineRoot
	}
	return strategyEngineGo
}

func strategyEngineIsDefault(sc StrategyConfig) bool {
	return normalizeStrategyEngine(sc.StrategyEngine) == "" && sc.strategyEngineRoot == ""
}

func strategyEngineConfigErrors(cfg *Config) []string {
	const want = `must be "python", "shadow" or "go"`
	var errs []string
	if !validStrategyEngine(cfg.StrategyEngine) {
		errs = append(errs, fmt.Sprintf("strategy_engine %s, got %q", want, cfg.StrategyEngine))
	}
	for _, sc := range cfg.Strategies {
		mode := normalizeStrategyEngine(sc.StrategyEngine)
		switch {
		case !validStrategyEngine(mode):
			errs = append(errs, fmt.Sprintf("strategy[%s].strategy_engine %s, got %q", sc.ID, want, sc.StrategyEngine))
		case mode == "" || mode == strategyEnginePython || strategyEngineApplies(sc):
		case portfolioScopeFor(sc) == ScopeLive:
			errs = append(errs, fmt.Sprintf("strategy[%s].strategy_engine %q is for paper strategies only: a live check runs Python, because its result can send an order", sc.ID, mode))
		default:
			errs = append(errs, fmt.Sprintf("strategy[%s].strategy_engine %q is for Hyperliquid perps and manual paper strategies only (got platform=%s type=%s)", sc.ID, mode, sc.Platform, sc.Type))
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
func acceptedByEngine(name string, params map[string]interface{}, candles int) error {
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}
	key := fmt.Sprintf("%s %d %s", name, candles, raw)
	if cached, ok := engineParamChecks.Load(key); ok {
		err, _ := cached.(error)
		return err
	}
	err = strategyengine.AcceptsParams(name, "futures", params, candles)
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
	explicitPaper := strategyEngineExplicitPaper(sc.Args)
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
		resolved, err := strategyengine.ResolveParams(name, "futures", params)
		if err != nil {
			return fmt.Sprintf("%s strategy %v", role, err)
		}
		if err := acceptedByEngine(name, params, candles); err != nil {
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

// strategyEngineRuns is the engine that decides this check now, and the reason when a Go check falls back to Python.
func strategyEngineRuns(sc StrategyConfig, rc *RegimeConfig, feed *marketFeedContext) (mode, fallback string) {
	mode = strategyEngineMode(sc)
	if mode == strategyEnginePython {
		return mode, ""
	}
	if why := strategyEngineUnsupported(sc, rc, feed); why != "" {
		return strategyEnginePython, why
	}
	return mode, ""
}

type strategyEngineDifference struct {
	At     time.Time `json:"at"`
	Bar    string    `json:"bar"`
	Field  string    `json:"field"`
	Python string    `json:"python"`
	Go     string    `json:"go"`
}

type strategyEngineView struct {
	Configured     string                    `json:"configured"`
	Running        string                    `json:"running,omitempty"`
	FallbackReason string                    `json:"fallback_reason,omitempty"`
	GoChecks       int64                     `json:"go_checks"`
	GoErrors       int64                     `json:"go_errors"`
	Compared       int64                     `json:"compared"`
	Differences    int64                     `json:"differences"`
	LastDifference *strategyEngineDifference `json:"last_difference,omitempty"`
}

type strategyEngineTracker struct {
	mu    sync.Mutex
	since time.Time
	views map[string]*strategyEngineView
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

func (t *strategyEngineTracker) checked(id string, failed bool) {
	t.update(id, func(v *strategyEngineView) {
		v.GoChecks++
		if failed {
			v.GoErrors++
		}
	})
}

func (t *strategyEngineTracker) compared(id string, diffs []strategyEngineDifference) {
	t.update(id, func(v *strategyEngineView) {
		v.Compared++
		if len(diffs) > 0 {
			v.Differences++
			last := diffs[0]
			v.LastDifference = &last
		}
	})
}

// view joins the counts of a strategy with the engine that the current config selects. Running is empty until the first check after a change.
func (t *strategyEngineTracker) view(sc StrategyConfig) *strategyEngineView {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.viewLocked(sc)
}

func (t *strategyEngineTracker) viewLocked(sc StrategyConfig) *strategyEngineView {
	configured, v := strategyEngineMode(sc), t.views[sc.ID]
	if v == nil {
		if configured == strategyEnginePython {
			return nil
		}
		return &strategyEngineView{Configured: configured}
	}
	out := *v
	if out.Configured != configured {
		out.Configured, out.Running, out.FallbackReason = configured, "", ""
	}
	if configured == strategyEnginePython {
		out.Running = strategyEnginePython
	}
	return &out
}

type strategyEngineSummary struct {
	Since             time.Time      `json:"since,omitzero"`
	Running           map[string]int `json:"running"`
	Fallbacks         int            `json:"fallbacks"`
	GoChecks          int64          `json:"go_checks"`
	GoErrors          int64          `json:"go_errors"`
	Compared          int64          `json:"compared"`
	Differences       int64          `json:"differences"`
	Different         []string       `json:"with_differences,omitempty"`
	RegimeGo          int64          `json:"regime_go"`
	RegimeCompared    int64          `json:"regime_compared"`
	RegimeDifferences int64          `json:"regime_differences"`
}

// strategyEngineRegimeID holds the counts of the shared regime bundles. A strategy ID never contains a space.
const strategyEngineRegimeID = "regime bundles"

// summary adds the counts of the configured strategies and of the regime bundles, because go replaces both outputs.
func (t *strategyEngineTracker) summary(strategies []StrategyConfig) *strategyEngineSummary {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := &strategyEngineSummary{Since: t.since, Running: map[string]int{}}
	add := func(id string, v *strategyEngineView) {
		out.GoChecks += v.GoChecks
		out.GoErrors += v.GoErrors
		out.Compared += v.Compared
		out.Differences += v.Differences
		if v.Differences > 0 {
			out.Different = append(out.Different, id)
		}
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
		if v.FallbackReason != "" {
			out.Fallbacks++
		}
		add(sc.ID, v)
	}
	if v := t.views[strategyEngineRegimeID]; v != nil {
		out.RegimeGo, out.RegimeCompared, out.RegimeDifferences = v.GoChecks, v.Compared, v.Differences
		add(strategyEngineRegimeID, v)
	}
	if len(out.Running) == 0 && out.GoChecks == 0 {
		return nil
	}
	sort.Strings(out.Different)
	return out
}

const strategyEngineTolerance = 1e-9

func strategyEngineSameNumber(a, b float64) bool {
	return a == b || math.Abs(a-b) <= strategyEngineTolerance*math.Max(math.Abs(a), math.Abs(b))
}

// observeStrategyEngine returns the engine of this check and logs a new engine or a new fallback reason once.
func observeStrategyEngine(sc StrategyConfig, rc *RegimeConfig, feed *marketFeedContext, logger *StrategyLogger) string {
	configured := strategyEngineMode(sc)
	if configured == strategyEnginePython {
		return configured
	}
	running, fallback := strategyEngineRuns(sc, rc, feed)
	if strategyEngineStatus.observe(sc.ID, configured, running, fallback) && logger != nil {
		if fallback != "" && strategyEngineIsDefault(sc) {
			logger.Info("Strategy engine: this check runs Python: %s", fallback)
		} else if fallback != "" {
			logger.Warn("Strategy engine: %s is configured, but this check runs Python: %s", configured, fallback)
		} else {
			logger.Info("Strategy engine: %s", running)
		}
	}
	return running
}

// strategyEngineByConfig is strategyEngineRuns for a scheduler that runs this config and has a healthy market feed.
func strategyEngineByConfig(sc StrategyConfig, cfg *Config) (mode, fallback string) {
	feed := &marketFeedContext{}
	if cfg != nil && cfg.marketFeedDeadlineScheduled() {
		feed.Enabled, feed.Snapshot = true, &marketSnapshot{}
	}
	if feedScopedStrategy(sc) {
		feed.Requirements.Strategies = map[string]feedStrategyRequirement{sc.ID: {}}
	}
	return strategyEngineRuns(sc, regimeConfigOf(cfg), feed)
}

func formatStrategyEngineInspect(sc StrategyConfig, cfg *Config) string {
	mode := strategyEngineMode(sc)
	if mode == strategyEnginePython {
		return ""
	}
	source := "inherited from global"
	if strategyEngineIsDefault(sc) {
		source = "default"
	} else if normalizeStrategyEngine(sc.StrategyEngine) != "" {
		source = "per-strategy"
	}
	line := fmt.Sprintf("%s (%s)", mode, source)
	if _, why := strategyEngineByConfig(sc, cfg); why != "" {
		return line + "; the check runs Python: " + why
	}
	return line
}

func strategyEngineNumberText(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	if len(raw) > 200 {
		raw = append(raw[:200:200], "..."...)
	}
	return string(raw)
}

// strategyEngineFieldDifferences lists the fields where two JSON values differ. A number may differ in its last digits only.
func strategyEngineFieldDifferences(path string, python, engine any, add func(field string, python, engine any)) {
	switch p := python.(type) {
	case map[string]any:
		if g, ok := engine.(map[string]any); ok {
			keys := make(map[string]bool, len(p))
			for k := range p {
				keys[k] = true
			}
			for k := range g {
				keys[k] = true
			}
			for _, k := range sortedStringKeys(keys) {
				strategyEngineFieldDifferences(strings.TrimPrefix(path+"."+k, "."), p[k], g[k], add)
			}
			return
		}
	case []any:
		if g, ok := engine.([]any); ok && len(g) == len(p) {
			for i := range p {
				strategyEngineFieldDifferences(fmt.Sprintf("%s[%d]", path, i), p[i], g[i], add)
			}
			return
		}
	case float64:
		if g, ok := engine.(float64); ok && strategyEngineSameNumber(p, g) {
			return
		}
	}
	if !reflect.DeepEqual(python, engine) {
		add(path, python, engine)
	}
}

func strategyEngineDocument(v any) (map[string]any, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	err = json.Unmarshal(raw, &out)
	delete(out, "timestamp")
	return out, err
}

func strategyEngineDifferences(bar string, python, engine any) []strategyEngineDifference {
	var out []strategyEngineDifference
	add := func(field string, p, g any) {
		out = append(out, strategyEngineDifference{At: time.Now().UTC(), Bar: bar, Field: field, Python: strategyEngineNumberText(p), Go: strategyEngineNumberText(g)})
	}
	p, perr := strategyEngineDocument(python)
	g, gerr := strategyEngineDocument(engine)
	if perr != nil || gerr != nil {
		add("result", fmt.Sprint(perr), fmt.Sprint(gerr))
		return out
	}
	strategyEngineFieldDifferences("", p, g, add)
	return out
}

func logStrategyEngineDifferences(id string, diffs []strategyEngineDifference, warn func(format string, args ...any)) {
	const shown = 10
	for i, d := range diffs {
		if i == shown {
			warn("[engine-shadow] %s bar=%s and %d more fields differ", id, d.Bar, len(diffs)-shown)
			return
		}
		warn("[engine-shadow] %s bar=%s field=%s python=%s go=%s", id, d.Bar, d.Field, d.Python, d.Go)
	}
}

// compareStrategyEngineCheck runs the Go engine beside a finished Python check. It reads the same sealed inputs and changes nothing.
func compareStrategyEngineCheck(sc StrategyConfig, posCtx PositionCtx, rc *RegimeConfig, atrMethod string, mark float64, side regimeSideResolution, feed *marketFeedContext, python *HyperliquidResult, pythonErr string, logger *StrategyLogger) {
	engine, _, err := runStrategyEngineCheck(sc, posCtx, rc, atrMethod, mark, side, feed)
	strategyEngineStatus.checked(sc.ID, err != nil)
	bar := strategyEngineBar(sc, feed)
	var diffs []strategyEngineDifference
	switch {
	case (err != nil) != (pythonErr != "" || python == nil):
		text := ""
		if err != nil {
			text = err.Error()
		}
		diffs = []strategyEngineDifference{{At: time.Now().UTC(), Bar: bar, Field: "error", Python: pythonErr, Go: text}}
	case err == nil:
		diffs = strategyEngineDifferences(bar, python, engine)
	}
	strategyEngineStatus.compared(sc.ID, diffs)
	if logger != nil {
		logStrategyEngineDifferences(sc.ID, diffs, logger.Warn)
	}
}

func strategyEngineBar(sc StrategyConfig, feed *marketFeedContext) string {
	entry, _ := feed.entryFor(sc.ID)
	if feed.Snapshot != nil {
		if key := feed.Snapshot.keys[entry.Signal]; key != nil && len(key.Bars) > 0 {
			return entry.Signal.PayloadID() + "@" + time.UnixMilli(key.Bars[len(key.Bars)-1].OpenMs).UTC().Format(time.RFC3339)
		}
	}
	return entry.Signal.PayloadID()
}
