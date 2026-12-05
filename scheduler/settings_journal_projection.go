package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
)

const settingsProjectionVersion = 1

const (
	settingsProvenanceConfigured     = "configured"
	settingsProvenanceAppliedDefault = "applied_default"
	settingsProvenanceRootDefault    = "root_default"
	settingsProvenanceSystemDefault  = "system_default"
	settingsProvenanceRetained       = "retained"
	settingsProvenanceRuntime        = "runtime_resolved"
	settingsProvenanceUnknown        = "unknown"
	settingsProvenanceAbsent         = "absent"
)

type settingsStrategyIdentity struct {
	StrategyID        string `json:"strategy_id"`
	StorageStrategyID string `json:"storage_strategy_id"`
	Partition         string `json:"partition"`
	Scope             string `json:"scope"`
	PaperSource       string `json:"paper_source,omitempty"`
	Platform          string `json:"platform"`
	Type              string `json:"type"`
	Symbol            string `json:"symbol,omitempty"`
	Timeframe         string `json:"timeframe,omitempty"`
	Script            string `json:"script"`
}

type settingsArgument struct {
	Position int    `json:"position"`
	Name     string `json:"name,omitempty"`
	Value    string `json:"value,omitempty"`
	Kind     string `json:"kind"`
}

type settingsParam struct {
	Name   string   `json:"name"`
	Kind   string   `json:"kind"`
	Number *float64 `json:"number,omitempty"`
	Bool   *bool    `json:"bool,omitempty"`
	Text   *string  `json:"text,omitempty"`
	Digest string   `json:"digest,omitempty"`
}

type settingsStrategyRef struct {
	Name   string          `json:"name"`
	Params []settingsParam `json:"params,omitempty"`
}

type settingsSizing struct {
	Capital                float64        `json:"capital"`
	CapitalPct             float64        `json:"capital_pct,omitempty"`
	InitialCapital         float64        `json:"initial_capital,omitempty"`
	Leverage               float64        `json:"leverage,omitempty"`
	SizingLeverage         float64        `json:"sizing_leverage,omitempty"`
	EffectiveSizingLev     float64        `json:"effective_sizing_leverage"`
	EffectiveExchangeLev   float64        `json:"effective_exchange_leverage"`
	MarginPerTradeUSD      *float64       `json:"margin_per_trade_usd,omitempty"`
	EffectiveMarginPerUSD  float64        `json:"effective_margin_per_trade_usd"`
	RiskPerTradePct        *float64       `json:"risk_per_trade_pct,omitempty"`
	MarginMode             string         `json:"margin_mode,omitempty"`
	SharedWalletPoolBudget bool           `json:"shared_wallet_pool_budget"`
	SharedWalletDeferred   bool           `json:"shared_wallet_mode_deferred"`
	AllowScaleIn           bool           `json:"allow_scale_in"`
	ScaleIn                *ScaleInConfig `json:"scale_in,omitempty"`
}

type settingsRisk struct {
	MaxDrawdownPct              float64              `json:"max_drawdown_pct"`
	CircuitBreakerEnabled       bool                 `json:"circuit_breaker_enabled"`
	CBDrawdownCooldownMinutes   float64              `json:"cb_drawdown_cooldown_minutes"`
	CBLossStreakThreshold       int                  `json:"cb_loss_streak_threshold"`
	CBLossStreakCooldownMinutes float64              `json:"cb_loss_streak_cooldown_minutes"`
	Paused                      bool                 `json:"paused"`
	PartitionRisk               *PortfolioRiskConfig `json:"partition_risk,omitempty"`
	PaperCircuitBreakersRoot    *bool                `json:"paper_circuit_breakers_root,omitempty"`
	Hedge                       *HedgeConfig         `json:"hedge,omitempty"`
}

type settingsStops struct {
	EffectiveStopLossPct       float64            `json:"effective_stop_loss_pct"`
	RiskStopOwner              int                `json:"risk_stop_owner"`
	RiskStopOwnerReason        string             `json:"risk_stop_owner_reason,omitempty"`
	ExplicitStopOwner          bool               `json:"explicit_stop_owner"`
	StopLossPct                *float64           `json:"stop_loss_pct,omitempty"`
	StopLossMarginPct          *float64           `json:"stop_loss_margin_pct,omitempty"`
	TrailingStopPct            *float64           `json:"trailing_stop_pct,omitempty"`
	TrailingStopATRMult        *float64           `json:"trailing_stop_atr_mult,omitempty"`
	StopLossATRMult            *float64           `json:"stop_loss_atr_mult,omitempty"`
	StopLossATRMultRegime      *RegimeATRBlock    `json:"stop_loss_atr_mult_regime,omitempty"`
	TrailingStopATRMultRegime  *RegimeATRBlock    `json:"trailing_stop_atr_mult_regime,omitempty"`
	TrailingStopMinMovePct     *float64           `json:"trailing_stop_min_move_pct,omitempty"`
	RootDefaultStopLossATRMult *float64           `json:"root_default_stop_loss_atr_mult,omitempty"`
	ATRMethod                  string             `json:"atr_method"`
	LiveATRStop                *LiveATRStopConfig `json:"live_atr_stop,omitempty"`
}

type settingsClose struct {
	CloseStrategy         *settingsStrategyRef  `json:"close_strategy,omitempty"`
	CloseProfile          string                `json:"close_profile,omitempty"`
	CloseProfileStyle     string                `json:"close_profile_style,omitempty"`
	CloseProfileTimeframe string                `json:"close_profile_timeframe,omitempty"`
	RestingTPTradeThrough bool                  `json:"resting_tp_trade_through"`
	UserDefaults          *settingsUserDefaults `json:"user_defaults,omitempty"`
}

type settingsUserCloseDefault struct {
	Name   string          `json:"name"`
	Params []settingsParam `json:"params,omitempty"`
}

type settingsUserDefaults struct {
	Close     []settingsUserCloseDefault `json:"close,omitempty"`
	RegimeATR []settingsParam            `json:"regime_atr,omitempty"`
	Manual    *ManualDefaultsConfig      `json:"manual,omitempty"`
}

type settingsRegime struct {
	Resolved                   *RegimeConfig            `json:"resolved,omitempty"`
	AllowedRegimes             []string                 `json:"allowed_regimes,omitempty"`
	RegimeGateOnFailure        string                   `json:"regime_gate_on_failure,omitempty"`
	RegimeGateWindow           string                   `json:"regime_gate_window,omitempty"`
	RegimeATRWindow            string                   `json:"regime_atr_window,omitempty"`
	RegimeDirectionalWindow    string                   `json:"regime_directional_window,omitempty"`
	RegimeSide                 bool                     `json:"regime_side"`
	AllowUncertifiedRegimeSide bool                     `json:"allow_uncertified_regime_side"`
	DirectionalPolicy          *RegimeDirectionalPolicy `json:"directional_policy,omitempty"`
	WindowDivergence           *RegimeWindowDivergence  `json:"window_divergence,omitempty"`
	ProfileAllocation          *RegimeProfileAllocation `json:"profile_allocation,omitempty"`
	HurstGate                  *HurstGateConfig         `json:"hurst_gate,omitempty"`
}

type settingsOpen struct {
	OpenStrategy       settingsStrategyRef `json:"open_strategy"`
	Arguments          []settingsArgument  `json:"arguments"`
	ArgumentsDigest    string              `json:"arguments_digest"`
	Direction          string              `json:"effective_direction"`
	InvertSignal       bool                `json:"invert_signal"`
	HTFFilter          bool                `json:"htf_filter"`
	ClosedBarDecisions bool                `json:"closed_bar_decisions"`
	IntervalSeconds    int                 `json:"interval_seconds"`
	AllowNoEdge        bool                `json:"allow_no_edge"`
	ReplaySharing      string              `json:"replay_sharing,omitempty"`
	ReplaySourceID     string              `json:"replay_source_id,omitempty"`
	ThetaHarvest       *ThetaHarvestConfig `json:"theta_harvest,omitempty"`
	Futures            *FuturesConfig      `json:"futures,omitempty"`
	Quote              *QuoteConfig        `json:"quote,omitempty"`
}

type settingsEngine struct {
	RootIntervalSeconds int    `json:"root_interval_seconds"`
	MarketFeed          string `json:"market_feed,omitempty"`
	PaperOnly           bool   `json:"paper_only"`
}

type settingsProjection struct {
	Version     int                      `json:"projection_version"`
	Strategy    settingsStrategyIdentity `json:"strategy"`
	Engine      settingsEngine           `json:"engine"`
	Sizing      settingsSizing           `json:"sizing"`
	Risk        settingsRisk             `json:"risk"`
	Stops       settingsStops            `json:"stops"`
	Close       settingsClose            `json:"close"`
	Regime      settingsRegime           `json:"regime"`
	Open        settingsOpen             `json:"open"`
	Provenance  map[string]string        `json:"provenance"`
	Unsupported []string                 `json:"unsupported,omitempty"`
}

var settingsSensitiveNamePattern = regexp.MustCompile(`(?i)(secret|token|passw|passphrase|credential|private|api[_-]?key|apikey|auth|cookie|session|signature|mnemonic|seed[_-]?phrase|wallet[_-]?key)`)

var settingsSafeTextPattern = regexp.MustCompile(`^[A-Za-z0-9_./:+-]{1,48}$`)

const settingsMaxParams = 128

func settingsDigestOf(v interface{}) string {
	raw, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func settingsSensitiveName(name string) bool {
	return settingsSensitiveNamePattern.MatchString(name)
}

func settingsProjectParams(params map[string]interface{}, unsupported *[]string, prefix string) []settingsParam {
	if len(params) == 0 {
		return nil
	}
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if len(keys) > settingsMaxParams {
		*unsupported = append(*unsupported, fmt.Sprintf("%s: %d params exceed the %d-entry projection bound; the excess is held only by digest", prefix, len(keys), settingsMaxParams))
	}
	out := make([]settingsParam, 0, len(keys))
	for i, k := range keys {
		v := params[k]
		name := k
		if !settingsSafeTextPattern.MatchString(name) {
			name = "digest:" + settingsDigestOf(k)[:16]
		}
		if settingsSensitiveName(k) {
			out = append(out, settingsParam{Name: name, Kind: "redacted"})
			continue
		}
		if i >= settingsMaxParams {
			out = append(out, settingsParam{Name: name, Kind: "digest", Digest: settingsDigestOf(v)})
			continue
		}
		switch x := v.(type) {
		case nil:
			out = append(out, settingsParam{Name: name, Kind: "null"})
		case bool:
			b := x
			out = append(out, settingsParam{Name: name, Kind: "bool", Bool: &b})
		case float64:
			if math.IsNaN(x) || math.IsInf(x, 0) {
				out = append(out, settingsParam{Name: name, Kind: "digest", Digest: settingsDigestOf(fmt.Sprintf("%v", x))})
				continue
			}
			n := x
			out = append(out, settingsParam{Name: name, Kind: "number", Number: &n})
		case int:
			n := float64(x)
			out = append(out, settingsParam{Name: name, Kind: "number", Number: &n})
		case int64:
			n := float64(x)
			out = append(out, settingsParam{Name: name, Kind: "number", Number: &n})
		case json.Number:
			if f, err := x.Float64(); err == nil {
				out = append(out, settingsParam{Name: name, Kind: "number", Number: &f})
			} else {
				out = append(out, settingsParam{Name: name, Kind: "digest", Digest: settingsDigestOf(string(x))})
			}
		case string:
			if settingsSafeTextPattern.MatchString(x) {
				s := x
				out = append(out, settingsParam{Name: name, Kind: "text", Text: &s})
			} else {
				out = append(out, settingsParam{Name: name, Kind: "digest", Digest: settingsDigestOf(x)})
			}
		default:
			out = append(out, settingsParam{Name: name, Kind: "digest", Digest: settingsDigestOf(x)})
			*unsupported = append(*unsupported, fmt.Sprintf("%s.%s: structured value held only by digest", prefix, name))
		}
	}
	return out
}

func settingsProjectArgs(args []string, unsupported *[]string) ([]settingsArgument, string) {
	out := make([]settingsArgument, 0, len(args))
	for i, a := range args {
		if strings.HasPrefix(a, "--") {
			name, value, hasValue := strings.Cut(strings.TrimPrefix(a, "--"), "=")
			if !settingsSafeTextPattern.MatchString(name) {
				out = append(out, settingsArgument{Position: i, Kind: "digest", Value: settingsDigestOf(a)[:32]})
				continue
			}
			switch {
			case settingsSensitiveName(name):
				out = append(out, settingsArgument{Position: i, Name: name, Kind: "redacted"})
			case !hasValue:
				out = append(out, settingsArgument{Position: i, Name: name, Kind: "flag"})
			case settingsSafeTextPattern.MatchString(value):
				out = append(out, settingsArgument{Position: i, Name: name, Value: value, Kind: "option"})
			default:
				out = append(out, settingsArgument{Position: i, Name: name, Value: settingsDigestOf(value)[:32], Kind: "option_digest"})
				*unsupported = append(*unsupported, fmt.Sprintf("argument --%s: value held only by digest", name))
			}
			continue
		}
		if settingsSafeTextPattern.MatchString(a) {
			out = append(out, settingsArgument{Position: i, Value: a, Kind: "positional"})
			continue
		}
		out = append(out, settingsArgument{Position: i, Value: settingsDigestOf(a)[:32], Kind: "positional_digest"})
		*unsupported = append(*unsupported, fmt.Sprintf("argument %d: value held only by digest", i))
	}
	return out, settingsDigestOf(args)
}

func settingsProjectRef(ref StrategyRef, unsupported *[]string, prefix string) settingsStrategyRef {
	return settingsStrategyRef{Name: ref.Name, Params: settingsProjectParams(ref.Params, unsupported, prefix)}
}

func settingsProjectUserDefaults(cfg *Config, sc StrategyConfig, unsupported *[]string) *settingsUserDefaults {
	if cfg == nil || cfg.UserDefaults == nil {
		return nil
	}
	out := &settingsUserDefaults{}
	closeDefaults := cfg.userDefaultsClose()
	names := []string{trailingTPRatchetRegimeCloseName}
	for _, ref := range sc.closeRefs() {
		names = append(names, strings.ToLower(strings.TrimSpace(ref.Name)))
	}
	sort.Strings(names)
	seen := map[string]bool{}
	for _, name := range names {
		if seen[name] {
			continue
		}
		seen[name] = true
		entry, ok := closeDefaultsEntry(closeDefaults, name)
		if !ok {
			continue
		}
		label := name
		if !settingsSafeTextPattern.MatchString(label) {
			label = "digest:" + settingsDigestOf(name)[:16]
		}
		out.Close = append(out.Close, settingsUserCloseDefault{Name: label, Params: settingsProjectParams(entry, unsupported, "user_defaults.close."+label)})
	}
	out.RegimeATR = settingsProjectParams(cfg.userDefaultsRegimeATR(), unsupported, "user_defaults.regime_atr")
	out.Manual = cfg.userDefaultsManual()
	if len(out.Close) == 0 && len(out.RegimeATR) == 0 && out.Manual == nil {
		return nil
	}
	return out
}

func cloneBoolPtr(v *bool) *bool {
	if v == nil {
		return nil
	}
	x := *v
	return &x
}

func buildSettingsProjection(cfg *Config, sc StrategyConfig) settingsProjection {
	var unsupported []string
	prov := make(map[string]string)
	part := partitionFor(sc)
	p := settingsProjection{Version: settingsProjectionVersion}
	p.Strategy = settingsStrategyIdentity{
		StrategyID:        sc.ID,
		StorageStrategyID: effectiveStorageStrategyID(sc),
		Partition:         part.String(),
		Scope:             string(part.Scope),
		PaperSource:       sc.PaperSource,
		Platform:          sc.Platform,
		Type:              sc.Type,
		Symbol:            sc.Symbol,
		Timeframe:         sc.Timeframe,
		Script:            sc.Script,
	}
	if cfg != nil {
		p.Engine = settingsEngine{RootIntervalSeconds: cfg.IntervalSeconds, MarketFeed: cfg.MarketFeed, PaperOnly: cfg.PaperOnly}
	}

	p.Sizing = settingsSizing{
		Capital:                sc.Capital,
		CapitalPct:             sc.CapitalPct,
		InitialCapital:         sc.InitialCapital,
		Leverage:               sc.Leverage,
		SizingLeverage:         sc.SizingLeverage,
		EffectiveSizingLev:     EffectiveSizingLeverage(sc),
		EffectiveExchangeLev:   EffectiveExchangeLeverage(sc),
		MarginPerTradeUSD:      cloneFloatPtr(sc.MarginPerTradeUSD),
		EffectiveMarginPerUSD:  EffectiveMarginPerTradeUSD(sc),
		RiskPerTradePct:        cloneFloatPtr(sc.RiskPerTradePct),
		MarginMode:             sc.MarginMode,
		SharedWalletPoolBudget: sc.sharedWalletPoolBudget,
		SharedWalletDeferred:   sc.sharedWalletModeDeferred,
		AllowScaleIn:           sc.AllowScaleIn,
		ScaleIn:                sc.ScaleIn,
	}
	if sc.CapitalPct > 0 {
		prov["sizing.capital"] = settingsProvenanceRuntime
	} else {
		prov["sizing.capital"] = settingsProvenanceConfigured
	}
	if sc.leverageDefaulted {
		prov["sizing.leverage"] = settingsProvenanceAppliedDefault
	} else {
		prov["sizing.leverage"] = settingsProvenanceConfigured
	}
	if sc.sharedWalletModeDeferred {
		prov["sizing.shared_wallet_pool_budget"] = settingsProvenanceRetained
	} else {
		prov["sizing.shared_wallet_pool_budget"] = settingsProvenanceRuntime
	}

	p.Risk = settingsRisk{
		MaxDrawdownPct:              sc.MaxDrawdownPct,
		CircuitBreakerEnabled:       sc.CircuitBreakerEnabled(),
		CBDrawdownCooldownMinutes:   sc.CircuitBreakerDrawdownCooldown().Minutes(),
		CBLossStreakThreshold:       sc.CircuitBreakerLossStreakThreshold(),
		CBLossStreakCooldownMinutes: sc.CircuitBreakerLossStreakCooldown().Minutes(),
		Paused:                      sc.Paused,
		Hedge:                       sc.Hedge,
	}
	if cfg != nil {
		p.Risk.PartitionRisk = clonePortfolioRiskConfig(partitionRiskConfig(cfg, part))
		if part.Scope == ScopePaper {
			p.Risk.PaperCircuitBreakersRoot = cloneBoolPtr(cfg.PaperCircuitBreakers)
		}
	}
	switch {
	case sc.CircuitBreaker != nil:
		prov["risk.circuit_breaker"] = settingsProvenanceConfigured
	case sc.paperCircuitBreakerOff:
		prov["risk.circuit_breaker"] = settingsProvenanceRootDefault
	default:
		prov["risk.circuit_breaker"] = settingsProvenanceSystemDefault
	}
	if sc.sharedWalletModeDeferred {
		prov["risk.paused"] = settingsProvenanceRetained
	} else {
		prov["risk.paused"] = settingsProvenanceConfigured
	}

	owner, ownerReason := perpsRiskStopOwner(sc)
	p.Stops = settingsStops{
		EffectiveStopLossPct:      EffectiveStopLossPct(sc),
		RiskStopOwner:             int(owner),
		RiskStopOwnerReason:       ownerReason,
		ExplicitStopOwner:         strategyHasExplicitStopOwner(sc) && !sc.stopLossATRMultDefaulted,
		StopLossPct:               cloneFloatPtr(sc.StopLossPct),
		StopLossMarginPct:         cloneFloatPtr(sc.StopLossMarginPct),
		TrailingStopPct:           cloneFloatPtr(sc.TrailingStopPct),
		TrailingStopATRMult:       cloneFloatPtr(sc.TrailingStopATRMult),
		StopLossATRMult:           cloneFloatPtr(sc.StopLossATRMult),
		StopLossATRMultRegime:     sc.StopLossATRMultRegime,
		TrailingStopATRMultRegime: sc.TrailingStopATRMultRegime,
		TrailingStopMinMovePct:    cloneFloatPtr(sc.TrailingStopMinMovePct),
		ATRMethod:                 resolveATRMethod(sc, cfg),
	}
	if sc.LiveATRStop != nil {
		resolved := &LiveATRStopConfig{Policy: liveATRStopPolicy(sc)}
		if r := liveATRStopRatio(sc); r > 0 {
			resolved.MaxWidenRatio = &r
		}
		p.Stops.LiveATRStop = resolved
		prov["stops.live_atr_stop"] = settingsProvenanceConfigured
	}
	if cfg != nil && sc.Platform == "hyperliquid" && sc.Type == "perps" {
		p.Stops.RootDefaultStopLossATRMult = cloneFloatPtr(cfg.DefaultStopLossATRMult)
	}
	switch {
	case sc.StopLossATRMult == nil:
		prov["stops.stop_loss_atr_mult"] = settingsProvenanceAbsent
	case !sc.stopLossATRMultDefaulted:
		prov["stops.stop_loss_atr_mult"] = settingsProvenanceConfigured
	case cfg != nil && cfg.DefaultStopLossATRMult != nil && *cfg.DefaultStopLossATRMult == *sc.StopLossATRMult:
		prov["stops.stop_loss_atr_mult"] = settingsProvenanceAppliedDefault
	default:
		prov["stops.stop_loss_atr_mult"] = settingsProvenanceRetained
	}
	switch {
	case normalizeATRMethod(sc.ATRMethod) != "":
		prov["stops.atr_method"] = settingsProvenanceConfigured
	case cfg != nil && normalizeATRMethod(cfg.ATRMethod) != "":
		prov["stops.atr_method"] = settingsProvenanceRootDefault
	default:
		prov["stops.atr_method"] = settingsProvenanceSystemDefault
	}

	p.Close = settingsClose{RestingTPTradeThrough: sc.RestingTPTradeThrough}
	if sc.CloseStrategy != nil {
		ref := settingsProjectRef(*sc.CloseStrategy, &unsupported, "close_strategy")
		p.Close.CloseStrategy = &ref
	}
	p.Close.UserDefaults = settingsProjectUserDefaults(cfg, sc, &unsupported)
	if sc.closeProfile != nil {
		p.Close.CloseProfile = sc.closeProfile.Profile
		p.Close.CloseProfileStyle = sc.closeProfile.Style
		p.Close.CloseProfileTimeframe = sc.closeProfile.Timeframe
		fields := make([]string, 0, len(sc.closeProfile.Fields))
		for f := range sc.closeProfile.Fields {
			fields = append(fields, f)
		}
		sort.Strings(fields)
		for _, f := range fields {
			src := sc.closeProfile.Fields[f]
			prov["close."+f] = src.String()
		}
	} else {
		prov["close.profile"] = settingsProvenanceAbsent
	}

	p.Regime = settingsRegime{
		AllowedRegimes:             append([]string(nil), sc.AllowedRegimes...),
		RegimeGateOnFailure:        normalizeRegimeGateOnFailure(sc.RegimeGateOnFailure),
		RegimeGateWindow:           sc.RegimeGateWindow,
		RegimeATRWindow:            sc.RegimeATRWindow,
		RegimeDirectionalWindow:    sc.RegimeDirectionalWindow,
		RegimeSide:                 sc.RegimeSide,
		AllowUncertifiedRegimeSide: sc.AllowUncertifiedRegimeSide,
		DirectionalPolicy:          sc.RegimeDirectionalPolicy,
		WindowDivergence:           sc.RegimeWindowDivergence,
		ProfileAllocation:          sc.RegimeProfileAllocation,
		HurstGate:                  sc.HurstGate,
	}
	if cfg != nil && cfg.Regime != nil {
		if resolved := regimeConfigForStrategy(sc, cfg.Regime); resolved != nil {
			trimmed := *resolved
			trimmed.DisplayWindows = nil
			trimmed.Transitions = nil
			trimmed.HistoryRetention = nil
			p.Regime.Resolved = &trimmed
		}
		prov["regime.resolved"] = settingsProvenanceRuntime
	} else {
		prov["regime.resolved"] = settingsProvenanceAbsent
	}

	args, argsDigest := settingsProjectArgs(sc.Args, &unsupported)
	p.Open = settingsOpen{
		OpenStrategy:       settingsProjectRef(sc.OpenStrategy, &unsupported, "open_strategy"),
		Arguments:          args,
		ArgumentsDigest:    argsDigest,
		Direction:          EffectiveDirection(sc),
		InvertSignal:       sc.InvertSignal,
		HTFFilter:          sc.HTFFilter,
		ClosedBarDecisions: sc.ClosedBarDecisions,
		IntervalSeconds:    sc.IntervalSeconds,
		AllowNoEdge:        sc.AllowNoEdge != nil && *sc.AllowNoEdge,
		ReplaySharing:      normalizeReplaySharing(sc.ReplaySharing),
		ReplaySourceID:     strings.TrimSpace(sc.ReplaySourceID),
		ThetaHarvest:       sc.ThetaHarvest,
		Futures:            sc.FuturesConfig,
		Quote:              sc.Quote,
	}
	if sc.IntervalSeconds > 0 {
		prov["open.interval_seconds"] = settingsProvenanceConfigured
	} else {
		prov["open.interval_seconds"] = settingsProvenanceRootDefault
	}
	sort.Strings(unsupported)
	p.Provenance = prov
	p.Unsupported = unsupported
	return p
}

func settingsProjectionCanonical(p settingsProjection) ([]byte, string, error) {
	raw, err := json.Marshal(p)
	if err != nil {
		return nil, "", fmt.Errorf("marshal settings projection: %w", err)
	}
	sum := sha256.Sum256(append([]byte(fmt.Sprintf("go-trader/settings-projection/v%d\n", p.Version)), raw...))
	return raw, hex.EncodeToString(sum[:]), nil
}
