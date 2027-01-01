package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
)

const (
	diMomentumCalcVersion = "di_momentum.v1"
	diMomentumMinRows     = 15
	diMomentumMinPeriod   = 2
)

type DIMomentumAlertConfig struct {
	Enabled  bool                `json:"enabled"`
	Profiles []DIMomentumProfile `json:"profiles,omitempty"`
}

type DIMomentumProfile struct {
	Name         string   `json:"name"`
	Timeframe    string   `json:"timeframe"`
	Period       int      `json:"period"`
	ADXThreshold *float64 `json:"adx_threshold,omitempty"`
}

const diMomentumReachConfigKey = "di_momentum_reach"

type DIMomentumReachConfig struct {
	ArtifactPath string `json:"artifact_path"`
}

func (c *Config) diMomentumReachArtifactPath() string {
	if c == nil || c.DIMomentumReach == nil {
		return ""
	}
	return c.DIMomentumReach.ArtifactPath
}

func (c *DIMomentumReachConfig) describe() string {
	if c == nil {
		return "off"
	}
	return fmt.Sprintf("artifact_path=%q", c.ArtifactPath)
}

func validateDIMomentumReachJSON(rawData []byte) []string {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(rawData, &root); err != nil {
		return nil
	}
	raw, ok := root[diMomentumReachConfigKey]
	if !ok {
		return nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return []string{diMomentumReachConfigKey + ": must be an object; omit the block to show no historical reach"}
	}
	known := knownJSONKeys(reflect.TypeOf(DIMomentumReachConfig{}))
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var errs []string
	for _, k := range keys {
		if !known[k] {
			errs = append(errs, fmt.Sprintf("%s: unknown field %q", diMomentumReachConfigKey, k))
		}
	}
	pathRaw, ok := obj["artifact_path"]
	if !ok {
		return append(errs, diMomentumReachConfigKey+".artifact_path is required")
	}
	var path string
	if err := json.Unmarshal(pathRaw, &path); err != nil {
		return append(errs, diMomentumReachConfigKey+".artifact_path must be a string")
	}
	if path == "" || !filepath.IsAbs(path) || filepath.Clean(path) != path {
		errs = append(errs, fmt.Sprintf("%s.artifact_path must be a clean absolute path, got %q", diMomentumReachConfigKey, path))
	}
	return errs
}

const (
	diMomentumOutcomeConfigKey  = "di_momentum_outcome"
	diMomentumOutcomeMaxHorizon = 10000
)

type DIMomentumOutcomeConfig struct {
	HorizonBars   int     `json:"horizon_bars"`
	PullbackATR   float64 `json:"pullback_atr"`
	RetentionDays int     `json:"retention_days"`
}

func (c *Config) diMomentumOutcomePolicy() *DIMomentumOutcomeConfig {
	if c == nil || c.DIMomentumOutcome == nil {
		return nil
	}
	cp := *c.DIMomentumOutcome
	return &cp
}

func (c *DIMomentumOutcomeConfig) describe() string {
	if c == nil {
		return "off"
	}
	return fmt.Sprintf("horizon_bars=%d pullback_atr=%s retention_days=%d", c.HorizonBars, strconv.FormatFloat(c.PullbackATR, 'g', -1, 64), c.RetentionDays)
}

func validateDIMomentumOutcomeJSON(rawData []byte) []string {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(rawData, &root); err != nil {
		return nil
	}
	raw, ok := root[diMomentumOutcomeConfigKey]
	if !ok {
		return nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return []string{diMomentumOutcomeConfigKey + ": must be an object; omit the block to record no outcomes"}
	}
	known := knownJSONKeys(reflect.TypeOf(DIMomentumOutcomeConfig{}))
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var errs []string
	for _, k := range keys {
		if !known[k] {
			errs = append(errs, fmt.Sprintf("%s: unknown field %q", diMomentumOutcomeConfigKey, k))
		}
	}
	whole := func(name string, lo, hi int64) {
		v, ok := obj[name]
		if !ok {
			errs = append(errs, fmt.Sprintf("%s.%s is required", diMomentumOutcomeConfigKey, name))
			return
		}
		var n json.Number
		dec := json.NewDecoder(strings.NewReader(string(v)))
		dec.UseNumber()
		if err := dec.Decode(&n); err != nil {
			errs = append(errs, fmt.Sprintf("%s.%s must be an integer", diMomentumOutcomeConfigKey, name))
			return
		}
		i, err := strconv.ParseInt(n.String(), 10, 64)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s.%s must be an integer, got %s", diMomentumOutcomeConfigKey, name, n.String()))
			return
		}
		if i < lo || (hi > 0 && i > hi) {
			if hi > 0 {
				errs = append(errs, fmt.Sprintf("%s.%s must be in [%d, %d], got %d", diMomentumOutcomeConfigKey, name, lo, hi, i))
			} else {
				errs = append(errs, fmt.Sprintf("%s.%s must be at least %d, got %d", diMomentumOutcomeConfigKey, name, lo, i))
			}
		}
	}
	whole("horizon_bars", 1, diMomentumOutcomeMaxHorizon)
	whole("retention_days", 1, 36500)
	if v, ok := obj["pullback_atr"]; !ok {
		errs = append(errs, diMomentumOutcomeConfigKey+".pullback_atr is required")
	} else {
		var f float64
		if err := json.Unmarshal(v, &f); err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f <= 0 {
			errs = append(errs, fmt.Sprintf("%s.pullback_atr must be a finite positive number, got %s", diMomentumOutcomeConfigKey, strings.TrimSpace(string(v))))
		}
	}
	return errs
}

func diMomentumRequiredRows(period int) int {
	n := 2*period + 1
	if n < diMomentumMinRows {
		return diMomentumMinRows
	}
	return n
}

func (p DIMomentumProfile) threshold() float64 {
	if p.ADXThreshold == nil {
		return math.NaN()
	}
	return *p.ADXThreshold
}

func (p DIMomentumProfile) digest() string {
	doc := struct {
		Name      string `json:"name"`
		Timeframe string `json:"timeframe"`
		Period    int    `json:"period"`
		Threshold string `json:"adx_threshold"`
		Calc      string `json:"calc_version"`
	}{p.Name, p.Timeframe, p.Period, strconv.FormatFloat(p.threshold(), 'g', -1, 64), diMomentumCalcVersion}
	raw, _ := json.Marshal(doc)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func diMomentumEnabled(sc StrategyConfig) bool {
	return sc.DIMomentumAlert != nil && sc.DIMomentumAlert.Enabled && len(sc.DIMomentumAlert.Profiles) > 0
}

func diMomentumPlatform(sc StrategyConfig) bool {
	return sc.Platform == "hyperliquid" && (sc.Type == "perps" || sc.Type == "manual")
}

func anyStrategyUsesDIMomentum(cfg *Config) bool {
	if cfg == nil {
		return false
	}
	for _, sc := range cfg.Strategies {
		if diMomentumEnabled(sc) {
			return true
		}
	}
	return false
}

func cloneDIMomentumAlertConfig(c *DIMomentumAlertConfig) *DIMomentumAlertConfig {
	if c == nil {
		return nil
	}
	out := &DIMomentumAlertConfig{Enabled: c.Enabled}
	if c.Profiles != nil {
		out.Profiles = make([]DIMomentumProfile, len(c.Profiles))
		for i, p := range c.Profiles {
			out.Profiles[i] = p
			out.Profiles[i].ADXThreshold = cloneFloatPtr(p.ADXThreshold)
		}
	}
	return out
}

func formatDIMomentumForLog(c *DIMomentumAlertConfig) string {
	if c == nil {
		return "(unset)"
	}
	parts := make([]string, 0, len(c.Profiles))
	for _, p := range c.Profiles {
		parts = append(parts, fmt.Sprintf("%s(%s,p=%d,adx>%s)", p.Name, p.Timeframe, p.Period, strconv.FormatFloat(p.threshold(), 'g', -1, 64)))
	}
	state := "disabled"
	if c.Enabled {
		state = "enabled"
	}
	return fmt.Sprintf("%s [%s]", state, strings.Join(parts, " "))
}

func knownDIMomentumAlertKeys() map[string]bool {
	return knownJSONKeys(reflect.TypeOf(DIMomentumAlertConfig{}))
}

func knownDIMomentumProfileKeys() map[string]bool {
	return knownJSONKeys(reflect.TypeOf(DIMomentumProfile{}))
}

func diMomentumRawKeyErrors(entry map[string]json.RawMessage, prefix string) []string {
	errs := nestedObjectUnknownKeyErrors(entry, "di_momentum_alert", knownDIMomentumAlertKeys(), prefix)
	raw, ok := entry["di_momentum_alert"]
	if !ok {
		return errs
	}
	var block struct {
		Profiles []json.RawMessage `json:"profiles"`
	}
	if err := json.Unmarshal(raw, &block); err != nil {
		return errs
	}
	known := knownDIMomentumProfileKeys()
	for i, p := range block.Profiles {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(p, &obj); err != nil || obj == nil {
			errs = append(errs, fmt.Sprintf("%s: di_momentum_alert.profiles[%d] must be an object", prefix, i))
			continue
		}
		keys := make([]string, 0, len(obj))
		for k := range obj {
			if !known[k] {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		for _, k := range keys {
			errs = append(errs, fmt.Sprintf("%s: unknown field %q in di_momentum_alert.profiles[%d]", prefix, k, i))
		}
	}
	return errs
}

func diMomentumEligibilityError(cfg *Config, sc StrategyConfig) string {
	switch {
	case !diMomentumPlatform(sc):
		return fmt.Sprintf("only Hyperliquid perps or manual strategies are supported, got type %q platform %q", sc.Type, sc.Platform)
	case strings.TrimSpace(sc.Script) != hyperliquidCheckScript:
		return fmt.Sprintf("only strategies evaluated by %s are supported, got script %q", hyperliquidCheckScript, sc.Script)
	case quoteOwnedStrategy(sc):
		return "a quote owner is not supported"
	}
	switch mode := cfg.marketFeedMode(); mode {
	case marketFeedWebsocket, marketFeedShared:
	default:
		return fmt.Sprintf("market_feed must be %q or %q, got %q", marketFeedWebsocket, marketFeedShared, mode)
	}
	symbol, _ := strategyArgSymbolTimeframe(sc.Args)
	if sc.Type == "perps" && symbol != "" {
		if configured := strings.TrimSpace(sc.Symbol); configured != "" && configured != symbol {
			return fmt.Sprintf("symbol %q differs from the args coin %q", configured, symbol)
		}
	}
	if strings.TrimSpace(symbol) == "" {
		return "the strategy has no symbol argument"
	}
	if sc.Type == "manual" && symbol != sc.Symbol {
		return fmt.Sprintf("a manual strategy's feed symbol %q (args) must equal its position symbol %q, so the warning reads candles of the asset it holds", symbol, sc.Symbol)
	}
	return ""
}

func validateDIMomentumProfile(sc StrategyConfig, p DIMomentumProfile, label string) []string {
	var errs []string
	if !closedBarIntervalSupported(sc, p.Timeframe) {
		errs = append(errs, fmt.Sprintf("%s.timeframe %q is not a supported closed-candle interval", label, p.Timeframe))
	}
	if p.Period < diMomentumMinPeriod {
		errs = append(errs, fmt.Sprintf("%s.period must be at least %d, got %d", label, diMomentumMinPeriod, p.Period))
	} else if closedBarIntervalSupported(sc, p.Timeframe) {
		if err := regimeSpanFrameCapacityError("candle", p.Timeframe, diMomentumRequiredRows(p.Period)+1); err != nil {
			errs = append(errs, fmt.Sprintf("%s.period %d is above the supported candle capacity: %v", label, p.Period, err))
		}
	}
	switch {
	case p.ADXThreshold == nil:
		errs = append(errs, fmt.Sprintf("%s.adx_threshold is required", label))
	case math.IsNaN(*p.ADXThreshold) || math.IsInf(*p.ADXThreshold, 0):
		errs = append(errs, fmt.Sprintf("%s.adx_threshold must be finite", label))
	case *p.ADXThreshold < 0 || *p.ADXThreshold > 100:
		errs = append(errs, fmt.Sprintf("%s.adx_threshold must be in [0, 100], got %g", label, *p.ADXThreshold))
	}
	return errs
}

func validateDIMomentumAlertConfigs(cfg *Config) []string {
	if cfg == nil {
		return nil
	}
	var errs []string
	for _, sc := range cfg.Strategies {
		block := sc.DIMomentumAlert
		if block == nil {
			continue
		}
		prefix := fmt.Sprintf("strategy[%s]: di_momentum_alert", sc.ID)
		if block.Enabled && len(block.Profiles) == 0 {
			errs = append(errs, prefix+": enabled needs at least one profile")
		}
		seen := make(map[string]bool, len(block.Profiles))
		for i, p := range block.Profiles {
			name := strings.TrimSpace(p.Name)
			label := fmt.Sprintf("%s.profiles[%d]", prefix, i)
			if name != "" {
				label = fmt.Sprintf("%s.profiles[%s]", prefix, name)
			}
			switch {
			case name == "":
				errs = append(errs, fmt.Sprintf("%s.profiles[%d].name must not be blank", prefix, i))
			case name != p.Name:
				errs = append(errs, fmt.Sprintf("%s.name %q has leading or trailing spaces", label, p.Name))
			case seen[name]:
				errs = append(errs, fmt.Sprintf("%s: duplicate profile name %q", prefix, name))
			}
			seen[name] = true
			errs = append(errs, validateDIMomentumProfile(sc, p, label)...)
		}
		if block.Enabled {
			if why := diMomentumEligibilityError(cfg, sc); why != "" {
				errs = append(errs, prefix+": "+why)
			}
		}
	}
	sort.Strings(errs)
	return errs
}
