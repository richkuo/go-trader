package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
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

var checkRegimeProbeArgv = []string{
	"--platform=binanceus", "--symbol=BTC/USDT", "--timeframe=1h",
	"--regime-windows-spec-json", `{"default":{"classifier":"adx","period":14,"adx_threshold":20}}`,
	"--ohlcv-limit", "200", "--min-bars", "30",
	regimeClosedHistoryFlag,
	"--probe-only",
}

var checkRegimeMarketProbeArgv = []string{
	"--platform=hyperliquid", "--symbol=BTC", "--timeframe=1h",
	"--regime-windows-spec-json", `{"default":{"classifier":"adx","period":14,"adx_threshold":20}}`,
	"--ohlcv-limit", "200", "--min-bars", "30",
	"--market-stdin",
	regimeClosedHistoryFlag,
	"--probe-only",
}

var checkRegimeRobinhoodCryptoProbeArgv = []string{
	"--platform=robinhood", "--symbol=BTC", "--timeframe=1h",
	"--regime-windows-spec-json", `{"default":{"classifier":"adx","period":14,"adx_threshold":20}}`,
	"--ohlcv-limit", "200", "--min-bars", "30",
	"--asset-class", robinhoodAssetClassCrypto,
	regimeClosedHistoryFlag,
	"--probe-only",
}

var checkRegimeRobinhoodStockProbeArgv = []string{
	"--platform=robinhood", "--symbol=SPY", "--timeframe=" + optionsRegimeTimeframe,
	"--regime-windows-spec-json", optionsRegimeWindowsSpecJSON,
	"--ohlcv-limit", "100", "--min-bars", "30",
	"--asset-class", robinhoodAssetClassStock,
	regimeClosedHistoryFlag,
	"--probe-only",
}

var fetchCandlesRobinhoodCryptoProbeArgv = []string{
	"--platform=robinhood", "--type=spot", "--symbol=BTC", "--timeframe=1h", "--limit=1", "--probe-only",
}

var fetchCandlesRobinhoodStockProbeArgv = []string{
	"--platform=robinhood", "--type=options", "--symbol=SPY", "--timeframe=1d", "--limit=1", "--probe-only",
}

var strategyTunerSchemaProbeArgv = []string{
	"--type=spot", "--strategy=sma", "--probe-only",
}

var simulateStrategyProbeArgv = []string{"--probe-only"}

var robinhoodExecuteProbeArgv = []string{
	"--execute", "--symbol=BTC", "--side=buy", "--mode=live",
	"--ref-id=00000000-0000-4000-8000-000000000000", "--budget-ms=50000",
	"--amount_usd=1", "--probe-only",
}

var robinhoodExecuteSellProbeArgv = []string{
	"--execute", "--symbol=BTC", "--side=sell", "--mode=live",
	"--ref-id=00000000-0000-4000-8000-000000000000", "--budget-ms=50000",
	"--quantity=1", "--close-kind=whole", "--sole-owner", "--expected-account-id=probe", "--probe-only",
}

var robinhoodResolveProbeArgv = []string{
	"--resolve-order", "--symbol=BTC", "--side=sell",
	"--ref-id=00000000-0000-4000-8000-000000000000", "--budget-ms=50000",
	"--submitted-after-ms=1", "--submitted-before-ms=2", "--mode=live",
	"--order-id=probe", "--requested-quantity=1", "--expected-account-id=probe",
	"--cancel-open", "--verify-order-fields", "--probe-only",
}

var robinhoodCloseProbeArgv = []string{
	"--symbol=BTC", "--mode=live", "--quantity=1", "--budget-ms=50000",
	"--ref-id=00000000-0000-4000-8000-000000000000", "--expected-account-id=probe", "--probe-only",
}

const probeTimeout = 15 * time.Second

var probeOneCheckScriptFn = probeOneCheckScript

func probeCheckScripts(cfg *Config) error {
	scripts := uniqueCheckScripts(cfg)
	for _, script := range scripts {
		if err := probeOneCheckScriptFn(script, probeArgv); err != nil {
			return err
		}
		if err := probeOneCheckScriptFn(script, probeCompositeArgv); err != nil {
			return err
		}
		if configUsesRegimeOverrideScript(cfg, script) {
			if err := probeRegimeOverrideContract(script); err != nil {
				return err
			}
		}
		if filepath.Base(script) == "check_hyperliquid.py" {
			if err := probeOneCheckScriptFn(script, fetchATRProbeArgv); err != nil {
				return err
			}
			if err := probeOneCheckScriptFn(script, executeProbeArgv); err != nil {
				return err
			}
			if err := probeOneCheckScriptFn(script, limitOpenProbeArgv); err != nil {
				return err
			}
			if err := probeOneCheckScriptFn(script, limitStatusProbeArgv); err != nil {
				return err
			}
			if err := probeOneCheckScriptFn(script, syncProtectionProbeArgv); err != nil {
				return err
			}
			if err := probeOneCheckScriptFn(script, cancelOrderProbeArgv); err != nil {
				return err
			}
			if err := probeOneCheckScriptFn(script, listOpenOrdersProbeArgv); err != nil {
				return err
			}
			if err := probeOneCheckScriptFn(script, hyperliquidBatchProbeArgv); err != nil {
				return err
			}
			if err := probeOneCheckScriptFn(script, hyperliquidMarketCheckProbeArgv); err != nil {
				return err
			}
			if err := probeOneCheckScriptFn(script, hyperliquidMarketCheckCompositeProbeArgv); err != nil {
				return err
			}
			if err := probeOneCheckScriptFn(script, recoverEntryProbeArgv); err != nil {
				return err
			}
			if configUsesRegimeSide(cfg) {
				if err := probeRegimeSideContract(script); err != nil {
					return err
				}
			}
			for _, argv := range quoteProbeArgvs {
				if err := probeOneCheckScriptFn(script, argv); err != nil {
					return err
				}
			}
		}
		if filepath.Base(script) == "check_robinhood.py" {
			if err := probeOneCheckScriptFn(script, robinhoodExecuteProbeArgv); err != nil {
				return err
			}
			if err := probeOneCheckScriptFn(script, robinhoodExecuteSellProbeArgv); err != nil {
				return err
			}
			if err := probeOneCheckScriptFn(script, robinhoodResolveProbeArgv); err != nil {
				return err
			}
		}
		if filepath.Base(script) == "check_okx.py" {
			if err := probeOneCheckScriptFn(script, okxExecuteProbeArgv); err != nil {
				return err
			}
			if err := probeOneCheckScriptFn(script, okxRecoverEntryProbeArgv); err != nil {
				return err
			}
		}
	}
	if anyRobinhoodLiveSpot(cfg) {
		if err := probeOneCheckScriptFn(robinhoodResolveScript, robinhoodExecuteSellProbeArgv); err != nil {
			return err
		}
		if err := probeOneCheckScriptFn(robinhoodResolveScript, robinhoodResolveProbeArgv); err != nil {
			return err
		}
		if err := probeOneCheckScriptFn(robinhoodLiveCloseScript, robinhoodCloseProbeArgv); err != nil {
			return err
		}
	}
	if anyRobinhoodOptions(cfg) {
		if err := probeOneScriptContractFn(robinhoodOptionMarksScript, robinhoodOptionMarksProbeArgv, optionMarksContract); err != nil {
			return err
		}
	}
	if ibkrScripts := ibkrOptionsCheckScripts(cfg); len(ibkrScripts) > 0 {
		if err := probeOneScriptContractFn(optionMarksScript, ibkrOptionMarksProbeArgv, optionMarksContract); err != nil {
			return err
		}
		for _, script := range ibkrScripts {
			if err := probeOneScriptContractFn(script, optionCalendarProbeArgv("ibkr"), optionCalendarContract); err != nil {
				return err
			}
		}
	}
	if anyHLLiveReconcilable(cfg) {
		if err := probeOneCheckScriptFn(hyperliquidLiveCloseScript, sizedCloseProbeArgv); err != nil {
			return err
		}
	}
	if anyOKXLivePerps(cfg) {
		if err := probeOneScriptContractFn(okxFetchPositionsScript, okxStrictPositionsProbeArgv, okxStrictPositionsContract); err != nil {
			return err
		}
	}
	if anyOKXLiveStop(cfg) {
		if err := probeOneScriptContractFn(okxStopScript, okxStopProbeArgv, okxStopContract); err != nil {
			return err
		}
	}
	if anyHyperliquidLive(cfg) {
		if err := probeOneCheckScriptFn(hlAgentStatusScript, hlAgentStatusProbeArgv); err != nil {
			return err
		}
	}
	if anyStrategyUsesLLMEntryAnalysis(cfg) {
		if err := probeOneCheckScriptFn(llmEntryAnalysisScript, llmReviewProbeArgv); err != nil {
			return err
		}
	}
	if len(scripts) > 0 {
		if err := probeOneCheckScriptFn("shared_scripts/fetch_candles.py", fetchCandlesProbeArgv); err != nil {
			return err
		}
		if err := probeOneCheckScriptFn("shared_scripts/strategy_tuner_schema.py", strategyTunerSchemaProbeArgv); err != nil {
			return err
		}
		if err := probeOneCheckScriptFn(regimeCheckScript, checkRegimeProbeArgv); err != nil {
			return err
		}
		if err := probeOneCheckScriptFn(regimeCheckScript, checkRegimeMarketProbeArgv); err != nil {
			return err
		}
		if anyRobinhoodSpot(cfg) {
			if err := probeOneCheckScriptFn(regimeCheckScript, checkRegimeRobinhoodCryptoProbeArgv); err != nil {
				return err
			}
			if err := probeOneCheckScriptFn("shared_scripts/fetch_candles.py", fetchCandlesRobinhoodCryptoProbeArgv); err != nil {
				return err
			}
		}
		if anyRobinhoodOptions(cfg) {
			if err := probeOneCheckScriptFn(regimeCheckScript, checkRegimeRobinhoodStockProbeArgv); err != nil {
				return err
			}
			if err := probeOneCheckScriptFn("shared_scripts/fetch_candles.py", fetchCandlesRobinhoodStockProbeArgv); err != nil {
				return err
			}
		}
		if err := probeOneCheckScriptFn("shared_scripts/simulate_strategy.py", simulateStrategyProbeArgv); err != nil {
			return err
		}
	}
	return nil
}

func anyHLLiveReconcilable(cfg *Config) bool {
	for _, sc := range cfg.Strategies {
		if isHLLiveReconcilable(sc) {
			return true
		}
	}
	return false
}

func anyOKXLivePerps(cfg *Config) bool {
	for _, sc := range cfg.Strategies {
		if sc.Platform == "okx" && sc.Type == "perps" && okxIsLive(sc.Args) {
			return true
		}
	}
	return false
}

func anyOKXLiveStop(cfg *Config) bool {
	for _, sc := range cfg.Strategies {
		if okxPerpsStrategy(sc) && okxIsLive(sc.Args) && okxStopWanted(sc) {
			return true
		}
	}
	return false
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

func regimeSideProbeArgv(base []string, openSide string) []string {
	out := append([]string{}, base...)
	for i := 0; i+1 < len(out); i++ {
		if out[i] == "--strategy-refs" {
			out[i+1] = `{"open":{"name":"probe","params":{}},"closes":[{"name":"probe_close","params":{}}],"open_side":"` + openSide + `"}`
		}
	}
	return out
}

var probeOneCheckScriptRejectsFn = probeOneCheckScriptRejects

func probeRegimeSideContract(script string) error {
	for _, base := range [][]string{probeArgv, probeCompositeArgv} {
		for _, side := range []string{regimeSideLong, regimeSideShort, regimeSideNone} {
			if err := probeOneCheckScriptFn(script, regimeSideProbeArgv(base, side)); err != nil {
				return err
			}
		}
		if err := probeOneCheckScriptRejectsFn(script, regimeSideProbeArgv(base, "sideways")); err != nil {
			return err
		}
	}
	return nil
}

func probeOneCheckScriptRejects(script string, argv []string) error {
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, ".venv/bin/python3", egressPythonArgv(script, argv)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if env := egressChildEnvironment(nil); env != nil {
		cmd.Env = env
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if ctx.Err() == context.DeadlineExceeded {
		if cmd.Process != nil {
			syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		return fmt.Errorf("%s: probe timed out after %s", script, probeTimeout)
	}
	if err == nil {
		return fmt.Errorf("%s accepted an invalid regime_side open_side request under --probe-only (binary/Python version mismatch: the check script does not validate open_side; sync Python with scripts/update.sh)", script)
	}
	if !strings.Contains(stderr.String(), "open_side") {
		return formatProbeFailure(script, err, stderr.String(), stdout.String())
	}
	return nil
}

func probeOneCheckScript(script string, argv []string) error {
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, ".venv/bin/python3", egressPythonArgv(script, argv)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if env := egressChildEnvironment(nil); env != nil {
		cmd.Env = env
	}

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	if ctx.Err() == context.DeadlineExceeded {
		if cmd.Process != nil {
			syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		return fmt.Errorf("%s: probe timed out after %s", script, probeTimeout)
	}
	if err != nil {
		return formatProbeFailure(script, err, stderr.String(), stdout.String())
	}
	return nil
}

var robinhoodOptionMarksProbeArgv = []string{"--platform=robinhood", "--probe-only"}

var ibkrOptionMarksProbeArgv = []string{"--platform=ibkr", "--probe-only"}

func ibkrOptionsCheckScripts(cfg *Config) []string {
	seen := map[string]bool{}
	var out []string
	for _, sc := range cfg.Strategies {
		if sc.Type == "options" && sc.Platform == "ibkr" && sc.Script != "" && !seen[sc.Script] {
			seen[sc.Script] = true
			out = append(out, sc.Script)
		}
	}
	sort.Strings(out)
	return out
}

var probeOneScriptContractFn = probeOneScriptContract

func anyRobinhoodSpot(cfg *Config) bool {
	for _, sc := range cfg.Strategies {
		if sc.Type == "spot" && sc.Platform == "robinhood" {
			return true
		}
	}
	return false
}

func anyRobinhoodOptions(cfg *Config) bool {
	for _, sc := range cfg.Strategies {
		if sc.Type == "options" && sc.Platform == "robinhood" {
			return true
		}
	}
	return false
}

func probeOneScriptContract(script string, argv []string, contract string) error {
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, ".venv/bin/python3", egressPythonArgv(script, argv)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if env := egressChildEnvironment(nil); env != nil {
		cmd.Env = env
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if ctx.Err() == context.DeadlineExceeded {
		if cmd.Process != nil {
			syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		return fmt.Errorf("%s: probe timed out after %s", script, probeTimeout)
	}
	if err != nil {
		return formatProbeFailure(script, err, stderr.String(), stdout.String())
	}
	dec := json.NewDecoder(bytes.NewReader(stdout.Bytes()))
	var doc struct {
		Contract string `json:"contract"`
		Probe    bool   `json:"probe"`
	}
	if derr := dec.Decode(&doc); derr != nil {
		return fmt.Errorf("%s --probe-only wrote no %s document (binary/Python version mismatch; sync Python with scripts/update.sh): %v; stdout: %s", script, contract, derr, strings.TrimSpace(stdout.String()))
	}
	var extra json.RawMessage
	if derr := dec.Decode(&extra); derr != io.EOF {
		return fmt.Errorf("%s --probe-only wrote more than one JSON document (binary/Python version mismatch)", script)
	}
	if doc.Contract != contract || !doc.Probe {
		return fmt.Errorf("%s --probe-only reports contract %q, want %q (binary/Python version mismatch; sync Python with scripts/update.sh)", script, doc.Contract, contract)
	}
	return nil
}

func formatProbeFailure(script string, runErr error, stderr, stdout string) error {
	stderr = strings.TrimSpace(stderr)
	stdout = strings.TrimSpace(stdout)
	detail := stderr
	if detail == "" {
		detail = stdout
	}
	if detail == "" {
		detail = runErr.Error()
	}
	if probeFailureScriptMissing(detail) {
		return fmt.Errorf("%s missing from deploy tree (sync Python with binary, e.g. scripts/update.sh): %s", script, detail)
	}
	return fmt.Errorf("%s rejected --probe-only argv (binary/Python version mismatch?): %s", script, detail)
}

func probeFailureScriptMissing(detail string) bool {
	return strings.Contains(detail, "can't open file")
}

func anyRobinhoodLiveSpot(cfg *Config) bool {
	for _, sc := range cfg.Strategies {
		if isRobinhoodLiveSpot(sc) {
			return true
		}
	}
	return false
}

func configUsesRegimeOverrideScript(cfg *Config, script string) bool {
	if cfg == nil {
		return false
	}
	for _, sc := range cfg.Strategies {
		if sc.RegimeOverrideAllowed && sc.Script == script {
			return true
		}
	}
	return false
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

func probeRegimeOverrideContract(script string) error {
	for _, base := range [][]string{probeArgv, probeCompositeArgv} {
		if err := probeOneCheckScriptFn(script, regimeOverrideProbeArgv(base, `{"revision":1,"label":"ranging","windows":["default"]}`)); err != nil {
			return err
		}
		if err := probeOneCheckScriptRejectsContractFn(script, regimeOverrideProbeArgv(base, `{"revision":0,"label":"ranging","windows":["default"]}`), "regime_override"); err != nil {
			return err
		}
	}
	return nil
}

var probeOneCheckScriptRejectsContractFn = probeOneCheckScriptRejectsContract

func probeOneCheckScriptRejectsContract(script string, argv []string, field string) error {
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, ".venv/bin/python3", egressPythonArgv(script, argv)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if env := egressChildEnvironment(nil); env != nil {
		cmd.Env = env
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if ctx.Err() == context.DeadlineExceeded {
		if cmd.Process != nil {
			syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		return fmt.Errorf("%s: probe timed out after %s", script, probeTimeout)
	}
	if err == nil {
		return fmt.Errorf("%s accepted an invalid %s request under --probe-only (binary/Python version mismatch: the check script does not read %s; sync Python with scripts/update.sh)", script, field, field)
	}
	if !strings.Contains(stderr.String(), field) {
		return formatProbeFailure(script, err, stderr.String(), stdout.String())
	}
	return nil
}
