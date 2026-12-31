package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/bwmarrin/discordgo"
)

const configSecretReplacement = "***redacted***"

func redactConfigForDisplay(raw []byte) (string, error) {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(raw, &root); err != nil {
		return "", fmt.Errorf("parse config: %w", err)
	}
	redactSectionKeys(root, "discord", "token", "report_github_token")
	redactSectionKeys(root, "telegram", "bot_token")
	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return "", err
	}
	return string(out), nil
}

func redactSectionKeys(root map[string]json.RawMessage, section string, keys ...string) {
	raw, ok := root[section]
	if !ok {
		return
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return
	}
	changed := false
	for _, k := range keys {
		v, ok := obj[k]
		if !ok {
			continue
		}
		var s string
		if json.Unmarshal(v, &s) == nil && s != "" {
			if nb, err := json.Marshal(configSecretReplacement); err == nil {
				obj[k] = nb
				changed = true
			}
		}
	}
	if changed {
		if nb, err := json.Marshal(obj); err == nil {
			root[section] = nb
		}
	}
}

func configStrategies(root map[string]json.RawMessage) ([]json.RawMessage, error) {
	raw, ok := root["strategies"]
	if !ok {
		return nil, fmt.Errorf("config has no strategies array")
	}
	var list []json.RawMessage
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, fmt.Errorf("parse strategies: %w", err)
	}
	return list, nil
}

func setConfigStrategies(root map[string]json.RawMessage, list []json.RawMessage) error {
	nb, err := json.Marshal(list)
	if err != nil {
		return err
	}
	root["strategies"] = nb
	return nil
}

func strategyRawID(raw json.RawMessage) string {
	var item struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(raw, &item)
	return item.ID
}

type addStrategyEntryOnlyCandidate struct {
	CloseStrategy      string
	CloseParams        func() map[string]interface{}
	ClosedBarDecisions bool
	StopLossATRMult    float64
	Timeframe          string
	IntervalSeconds    int
	RequiredParams     []string
}

func researchTPPct() map[string]interface{} {
	return map[string]interface{}{"tp_tiers": []interface{}{map[string]interface{}{"profit_pct": 0.02, "close_fraction": 1.0}}}
}

var addStrategyResearchCandidates = map[string]addStrategyEntryOnlyCandidate{
	cumulativeVolumeDeltaStrategyName: {CloseStrategy: "tiered_tp_pct", CloseParams: researchTPPct, StopLossATRMult: 1.0, Timeframe: "5m", IntervalSeconds: 300},
	macroEventBreakoutStrategyName: {
		CloseStrategy: "time_stop",
		CloseParams: func() map[string]interface{} {
			return map[string]interface{}{"max_bars": 12}
		},
		StopLossATRMult: 1.0,
		Timeframe:       "1h",
		IntervalSeconds: 3600,
		RequiredParams:  []string{"calendar_path", "calendar_sha256", "quote_path", "quote_sha256"},
	},
	bitcoinLeadLagStrategyName:       {CloseStrategy: "tiered_tp_pct", CloseParams: researchTPPct, StopLossATRMult: 1.0, Timeframe: "1h", IntervalSeconds: 3600},
	volumeProfileReclaimStrategyName: {CloseStrategy: "tiered_tp_pct", CloseParams: researchTPPct, StopLossATRMult: 1.0, Timeframe: "15m", IntervalSeconds: 900},
	perpetualPremiumStrategyName:     {CloseStrategy: "tiered_tp_pct", CloseParams: researchTPPct, StopLossATRMult: 1.0, Timeframe: "1m", IntervalSeconds: 60},
	orderBookImbalanceStrategyName:   {CloseStrategy: "tiered_tp_pct", CloseParams: researchTPPct, StopLossATRMult: 1.0, Timeframe: "1m", IntervalSeconds: 60},
	sweepAbsorptionStrategyName:      {CloseStrategy: "tiered_tp_pct", CloseParams: researchTPPct, ClosedBarDecisions: true, StopLossATRMult: 1.0, Timeframe: "5m", IntervalSeconds: 300},
}

var addStrategyEntryOnlyCandidates = map[string]addStrategyEntryOnlyCandidate{
	"adaptive_moving_average":   {CloseStrategy: "tiered_tp_pct", ClosedBarDecisions: true},
	"ease_of_movement_breakout": {CloseStrategy: "tiered_tp_atr", ClosedBarDecisions: true},
	"schaff_trend_cycle":        {CloseStrategy: "tiered_tp_pct", ClosedBarDecisions: true, StopLossATRMult: 1.0},
	"elder_ray_pullback":        {CloseStrategy: "tiered_tp_pct", ClosedBarDecisions: true},
	"trix_momentum": {
		CloseStrategy: "tiered_tp_pct",
		CloseParams: func() map[string]interface{} {
			return map[string]interface{}{"tp_tiers": []interface{}{
				map[string]interface{}{"profit_pct": 0.01, "close_fraction": 0.25},
				map[string]interface{}{"profit_pct": 0.02, "close_fraction": 0.5},
				map[string]interface{}{"profit_pct": 0.03, "close_fraction": 0.75},
				map[string]interface{}{"profit_pct": 0.04, "close_fraction": 1.0},
			}}
		},
		ClosedBarDecisions: true,
		StopLossATRMult:    1.0,
	},
	camarillaPivotReversalStrategyName: {
		CloseStrategy: "tiered_tp_pct",
		CloseParams: func() map[string]interface{} {
			return map[string]interface{}{"tp_tiers": []interface{}{map[string]interface{}{"profit_pct": 0.03, "close_fraction": 1.0}}}
		},
		ClosedBarDecisions: true,
		StopLossATRMult:    1.0,
	},
	"mass_index_reversal": {
		CloseStrategy: "tiered_tp_pct",
		CloseParams: func() map[string]interface{} {
			return map[string]interface{}{"tp_tiers": []interface{}{map[string]interface{}{"profit_pct": 0.03, "close_fraction": 1.0}}}
		},
		ClosedBarDecisions: true,
		StopLossATRMult:    1.0,
	},
	"calendar_conditioned_entry": {
		CloseStrategy: "time_stop",
		CloseParams: func() map[string]interface{} {
			return map[string]interface{}{"max_bars": 4}
		},
		ClosedBarDecisions: true,
		StopLossATRMult:    3.0,
	},
	"stochastic_momentum_index": {
		CloseStrategy: "tiered_tp_pct",
		CloseParams: func() map[string]interface{} {
			return map[string]interface{}{"tp_tiers": []interface{}{map[string]interface{}{"profit_pct": 0.03, "close_fraction": 1.0}}}
		},
		ClosedBarDecisions: true,
		StopLossATRMult:    1.0,
	},
	"elder_force_pullback": {
		CloseStrategy: "tiered_tp_pct",
		CloseParams: func() map[string]interface{} {
			return map[string]interface{}{"tp_tiers": []interface{}{
				map[string]interface{}{"profit_pct": 0.01, "close_fraction": 0.25},
				map[string]interface{}{"profit_pct": 0.02, "close_fraction": 0.5},
				map[string]interface{}{"profit_pct": 0.03, "close_fraction": 0.75},
				map[string]interface{}{"profit_pct": 0.04, "close_fraction": 1.0},
			}}
		},
		ClosedBarDecisions: true,
		StopLossATRMult:    1.0,
	},
	"true_strength_index": {
		CloseStrategy: "tiered_tp_pct",
		CloseParams: func() map[string]interface{} {
			return map[string]interface{}{"tp_tiers": []interface{}{
				map[string]interface{}{"profit_pct": 0.01, "close_fraction": 0.25},
				map[string]interface{}{"profit_pct": 0.02, "close_fraction": 0.5},
				map[string]interface{}{"profit_pct": 0.03, "close_fraction": 0.75},
				map[string]interface{}{"profit_pct": 0.04, "close_fraction": 1.0},
			}}
		},
		ClosedBarDecisions: true,
		StopLossATRMult:    1.0,
	},
	dualThrustStrategyName: {
		CloseStrategy: "tiered_tp_pct",
		CloseParams: func() map[string]interface{} {
			return map[string]interface{}{"tp_tiers": []interface{}{map[string]interface{}{"profit_pct": 0.03, "close_fraction": 1.0}}}
		},
		ClosedBarDecisions: true,
	},
	"klinger_divergence": {
		CloseStrategy: "tiered_tp_pct",
		CloseParams: func() map[string]interface{} {
			return map[string]interface{}{"tp_tiers": []interface{}{map[string]interface{}{"profit_pct": 0.02, "close_fraction": 1.0}}}
		},
		ClosedBarDecisions: true,
		StopLossATRMult:    1.0,
	},
}

func buildAddStrategyEntry(name, platform, asset string) (string, json.RawMessage, error) {
	return buildAddStrategyEntryWithParams(name, platform, asset, nil)
}

func buildAddStrategyEntryWithParams(name, platform, asset string, openParams map[string]interface{}) (string, json.RawMessage, error) {
	name = strings.TrimSpace(name)
	asset = strings.ToUpper(strings.TrimSpace(asset))
	platform = strings.ToLower(strings.TrimSpace(platform))
	if name == "" || asset == "" {
		return "", nil, fmt.Errorf("name and asset are required")
	}
	if _, quote := quoteCapabilityStrategies[name]; quote || researchOnlyCloseStrategies[name] {
		return "", nil, fmt.Errorf("strategy %q is quote-owned and research-only; the scalar add route cannot add it — use the typed quote_owner setup (add-quote-owner), which adds a held quote owner", name)
	}
	research, isResearch := addStrategyResearchCandidates[name]
	if _, refused := productionRefusedStrategies[name]; refused && !isResearch {
		return "", nil, fmt.Errorf("strategy %q is production_refused (research-only, evidence %s) and has no supported scalar paper route", name, productionRefusedStrategies[name])
	}
	if isResearch && platform != researchRoutePlatform {
		return "", nil, fmt.Errorf("strategy %q is research-only and runs only on the Hyperliquid perps paper route; use platform %q (got %q)", name, researchRoutePlatform, platform)
	}
	if len(openParams) > 0 && !isResearch {
		return "", nil, fmt.Errorf("open_params are accepted only for research strategies that require them")
	}
	if isResearch {
		var missing []string
		for _, key := range research.RequiredParams {
			if v, ok := openParams[key]; !ok || v == nil || v == "" {
				missing = append(missing, key)
			}
		}
		if len(missing) > 0 {
			return "", nil, fmt.Errorf("strategy %q needs open_params %s (absolute hash-pinned calendar and quote artifacts); nothing was added", name, strings.Join(missing, ", "))
		}
	}
	registryPlatform := ""
	switch platform {
	case "hyperliquid":
		registryPlatform = "futures"
	case "binanceus":
		registryPlatform = "spot"
	}
	if registryPlatform != "" && !openStrategyRegisteredFor(name, registryPlatform) {
		if _, registered := registeredOpenStrategyPlatforms[name]; registered {
			return "", nil, fmt.Errorf("strategy %q is not registered for %s (registry platforms: %s)", name, platform, strings.Join(registeredOpenStrategyPlatforms[name], ", "))
		}
		return "", nil, fmt.Errorf("unknown strategy %q — only registered open strategies are addable via slash command; use the init wizard for others", name)
	}
	if _, ok := knownShortNames[name]; !ok && registryPlatform != "" {
		return "", nil, fmt.Errorf("strategy %q has no short name for its strategy id; add it to knownShortNames", name)
	}
	if !isSimpleAssetToken(asset) {
		return "", nil, fmt.Errorf("asset %q must be a plain ticker like BTC/ETH/SOL", asset)
	}
	if name == bitcoinLeadLagStrategyName && asset == bitcoinLeadLagLeaderCoin {
		return "", nil, fmt.Errorf("strategy %q follows the %s leader, so its asset cannot be %s (it would hold every bar); choose another coin; nothing was added", name, bitcoinLeadLagLeaderCoin, bitcoinLeadLagLeaderCoin)
	}
	short := deriveShortName(name)
	var id string
	var obj map[string]interface{}
	switch platform {
	case "hyperliquid":
		id = fmt.Sprintf("hl-%s-%s", short, strings.ToLower(asset))
		direction := DirectionLong
		if isBidirectionalPerpsStrategy(name) {
			direction = DirectionBoth
		}
		timeframe, interval := "1h", 3600
		if isResearch {
			timeframe, interval = research.Timeframe, research.IntervalSeconds
		}
		obj = map[string]interface{}{
			"id":               id,
			"type":             "perps",
			"platform":         "hyperliquid",
			"script":           "shared_scripts/check_hyperliquid.py",
			"args":             []string{name, asset, timeframe, "--mode=paper"},
			"capital":          100.0,
			"max_drawdown_pct": 10.0,
			"interval_seconds": interval,
			"leverage":         1.0,
			"direction":        direction,
			"margin_mode":      "isolated",
		}
		candidate, ok := addStrategyEntryOnlyCandidates[name]
		if isResearch {
			candidate, ok = research, true
		}
		if ok {
			closeRef := map[string]interface{}{"name": candidate.CloseStrategy}
			if candidate.CloseParams != nil {
				closeRef["params"] = candidate.CloseParams()
			}
			obj["close_strategy"] = closeRef
			if candidate.ClosedBarDecisions {
				obj["closed_bar_decisions"] = true
			}
			if candidate.StopLossATRMult > 0 {
				obj["stop_loss_atr_mult"] = candidate.StopLossATRMult
			}
		}
		if isResearch && len(openParams) > 0 {
			params := make(map[string]interface{}, len(openParams))
			for k, v := range openParams {
				params[k] = v
			}
			obj["open_strategy"] = map[string]interface{}{"name": name, "params": params}
		}
	case "binanceus":
		id = fmt.Sprintf("%s-%s", short, strings.ToLower(asset))
		obj = map[string]interface{}{
			"id":               id,
			"type":             "spot",
			"platform":         "binanceus",
			"script":           "shared_scripts/check_strategy.py",
			"args":             []string{name, asset + "/USDT", "1h"},
			"capital":          1000.0,
			"max_drawdown_pct": 5.0,
			"interval_seconds": 3600,
		}
	default:
		return "", nil, fmt.Errorf("platform %q not supported via /add-strategy (supported: hyperliquid, binanceus) — use the init wizard for others", platform)
	}
	b, err := json.Marshal(obj)
	if err != nil {
		return "", nil, err
	}
	return id, b, nil
}

func researchAddFeedRefusal(root map[string]json.RawMessage, name string) error {
	if _, ok := addStrategyResearchCandidates[strings.TrimSpace(name)]; !ok {
		return nil
	}
	mode := marketFeedREST
	if raw, ok := root["market_feed"]; ok {
		var v string
		if err := json.Unmarshal(raw, &v); err != nil {
			return fmt.Errorf("market_feed is unreadable: %w", err)
		}
		if strings.TrimSpace(v) != "" {
			mode = strings.TrimSpace(v)
		}
	}
	for _, m := range researchRouteMarketFeeds {
		if mode == m {
			return nil
		}
	}
	return fmt.Errorf("strategy %q reads its side inputs only from the sealed market snapshot; the config's root \"market_feed\" is %q and must be %q — an add never changes root settings, so set it by hand (restart required) and retry; nothing was added",
		name, mode, strings.Join(researchRouteMarketFeeds, "\" or \""))
}

func isSimpleAssetToken(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			continue
		}
		return false
	}
	return true
}

func addStrategyToRoot(root map[string]json.RawMessage, name, platform, asset string) (string, error) {
	return addStrategyToRootWithParams(root, name, platform, asset, nil)
}

func addStrategyToRootWithParams(root map[string]json.RawMessage, name, platform, asset string, openParams map[string]interface{}) (string, error) {
	id, entry, err := buildAddStrategyEntryWithParams(name, platform, asset, openParams)
	if err != nil {
		return "", err
	}
	if err := researchAddFeedRefusal(root, name); err != nil {
		return "", err
	}
	list, err := configStrategies(root)
	if err != nil {
		return "", err
	}
	for _, raw := range list {
		if strategyRawID(raw) == id {
			return "", fmt.Errorf("strategy %q already exists", id)
		}
	}
	list = append(list, entry)
	if err := setConfigStrategies(root, list); err != nil {
		return "", err
	}
	return id, nil
}

func removeStrategyFromRoot(root map[string]json.RawMessage, id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("strategy id is required")
	}
	list, err := configStrategies(root)
	if err != nil {
		return err
	}
	idx := -1
	for i, raw := range list {
		if strategyRawID(raw) == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		return fmt.Errorf("strategy %q not found", id)
	}
	if len(list) == 1 {
		return fmt.Errorf("refusing to remove the only strategy %q — a config must keep at least one strategy", id)
	}
	list = append(list[:idx], list[idx+1:]...)
	return setConfigStrategies(root, list)
}

func promoteStrategyInRoot(root map[string]json.RawMessage, id string) (args []string, note string, err error) {
	if err := diskStrategyPromotionRefusal(root, id); err != nil {
		return nil, "", err
	}
	paperEngine := rootStrategyEngine(root, id)
	if _, args, err = flipStrategyToLive(root, id); err != nil {
		return nil, "", err
	}
	return args, promotionEngineNote(root, id, paperEngine), nil
}

func rootStrategyEngine(root map[string]json.RawMessage, id string) string {
	list, _ := configStrategies(root)
	for _, raw := range list {
		if strategyRawID(raw) == id {
			var item struct {
				Engine string `json:"strategy_engine"`
			}
			_ = json.Unmarshal(raw, &item)
			return normalizeStrategyEngine(item.Engine)
		}
	}
	return ""
}

func promotionEngineNote(promoted map[string]json.RawMessage, id, paperEngine string) string {
	unknown := func(why any) string {
		return fmt.Sprintf("Signal checks and orders: engine unknown, because the live config does not load (%v).", why)
	}
	data, err := json.Marshal(promoted)
	if err != nil {
		return unknown(err)
	}
	cfg, err := loadConfigDataOpts("", data, true, true, configLoadOptions{skipRegimeSideArtifact: true})
	if err != nil {
		return unknown(err)
	}
	sc, ok := scByIDLookup(cfg, id)
	if !ok {
		return unknown(fmt.Sprintf("strategy %q is missing", id))
	}
	note := fmt.Sprintf("Signal checks: %s. Orders: %s.", promotedCheckEngine(sc, cfg), promotedOrderEngine(sc, cfg))
	if kept := normalizeStrategyEngine(sc.StrategyEngine); paperEngine != "" && kept == "" {
		note += fmt.Sprintf(" The strategy_engine value %q of the paper strategy is removed.", paperEngine)
	}
	return note
}

func promotedCheckEngine(sc StrategyConfig, cfg *Config) string {
	switch {
	case !strategyEngineEligible(sc) && !strategyEngineVenueReader(sc):
		return "Python (this platform has no Go checks)"
	case strategyEngineRobinhood(sc) && strategyEngineRobinhoodUnsupported(sc, regimeConfigOf(cfg)) != "":
		return fmt.Sprintf("Python (%s)", strategyEngineRobinhoodUnsupported(sc, regimeConfigOf(cfg)))
	case strategyEngineRobinhood(sc):
		return "Go"
	case normalizeStrategyEngine(sc.StrategyEngine) == strategyEnginePython:
		return `Python (its own strategy_engine value "python" is kept)`
	case strategyEngineMode(sc) == strategyEnginePython:
		return `Python (the root strategy_engine is "python")`
	}
	text := func(c strategyEngineChoice) string {
		if c.Engine == strategyEngineGo {
			return "Go"
		}
		return fmt.Sprintf("Python (Go cannot run them: %s)", c.Reason)
	}
	plan := strategyEngineByConfig(sc, cfg)
	if plan.uniform() && plan.Own == plan.used()[0].Choice {
		return text(plan.Own)
	}
	parts := make([]string, 0, len(plan.Profiles)+1)
	for _, p := range plan.Profiles {
		parts = append(parts, fmt.Sprintf("regime profile %s: %s", p.Name, text(p.Choice)))
	}
	return strings.Join(append(parts, "no regime profile active: "+text(plan.Own)), "; ")
}

func promotedOrderEngine(sc StrategyConfig, cfg *Config) string {
	if sc.Platform != "hyperliquid" {
		return "Python (this platform has no Go orders)"
	}
	if set := cfg.hyperliquidClient(); set.Reads == hlReadsPython || set.Orders == hlReadsPython {
		return `Python (hyperliquid_client selects "python")`
	}
	if hyperliquidClientOrders(cfg) != hlReadsGo {
		return fmt.Sprintf("Python (Go cannot run them: %s)", hyperliquidClientDefaultHold(cfg))
	}
	for _, e := range hlReadStaticExceptions([]StrategyConfig{sc}) {
		switch e.Code {
		case hlReadExceptionScript:
			return fmt.Sprintf("Python (Go cannot run them: script %s is not the built-in check)", e.Script)
		case hlReadExceptionAccount:
			return "Python (Go cannot run them: HYPERLIQUID_ACCOUNT_ADDRESS is not set)"
		case hlReadExceptionAddress:
			return "Python (Go cannot run them: HYPERLIQUID_ACCOUNT_ADDRESS is not a valid address)"
		}
	}
	return "Go"
}

func flipStrategyToLive(root map[string]json.RawMessage, id string) (before, after []string, err error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, nil, fmt.Errorf("strategy id is required")
	}
	list, lerr := configStrategies(root)
	if lerr != nil {
		return nil, nil, lerr
	}
	idx := -1
	for i, raw := range list {
		if strategyRawID(raw) == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		return nil, nil, fmt.Errorf("strategy %q not found", id)
	}
	var item map[string]json.RawMessage
	if err := json.Unmarshal(list[idx], &item); err != nil {
		return nil, nil, fmt.Errorf("parse strategy %q: %w", id, err)
	}
	var args []string
	if raw, ok := item["args"]; ok {
		if err := json.Unmarshal(raw, &args); err != nil {
			return nil, nil, fmt.Errorf("parse args for %q: %w", id, err)
		}
	}
	before = append([]string(nil), args...)
	after, err = paperToLiveArgs(id, args)
	if err != nil {
		return nil, nil, err
	}
	nb, err := json.Marshal(after)
	if err != nil {
		return nil, nil, err
	}
	item["args"] = nb
	var engine string
	if json.Unmarshal(item["strategy_engine"], &engine) != nil || normalizeStrategyEngine(engine) != strategyEnginePython {
		delete(item, "strategy_engine")
	}
	rawItem, err := json.Marshal(item)
	if err != nil {
		return nil, nil, err
	}
	list[idx] = rawItem
	if err := setConfigStrategies(root, list); err != nil {
		return nil, nil, err
	}
	return before, after, nil
}

func paperToLiveArgs(id string, args []string) ([]string, error) {
	if isLiveArgs(args) {
		return nil, fmt.Errorf("strategy %q is already live", id)
	}
	out := make([]string, 0, len(args))
	flipped := false
	for i := 0; i < len(args); i++ {
		a := strings.TrimSpace(args[i])
		if a == "--mode=paper" {
			out = append(out, "--mode=live")
			flipped = true
			continue
		}
		if a == "--mode" && i+1 < len(args) && strings.TrimSpace(args[i+1]) == "paper" {
			out = append(out, "--mode=live")
			flipped = true
			i++
			continue
		}
		out = append(out, args[i])
	}
	if !flipped {
		return nil, fmt.Errorf("strategy %q has no --mode=paper arg to flip (only perps/futures-style strategies support paper→live)", id)
	}
	return out, nil
}

func classifyConfigSetKey(key string) (kind, id, field string) {
	key = strings.TrimSpace(key)
	if rest, ok := strings.CutPrefix(key, "strategies."); ok {
		if dot := strings.Index(rest, "."); dot > 0 && dot < len(rest)-1 {
			return "strategy", rest[:dot], rest[dot+1:]
		}
		return "strategy", "", ""
	}
	return "top", "", ""
}

func buildTunerOverride(field, value string) (map[string]json.RawMessage, error) {
	v := strings.TrimSpace(value)
	mk := func(raw string) map[string]json.RawMessage {
		return map[string]json.RawMessage{field: json.RawMessage(raw)}
	}
	switch field {
	case "interval_seconds":
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("interval_seconds must be a positive integer")
		}
		return mk(strconv.Itoa(n)), nil
	case "leverage":
		f, err := strconv.ParseFloat(v, 64)
		if err != nil || f <= 0 {
			return nil, fmt.Errorf("leverage must be a positive number")
		}
		return mk(strconv.FormatFloat(f, 'g', -1, 64)), nil
	case "direction":
		dv := strings.ToLower(v)
		if dv != DirectionLong && dv != DirectionShort && dv != DirectionBoth {
			return nil, fmt.Errorf("direction must be long, short, or both")
		}
		b, _ := json.Marshal(dv)
		return mk(string(b)), nil
	case "invert_signal":
		bv, err := strconv.ParseBool(v)
		if err != nil {
			return nil, fmt.Errorf("invert_signal must be true or false")
		}
		return mk(strconv.FormatBool(bv)), nil
	case "stop_loss_pct", "stop_loss_atr_mult":
		if v == "" || strings.EqualFold(v, "null") || strings.EqualFold(v, "none") {
			return mk("null"), nil
		}
		f, err := strconv.ParseFloat(v, 64)
		if err != nil || f < 0 {
			return nil, fmt.Errorf("%s must be a non-negative number or 'null' to clear", field)
		}
		return mk(strconv.FormatFloat(f, 'g', -1, 64)), nil
	}
	return nil, fmt.Errorf("unsupported strategy field %q (supported: interval_seconds, direction, invert_signal, leverage, stop_loss_pct, stop_loss_atr_mult)", field)
}

func applyTopLevelConfigSet(root map[string]json.RawMessage, key, value string) (restartRequired bool, summary string, err error) {
	key = strings.TrimSpace(key)
	value = strings.TrimSpace(value)
	setRaw := func(k string, v interface{}) error {
		b, mErr := json.Marshal(v)
		if mErr != nil {
			return mErr
		}
		root[k] = b
		return nil
	}
	switch key {
	case "interval_seconds":
		n, convErr := strconv.Atoi(value)
		if convErr != nil || n <= 0 {
			return false, "", fmt.Errorf("interval_seconds must be a positive integer")
		}
		if err := setRaw("interval_seconds", n); err != nil {
			return false, "", err
		}
		return false, fmt.Sprintf("interval_seconds = %d", n), nil
	case "default_stop_loss_atr_mult":
		f, convErr := strconv.ParseFloat(value, 64)
		if convErr != nil || f < 0 {
			return false, "", fmt.Errorf("default_stop_loss_atr_mult must be a non-negative number")
		}
		if err := setRaw("default_stop_loss_atr_mult", f); err != nil {
			return false, "", err
		}
		return false, fmt.Sprintf("default_stop_loss_atr_mult = %g", f), nil
	case "auto_update":
		v := strings.ToLower(value)
		if v != "off" && v != "daily" && v != "heartbeat" {
			return false, "", fmt.Errorf("auto_update must be off, daily, or heartbeat")
		}
		if err := setRaw("auto_update", v); err != nil {
			return false, "", err
		}
		return true, fmt.Sprintf("auto_update = %s", v), nil
	case "leaderboard_post_time":
		if value != "" {
			if _, _, ok := ParseLeaderboardPostTime(value); !ok {
				return false, "", fmt.Errorf("leaderboard_post_time must be HH:MM (24h UTC) or empty to disable")
			}
		}
		if err := setRaw("leaderboard_post_time", value); err != nil {
			return false, "", err
		}
		return true, fmt.Sprintf("leaderboard_post_time = %q", value), nil
	case "discord.leaderboard_top_n":
		n, convErr := strconv.Atoi(value)
		if convErr != nil || n < 1 {
			return false, "", fmt.Errorf("discord.leaderboard_top_n must be a positive integer")
		}
		if err := setNestedRaw(root, "discord", "leaderboard_top_n", n); err != nil {
			return false, "", err
		}
		return false, fmt.Sprintf("discord.leaderboard_top_n = %d", n), nil
	}
	return false, "", fmt.Errorf("unsupported config key %q (top-level: interval_seconds, default_stop_loss_atr_mult, auto_update, leaderboard_post_time, discord.leaderboard_top_n; per-strategy: strategies.<id>.<field>)", key)
}

func setNestedRaw(root map[string]json.RawMessage, section, key string, v interface{}) error {
	obj := map[string]json.RawMessage{}
	if raw, ok := root[section]; ok {
		if err := json.Unmarshal(raw, &obj); err != nil {
			return fmt.Errorf("parse %s: %w", section, err)
		}
	}
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	obj[key] = b
	nb, err := json.Marshal(obj)
	if err != nil {
		return err
	}
	root[section] = nb
	return nil
}

var addPlatformKnown = map[string]string{
	"hyperliquid": "Hyperliquid perps",
	"binanceus":   "BinanceUS spot",
	"deribit":     "Deribit options",
	"ibkr":        "Interactive Brokers options/futures",
	"topstep":     "TopStep futures",
	"robinhood":   "Robinhood options",
	"okx":         "OKX spot/swap",
	"luno":        "Luno spot",
}

func platformSetupGuide(name string) (string, error) {
	n := strings.ToLower(strings.TrimSpace(name))
	label, ok := addPlatformKnown[n]
	if !ok {
		known := make([]string, 0, len(addPlatformKnown))
		for k := range addPlatformKnown {
			known = append(known, k)
		}
		sort.Strings(known)
		return "", fmt.Errorf("unknown platform %q (known: %s)", name, strings.Join(known, ", "))
	}
	addable := n == "hyperliquid" || n == "binanceus"
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("**Platform setup — %s** (%s)\n", n, label))
	sb.WriteString("Credentials are loaded from the environment, never the config file, so this command writes no secrets to disk. To finish setup:\n")
	container := inContainerRuntime()
	envFile := "/opt/go-trader/.env"
	if container {
		envFile = "docker/go-trader.env"
	}
	sb.WriteString(fmt.Sprintf("1. Add the platform's API credentials to `%s` (the exact env var names are in `platforms/%s/adapter.py` and `shared_scripts/check_%s.py`).\n", envFile, n, n))
	if addable {
		sb.WriteString(fmt.Sprintf("2. Add a strategy: `/go-trader-add-strategy <name> %s <asset>` (created in paper mode; promote later with `/go-trader-paper-to-live`).\n", n))
	} else if container {
		sb.WriteString("2. Add a strategy by editing the config (docs/DOCKER.md § Change the config and hot reload) — `/go-trader-add-strategy` only generates hyperliquid + binanceus entries.\n")
	} else {
		sb.WriteString("2. Add a strategy via the init wizard (`go-trader init`) — `/go-trader-add-strategy` only generates hyperliquid + binanceus entries.\n")
	}
	if container {
		sb.WriteString("3. Create the container again so it reads the new credentials: run `docker compose up -d --force-recreate go-trader` in the `docker` folder. `/go-trader-restart` keeps the old credentials.\n")
	} else {
		sb.WriteString("3. Restart go-trader (`/go-trader-restart`) so the new credentials and strategy load.\n")
	}
	return sb.String(), nil
}

func confirmYes(reply string) bool {
	switch strings.ToLower(strings.TrimSpace(reply)) {
	case "y", "yes", "confirm", "ok":
		return true
	}
	return false
}

func writeValidatedConfigRoot(configPath string, root map[string]json.RawMessage) error {
	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return err
	}
	out = append(out, '\n')
	if needsV13SchemaMigration(out) {
		return fmt.Errorf("config requires migration to version >= 13; restart go-trader once to migrate before using config commands")
	}
	tmp, err := os.CreateTemp(filepath.Dir(configPath), "go-trader-config-*.json")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	_ = tmp.Close()
	defer os.Remove(tmpPath)
	if err := os.WriteFile(tmpPath, out, 0o600); err != nil {
		return err
	}
	if _, err := LoadConfigForProbe(tmpPath); err != nil {
		return fmt.Errorf("patched config invalid: %w", err)
	}
	if err := tuningActivationConfigWriteRefusal(configPath, out); err != nil {
		return err
	}
	return os.Rename(tmpPath, configPath)
}

func requestSIGHUPReload() error {
	return syscall.Kill(os.Getpid(), syscall.SIGHUP)
}

func (d *DiscordNotifier) configOpsReady() (string, error) {
	if d.ss == nil {
		return "", fmt.Errorf("status server not wired; config commands unavailable")
	}
	p := strings.TrimSpace(d.ss.configPath)
	if p == "" {
		return "", fmt.Errorf("config path not configured; config commands unavailable")
	}
	return p, nil
}

func (d *DiscordNotifier) mutateConfig(_ string, fn func(root map[string]json.RawMessage) error) error {
	return d.ss.mutateConfigRoot(fn)
}

func followupText(s discordTransport, i *discordgo.InteractionCreate, content string) {
	if content == "" {
		content = "(no output)"
	}
	_, _ = s.FollowupMessageCreate(i.Interaction, true, &discordgo.WebhookParams{
		Content: truncateForDiscord(content),
	})
}

func (d *DiscordNotifier) applyConfigChange(s discordTransport, i *discordgo.InteractionCreate, restartRequired bool, doneMsg string) {
	if restartRequired {
		followupText(s, i, doneMsg+"\nApplying via **service restart** — this instance briefly goes offline; the new one resumes the cycle.")
		restart := restartSelf
		if d.ss != nil && d.ss.restartFn != nil {
			restart = d.ss.restartFn
		}
		go func() {
			_ = restart()
		}()
		return
	}
	if err := requestSIGHUPReload(); err != nil {
		followupText(s, i, doneMsg+"\n⚠️ Wrote config but failed to signal reload: "+err.Error()+" — send SIGHUP or restart manually.")
		return
	}
	followupText(s, i, doneMsg+"\nApplied via **SIGHUP hot-reload**; effective next cycle. (If the reload is rejected as incompatible — e.g. an open-position guard — the running config is kept and the file change applies on the next restart; check logs.)")
}

func (d *DiscordNotifier) confirmDestructive(userID, prompt string) bool {
	resp, err := d.AskDM(userID, prompt+"\n\nReply `confirm` within 60s to proceed (anything else cancels).", 60*time.Second)
	if err != nil {
		return false
	}
	return confirmYes(resp)
}

func (d *DiscordNotifier) handleConfigShow(s discordTransport, i *discordgo.InteractionCreate) {
	deferAck(s, i)
	path, err := d.configOpsReady()
	if err != nil {
		followupText(s, i, err.Error())
		return
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		followupText(s, i, "read config failed: "+err.Error())
		return
	}
	pretty, err := redactConfigForDisplay(raw)
	if err != nil {
		followupText(s, i, "render config failed: "+err.Error())
		return
	}
	_, _ = s.FollowupMessageCreate(i.Interaction, true, &discordgo.WebhookParams{
		Content: "Current config (Discord/Telegram tokens redacted; platform keys + status token live in the environment, not this file):",
		Files: []*discordgo.File{{
			Name:        "config.redacted.json",
			ContentType: "application/json",
			Reader:      strings.NewReader(pretty),
		}},
	})
}

func (d *DiscordNotifier) handleConfigSet(s discordTransport, i *discordgo.InteractionCreate, opts []*discordgo.ApplicationCommandInteractionDataOption) {
	deferAck(s, i)
	path, err := d.configOpsReady()
	if err != nil {
		followupText(s, i, err.Error())
		return
	}
	key := optionString(opts, "key", "")
	value := optionString(opts, "value", "")
	if key == "" {
		followupText(s, i, "usage: /go-trader-config set <key> <value>")
		return
	}
	kind, id, field := classifyConfigSetKey(key)
	if kind == "strategy" {
		if id == "" || field == "" {
			followupText(s, i, "strategy key must be strategies.<id>.<field>")
			return
		}
		sc, ok := d.ss.strategyConfig(id)
		if !ok {
			followupText(s, i, "strategy not found: "+id)
			return
		}
		override, oErr := buildTunerOverride(field, value)
		if oErr != nil {
			followupText(s, i, oErr.Error())
			return
		}
		merged, mErr := mergeStrategyTunerOverrides(sc, override)
		if mErr != nil {
			followupText(s, i, mErr.Error())
			return
		}
		hasOpen := d.ss.strategyHasOpenPosition(id)
		d.ss.configWriteMu.Lock()
		restartRequired, pErr := applyStrategyConfigPatch(path, id, merged, override, hasOpen)
		d.ss.configWriteMu.Unlock()
		if pErr != nil {
			followupText(s, i, "config set failed: "+pErr.Error())
			return
		}
		d.applyConfigChange(s, i, restartRequired, fmt.Sprintf("Set `%s` = `%s` on strategy `%s`.", field, value, id))
		return
	}

	var restartRequired bool
	var summary string
	wErr := d.mutateConfig(path, func(root map[string]json.RawMessage) error {
		r, sm, e := applyTopLevelConfigSet(root, key, value)
		restartRequired = r
		summary = sm
		return e
	})
	if wErr != nil {
		followupText(s, i, "config set failed: "+wErr.Error())
		return
	}
	d.applyConfigChange(s, i, restartRequired, "Set "+summary+".")
}

func (d *DiscordNotifier) handleAddStrategy(s discordTransport, i *discordgo.InteractionCreate, opts []*discordgo.ApplicationCommandInteractionDataOption) {
	deferAck(s, i)
	path, err := d.configOpsReady()
	if err != nil {
		followupText(s, i, err.Error())
		return
	}
	name := optionString(opts, "name", "")
	platform := optionString(opts, "platform", "")
	asset := optionString(opts, "asset", "")
	var openParams map[string]interface{}
	if raw := optionString(opts, "open_params", ""); raw != "" {
		if err := jsonDuplicateKeyError([]byte(raw)); err != nil {
			followupText(s, i, "add-strategy failed: open_params is not strict JSON: "+err.Error())
			return
		}
		if err := json.Unmarshal([]byte(raw), &openParams); err != nil || openParams == nil {
			followupText(s, i, "add-strategy failed: open_params must be a JSON object")
			return
		}
	}
	var newID string
	wErr := d.mutateConfig(path, func(root map[string]json.RawMessage) error {
		id, e := addStrategyToRootWithParams(root, name, platform, asset, openParams)
		newID = id
		return e
	})
	if wErr != nil {
		followupText(s, i, "add-strategy failed: "+wErr.Error())
		return
	}
	d.applyConfigChange(s, i, true, fmt.Sprintf("Added strategy `%s` (paper mode).", newID))
}

var quoteSetupHTTPClient = func() *http.Client { return egressHTTPClient(quoteSetupFetchTimeout) }

func (d *DiscordNotifier) handleAddQuoteOwner(s discordTransport, i *discordgo.InteractionCreate, data discordgo.ApplicationCommandInteractionData) {
	deferAck(s, i)
	path, err := d.configOpsReady()
	if err != nil {
		followupText(s, i, err.Error())
		return
	}
	var attID string
	for _, o := range data.Options {
		if o.Name == "fragment" && o.Type == discordgo.ApplicationCommandOptionAttachment {
			if v, ok := o.Value.(string); ok {
				attID = v
			}
		}
	}
	var att *discordgo.MessageAttachment
	if data.Resolved != nil && attID != "" {
		att = data.Resolved.Attachments[attID]
	}
	if att == nil || att.ID != attID {
		followupText(s, i, "add-quote-owner failed: the interaction carries no matching attachment; nothing changed")
		return
	}
	ct := strings.ToLower(strings.TrimSpace(strings.SplitN(att.ContentType, ";", 2)[0]))
	if ct != "application/json" && ct != "text/plain" {
		followupText(s, i, fmt.Sprintf("add-quote-owner failed: attachment content type %q is not JSON; nothing changed", att.ContentType))
		return
	}
	body, err := fetchQuoteSetupAttachment(quoteSetupHTTPClient(), att.URL, att.Size)
	if err != nil {
		followupText(s, i, "add-quote-owner failed: "+err.Error()+"; nothing changed")
		return
	}
	setup, err := parseQuoteOwnerSetup(body)
	if err != nil {
		followupText(s, i, "add-quote-owner failed: "+err.Error())
		return
	}
	if _, exists := d.ss.strategyConfig(setup.Strategy.ID); exists {
		followupText(s, i, fmt.Sprintf("add-quote-owner failed: strategy %q already exists; nothing changed", setup.Strategy.ID))
		return
	}
	if !d.confirmDestructive(interactionUserID(i), setup.description()) {
		followupText(s, i, "Cancelled — no confirmation received; nothing changed.")
		return
	}
	wErr := d.mutateConfig(path, func(root map[string]json.RawMessage) error {
		return addQuoteOwnerToRoot(root, setup)
	})
	if wErr != nil {
		followupText(s, i, "add-quote-owner failed: "+wErr.Error())
		return
	}
	d.applyConfigChange(s, i, true, fmt.Sprintf("Added held quote owner `%s` (paper, sha256 %s, %s).", setup.Strategy.ID, setup.Digest, quoteEngineHoldReason))
}

func (d *DiscordNotifier) handleRemoveStrategy(s discordTransport, i *discordgo.InteractionCreate, opts []*discordgo.ApplicationCommandInteractionDataOption) {
	deferAck(s, i)
	if _, err := d.configOpsReady(); err != nil {
		followupText(s, i, err.Error())
		return
	}
	id := optionString(opts, "id", "")
	if id == "" {
		followupText(s, i, "usage: /go-trader-remove-strategy <id>")
		return
	}
	if reason := d.ss.removeStrategyRefusal(id); reason != "" {
		followupText(s, i, "Refused: "+reason)
		return
	}
	if !d.confirmDestructive(interactionUserID(i), fmt.Sprintf("Remove strategy `%s` from the config? It stops trading after restart. %s", id, removeStrategyHistoryNote)) {
		followupText(s, i, "Cancelled — no confirmation received.")
		return
	}
	wErr := d.ss.removeStrategyGuarded(id)
	if wErr != nil {
		followupText(s, i, "remove-strategy failed: "+wErr.Error())
		return
	}
	d.applyConfigChange(s, i, true, fmt.Sprintf("Removed strategy `%s`.", id))
}

func (d *DiscordNotifier) handlePaperClose(s discordTransport, i *discordgo.InteractionCreate, opts []*discordgo.ApplicationCommandInteractionDataOption) {
	deferAck(s, i)
	id := optionString(opts, "strategy", "")
	if id == "" {
		followupText(s, i, "usage: /go-trader-paper-close <strategy> [symbol]")
		return
	}
	if d.ss == nil || d.ss.state == nil || d.ss.mu == nil {
		followupText(s, i, "status server not ready")
		return
	}
	plan, marks, err := d.ss.preparePaperClose(id, optionString(opts, "symbol", ""))
	if err != nil {
		followupText(s, i, err.Error())
		return
	}
	userID := interactionUserID(i)
	if !d.confirmDestructive(userID, paperClosePrompt(plan, marks)) {
		followupText(s, i, "Cancelled — no confirmation received.")
		return
	}
	msg, err := d.ss.applyPaperClose("discord:"+userID, plan)
	if err != nil {
		followupText(s, i, err.Error())
		return
	}
	followupText(s, i, msg)
}

func (d *DiscordNotifier) handleAddPlatform(s discordTransport, i *discordgo.InteractionCreate, opts []*discordgo.ApplicationCommandInteractionDataOption) {
	name := optionString(opts, "name", "")
	guide, err := platformSetupGuide(name)
	if err != nil {
		respondEphemeral(s, i, err.Error())
		return
	}
	respondText(s, i, guide)
}

func (d *DiscordNotifier) handlePaperToLive(s discordTransport, i *discordgo.InteractionCreate, opts []*discordgo.ApplicationCommandInteractionDataOption) {
	deferAck(s, i)
	if _, err := d.configOpsReady(); err != nil {
		followupText(s, i, err.Error())
		return
	}
	id := optionString(opts, "strategy", "")
	if id == "" {
		followupText(s, i, "usage: /go-trader-paper-to-live <strategy>")
		return
	}
	if reason := d.ss.paperToLiveBlockedReason(id, false); reason != "" {
		followupText(s, i, "Refused: "+reason)
		return
	}
	note, err := d.ss.previewPaperToLive(id)
	if err != nil {
		followupText(s, i, "paper-to-live failed: "+err.Error())
		return
	}
	if !d.confirmDestructive(interactionUserID(i), fmt.Sprintf("⚠️ Switch strategy `%s` from PAPER to LIVE? After restart it places **real orders with real funds**. %s", id, note)) {
		followupText(s, i, "Cancelled — no confirmation received.")
		return
	}
	msg, err := d.ss.executePaperToLive(id)
	if err != nil {
		followupText(s, i, "paper-to-live failed: "+err.Error())
		return
	}
	d.applyConfigChange(s, i, true, msg)
}

func (d *DiscordNotifier) handleClearCashReconcile(s discordTransport, i *discordgo.InteractionCreate, opts []*discordgo.ApplicationCommandInteractionDataOption) {
	deferAck(s, i)
	id := optionString(opts, "strategy", "")
	if id == "" {
		followupText(s, i, "usage: /go-trader-clear-cash-reconcile <strategy>")
		return
	}
	if d.ss == nil || d.ss.state == nil || d.ss.mu == nil {
		followupText(s, i, "status server not ready")
		return
	}
	prompt := fmt.Sprintf(
		"Clear CashReconcileRequired for `%s`? This resumes live spot buys for that strategy. Only confirm after books match the venue — this command does not change virtual cash.",
		id,
	)
	if !d.confirmDestructive(interactionUserID(i), prompt) {
		followupText(s, i, "Cancelled — no confirmation received.")
		return
	}

	d.ss.mu.Lock()
	cash, cleared, err := clearCashReconcileRequiredForStrategy(d.ss.state, id)
	var saveErr error
	if err == nil && cleared && d.ss.stateDB != nil {
		saveErr = SaveStateWithStore(d.ss.state, d.ss.stateDB)
	}
	d.ss.mu.Unlock()

	if err != nil {
		followupText(s, i, err.Error())
		return
	}
	if !cleared {
		followupText(s, i, fmt.Sprintf("Strategy `%s` is not latched (cash=$%.4f) — nothing to clear.", id, cash))
		return
	}
	msg := fmt.Sprintf("Cleared CashReconcileRequired for `%s` (cash=$%.4f). Live buys may resume; virtual cash was not changed.", id, cash)
	if saveErr != nil {
		msg += " WARNING: in-memory clear succeeded but SaveState failed (" + saveErr.Error() + ") — latch may return on restart until the next successful save."
	}
	followupText(s, i, msg)
}

func (d *DiscordNotifier) handleClearOperatorClose(s discordTransport, i *discordgo.InteractionCreate, opts []*discordgo.ApplicationCommandInteractionDataOption) {
	deferAck(s, i)
	followupText(s, i, d.clearOperatorCloseCommand(interactionUserID(i), i.GuildID, opts))
}

func (d *DiscordNotifier) clearOperatorCloseCommand(invokerID, guildID string, opts []*discordgo.ApplicationCommandInteractionDataOption) string {
	if ok, reason := authorizeCommand(operatorCloseCommandName, invokerID, guildID, d.ownerID); !ok {
		return reason
	}
	if d.ss == nil || d.ss.state == nil || d.ss.mu == nil || d.ss.stateDB == nil {
		return "status server not ready"
	}
	ack, msg := prepareOperatorRequiredCloseAck(d.ss.state, d.ss.mu, optionString(opts, "strategy", ""), optionString(opts, "platform", ""))
	if ack == nil {
		return msg
	}
	if !d.confirmDestructive(invokerID, msg) {
		return "Cancelled: no confirmation received. The entry stays set and the reminder continues."
	}
	return applyOperatorRequiredCloseAck(d.ss.state, d.ss.mu, d.ss.stateDB, invokerID, *ack)
}

func (d *DiscordNotifier) handleResolveEntry(s discordTransport, i *discordgo.InteractionCreate, opts []*discordgo.ApplicationCommandInteractionDataOption) {
	deferAck(s, i)
	followupText(s, i, d.resolveEntryCommand(interactionUserID(i), i.GuildID, opts))
}

func (d *DiscordNotifier) resolveEntryCommand(invokerID, guildID string, opts []*discordgo.ApplicationCommandInteractionDataOption) string {
	if ok, reason := authorizeCommand(entryOperatorCommandName, invokerID, guildID, d.ownerID); !ok {
		return reason
	}
	if d.ss == nil || d.ss.state == nil || d.ss.mu == nil || d.ss.stateDB == nil {
		return "status server not ready"
	}
	deps := entryOperatorDeps{state: d.ss.state, mu: d.ss.mu, store: d.ss.stateDB, strategy: d.ss.strategyConfig}
	return resolveEntryAttemptByOperator(deps, invokerID, optionString(opts, "strategy", ""), optionString(opts, "attempt", "")).Message
}

func (d *DiscordNotifier) handleResolveRobinhoodOrder(s discordTransport, i *discordgo.InteractionCreate, opts []*discordgo.ApplicationCommandInteractionDataOption) {
	deferAck(s, i)
	if release := optionString(opts, "release", ""); release != "" {
		followupText(s, i, d.attestRobinhoodReleaseCommand(interactionUserID(i), i.GuildID, release, opts))
		return
	}
	followupText(s, i, d.resolveRobinhoodOrderCommand(interactionUserID(i), i.GuildID, opts))
}

func (d *DiscordNotifier) attestRobinhoodReleaseCommand(invokerID, guildID, release string, opts []*discordgo.ApplicationCommandInteractionDataOption) string {
	if ok, reason := authorizeCommand(robinhoodOperatorCommandName, invokerID, guildID, d.ownerID); !ok {
		return reason
	}
	if release != robinhoodAttestReleaseChoice {
		return fmt.Sprintf("refused: release %q is not %s", release, robinhoodAttestReleaseChoice)
	}
	if optionString(opts, "order", "") != "" {
		return "refused: an attested release applies only to an attempt with no venue order id; run the command with the order id and no release option"
	}
	if d.ss == nil || d.ss.state == nil || d.ss.mu == nil || d.ss.stateDB == nil {
		return "status server not ready"
	}
	deps := robinhoodEmergencyDeps{store: d.ss.stateDB, state: d.ss.state, mu: d.ss.mu}
	strategyID, attemptID := optionString(opts, "strategy", ""), optionString(opts, "attempt", "")
	checked, msg := prepareRobinhoodAttestedRelease(deps, d.ss.strategyConfig, strategyID, attemptID, time.Now())
	if checked == nil {
		return msg
	}
	if !d.confirmDestructive(invokerID, msg) {
		return "Cancelled: no confirmation received. The attempt stays held."
	}
	return releaseRobinhoodAttemptByAttestation(deps, invokerID, strategyID, attemptID, *checked, time.Now())
}

func (d *DiscordNotifier) resolveRobinhoodOrderCommand(invokerID, guildID string, opts []*discordgo.ApplicationCommandInteractionDataOption) string {
	if ok, reason := authorizeCommand(robinhoodOperatorCommandName, invokerID, guildID, d.ownerID); !ok {
		return reason
	}
	if d.ss == nil || d.ss.state == nil || d.ss.mu == nil || d.ss.stateDB == nil {
		return "status server not ready"
	}
	deps := robinhoodEmergencyDeps{store: d.ss.stateDB, state: d.ss.state, mu: d.ss.mu}
	return resolveRobinhoodAttemptByOperator(deps, d.ss.strategyConfig, optionString(opts, "strategy", ""), optionString(opts, "attempt", ""), optionString(opts, "order", ""), time.Now())
}

func subcommandOptions(data discordgo.ApplicationCommandInteractionData) (string, []*discordgo.ApplicationCommandInteractionDataOption) {
	for _, o := range data.Options {
		if o.Type == discordgo.ApplicationCommandOptionSubCommand {
			return o.Name, o.Options
		}
	}
	return "", data.Options
}

func (d *DiscordNotifier) handleResolveRobinhoodAccount(s discordTransport, i *discordgo.InteractionCreate, opts []*discordgo.ApplicationCommandInteractionDataOption) {
	deferAck(s, i)
	followupText(s, i, d.resolveRobinhoodAccountCommand(interactionUserID(i), i.GuildID, opts))
}

var robinhoodAccountFetcher RobinhoodPositionsFetcher = defaultRobinhoodPositionsFetcher

func (d *DiscordNotifier) robinhoodAccountResolveDeps() (robinhoodAccountResolveDeps, bool) {
	if d.ss == nil || d.ss.state == nil || d.ss.mu == nil || d.ss.stateDB == nil {
		return robinhoodAccountResolveDeps{}, false
	}
	ss := d.ss
	reads := currentBinanceUSReadSelection()
	return robinhoodAccountResolveDeps{
		store:  ss.stateDB,
		state:  ss.state,
		mu:     ss.mu,
		lookup: ss.strategyConfig,
		cfgs: func() []StrategyConfig {
			ss.strategiesMu.RLock()
			defer ss.strategiesMu.RUnlock()
			return append([]StrategyConfig(nil), ss.strategies...)
		},
		fetcher: robinhoodAccountFetcher,
		mark:    func(coin string) (float64, error) { return defaultRobinhoodReleaseMark(reads, coin) },
	}, true
}

func (d *DiscordNotifier) resolveRobinhoodAccountCommand(invokerID, guildID string, opts []*discordgo.ApplicationCommandInteractionDataOption) string {
	if ok, reason := authorizeCommand(robinhoodAccountCommandName, invokerID, guildID, d.ownerID); !ok {
		return reason
	}
	deps, ok := d.robinhoodAccountResolveDeps()
	if !ok {
		return "status server not ready"
	}
	res, prompt := prepareRobinhoodAccountResolution(deps, optionString(opts, "strategy", ""), optionString(opts, "action", ""))
	if res == nil {
		return prompt
	}
	if !d.confirmDestructive(invokerID, prompt) {
		return "Cancelled: no confirmation received. The book stays held."
	}
	return applyRobinhoodAccountResolution(deps, invokerID, *res, time.Now())
}
