package main

import (
	"sort"
)

var probeArgv = []string{
	"probe", "BTC", "1h",
	"--strategy-refs", `{"open":{"name":"probe","params":{}},"closes":[{"name":"probe_close","params":{}}]}`,
	"--mark-price=0",
	"--ohlcv-limit", "200",
	"--regime-windows-spec-json", `{"default":{"classifier":"adx","period":14,"adx_threshold":20}}`,
	"--regime-atr-window", "",
	"--regime-payload-json", `{"default":{"regime":"trending_up","score":0.5,"classifier":"adx","metrics":{"adx":25.0,"plus_di":20.0,"minus_di":10.0,"atr_pct":1.0}}}`,
	"--atr-method=simple",
	"--position-side", "long",
	"--position-avg-cost=1",
	"--position-qty=1",
	"--position-initial-qty=1",
	"--position-entry-atr=1",
	"--position-regime", "trending_up",
	"--position-risk-anchor-price=1",
	allowNoEdgeFlag,
	closedBarDecisionsFlag,
	decisionRegimeTimeframeFlag + "=1h",
	"--probe-only",
}

var probeCompositeArgv = []string{
	"probe", "BTC", "1h",
	"--strategy-refs", `{"open":{"name":"probe","params":{}},"closes":[{"name":"probe_close","params":{}}]}`,
	"--mark-price=0",
	"--ohlcv-limit", "200",
	"--regime-windows-spec-json", `{"macro":{"classifier":"composite","period":14,"thresholds":{"return_eff":0.05,"range_eff":0.03,"adx":25}}}`,
	"--regime-atr-window", "",
	"--regime-payload-json", `{"macro":{"regime":"trending_up_clean","score":0.5,"classifier":"composite","metrics":{"adx":30.0}}}`,
	"--atr-method=simple",
	"--position-side", "long",
	"--position-avg-cost=1",
	"--position-qty=1",
	"--position-initial-qty=1",
	"--position-entry-atr=1",
	"--position-regime", "trending_up",
	"--position-risk-anchor-price=1",
	allowNoEdgeFlag,
	closedBarDecisionsFlag,
	decisionRegimeTimeframeFlag + "=1h",
	"--probe-only",
}

var hyperliquidMarketCheckProbeArgv = append(append([]string{}, probeArgv[:len(probeArgv)-1]...),
	"--market-stdin", restingTPRuleFlag+"="+restingTPProbeRuleJSONSample, stopATRFlag+"="+stopATRProbeJSONSample, "--probe-only")

var hyperliquidMarketCheckCompositeProbeArgv = append(append([]string{}, probeCompositeArgv[:len(probeCompositeArgv)-1]...),
	"--market-stdin", restingTPRuleFlag+"="+restingTPProbeRuleJSONSample, stopATRFlag+"="+stopATRProbeJSONSample, "--probe-only")

var fetchATRProbeArgv = []string{
	"--fetch-atr", "--symbol=BTC", "--timeframe=1h", "--period=14", "--atr-method=simple", "--probe-only",
}

var llmReviewProbeArgv = []string{"--probe-only"}

var executeProbeArgv = []string{
	"--execute",
	"--symbol=BTC", "--side=buy", "--size=0",
	"--mode=paper",
	"--margin-mode=cross", "--leverage=1",
	"--account-leverage=1", "--account-margin-mode=cross",
	"--close-mode=reduce_only",
	"--cloid=0x00000000000000000000000000000001",
	"--stop-cloid=0x00000000000000000000000000000002",
	"--expires-after-ms=1",
	"--stop-expires-after-ms=1",
	"--probe-only",
}

var recoverEntryProbeArgv = []string{
	"--recover-entry",
	"--symbol=BTC",
	"--cloid=0x00000000000000000000000000000001",
	"--stop-cloid=0x00000000000000000000000000000002",
	"--since-ms=1",
	"--until-ms=2",
	"--mode=live",
	"--probe-only",
}

var okxExecuteProbeArgv = []string{
	"--execute",
	"--symbol=BTC", "--side=sell", "--size=0",
	"--mode=paper",
	"--inst-type=swap",
	"--client-order-id=gtprobe",
	"--exp-time-ms=1",
	"--reduce-only",
	"--probe-only",
}

var okxRecoverEntryProbeArgv = []string{
	"--recover-entry",
	"--symbol=BTC",
	"--inst-type=swap",
	"--client-order-id=gtprobe",
	"--since-ms=1",
	"--until-ms=2",
	"--mode=live",
	"--probe-only",
}

var okxStopProbeArgv = []string{
	"--okx-stop",
	"--op=preflight",
	"--symbol=BTC",
	"--inst-type=swap",
	"--probe-only",
}

var okxStrictPositionsProbeArgv = []string{"--strict", "--probe-only"}

var updateStopLossProbeArgv = []string{
	"--update-stop-loss",
	"--symbol=BTC", "--side=long", "--size=0", "--trigger-px=1",
	"--cancel-stop-loss-oid=1",
	"--mode=paper",
	"--probe-only",
}

var topstepExecuteProbeArgv = []string{
	"--execute", "--symbol=ES", "--side=buy", "--contracts=0", "--mode=paper", "--probe-only",
}

var tuneLiveProbeArgv = []string{
	"--config", "probe.json", "--strategy", "probe", "--out-dir", "probe", "--json", "probe.json", "--overrides", "probe.json",
	"--expected-config-sha256", "probe", "--evidence-before", "probe", "--improvement-rank", "--probe-only",
}

var ibkrOptionMarksProbeArgv = []string{"--platform=ibkr", "--probe-only"}

var sizedCloseProbeArgv = []string{
	"--symbol=BTC", "--mode=live", "--sz=0.01",
	"--side=sell", "--close-mode=reduce_only",
	"--cancel-stop-loss-oid=1", "--cancel-protection-after-close", "--cancel-min-fill=0.01",
	"--cloid=0x00000000000000000000000000000003",
	"--probe-only",
}

var limitOpenProbeArgv = []string{
	"--limit-open",
	"--symbol=BTC", "--side=buy", "--size=0.01", "--limit-price=1",
	"--tif=Alo", "--margin-mode=cross", "--leverage=1",
	"--account-leverage=1", "--account-margin-mode=cross",
	"--probe-only",
}

var limitStatusProbeArgv = []string{
	"--limit-status", "--symbol=BTC", "--oids-json=[1]", "--probe-only",
}

var syncProtectionProbeArgv = []string{
	"--sync-protection",
	"--symbol=BTC", "--side=long", "--size=0.01",
	"--avg-cost=1", "--entry-atr=1", "--stop-loss-atr-mult=1",
	"--mode=live",
	"--stop-loss-trigger-px=1", "--preserve-moved-stop",
	`--tp-tiers-json=[{"atr_multiple":1,"close_fraction":0.5},{"atr_multiple":2,"close_fraction":1}]`,
	"--stop-loss-oid=1",
	"--tp-oids-json=[1,2]",
	"--tp-armed-tiers-json=[true,false]",
	"--force-sl-replace",
	"--force-tp-replace-json=[true,false]",
	"--cancel-tp-oids-json=[3]",
	"--reconcile-fill-hints-json=[]",
	"--probe-only",
}

var quotePlaceProbeArgv = []string{
	"--quote-place", "--symbol=BTC", "--side=buy", "--size=0.01", "--limit-price=1", "--tif=Alo",
	"--cloid=0x00000000000000000000000000000004", "--role=bid", "--expires-at-ms=1", "--reduce-only",
	"--mode=live", "--probe-only",
}

var quoteStopPlaceProbeArgv = []string{
	"--quote-place", "--symbol=BTC", "--side=sell", "--size=0.01", "--trigger-px=1",
	"--cloid=0x00000000000000000000000000000005", "--role=stop", "--expires-at-ms=1", "--reduce-only",
	"--mode=live", "--probe-only",
}

var quoteCancelProbeArgv = []string{
	"--quote-cancel", "--symbol=BTC", "--cloid=0x00000000000000000000000000000004", "--oid=1", "--mode=live", "--probe-only",
}

var quoteStatusProbeArgv = []string{
	"--quote-status", "--symbol=BTC", "--cloid=0x00000000000000000000000000000004", "--mode=live", "--probe-only",
}

var quoteRecoverProbeArgv = []string{
	"--quote-recover", "--symbol=BTC", "--since-ms=1", "--until-ms=2", "--mode=live", "--probe-only",
}

var quotePositionProbeArgv = []string{
	"--quote-position", "--symbol=BTC", "--mode=live", "--probe-only",
}

const quoteOrderProbeArgvs = 3

var quoteProbeArgvs = [][]string{quotePlaceProbeArgv, quoteStopPlaceProbeArgv, quoteCancelProbeArgv, quoteStatusProbeArgv, quoteRecoverProbeArgv, quotePositionProbeArgv}

var cancelOrderProbeArgv = []string{
	"--cancel-order", "--symbol=BTC", "--oid=1", "--probe-only",
}

var listOpenOrdersProbeArgv = []string{
	"--list-open-order-oids", "--probe-only",
}

var hyperliquidBatchProbeArgv = []string{
	"--batch-check", "--symbol=BTC", "--timeframe=1h",
	"--ohlcv-limit", "200", "--atr-method=simple", "--mark-price=0",
	"--regime-windows-spec-json", `{"default":{"classifier":"adx","period":14,"adx_threshold":20}}`,
	"--regime-payload-json", `{"default":{"regime":"trending_up","score":0.5,"classifier":"adx","metrics":{"adx":25.0}}}`,
	decisionRegimeTimeframeFlag + "=1h",
	"--market-stdin",
	"--probe-only",
}

var fetchCandlesProbeArgv = []string{
	"--platform=binanceus", "--type=spot", "--symbol=BTC/USDT", "--timeframe=1h", "--limit=1", "--probe-only",
}

func regimeBundleProbeArgv(platform, assetClass string, market bool) []string {
	symbol, timeframe, spec := "BTC", "1h", `{"default":{"classifier":"adx","period":14,"adx_threshold":20}}`
	if assetClass == robinhoodAssetClassStock {
		symbol, timeframe, spec = "SPY", optionsRegimeTimeframe, optionsRegimeWindowsSpecJSON
	}
	args := []string{"--platform=" + platform, "--symbol=" + symbol, "--timeframe=" + timeframe, "--regime-windows-spec-json", spec, "--ohlcv-limit", "200", "--min-bars", "30"}
	if assetClass != "" {
		args = append(args, "--asset-class", assetClass)
	}
	if market {
		args = append(args, "--market-stdin")
	}
	return append(args, regimeClosedHistoryFlag, "--probe-only")
}

var fetchCandlesOptionsProbeArgv = []string{
	"--platform=deribit", "--type=options", "--symbol=BTC", "--timeframe=1d", "--limit=1", "--probe-only",
}

var fetchCandlesRobinhoodStockProbeArgv = []string{
	"--platform=robinhood", "--type=options", "--symbol=SPY", "--timeframe=1d", "--limit=1", "--probe-only",
}

var strategyTunerSchemaProbeArgv = []string{
	"--type=spot", "--strategy=sma", "--probe-only",
}

var simulateStrategyProbeArgv = []string{"--probe-only"}

func diagnosticsUsesCandleScript(cfg *Config, sc StrategyConfig) bool {
	switch {
	case sc.Platform == markVenueHyperliquid:
		return hyperliquidClientReads(cfg) != hlReadsGo
	case strategyEngineSpot(sc):
		return binanceUSClientReads(cfg) != binanceUSReadsGo
	}
	return !strategyEngineRobinhood(sc)
}

func uniqueCheckScripts(cfg *Config) []string {
	seen := map[string]bool{}
	for _, sc := range cfg.Strategies {
		if sc.Script == "" || seen[sc.Script] {
			continue
		}
		seen[sc.Script] = true
	}
	out := make([]string, 0, len(seen))
	for s := range seen {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

func anyRobinhoodOptions(cfg *Config) bool {
	for _, sc := range cfg.Strategies {
		if sc.Type == "options" && sc.Platform == "robinhood" {
			return true
		}
	}
	return false
}

func regimeSideProbeArgv(base []string, openSide string) []string {
	out := append([]string{}, base...)
	for i := 0; i+1 < len(out); i++ {
		if out[i] == "--strategy-refs" {
			out[i+1] = `{"open":{"name":"probe","params":{}},"closes":[{"name":"probe_close","params":{}}],"open_side":"` + openSide + `"}`
		}
	}
	return out
}

func regimeOverrideProbeArgv(base []string, override string) []string {
	out := append([]string{}, base...)
	for i := 0; i+1 < len(out); i++ {
		if out[i] == "--strategy-refs" {
			out[i+1] = `{"open":{"name":"probe","params":{}},"closes":[{"name":"probe_close","params":{}}],"regime_override":` + override + `}`
		}
	}
	return out
}
