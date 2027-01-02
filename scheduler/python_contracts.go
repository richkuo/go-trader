package main

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type pythonContractUse int

const (
	pythonContractRequired pythonContractUse = iota
	pythonContractOptional
)

func (u pythonContractUse) String() string {
	if u == pythonContractOptional {
		return "optional"
	}
	return "required"
}

type pythonContractKey struct {
	Script    string
	Operation string
}

func (k pythonContractKey) String() string { return k.Script + " " + k.Operation }

type pythonContractReason struct {
	Why      string
	Strategy string
}

type pythonContract struct {
	Key        pythonContractKey
	Use        pythonContractUse
	Unverified bool
	Probes     []pythonProbe
	Reasons    []pythonContractReason
}

const pythonContractReasonStrategies = 5

func (c pythonContract) reasonText() string {
	var whys []string
	ids := map[string][]string{}
	for _, r := range c.Reasons {
		if !slices.Contains(whys, r.Why) {
			whys = append(whys, r.Why)
		}
		if r.Strategy != "" && !slices.Contains(ids[r.Why], r.Strategy) {
			ids[r.Why] = append(ids[r.Why], r.Strategy)
		}
	}
	slices.Sort(whys)
	out := make([]string, len(whys))
	for i, why := range whys {
		out[i] = why
		names := ids[why]
		slices.Sort(names)
		if len(names) == 0 {
			continue
		}
		more := ""
		if extra := len(names) - pythonContractReasonStrategies; extra > 0 {
			names, more = names[:pythonContractReasonStrategies], fmt.Sprintf(" and %d more", extra)
		}
		out[i] += " [" + strings.Join(names, ", ") + more + "]"
	}
	return strings.Join(out, "; ")
}

type pythonContractSet map[pythonContractKey]*pythonContract

func (s pythonContractSet) merge(c pythonContract) {
	if pythonContractOmitted(c.Key) {
		return
	}
	have := s[c.Key]
	if have == nil {
		have = &pythonContract{Key: c.Key, Use: c.Use, Unverified: c.Unverified}
		s[c.Key] = have
	}
	have.Use = min(have.Use, c.Use)
	have.Unverified = have.Unverified && c.Unverified
	for _, p := range c.Probes {
		if !slices.ContainsFunc(have.Probes, p.equal) {
			have.Probes = append(have.Probes, p)
		}
	}
	for _, r := range c.Reasons {
		if !slices.Contains(have.Reasons, r) {
			have.Reasons = append(have.Reasons, r)
		}
	}
}

func (s pythonContractSet) with(other pythonContractSet) pythonContractSet {
	out := pythonContractSet{}
	for _, from := range []pythonContractSet{s, other} {
		for _, c := range from.list() {
			out.merge(c)
		}
	}
	return out
}

func (s pythonContractSet) list(uses ...pythonContractUse) []pythonContract {
	var out []pythonContract
	for _, c := range s {
		if len(uses) == 0 || slices.Contains(uses, c.Use) {
			out = append(out, *c)
		}
	}
	slices.SortFunc(out, func(a, b pythonContract) int {
		return cmp.Or(cmp.Compare(a.Use, b.Use), strings.Compare(a.Key.Script, b.Key.Script), strings.Compare(a.Key.Operation, b.Key.Operation))
	})
	return out
}

func (s pythonContractSet) addedTo(current pythonContractSet) pythonContractSet {
	out := pythonContractSet{}
	for key, c := range s {
		have := current[key]
		if have == nil || c.Use < have.Use || c.Unverified != have.Unverified ||
			slices.ContainsFunc(c.Probes, func(p pythonProbe) bool { return !slices.ContainsFunc(have.Probes, p.equal) }) {
			out[key] = c
		}
	}
	return out
}

func (s pythonContractSet) lines() []string {
	required, optional := s.list(pythonContractRequired), s.list(pythonContractOptional)
	out := []string{fmt.Sprintf("[python-contracts] required=%d optional=%d", len(required), len(optional))}
	for _, c := range append(required, optional...) {
		out = append(out, fmt.Sprintf("[python-contracts] %s: %s (%s)", c.Use, c.Key, c.reasonText()))
	}
	return out
}

const (
	pythonOpCheck               = "check"
	pythonOpCheckRegimeOverride = "check_regime_override"
	pythonOpCheckRegimeSide     = "check_regime_side"
	pythonOpCheckCalendar       = "check_option_calendar"
)

var pythonOperationFlags = map[string]string{
	"--execute":              "execute",
	"--update-stop-loss":     "update_stop_loss",
	"--sync-protection":      "sync_protection",
	"--limit-open":           "limit_open",
	"--cancel-order":         "cancel_order",
	"--list-open-order-oids": "list_open_orders",
	"--limit-status":         "limit_status",
	"--recover-entry":        "recover_entry",
	"--fetch-atr":            "fetch_atr",
	"--batch-check":          "batch_check",
	"--quote-place":          "quote_place",
	"--quote-cancel":         "quote_cancel",
	"--quote-status":         "quote_status",
	"--quote-recover":        "quote_recover",
	"--quote-position":       "quote_position",
	"--okx-stop":             "stop",
}

const (
	pythonPriceScript        = "shared_scripts/check_price.py"
	pythonBalanceScript      = "shared_scripts/check_balance.py"
	pythonFuturesMarksScript = "shared_scripts/fetch_futures_marks.py"
	pythonPreviewScript      = "shared_scripts/simulate_strategy.py"
	pythonTuningScript       = "backtest/tune_live.py"
	pythonBacktestScript     = "backtest/run_backtest.py"
	pythonDriftScript        = "backtest/ledger_drift_run.py"
)

type pythonHelperScript struct {
	Script    string
	Use       pythonContractUse
	Operation func(args []string) string
}

func pythonFixedOperation(name string) func([]string) string {
	return func([]string) string { return name }
}

func pythonFlaggedOperation(flag, with, without string) func([]string) string {
	return func(args []string) string {
		if slices.Contains(args, flag) {
			return with
		}
		return without
	}
}

func pythonScopedOperation(name string, flags ...string) func([]string) string {
	return func(args []string) string {
		out := name
		for _, flag := range flags {
			if v := pythonArgValue(args, flag); v != "" {
				out += "_" + strings.ToLower(v)
			}
		}
		return out
	}
}

func pythonArgValue(args []string, flag string) string {
	for i, a := range args {
		if v, ok := strings.CutPrefix(a, flag+"="); ok {
			return v
		}
		if a == flag && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

var pythonHelperScripts = func() map[string]pythonHelperScript {
	out := map[string]pythonHelperScript{}
	for _, h := range []pythonHelperScript{
		{regimeCheckScript, pythonContractRequired, pythonScopedOperation("regime_bundle", "--platform", "--asset-class")},
		{uiCandlesScript, pythonContractRequired, func(args []string) string {
			if pythonArgValue(args, "--type") == "options" {
				return "options_candles"
			}
			return "candles"
		}},
		{pythonPriceScript, pythonContractRequired, pythonFixedOperation("prices")},
		{pythonBalanceScript, pythonContractRequired, pythonScopedOperation("balance", "--platform")},
		{pythonFuturesMarksScript, pythonContractRequired, pythonFixedOperation("marks")},
		{optionMarksScript, pythonContractRequired, pythonScopedOperation("marks", "--platform")},
		{hyperliquidLiveCloseScript, pythonContractRequired, pythonFixedOperation("close_position")},
		{hlUserFillsScript, pythonContractRequired, pythonFixedOperation("user_fills")},
		{hlAgentStatusScript, pythonContractRequired, pythonFixedOperation("wallet_status")},
		{okxLiveCloseScript, pythonContractRequired, pythonFixedOperation("close_position")},
		{okxFetchPositionsScript, pythonContractRequired, pythonFlaggedOperation("--strict", "positions_strict", "positions")},
		{okxBalanceScript, pythonContractRequired, pythonFixedOperation("balance")},
		{okxFetchBillsScript, pythonContractRequired, pythonFixedOperation("bills")},
		{topstepLiveCloseScript, pythonContractRequired, pythonFixedOperation("close_position")},
		{topstepFetchPositionsScript, pythonContractRequired, pythonFixedOperation("positions")},
		{topstepBalanceScript, pythonContractRequired, pythonFixedOperation("balance")},
		{topstepFillsScript, pythonContractRequired, pythonFixedOperation("fills")},
		{pythonPreviewScript, pythonContractOptional, pythonFixedOperation("preview")},
		{tradeFeedbackMetaScript, pythonContractOptional, pythonFlaggedOperation("--improvement-allowlist", "improvement_metadata", "tuner_metadata")},
		{pythonTuningScript, pythonContractOptional, pythonFixedOperation("tuning")},
		{pythonBacktestScript, pythonContractOptional, pythonFixedOperation("backtest")},
		{pythonDriftScript, pythonContractOptional, pythonFixedOperation("drift")},
		{tradeFeedbackValidatorScript, pythonContractOptional, pythonFixedOperation("trade_mark_analysis")},
		{improvementScript, pythonContractOptional, pythonFixedOperation("improvement_analysis")},
		{llmEntryAnalysisScript, pythonContractOptional, pythonFixedOperation("entry_review")},
		{diMomentumScript, pythonContractOptional, pythonFixedOperation("momentum")},
	} {
		out[filepath.Base(h.Script)] = h
	}
	return out
}()

func pythonContractKeyFor(script string, args []string) (pythonContractKey, pythonContractUse) {
	script = strings.TrimSpace(script)
	if h, ok := pythonHelperScripts[filepath.Base(script)]; ok {
		key := pythonContractKey{h.Script, h.Operation(args)}
		if key.Operation == "options_candles" {
			return key, pythonContractOptional
		}
		return key, h.Use
	}
	key := pythonContractKey{filepath.Clean(script), pythonOpCheck}
	for _, a := range args {
		if op := pythonOperationFlags[a]; op != "" {
			key.Operation = op
			break
		}
	}
	return key, pythonContractRequired
}

type pythonContractBuilder struct {
	cfg     *Config
	set     pythonContractSet
	goOnly  map[string]bool
	bundles map[regimeBundleKey][]string
}

func (b pythonContractBuilder) add(script, strategy, why string, probes ...pythonProbe) {
	key, use := pythonContractKeyFor(script, probes[0].Argv)
	b.set.merge(pythonContract{Key: key, Use: use, Probes: probes, Reasons: []pythonContractReason{{why, strategy}}})
}

func (b pythonContractBuilder) named(script, operation, strategy, why string, probes ...pythonProbe) {
	key := pythonContractKey{filepath.Clean(strings.TrimSpace(script)), operation}
	b.set.merge(pythonContract{Key: key, Probes: probes, Reasons: []pythonContractReason{{why, strategy}}})
}

func (b pythonContractBuilder) operations(script, builtin, strategy, why string, probes ...pythonProbe) {
	for _, p := range probes {
		key, use := pythonContractKeyFor(script, p.Argv)
		c := pythonContract{Key: key, Use: use, Probes: []pythonProbe{p}, Reasons: []pythonContractReason{{why, strategy}}}
		if filepath.Base(key.Script) != builtin {
			c.Unverified, c.Probes = true, nil
		}
		b.set.merge(c)
	}
}

func pythonContractsForConfig(cfg *Config) pythonContractSet {
	b := pythonContractBuilder{cfg: cfg, set: pythonContractSet{}, goOnly: map[string]bool{}, bundles: map[regimeBundleKey][]string{}}
	if cfg == nil {
		return b.set
	}
	for _, sc := range cfg.Strategies {
		b.goOnly[sc.ID] = strategyEngineByConfig(sc, cfg).alwaysDecidesInGo()
		if req, ok := strategyRegimeBundleRequest(sc, cfg.Regime); ok {
			b.bundles[req.Key] = append(b.bundles[req.Key], sc.ID)
		}
	}
	for _, sc := range cfg.Strategies {
		b.checks(sc)
		b.regimeBundle(sc)
		b.candles(sc)
		b.balance(sc)
		switch {
		case sc.Platform == "hyperliquid":
			b.hyperliquid(sc)
		case sc.Platform == "okx":
			b.okx(sc)
		case sc.Type == "futures":
			b.topstep(sc)
		case strategyEngineIBKROptions(sc) && !strategyEngineVenueInGo(sc, cfg.Regime):
			b.add(optionMarksScript, sc.ID, "option marks run in Python", pythonDocumentProbe(optionMarksContract, ibkrOptionMarksProbeArgv...))
		}
		if binanceUSReadingStrategy(sc) && binanceUSClientReads(cfg) != binanceUSReadsGo {
			b.prices(sc.ID)
		}
	}
	b.batches()
	b.tools()
	return b.set
}

func (b pythonContractBuilder) prices(strategy string) {
	b.add(pythonPriceScript, strategy, "Binance US prices are read in Python", pythonDocumentProbe("price_batch_v1", "--probe-only"))
}

func (b pythonContractBuilder) futuresMarks(strategy string) {
	b.add(pythonFuturesMarksScript, strategy, "futures marks run in Python", pythonDocumentProbe("futures_marks_v1", "--probe-only"))
}

func (b pythonContractBuilder) inGo(sc StrategyConfig) bool {
	return b.goOnly[sc.ID]
}

func (b pythonContractBuilder) checks(sc StrategyConfig) {
	if strings.TrimSpace(sc.Script) == "" || quoteOwnedStrategy(sc) || b.inGo(sc) {
		return
	}
	const why = "the strategy check can run in Python"
	probes := []pythonProbe{pythonExitProbe(probeArgv...), pythonExitProbe(probeCompositeArgv...)}
	builtinHL := filepath.Base(sc.Script) == "check_hyperliquid.py"
	if builtinHL {
		probes = append(probes, pythonExitProbe(hyperliquidMarketCheckProbeArgv...), pythonExitProbe(hyperliquidMarketCheckCompositeProbeArgv...))
	}
	b.add(sc.Script, sc.ID, why, probes...)
	if sc.RegimeOverrideAllowed {
		b.named(sc.Script, pythonOpCheckRegimeOverride, sc.ID, "the strategy allows a regime override", regimeOverrideProbes()...)
	}
	if sc.RegimeSide && builtinHL {
		b.named(sc.Script, pythonOpCheckRegimeSide, sc.ID, "the strategy takes its side from the regime", regimeSideProbes()...)
	}
	if strategyEngineIBKROptions(sc) {
		b.named(sc.Script, pythonOpCheckCalendar, sc.ID, "the check gets the option calendar", pythonDocumentProbe(optionCalendarContract, optionCalendarProbeArgv("ibkr")...))
	}
}

func (b pythonContractBuilder) regimeBundle(sc StrategyConfig) {
	norm := sc
	restManual := false
	if sc.Type == "manual" {
		norm = manualRegimeStrategy(sc)
		restManual = !b.cfg.marketFeedDeadlineScheduled()
	}
	req, ok := strategyRegimeBundleRequest(norm, b.cfg.Regime)
	if !ok || b.inGo(sc) && !restManual {
		return
	}
	argv := regimeBundleProbeArgv(req.Key.Platform, req.Key.AssetClass, false)
	probes := []pythonProbe{pythonExitProbe(argv...)}
	if req.Key.Platform == "hyperliquid" {
		probes = append(probes, pythonExitProbe(regimeBundleProbeArgv(req.Key.Platform, "", true)...))
	}
	b.add(regimeCheckScript, sc.ID, "the regime bundle can run in Python", probes...)
	for _, peer := range b.bundles[req.Key] {
		if b.goOnly[peer] {
			b.add(regimeCheckScript, peer, "the strategy shares a regime bundle that can run in Python", probes...)
		}
	}
}

func (b pythonContractBuilder) candles(sc StrategyConfig) {
	switch {
	case !diagnosticsUsesCandleScript(b.cfg, sc) && sc.Type != "options":
	case sc.Type == "options" && sc.Platform == markVenueRobinhood:
		b.add(uiCandlesScript, sc.ID, "diagnostics of an assigned option read candles in Python", pythonExitProbe(fetchCandlesRobinhoodStockProbeArgv...))
	case sc.Type == "options":
		b.add(uiCandlesScript, sc.ID, "diagnostics of an assigned option read candles in Python", pythonExitProbe(fetchCandlesOptionsProbeArgv...))
	default:
		b.add(uiCandlesScript, sc.ID, "trade diagnostics read candles in Python", pythonExitProbe(fetchCandlesProbeArgv...))
	}
}

func (b pythonContractBuilder) balance(sc StrategyConfig) {
	if sc.CapitalPct <= 0 || sc.Platform == "hyperliquid" || sc.Platform == "robinhood" {
		return
	}
	b.add(pythonBalanceScript, sc.ID, "capital_pct reads the account balance in Python", pythonDocumentProbe("platform_balance_v1", "--platform="+sc.Platform, "--probe-only"))
}

func hlAccountExceptionText() string {
	switch hlReadAccountException() {
	case "":
		return ""
	case hlReadExceptionAccount:
		return "HYPERLIQUID_ACCOUNT_ADDRESS is not set in this process"
	}
	return "HYPERLIQUID_ACCOUNT_ADDRESS is not a valid address in this process"
}

func hlPythonReadReason(cfg *Config, script string, account bool) string {
	switch {
	case hyperliquidClientReads(cfg) != hlReadsGo:
		return "Hyperliquid reads run in Python"
	case hlReadScriptCustom(script):
		return "the strategy has a custom script"
	case account && hlAccountExceptionText() != "":
		return hlAccountExceptionText()
	}
	return ""
}

func hlPythonOrderReason(cfg *Config, script string, account bool) string {
	if hyperliquidClientReads(cfg) == hlReadsGo && hyperliquidClientOrders(cfg) != hlReadsGo {
		return "Hyperliquid orders run in Python"
	}
	return hlPythonReadReason(cfg, script, account)
}

func (b pythonContractBuilder) hyperliquid(sc StrategyConfig) {
	if strings.TrimSpace(sc.Script) == "" {
		return
	}
	const builtin = "check_hyperliquid.py"
	if why := hlPythonReadReason(b.cfg, sc.Script, false); why != "" {
		b.operations(sc.Script, builtin, sc.ID, why, pythonExitProbe(fetchATRProbeArgv...))
	}
	live := hyperliquidIsLive(sc.Args)
	reads, orders := hlPythonReadReason(b.cfg, sc.Script, live), hlPythonOrderReason(b.cfg, sc.Script, live)
	if quoteOwnedStrategy(sc) {
		for i, argv := range quoteProbeArgvs {
			why := orders
			if i >= quoteOrderProbeArgvs {
				why = reads
			}
			if why != "" {
				b.operations(sc.Script, builtin, sc.ID, why, pythonExitProbe(argv...))
			}
		}
	}
	if !live {
		return
	}
	if reads != "" {
		b.operations(sc.Script, builtin, sc.ID, reads, pythonExitProbe(listOpenOrdersProbeArgv...), pythonExitProbe(limitStatusProbeArgv...), pythonExitProbe(recoverEntryProbeArgv...))
		b.add(hlUserFillsScript, sc.ID, reads, pythonDocumentProbe("hl_user_fills_v1", "--since-ms=1", "--probe-only"))
	}
	if orders != "" {
		b.operations(sc.Script, builtin, sc.ID, orders, pythonExitProbe(executeProbeArgv...), pythonDocumentProbe("hl_update_stop_loss_v1", updateStopLossProbeArgv...),
			pythonExitProbe(syncProtectionProbeArgv...), pythonExitProbe(limitOpenProbeArgv...), pythonExitProbe(cancelOrderProbeArgv...))
		b.add(hyperliquidLiveCloseScript, sc.ID, orders, pythonExitProbe(sizedCloseProbeArgv...))
	}
	if hyperliquidClientOrders(b.cfg) != hlReadsGo {
		b.add(hlAgentStatusScript, sc.ID, "the API wallet check runs in Python", pythonExitProbe(hlAgentStatusProbeArgv...))
	}
}

func (b pythonContractBuilder) okx(sc StrategyConfig) {
	if okxPerpsStrategy(sc) && okxStopWanted(sc) {
		b.okxStop(sc.ID, "the strategy has an OKX stop")
	}
	if sc.Type == "options" || !okxIsLive(sc.Args) {
		return
	}
	const why = "live OKX runs in Python"
	b.operations(sc.Script, "check_okx.py", sc.ID, why, pythonExitProbe(okxExecuteProbeArgv...), pythonExitProbe(okxRecoverEntryProbeArgv...))
	if sc.Type == "perps" {
		b.add(okxFetchPositionsScript, sc.ID, why, pythonDocumentProbe(okxStrictPositionsContract, okxStrictPositionsProbeArgv...))
	}
	b.add(okxFetchPositionsScript, sc.ID, why, pythonDocumentProbe("okx_positions_v1", "--probe-only"))
	b.add(okxLiveCloseScript, sc.ID, why, pythonDocumentProbe("okx_close_position_v1", "--symbol=BTC", "--mode=live", "--sz=0.01", "--probe-only"))
	b.add(okxBalanceScript, sc.ID, why, pythonDocumentProbe("okx_balance_v1", "--probe-only"))
	b.add(okxFetchBillsScript, sc.ID, why, pythonDocumentProbe("okx_bills_v1", "--since-ms=1", "--probe-only"))
}

func (b pythonContractBuilder) okxStop(strategy, why string) {
	b.add(okxStopScript, strategy, why, pythonDocumentProbe(okxStopContract, okxStopProbeArgv...))
}

func (b pythonContractBuilder) topstep(sc StrategyConfig) {
	b.futuresMarks(sc.ID)
	if !topstepIsLive(sc.Args) {
		return
	}
	const why = "live TopStep runs in Python"
	b.operations(sc.Script, "check_topstep.py", sc.ID, why, pythonDocumentProbe("topstep_execute_v1", topstepExecuteProbeArgv...))
	b.add(topstepLiveCloseScript, sc.ID, why, pythonDocumentProbe("topstep_close_position_v1", "--symbol=ES", "--mode=live", "--probe-only"))
	b.add(topstepFetchPositionsScript, sc.ID, why, pythonDocumentProbe("topstep_positions_v1", "--probe-only"))
	b.add(topstepBalanceScript, sc.ID, why, pythonDocumentProbe("topstep_balance_v1", "--probe-only"))
	b.add(topstepFillsScript, sc.ID, why, pythonDocumentProbe("topstep_fills_v1", "--since-ms=1", "--probe-only"))
}

func (b pythonContractBuilder) batches() {
	if !hyperliquidBatchEnabled() {
		return
	}
	for _, group := range partitionHyperliquidBatchGroups(b.cfg.Strategies, b.cfg) {
		members := slices.DeleteFunc(slices.Clone(group.Members), b.inGo)
		if len(members) < 2 {
			continue
		}
		for _, sc := range members {
			b.add(hyperliquidCheckScript, sc.ID, "a shared candle check can run in Python", pythonExitProbe(hyperliquidBatchProbeArgv...))
		}
	}
}

func (b pythonContractBuilder) tools() {
	if len(uniqueCheckScripts(b.cfg)) == 0 {
		return
	}
	b.add(pythonPreviewScript, "", "dashboard strategy preview", pythonExitProbe(simulateStrategyProbeArgv...))
	b.add(tradeFeedbackMetaScript, "", "dashboard strategy parameters", pythonExitProbe(strategyTunerSchemaProbeArgv...))
	b.add(tradeFeedbackMetaScript, "", "strategy improvement parameters",
		pythonDocumentProbe("improvement_allowlist_v1", "--improvement-allowlist", "--config", "probe.json", "--strategy-id", "probe", "--probe-only"))
	b.add(pythonTuningScript, "", "dashboard tuning runs", pythonDocumentProbe("tune_live_v1", tuneLiveProbeArgv...))
	b.add(pythonBacktestScript, "", "Discord backtest command",
		pythonDocumentProbe("run_backtest_v1", "--strategy", "sma_crossover", "--symbol", "BTC/USDT", "--timeframe", "1h", "--mode", "single", "--probe-only"))
	b.add(pythonDriftScript, "", "backtest drift runs", pythonDocumentProbe("ledger_drift_plan_v1", "plan", "--strategy-dir", "probe", "--frozen-dir", "probe", "--probe-only"),
		pythonDocumentProbe("ledger_drift_compare_v1", "compare", "--strategy-dir", "probe", "--probe-only"))
	paidSend := []string{"--model", "probe", "--effort", "low", "--timeout-s", "1", "--probe-only"}
	identity := []string{"--config", "probe.json", "--expected-config-sha256", "probe"}
	b.add(tradeFeedbackValidatorScript, "", "trade mark analysis", pythonDocumentProbe("trade_mark_analysis_v1", append([]string{paidAnalysisReadyArg}, paidSend...)...),
		pythonDocumentProbe("trade_mark_analysis_v1", "--validate-only", "--probe-only"))
	b.add(improvementScript, "", "strategy improvement analysis", pythonDocumentProbe("strategy_improvement_analysis_v1", slices.Concat([]string{paidAnalysisReadyArg}, identity, paidSend)...),
		pythonDocumentProbe("strategy_improvement_analysis_v1", slices.Concat([]string{"--validate-only"}, identity, []string{"--probe-only"})...))
	if modelCallsNeedReviewScript(b.cfg) {
		b.add(llmEntryAnalysisScript, "", "entry reviews run in Python", pythonExitProbe(llmReviewProbeArgv...))
	}
	if anyStrategyUsesDIMomentum(b.cfg) && b.cfg.diMomentumEngine().Engine != supportJobEngineGo {
		b.add(diMomentumScript, "", "momentum warnings run in Python", pythonMomentumProbe)
	}
}

func pythonContractsFromState(cfg *Config, state *AppState, mu *sync.RWMutex, store *StateStore) pythonContractSet {
	b := pythonContractBuilder{cfg: cfg, set: pythonContractSet{}}
	recover := func(strategy, provider, script, fallback string) {
		if script = strings.TrimSpace(script); script == "" {
			script = strings.TrimSpace(fallback)
		}
		const why = "a saved order needs recovery"
		switch {
		case script == "":
		case provider == entryProviderOKX:
			b.operations(script, "check_okx.py", strategy, why, pythonExitProbe(okxRecoverEntryProbeArgv...))
		case hlPythonReadReason(cfg, script, true) != "":
			b.operations(script, "check_hyperliquid.py", strategy, why, pythonExitProbe(recoverEntryProbeArgv...))
		}
	}
	scripts := map[string]string{}
	for _, sc := range cfg.Strategies {
		scripts[sc.ID] = sc.Script
	}
	if store != nil {
		intents, err := store.unresolvedHLSendIntents()
		if err != nil {
			fmt.Printf("[python-contracts] WARN: the saved order records cannot be read, so their recovery scripts are not checked: %v\n", err)
		}
		for _, in := range intents {
			if req, err := parseHLSendRequest(in); err == nil {
				recover(in.StrategyID, entryProviderHyperliquid, req.Entry.Script, scripts[in.StrategyID])
			}
		}
	}
	mu.RLock()
	defer mu.RUnlock()
	plan := buildPricePlan(cfg.Strategies, state, binanceUSReadSelection{})
	if len(plan.symbols(laneBinanceUS)) > 0 && binanceUSClientReads(cfg) != binanceUSReadsGo {
		b.prices("")
	}
	if len(plan.symbols(laneFutures)) > 0 {
		b.futuresMarks("")
	}
	for _, id := range slices.Sorted(maps.Keys(state.Strategies)) {
		s := state.Strategies[id]
		if s == nil {
			continue
		}
		if s.OKXProtection.unresolved() {
			b.okxStop(id, "the state holds an OKX stop")
		}
		if s.EntryGuard == nil {
			continue
		}
		for _, in := range s.EntryGuard.Intents {
			if !in.unresolved() {
				continue
			}
			if req, err := parseEntryIntentRequest(in); err == nil {
				recover(id, in.Provider, req.Script, scripts[id])
			}
		}
	}
	return b.set
}

var pythonOptionalOperationsThatRefuse = []string{"preview", "tuner_metadata", "entry_review", "options_candles"}

func (s pythonContractSet) optional(refuse bool) []pythonContract {
	return slices.DeleteFunc(s.list(pythonContractOptional), func(c pythonContract) bool {
		return slices.Contains(pythonOptionalOperationsThatRefuse, c.Key.Operation) != refuse
	})
}

var pythonContractOmitted = func(pythonContractKey) bool { return false }

type pythonContractGeneration struct {
	Set   pythonContractSet
	Known map[pythonContractKey]bool
}

const pythonContractNoticeWait = 5 * time.Second

type pythonContractGuard struct {
	active   atomic.Pointer[pythonContractGeneration]
	reported sync.Map
	notify   atomic.Pointer[func(string)]
	sending  sync.WaitGroup
}

var pythonContracts pythonContractGuard

func (g *pythonContractGuard) bind(notify func(string)) { g.notify.Store(&notify) }

func (g *pythonContractGuard) warnInBackground(ctx context.Context, contracts []pythonContract) {
	g.sending.Go(func() { g.warn(ctx, contracts) })
}

func (g *pythonContractGuard) warn(ctx context.Context, contracts []pythonContract) {
	var notify func(string)
	if bound := g.notify.Load(); bound != nil {
		notify = *bound
	}
	warnPythonContracts(ctx, contracts, notify)
}

func (g *pythonContractGuard) waitSent(limit time.Duration) {
	done := make(chan struct{})
	go func() {
		g.sending.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(limit):
	}
}

func (g *pythonContractGuard) current() pythonContractSet {
	if gen := g.active.Load(); gen != nil {
		return gen.Set
	}
	return pythonContractSet{}
}

func (g *pythonContractGuard) publish(set pythonContractSet) {
	next := &pythonContractGeneration{Set: set, Known: map[pythonContractKey]bool{}}
	if prev := g.active.Load(); prev != nil {
		for key := range prev.Known {
			next.Known[key] = true
		}
	}
	for key := range set {
		next.Known[key] = true
	}
	g.active.Store(next)
}

func admitPythonLaunch(script string, args []string) {
	gen := pythonContracts.active.Load()
	if gen == nil {
		return
	}
	key, use := pythonContractKeyFor(script, args)
	if gen.Known[key] || use == pythonContractOptional {
		return
	}
	pythonContracts.reportMissed(key)
}

func (g *pythonContractGuard) reportMissed(key pythonContractKey) {
	if _, seen := g.reported.LoadOrStore(key, true); seen {
		return
	}
	msg := fmt.Sprintf("%s was started, but the startup and reload checks did not list it, so its Python contract was never checked. The launch continues through its usual safeguards and nothing is sent again. Report this message as a defect.", key)
	fmt.Printf("[python-contracts] CRITICAL: %s\n", msg)
	notify := g.notify.Load()
	if notify == nil {
		return
	}
	g.sending.Go(func() { (*notify)("**Python contract missed** " + msg) })
}

func (p pythonProbe) equal(other pythonProbe) bool {
	return p.Expect == other.Expect && slices.Equal(p.Argv, other.Argv) && bytes.Equal(p.Stdin, other.Stdin)
}
