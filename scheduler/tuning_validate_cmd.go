package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
)

const (
	tuningValidateSchema         = "tuning_validate/v1"
	tuningValidateCapability     = "go-trader-capability:tuning-validate-v1"
	tuningValidateGateCapability = "go-trader-capability:tuning-validate-gate-v1"
)

type tuningValidateStop struct {
	StopLossATRMult           *float64 `json:"stop_loss_atr_mult"`
	TrailingStopATRMult       *float64 `json:"trailing_stop_atr_mult"`
	StopLossPct               *float64 `json:"stop_loss_pct"`
	StopLossMarginPct         *float64 `json:"stop_loss_margin_pct"`
	TrailingStopPct           *float64 `json:"trailing_stop_pct"`
	StopLossATRMultRegime     bool     `json:"stop_loss_atr_mult_regime"`
	TrailingStopATRMultRegime bool     `json:"trailing_stop_atr_mult_regime"`
	UnifiedRegimeClose        bool     `json:"unified_regime_close"`
}

type tuningValidateGate struct {
	RegimeEnabled  bool     `json:"regime_enabled"`
	AllowedRegimes []string `json:"allowed_regimes"`
	GateWindow     string   `json:"gate_window"`
	GateClassifier string   `json:"gate_classifier"`
	GateVocabulary []string `json:"gate_vocabulary"`
	GateOnFailure  string   `json:"gate_on_failure"`
}

type tuningValidateReport struct {
	Schema        string              `json:"schema"`
	OK            bool                `json:"ok"`
	Error         string              `json:"error,omitempty"`
	StrategyID    string              `json:"strategy_id,omitempty"`
	Type          string              `json:"type,omitempty"`
	Platform      string              `json:"platform,omitempty"`
	CloseStrategy *StrategyRef        `json:"close_strategy"`
	CloseProfile  *string             `json:"close_profile"`
	Stop          *tuningValidateStop `json:"stop,omitempty"`
	Gate          *tuningValidateGate `json:"gate,omitempty"`
}

func runTuningValidate(args []string) int {
	return runTuningValidateTo(args, os.Stdout, os.Stderr)
}

func runTuningValidateTo(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("tuning-validate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	configPath := fs.String("config", "", "Path to the config file to validate (read-only)")
	strategyID := fs.String("strategy", "", "Strategy id whose effective close and stop to report")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "tuning-validate: unexpected arguments: %v\n", fs.Args())
		return 2
	}
	if *configPath == "" || *strategyID == "" {
		fmt.Fprintln(stderr, "tuning-validate: --config and --strategy are required")
		return 2
	}
	report := tuningValidateConfig(*configPath, *strategyID)
	out, err := json.Marshal(report)
	if err != nil {
		fmt.Fprintf(stderr, "tuning-validate: %v\n", err)
		return 1
	}
	fmt.Fprintln(stdout, string(out))
	if !report.OK {
		return 1
	}
	return 0
}

func tuningValidateConfig(path, strategyID string) tuningValidateReport {
	cfg, err := loadTuningValidateConfig(path)
	if err != nil {
		return tuningValidateReport{Schema: tuningValidateSchema, StrategyID: strategyID, Error: err.Error()}
	}
	return tuningValidateReportFor(cfg, strategyID)
}

func tuningValidateReportFor(cfg *Config, strategyID string) tuningValidateReport {
	report := tuningValidateReport{Schema: tuningValidateSchema, StrategyID: strategyID}
	var found *StrategyConfig
	for i := range cfg.Strategies {
		if cfg.Strategies[i].ID != strategyID {
			continue
		}
		if found != nil {
			report.Error = fmt.Sprintf("strategy id %q appears more than once", strategyID)
			return report
		}
		found = &cfg.Strategies[i]
	}
	if found == nil {
		report.Error = fmt.Sprintf("no strategy with id %q", strategyID)
		return report
	}
	report.OK = true
	report.Type = found.Type
	report.Platform = found.Platform
	if found.CloseStrategy != nil {
		ref := StrategyRef{Name: found.CloseStrategy.Name, Params: found.CloseStrategy.Params}
		report.CloseStrategy = &ref
	}
	if found.closeProfile != nil && found.closeProfile.Profile != "" {
		name := found.closeProfile.Profile
		report.CloseProfile = &name
	}
	report.Stop = &tuningValidateStop{
		StopLossATRMult:           found.StopLossATRMult,
		TrailingStopATRMult:       found.TrailingStopATRMult,
		StopLossPct:               found.StopLossPct,
		StopLossMarginPct:         found.StopLossMarginPct,
		TrailingStopPct:           found.TrailingStopPct,
		StopLossATRMultRegime:     found.StopLossATRMultRegime.IsConfigured(),
		TrailingStopATRMultRegime: found.TrailingStopATRMultRegime.IsConfigured(),
		UnifiedRegimeClose:        strategyUsesUnifiedRegimeClose(*found),
	}
	report.Gate = tuningValidateGateReport(*found, cfg.Regime)
	return report
}

func tuningValidateGateReport(sc StrategyConfig, rc *RegimeConfig) *tuningValidateGate {
	window := resolveStrategyRegimeWindow(sc, "gate", rc)
	vocabulary := append([]string{}, canonicalTrendRegimeLabels...)
	if rc != nil && rc.Enabled {
		vocabulary = append([]string{}, regimeLabelsForStrategyWindow(sc, rc, "gate")...)
	}
	sort.Strings(vocabulary)
	allowed := append([]string{}, sc.AllowedRegimes...)
	return &tuningValidateGate{
		RegimeEnabled:  rc != nil && rc.Enabled,
		AllowedRegimes: allowed,
		GateWindow:     window,
		GateClassifier: regimeClassifierForWindow(rc, window),
		GateVocabulary: vocabulary,
		GateOnFailure:  resolveRegimeGateOnFailure(sc, rc),
	}
}

func loadTuningValidateConfig(path string) (*Config, error) {
	saved := os.Stdout
	os.Stdout = os.Stderr
	defer func() { os.Stdout = saved }()
	return LoadConfigForProbe(path)
}
