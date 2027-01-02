package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"
)

const (
	tradeFeedbackAPIKeyEnv           = "ANTHROPIC_API_KEY"
	tradeFeedbackAPIDefaultEffort    = "high"
	tradeFeedbackAPIRecommendedModel = "claude-opus-5-5"
	tradeFeedbackAPIStdoutLimit      = 4 << 20
	tradeFeedbackAPIStderrLimit      = 64 << 10
	tradeFeedbackAPIValidatorReserve = 30 * time.Second
	tradeFeedbackAPIModelLabelLimit  = 128
)

var (
	tradeFeedbackAPIEfforts = []string{"low", "medium", "high", "xhigh", "max"}
	tradeFeedbackAPIModelRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)

	tradeFeedbackAPIURLOverride string
)

type tradeFeedbackAPISettings struct {
	Model  string `json:"api_model"`
	Effort string `json:"api_effort"`
}

func (s tradeFeedbackAPISettings) String() string {
	model := s.Model
	if model == "" {
		model = "(off)"
	}
	return fmt.Sprintf("{api_model:%s api_effort:%s}", model, s.Effort)
}

func tradeFeedbackAPIEffortSupported(effort string) bool {
	for _, e := range tradeFeedbackAPIEfforts {
		if e == effort {
			return true
		}
	}
	return false
}

func (c *Config) tradeFeedbackAPISettings() tradeFeedbackAPISettings {
	s := tradeFeedbackAPISettings{Effort: tradeFeedbackAPIDefaultEffort}
	if c == nil || c.TradeFeedbackAnalysis == nil {
		return s
	}
	if c.TradeFeedbackAnalysis.APIModel != nil {
		s.Model = strings.TrimSpace(*c.TradeFeedbackAnalysis.APIModel)
	}
	if c.TradeFeedbackAnalysis.APIEffort != nil {
		s.Effort = strings.TrimSpace(*c.TradeFeedbackAnalysis.APIEffort)
	}
	return s
}

func validateTradeFeedbackAPIField(key string, raw json.RawMessage) string {
	var v string
	if err := json.Unmarshal(raw, &v); err != nil || strings.TrimSpace(string(raw)) == "null" {
		return fmt.Sprintf("%s.%s: must be a string, got %s", tradeFeedbackAnalysisConfigKey, key, strings.TrimSpace(string(raw)))
	}
	switch key {
	case "api_model":
		if !tradeFeedbackAPIModelRE.MatchString(v) {
			return fmt.Sprintf("%s.api_model: must be a model id of 1 to %d letters, digits, '.', '_', ':' or '-' (for example %s), got %q",
				tradeFeedbackAnalysisConfigKey, tradeFeedbackAPIModelLabelLimit, tradeFeedbackAPIRecommendedModel, v)
		}
	case "api_effort":
		if !tradeFeedbackAPIEffortSupported(v) {
			return fmt.Sprintf("%s.api_effort: must be one of %s, got %q", tradeFeedbackAnalysisConfigKey, strings.Join(tradeFeedbackAPIEfforts, ", "), v)
		}
	}
	return ""
}

func (ss *StatusServer) currentFeedbackAnalysisConfig() (tradeFeedbackAnalysisSettings, tradeFeedbackAPISettings, modelCallsSelection) {
	ss.strategiesMu.RLock()
	defer ss.strategiesMu.RUnlock()
	api := ss.feedbackAnalysisAPI
	if api.Effort == "" {
		api.Effort = tradeFeedbackAPIDefaultEffort
	}
	return ss.feedbackAnalysisSettings.resolved(), api, ss.modelCalls
}

func tradeFeedbackAPIUnavailableReason(s tradeFeedbackAPISettings) string {
	switch {
	case s.Model == "":
		return fmt.Sprintf("set %s.api_model (for example %q) to turn on the Anthropic API provider", tradeFeedbackAnalysisConfigKey, tradeFeedbackAPIRecommendedModel)
	case !tradeFeedbackAPIModelRE.MatchString(s.Model):
		return fmt.Sprintf("%s.api_model is not a supported model id", tradeFeedbackAnalysisConfigKey)
	case !tradeFeedbackAPIEffortSupported(s.Effort):
		return fmt.Sprintf("%s.api_effort must be one of %s", tradeFeedbackAnalysisConfigKey, strings.Join(tradeFeedbackAPIEfforts, ", "))
	}
	return paidAnalysisKeyReason()
}

type tradeFeedbackAPIAdapter struct {
	ss *StatusServer
}

func (a *tradeFeedbackAPIAdapter) Available() (bool, string) {
	_, s, _ := a.ss.currentFeedbackAnalysisConfig()
	if reason := tradeFeedbackAPIUnavailableReason(s); reason != "" {
		return false, reason
	}
	return true, fmt.Sprintf("model %s, effort %s", s.Model, s.Effort)
}

func (a *tradeFeedbackAPIAdapter) Prepare(req tradeFeedbackAnalysisSubmit, build *tradeFeedbackBundleBuild) (tradeFeedbackAdmission, *tradeReviewError) {
	s := build.inputs.api
	if reason := tradeFeedbackAPIUnavailableReason(s); reason != "" {
		return tradeFeedbackAdmission{}, reviewErr(http.StatusConflict, "provider %s is not configured: %s; nothing was started", tradeFeedbackProviderAPI, reason)
	}
	if reason := paidAnalysisBundleRefusal(build.bundleJSON); reason != "" {
		return tradeFeedbackAdmission{}, reviewErr(http.StatusConflict, "%s; nothing was started", reason)
	}
	return tradeFeedbackAdmission{Model: s.Model, Effort: s.Effort, Engine: build.inputs.engine}, nil
}

func tradeFeedbackAPIProviderBudget(deadline time.Time) time.Duration {
	left := time.Until(deadline)
	reserve := tradeFeedbackAPIValidatorReserve
	if left/4 < reserve {
		reserve = left / 4
	}
	return left - reserve
}

func (a *tradeFeedbackAPIAdapter) Run(ctx context.Context, job *tradeFeedbackAnalysisJob) (tradeFeedbackProviderOutput, error) {
	return runPaidAnalysis(ctx, job, paidAnalysisSpec{Tool: pythonToolTradeMarkAnalysis, Script: tradeFeedbackValidatorScript, CheckArgs: []string{paidAnalysisReadyArg},
		Prompt: func(p paidAnalysisPromptSet) string { return p.TradeMarks }, StatusToken: a.ss.statusToken})
}
