package main

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"
)

const (
	strategyImprovementConfigKey = "strategy_improvement_analysis"

	strategyImprovementDefaultTimeoutS        = 600
	strategyImprovementMaxTimeoutS            = 900
	strategyImprovementDefaultMinClosedTrades = 30
	strategyImprovementMinMinClosedTrades     = 5
	strategyImprovementMaxMinClosedTrades     = 1000
	strategyImprovementDefaultMaxStrategies   = 25
	strategyImprovementMaxMaxStrategies       = 100
)

type StrategyImprovementAnalysisConfig struct {
	TimeoutS        *int    `json:"timeout_s,omitempty"`
	MinClosedTrades *int    `json:"min_closed_trades,omitempty"`
	MaxStrategies   *int    `json:"max_strategies,omitempty"`
	APIModel        *string `json:"api_model,omitempty"`
	APIEffort       *string `json:"api_effort,omitempty"`
}

func (c *StrategyImprovementAnalysisConfig) clone() *StrategyImprovementAnalysisConfig {
	if c == nil {
		return nil
	}
	out := &StrategyImprovementAnalysisConfig{}
	if c.TimeoutS != nil {
		v := *c.TimeoutS
		out.TimeoutS = &v
	}
	if c.MinClosedTrades != nil {
		v := *c.MinClosedTrades
		out.MinClosedTrades = &v
	}
	if c.MaxStrategies != nil {
		v := *c.MaxStrategies
		out.MaxStrategies = &v
	}
	if c.APIModel != nil {
		v := *c.APIModel
		out.APIModel = &v
	}
	if c.APIEffort != nil {
		v := *c.APIEffort
		out.APIEffort = &v
	}
	return out
}

type strategyImprovementSettings struct {
	TimeoutS        int    `json:"timeout_s"`
	MinClosedTrades int    `json:"min_closed_trades"`
	MaxStrategies   int    `json:"max_strategies"`
	APIModel        string `json:"api_model"`
	APIEffort       string `json:"api_effort"`
}

func (s strategyImprovementSettings) String() string {
	model := s.APIModel
	if model == "" {
		model = "(off)"
	}
	return fmt.Sprintf("{timeout_s:%d min_closed_trades:%d max_strategies:%d api_model:%s api_effort:%s}",
		s.TimeoutS, s.MinClosedTrades, s.MaxStrategies, model, s.APIEffort)
}

func (s strategyImprovementSettings) resolved() strategyImprovementSettings {
	if s.TimeoutS <= 0 {
		s.TimeoutS = strategyImprovementDefaultTimeoutS
	}
	if s.MinClosedTrades <= 0 {
		s.MinClosedTrades = strategyImprovementDefaultMinClosedTrades
	}
	if s.MaxStrategies <= 0 {
		s.MaxStrategies = strategyImprovementDefaultMaxStrategies
	}
	if s.APIEffort == "" {
		s.APIEffort = tradeFeedbackAPIDefaultEffort
	}
	return s
}

func (c *Config) strategyImprovementSettings() strategyImprovementSettings {
	var s strategyImprovementSettings
	if c != nil && c.StrategyImprovementAnalysis != nil {
		b := c.StrategyImprovementAnalysis
		if b.TimeoutS != nil {
			s.TimeoutS = *b.TimeoutS
		}
		if b.MinClosedTrades != nil {
			s.MinClosedTrades = *b.MinClosedTrades
		}
		if b.MaxStrategies != nil {
			s.MaxStrategies = *b.MaxStrategies
		}
		if b.APIModel != nil {
			s.APIModel = strings.TrimSpace(*b.APIModel)
		}
		if b.APIEffort != nil {
			s.APIEffort = strings.TrimSpace(*b.APIEffort)
		}
	}
	return s.resolved()
}

func strategyImprovementFieldBounds(key string) (int, int) {
	switch key {
	case "timeout_s":
		return 1, strategyImprovementMaxTimeoutS
	case "min_closed_trades":
		return strategyImprovementMinMinClosedTrades, strategyImprovementMaxMinClosedTrades
	case "max_strategies":
		return 1, strategyImprovementMaxMaxStrategies
	}
	return 0, 0
}

func validateStrategyImprovementAnalysisJSON(rawData []byte) []string {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(rawData, &root); err != nil {
		return nil
	}
	raw, ok := root[strategyImprovementConfigKey]
	if !ok {
		return nil
	}
	if strings.TrimSpace(string(raw)) == "null" {
		return []string{strategyImprovementConfigKey + ": must be an object; omit the block to use the defaults"}
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return []string{strategyImprovementConfigKey + ": must be an object"}
	}
	known := knownJSONKeys(reflect.TypeOf(StrategyImprovementAnalysisConfig{}))
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var errs []string
	for _, k := range keys {
		if !known[k] {
			errs = append(errs, fmt.Sprintf("%s: unknown field %q", strategyImprovementConfigKey, k))
			continue
		}
		text := strings.TrimSpace(string(obj[k]))
		if k == "api_model" || k == "api_effort" {
			var v string
			if text == "null" || json.Unmarshal(obj[k], &v) != nil {
				errs = append(errs, fmt.Sprintf("%s.%s: must be a string, got %s", strategyImprovementConfigKey, k, text))
				continue
			}
			if k == "api_model" && !tradeFeedbackAPIModelRE.MatchString(v) {
				errs = append(errs, fmt.Sprintf("%s.api_model: must be a model id of 1 to %d letters, digits, '.', '_', ':' or '-' (for example %s), got %q",
					strategyImprovementConfigKey, tradeFeedbackAPIModelLabelLimit, tradeFeedbackAPIRecommendedModel, v))
			}
			if k == "api_effort" && !tradeFeedbackAPIEffortSupported(v) {
				errs = append(errs, fmt.Sprintf("%s.api_effort: must be one of %s, got %q", strategyImprovementConfigKey, strings.Join(tradeFeedbackAPIEfforts, ", "), v))
			}
			continue
		}
		lo, hi := strategyImprovementFieldBounds(k)
		n, err := strconv.ParseInt(text, 10, 64)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s.%s: must be a whole number from %d to %d, got %s", strategyImprovementConfigKey, k, lo, hi, text))
			continue
		}
		if n < int64(lo) || n > int64(hi) {
			errs = append(errs, fmt.Sprintf("%s.%s: must be from %d to %d, got %d", strategyImprovementConfigKey, k, lo, hi, n))
		}
	}
	return errs
}

func strategyImprovementUnavailableReason(s strategyImprovementSettings) string {
	switch {
	case s.APIModel == "":
		return fmt.Sprintf("set %s.api_model (for example %q) to turn on the Anthropic API provider", strategyImprovementConfigKey, tradeFeedbackAPIRecommendedModel)
	case !tradeFeedbackAPIModelRE.MatchString(s.APIModel):
		return fmt.Sprintf("%s.api_model is not a supported model id", strategyImprovementConfigKey)
	case !tradeFeedbackAPIEffortSupported(s.APIEffort):
		return fmt.Sprintf("%s.api_effort must be one of %s", strategyImprovementConfigKey, strings.Join(tradeFeedbackAPIEfforts, ", "))
	}
	return paidAnalysisKeyReason()
}

func (ss *StatusServer) currentImprovementSettings() strategyImprovementSettings {
	settings, _ := ss.currentImprovementConfig()
	return settings
}

func (ss *StatusServer) currentImprovementConfig() (settings strategyImprovementSettings, engine string) {
	ss.strategiesMu.RLock()
	defer ss.strategiesMu.RUnlock()
	engine, _ = ss.modelCalls.engineWithoutVenue()
	return ss.improvementSettings.resolved(), engine
}
