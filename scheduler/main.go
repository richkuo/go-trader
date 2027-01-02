package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math"
	"os"
	"os/signal"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

var knownSubcommands = []string{
	"init",
	"export",
	"manual-open",
	"manual-add",
	"manual-close",
	"force-close",
	"manual-cancel",
	"manual-clear-limit-row",
	"manual-clear-send-intent",
	"manual-update-sl",
	"manual-cancel-sl",
	"backfill",
	"probe",
	"inspect",
	"storage-inspect",
	"settings-journal",
	"agent-info",
	"diagnostics",
	"feed-fetch",
	"record-observations",
	"version",
	"supervise",
	"healthcheck",
	"quote-replay",
	"robinhood-login",
	"notify-broker",
	"egress-anchor",
	"cpu-class",
	"feed-weight-release",
	feedWeightInitCommand,
	feedWeightStatusCommand,
	hlRequestHelperCommand,
	"tuning-validate",
	"tuning-activation",
	"strategy-eval",
	"hl-read-compare",
	"binanceus-read-compare",
}

func validateDaemonInvocation(extra []string) error {
	if len(extra) == 0 {
		return nil
	}
	for _, a := range extra {
		for _, sub := range knownSubcommands {
			if a == sub {
				return fmt.Errorf("subcommand %q must appear before any global flags (got: %v)", sub, extra)
			}
		}
	}
	return fmt.Errorf("unexpected positional arguments after flags: %v", extra)
}

func main() {
	policy, policyErr := resolveRuntimePolicy(os.Getenv(runtimeEnvVar))
	if policyErr != nil {
		fmt.Fprintln(os.Stderr, policyErr)
		os.Exit(2)
	}
	processRuntime = policy

	if len(os.Args) > 1 {
		if code, stop := gateSubcommandEgress(os.Args[1], os.Args[2:]); stop {
			os.Exit(code)
		}
		configureSubcommandHLWeight(os.Args[1], os.Args[2:])
		switch os.Args[1] {
		case hlRequestHelperCommand:
			os.Exit(finishSubcommand(runHLRequestHelper(os.Args[2:])))
		case feedWeightInitCommand:
			os.Exit(runFeedWeightInit(os.Args[2:]))
		case feedWeightStatusCommand:
			os.Exit(runFeedWeightStatus(os.Args[2:]))
		case "notify-broker":
			os.Exit(finishSubcommand(runNotifyBroker(os.Args[2:])))
		case "egress-anchor":
			os.Exit(finishSubcommand(runEgressAnchor(os.Args[2:])))
		case "init":
			os.Exit(finishSubcommand(runInit(os.Args[2:])))
		case "export":
			os.Exit(finishSubcommand(runExport(os.Args[2:])))
		case "regime-override":
			os.Exit(finishSubcommand(runRegimeOverride(os.Args[2:])))
		case "manual-open":
			os.Exit(finishSubcommand(runManualOpen(os.Args[2:])))
		case "manual-add":
			os.Exit(finishSubcommand(runManualAdd(os.Args[2:])))
		case "manual-close":
			os.Exit(finishSubcommand(runManualClose(os.Args[2:])))
		case "force-close":
			os.Exit(finishSubcommand(runForceClose(os.Args[2:])))
		case "manual-cancel":
			os.Exit(finishSubcommand(runManualCancel(os.Args[2:])))
		case "manual-clear-limit-row":
			os.Exit(finishSubcommand(runManualClearLimitRow(os.Args[2:])))
		case "manual-clear-send-intent":
			os.Exit(finishSubcommand(runManualClearSendIntent(os.Args[2:])))
		case "manual-update-sl":
			os.Exit(finishSubcommand(runManualUpdateSL(os.Args[2:])))
		case "manual-cancel-sl":
			os.Exit(finishSubcommand(runManualCancelSL(os.Args[2:])))
		case "backfill":
			os.Exit(finishSubcommand(runBackfill(os.Args[2:])))
		case "probe":
			os.Exit(finishSubcommand(runProbe(os.Args[2:])))
		case "inspect":
			os.Exit(finishSubcommand(runInspect(os.Args[2:])))
		case "storage-inspect":
			os.Exit(finishSubcommand(runStorageInspect(os.Args[2:])))
		case "settings-journal":
			os.Exit(finishSubcommand(runSettingsJournalCommand(os.Args[2:])))
		case "agent-info":
			os.Exit(finishSubcommand(runAgentInfo(os.Args[2:])))
		case "diagnostics":
			os.Exit(finishSubcommand(runDiagnostics(os.Args[2:])))
		case "feed-fetch":
			os.Exit(finishSubcommand(runFeedFetch(os.Args[2:])))
		case "record-observations":
			os.Exit(finishSubcommand(runRecordObservations(os.Args[2:])))
		case "version", "--version", "-version":
			os.Exit(finishSubcommand(runVersion(os.Args[2:])))
		case "supervise":
			os.Exit(finishSubcommand(runSupervise(os.Args[2:])))
		case "healthcheck":
			os.Exit(finishSubcommand(runHealthcheck(os.Args[2:])))
		case "quote-replay":
			os.Exit(finishSubcommand(runQuoteReplay(os.Args[2:])))
		case "strategy-eval":
			os.Exit(finishSubcommand(runStrategyEval(os.Args[2:])))
		case "hl-read-compare":
			os.Exit(finishSubcommand(runHLReadCompare(os.Args[2:])))
		case "binanceus-read-compare":
			os.Exit(finishSubcommand(runBinanceUSReadCompare(os.Args[2:])))
		case "robinhood-login":
			os.Exit(finishSubcommand(runRobinhoodLogin(os.Args[2:])))
		case "cpu-class":
			os.Exit(finishSubcommand(runCPUClass(os.Args[2:])))
		case "feed-weight-release":
			os.Exit(finishSubcommand(runFeedWeightRelease(os.Args[2:])))
		case "tuning-validate":
			os.Exit(finishSubcommand(runTuningValidate(os.Args[2:])))
		case "tuning-activation":
			os.Exit(finishSubcommand(runTuningActivation(os.Args[2:])))
		case "candle-archive":
			os.Exit(finishSubcommand(runCandleArchiveCommand(os.Args[2:], os.Stdout, os.Stderr)))
		}
	}

	configPath := flag.String("config", "scheduler/config.json", "Path to config file")
	once := flag.Bool("once", false, "Run one cycle and exit")
	summary := flag.String("summary", "", "Post snapshot summary for the specified channel (e.g., hyperliquid, spot, options) and exit")
	leaderboard := flag.Bool("leaderboard", false, "Post pre-computed daily leaderboard and exit")
	statusPortFlag := flag.Int("status-port", 0, fmt.Sprintf("HTTP status server port (overrides config, default: %d)", DefaultStatusPort))
	statusBindFlag := flag.String("status-bind", "", fmt.Sprintf("HTTP status server bind address (overrides %s, default: %s); non-loopback needs the container runtime", statusBindEnvVar, defaultStatusBindHost))
	flag.Parse()

	if err := validateDaemonInvocation(flag.Args()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}

	if role, roleErr := peekConfigRole(*configPath); roleErr == nil && role == configRoleFeed {
		if inContainerRuntime() {
			fmt.Fprintln(os.Stderr, "role \"feed\" (a shared market feed service) is not supported in the container deployment")
			os.Exit(1)
		}
		if host := resolveStatusBindHost(*statusBindFlag); !isLoopbackBindHost(host) {
			fmt.Fprintf(os.Stderr, "[server] CRITICAL: refusing to start: status bind %q is not a loopback address; a feed service binds loopback only\n", host)
			os.Exit(1)
		}
		os.Exit(runFeedRole(*configPath, *statusPortFlag, *once, *summary, *leaderboard))
	}

	if inContainerRuntime() {
		if issues := containerVolumeIssues(); len(issues) > 0 {
			for _, issue := range issues {
				fmt.Fprintf(os.Stderr, "[container] %s\n", issue)
			}
			os.Exit(1)
		}
	}

	// One-shot reporting modes read only: no migration, no startup write, no
	// ownership lock, so they can run beside a live daemon.
	readOnlyReport := *summary != "" || *leaderboard
	configureSchedulerHLWeight(*configPath, *summary, *leaderboard)

	cfg, tuningStartupHolds, tuningStartupNotes, err := loadStartupConfig(*configPath)
	for _, note := range tuningStartupNotes {
		fmt.Fprintln(os.Stderr, "[tuning-activation] "+note)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to load config: %v\n", err)
		os.Exit(1)
	}
	for _, id := range sortedStringKeys(tuningStartupHolds) {
		fmt.Printf("[tuning-activation] %s starts paused and held: %s\n", id, tuningStartupHolds[id])
	}
	applyProcessVenueWritePolicy(cfg)
	exportRobinhoodSessionDir(*configPath, cfg)
	holdPythonStatusToken(cfg)
	pythonConfigContracts := pythonContractsForConfig(cfg)
	startupContracts := pythonConfigContracts.list(pythonContractRequired)
	if readOnlyReport {
		startupContracts = pythonReportContracts(startupContracts)
	}
	if code := startEgress(cfg, *configPath, false, pythonContractFamilies(startupContracts)); code != 0 {
		os.Exit(code)
	}
	hlReads := publishHLReadSelection(cfg)
	for _, line := range hlEngineStartupLines(cfg, hlReads) {
		fmt.Println(line)
	}
	binanceUSReads := publishBinanceUSReadSelection(cfg)
	fmt.Printf("[binanceus-reads] mode=%s generation=%d\n", hlHeldText(binanceUSReads.Mode, binanceUSClientDefaultHold(cfg)), binanceUSReads.Generation)
	fmt.Printf("[support-jobs] di_momentum=%s\n", publishDIMomentumEngine(cfg).view())
	for _, line := range publishModelCallsSelection(cfg).lines(cfg.Strategies) {
		fmt.Println("[support-jobs] " + line)
	}
	fmt.Println(strategyEngineStartupLine(cfg))
	for _, line := range strategyEngineRobinhoodStartupLines(cfg) {
		fmt.Println(line)
	}
	statusBindHost := resolveStatusBindHost(*statusBindFlag)
	if err := validateStatusBind(statusBindHost, cfg.StatusToken); err != nil {
		fmt.Fprintf(os.Stderr, "[server] CRITICAL: refusing to start: %v\n", err)
		os.Exit(1)
	}
	if err := validateContainerStatusPortFlag(*statusPortFlag); err != nil {
		fmt.Fprintf(os.Stderr, "[server] CRITICAL: refusing to start: %v\n", err)
		os.Exit(1)
	}
	if err := applyAlertThrottleFromConfig(cfg); err != nil {
		fmt.Fprintf(os.Stderr, "Failed to apply alert throttle interval: %v\n", err)
		os.Exit(1)
	}
	if err := applyLogLevelFromConfig(cfg); err != nil {
		fmt.Fprintf(os.Stderr, "Failed to apply log level: %v\n", err)
		os.Exit(1)
	}
	if err := applyKillSwitchResetDMTimeoutFromConfig(cfg); err != nil {
		fmt.Fprintf(os.Stderr, "Failed to apply kill-switch reset DM timeout: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("Loaded config: %d strategies, interval=%ds\n", len(cfg.Strategies), cfg.IntervalSeconds)
	for _, line := range robinhoodCoinRewriteWarnings(cfg) {
		fmt.Fprintln(os.Stderr, line)
	}
	fmt.Println(logLevelStartupLine())

	setDirectionalCertStore(LoadDirectionalCertSetFailClosed(directionalCertPath(), func(f string, a ...interface{}) {
		fmt.Fprintf(os.Stderr, f+"\n", a...)
	}))
	installRegimeSideEvidence(startupRegimeSideEvidence(cfg))
	directionalCertSummaryLines := append(directionalCertStartupSummary(cfg), regimeSideStartupLines(cfg)...)
	for _, line := range directionalCertSummaryLines {
		fmt.Println(line)
	}

	explicitKeys, _ := loadStrategyExplicitKeys(*configPath)
	for _, sc := range cfg.Strategies {
		fmt.Println(formatStrategySummaryLine(sc, explicitKeys[sc.ID], cfg))
	}
	noEdgeWarnings := noEdgeStartupWarnings(cfg.Strategies)
	for _, msg := range noEdgeWarnings {
		fmt.Fprintln(os.Stderr, "[config] "+msg)
	}
	for _, line := range engineHoldStartupLines(cfg.Strategies) {
		fmt.Println(line)
	}
	if line := dailyLossStartupSummaryLine(cfg.PortfolioRisk); line != "" {
		fmt.Println(line)
	}
	for _, line := range dailyLossPaperStartupSummaryLines(cfg) {
		fmt.Println(line)
	}
	if line := exposureCapStartupSummaryLine(cfg.PortfolioRisk); line != "" {
		fmt.Println(line)
	}
	for _, line := range exposureCapPaperStartupSummaryLines(cfg) {
		fmt.Println(line)
	}

	storageLayoutCfg, err := resolveStorageLayout(cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[storage] CRITICAL: %v\n", err)
		os.Exit(ExitStorageOwnership)
	}
	storageIdent, err := buildStorageIdentityMap(cfg, storageLayoutCfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[storage] CRITICAL: %v\n", err)
		os.Exit(ExitStorageOwnership)
	}
	fmt.Printf("[storage] layout: %s\n", storageLayoutCfg.describe())
	for _, spec := range storageLayoutCfg.Files {
		fmt.Printf("[storage]   %s -> %s\n", spec.Role, spec.Canonical)
	}
	for _, line := range formatStorageAliasLines(storageIdent, storageLayoutCfg) {
		fmt.Println(line)
	}

	exitStatus := 0
	defer func() {
		if exitStatus != 0 {
			os.Exit(exitStatus)
		}
	}()
	defer hlWeight.stop()

	// The notifier exists before any refusal that RestartPreventExitStatus
	// keeps down, so the owner is paged instead of reading stderr.
	notifier, cleanupNotifier := buildNotifierFromConfig(cfg)
	defer cleanupNotifier()
	delivery := newAlertDeliveryService(nil)
	defer delivery.stop()
	hlAgentStatus.bind(notifier)
	go runEgressAlertMonitor(shutdownReadOnlyCtx, func(msg string) {
		if notifier.HasOwner() {
			notifier.SendOwnerDM(msg)
		}
	})
	go runEgressAttestationMonitor(shutdownReadOnlyCtx, func(err error) {
		msg := fmt.Sprintf("**EGRESS NAMESPACE LOST** %s; restarting so the service rejoins the enforced namespace (no traffic can leave meanwhile).", processEgress.redact(err.Error()))
		fmt.Fprintln(os.Stderr, "[egress] CRITICAL: "+msg)
		if notifier.HasOwner() {
			notifier.SendOwnerDM(msg)
		}
		if rerr := restartSelf(); rerr != nil {
			fmt.Fprintf(os.Stderr, "[egress] CRITICAL: restart request failed: %v; exiting so the supervisor restarts the service\n", rerr)
			os.Exit(1)
		}
	})

	var ownership *stateOwnership
	if !readOnlyReport && schedulerNeedsOwnership(*once) {
		owned, lockErr := acquireSchedulerStateOwnership(storageLayoutCfg.Files)
		if lockErr != nil {
			msg := reportStateOwnershipFailure(lockErr)
			sendStartupRefusalDM(notifier, "Singleton guard", msg)
			cleanupNotifier()
			os.Exit(ExitSingletonLock)
		}
		ownership = owned
		defer ownership.Release()
	}

	if !readOnlyReport {
		si, inspectErr := inspectStorageOwnership(storageLayoutCfg, storageIdent, cfg, false)
		if inspectErr != nil {
			msg := fmt.Sprintf("ownership inspection failed: %v", inspectErr)
			fmt.Fprintf(os.Stderr, "[storage] CRITICAL: %s\n", msg)
			sendStartupRefusalDM(notifier, "Storage layout", fmt.Sprintf("%s (exit %d)", msg, ExitStorageOwnership))
			cleanupNotifier()
			os.Exit(ExitStorageOwnership)
		}
		if !si.OK() {
			fmt.Fprint(os.Stderr, formatStorageInspection(si))
			fmt.Fprintf(os.Stderr, "[storage] CRITICAL: refusing to start with a rejected storage layout (exit %d)\n", ExitStorageOwnership)
			sendStartupRefusalDM(notifier, "Storage layout", storageRefusalDMBody(si))
			cleanupNotifier()
			os.Exit(ExitStorageOwnership)
		}
	}

	requirePythonContracts := func(contracts []pythonContract) {
		err := checkPythonContracts(contracts)
		if err == nil {
			return
		}
		detail := cleanPythonDetail(err.Error())
		var proxy *egressStartupError
		if errors.As(err, &proxy) {
			fmt.Fprintf(os.Stderr, "[egress] CRITICAL: refusing to start: %s (no direct connection was attempted; the service retries)\n", detail)
			sendStartupRefusalDM(notifier, "Egress proxy", clipPythonFailure(detail))
			cleanupNotifier()
			os.Exit(1)
		}
		fmt.Fprintf(os.Stderr, "[startup] check-script compatibility probe failed: %s\n", detail)
		sendStartupRefusalDM(notifier, "Startup probe failed", fmt.Sprintf("refusing to start (exit %d; fix deploy, then restart):\n```\n%s\n```", ExitProbeFailure, clipPythonFailure(detail)))
		cleanupNotifier()
		os.Exit(ExitProbeFailure)
	}
	if !readOnlyReport {
		for _, line := range pythonConfigContracts.lines() {
			fmt.Println(line)
		}
		requirePythonContracts(startupContracts)
	}

	var missingStateWarning string
	if msg := CheckStatePresence(cfg.DBFile, cfg.Strategies); msg != "" && !AllowMissingState() {
		fmt.Fprintln(os.Stderr, msg)
		missingStateWarning = msg
	}
	if !readOnlyReport {
		fmt.Println(configurePaperChildPriority(cfg.Strategies, cfg.PaperOnly))
		if w := liveProcessCPUWeightWarning(cfg); w != "" {
			fmt.Println(w)
		}
	}
	if paper, ok := storageLayoutCfg.spec(storageRolePaper); ok {
		if _, statErr := os.Stat(paper.Canonical); statErr != nil {
			fmt.Printf("[storage] paper state file %q is absent; it will be created on the first save\n", paper.Path)
		}
	}

	openStore := OpenStateStore
	if readOnlyReport {
		openStore = OpenStateStoreReadOnly
	}
	store, err := openStore(storageLayoutCfg, storageIdent)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to open state DB: %v\n", err)
		if readOnlyReport {
			fmt.Fprintln(os.Stderr, "One-shot reporting opens the state files read-only. If the schema predates this build, start the daemon once so migrations run, then retry.")
		}
		os.Exit(1)
	}
	defer store.Close()

	if !readOnlyReport {
		store.beginLimitRecovery()
	}
	if ownership != nil {
		if err := globalManualRegimeOwner.publishHeld(storageLayoutCfg, store.persistenceHoldCauses); err != nil {
			fmt.Fprintf(os.Stderr, "[manual-regime] WARN: owner identity publication failed; every command-line manual-open and manual-add that sends an order refuses in every feed mode, and command-line regime admission stays disabled, until this scheduler restarts and publishes: %v\n", err)
		} else {
			store.setHoldCauseSignal(globalManualRegimeOwner.signalPersistenceCauses)
		}
		defer globalManualRegimeOwner.withdraw()
	}

	tradeRecorder = store.InsertTrade
	modelOnlyCloseUpdater = store.ReconcileModelOnlyClose
	modelOnlyCloseBasisLoader = store.LoadModelOnlyCloseBasis
	modelOnlyCloseAbandonMarker = store.MarkModelOnlyCloseAbandoned

	if strings.TrimSpace(cfg.ReplayLogPath) != "" {
		dl, dlErr := OpenDecisionLogDB(cfg.ReplayLogPath)
		if dlErr != nil {
			fmt.Fprintf(os.Stderr, "Failed to open replay decision log: %v\n", dlErr)
			os.Exit(1)
		}
		decisionLog = dl
		defer decisionLog.Close()
		decisionLogWriter = decisionLog.InsertDecision
	}
	rebuildReplayLiveSources(cfg)

	initShutdownContexts()
	context.AfterFunc(shutdownReadOnlyCtx, delivery.cancelAdvisory)

	websocketFeed := cfg.marketFeedWebsocketEnabled()
	sharedFeed := cfg.marketFeedSharedEnabled()
	deadlineFeed := cfg.marketFeedDeadlineScheduled()
	var feedLedger *feedRequestLedger
	var feedAuthority *feedWeightAuthority
	feedOwnerCtx := shutdownReadOnlyCtx
	if !readOnlyReport && anyHyperliquidLive(cfg) {
		hlWeight.publishDemand(&feedAuthDemand{})
	}
	var feedReq feedRequirements
	if websocketFeed && !readOnlyReport {
		derived, ferr := deriveFeedRequirements(cfg)
		if ferr != nil {
			fmt.Fprintf(os.Stderr, "[feed] CRITICAL: %v\n", ferr)
			sendStartupRefusalDM(notifier, "Market feed", ferr.Error())
			cleanupNotifier()
			os.Exit(1)
		}
		feedReq = derived
		feedLedger = newFeedRequestLedger(cfg.MarketFeedWeightBudget.budget(), false, nil)
		if policy := cfg.MarketFeedWeightBudget.budget().weightPolicy(); policy != nil {
			feedAuthority = newFeedWeightAuthority(feedAuthorityRoleEmbedded, *configPath, nil)
			feedAuthority.attach(feedLedger)
			hlWeight.adopt(feedAuthority)
			fmt.Printf("[feed] %s\n", feedAuthorityStartupLine(feedAuthority))
			if code := startFeedAuthority(feedAuthority, policy, notifier, "[feed]"); code != 0 {
				cleanupNotifier()
				os.Exit(code)
			}
			go feedAuthority.runHeartbeat(shutdownReadOnlyCtx)
		} else {
			hlWeight.join(feedLedger)
		}
		feedOwnerCtx = withFeedLedger(shutdownReadOnlyCtx, feedLedger)
	}
	installHLReadBudget(feedLedger)
	if !readOnlyReport {
		if feedAuthority == nil {
			hlWeight.start(shutdownReadOnlyCtx)
		}
		fmt.Println(hlWeightStartupLine())
		hlReadBudgetState.Load().ledger.setProtectiveDemand(hlSelectedProtectiveDemand(cfg, hlProtectiveLoad{}))
	}

	state, storageOrphans, identityLines, bindingLines, err := prepareStartupStateReport(cfg, store, !readOnlyReport)
	for _, line := range identityLines {
		fmt.Println(line)
	}
	for _, line := range bindingLines {
		fmt.Println(line)
	}
	if err != nil {
		var identityErr *robinhoodIdentityStartupError
		if errors.As(err, &identityErr) {
			msg := fmt.Sprintf("%v (exit %d)", identityErr.err, ExitStorageOwnership)
			fmt.Fprintf(os.Stderr, "[storage] CRITICAL: refusing to start: %s\n", msg)
			sendStartupRefusalDM(notifier, "Robinhood coin identity", msg)
			cleanupNotifier()
			os.Exit(ExitStorageOwnership)
		}
		var bindingErr *robinhoodBindingStartupError
		if errors.As(err, &bindingErr) {
			msg := fmt.Sprintf("%v (exit %d)", bindingErr.err, ExitStorageOwnership)
			fmt.Fprintf(os.Stderr, "[storage] CRITICAL: refusing to start: %s\n", msg)
			sendStartupRefusalDM(notifier, "Robinhood account binding", msg)
			cleanupNotifier()
			os.Exit(ExitStorageOwnership)
		}
		fmt.Fprintf(os.Stderr, "Failed to load state: %v\n", err)
		os.Exit(1)
	}
	startupCash := []settingsStartupCashStage{{cash: snapshotStrategyCash(state)}}
	ValidateState(state, cfg.Strategies)
	startupCash = append(startupCash, settingsStartupCashStage{reason: "startup_cash_clamp", cash: snapshotStrategyCash(state)})
	persistedStrategyIDs := make(map[string]bool, len(state.Strategies))
	for id := range state.Strategies {
		persistedStrategyIDs[id] = true
	}
	newBookTradeTotals, err := loadNewBookTradeTotals(cfg, state, store)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to load state: %v\n", err)
		os.Exit(1)
	}

	if !readOnlyReport {
		contracts := pythonConfigContracts.with(pythonContractsFromState(cfg, state, &sync.RWMutex{}, store))
		added := contracts.addedTo(pythonConfigContracts).list(pythonContractRequired)
		for _, c := range added {
			fmt.Printf("[python-contracts] required by the saved state: %s (%s)\n", c.Key, c.reasonText())
		}
		requirePythonContracts(added)
		pythonContracts.bind(func(msg string) {
			if notifier.HasOwner() {
				notifier.SendOwnerDM(msg)
			}
		})
		defer pythonContracts.waitSent(pythonContractSendWait)
		pythonContracts.publish(newPythonContractGeneration(contracts, *once))
	}

	resolveCapitalPct(cfg.Strategies, feedRestHLCapitalBasis)

	var initialCapitalChangeInfos, initialCapitalChangeErrors []string
	if !readOnlyReport {
		initialCapitalChangeInfos, initialCapitalChangeErrors = ReconcileConfigInitialCapital(cfg, state, store)
	}
	startupCash = append(startupCash, settingsStartupCashStage{reason: "startup_initial_capital_reconcile", cash: snapshotStrategyCash(state)})

	sharedWalletTransitionBlockers := sharedWalletPoolTransitionBlockers(cfg.Strategies, state)
	var sharedWalletTransitionWarnings []string
	for i := range cfg.Strategies {
		sc := &cfg.Strategies[i]
		if sc.CapitalPct == 0 {
			syncHyperliquidLiveCapital(sc)
		}
		s, stateExisted := state.Strategies[sc.ID]
		if !stateExisted {
			s, err = newStrategyBook(*sc, newBookTradeTotals)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Failed to load state: %v\n", err)
				os.Exit(1)
			}
			state.Strategies[sc.ID] = s
			fmt.Printf("  Initialized strategy: %s (type=%s, capital=$%.0f)\n", sc.ID, sc.Type, sc.Capital)
		} else {
			if s.RiskState.MaxDrawdownPct != sc.MaxDrawdownPct {
				fmt.Printf("  Updated %s max_drawdown_pct: %.0f%% → %.0f%%\n", sc.ID, s.RiskState.MaxDrawdownPct, sc.MaxDrawdownPct)
				s.RiskState.MaxDrawdownPct = sc.MaxDrawdownPct
			}
			s.Platform = sc.Platform
			if sc.Platform == "hyperliquid" && sc.Type == "perps" && sc.Leverage > 0 {
				for sym, pos := range s.Positions {
					if pos == nil {
						continue
					}
					if pos.Leverage != sc.Leverage {
						fmt.Printf("  hl-heal: %s %s leverage %v → %v (config)\n", sc.ID, sym, pos.Leverage, sc.Leverage)
						pos.Leverage = sc.Leverage
					}
				}
			}
		}
		transitionErr := sharedWalletTransitionBlockers[sc.ID]
		poolTransition := sharedWalletPoolStateUnchanged
		if transitionErr == nil {
			poolTransition, transitionErr = applySharedWalletPoolStateMode(*sc, s)
		}
		if transitionErr != nil {
			msg := deferSharedWalletPoolTransition(sc, transitionErr)
			fmt.Fprintf(os.Stderr, "[CRITICAL] %s\n", msg)
			sharedWalletTransitionWarnings = append(sharedWalletTransitionWarnings, msg)
			continue
		}
		if poolTransition != sharedWalletPoolStateUnchanged {
			if stateExisted && !readOnlyReport {
				if err := store.PersistSharedWalletPoolStateTransition(s); err != nil {
					fmt.Fprintf(os.Stderr, "Failed to persist shared-wallet pool state for %s: %v\n", sc.ID, err)
					os.Exit(1)
				}
			}
			switch poolTransition {
			case sharedWalletPoolStateEntered:
				fmt.Printf("  Reset %s virtual allocation for shared-wallet pool budgeting\n", sc.ID)
			case sharedWalletPoolStateLeft:
				fmt.Printf("  Reseeded %s allocated cash book at $%.2f after leaving shared-wallet pool budgeting\n", sc.ID, s.InitialCapital)
			}
		}
	}

	startupCash = append(startupCash, settingsStartupCashStage{reason: "startup_shared_wallet_reset_or_reseed", cash: snapshotStrategyCash(state)})

	configIDs := make(map[string]bool)
	for _, sc := range cfg.Strategies {
		configIDs[sc.ID] = true
	}
	pruned := false
	for id := range state.Strategies {
		if !configIDs[id] {
			delete(state.Strategies, id)
			fmt.Printf("  Pruned stale strategy: %s\n", id)
			pruned = true
		}
	}
	for _, line := range syncPaperFundingEligibility(state, cfg.Strategies, paperFundingClock()) {
		fmt.Println(line)
	}
	for _, orphan := range storageOrphans {
		fmt.Printf("  Pruned stale strategy: %s [%s state file, %d position(s)]\n", orphan.StorageID, orphan.Role, orphan.PositionCount)
		if orphan.PositionCount > 0 {
			fmt.Fprintf(os.Stderr, "[storage] WARN: stale strategy %s in the %s state file still holds %d position(s); the next save of that file drops the row\n",
				orphan.StorageID, orphan.Role, orphan.PositionCount)
		}
		pruned = true
	}

	if !readOnlyReport {
		if err := store.LoadEntryGuards(state, cfg.Strategies, persistedStrategyIDs); err != nil {
			fmt.Fprintf(os.Stderr, "Failed to load closed-bar entry records: %v\n", err)
			os.Exit(1)
		}
		for _, line := range entryGuardStartupLines(state) {
			fmt.Println(line)
		}
		sendLines, err := hlSendIntentStartupLines(store)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to load the open Hyperliquid order records: %v\n", err)
			os.Exit(1)
		}
		for _, line := range sendLines {
			fmt.Println(line)
		}
		for _, line := range stopHoldStartupLines(state) {
			fmt.Println(line)
		}
		if err := store.LoadRobinhoodOrderGuards(state, cfg.Strategies); err != nil {
			msg := fmt.Sprintf("Robinhood order attempts: %v", err)
			fmt.Fprintf(os.Stderr, "[storage] CRITICAL: refusing to start: %s (exit %d)\n", msg, ExitStorageOwnership)
			sendStartupRefusalDM(notifier, "Storage layout", fmt.Sprintf("%s (exit %d)", msg, ExitStorageOwnership))
			cleanupNotifier()
			os.Exit(ExitStorageOwnership)
		}
		for _, line := range robinhoodOrderStartupLines(state) {
			fmt.Println(line)
		}
		if err := store.LoadOKXProtections(state, cfg.Strategies); err != nil {
			msg := fmt.Sprintf("OKX stop protection: %v", err)
			fmt.Fprintf(os.Stderr, "[storage] CRITICAL: refusing to start: %s (exit %d)\n", msg, ExitStorageOwnership)
			sendStartupRefusalDM(notifier, "Storage layout", fmt.Sprintf("%s (exit %d)", msg, ExitStorageOwnership))
			cleanupNotifier()
			os.Exit(ExitStorageOwnership)
		}
		liveATRLines, err := store.LoadLiveATRStops(state, cfg)
		if err != nil {
			msg := fmt.Sprintf("live_atr_stop state: %v", err)
			fmt.Fprintf(os.Stderr, "[storage] CRITICAL: refusing to start: %s (exit %d)\n", msg, ExitStorageOwnership)
			sendStartupRefusalDM(notifier, "Storage layout", fmt.Sprintf("%s (exit %d)", msg, ExitStorageOwnership))
			cleanupNotifier()
			os.Exit(ExitStorageOwnership)
		}
		for _, line := range liveATRLines {
			fmt.Println(line)
			if strings.HasPrefix(line, "[WARN]") {
				notifier.SendOwnerDM(strings.TrimPrefix(line, "[WARN] "))
			}
		}
		if err := validateOKXStopStartup(state, cfg.Strategies); err != nil {
			fmt.Fprintf(os.Stderr, "[okx-stop] CRITICAL: refusing to start: %v\n", err)
			sendStartupRefusalDM(notifier, "OKX stop", err.Error())
			cleanupNotifier()
			os.Exit(1)
		}
		for _, sc := range cfg.Strategies {
			if !okxIsLive(sc.Args) || !okxStopWanted(sc) || state.Strategies[sc.ID].OKXProtection.unresolved() {
				continue
			}
			_, err := okxPreflightAllowsEntry(okxSymbol(sc.Args))
			if err == nil && strategyHasOpenPositions(state.Strategies[sc.ID]) {
				err = fmt.Errorf("the book has an open position with no saved stop")
			}
			if err != nil {
				msg := fmt.Sprintf("OKX stop startup check for %s failed: %v. New entries require a fresh preflight. Verify any open position has a stop.", sc.ID, err)
				fmt.Fprintln(os.Stderr, "[okx-stop] WARN:", msg)
				notifier.SendOwnerDM(msg)
			}
		}
		notifyRobinhoodHeldBooks(state, cfg.Strategies, &sync.RWMutex{}, notifier, time.Now())
	}

	if !readOnlyReport {
		if err := quoteStartupRecoveryFor(shutdownReadOnlyCtx, store); err != nil {
			fmt.Fprintf(os.Stderr, "[quote] CRITICAL: refusing to start: startup quote recovery failed: %v (exit %d)\n", err, ExitStorageOwnership)
			sendStartupRefusalDM(notifier, "Quote recovery", fmt.Sprintf("%v (exit %d)", err, ExitStorageOwnership))
			cleanupNotifier()
			os.Exit(ExitStorageOwnership)
		}
	}

	startupPartitions := activePartitions(cfg.Strategies)
	liveCount, paperCount := scopeStrategyCounts(cfg.Strategies)
	fmt.Printf("[config] portfolio scopes: live=%d paper=%d strategies\n", liveCount, paperCount)
	for _, part := range startupPartitions {
		if part.Source == "" {
			continue
		}
		fmt.Printf("[config] paper source %q (%s): %d strategies\n", part.Source, cfg.paperSourceLabel(part.Source), len(strategiesInPartition(cfg.Strategies, part)))
	}

	if pruned {
		for _, part := range startupPartitions {
			prs := state.partitionRisk(part)
			if prs.PeakValue <= 0 || prs.PeakRebaselinePending {
				continue
			}
			oldPeak := prs.PeakValue
			newPeak := rebaselinePortfolioPeakAfterPruneForPartition(state, cfg, part, nil)
			if newPeak != oldPeak {
				prs.PeakValue = newPeak
				fmt.Printf("  Portfolio peak rebaselined after prune [%s]: $%.0f -> $%.0f\n", partitionLabel(part), oldPeak, newPeak)
			}
		}
	}

	directionConfigWarnings := ValidatePerpsDirectionConfig(state, cfg)

	for _, line := range liveATRStopStartupLines(cfg) {
		fmt.Println(line)
	}
	atrMethodDriftWarnings := checkATRMethodDriftAtStartup(state, cfg)

	hedgeStateWarnings := validateHedgeStateConsistency(state, cfg)

	paperManualWarnings := newPaperManualWarningTracker()
	paperManualWarnings.printNew(collectPaperManualPositionWarnings(cfg, state))
	paperManualLimitWarnings := paperManualLimitRowStartupWarnings(cfg, store.LoadPendingLimitOrders)
	for _, msg := range paperManualLimitWarnings {
		fmt.Printf("[WARN] %s\n", msg)
	}

	for _, part := range startupPartitions {
		prs := state.partitionRisk(part)
		if prs.PeakValue != 0 {
			continue
		}
		if partitionHasPersistedState(cfg.Strategies, part, persistedStrategyIDs) {
			fmt.Printf("  Portfolio peak for the %s scope will seed from its current book value on the first cycle (strategies already carry state)\n", partitionLabel(part))
			continue
		}
		total := computeInitialPortfolioPeakForPartition(cfg.Strategies, part, nil)
		prs.PeakValue = total
		fmt.Printf("  Portfolio peak initialized [%s]: $%.0f\n", partitionLabel(part), total)
	}

	ClearLatchedKillSwitchSharedWallet(state, cfg.Strategies, startupSharedWalletBalance)

	logMgr, err := NewLogManager(cfg.LogDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to setup logging: %v\n", err)
		os.Exit(1)
	}
	defer logMgr.Close()

	var settingsJournalRun *settingsJournal
	if !readOnlyReport {
		settingsJournalRun = startSettingsJournal(store, newSettingsJournalRunID())
		settingsJournalRun.adoptStartup(cfg, persistedStrategyIDs)
		startupCash = append(startupCash, settingsStartupCashStage{reason: "startup_other_adjustment", cash: snapshotStrategyCash(state)})
		recordStartupCashEvents(settingsJournalRun, cfg, startupCash)
		if !*once {
			settingsJournalRun.startRetention(cfg.settingsJournalRetentionDays())
			settingsJournalRun.serveCaptureSync()
		}
		defer settingsJournalRun.close()
	}

	var mu sync.RWMutex

	if !readOnlyReport {
		reportHLReadBudget(cfg, refreshHLProtectiveDemand(cfg, state, store, &mu))
		go keepHLDemandCurrent(shutdownReadOnlyCtx, cfg, state, store, &mu)
	}

	if !readOnlyReport {
		go strategyEngineShadows.run(shutdownReadOnlyCtx)
		strategyEngineShadows.sync(cfg)
	}

	statusPort := resolveStatusPort(*statusPortFlag, cfg.StatusPort)
	server := NewStatusServer(state, &mu, cfg.StatusToken, cfg.Strategies, store)
	server.settingsJournal = settingsJournalRun
	server.UpdatePaperSources(cfg.PaperSources)
	server.SetConfigContext(*configPath, cfg)
	tuningManager, tuningErr := newTuningRunManager(*configPath, nil, cfg.tuningMaxRetainedRuns())
	if tuningErr != nil {
		fmt.Printf("[WARN] tuning API unavailable: %v\n", tuningErr)
	} else {
		server.tuning = tuningManager
	}
	feedbackAnalysisManager := startTradeFeedbackAnalysis(server, store, cfg.StatusToken, runTradeFeedbackValidator)
	defer feedbackAnalysisManager.shutdown()
	if !*once && !readOnlyReport {
		improvementService := startStrategyImprovement(server, store, tuningManager, feedbackAnalysisManager)
		defer improvementService.stop()
	}
	var driftManager *driftRunManager
	if !*once && !readOnlyReport {
		if dm, driftErr := newDriftRunManager(*configPath, cfg.backtestDriftSettings(), nil); driftErr != nil {
			fmt.Printf("[WARN] backtest drift API unavailable: %v\n", driftErr)
		} else {
			driftManager = dm
			driftManager.setRosterProvider(func() []string {
				server.strategiesMu.RLock()
				defer server.strategiesMu.RUnlock()
				ids := make([]string, len(server.strategies))
				for i, sc := range server.strategies {
					ids[i] = sc.ID
				}
				return ids
			})
			driftManager.runner = makeDriftWorkerRunner(driftWorkerDeps{
				StateMu:      &mu,
				StrategiesMu: &server.strategiesMu,
				Config:       func() *Config { return cfg },
				Store:        store,
				Journal:      settingsJournalRun,
				Manager:      driftManager,
			})
			driftManager.setVenueBudget(newDriftVenueBudget(driftManager.rootDir, cfg.marketFeedMode()))
			server.drift = driftManager
			driftManager.start(shutdownReadOnlyCtx)
			defer driftManager.stop()
		}
	}
	markSchedulerStarted()
	if tuningManager != nil {
		go tuningManager.run(shutdownReadOnlyCtx)
	}
	var tuningActivation *tuningActivator
	if !*once && !readOnlyReport {
		if act, actErr := newTuningActivator(*configPath); actErr != nil {
			fmt.Printf("[WARN] tuning activation unavailable: %v\n", actErr)
		} else {
			tuningActivation = act
			server.tuningActivation = act
		}
	}
	globalRegimeOverrideOperator = newRegimeOverrideOperator()
	globalRegimeOverrideOperator.RunBoundary(regimeOverrideBoundaryDeps{Cfg: cfg, Store: store, Server: server, Notify: notifier, ReadOnly: readOnlyReport})
	armMainLoopDeadline(mainLoopWorkBudget)
	if !*once && !readOnlyReport {
		if stateDisk := newStateDiskMonitor(store.Layout(), notifier, delivery); stateDisk != nil {
			server.stateDisk = stateDisk
			go stateDisk.run(shutdownReadOnlyCtx)
		}
	}
	server.ConfigureDashboardCandles(cfg.DashboardCandles)
	server.Start(statusBindHost, statusPort)
	server.StartDashboardCandles(shutdownReadOnlyCtx)

	mu.RLock()
	binanceUSVenue.budget.setTradingDemand(binanceUSTradingDemand(cfg, state, buildPricePlan(cfg.Strategies, state, currentBinanceUSReadSelection())))
	mu.RUnlock()
	diagWorker := newTradeDiagnosticsWorker(FetchUICandles, store.UpdateTradeDiagnosticsMetrics)
	diagWorker.splitStorage = store.Split()
	diagWorker.UpdateStrategies(cfg.Strategies)
	tradeDiagnosticsRecorder = store.InsertTradeDiagnostics
	tradeDiagnosticsEnqueue = diagWorker.Enqueue
	go diagWorker.run(shutdownReadOnlyCtx)
	if !readOnlyReport {
		if entryStyles := globalEntryStyles.prepare(); globalEntryStyles.commit(entryStyles) {
			globalEntryStyles.reportFailure(entryStyles)
		}
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	stopCh := make(chan struct{})
	go func() {
		select {
		case sig := <-sigCh:
			fmt.Printf("\nReceived %s, draining...\n", sig)
		case <-containerRestartCh:
			fmt.Println("\n[restart] container restart: draining...")
		}
		beginDrain()
		close(stopCh)
	}()

	fmt.Printf("Notification backends: %d active\n", notifier.BackendCount())
	server.SetNotifier(notifier)

	llmWorker := newLLMEntryAnalysisWorker(
		runEntryAnalysis,
		func(job llmEntryAnalysisJob, verdict string) {
			mu.Lock()
			defer mu.Unlock()
			s, ok := state.Strategies[job.StrategyID]
			if !ok {
				return
			}
			if pos := s.Positions[job.Symbol]; pos != nil && pos.TradePositionID == job.PositionID {
				pos.LLMVerdict = verdict
			}
		},
		func(job llmEntryAnalysisJob, res *LLMEntryAnalysisResult) {
			for _, route := range notifier.tradeAlertRoutes(job.Platform, job.StratType, job.IsLive, job.PaperSource) {
				msg := formatLLMEntryAnalysisDigest(job, res, route.plainText)
				if job.Params.NotifyDM && route.dmDest != "" {
					if err := sendTradeDestination(route.notifier, route.dmDest, msg); err != nil {
						fmt.Printf("[notify] LLM analysis DM failed: %v\n", err)
					}
				}
				if job.Params.NotifyChannel {
					if route.channel != "" {
						if err := route.notifier.SendMessage(route.channel, msg); err != nil {
							fmt.Printf("[notify] LLM analysis digest failed: %v\n", err)
						}
					}
					if route.liveChan != "" {
						if err := route.notifier.SendMessage(route.liveChan, msg); err != nil {
							fmt.Printf("[notify] LLM analysis digest (live channel) failed: %v\n", err)
						}
					}
				}
			}
		},
	)
	llmEntryAnalysisEnqueue = llmWorker.Enqueue
	go llmWorker.run(shutdownReadOnlyCtx)
	var diMomentum *diMomentumRuntime
	if !*once && !readOnlyReport {
		diMomentum = startDIMomentumRuntime(shutdownReadOnlyCtx, cfg, state, &mu, store, notifier, delivery)
	}
	if anyStrategyUsesLLMEntryAnalysis(cfg) && os.Getenv(llmEntryAnalysisAPIKeyEnv) == "" {
		fmt.Printf("[WARN] llm_entry_analysis enabled but %s is not set — analyses will fail (advisory only, trading unaffected)\n", llmEntryAnalysisAPIKeyEnv)
	}

	slashPolicy := slashCommandPolicyFor(cfg)
	if d := notifier.DiscordBackend(); d != nil {
		d.bindSlashCommandContext(server, cfg)
		slashCommandsOffHint.Store(!slashPolicy.Enabled)
	}

	defer func() {
		for _, line := range quoteShutdownCleanupFor(store) {
			fmt.Println("[shutdown] [quote] " + line)
		}
		runDrain()
		mu.Lock()
		if err := SaveStateWithStore(state, store); err != nil {
			fmt.Fprintf(os.Stderr, "[shutdown] Failed to save state: %v\n", err)
		} else {
			fmt.Println("[shutdown] State saved.")
		}
		mu.Unlock()
		fmt.Println("[shutdown] Complete.")
	}()

	if notifier.HasOwner() {
		tradePersistWarn = func(msg string) {
			notifier.SendOwnerDM("[state] " + msg)
		}
		decisionLogPersistWarn = func(msg string) {
			notifier.SendOwnerDM("[replay] " + msg)
		}
		replayDriftWarn = func(msg string) {
			notifier.SendOwnerDM("[replay] " + msg)
		}
		initialCapitalGuardWarn = func(msg string) {
			notifier.SendOwnerDM("[state] " + msg)
		}
	}

	if notifier.HasOwner() {
		for _, msg := range initialCapitalChangeInfos {
			notifier.SendOwnerDM("[state] " + msg)
		}
		for _, msg := range initialCapitalChangeErrors {
			notifier.SendOwnerDM("[state] ERROR: " + msg)
		}
	}

	if len(sharedWalletTransitionWarnings) > 0 && notifier.HasOwner() {
		for _, msg := range sharedWalletTransitionWarnings {
			notifier.SendOwnerDM("[state] CRITICAL: " + msg)
		}
	}

	if len(directionConfigWarnings) > 0 && notifier.HasOwner() {
		for _, msg := range directionConfigWarnings {
			notifier.SendOwnerDM("[state] " + msg)
		}
	}

	if len(atrMethodDriftWarnings) > 0 && notifier.HasOwner() {
		for _, msg := range atrMethodDriftWarnings {
			notifier.SendOwnerDM("[state] " + msg)
		}
	}

	if len(hedgeStateWarnings) > 0 && notifier.HasOwner() {
		for _, msg := range hedgeStateWarnings {
			notifier.SendOwnerDM("[state] " + msg)
		}
	}

	sendPaperManualStartupWarnings(notifier, paperManualLimitWarnings)

	notifyDirectionalCertStartupSummary(notifier, directionalCertSummaryLines)

	if len(noEdgeWarnings) > 0 && notifier.HasOwner() {
		for _, msg := range noEdgeWarnings {
			notifier.SendOwnerDM("[config] " + msg)
		}
	}

	if missingStateWarning != "" && notifier.HasOwner() {
		notifier.SendOwnerDM("[state] " + missingStateWarning)
	}

	if notifier.HasOwner() {
		for _, note := range tuningStartupNotes {
			notifier.SendOwnerDM("[tuning-activation] " + note)
		}
	}

	if *summary != "" {
		runSummaryAndExit(*summary, cfg, state, store, notifier)
	}

	if *leaderboard {
		if !notifier.HasBackends() {
			fmt.Fprintf(os.Stderr, "No notification backends configured\n")
			exitReport(1)
		}
		if len(state.Strategies) == 0 {
			fmt.Fprintln(os.Stderr, "No strategies configured; nothing to post")
			exitReport(0)
		}
		book := readPriceViews(planPricesFor(cfg.Strategies, state))
		sharpeByStrategy := ComputeSharpeByStrategy(LoadClosedPositionsByStrategy(store, cfg), cfg, state)
		lifetimeStats := loadLifetimeStatsBestEffort(store, "[leaderboard]")
		if err := PostLeaderboard(cfg, state, book, sharpeByStrategy, lifetimeStats, notifier); err != nil {
			fmt.Fprintf(os.Stderr, "Leaderboard post failed: %v\n", err)
			exitReport(1)
		}
		exitReport(0)
	}

	reloadCh := make(chan struct{}, 1)
	hupCh := make(chan os.Signal, 1)
	signal.Notify(hupCh, syscall.SIGHUP)
	defer signal.Stop(hupCh)
	go func() {
		for range hupCh {
			select {
			case reloadCh <- struct{}{}:
			default:
				fmt.Println("[reload] SIGHUP received while reload is pending; coalescing")
			}
		}
	}()

	if cfg.MigrationBaseVersion() < CurrentConfigVersion || cfg.NoEdgeMigrationReport().changedLegacyInput() {
		go runConfigMigrationDM(cfg, notifier, *configPath)
	}

	if *once {
		pythonContracts.logWithoutInterpreter()
	} else {
		pythonContracts.startToolPass(shutdownReadOnlyCtx)
	}

	if hlAgentStatusEnabled(cfg) {
		firstDelay := runHLAgentStatusStartup(notifier)
		if !*once {
			go runHLAgentStatusMonitor(shutdownReadOnlyCtx, notifier, firstDelay)
		}
	}

	var lastNotifiedHash string

	if cfg.AutoUpdate != "off" {
		checkForUpdates(cfg, notifier, &lastNotifiedHash, &mu, state, store)
	}

	sharedOptionPricers := newOptionPricers()
	optionSettlementAlerts := newOptionSettlementAlertThrottle()
	fmt.Println("Option pricers ready (deribit: exact ticker + delivery price, okx: deribit_proxy, ibkr: " + optionMarksScript + " --platform=ibkr, robinhood: go)")
	if warning := robinhoodOptionCalendarWarning(cfg, tradingNow()); warning != "" {
		fmt.Fprintln(os.Stderr, "[robinhood-options] WARN: "+warning)
		notifier.SendOwnerDM("Robinhood options: " + warning)
	}

	fmt.Println(marketFeedStartupLine(cfg))
	var feedOwner *marketFeedOwner
	feedAlerts := feedAlertProducer{delivery: delivery, notifier: notifier, logf: func(format string, a ...any) { fmt.Printf(format+"\n", a...) }}
	var sharedClient *sharedFeedClient
	lastEvaluated := make(map[string]feedEvaluationMark)
	sharedSkipLogged := make(map[int64]bool)
	if sharedFeed {
		derived, ferr := deriveFeedRequirements(cfg)
		if ferr != nil {
			fmt.Fprintf(os.Stderr, "[feed] CRITICAL: %v\n", ferr)
			sendStartupRefusalDM(notifier, "Market feed", ferr.Error())
			cleanupNotifier()
			os.Exit(1)
		}
		feedReq = derived
		sharedClient = newSharedFeedClient(cfg)
		fmt.Printf("[feed-audit] event=start at=%d pid=%d\n", time.Now().Unix(), os.Getpid())
		globalMarketFeedStatus.setShared(sharedClient)
		checkSharedFeedCoverage(sharedClient, "startup", feedReq, feedConsumerCadences(cfg), notifier)
	}
	if websocketFeed {
		feedOwner = newMarketFeedOwner(nil, func(format string, a ...any) { fmt.Printf(format+"\n", a...) })
		feedOwner.SetRequestLedger(feedLedger)
		fmt.Printf("[feed] embedded owner request totals are logged without a limit; %s\n", formatFeedWeightPolicy(cfg.MarketFeedWeightBudget.budget().weightPolicy()))
		fmt.Printf("[feed] closed-bar correction: re-read at close%s, counted as request reason correction\n",
			formatFeedCorrectionOffsets(feedCorrectionOffsets))
		globalMarketFeedStatus.setOwner(feedOwner)
		feedLedger.openStartup()
		ready := feedOwner.ApplyGeneration(feedOwnerCtx, feedReq)
		go feedOwner.Run(feedOwnerCtx)
		select {
		case <-ready:
		case <-time.After(feedStartupBudget):
			fmt.Printf("[feed] startup budget %s elapsed before every key was ready; unready keys hold entries until they recover\n", feedStartupBudget)
		}
		for _, r := range feedOwner.Readiness() {
			fmt.Printf("[feed] %s: %s (%d/%d bars)\n", r.Key, r.Status, r.Bars, r.Required)
		}
	}

	hlLotMetadata.configure(feedOwnerCtx)
	refreshStrategyEngineLots(cfg)
	switch {
	case !hlPaperNeedsLots(cfg):
	case HasLiveStrategy(cfg.Strategies):
		fmt.Println("[hl-lot] startup: live strategies are configured, so the first cycle does not wait for lot sizes; paper entries, adds and partial closes hold until they are ready")
	default:
		lotCtx, cancelLotWait := context.WithTimeout(shutdownReadOnlyCtx, hlLotMetadataFetchTimeout)
		lotErr := hlLotMetadata.awaitRefresh(lotCtx)
		cancelLotWait()
		switch {
		case shutdownReadOnlyCtx.Err() != nil:
			fmt.Println("[hl-lot] startup: the wait for lot sizes stopped for the shutdown")
		case lotErr != nil:
			fmt.Printf("[hl-lot] startup: lot sizes are not ready (%v); the first cycle continues and paper entries, adds and partial closes hold until a refresh succeeds\n", lotErr)
		default:
			fmt.Printf("[hl-lot] startup: lot sizes are ready at %s\n", hlInfoEndpoint())
		}
	}
	if !*once {
		go keepStrategyEngineLots(shutdownReadOnlyCtx, hlLotMetadata, hlLotMetadataRetryInitial)
	}
	hlKillSwitchPositionReader := newHLKillSwitchPositionReader(feedOwnerCtx)
	if driftManager != nil {
		if vb := driftManager.getVenueBudget(); vb != nil {
			vb.setBudget(feedOwnerCtx, feedOwner)
			vb.setProtectiveKeep(func() driftProtectiveDemand {
				return driftProtectiveDemandFromRoster(server.tuningStrategySnapshot())
			})
		}
	}

	lastRun := make(map[string]time.Time)
	var lastLiquidationAudit time.Time
	offCycleAuditSaveDirty := false
	lastSummaryPost := cloneTimeMap(state.LastSummaryPost)

	tickSeconds := schedulerTickSeconds(cfg)
	fmt.Printf("Tick interval: %ds (strategies have individual intervals)\n", tickSeconds)
	drawdownWarnThresholdPct := configuredDrawdownWarnThresholdPct(cfg)

	reloadConfigWith := func(allow *tuningActivationMarker) error {
		fmt.Printf("[reload] SIGHUP received; reloading config from %s\n", *configPath)
		reloadSideEvidence := refreshRegimeSideEvidenceForReload()
		nextCfg, err := loadGatedReloadConfig(*configPath, cfg, &mu, allow, reloadSideEvidence)
		if err != nil {
			fmt.Fprintf(os.Stderr, "[reload] ERROR: %s; keeping previous config: %v\n", reloadErrorVerb(err), err)
			return err
		}
		nextContracts := pythonContractsForConfig(nextCfg).with(pythonContractsFromState(nextCfg, state, &mu, store))
		if err := checkPythonContracts(nextContracts.addedTo(pythonContracts.current()).list(pythonContractRequired)); err != nil {
			err = fmt.Errorf("the required Python check failed: %s", cleanPythonDetail(err.Error()))
			fmt.Fprintf(os.Stderr, "[reload] ERROR: reload rejected; keeping previous config: %v\n", err)
			return err
		}
		nextPython := newPythonContractGeneration(nextContracts, *once)
		entryStyles := globalEntryStyles.prepare()
		settingsJournalRun.beginAdoption()
		mu.Lock()
		reloadCashBefore := snapshotStrategyCash(state)
		prevStrategies := append([]StrategyConfig(nil), cfg.Strategies...)
		changes, err := applyHotReloadConfig(cfg, nextCfg, state, notifier, server)
		diMomentum.reloadLocked(cfg)
		reloadCashAfter := snapshotStrategyCash(state)
		if err != nil {
			mu.Unlock()
			settingsJournalRun.finishAdoption(cfg, false)
			recordCashChanges(settingsJournalRun, cfg, reloadCashBefore, reloadCashAfter, "reload_rejected_partial_apply")
			fmt.Fprintf(os.Stderr, "[reload] ERROR: reload rejected; keeping previous config: %v\n", err)
			return err
		}
		tickSeconds = schedulerTickSeconds(cfg)
		drawdownWarnThresholdPct = configuredDrawdownWarnThresholdPct(cfg)
		paperFundingSyncLines := syncPaperFundingEligibility(state, cfg.Strategies, paperFundingClock())
		publishHLReadSelection(cfg)
		publishModelCallsSelection(cfg)
		publishDIMomentumEngine(cfg)
		pythonContracts.publish(nextPython)
		binanceUSVenue.budget.setTradingDemand(binanceUSTradingDemand(cfg, state, buildPricePlan(cfg.Strategies, state, publishBinanceUSReadSelection(cfg))))
		entryStylesCommitted := globalEntryStyles.commit(entryStyles)
		mu.Unlock()
		if entryStylesCommitted {
			globalEntryStyles.reportFailure(entryStyles)
		}
		if !*once {
			pythonContracts.startToolPass(shutdownReadOnlyCtx)
		}
		reportHLReadBudget(cfg, refreshHLProtectiveDemand(cfg, state, store, &mu))
		settingsJournalRun.finishAdoption(cfg, true)
		recordCashChanges(settingsJournalRun, cfg, reloadCashBefore, reloadCashAfter, "fixed_capital_reload")
		for _, line := range paperFundingSyncLines {
			fmt.Println("[reload] " + line)
		}

		diagWorker.UpdateStrategies(cfg.Strategies)
		strategyEngineShadows.sync(cfg)
		refreshStrategyEngineLots(cfg)

		if sharedFeed && sharedClient != nil {
			nextReq, reqErr := deriveFeedRequirements(cfg)
			if reqErr != nil {
				fmt.Fprintf(os.Stderr, "[reload] ERROR: market feed requirements rejected; keeping the previous requirements: %v\n", reqErr)
			} else {
				feedReq = nextReq
				if closed := sharedClient.closeFallbackEpisodes(feedReq); len(closed) > 0 {
					fmt.Printf("[reload] shared market feed key fallback closed without an alert for %s: the reloaded config no longer needs these keys\n", strings.Join(closed, ","))
				}
				fmt.Printf("[reload] shared market feed requirements refreshed (%d keys); each seal is checked against them\n", len(nextReq.Order))
				checkSharedFeedCoverage(sharedClient, "reload", feedReq, feedConsumerCadences(cfg), notifier)
			}
		}
		if websocketFeed && feedOwner != nil {
			nextReq, reqErr := deriveFeedRequirements(cfg)
			if reqErr != nil {
				fmt.Fprintf(os.Stderr, "[reload] ERROR: market feed requirements rejected; keeping the previous generation: %v\n", reqErr)
			} else {
				feedReq = nextReq
				<-feedOwner.ApplyGeneration(feedOwnerCtx, nextReq)
				fmt.Printf("[reload] market feed generation %d published (%d keys)\n", feedOwner.Generation(), len(nextReq.Order))
			}
		}

		setDirectionalCertStore(LoadDirectionalCertSetFailClosed(directionalCertPath(), func(f string, a ...interface{}) {
			fmt.Fprintf(os.Stderr, "[reload] "+f+"\n", a...)
		}))
		reloadCertLines := append(directionalCertStartupSummary(cfg), regimeSideStartupLines(cfg)...)
		for _, line := range reloadCertLines {
			fmt.Printf("[reload] %s\n", line)
		}
		notifyDirectionalCertStartupSummary(notifier, reloadCertLines)

		for _, msg := range newlyIntroducedNoEdgeWarnings(prevStrategies, cfg.Strategies) {
			fmt.Fprintln(os.Stderr, "[reload] "+msg)
			if notifier.HasOwner() {
				notifier.SendOwnerDM("[reload] " + msg)
			}
		}

		if len(changes) == 0 {
			fmt.Println("[reload] Config reload applied: no hot-reloadable changes")
		} else {
			fmt.Printf("[reload] Config reload applied (%d changes):\n", len(changes))
			for _, change := range changes {
				fmt.Printf("[reload]   %s\n", change)
			}
		}
		globalRunEvidence.retainEngineHolds(engineHeldStrategyIDs(cfg.Strategies))
		for _, line := range engineHoldStartupLines(cfg.Strategies) {
			fmt.Println("[reload] " + line)
		}
		fmt.Printf("[reload] Tick interval now %ds\n", tickSeconds)
		return nil
	}
	reloadConfig := func() { _ = reloadConfigWith(nil) }
	processConfigReloads := func() {
		for {
			select {
			case <-reloadCh:
				reloadConfig()
			default:
				return
			}
		}
	}

	lastAutoUpdateCheck := time.Now()

	var resetGoroutineRunning atomic.Bool
	resetReplies := make(chan killSwitchResetRequest, 1)
	resetReplyWake := make(chan struct{}, 1)
	waitForNextPass := func(delay time.Duration) bool {
		armMainLoopDeadline(delay + mainLoopWakeGrace)
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-resetReplyWake:
		case <-tuningActivation.Wake():
		case <-globalRegimeOverrideOperator.Wake():
		case <-reloadCh:
			reloadConfig()
			processConfigReloads()
		case <-stopCh:
			fmt.Println("[shutdown] exiting trading loop.")
			return false
		}
		return true
	}
	afterSkippedCycle := func() bool {
		if *once {
			fmt.Println("--once flag set, exiting with status 1: the cycle was skipped because no price was available.")
			exitStatus = 1
			return false
		}
		return waitForNextPass(skippedCycleRetryDelay)
	}
	sharedWalletRiskBalances := make(map[SharedWalletKey]sharedWalletRiskBalanceSnapshot)
	sharedWalletRiskGeneration := 0
	backfillMovedStopMarkers(cfg, state, &mu)
	var pendingDrainReports []manualDrainReport
	if d := notifier.DiscordBackend(); d != nil && !*once && !readOnlyReport {
		if slashPolicy.Enabled {
			d.installSlashCommandHandler()
		}
		d.startSlashCommandWorker(shutdownReadOnlyCtx, slashPolicy)
	}

	settingsJournalRun.awaitOpening(settingsJournalFirstCycleMax)
	for {
		if isDraining() {
			fmt.Println("[shutdown] draining, exiting trading loop.")
			return
		}
		armMainLoopDeadline(mainLoopWorkBudget)

		mu.RLock()
		settingsJournalRun.beginControlPass(cfg, state)
		mu.RUnlock()

		processConfigReloads()
		syncRegimeAlertPeriod(store, cfg.Regime, time.Now().UTC())
		maybePruneRegimeHistory(store, cfg.Regime, time.Now().UTC())

		cycleStart := time.Now()
		mu.Lock()
		state.CycleCount++
		cycle := state.CycleCount
		mu.Unlock()
		select {
		case req := <-resetReplies:
			mu.Lock()
			res := applyKillSwitchResetReply(state, req, func(p RiskPartition) error { return store.SavePartition(state, p) })
			mu.Unlock()
			if res.Err != nil {
				if res.SaveErr != nil {
					fmt.Printf("[CRITICAL] Failed to save state after kill switch reset (%s scope): %v; latch kept\n", partitionLabel(res.Target), res.SaveErr)
				} else {
					fmt.Printf("[update] Kill switch reset DM got a reply that changed nothing: %q (%v)\n", req.Reply, res.Err)
				}
				notifier.SendOwnerDM(res.Err.Error())
			} else {
				notifier.SendOwnerDM(formatKillSwitchResetAck(res))
				fmt.Printf("[update] Kill switch reset by owner via DM (%s scope); peak $%.2f kept until the first eligible equity reading\n", partitionLabel(res.Target), res.PeakValue)
			}
			releaseKillSwitchResetPrompt(&resetGoroutineRunning)
		default:
		}
		cycleInputsFrom := tradingNow().UTC()
		var othersNextPass time.Time
		totalTrades := 0
		channelTrades := make(map[string]int)
		channelTradeDetails := make(map[string][]string)

		globalRegimeOverrideOperator.RunBoundary(regimeOverrideBoundaryDeps{Cfg: cfg, Store: store, Server: server, Notify: notifier, ReadOnly: readOnlyReport})

		mu.Lock()
		manualAlerts, manualCriticals := drainPendingManualActions(state, cfg, store)
		mu.Unlock()
		for _, ma := range manualAlerts {
			settingsJournalRun.noteControlLane(ma.sc.ID, controlBreakManual)
			sendTradeAlertRows(ma.sc, ma.rows, notifier, cfg.Regime)
			pendingDrainReports = append(pendingDrainReports, manualDrainReport{sc: ma.sc, rows: ma.rows})
		}
		for _, critical := range manualCriticals {
			notifyCloseRearm(notifier, critical)
		}

		limitAlerts := reconcilePendingLimitOrders(state, cfg, store, &mu, notifier, logMgr)
		for _, ma := range limitAlerts {
			settingsJournalRun.noteControlLane(ma.sc.ID, controlBreakLimitReconcile)
			sendTradeAlerts(ma.sc, ma.ss, ma.trades, &mu, notifier, cfg.Regime)
		}

		recoverEntryIntents(cfg, state, store, &mu, notifier, logMgr, tradingNow())
		recoverHLSendIntents(cfg, state, store, &mu, notifier, logMgr, tradingNow())
		stopHolds := stopHoldLane{cfg: cfg, state: state, store: store, mu: &mu, notifier: notifier, logMgr: logMgr}
		stopHolds.run(tradingNow())
		refreshHLProtectiveDemand(cfg, state, store, &mu)
		reportHLWeightMembership(notifier)
		for _, sc := range cfg.Strategies {
			ss := state.Strategies[sc.ID]
			if ss != nil && ss.OKXProtection.unresolved() {
				logger := entryRecoveryLogger(logMgr, sc.ID)
				reconcileOKXProtection(store, sc, ss, &mu, notifier, logger)
				logger.Close()
			}
		}
		recoverRobinhoodOrders(cfg, state, store, &mu, notifier, logMgr, time.Now())
		notifyRobinhoodHeldBooks(state, cfg.Strategies, &mu, notifier, time.Now())
		runPaperManualPositionWarnings(cfg, state, store, &mu, notifier, paperManualWarnings, ownership != nil)

		tuningActivation.RunBoundary(tuningBoundaryDeps{Cfg: cfg, State: state, Store: store, Mu: &mu, Server: server,
			Reload: reloadConfigWith, Venue: readHyperliquidFlatEvidence(), Notify: tuningActivationNotify(notifier), Ctx: shutdownReadOnlyCtx})

		resolveCapitalPct(cfg.Strategies, feedRestHLBalanceReport)
		settingsJournalRun.captureRuntime(cfg, "runtime_capital_resolution")

		mu.RLock()
		intervals := effectiveStrategyIntervals(cfg.Strategies, state.Strategies, cfg.IntervalSeconds, drawdownWarnThresholdPct)
		mu.RUnlock()

		dueAt := cycleStart
		sharedSched := sharedFeedScheduleFor(cfg, sharedClient)
		if sharedSched != nil {
			dueAt = time.Now()
			stale := sharedFeedStaleDeadlines(dueAt, cfg, intervals, lastEvaluated, sharedSched)
			for _, line := range sharedFeedSkipLines(stale, sharedSkipLogged, dueAt, feedEffectiveCadences(cfg, intervals)) {
				fmt.Println(line)
			}
		}
		dueStrategies, evaluationMarks, zeroCapitalSkipped := computeDueSet(dueAt, cfg, intervals, lastRun, lastEvaluated, deadlineFeed, sharedSched)
		for _, id := range zeroCapitalSkipped {
			fmt.Printf("[ERROR] %s: capital_pct set but capital resolved to $0 — skipping\n", id)
			globalRunEvidence.markZeroCapitalSkipped(id, time.Now())
		}
		var sharedDeadline time.Time
		if sharedFeed {
			var deferred int
			dueStrategies, evaluationMarks, sharedDeadline, deferred = splitDueByDeadline(dueStrategies, evaluationMarks)
			if deferred > 0 {
				fmt.Printf("[feed] shared cycle key=%d: %d strategies on a later deadline run in their own cycle next\n", sharedDeadline.Unix(), deferred)
			}
		}
		var engineHeldDue []StrategyConfig
		dueStrategies, engineHeldDue = splitEngineHeldDue(dueStrategies)
		reportEngineHeldDue(engineHeldDue, deadlineFeed, evaluationMarks, lastRun, lastEvaluated, time.Now())

		for _, line := range feedCycleEvaluationSummary(evaluationMarks) {
			fmt.Println(line)
		}

		dueStrategies = orderReplaySourcesBeforeMirrors(dueStrategies)
		settingsJournalRun.noteControlDue(cycle, dueStrategies, engineHeldDue)

		if len(dueStrategies) == 0 && len(engineHeldDue) == 0 {
			if audSec := liquidationAuditIntervalSeconds(cfg.Strategies, intervals); audSec > 0 && os.Getenv("HYPERLIQUID_ACCOUNT_ADDRESS") != "" {
				now := time.Now().UTC()
				if lastLiquidationAudit.IsZero() || now.Sub(lastLiquidationAudit) >= time.Duration(audSec)*time.Second {
					if allPartitionsSaveBlocked(store, cfg) {
						fmt.Println("[CRITICAL] State save failed 3x, skipping off-cycle liquidation audit this pass")
						offCycleAuditSaveDirty = flushOffCycleLiquidationAuditState(state, cfg, store, &mu, 0, offCycleAuditSaveDirty, true)
						lastLiquidationAudit = time.Now().UTC()
						continue
					}
					mutations := runOffCycleLiquidationAudit(cfg.Strategies, state, store, &mu, notifier, logMgr, cfg.Regime)
					lastLiquidationAudit = time.Now().UTC()
					offCycleAuditSaveDirty = flushOffCycleLiquidationAuditState(state, cfg, store, &mu, mutations, offCycleAuditSaveDirty, false)
					continue
				}
				delay := cycleSchedulerDelay(cfg, intervals, lastRun, lastEvaluated, time.Now(), tickSeconds, deadlineFeed, sharedFeedScheduleFor(cfg, sharedClient))
				if wait := time.Until(lastLiquidationAudit.Add(time.Duration(audSec) * time.Second)); wait < delay {
					delay = wait
				}
				if minTick := time.Duration(tickSeconds) * time.Second; delay < minTick {
					delay = minTick
				}
				if !waitForNextPass(delay) {
					return
				}
				continue
			}
			delay := cycleSchedulerDelay(cfg, intervals, lastRun, lastEvaluated, time.Now(), tickSeconds, deadlineFeed, sharedFeedScheduleFor(cfg, sharedClient))
			if !waitForNextPass(delay) {
				return
			}
			continue
		}

		logDebugf("\n=== Cycle %d starting at %s (%d/%d strategies due) ===\n",
			cycle, cycleStart.UTC().Format("2006-01-02 15:04:05 UTC"),
			len(dueStrategies), len(cfg.Strategies))

		feedCtx := &marketFeedContext{Enabled: deadlineFeed, Requirements: feedReq, Interval: cfg.IntervalSeconds}
		var cycleFeedReqs cycleMarketRequirements
		diMomentumEvaluated := make(map[string]bool)
		sharedFetchStatus := ""
		var sharedFetchReport sharedFeedFetchReport
		if sharedFeed && sharedClient != nil && len(evaluationMarks) > 0 {
			cycleFeedReqs = cycleRequirementsForDue(dueStrategies, feedReq)
			sharedKey := sharedDeadline.Unix()
			snap, report := sharedClient.Fetch(shutdownReadOnlyCtx, sharedKey, cycleFeedReqs)
			sharedFetchStatus = report.Status
			sharedFetchReport = report
			feedCtx.Snapshot = snap
			diMomentum.observePublication(diMomentumPublication{Snapshot: snap, Shared: true, SharedStatus: report.Status, SharedEndpoint: report.Endpoint,
				SharedPrimary: sharedClient.primaryEndpointName(), SharedSource: report.Source, SharedInstance: report.Instance, SharedGen: report.Generation, SharedHash: report.Hash})
			server.PublishMarketSnapshot(snap, cycleFeedReqs, true)
			feedCtx.SharedKey = sharedKey
			globalMarketFeedStatus.setSnapshotID(snap.EvaluationID)
			fmt.Println(sharedFeedAuditLine(report, len(evaluationMarks), feedEffectiveCadences(cfg, intervals)))
			for _, alert := range report.Alerts {
				fmt.Println("[feed] " + alert)
				if notifier != nil && notifier.HasBackends() {
					notifier.SendToAllChannels(alert)
					notifier.SendOwnerDM(alert)
				}
			}
		}
		if websocketFeed && feedOwner != nil {
			cycleFeedReqs = cycleRequirementsForDue(dueStrategies, feedReq)
			evalID := cycleEvaluationID(evaluationMarks, cycle)
			feedCtx.Snapshot = sealCycleMarketSnapshot(feedOwnerCtx, feedOwner, cycleFeedReqs, evalID, time.Now().UTC())
			diMomentum.observePublication(diMomentumPublication{Snapshot: feedCtx.Snapshot, Owner: feedOwner})
			server.PublishMarketSnapshot(feedCtx.Snapshot, cycleFeedReqs, false)
			for _, ev := range feedLedger.rateLimitReport(feedRateLimitOutstanding(feedOwner)) {
				fmt.Printf("[feed-ratelimit] evaluation=%s %s\n", evalID, ev.logLine())
				fmt.Printf("[feed] %s\n", formatFeedRateLimitAlert(ev, marketFeedWebsocket, "scheduler"))
				feedAlerts.send(formatFeedRateLimitAlert(ev, marketFeedWebsocket, "scheduler"))
			}
			for _, ev := range feedLedger.weightReport(feedOwner.weightRefusedInputs(), feedOwner.weightInputRequired) {
				fmt.Printf("[feed-weight] evaluation=%s %s\n", evalID, ev.logLine())
				if msg := formatFeedWeightAlert(ev, marketFeedWebsocket, "scheduler"); msg != "" {
					fmt.Printf("[feed] %s\n", msg)
					feedAlerts.send(msg)
				}
			}
			for _, ev := range feedAuthority.sharedReport() {
				msg := formatFeedSharedAlert(ev, marketFeedWebsocket, "scheduler", feedAuthority.label())
				fmt.Printf("[feed-weight-shared] evaluation=%s %s\n", evalID, ev.logLine())
				fmt.Printf("[feed] %s\n", msg)
				feedAlerts.send(msg)
			}
			if line := feedSharedCycleLine(feedLedger); line != "" {
				fmt.Printf("[feed-weight-shared] evaluation=%s %s\n", evalID, line)
			}
			globalMarketFeedStatus.setSnapshotID(evalID)
			if line := marketSnapshotLogLine(feedCtx.Snapshot, cycleFeedReqs); line != "" {
				logOnChangef("feed-snapshot", marketSnapshotHealth(feedCtx.Snapshot, cycleFeedReqs), "%s\n", line)
			}
			for _, line := range formatFeedAlerts(feedOwner.DrainAlerts()) {
				fmt.Println(line)
			}
		}

		mu.RLock()
		plan := buildPricePlan(cfg.Strategies, state, currentBinanceUSReadSelection())
		binanceUSVenue.budget.setTradingDemand(binanceUSTradingDemand(cfg, state, plan))
		mu.RUnlock()
		if debugLogging() {
			fmt.Println(plan.logLine())
		}
		reads := newPriceReads(plan, false)
		feedCtx.prices = reads
		reads.startBinanceUS()
		if why := reads.skipReason(cfg.Strategies); why != "" {
			fmt.Printf("[CRITICAL] %s — skipping cycle\n", why)
			if !afterSkippedCycle() {
				return
			}
			continue
		}
		reads.startOKX()
		reads.startDeribit()
		reads.startFutures()
		reads.readHyperliquid(feedCtx)
		hlPrices := reads.book().lanePrices(laneHyperliquid)

		runPaperFundingCycle(shutdownReadOnlyCtx, state, cfg, store, &mu, websocketFeed || sharedFeed, feedCtx.Snapshot, hlPrices, notifier)

		var totalPV float64
		var totalGap string
		sharedWallets := detectSharedWallets(cfg.Strategies)
		walletBalances := make(map[SharedWalletKey]float64)

		if allPartitionsSaveBlocked(store, cfg) {
			fmt.Println("[CRITICAL] State save failed 3x, skipping trades this cycle")
			recordHeldStrategies(dueStrategies, nil, nil, store, time.Now())
			globalRegimeStore.resetForCycle(time.Now().UTC())
			mu.Lock()
			for _, ss := range state.Strategies {
				if ss != nil {
					ss.SharedWalletValueSet = false
					ss.SharedWalletPerformanceOnly = false
				}
			}
			state.LatestSharedWalletBalances = nil
			state.LatestSharedWalletMembers = nil
			mu.Unlock()
			reads.startRobinhood(startRHQuotes(robinhoodSession, nil, plan.symbols(laneRobinhood)...), nil)
			reads.startRobinhoodStocks(nil)
			reads.waitWithin(priceViewWait, plan.lanes()...)
			mu.RLock()
			totalPV, _ = computeTotalPortfolioValue(cfg.Strategies, state, reads.book(), nil, sharedWallets)
			totalGap = strings.Join(subsetDisplayGaps(cfg.Strategies, state, reads.book(), nil, sharedWallets), "; ")
			mu.RUnlock()
		} else {
			feedCtx.planOptionReads(dueStrategies, state, &mu, &reads.binanceUS)
			feedCtx.startSpotCandles(dueStrategies, cfg)
			feedCtx.startYahooCandles(dueStrategies, cfg)
			feedCtx.startRobinhoodMarks()
			feedCtx.startStockOptionReads(dueStrategies, cfg, state, &mu)
			reads.startRobinhoodStocks(feedCtx.stocks)
			regimeStoreReady := startRegimeStorePopulationWithExports(globalRegimeStore, dueStrategies, cfg.Regime, notifier, feedCtx, manualRegimeExportsFor(cfg, store, dueStrategies))
			cyclePartitions := activePartitions(cfg.Strategies)
			scopeRisk := make(map[RiskPartition]*scopeCycleRisk, len(cyclePartitions))
			for _, part := range cyclePartitions {
				scopeRisk[part] = &scopeCycleRisk{Partition: part, Config: partitionRiskConfig(cfg, part)}
			}

			var hlLiveAll []StrategyConfig
			for _, sc := range cfg.Strategies {
				if sc.Platform == "hyperliquid" && sc.Type == "perps" && hyperliquidIsLive(sc.Args) {
					hlLiveAll = append(hlLiveAll, sc)
				}
			}
			var hlLiveDue []StrategyConfig
			for _, sc := range dueStrategies {
				if sc.Platform == "hyperliquid" && sc.Type == "perps" && hyperliquidIsLive(sc.Args) {
					hlLiveDue = append(hlLiveDue, sc)
				}
			}
			var hlReconcileAll []StrategyConfig
			for _, sc := range cfg.Strategies {
				if isHLLiveReconcilable(sc) {
					hlReconcileAll = append(hlReconcileAll, sc)
				}
			}
			var hlReconcileDue []StrategyConfig
			for _, sc := range dueStrategies {
				if isHLLiveReconcilable(sc) {
					hlReconcileDue = append(hlReconcileDue, sc)
				}
			}
			hlKillSwitchAll := withoutQuoteOwned(hlReconcileAll, nil)

			var okxLivePerps []StrategyConfig
			var okxLiveSpot []StrategyConfig
			for _, sc := range cfg.Strategies {
				if sc.Platform != "okx" || !okxIsLive(sc.Args) {
					continue
				}
				if sc.Type == "perps" {
					okxLivePerps = append(okxLivePerps, sc)
				} else if sc.Type == "spot" {
					okxLiveSpot = append(okxLiveSpot, sc)
				}
			}

			var rhLiveCrypto []StrategyConfig
			var rhLiveOptions []StrategyConfig
			for _, sc := range cfg.Strategies {
				if sc.Platform != "robinhood" || !robinhoodIsLive(sc.Args) {
					continue
				}
				if sc.Type == "spot" {
					rhLiveCrypto = append(rhLiveCrypto, sc)
				} else if sc.Type == "options" {
					rhLiveOptions = append(rhLiveOptions, sc)
				}
			}

			var tsLiveAll []StrategyConfig
			for _, sc := range cfg.Strategies {
				if sc.Platform == "topstep" && sc.Type == "futures" && topstepIsLive(sc.Args) {
					tsLiveAll = append(tsLiveAll, sc)
				}
			}

			hlAddr := os.Getenv("HYPERLIQUID_ACCOUNT_ADDRESS")
			hlKey := SharedWalletKey{Platform: "hyperliquid", Account: hlAddr}
			_, hlShared := sharedWallets[hlKey]

			var hlPositions []HLPosition
			var hlStateFetched bool
			var hlStateTarget hlPositionTarget
			var hlSnapshotAt time.Time
			var hlCycle *hlCycleShare
			hlShareSnap := hlCoinSubmitSnapshot()
			if hlAddr != "" && len(hlReconcileAll) > 0 {
				account, err := readHyperliquidAccountState(hlAddr, feedRestHLCycleState)
				if err != nil {
					fmt.Printf("[WARN] hyperliquid clearinghouseState fetch failed: %v — falling back to per-wallet max and skipping position sync this cycle\n", err)
				} else {
					hlStateFetched = true
					hlSnapshotAt = account.ReadAt
					hlStateTarget = account.Target
					hlPositions = account.Positions
					if hlShared {
						walletBalances[hlKey] = account.Balance
					}
				}
			}

			var walletLedgerFetches []walletLedgerFetchResult
			if hlShared && hlStateFetched {
				walletLedgerFetches = append(walletLedgerFetches,
					fetchWalletLedgerEvents(storeLiveDB(store), hlKey, time.Now().UTC()))
			}

			okxHasCreds := os.Getenv("OKX_API_KEY") != ""
			okxKey := SharedWalletKey{Platform: "okx", Account: os.Getenv("OKX_API_KEY")}
			_, okxShared := sharedWallets[okxKey]
			var okxPositions []OKXPosition
			var okxStateFetched bool
			var okxBalanceFetched bool
			var okxSnapshotUPnL float64
			var okxSnapshotAt time.Time
			if okxHasCreds && len(okxLivePerps) > 0 {
				pos, err := defaultOKXPositionsFetcher()
				if err != nil {
					fmt.Printf("[WARN] okx fetch_positions failed: %v — skipping per-strategy OKX circuit enqueue this cycle\n", err)
				} else {
					okxStateFetched = true
					okxPositions = pos
				}
			}
			if okxHasCreds && okxShared {
				if eq, upnl, err := defaultOKXEquitySnapshot(); err != nil {
					fmt.Printf("[WARN] okx balance fetch failed: %v — falling back to per-wallet max this cycle\n", err)
				} else {
					walletBalances[okxKey] = eq
					okxBalanceFetched = true
					okxSnapshotUPnL = upnl
					okxSnapshotAt = time.Now().UTC()
				}
			}
			var tsPositions []TopStepPosition
			var tsStateFetched bool
			if len(tsLiveAll) > 0 {
				pos, err := defaultTopStepPositionsFetcher()
				if err != nil {
					fmt.Printf("[WARN] topstep positions fetch failed: %v — per-strategy CB will use stuck-CB recovery on next cycle\n", err)
				} else {
					tsStateFetched = true
					tsPositions = pos
				}
			}
			tsKey, tsShared := detectTopStepSharedWallet(cfg.Strategies)
			var tsBalanceFetched bool
			var tsSnapshotEquity float64
			var tsSnapshotUPnL float64
			var tsSnapshotAt time.Time
			if tsShared {
				if eq, upnl, err := defaultTopStepEquitySnapshot(); err != nil {
					fmt.Printf("[WARN] topstep balance fetch failed: %v — shadow cash-flow journal skipped this cycle\n", err)
				} else {
					tsBalanceFetched = true
					tsSnapshotEquity = eq
					tsSnapshotUPnL = upnl
					tsSnapshotAt = time.Now().UTC()
				}
			}

			sharedWalletRiskGeneration++
			mu.RLock()
			riskWalletBalances, usedStaleRiskBalance, pooledEquityComplete := resolveSharedWalletRiskBalances(
				cfg.Strategies, state.Strategies, sharedWallets, walletBalances,
				sharedWalletRiskBalances, sharedWalletRiskGeneration)
			latchedAtStart := state.latchedPartitions()
			mu.RUnlock()

			decisions := newPartitionDecisions(reads, cyclePartitions, cfg.Strategies)
			var ownerNotices []string
			var paperBooksUnpriced []RiskPartition
			var liveKillSwitchFired bool
			var killPlan KillSwitchClosePlan
			var hlVirtualQty hlVirtualQuantitySnapshot
			rhEmergencyDeps := robinhoodEmergencyDeps{store: store, state: state, mu: &mu, cfgs: cfg.Strategies, notifier: notifier}

			measurePartitions := func(parts []RiskPartition, book *markBook) {
				mu.RLock()
				defer mu.RUnlock()
				for _, part := range parts {
					sr := measureScopeCycleRisk(part, partitionRiskConfig(cfg, part), cfg.Strategies, state, book,
						riskWalletBalances, sharedWallets, pooledEquityComplete, usedStaleRiskBalance, time.Now().UTC())
					sr.measureOptionGaps(cfg.Strategies, state, cfg.IntervalSeconds, tradingNow().UTC())
					measureScopeRebaselineValuation(sr, state.partitionRiskIfPresent(part), cfg.Strategies, state, book,
						riskWalletBalances, sharedWallets, cfg.IntervalSeconds, cycleInputsFrom, tradingNow().UTC())
					scopeRisk[part] = sr
				}
				totalPV = 0
				var gaps []string
				for _, part := range cyclePartitions {
					totalPV += scopeRisk[part].TotalPV
					gaps = append(gaps, scopeRisk[part].EquityGaps...)
				}
				totalGap = strings.Join(gaps, "; ")
			}

			decidePartitions := func(parts []RiskPartition, book *markBook) {
				measurePartitions(parts, book)
				mu.Lock()
				defer mu.Unlock()
				if liveSR := scopeRisk[livePartition]; liveSR != nil && slices.Contains(parts, livePartition) {
					livePrs := state.partitionRisk(livePartition)
					liveCfgs := strategiesInScope(cfg.Strategies, ScopeLive)
					if !livePrs.ManualMarkBasisRebaselined && !livePrs.PeakRebaselinePending && len(liveSR.EquityGaps) == 0 {
						if unmarked := missingManualOnlyMarks(liveCfgs, snapshotOpenSymbolsByStrategy(state), book.lanePrices(laneHyperliquid)); len(unmarked) > 0 {
							fmt.Printf("[INFO] manual mark valuation-basis peak migration deferred: no live mark this cycle for open manual-only coin(s) %s\n", strings.Join(unmarked, ", "))
						} else {
							legacyPrices := marksWithout{book, manualOnlyMarkSymbols(liveCfgs)}
							legacyPV, _ := computeSubsetPortfolioValue(liveCfgs, state, legacyPrices, riskWalletBalances, sharedWallets)
							priorPeak := livePrs.PeakValue
							if newPeak, apply := manualMarkBasisPeakAdjustment(priorPeak, liveSR.TotalPV, legacyPV); apply {
								livePrs.PeakValue = newPeak
								details := fmt.Sprintf("#1444 manual valuation-basis migration: peak $%.2f -> $%.2f (live total $%.2f vs pre-#1444 basis $%.2f, delta $%.2f); drawdown untouched",
									priorPeak, newPeak, liveSR.TotalPV, legacyPV, liveSR.TotalPV-legacyPV)
								addKillSwitchEvent(livePrs, "basis_rebaseline", "equity", livePrs.CurrentDrawdownPct, liveSR.TotalPV, newPeak, details)
								fmt.Printf("[CRITICAL] %s\n", details)
								ownerNotices = append(ownerNotices, formatManualMarkBasisRebaselineDM(priorPeak, newPeak, liveSR.TotalPV, legacyPV))
							} else {
								fmt.Printf("[INFO] #1444 manual valuation-basis migration: no peak change (peak $%.2f, live total $%.2f, pre-#1444 basis $%.2f)\n",
									priorPeak, liveSR.TotalPV, legacyPV)
							}
							livePrs.ManualMarkBasisRebaselined = true
						}
					}
				}

				if msg := runQuotePrecisionPeakRebaseline(parts, cfg.Strategies, state, book, scopeRisk); msg != "" {
					ownerNotices = append(ownerNotices, msg)
				}
				for _, part := range parts {
					sr := scopeRisk[part]
					prs := state.partitionRisk(part)
					applyScopeCycleRiskCommitted(sr, prs, func(p RiskPartition) error { return store.SavePartition(state, p) })
					if gap := sr.partitionHold(); gap != "" {
						logOnChangef("price-gap|"+part.String(), gap, "[WARN] [%s] new entries of this partition are held, and closes and stops continue: %s\n", partitionLabel(part), gap)
					} else {
						logChanges.changed("price-gap|"+part.String(), "")
					}
					settingsJournalRun.noteControlPartition(sr)
					switch {
					case sr.Rebaselined:
						fmt.Printf("[WARN] [%s] kill-switch reset peak rebaseline committed: peak $%.2f -> $%.2f (first eligible equity reading after the reset)\n",
							partitionLabel(part), sr.RebaselineOldPeak, sr.RebaselineNewPeak)
						ownerNotices = append(ownerNotices, formatPeakRebaselineDM(part, sr.RebaselineOldPeak, sr.RebaselineNewPeak))
					case sr.RebaselineSaveErr != nil:
						fmt.Printf("[CRITICAL] [%s] kill-switch reset peak rebaseline NOT committed (state save failed: %v); peak $%.2f and the pending flag are kept, entries held until a save succeeds\n",
							partitionLabel(part), sr.RebaselineSaveErr, prs.PeakValue)
					default:
						if wait := scopeRebaselineWaitReason(sr, prs); wait != "" {
							logOnChangef("peak-rebaseline-wait:"+part.String(), wait, "[INFO] [%s] kill-switch reset peak rebaseline waiting: %s (peak $%.2f kept)\n", partitionLabel(part), wait, prs.PeakValue)
						}
					}
					if sr.KillSwitchFired {
						fmt.Printf("[CRITICAL] Portfolio kill switch [%s]: %s\n", partitionLabel(part), sr.Reason)
						for _, id := range stateIDsInPartition(state.Strategies, cfg.Strategies, part) {
							ss := state.Strategies[id]
							if ss == nil {
								continue
							}
							ss.RiskState.clearPendingCircuitClosesForKillSwitch()
						}
					}
					if sr.NotionalBlocked {
						fmt.Printf("[WARN] [%s] %s\n", partitionLabel(part), sr.Reason)
					}
					if sr.DailyLossEntriesHeld {
						fmt.Printf("[WARN] [%s] %s — entries held until UTC rollover\n", partitionLabel(part), dailyLossHoldDetail(sr.DailyLossStatus))
					}
					if sr.DailyLossStatus.PctBasisMiss {
						fmt.Printf("[WARN] [%s] %s\n", partitionLabel(part), dailyLossPctBasisMissWarning)
					}
				}
			}

			closeLiveKillSwitchBooks := func(book *markBook, fills map[string]HyperliquidCloseFill) (killSwitchAutoReset bool) {
				liveSR := scopeRisk[livePartition]
				mu.Lock()
				rhFlatProofs := killPlan.RHCloseReport.VerifiedFlatCoins()
				var venueBooksKept []string
				for _, sc := range strategiesInScope(cfg.Strategies, ScopeLive) {
					if s, ok := state.Strategies[sc.ID]; ok {
						for _, coin := range forceCloseKillSwitchPositions(s, sc, book.view(sc.ID), fills, hlKillSwitchAll, hlVirtualQty, rhFlatProofs, nil) {
							venueBooksKept = append(venueBooksKept, sc.ID+" "+coin)
						}
					}
				}
				if len(venueBooksKept) > 0 {
					sort.Strings(venueBooksKept)
					fmt.Printf("[CRITICAL] Portfolio kill switch: books %v await verified settlement or a current price; the latch cannot auto-reset this cycle\n", venueBooksKept)
				}
				if !notifier.HasOwner() {
					if len(venueBooksKept) > 0 {
						fmt.Println("[CRITICAL] Portfolio kill switch auto-reset suppressed: books await verified settlement or a current price")
					} else if killPlan.CanAutoResetWithoutOwner() {
						livePrs := state.partitionRisk(livePartition)
						before := clonePortfolioRiskState(livePrs)
						killSwitchAutoReset = AutoResetConfirmedFlatKillSwitch(livePrs, liveSR.TotalPV,
							"confirmed flat after portfolio kill-switch close; no DM owner configured, latch auto-cleared")
						if killSwitchAutoReset {
							if err := store.SavePartition(state, livePartition); err != nil {
								*livePrs = before
								killSwitchAutoReset = false
								fmt.Printf("[CRITICAL] Portfolio kill switch auto-reset NOT applied: state save failed (%v); the latch stays in force and retries next cycle\n", err)
							} else {
								fmt.Printf("[CRITICAL] Portfolio kill switch auto-reset after confirmed flat close (no owner configured); peak $%.2f kept until the first eligible equity reading after this close\n", livePrs.PeakValue)
							}
						}
					} else {
						fmt.Println("[CRITICAL] Portfolio kill switch auto-reset suppressed: operator-required close gaps remain")
					}
				}
				mu.Unlock()
				if len(venueBooksKept) > 0 {
					decisions.keepBooks(livePartition)
				}
				return killSwitchAutoReset
			}

			// One pass per paper partition: a latch in one folded source closes
			// only that source's books and alerts only that source's channels.
			closePaperKillSwitchBooks := func(part RiskPartition, book *markBook) {
				paperSR := scopeRisk[part]
				if part.IsLive() || paperSR == nil || !paperSR.KillSwitchFired {
					return
				}
				mu.Lock()
				paperKillSwitch := applyPaperKillSwitchCycle(state, cfg, book, paperSR, notifier.HasOwner())
				if err := commitPaperKillSwitchAutoReset(state, part, &paperKillSwitch, func(p RiskPartition) error { return store.SavePartition(state, p) }); err != nil {
					fmt.Printf("[CRITICAL] Portfolio kill switch [%s] auto-reset NOT applied: state save failed (%v); the latch stays in force and retries next cycle\n", partitionLabel(part), err)
				}
				paperPeak := state.partitionRisk(part).PeakValue
				mu.Unlock()
				if paperKillSwitch.CloseApplied {
					fmt.Printf("[CRITICAL] Portfolio kill switch [%s]: force-closed %d paper strategy book(s) at mark\n", partitionLabel(part), len(paperKillSwitch.Closed))
				}
				if len(paperKillSwitch.Kept) > 0 {
					fmt.Printf("[CRITICAL] Portfolio kill switch [%s]: %d option leg(s) at or past their expiry cutoff stay open until settlement books them: %s\n", partitionLabel(part), len(paperKillSwitch.Kept), strings.Join(paperKillSwitch.Kept, ", "))
				}
				paperBooksUnpriced = slices.DeleteFunc(paperBooksUnpriced, func(p RiskPartition) bool { return p == part })
				if len(paperKillSwitch.Unpriced) > 0 {
					paperBooksUnpriced = append(paperBooksUnpriced, part)
					decisions.keepBooks(part)
				}
				if paperKillSwitch.AutoReset {
					fmt.Printf("[CRITICAL] Portfolio kill switch [%s] auto-reset after the virtual close (no owner configured); peak $%.2f kept until the first eligible valuation after this close\n", partitionLabel(part), paperPeak)
				}
				if paperKillSwitch.Message != "" && notifier.HasBackends() {
					notifier.SendToPartitionChannels(part, paperKillSwitch.Message)
				}
			}

			actOnPartitions := func(parts []RiskPartition, book *markBook, late bool) {
				for _, msg := range ownerNotices {
					notifier.SendOwnerDM(msg)
				}
				ownerNotices = nil
				for _, part := range parts {
					sr := scopeRisk[part]
					today := time.Now().UTC().Format("2006-01-02")
					if sr.DailyLossEntriesHeld {
						if dailyLossAlertDue(true, dailyLossLastAlertDate[part], today) {
							dailyLossLastAlertDate[part] = today
							notifier.SendOwnerDM(partitionPrefixedDM(part, formatDailyLossTripDM(sr.DailyLossStatus, time.Now().UTC())))
						}
					}
					if sr.DailyLossStatus.PctBasisMiss {
						if dailyLossAlertDue(true, dailyLossPctBasisMissAlertDate[part], today) {
							dailyLossPctBasisMissAlertDate[part] = today
							notifier.SendOwnerDM(partitionPrefixedDM(part, formatDailyLossPctBasisMissDM(sr.DailyLossStatus, time.Now().UTC())))
						}
					}
					if warnMsg := exposureCapCycleWarning(sr.ExposureCapStatus); warnMsg != "" {
						fmt.Printf("[WARN] [%s] %s\n", partitionLabel(part), warnMsg)
					}
					if skipMsg := exposureCapSkippedWarning(sr.ExposureCapStatus); skipMsg != "" {
						fmt.Printf("[WARN] [%s] %s\n", partitionLabel(part), skipMsg)
					}
					if sr.ExposureCapStatus.PVBasisMiss {
						fmt.Printf("[WARN] [%s] %s\n", partitionLabel(part), exposureCapPVBasisMissWarning)
					}
					exposureCapDM, exposureCapNextAlerts := exposureCapAlertMessage(sr.ExposureCapStatus, exposureCapAlerts[part], time.Now().UTC())
					exposureCapAlerts[part] = exposureCapNextAlerts
					if exposureCapDM != "" {
						notifier.SendOwnerDM(partitionPrefixedDM(part, exposureCapDM))
					}
					gapDM, gapNext := riskCheckGapMessage(sr, cfg.Strategies, riskCheckGaps[part], tradingNow().UTC())
					riskCheckGaps[part] = gapNext
					if gapDM != "" {
						level := "[CRITICAL]"
						if gapNext.AlertedAt.IsZero() {
							level = "[INFO]"
						}
						fmt.Printf("%s [%s] %s\n", level, partitionLabel(part), strings.ReplaceAll(gapDM, "\n", " | "))
						notifier.SendOwnerDM(partitionPrefixedDM(part, gapDM))
					}
				}

				if slices.Contains(parts, livePartition) {
					liveKillSwitchFired = scopeCycleRiskFired(scopeRisk, livePartition)
					var liveReason string
					if liveSR := scopeRisk[livePartition]; liveSR != nil {
						liveReason = liveSR.Reason
					}

					if liveKillSwitchFired {
						mu.RLock()
						hlSLOIDs := collectHLKillSwitchStopOIDs(state.Strategies, hlKillSwitchAll)
						hlHedgeCoins := map[string]bool{}
						for _, sc := range hlLiveAll {
							if ss, ok := state.Strategies[sc.ID]; ok {
								if coin := heldHedgeCoin(sc, ss); coin != "" {
									hlHedgeCoins[coin] = true
								}
							}
						}
						hlVirtualQty = snapshotHyperliquidVirtualQuantities(state.Strategies, hlKillSwitchAll)
						mu.RUnlock()

						var hlCycleStart *hlStrictPositionSnapshot
						if hlStateFetched && !late {
							hlCycleStart = &hlStrictPositionSnapshot{Target: hlStateTarget, Positions: hlPositions}
						}
						inputs := KillSwitchCloseInputs{
							HLAddr:            strings.TrimSpace(hlAddr),
							HLCycleStart:      hlCycleStart,
							HLEndpoint:        hlInfoEndpoint(),
							HLLiveAll:         hlKillSwitchAll,
							HLHedgeCoins:      hlHedgeCoins,
							HLCloser:          defaultHyperliquidLiveCloser,
							HLReader:          hlKillSwitchPositionReader,
							HLNoFillRecoverer: defaultHLKillSwitchNoFillRecoverer,
							HLStopLossOIDs:    hlSLOIDs,
							HLLimitOrderLoader: func() ([]PendingLimitOrder, error) {
								if store == nil {
									return nil, nil
								}
								return store.LoadPendingLimitOrders()
							},
							QuoteLane: func(budget time.Duration) killSwitchQuoteReport {
								return killSwitchQuoteLane(store, budget)
							},
							HLLimitOrderRoster: killSwitchLimitOrderRoster(cfg.Strategies),
							HLLimitOrderDeps: killSwitchLimitOrderDeps{
								Cancel: func(script, symbol string, oid int64) (*HyperliquidCancelOrderResult, string, error) {
									return runHyperliquidCancelOrderFn(hlAccountRecoveryWriteAuth(symbol, hlWriteCancel).forOrder(oid), script, symbol, oid)
								},
								Status: killSwitchLimitStatus,
								Delete: func(o PendingLimitOrder) error {
									if store == nil {
										return fmt.Errorf("state db unavailable")
									}
									unlock, err := store.tryLiveManualActionLock()
									if err != nil {
										return fmt.Errorf("a manual command holds the manual-action lock (%w)", err)
									}
									defer unlock()
									if why := recheckLimitRow(store, o); why != "" {
										return fmt.Errorf("%s", why)
									}
									return store.DeletePendingLimitOrderIfUnchanged(o)
								},
								MarkCancelRequested: func(strategyID, symbol string) (int64, error) {
									if store == nil {
										return 0, fmt.Errorf("state db unavailable")
									}
									return store.MarkPendingLimitOrderCancelRequested(strategyID, symbol)
								},
							},
							HLLimitOrderTimeout: 60 * time.Second,
							OKXLiveAllPerps:     okxLivePerps,
							OKXLiveAllSpot:      okxLiveSpot,
							OKXCloser:           protectedOKXCloser(store, state, okxLivePerps, &mu, notifier, false, defaultOKXLiveCloser),
							OKXAccount:          okxEntryAccountKey("swap"),
							OKXReader:           defaultOKXStrictPositionReader,
							RHLiveCrypto:        rhLiveCrypto,
							RHLiveOptions:       rhLiveOptions,
							RHCloser:            newRobinhoodEmergencyCloser(rhEmergencyDeps, robinhoodOriginKillSwitch),
							RHFetcher:           defaultRobinhoodPositionsFetcher,
							RHResolveUnresolved: robinhoodEmergencyResolver(rhEmergencyDeps, cfg, logMgr),
							RHFreshLongs:        robinhoodFreshLongsReader(rhEmergencyDeps),
							RHBookSnapshot:      robinhoodBookSnapshotReader(rhEmergencyDeps),
							RHSettle:            robinhoodDurableSettler(rhEmergencyDeps, cfg, logMgr),
							TSLiveAll:           tsLiveAll,
							TSCloser:            defaultTopStepLiveCloser,
							TSFetcher:           defaultTopStepPositionsFetcher,
							PortfolioReason:     liveReason,
							CloseTimeout:        90 * time.Second,
							RHCloseTimeout:      150 * time.Second,
						}
						killPlan = planKillSwitchClose(inputs)
						for _, line := range killPlan.LogLines {
							fmt.Println(line)
						}
						if len(rhLiveCrypto) > 0 {
							sendRobinhoodRecoveredTradeAlerts(rhEmergencyDeps, cfg, settleRobinhoodAttempts(rhEmergencyDeps, cfg, logMgr))
							mu.RLock()
							demoted := demoteRobinhoodUnresolvedCoins(&killPlan, state)
							mu.RUnlock()
							for _, coin := range demoted {
								fmt.Printf("[CRITICAL] rh-close: %s stays unconfirmed: a Robinhood order attempt for it is still unresolved after settlement (kill switch will retry next cycle)\n", coin)
							}
							if len(demoted) > 0 {
								killPlan.DiscordMessage = formatKillSwitchMessage(hlAddr, killPlan, liveReason)
							}
						}
					}

					if liveKillSwitchFired && !killPlan.OnChainConfirmedFlat {
						mu.Lock()
						applyKillSwitchSettledLegsWhileLatched(state.Strategies, strategiesInScope(cfg.Strategies, ScopeLive), &killPlan, hlKillSwitchAll, hlVirtualQty, book, nil)
						mu.Unlock()
					}

					killSwitchAutoReset := false
					if liveKillSwitchFired && killPlan.OnChainConfirmedFlat {
						killSwitchAutoReset = closeLiveKillSwitchBooks(book, killPlan.CloseReport.Fills)
					}

					if liveKillSwitchFired && notifier.HasBackends() && killPlan.DiscordMessage != "" {
						killSwitchMsg := killPlan.DiscordMessage
						if killSwitchAutoReset {
							killSwitchMsg = formatKillSwitchAutoResetMessage(killSwitchMsg)
						}
						notifier.SendToAllChannels(killSwitchMsg)
					}

				}
				for _, part := range parts {
					closePaperKillSwitchBooks(part, book)
				}

				for _, moAlert := range drainModelOnlyCloseAlerts() {
					if notifier.HasOwner() {
						notifier.SendOwnerDM(formatModelOnlyCloseDM(moAlert))
					}
				}

				for _, part := range parts {
					sr := scopeRisk[part]
					if !sr.Warning && len(sr.EquityGaps)+len(sr.MarginGaps) > 0 {
						continue
					}
					if !sr.Warning {
						portfolioWarningAlertsReset(part)
						continue
					}
					if !notifier.HasBackends() {
						continue
					}
					warnNow := time.Now().UTC()
					mu.RLock()
					prs := state.partitionRiskIfPresent(part)
					if prs == nil {
						mu.RUnlock()
						continue
					}
					warnEquityInBand, warnMarginInBand := portfolioWarnBandSignals(sr.Config, prs, sr.EquityAvailable)
					warnEquityDD := prs.CurrentDrawdownPct
					warnMarginDD := prs.CurrentMarginDrawdownPct
					warnLatchDeferredSince := prs.UntrustedOverLimitSince
					mu.RUnlock()
					notifyWarn, nextWarnAlerts := portfolioWarningShouldNotify(
						portfolioWarningAlerts[part], warnEquityInBand, warnMarginInBand, warnEquityDD, warnMarginDD, warnNow)
					portfolioWarningAlerts[part] = nextWarnAlerts
					if !warnLatchDeferredSince.IsZero() {
						notifyWarn = true
					}

					var recentTrades []Trade
					if notifyWarn && store != nil {
						if rows, err := store.RecentTrades(warnNow.Add(-portfolioWarningRecentWindow), portfolioWarningMaxRows); err != nil {
							fmt.Printf("[WARN] portfolio warning recent-trade lookup failed: %v\n", err)
						} else {
							recentTrades = rows
						}
					}
					var warnMsg string
					mu.Lock()
					source := "equity"
					warnDD := prs.CurrentDrawdownPct
					if prs.CurrentMarginDrawdownPct >= warnDD {
						source = "margin"
						warnDD = prs.CurrentMarginDrawdownPct
					}
					if sr.WarnBandEntered {
						addKillSwitchEvent(prs, "warning", source, warnDD, sr.TotalPV, prs.PeakValue, sr.Reason)
						prs.Events[len(prs.Events)-1].Partition = part
					}
					if notifyWarn {
						warnMsg = BuildPortfolioWarningMessage(PortfolioWarningMessageInputs{
							Reason:           sr.Reason,
							Config:           sr.Config,
							State:            state,
							Partition:        part,
							CfgStrategies:    cfg.Strategies,
							Prices:           book,
							TotalValue:       sr.TotalPV,
							PerpsLoss:        sr.PerpsLoss,
							PerpsMargin:      sr.PerpsMargin,
							Recent:           recentTrades,
							Now:              warnNow,
							EquityGuardArmed: sr.EquityAvailable && prs.PeakValue > 0,
						})
					}
					mu.Unlock()
					if notifyWarn {
						notifier.SendToPartitionChannels(part, warnMsg)
						notifier.SendOwnerDM(warnMsg)
					}
					if warnLatchDeferredSince.IsZero() {
						fmt.Printf("[WARN] [%s] %s\n", partitionLabel(part), sr.Reason)
					} else {
						fmt.Printf("[CRITICAL] [%s] %s\n", partitionLabel(part), sr.Reason)
					}
				}

				if cfg.Correlation != nil && cfg.Correlation.Enabled {
					for _, part := range parts {
						mu.RLock()
						corrSnap := ComputeCorrelation(
							filterStatesByPartition(state.Strategies, cfg.Strategies, part),
							strategiesInPartition(cfg.Strategies, part),
							book, cfg.Correlation)
						mu.RUnlock()

						mu.Lock()
						state.setPartitionCorrelation(part, corrSnap)
						mu.Unlock()

						if len(corrSnap.Warnings) > 0 && notifier.HasBackends() {
							msg := fmt.Sprintf("**CORRELATION WARNING [%s]**\n%s", partitionLabel(part), strings.Join(corrSnap.Warnings, "\n"))
							notifier.SendToPartitionChannels(part, msg)
							notifier.SendOwnerDM(msg)
						}
					}
				}

				mu.RLock()
				latchedNow := state.latchedPartitions()
				mu.RUnlock()
				var promptScopes []RiskPartition
				promptPlans := map[RiskPartition]KillSwitchClosePlan{}
				for _, part := range parts {
					sr := scopeRisk[part]
					if !sr.KillSwitchFired || !partitionInList(part, latchedNow) {
						continue
					}
					promptScopes = append(promptScopes, part)
					if part.IsLive() {
						promptPlans[part] = killPlan
					} else {
						message := formatPaperKillSwitchPromptMessage(part, sr.Reason)
						if slices.Contains(paperBooksUnpriced, part) {
							message += " Some books stay open until a current price exists."
						}
						promptPlans[part] = KillSwitchClosePlan{OnChainConfirmedFlat: true, DiscordMessage: message}
					}
				}
				if len(promptScopes) > 0 && notifier.HasOwner() && tryClaimKillSwitchResetPrompt(&resetGoroutineRunning) {
					resetCode := newKillSwitchResetCode()
					mu.RLock()
					promptedLatches := captureKillSwitchLatchInstances(state, latchedNow)
					mu.RUnlock()
					resetPrompt := formatKillSwitchResetPromptForScopes(killSwitchInstanceLabel(*configPath), hlAddr, resetCode, promptPlans, promptScopes, latchedNow)
					resetDMTimeout := effectiveKillSwitchResetDMTimeout()
					go func() {
						resp, err := notifier.AskOwnerDM(resetPrompt, resetDMTimeout)
						if err != nil {
							fmt.Printf("[update] Kill switch reset DM timed out or failed: %v\n", err)
							releaseKillSwitchResetPrompt(&resetGoroutineRunning)
							return
						}
						resetReplies <- killSwitchResetRequest{Code: resetCode, Prompted: promptedLatches, Reply: resp}
						select {
						case resetReplyWake <- struct{}{}:
						default:
						}
						fmt.Printf("[update] Kill switch reset DM reply queued; it applies at the next cycle boundary\n")
					}()
				}

			}

			readyParts := decisions.take(func(part RiskPartition) bool { return partitionInList(part, latchedAtStart) })
			cycleBook := reads.book()
			measurePartitions(decisions.waiting, cycleBook)
			for _, part := range decisions.waiting {
				sr := scopeRisk[part]
				sr.Pending = decisions.pendingText(part)
				sr.DailyLossEntriesHeld = sr.DailyLossStatus.Tripped
				fmt.Printf("[INFO] [%s] the portfolio risk decision waits for %s; new entries of this partition are held until then\n", partitionLabel(part), sr.Pending)
			}
			decidePartitions(readyParts, cycleBook)
			mu.Lock()
			ingestSharedWalletLedgers(storeLiveDB(store), state, cfg.Strategies, sharedWallets, walletLedgerFetches)
			driftResults := reconcileSharedWalletDisplayValues(cfg.Strategies, state, storeLiveDB(store), sharedWallets, walletBalances, hlPositions, okxPositions, okxStateFetched)
			mu.Unlock()

			if hlShared && hlStateFetched {
				rec := reconcileCashflowJournal(storeLiveDB(store), hlKey, walletBalances[hlKey], sumHLAccountUPnL(hlPositions), hlSnapshotAt)
				applyCashflowJournalDriftBasis(driftResults, hlKey, rec, cashflowJournalAlarmEnabled())
			}

			if okxShared && okxBalanceFetched {
				okxRec := reconcileOKXCashflowJournal(storeLiveDB(store), okxKey, walletBalances[okxKey], okxSnapshotUPnL, okxSnapshotAt)
				logOKXCashflowJournalShadow(driftResults, okxKey, okxRec)
			}

			if tsShared && tsBalanceFetched {
				tsRec := reconcileTopStepCashflowJournal(storeLiveDB(store), tsKey, tsSnapshotEquity, tsSnapshotUPnL, tsSnapshotAt)
				logTopStepCashflowJournalShadow(driftResults, tsKey, tsRec)
			}

			reportSharedWalletDrift(notifier, driftResults)

			actOnPartitions(readyParts, cycleBook, false)

			var hlReconcileFillHintsJSON []byte
			hlOnChainAbsQty, hlLiquidationPx, hlNetSideByCoin := buildHLLiquidationMaps(hlPositions)
			if len(hlReconcileAll) > 0 {
				hlCycle = newHLCycleShare(
					hlOnChainCoinView{Known: hlStateFetched, AbsQty: hlOnChainAbsQty, NetSide: hlNetSideByCoin},
					hlShareSnap,
					hlOnChainRefetcher(hlAddr),
					state.Strategies,
					hlReconcileAll,
					notifier,
				)
				setHLActiveCycleShare(hlCycle)
			}

			rhCloseWaitsForPrice := false
			closeRobinhoodCircuitBooks := func(book *markBook) {
				rhCloseWaitsForPrice = false
				if len(rhLiveCrypto) > 0 {
					runPendingRobinhoodCircuitCloses(
						shutdownSideEffectCtx,
						state,
						cfg.Strategies,
						RobinhoodHoldings{},
						false,
						defaultRobinhoodPositionsFetcher,
						newRobinhoodEmergencyCloser(rhEmergencyDeps, robinhoodOriginCircuitBreaker),
						notifier.SendOwnerDM,
						150*time.Second,
						&mu,
						robinhoodCircuitCloseDeps{
							store:    store,
							prices:   book,
							unpriced: &rhCloseWaitsForPrice,
							resolve:  robinhoodEmergencyResolver(rhEmergencyDeps, cfg, logMgr),
							settle:   robinhoodDurableSettler(rhEmergencyDeps, cfg, logMgr),
						},
					)
				}
			}
			resolvePartitions := func(due []StrategyConfig) (rerun []StrategyConfig) {
				parts, kept := decisions.take(nil), decisions.takeKept()
				if len(parts)+len(kept) == 0 {
					return nil
				}
				cycleBook = reads.book()
				var held []StrategyConfig
				mu.RLock()
				for _, part := range parts {
					for _, sc := range due {
						if scopeRisk[part].runsAgain(sc, state.Strategies[sc.ID]) {
							held = append(held, sc)
						}
					}
				}
				mu.RUnlock()
				decidePartitions(parts, cycleBook)
				actOnPartitions(parts, cycleBook, true)
				for _, part := range kept {
					if !part.IsLive() {
						closePaperKillSwitchBooks(part, cycleBook)
					} else if closeLiveKillSwitchBooks(cycleBook, nil) && notifier.HasBackends() && killPlan.DiscordMessage != "" {
						notifier.SendToAllChannels(formatKillSwitchAutoResetMessage(killPlan.DiscordMessage))
					}
				}
				if liveKillSwitchFired {
					setHLActiveCycleShare(nil)
				} else if rhCloseWaitsForPrice {
					closeRobinhoodCircuitBooks(cycleBook)
				}
				for _, sc := range held {
					if sr := scopeRisk[partitionFor(sc)]; !sr.KillSwitchFired && sr.entryHoldFor(sc.ID) == "" {
						fmt.Printf("[INFO] %s: the portfolio risk decision is made; this strategy runs again for the entry that it held\n", sc.ID)
						rerun = append(rerun, sc)
					}
				}
				return rerun
			}

			if !liveKillSwitchFired {
				if len(hlLiveAll) > 0 {
					runPendingHyperliquidCircuitCloses(
						shutdownSideEffectCtx,
						state,
						cfg.Strategies,
						hlAddr,
						hlPositions,
						hlStateFetched,
						defaultHLStateFetcher,
						recordedHyperliquidLiveCloser(store, notifier),
						90*time.Second,
						&mu,
						notifier.SendOwnerDM,
					)
				}
				if len(okxLivePerps) > 0 && okxHasCreds {
					runPendingOKXCircuitCloses(
						shutdownSideEffectCtx,
						store,
						state,
						cfg.Strategies,
						okxHasCreds,
						okxPositions,
						okxStateFetched,
						defaultOKXPositionsFetcher,
						protectedOKXCloser(store, state, okxLivePerps, &mu, notifier, true, defaultOKXLiveCloser),
						90*time.Second,
						&mu,
						notifier.SendOwnerDM,
					)
				}
				if len(tsLiveAll) > 0 {
					runPendingTopStepCircuitCloses(
						shutdownSideEffectCtx,
						state,
						cfg.Strategies,
						tsPositions,
						tsStateFetched,
						defaultTopStepPositionsFetcher,
						defaultTopStepLiveCloser,
						90*time.Second,
						&mu,
						notifier.SendOwnerDM,
					)
				}
				closeRobinhoodCircuitBooks(cycleBook)
				drainOperatorRequiredPendingCloses(state, notifier, &mu, store)
				if len(hlReconcileAll) > 0 && hlStateFetched {
					_, fillHints, orphanCloseJobs := reconcileHyperliquidAccountPositions(hlReconcileDue, hlReconcileAll, state, &mu, logMgr, cfg.Regime, hlPositions, hlPrices, os.Getenv("HYPERLIQUID_ACCOUNT_ADDRESS"), notifier, cfg.NotifyTPSLFillsEnabled())
					hlCycle.markReconciled(hlReconcileDue)
					if len(orphanCloseJobs) > 0 {
						runRegimeDirectionOrphanCloses(
							shutdownSideEffectCtx,
							state,
							cfg.Strategies,
							orphanCloseJobs,
							hlPositions,
							defaultHyperliquidLiveCloser,
							&mu,
							notifier.SendOwnerDM,
						)
					}
					if len(fillHints) > 0 {
						if b, err := json.Marshal(fillHints); err == nil {
							hlReconcileFillHintsJSON = b
						} else {
							fmt.Fprintf(os.Stderr, "[WARN] hl-sync: json.Marshal(fillHints): %v\n", err)
						}
					}
					reportHLReconcileGaps(notifier, collectHLReconcileGapResults(state, &mu))
				}

				auditRes := runHyperliquidLiquidationAudit(cfg.Strategies, state, hlLiquidationPx, hlNetSideByCoin, hlOnChainAbsQty, hlStateFetched, &mu, notifier, time.Now().UTC())
				if hlStateFetched {
					lastLiquidationAudit = time.Now().UTC()
				}
				if hlCycle != nil {
					script := ""
					for _, sc := range hlReconcileAll {
						if sc.Script != "" {
							script = sc.Script
							break
						}
					}
					var listed hlAllOpenOrders
					listFailed := script == ""
					if script != "" {
						var listErr error
						listed, listErr = runHyperliquidListAllOpenOrdersFn(script)
						listFailed = listErr != nil || listed.ReadErr != ""
					}
					runHyperliquidShareResize(cfg.Strategies, state, hlCycle, listed, listFailed, store, &mu, notifier)
					runHyperliquidShareRearm(cfg.Strategies, state, hlCycle, hlPrices, hlLiquidationPx, hlNetSideByCoin, hlReconcileFillHintsJSON, store, &mu, notifier)
				}
				if auditRes.ImmediateFills > 0 {
					fmt.Printf("[WARN] #1450 liquidation audit: %d position(s) exited on a clamped stop this cycle\n", auditRes.ImmediateFills)
					for _, cd := range auditRes.CloseDetails {
						if chKey := notifier.resolveChannelKey(cd.SC.Platform, cd.SC.Type, isLiveArgs(cd.SC.Args), cd.SC.PaperSource); chKey != "" {
							channelTrades[chKey]++
							channelTradeDetails[chKey+"|"+extractAsset(cd.SC)] = append(channelTradeDetails[chKey+"|"+extractAsset(cd.SC)], cd.Detail)
						}
					}
					sendAuditCloseAlerts(auditRes.CloseDetails, state.Strategies, &mu, notifier, cfg.Regime)
					totalTrades += len(auditRes.CloseDetails)
					if n := convergeHedgesAfterAuditClose(auditRes.CloseDetails, state.Strategies, &mu, store, hlPrices, notifier, logMgr.GetStrategyLogger); n > 0 {
						fmt.Printf("[WARN] #1450 liquidation audit: converged %d hedge leg(s) post-close\n", n)
					}
				}
			}

			regimeStoreReady()
			syncRegimeLocked := func(sc StrategyConfig) {
				payload := globalRegimeStore.PayloadForStrategy(sc, cfg.Regime)
				syncStrategyRegimeState(state.Strategies[sc.ID], payload, cfg.Regime)
				if globalRegimeOverrideOperator.influences(sc, state.Strategies[sc.ID]) {
					settingsJournalRun.noteControlLane(sc.ID, controlBreakRegimeOverride)
				}
				if backfillPositionStopRegimeEvidence(state.Strategies[sc.ID], sc, payload, cfg.Regime) {
					fmt.Printf("[INFO] %s %s: recorded the ready regime stop window for a position with no usable entry evidence\n", sc.ID, sc.Symbol)
				}
			}
			mu.Lock()
			for _, sc := range dueStrategies {
				if !feedCtx.readsInTail(sc.ID) {
					syncRegimeLocked(sc)
				}
			}
			mu.Unlock()
			processRegimeTransitions(store, globalRegimeStore, cfg.Regime, notifier, time.Now().UTC(), feedCtx.deferredRegimes(), false)
			reportLegacyUnifiedSLAfterGaps(cfg, state, &mu, notifier, func(id string) *StrategyLogger {
				if logMgr == nil {
					return nil
				}
				lg, err := logMgr.GetStrategyLogger(id)
				if err != nil {
					return nil
				}
				return lg
			})
			dueUnlatched := hyperliquidFirst(dueStrategiesPersistable(store, dueStrategiesNotLatched(dueStrategies, scopeRisk)), plan, cfg.Strategies)
			hlBatchResults := runHyperliquidBatchPrePass(dueUnlatched, state, &mu, cfg, hlPrices, notifier, func(format string, a ...any) {
				fmt.Printf(format+"\n", a...)
			}, feedCtx)
			markEvaluated := func(sc StrategyConfig) {
				first := lastRun[sc.ID]
				markStrategyEvaluated(sc, deadlineFeed, evaluationMarks, lastRun, lastEvaluated, time.Now())
				if _, timed := lastRun[sc.ID]; !timed {
					return
				}
				if !first.Before(cycleStart) {
					lastRun[sc.ID] = first
				} else if feedCtx.waitsForPrices(sc.ID) {
					lastRun[sc.ID] = cycleStart
				}
			}
			tailReadsEnd := func(waiting func(id string) bool) time.Time {
				if *once {
					return time.Time{}
				}
				mu.RLock()
				current := effectiveStrategyIntervals(cfg.Strategies, state.Strategies, cfg.IntervalSeconds, drawdownWarnThresholdPct)
				mu.RUnlock()
				next, until := otherStrategiesNextPass(cfg, waiting, func(others *Config) time.Duration {
					left := cycleSchedulerDelay(others, current, lastRun, lastEvaluated, time.Now(), tickSeconds, deadlineFeed, sharedFeedScheduleFor(cfg, sharedClient))
					if audSec := liquidationAuditIntervalSeconds(others.Strategies, current); audSec > 0 && !lastLiquidationAudit.IsZero() && os.Getenv("HYPERLIQUID_ACCOUNT_ADDRESS") != "" {
						left = min(left, max(0, time.Until(lastLiquidationAudit.Add(time.Duration(audSec)*time.Second))))
					}
					return left
				})
				priceNext, priceUntil := feedCtx.priceReadersNextPass(waiting, cycleStart, current)
				othersNextPass = earliest(othersNextPass, next, priceNext)
				return earliest(until, priceUntil)
			}
			mu.RLock()
			feedCtx.joinPriceTail(dueUnlatched, cfg.Regime, state, decisions)
			mu.RUnlock()
			syncTailRegime := func(id string) []StrategyConfig {
				for _, sc := range dueStrategies {
					if sc.ID == id {
						mu.Lock()
						syncRegimeLocked(sc)
						mu.Unlock()
					}
				}
				return resolvePartitions(dueUnlatched)
			}
			for sc := range feedCtx.strategiesInReadOrder(dueUnlatched, tailReadsEnd, syncTailRegime) {
				stratState := state.Strategies[sc.ID]
				if stratState == nil {
					continue
				}
				stratDB, stratDBErr := store.dbForStrategy(sc.ID)
				if stratDBErr != nil {
					fmt.Fprintf(os.Stderr, "[storage] CRITICAL: %v — skipping %s this cycle\n", stratDBErr, sc.ID)
					continue
				}
				stratPartition := partitionFor(sc)
				stratScope := stratPartition.Scope
				persistenceHold := store.persistenceHoldsPartition(stratPartition)
				sr := scopeRisk[stratPartition]
				if sr == nil {
					sr = &scopeCycleRisk{Partition: stratPartition, Config: partitionRiskConfig(cfg, stratPartition)}
				}
				if sr.KillSwitchFired {
					continue
				}
				cycleBook = reads.book()
				prices := cycleBook.view(sc.ID)

				logger, err := logMgr.GetStrategyLogger(sc.ID)
				if err != nil {
					fmt.Printf("[ERROR] Logger for %s: %v\n", sc.ID, err)
					continue
				}

				hlLiveStrategy := sc.Type == "perps" && sc.Platform == "hyperliquid" && hyperliquidIsLive(sc.Args)
				okxLiveStrategy := sc.Platform == "okx" && okxIsLive(sc.Args)
				rhLiveStrategy := sc.Type == "spot" && sc.Platform == "robinhood" && robinhoodIsLive(sc.Args)
				tsLiveStrategy := sc.Type == "futures" && sc.Platform == "topstep" && topstepIsLive(sc.Args)

				mu.RLock()
				pv := PortfolioValue(stratState, prices)
				valueGap := strings.Join(strategyPriceGaps(sc.ID, stratState, cycleBook), "; ")
				var posJSON string
				var posJSONErr error
				if sc.Type == "options" {
					posJSON, posJSONErr = EncodeAllPositionsJSON(stratState.Platform, stratState.OptionPositions, stratState.Positions)
				}
				var spotPosCtx PositionCtx
				if sc.Type == "spot" && sc.Platform != "okx" && sc.Platform != "robinhood" {
					if sym := spotSymbol(sc.Args); sym != "" {
						spotPosCtx = positionCtxForSymbol(stratState, sym, sc, cfg.Regime)
					}
				}
				var hlCash float64
				var hlPosQty float64
				var hlPosSide string
				var hlAvgCost float64
				var hlPosLeverage float64
				var hlEntryATR float64
				var hlPosCtx PositionCtx
				var hlStopLossOID int64
				var hlTPOIDs []int64
				var hlStopLossTriggerPx float64
				var hlStopLossHighWaterPx float64
				var hlPosSnapshot *Position
				var hlScaleInCount int
				var hlLastAddPrice float64
				var hlAddedNotionalUSD float64
				var hlScaleInCash float64
				var hlScaleInResizePending bool
				var hlSharedCloseHoldUSD float64
				var hlSharedCloseHoldReason string
				var hlPeerVirtualQty float64
				var hlPeerSameQty, hlPeerOppQty float64
				var hlPeerSame []hlShareBook
				var hlStopArmed bool
				var hlPoolBalanceKnown bool
				var hlProfileState *RegimeProfileState
				if sc.Type == "perps" && sc.Platform == "hyperliquid" {
					if hlLiveStrategy {
						if poolCash, pooled, balanceKnown := sharedWalletPoolAvailableMargin(sc, cfg.Strategies, state, cycleBook, sharedWallets, walletBalances); pooled {
							hlCash = poolCash
							hlPoolBalanceKnown = balanceKnown
						} else {
							hlCash = stratState.Cash
						}
					}
					if stratState.RegimeProfile != nil {
						cp := *stratState.RegimeProfile
						hlProfileState = &cp
					}
					hlScaleInCash = stratState.Cash
					if hlLiveStrategy {
						if poolCash, pooled, _ := sharedWalletPoolAvailableMargin(sc, cfg.Strategies, state, cycleBook, sharedWallets, walletBalances); pooled {
							hlScaleInCash = poolCash
						}
					}
					if sym := hyperliquidSymbol(sc.Args); sym != "" {
						if p, ok := readHLPerpsPosition(sc, stratState, sym, cfg.Regime); ok {
							hlPosCtx, hlPosSide, hlPosQty, hlAvgCost = p.Ctx, p.Ctx.Side, p.Ctx.Quantity, p.Ctx.AvgCost
							hlPosLeverage, hlEntryATR = p.Leverage, p.EntryATR
							hlStopLossOID, hlTPOIDs = p.StopLossOID, p.TPOIDs
							hlStopLossTriggerPx, hlStopLossHighWaterPx = p.StopLossTriggerPx, p.StopLossHighWaterPx
							hlPosSnapshot = p.Snapshot
							hlScaleInCount, hlLastAddPrice, hlAddedNotionalUSD = p.ScaleInCount, p.LastAddPrice, p.AddedNotionalUSD
							hlScaleInResizePending = p.ScaleInResizePending
							hlSharedCloseHoldUSD, hlSharedCloseHoldReason = p.SharedCloseHoldUSD, p.SharedCloseHoldReason
						}
						if hlLiveStrategy {
							hlPeerVirtualQty = hlPeerVirtualQtyOnCoin(snapshotHyperliquidVirtualQuantities(state.Strategies, hlReconcileAll), sym, sc.ID)
							hlPeerSame, hlPeerOppQty = hlPeerBookListOnCoin(state.Strategies, hlReconcileAll, sym, sc.ID, hlPosSide)
							hlPeerSameQty = hlShareBookSum(hlPeerSame)
							hlStopArmed = hlStopLossOID > 0 || hlStopLossTriggerPx > 0
						}
					}
				}
				var okxCash float64
				var okxCashReconcile bool
				var okxPosQty float64
				var okxPosSide string
				var okxAvgCost float64
				var okxPosLeverage float64
				var okxPoolBalanceKnown bool
				var okxPosCtx PositionCtx
				if sc.Platform == "okx" {
					if okxLiveStrategy {
						if sc.Type == "perps" {
							if poolCash, pooled, balanceKnown := sharedWalletPoolAvailableMargin(sc, cfg.Strategies, state, cycleBook, sharedWallets, walletBalances); pooled {
								okxCash = poolCash
								okxPoolBalanceKnown = balanceKnown
							} else {
								okxCash = stratState.Cash
							}
						} else {
							okxCash = stratState.Cash
						}
						okxCashReconcile = stratState.CashReconcileRequired
					}
					if sym := okxSymbol(sc.Args); sym != "" {
						if pos, ok := stratState.Positions[sym]; ok {
							okxPosCtx = positionCtxForCheck(sc, pos, cfg.Regime)
							okxPosSide = okxPosCtx.Side
							okxPosQty = okxPosCtx.Quantity
							okxAvgCost = okxPosCtx.AvgCost
							okxPosLeverage = pos.Leverage
						}
					}
				}
				var rhCash float64
				var rhCashReconcile bool
				var rhPosQty float64
				var rhPosSide string
				var rhPosCtx PositionCtx
				if sc.Platform == "robinhood" {
					if rhLiveStrategy {
						rhCash = stratState.Cash
						rhCashReconcile = stratState.CashReconcileRequired
					}
					if sym := robinhoodSymbol(sc.Args); sym != "" {
						if pos, ok := stratState.Positions[sym]; ok {
							rhPosCtx = positionCtxForCheck(sc, pos, cfg.Regime)
							rhPosSide = rhPosCtx.Side
							rhPosQty = rhPosCtx.Quantity
						}
					}
				}
				var tsCash float64
				var tsContracts float64
				var tsPosSide string
				var tsPosCtx PositionCtx
				if sc.Type == "futures" {
					if tsLiveStrategy {
						tsCash = stratState.Cash
					}
					if sym := topstepSymbol(sc.Args); sym != "" {
						if pos, ok := stratState.Positions[sym]; ok {
							tsPosCtx = positionCtxForCheck(sc, pos, cfg.Regime)
							tsPosSide = tsPosCtx.Side
							tsContracts = tsPosCtx.Quantity
						}
					}
				}
				mu.RUnlock()

				var riskAssist *PlatformRiskAssist
				needHL := len(hlLiveAll) > 0
				needOKX := okxStateFetched && len(okxLivePerps) > 0
				needTS := tsStateFetched && len(tsLiveAll) > 0
				if needHL || needOKX || needTS {
					riskAssist = &PlatformRiskAssist{}
					if needHL {
						riskAssist.HLLiveAll = hlLiveAll
						if hlStateFetched {
							riskAssist.HLPositions = hlPositions
						}
					}
					if needOKX {
						riskAssist.OKXPositions = okxPositions
						riskAssist.OKXLiveAll = okxLivePerps
					}
					if needTS {
						riskAssist.TSPositions = tsPositions
						riskAssist.TSLiveAll = tsLiveAll
					}
				}
				mu.Lock()
				allowed, reason := CheckRisk(&sc, stratState, pv, prices, logger, riskAssist)
				settingsJournalRun.noteControlRisk(sc.ID, allowed, reason)
				cbSnapshot := perStrategyCircuitBreakerSnapshot{}
				if !allowed && isFreshPerStrategyCircuitBreaker(reason) {
					cbSnapshot = snapshotPerStrategyCircuitBreaker(stratState, prices)
				}
				mu.Unlock()
				for _, cbAlert := range drainCircuitBreakerSuppressionAlerts() {
					if notifier.HasOwner() {
						notifier.SendOwnerDM(formatCircuitBreakerSuppressionDM(cbAlert))
					}
				}
				for _, moAlert := range drainModelOnlyCloseAlerts() {
					if notifier.HasOwner() {
						notifier.SendOwnerDM(formatModelOnlyCloseDM(moAlert))
					}
				}
				cbManageOnly := false
				if !allowed {
					if perStrategyCircuitBreakerAlertEnabled(cfg, sc) {
						cbSnapshot.ValueGap = valueGap
						cbSnapshot.TotalUnavailable = sr.Pending != "" || len(sr.EquityGaps) > 0
						notifyPerStrategyCircuitBreakerWithSnapshot(sc, cbSnapshot, reason, pv, sr.TotalPV, stratDB, notifier, sr.KillSwitchFired)
					}
					if valueGap != "" {
						logger.Warn("Risk block: %s (portfolio value unavailable: %s)", reason, valueGap)
					} else {
						logger.Warn("Risk block: %s (portfolio=$%.2f)", reason, pv)
					}
					if circuitBreakerPermitsManagement(reason, sc.Platform, sc.Type, hlPosQty) {
						cbManageOnly = true
						logger.Info("Circuit breaker latched — suppressing new entries but continuing trailing-SL/TP management for open position (#1046)")
					} else {
						logger.Close()
						diMomentumEvaluated[sc.ID] = true
						markEvaluated(sc)
						continue
					}
				}

				if notionalCapSkipsStrategyCycle(sr.NotionalBlocked) {
					logger.Warn("Notional cap exceeded — skipping strategy cycle")
					logger.Close()
					diMomentumEvaluated[sc.ID] = true
					markEvaluated(sc)
					continue
				}

				trades := 0
				var detail string
				var detailLines []string
				var hlStep *hlStepTradeAlerts
				switch sc.Type {
				case "spot":
					if sc.Platform == "okx" {
						okxOut := runOKXStep(okxStepContext{Cfg: cfg, State: state, StratState: stratState, Store: store, StratDB: stratDB, Mu: &mu, Notifier: notifier, Logger: logger,
							Prices: prices, Risk: sr, Scope: stratScope, PersistenceHold: persistenceHold,
							Pos:  okxStepPosition{Ctx: okxPosCtx, Qty: okxPosQty, Side: okxPosSide, AvgCost: okxAvgCost, Leverage: okxPosLeverage},
							Cash: okxCash, PoolBalanceKnown: okxPoolBalanceKnown, CashReconcile: okxCashReconcile}, sc, okxOrdinaryCheck(prices, cfg, notifier))
						trades, detail = okxOut.Trades, okxOut.Detail
					} else if sc.Platform == "robinhood" {
						if result, signalStr, price, ok := runRobinhoodDecision(sc, prices, rhPosCtx, cfg.Regime, resolveATRMethod(sc, cfg), notifier, logger, feedCtx); ok {
							prices[result.Symbol] = price
							storeRegime := globalRegimeStore.PayloadForStrategy(sc, cfg.Regime)
							result.Regime = &storeRegime
							decisionGate := closedBarGateViewFor(sc, result.StrategyDecisionFields, storeRegime, cfg.Regime)
							result.RegimeReadinessHold = regimeDependencyHold(sc, storeRegime, decisionGate.Regime, cfg.Regime, false)
							applyRegimeReadinessHold(result.RegimeReadinessHold, &result.Signal, &result.CloseFraction, rhPosQty, rhPosSide, true, false, logger)
							logClosedBarDecision(sc, result.StrategyDecisionFields, logger)
							if !decisionGate.Held {
								if gateRegime, regimeBlocked := applyRegimeGate(sc, decisionGate.Regime, cfg.Regime, rhPosQty); regimeBlocked {
									logger.Info("Regime gate: open signal blocked (%s)", regimeGateBlockDetail(gateRegime))
									result.Signal = 0
								}
							}
							hurstDecision := closedBarHurstGate(sc, decisionGate, cfg.Regime, stratState, &mu, rhPosQty)
							if decisionGate.HoldReason != "" && pausedBlocksSignal(result.Signal, result.CloseFraction, rhPosQty, rhPosSide, true, false) {
								logger.Warn("Closed-bar decision: %s signal suppressed — %s (#1712)", signalStr, decisionGate.HoldReason)
								result.Signal = 0
							}
							if htfHeld, htfWhy := htfFilterHoldsSignal(sc, result.StrategyDecisionFields, result.Signal, result.CloseFraction, rhPosQty, rhPosSide, true, false); htfHeld {
								logHTFFilterHold(signalStr, htfWhy, logger)
								result.Signal = 0
							}
							applyChartPatternHTFGateHold(sc, result.Indicators, &result.Signal, &result.CloseFraction, rhPosQty, rhPosSide, true, false, signalStr, logger)
							if hurstDecision.Holds && pausedBlocksSignal(result.Signal, result.CloseFraction, rhPosQty, rhPosSide, true, false) {
								logger.Info("Hurst gate: %s signal suppressed — %s (#1411)", signalStr, hurstDecision.Detail)
								result.Signal = 0
							}
							if sc.Paused && pausedBlocksSignal(result.Signal, result.CloseFraction, rhPosQty, rhPosSide, true, false) {
								logger.Info("Paused: %s signal suppressed — position-increasing actions held while paused (#1150)", signalStr)
								result.Signal = 0
							}
							if sr.DailyLossEntriesHeld && pausedBlocksSignal(result.Signal, result.CloseFraction, rhPosQty, rhPosSide, true, false) {
								logger.Info("Daily loss limit: %s signal suppressed — entries held until UTC rollover (#1269)", signalStr)
								result.Signal = 0
							}
							if held, closes := sr.holdNotional(&result.Signal, &result.CloseFraction, rhPosQty, rhPosSide, true, false); held {
								logNotionalHold(logger, signalStr, closes)
							}
							if why, closes := sr.holdEntry(sc, &result.Signal, &result.CloseFraction, rhPosQty, rhPosSide, true, false); why != "" {
								logPriceHold(logger, signalStr, why, closes)
							}
							if persistenceHold && pausedBlocksSignal(result.Signal, result.CloseFraction, rhPosQty, rhPosSide, true, false) {
								logger.Warn("Persistence hold: %s signal suppressed — the %s scope has an unacknowledged state save failure, so no new exposure is taken; exits, stops, ratchet and protection continue (#1523)", signalStr, scopeLabel(stratScope))
								result.Signal = 0
							}
							if capBlocked, capWhy := exposureCapBlocksSignal(sr.ExposureCapStatus, extractAsset(sc), result.Signal, result.CloseFraction, rhPosQty, rhPosSide, true, false); capBlocked {
								logger.Warn("Exposure cap: %s signal suppressed — %s (#1270)", signalStr, capWhy)
								result.Signal = 0
							}
							entryAdm := admitClosedBarEntry(sc, stratState, &mu, result.Symbol, result.StrategyDecisionFields, result.Signal, result.CloseFraction, rhPosQty, rhPosSide, time.Now())
							logEntryAdmission(entryAdm, signalStr, logger)
							applyEntryAdmission(entryAdm, &result.Signal, &result.CloseFraction)
							mu.Lock()
							syncStrategyRegimeState(stratState, storeRegime, cfg.Regime)
							mu.Unlock()
							if robinhoodIsLive(sc.Args) && result.Signal != 0 {
								trades, detail = executeRobinhoodLiveSignal(store, state, &mu, sc, stratState, stratDB, result, signalStr, price, rhCash, rhCashReconcile, rhPosQty, rhPosSide, hurstDecision, cfg, notifier, logger)
							} else {
								var cashAlert string
								mu.Lock()
								entryAt := len(stratState.TradeHistory)
								endEntryBooking := beginEntryBookingLocked(stratState, entryAdm, nil)
								trades, detail, cashAlert = executeRobinhoodResult(sc, stratState, stratDB, result, nil, signalStr, price, cfg.Regime, cfg, hurstDecision, logger)
								finishEntryBookingLocked(store, stratState, entryAdm, nil, entryAt, endEntryBooking(), entryIntentEvidence{}, logger)
								mu.Unlock()
								if cashAlert != "" {
									notifySpotLiveCashOverBudget(notifier, cashAlert)
									mu.RLock()
									ids, _ := collectCashReconcileRequiredSnapshots(state)
									mu.RUnlock()
									globalSpotCashReconcileReminder.MarkNotified(strings.Join(ids, ","), time.Now().UTC())
								}
							}
						}
					} else if result, signalStr, price, ok := runSpotDecision(sc, prices, spotPosCtx, cfg.Regime, resolveATRMethod(sc, cfg), notifier, logger, feedCtx); ok {
						storeRegime := globalRegimeStore.PayloadForStrategy(sc, cfg.Regime)
						result.Regime = &storeRegime
						decisionGate := closedBarGateViewFor(sc, result.StrategyDecisionFields, storeRegime, cfg.Regime)
						result.RegimeReadinessHold = regimeDependencyHold(sc, storeRegime, decisionGate.Regime, cfg.Regime, false)
						applyRegimeReadinessHold(result.RegimeReadinessHold, &result.Signal, &result.CloseFraction, spotPosCtx.Quantity, spotPosCtx.Side, true, false, logger)
						logClosedBarDecision(sc, result.StrategyDecisionFields, logger)
						if !decisionGate.Held {
							if gateRegime, regimeBlocked := applyRegimeGate(sc, decisionGate.Regime, cfg.Regime, spotPosCtx.Quantity); regimeBlocked {
								logger.Info("Regime gate: open signal blocked (%s)", regimeGateBlockDetail(gateRegime))
								result.Signal = 0
							}
						}
						hurstDecision := closedBarHurstGate(sc, decisionGate, cfg.Regime, stratState, &mu, spotPosCtx.Quantity)
						if decisionGate.HoldReason != "" && pausedBlocksSignal(result.Signal, result.CloseFraction, spotPosCtx.Quantity, spotPosCtx.Side, true, false) {
							logger.Warn("Closed-bar decision: %s signal suppressed — %s (#1712)", signalStr, decisionGate.HoldReason)
							result.Signal = 0
						}
						if htfHeld, htfWhy := htfFilterHoldsSignal(sc, result.StrategyDecisionFields, result.Signal, result.CloseFraction, spotPosCtx.Quantity, spotPosCtx.Side, true, false); htfHeld {
							logHTFFilterHold(signalStr, htfWhy, logger)
							result.Signal = 0
						}
						applyChartPatternHTFGateHold(sc, result.Indicators, &result.Signal, &result.CloseFraction, spotPosCtx.Quantity, spotPosCtx.Side, true, false, signalStr, logger)
						if hurstDecision.Holds && pausedBlocksSignal(result.Signal, result.CloseFraction, spotPosCtx.Quantity, spotPosCtx.Side, true, false) {
							logger.Info("Hurst gate: %s signal suppressed — %s (#1411)", signalStr, hurstDecision.Detail)
							result.Signal = 0
						}
						if sc.Paused && pausedBlocksSignal(result.Signal, result.CloseFraction, spotPosCtx.Quantity, spotPosCtx.Side, true, false) {
							logger.Info("Paused: %s signal suppressed — position-increasing actions held while paused (#1150)", signalStr)
							result.Signal = 0
						}
						if sr.DailyLossEntriesHeld && pausedBlocksSignal(result.Signal, result.CloseFraction, spotPosCtx.Quantity, spotPosCtx.Side, true, false) {
							logger.Info("Daily loss limit: %s signal suppressed — entries held until UTC rollover (#1269)", signalStr)
							result.Signal = 0
						}
						if held, closes := sr.holdNotional(&result.Signal, &result.CloseFraction, spotPosCtx.Quantity, spotPosCtx.Side, true, false); held {
							logNotionalHold(logger, signalStr, closes)
						}
						if why, closes := sr.holdEntry(sc, &result.Signal, &result.CloseFraction, spotPosCtx.Quantity, spotPosCtx.Side, true, false); why != "" {
							logPriceHold(logger, signalStr, why, closes)
						}
						if persistenceHold && pausedBlocksSignal(result.Signal, result.CloseFraction, spotPosCtx.Quantity, spotPosCtx.Side, true, false) {
							logger.Warn("Persistence hold: %s signal suppressed — the %s scope has an unacknowledged state save failure, so no new exposure is taken; exits, stops, ratchet and protection continue (#1523)", signalStr, scopeLabel(stratScope))
							result.Signal = 0
						}
						if capBlocked, capWhy := exposureCapBlocksSignal(sr.ExposureCapStatus, extractAsset(sc), result.Signal, result.CloseFraction, spotPosCtx.Quantity, spotPosCtx.Side, true, false); capBlocked {
							logger.Warn("Exposure cap: %s signal suppressed — %s (#1270)", signalStr, capWhy)
							result.Signal = 0
						}
						entryAdm := admitClosedBarEntry(sc, stratState, &mu, result.Symbol, result.StrategyDecisionFields, result.Signal, result.CloseFraction, spotPosCtx.Quantity, spotPosCtx.Side, time.Now())
						logEntryAdmission(entryAdm, signalStr, logger)
						applyEntryAdmission(entryAdm, &result.Signal, &result.CloseFraction)
						mu.Lock()
						syncStrategyRegimeState(stratState, storeRegime, cfg.Regime)
						entryAt := len(stratState.TradeHistory)
						endEntryBooking := beginEntryBookingLocked(stratState, entryAdm, nil)
						trades, detail = executeSpotResult(sc, stratState, stratDB, result, signalStr, price, cfg.Regime, cfg, hurstDecision, logger)
						finishEntryBookingLocked(store, stratState, entryAdm, nil, entryAt, endEntryBooking(), entryIntentEvidence{}, logger)
						mu.Unlock()
					}
				case "options":
					trades, detailLines = runOptionsDispatch(optionsDispatch{
						SC: sc, GlobalIntervalSeconds: cfg.IntervalSeconds, State: stratState, PositionsJSON: posJSON, PositionsErr: posJSONErr,
						Risk: sr, PersistenceHold: persistenceHold, Scope: stratScope, Regime: cfg.Regime,
						Mu: &mu, Notifier: notifier, Logger: logger, Feed: feedCtx,
					})
				case "perps":
					var hlProfileNext RegimeProfileState
					var hlProfileActive string
					hlProfileResolved := false
					if sc.Platform == "hyperliquid" && sc.RegimeProfileAllocation.IsConfigured() {
						palPayload := globalRegimeStore.PayloadForStrategy(sc, cfg.Regime)
						palBarTime := globalRegimeStore.BarTimeForStrategy(sc, cfg.Regime)
						palLabel := palPayload.Label(sc.RegimeProfileAllocation.Window, cfg.Regime)
						hlProfileActive, hlProfileNext = resolveRegimeProfile(sc.RegimeProfileAllocation, palLabel, palBarTime, hlProfileState, hlPosQty, hlPosCtx.Profile)
						applyRegimeProfileParams(&sc, sc.RegimeProfileAllocation, hlProfileActive)
						hlProfileResolved = true
						logger.InfoOnChange("regime-profile", fmt.Sprintf("%s|%s|%s|%s|%d", sc.RegimeProfileAllocation.Window, palLabel, hlProfileActive, hlProfileNext.PendingProfile, hlProfileNext.PendingBarsSeen),
							"Regime profile: window=%s label=%s active=%q (pending=%q seen=%d)",
							sc.RegimeProfileAllocation.Window, palLabel, hlProfileActive, hlProfileNext.PendingProfile, hlProfileNext.PendingBarsSeen)
					}
					if sc.Platform == "okx" {
						okxOut := runOKXStep(okxStepContext{Cfg: cfg, State: state, StratState: stratState, Store: store, StratDB: stratDB, Mu: &mu, Notifier: notifier, Logger: logger,
							Prices: prices, Risk: sr, Scope: stratScope, PersistenceHold: persistenceHold,
							Pos:  okxStepPosition{Ctx: okxPosCtx, Qty: okxPosQty, Side: okxPosSide, AvgCost: okxAvgCost, Leverage: okxPosLeverage},
							Cash: okxCash, PoolBalanceKnown: okxPoolBalanceKnown, CashReconcile: okxCashReconcile}, sc, okxOrdinaryCheck(prices, cfg, notifier))
						trades, detail = okxOut.Trades, okxOut.Detail
					} else {
						hlOut := runHyperliquidPerpsStep(&hlPerpsStep{
							journal:                  settingsJournalRun,
							sc:                       sc,
							mu:                       &mu,
							logger:                   logger,
							stratState:               stratState,
							notifier:                 notifier,
							cfg:                      cfg,
							stratDB:                  stratDB,
							store:                    store,
							state:                    state,
							sr:                       sr,
							prices:                   prices,
							feedCtx:                  feedCtx,
							hlBatchResults:           hlBatchResults,
							intervals:                intervals,
							stratScope:               stratScope,
							persistenceHold:          persistenceHold,
							cbManageOnly:             cbManageOnly,
							hlProfileResolved:        hlProfileResolved,
							hlProfileNext:            hlProfileNext,
							hlProfileActive:          hlProfileActive,
							hlPosCtx:                 hlPosCtx,
							hlPosQty:                 hlPosQty,
							hlPosSide:                hlPosSide,
							hlAvgCost:                hlAvgCost,
							hlPosLeverage:            hlPosLeverage,
							hlEntryATR:               hlEntryATR,
							hlStopLossOID:            hlStopLossOID,
							hlTPOIDs:                 hlTPOIDs,
							hlStopLossTriggerPx:      hlStopLossTriggerPx,
							hlStopLossHighWaterPx:    hlStopLossHighWaterPx,
							hlPosSnapshot:            hlPosSnapshot,
							hlScaleInCount:           hlScaleInCount,
							hlLastAddPrice:           hlLastAddPrice,
							hlAddedNotionalUSD:       hlAddedNotionalUSD,
							hlScaleInCash:            hlScaleInCash,
							hlScaleInResizePending:   hlScaleInResizePending,
							hlSharedCloseHoldUSD:     hlSharedCloseHoldUSD,
							hlSharedCloseHoldReason:  hlSharedCloseHoldReason,
							hlPeerVirtualQty:         hlPeerVirtualQty,
							hlPeerSameQty:            hlPeerSameQty,
							hlPeerOppQty:             hlPeerOppQty,
							hlPeerSame:               hlPeerSame,
							hlStopArmed:              hlStopArmed,
							hlPoolBalanceKnown:       hlPoolBalanceKnown,
							hlCash:                   hlCash,
							hlNetSideByCoin:          hlNetSideByCoin,
							hlCycle:                  hlCycle,
							hlLiquidationPx:          hlLiquidationPx,
							hlReconcileFillHintsJSON: hlReconcileFillHintsJSON,
							hlReconcileAll:           hlReconcileAll,
							hlStateFetched:           hlStateFetched,
							hlOnChainAbsQty:          hlOnChainAbsQty,
							hlAddr:                   hlAddr,
							hlPositions:              hlPositions,
						})
						if hlOut.Ran {
							trades, detail, hlStep = hlOut.Trades, hlOut.Detail, hlOut.Step
						}
					}
				case "futures":
					if result, signalStr, price, ok := runTopStepCheck(sc, prices, tsPosCtx, cfg.Regime, resolveATRMethod(sc, cfg), notifier, logger); ok {
						prices[result.Symbol] = price
						storeRegime := globalRegimeStore.PayloadForStrategy(sc, cfg.Regime)
						result.Regime = &storeRegime
						decisionGate := closedBarGateViewFor(sc, result.StrategyDecisionFields, storeRegime, cfg.Regime)
						result.RegimeReadinessHold = regimeDependencyHold(sc, storeRegime, decisionGate.Regime, cfg.Regime, false)
						applyRegimeReadinessHold(result.RegimeReadinessHold, &result.Signal, &result.CloseFraction, tsContracts, tsPosSide, true, true, logger)
						logClosedBarDecision(sc, result.StrategyDecisionFields, logger)
						if !decisionGate.Held {
							if gateRegime, regimeBlocked := applyRegimeGate(sc, decisionGate.Regime, cfg.Regime, tsContracts); regimeBlocked {
								logger.Info("Regime gate: open signal blocked (%s)", regimeGateBlockDetail(gateRegime))
								result.Signal = 0
							}
						}
						hurstDecision := closedBarHurstGate(sc, decisionGate, cfg.Regime, stratState, &mu, tsContracts)
						if decisionGate.HoldReason != "" && pausedBlocksSignal(result.Signal, result.CloseFraction, tsContracts, tsPosSide, true, true) {
							logger.Warn("Closed-bar decision: %s signal suppressed — %s (#1712)", signalStr, decisionGate.HoldReason)
							result.Signal = 0
						}
						if htfHeld, htfWhy := htfFilterHoldsSignal(sc, result.StrategyDecisionFields, result.Signal, result.CloseFraction, tsContracts, tsPosSide, true, true); htfHeld {
							logHTFFilterHold(signalStr, htfWhy, logger)
							result.Signal = 0
						}
						applyChartPatternHTFGateHold(sc, result.Indicators, &result.Signal, &result.CloseFraction, tsContracts, tsPosSide, true, true, signalStr, logger)
						if hurstDecision.Holds && pausedBlocksSignal(result.Signal, result.CloseFraction, tsContracts, tsPosSide, true, true) {
							logger.Info("Hurst gate: %s signal suppressed — %s (#1411)", signalStr, hurstDecision.Detail)
							result.Signal = 0
						}
						if sc.Paused && pausedBlocksSignal(result.Signal, result.CloseFraction, tsContracts, tsPosSide, true, true) {
							logger.Info("Paused: %s signal suppressed — position-increasing actions held while paused (#1150)", signalStr)
							result.Signal = 0
						}
						if sr.DailyLossEntriesHeld && pausedBlocksSignal(result.Signal, result.CloseFraction, tsContracts, tsPosSide, true, true) {
							logger.Info("Daily loss limit: %s signal suppressed — entries held until UTC rollover (#1269)", signalStr)
							result.Signal = 0
						}
						if held, closes := sr.holdNotional(&result.Signal, &result.CloseFraction, tsContracts, tsPosSide, true, true); held {
							logNotionalHold(logger, signalStr, closes)
						}
						if why, closes := sr.holdEntry(sc, &result.Signal, &result.CloseFraction, tsContracts, tsPosSide, true, true); why != "" {
							logPriceHold(logger, signalStr, why, closes)
						}
						if persistenceHold && pausedBlocksSignal(result.Signal, result.CloseFraction, tsContracts, tsPosSide, true, true) {
							logger.Warn("Persistence hold: %s signal suppressed — the %s scope has an unacknowledged state save failure, so no new exposure is taken; exits, stops, ratchet and protection continue (#1523)", signalStr, scopeLabel(stratScope))
							result.Signal = 0
						}
						mu.Lock()
						syncStrategyRegimeState(stratState, storeRegime, cfg.Regime)
						mu.Unlock()
						var execResult *TopStepExecuteResult
						liveExecFailed := false
						if topstepIsLive(sc.Args) && result.Signal != 0 {
							if er, ok2 := runTopStepExecuteOrder(sc, result, price, tsCash, tsContracts, tsPosSide, hurstDecision, notifier, logger); ok2 {
								execResult = er
							} else {
								liveExecFailed = true
							}
						}
						if !liveExecFailed {
							mu.Lock()
							trades, detail = executeTopStepResult(sc, stratState, stratDB, result, execResult, signalStr, price, cfg.Regime, cfg, hurstDecision, logger)
							mu.Unlock()
						}
					}
				case "manual":
					hlStep = beginHyperliquidStepTradeAlerts(sc, stratState, &mu)
					mu.RLock()
					pos := stratState.Positions[sc.Symbol]
					mu.RUnlock()
					if pos != nil && !manualPositionOwnedByStrategy(pos, sc.ID) {
						logger.Error("manual position owner mismatch for %s/%s: owner_strategy_id=%q", sc.ID, sc.Symbol, pos.OwnerStrategyID)
						break
					}
					manualATRIntentOpen := liveATRStopIntentOpen(stratState, sc.Symbol, &mu)
					if pos != nil && hyperliquidIsLive(sc.Args) {
						syncAt := hlStep.historyLen(&mu)
						if _, fillPx := runHyperliquidProtectionSync(sc, stratState, stratDB, sc.Symbol, &mu, notifier, logger, "HL manual protection synced", hlReconcileFillHintsJSON, hlLiquidationPx, hlNetSideByCoin, hlProtectionGuardFull, hlCycle); fillPx > 0 {
							hlStep.bindWindow(&mu, syncAt, fmt.Sprintf("[%s] LIVE PROTECTION SYNC SL %s @ $%.2f", sc.ID, sc.Symbol, fillPx))
						}
					}
					if feedHeld, feedWhy := feedCtx.feedHoldsSignal(sc); feedHeld {
						logger.Warn("Market feed: %s — the manual close evaluation is degraded, so no candle-derived close runs; stop-loss, ratchet and protection continue (#1524)", feedWhy)
					}
					var evalPos *Position
					mu.RLock()
					if p := stratState.Positions[sc.Symbol]; p != nil {
						cp := *p
						evalPos = &cp
					}
					mu.RUnlock()
					manualEvalResult, closeFraction, manualEvalPrice, manualOK, manualStopATRSent := runManualCloseEval(sc, stratState, cfg, notifier, logger, feedCtx)
					manualRegime := globalRegimeStore.PayloadForStrategy(sc, cfg.Regime)
					if manualOK {
						settingsJournalRun.noteEngineDecision(sc.ID, manualEvalResult)
						mu.Lock()
						syncStrategyRegimeState(stratState, manualRegime, cfg.Regime)
						mu.Unlock()
					}
					mu.RLock()
					driftPos := stratState.Positions[sc.Symbol]
					drifted := manualCloseEvaluatorDriftedFromTPs(sc, driftPos)
					var staleTPOIDs []int64
					if drifted {
						staleTPOIDs = cloneInt64s(driftPos.TPOIDs)
					}
					mu.RUnlock()
					if drifted {
						if _, loaded := manualCloseEvaluatorDriftWarned.LoadOrStore(sc.ID+"|"+sc.Symbol, struct{}{}); !loaded {
							logger.Error("manual close-evaluator drift for %s/%s: opened with tiered on-chain TP OIDs=%v but close now resolves to %s (no on-chain TP)", sc.ID, sc.Symbol, staleTPOIDs, trailingTPRatchetRegimeCloseName)
							if notifier != nil {
								notifier.SendOwnerDM(fmt.Sprintf("**MANUAL CLOSE-EVALUATOR DRIFT** [%s] %s was opened under a tiered-TP close (resting TP OIDs=%v) but the strategy now resolves to %s, which places no on-chain TPs. The stop-loss is still protected (the regime trail re-arms), but those TP orders are no longer managed by the close evaluator — they still rest on-chain and cancel on a full/manual close, but can fire mid-position under this let-it-ride config. Pin close_strategy=tiered_tp_atr_live and restart to keep the original exit, or cancel the stale TPs on the HL UI to fully adopt the ratchet.", sc.ID, sc.Symbol, staleTPOIDs, trailingTPRatchetRegimeCloseName))
							}
						}
					}
					var manualATRPlanned *liveATRStopPlanned
					if pos != nil && hyperliquidIsLive(sc.Args) && (!manualOK || closeFraction <= 0) {
						manualATRHold := ""
						var manualATREcho *StopATREcho
						manualATRMark := prices[sc.Symbol]
						switch {
						case !manualOK:
							manualATRHold = "check_failed: the manual close evaluation returned no usable result"
						case manualEvalResult == nil:
						case manualEvalResult.Degraded != "":
							manualATRHold = "check_degraded: " + manualEvalResult.Degraded
						default:
							manualATREcho = manualEvalResult.StopATR
							if manualEvalPrice > 0 {
								manualATRMark = manualEvalPrice
							}
						}
						manualATRPlanned = runLiveATRStopStep(liveATRStopStepIn{
							SC:           sc,
							State:        stratState,
							Store:        store,
							Symbol:       sc.Symbol,
							Mu:           &mu,
							Sent:         manualStopATRSent,
							Echo:         manualATREcho,
							CheckHold:    manualATRHold,
							Mark:         manualATRMark,
							Live:         true,
							LiqPx:        hlLiquidationPxForSide(hlLiquidationPx, hlNetSideByCoin, sc.Symbol, pos.Side),
							StateFetched: hlStateFetched,
							Notifier:     notifier,
							Logger:       logger,
							Journal:      settingsJournalRun,
						})
						if fixedPlan := liveATRStopFixedPlan(manualATRPlanned); fixedPlan != nil || (manualATRIntentOpen && !liveATRStopIntentOpen(stratState, sc.Symbol, &mu)) {
							atrSyncAt := hlStep.historyLen(&mu)
							if _, fillPx := runHyperliquidProtectionSyncPlanned(sc, stratState, stratDB, sc.Symbol, &mu, notifier, logger, "HL manual protection synced", hlReconcileFillHintsJSON, hlLiquidationPx, hlNetSideByCoin, hlProtectionGuardFull, hlCycle, fixedPlan); fillPx > 0 {
								hlStep.bindWindow(&mu, atrSyncAt, fmt.Sprintf("[%s] LIVE PROTECTION SYNC SL %s @ $%.2f", sc.ID, sc.Symbol, fillPx))
							}
						}
					}
					if pos != nil && hyperliquidIsLive(sc.Args) {
						postTPAt := hlStep.historyLen(&mu)
						if _, slFills, slDetail := runPostTPStopLossAdjustment(sc, stratState, sc.Symbol, prices[sc.Symbol], cfg, &mu, notifier, logger, hlCycle, hlLiquidationPx, hlNetSideByCoin); slFills > 0 {
							hlStep.bindWindow(&mu, postTPAt, slDetail)
						}
						mark := prices[sc.Symbol]
						var manualRatchetAlert *RatchetTriggerAlert
						var manualStopEvidence ratchetStopEvidence
						manualRatchetTightened := false
						if mark > 0 && strategyUsesTrailingTPRatchetClose(sc) {
							manualRatchetAlert = applyTrailingTPRatchet(sc, stratState, sc.Symbol, mark, &mu, logger)
							manualRatchetTightened = manualRatchetAlert != nil
						}
						trailAt := hlStep.historyLen(&mu)
						manualFills, manualDetail, manualStopEvidence := runManualTrailingStopUpdate(sc, stratState, state.Strategies, hlReconcileAll, hlCycle, hlLiquidationPx, hlNetSideByCoin, mark, manualRatchetTightened, &mu, notifier, logger, liveATRStopTrailingPlan(manualATRPlanned))
						if manualFills > 0 {
							hlStep.bindWindow(&mu, trailAt, manualDetail)
						}
						completeAndNotifyRatchetTrigger(notifier, sc.NotifyRatchetTriggersEnabled(cfg), manualRatchetAlert, sc, stratState, sc.Symbol, &mu, manualStopEvidence)
					}
					if manualOK && closeFraction > 0 && !hyperliquidIsLive(sc.Args) {
						queuePaperManualCycleClose(paperManualCycleCloseInput{SC: sc, State: stratState, Store: store, Pinned: evalPos, Result: manualEvalResult, Price: manualEvalPrice, Mu: &mu, Logger: logger})
						break
					}
					if manualOK && closeFraction > 0 {
						stopHolds.resolve(sc, sc.Symbol, tradingNow(), true)
						mu.RLock()
						pos = stratState.Positions[sc.Symbol]
						mu.RUnlock()
						if pos != nil {
							if !manualPositionOwnedByStrategy(pos, sc.ID) {
								logger.Error("manual close skipped for %s/%s: owner_strategy_id=%q", sc.ID, sc.Symbol, pos.OwnerStrategyID)
								break
							}
							closeQty := pos.Quantity * closeFraction
							closeSide := "sell"
							if pos.Side == "short" {
								closeSide = "buy"
							}
							intentFullClose := closeFraction >= 1.0
							cancelOID := int64(0)
							if intentFullClose {
								cancelOID = pos.StopLossOID
							}
							closeFullPosition := false
							if intentFullClose {
								closeFullPosition = shouldCloseFullPosition(1.0, sc.Symbol, hlReconcileAll)
							}
							closeMode := hlCloseModeNone
							var peerSame, peerOpp float64
							var peerBooks []hlShareBook
							if hyperliquidIsLive(sc.Args) {
								mu.RLock()
								peerBooks, peerOpp = hlPeerBookListOnCoin(state.Strategies, hlReconcileAll, sc.Symbol, sc.ID, pos.Side)
								peerSame = hlShareBookSum(peerBooks)
								mu.RUnlock()
							}
							backing := hlCloseBacking{PeerSameQty: peerSame, PeerOppQty: peerOpp, PeerSame: peerBooks, Refetch: hlOnChainRefetcher(hlAddr)}
							if closeFullPosition {
								closeMode = hlCloseModeWhole
								backing.PreSend = hlCloseViewOf(hlOnChainCoinView{Known: hlStateFetched, AbsQty: hlOnChainAbsQty, NetSide: hlNetSideByCoin}, sc.Symbol, hlCloseViewCycleStart)
								logger.Info("Manual full close %s (close_fraction=1.0) — using market_close(sz=None)", sc.Symbol)
							} else if hyperliquidIsLive(sc.Args) {
								if intentFullClose {
									logger.Info("Manual full close %s shares coin with HL peers — using sized close to preserve peer exposure", sc.Symbol)
								}
								plan := resolveHLCloseOrder(sc.Symbol, pos.Side, pos.Quantity, closeQty, hlCloseContext{PeerSameQty: peerSame, PeerOppQty: peerOpp, OnChain: hlOnChainCoinView{Known: hlStateFetched, AbsQty: hlOnChainAbsQty, NetSide: hlNetSideByCoin}, Refetch: backing.Refetch})
								manualAlertDirection := directionOpen
								if closeSide == "sell" {
									manualAlertDirection = directionClose
								}
								if plan.Action == hlCloseSkip {
									logger.Error("CRITICAL: manual sized close %s not sent: %s", sc.Symbol, plan.Reason)
									notifyLiveExecFailure(notifier, sc, manualAlertDirection, sc.Symbol, "sized close not sent: "+plan.Reason)
									break
								}
								if plan.Action == hlCloseDefer {
									logger.Warn("Manual sized close %s deferred to the next cycle: %s", sc.Symbol, plan.Reason)
									break
								}
								if plan.Capped {
									logger.Warn("Manual sized close %s capped from %.6f to %.6f by the on-chain position: %s", sc.Symbol, closeQty, plan.Size, plan.Reason)
								}
								closeQty = plan.Size
								closeMode = plan.Mode
								backing.PreSend = plan.PreSend
								logger.Info("Manual sized close %s sent as %s: %s", sc.Symbol, closeMode, plan.Reason)
							}
							var extraCancelOIDs []int64
							if intentFullClose {
								extraCancelOIDs = cloneInt64s(pos.TPOIDs)
							}
							rearmCtx := hlCloseRearmContext{Price: prices[sc.Symbol], PrevStopOID: cancelOID, PrevTPOIDs: cloneInt64s(extraCancelOIDs), PrevTriggerPx: pos.StopLossTriggerPx, PrevHighWater: pos.StopLossHighWaterPx, FillHintsJSON: hlReconcileFillHintsJSON, LiqPxByCoin: hlLiquidationPx, NetSideByCoin: hlNetSideByCoin, Backing: backing}
							closeAuth := newHLSendRecord(store, notifier).attach(hlStrategyWriteAuth(sc, sc.Symbol, hlWriteExecute), sc.ID, hlIntentClose, hlSendRequest{BookQty: pos.Quantity})
							execResult, execStderr, execErr := runHyperliquidExecuteFn(
								closeAuth, sc.Script, sc.Symbol, closeSide, closeQty,
								0, cancelOID, 0, "", 0, closeMode, hlExecuteSnapshot{}, extraCancelOIDs...,
							)
							if execStderr != "" {
								logger.Info("HL manual close stderr: %s", execStderr)
							}
							requestedCancelOIDs := append([]int64{cancelOID}, extraCancelOIDs...)
							closeAt := hlStep.historyLen(&mu)
							closeTrades, closeDetail, fillPx := settleManualCycleClose(sc, stratState, stratDB, pos, closeSide, closeQty, intentFullClose, execResult, execErr, requestedCancelOIDs, rearmCtx, &mu, notifier, logger)
							if fillPx > 0 {
								prices[sc.Symbol] = fillPx
							}
							if closeTrades > 0 {
								hlStep.bindWindow(&mu, closeAt, closeDetail)
							}
						}
					}
				default:
					logger.Error("Unknown strategy type: %s", sc.Type)
				}
				if sc.Type == "manual" && hlStep != nil {
					trades, detailLines = hlStep.finishLines(&mu, notifier, cfg.Regime, logger)
				}
				if routeCycleTrades(sc, trades, detail, detailLines, notifier, channelTrades, channelTradeDetails) {
					if hlStep == nil {
						sendTradeAlerts(sc, stratState, trades, &mu, notifier, cfg.Regime)
					}
				}

				totalTrades += trades

				runOptionMarkRefresh(optionMarkRefresh{
					SC: sc, State: stratState, Pricer: optionPricerFor(sc, sharedOptionPricers, feedCtx),
					Mu: &mu, Notifier: notifier, Throttle: optionSettlementAlerts, Logger: logger, RefreshAt: feedCtx.optionRefreshAt(sc.ID),
				})

				mu.RLock()
				pv = displayStrategyValue(stratState, prices)
				valueGap = ""
				if !stratState.SharedWalletValueSet {
					valueGap = strings.Join(positionPriceGaps(sc.ID, stratState, prices, func(key string) string { return cycleBook.why(sc.ID, key) }), "; ")
				}
				posCount := len(stratState.Positions) + len(stratState.OptionPositions)
				cash := stratState.Cash
				regimeLabel := strategyDisplayRegimeLabel(stratState, sc, cfg.Regime)
				if regimeGateFailClosedActive(sc, stratState, cfg.Regime) {
					regimeLabel = decorateRegimeLabelGateClosed(regimeLabel)
				}
				mu.RUnlock()

				statusLine := formatStatusLine(cash, posCount, pv, trades, regimeLabel, valueGap)
				mu.RLock()
				cashReconcile := stratState.CashReconcileRequired
				mu.RUnlock()
				if cashReconcile {
					statusLine += " | CASH RECONCILE REQUIRED"
				}
				marker := hurstGateStatusMarkerForStrategy(sc, stratState, cfg.Regime, &mu)
				if marker != "" {
					statusLine += " | " + marker
				}
				statusChanged := logger.Changed("status", fmt.Sprintf("%d|%s|%t|%s", posCount, regimeLabel, cashReconcile, marker))
				logger.InfoOrDebug(trades > 0 || statusChanged, "%s", statusLine)

				logger.Close()
				diMomentumEvaluated[sc.ID] = true
				markEvaluated(sc)
			}
			if deferred := feedCtx.deferredRegimes(); len(deferred) > 0 {
				printRegimeStoreLine(globalRegimeStore, deferred, true)
				processRegimeTransitions(store, globalRegimeStore, cfg.Regime, notifier, time.Now().UTC(), deferred, true)
			}
			recordHeldStrategies(dueStrategies, cfg.Strategies, scopeRisk, store, time.Now())
			if hlCycle != nil {
				mu.RLock()
				hlCycle.SweepClosed(state.Strategies)
				mu.RUnlock()
			}
			setHLActiveCycleShare(nil)
		}

		mu.RLock()
		openSymbolsByStrategy := snapshotOpenSymbolsByStrategy(state)
		mu.RUnlock()
		finalBook := reads.book()
		if debugLogging() {
			fmt.Println(formatPricesLogLine(finalBook.shownPrices(nil)))
		}
		misses := collectMissingMarkPositions(cfg.Strategies, openSymbolsByStrategy, finalBook)
		missingMarkAlerts.Retain(misses)
		alertNow := time.Now().UTC()
		var missingMarkDMs []string
		for _, miss := range misses {
			if miss.Live {
				disabled := "no mark-gated manager runs on this venue"
				if len(miss.DisabledManagers) > 0 {
					disabled = strings.Join(miss.DisabledManagers, ", ") + " cannot run this cycle"
				}
				logOnChangef("missing-mark|"+miss.StrategyID+"|"+miss.Symbol, miss.Reason, "[WARN] No current price for %s/%s while a LIVE %s position on %s is open (%s) — its value is unavailable, new entries that need it are held, and %s\n", miss.StrategyID, miss.Symbol, miss.Type, miss.Platform, miss.Reason, disabled)
				if missingMarkAlerts.Record(miss, alertNow) {
					missingMarkDMs = append(missingMarkDMs, formatMissingMarkDM(miss))
				}
				continue
			}
			logOnChangef("missing-mark|"+miss.StrategyID+"|"+miss.Symbol, miss.Reason, "[WARN] No current price for %s/%s while a paper position is open (%s) — its value is unavailable and new entries that need it are held\n", miss.StrategyID, miss.Symbol, miss.Reason)
		}
		for _, dm := range missingMarkDMs {
			notifier.SendOwnerDM(dm)
		}

		mu.Lock()
		for _, s := range state.Strategies {
			maybeClearCashReconcileRequired(s)
		}
		mu.Unlock()
		mu.RLock()
		reconcileIDs, reconcileCash := collectCashReconcileRequiredSnapshots(state)
		mu.RUnlock()
		if len(reconcileIDs) > 0 {
			sig := strings.Join(reconcileIDs, ",")
			if globalSpotCashReconcileReminder.ShouldNotify(sig, time.Now().UTC()) {
				msg := formatSpotLiveCashReconcileReminder(reconcileIDs, reconcileCash)
				fmt.Printf("[CRITICAL] %s\n", msg)
				notifySpotLiveCashOverBudget(notifier, msg)
			}
		} else {
			globalSpotCashReconcileReminder.ShouldNotify("", time.Now().UTC())
		}

		mu.RLock()
		channelStrats := make(map[string][]StrategyConfig)
		for _, sc := range cfg.Strategies {
			if _, ok := state.Strategies[sc.ID]; ok {
				if chKey := notifier.resolveChannelKey(sc.Platform, sc.Type, isLiveArgs(sc.Args), sc.PaperSource); chKey != "" {
					channelStrats[chKey] = append(channelStrats[chKey], sc)
				}
			}
		}
		mu.RUnlock()

		drainedChannels := foldManualDrainTrades(pendingDrainReports, notifier, &totalTrades, channelTrades, channelTradeDetails)
		pendingDrainReports = nil

		elapsed := time.Since(cycleStart)
		logMgr.LogSummary(cycle, elapsed, len(dueStrategies), totalTrades, totalPV, totalGap)

		closedByStrategy := LoadClosedPositionsByStrategy(store, cfg)
		rfr := RiskFreeRateOrDefault(cfg)

		lifetimeStats := loadLifetimeStatsBestEffort(store, "[summary]")

		if notifier.HasBackends() {
			summaryNow := time.Now().UTC()
			mu.RLock()
			for chKey, chStrats := range channelStrats {
				if !summaryChannelActive(notifier, chKey, dueStrategies, drainedChannels) {
					continue
				}
				chTrades := channelTrades[chKey]
				continuous := isOptionsType(chStrats) || isFuturesType(chStrats) || isPerpsType(chStrats)
				if !ShouldPostSummary(cfg.SummaryFrequency[chKey], continuous, chTrades > 0, lastSummaryPost[chKey], summaryNow) {
					continue
				}
				assetGroups, assetKeys := groupByAsset(chStrats)
				if len(assetKeys) <= 1 {
					detailKey := chKey + "|"
					if len(assetKeys) == 1 {
						detailKey = chKey + "|" + assetKeys[0]
					}
					chDetails := channelTradeDetails[detailKey]
					chAdj, _ := computeSubsetDisplayValue(chStrats, state, finalBook, walletBalances, sharedWallets)
					chSharpe := aggregateSharpe(closedByStrategy, chStrats, state, rfr)
					msgs := FormatCategorySummary(cycle, elapsed, len(dueStrategies), chTrades, chAdj, finalBook, chDetails, chStrats, state, chKey, "", cfg.IntervalSeconds, chSharpe, lifetimeStats, cfg.Regime)
					for _, msg := range msgs {
						notifier.SendToChannel(chKey, chKey, msg)
					}
				} else {
					for _, asset := range assetKeys {
						assetStrats := assetGroups[asset]
						assetDetails := channelTradeDetails[chKey+"|"+asset]
						assetAdj, _ := computeSubsetDisplayValue(assetStrats, state, finalBook, walletBalances, sharedWallets)
						assetTrades := len(assetDetails)
						assetSharpe := aggregateSharpe(closedByStrategy, assetStrats, state, rfr)
						msgs := FormatCategorySummary(cycle, elapsed, len(dueStrategies), assetTrades, assetAdj, finalBook, assetDetails, assetStrats, state, chKey, asset, cfg.IntervalSeconds, assetSharpe, lifetimeStats, cfg.Regime)
						for _, msg := range msgs {
							notifier.SendToChannel(chKey, chKey, msg)
						}
					}
				}
				lastSummaryPost[chKey] = summaryNow
			}
			mu.RUnlock()
		}

		stopHolds.finish()

		mu.Lock()
		state.LastCycle = time.Now().UTC()
		state.LastSummaryPost = cloneTimeMap(lastSummaryPost)

		var duePending []pendingLeaderboardSummary
		if notifier.HasBackends() {
			duePending = collectDueLeaderboardSummaries(cfg, state, finalBook, ComputeSharpeByStrategy(closedByStrategy, cfg, state), lifetimeStats, walletBalances, sharedWallets)
		}

		journalPlan := settingsJournalRun.prepareCycle(cfg, dueStrategies, state, int64(cycle))
		saveOutcomes := store.SaveAllCycle(state, journalPlan.probe)
		diMomentumItems := diMomentum.captureLocked(cfg, state, diMomentumEvaluated, hlPrices, saveOutcomes)
		savedAll := true
		for _, out := range sortedPartitionErrors(saveOutcomes) {
			if out.err == nil {
				continue
			}
			savedAll = false
			fmt.Printf("[CRITICAL] Save state failed for the %s scope (%d/3): %v\n",
				partitionLabel(out.part), store.saveFailures(out.part), out.err)
		}
		if savedAll {
			offCycleAuditSaveDirty = false
			globalRunEvidence.markStateSaved(time.Now())
		}

		var postLeaderboard bool
		if h, m, ok := ParseLeaderboardPostTime(cfg.LeaderboardPostTime); ok && notifier.HasBackends() {
			now := time.Now().UTC()
			today := now.Format("2006-01-02")
			targetMinute := h*60 + m
			currentMinute := now.Hour()*60 + now.Minute()
			if currentMinute >= targetMinute && state.LastLeaderboardPostDate != today {
				postLeaderboard = true
			}
		}
		mu.Unlock()
		diMomentum.dispatch(cycle, diMomentumItems, diMomentumFrameSource{Snapshot: feedCtx.Snapshot, Shared: sharedFeed, SharedStatus: sharedFetchStatus, Owner: feedOwner,
			SharedEndpoint: sharedFetchReport.Endpoint, SharedPrimary: sharedClient.primaryEndpointName(), SharedSource: sharedFetchReport.Source,
			SharedInstance: sharedFetchReport.Instance, SharedGen: sharedFetchReport.Generation, SharedHash: sharedFetchReport.Hash})
		journalPlan.finish(saveOutcomes)
		settingsJournalRun.captureRuntime(cfg, "runtime_change")

		for _, p := range duePending {
			if err := notifier.SendMessage(p.channel, p.msg); err != nil {
				fmt.Printf("[WARN] Leaderboard summary send to channel %s failed: %v\n", p.channel, err)
				continue
			}
			fmt.Printf("[leaderboard-summary] Posted key=%s top_n=%d channel=%s\n",
				p.key, p.topN, p.channel)
		}

		if postLeaderboard {
			stampDate := func() {
				mu.Lock()
				state.LastLeaderboardPostDate = time.Now().UTC().Format("2006-01-02")
				if err := SaveStateWithStore(state, store); err != nil {
					fmt.Printf("[WARN] Leaderboard post-date save failed: %v\n", err)
				}
				mu.Unlock()
			}
			if len(cfg.Strategies) == 0 {
				fmt.Println("[leaderboard] Auto-post skipped: no strategies configured")
				stampDate()
			} else {
				sharpeByStrategy := ComputeSharpeByStrategy(closedByStrategy, cfg, state)
				mu.RLock()
				lbMessages := BuildLeaderboardMessages(cfg, state, finalBook, sharpeByStrategy, lifetimeStats, walletBalances, sharedWallets)
				mu.RUnlock()
				if len(lbMessages) == 0 {
					fmt.Println("[leaderboard] Auto-post skipped: no strategy state to leaderboard yet")
					stampDate()
				} else {
					fmt.Printf("[leaderboard] Auto-posting daily leaderboard (configured time: %s UTC)\n", cfg.LeaderboardPostTime)
					if err := postLeaderboardMessages(lbMessages, notifier); err != nil {
						fmt.Printf("[WARN] Leaderboard auto-post failed: %v\n", err)
					} else {
						stampDate()
					}
				}
			}
		}

		if cfg.AutoUpdate == "heartbeat" {
			checkForUpdates(cfg, notifier, &lastNotifiedHash, &mu, state, store)
		} else if cfg.AutoUpdate == "daily" && time.Since(lastAutoUpdateCheck) >= 24*time.Hour {
			checkForUpdates(cfg, notifier, &lastNotifiedHash, &mu, state, store)
			lastAutoUpdateCheck = time.Now()
		}

		if *once {
			feedCtx.finishSpotCandles()
			strategyEngineShadows.drain()
			fmt.Println("--once flag set, exiting after single cycle.")
			return
		}

		refreshStrategyEngineLots(cfg)

		mu.RLock()
		endIntervals := effectiveStrategyIntervals(cfg.Strategies, state.Strategies, cfg.IntervalSeconds, drawdownWarnThresholdPct)
		mu.RUnlock()
		delay := cycleSchedulerDelay(cfg, endIntervals, lastRun, lastEvaluated, time.Now(), tickSeconds, deadlineFeed, sharedFeedScheduleFor(cfg, sharedClient))
		if !othersNextPass.IsZero() {
			delay = min(delay, max(0, time.Until(othersNextPass)))
		}
		if !waitForNextPass(delay) {
			return
		}
	}
}

func runSummaryAndExit(channelKey string, cfg *Config, state *AppState, sdb *StateStore, notifier *MultiNotifier) {
	if !notifier.HasBackends() {
		fmt.Fprintf(os.Stderr, "No notification backends configured\n")
		exitReport(1)
	}

	if lcs := findLeaderboardSummariesByChannel(cfg, channelKey); len(lcs) > 0 {
		runLeaderboardSummariesAndExit(lcs, cfg, state, sdb, notifier)
		return
	}

	if !notifier.HasChannel(channelKey, channelKey) {
		fmt.Fprintf(os.Stderr, "No channel configured for %q\n", channelKey)
		exitReport(1)
	}

	var chStrats []StrategyConfig
	for _, sc := range cfg.Strategies {
		if notifier.resolveChannelKey(sc.Platform, sc.Type, isLiveArgs(sc.Args), sc.PaperSource) == channelKey {
			chStrats = append(chStrats, sc)
		}
	}
	if len(chStrats) == 0 {
		fmt.Fprintf(os.Stderr, "No strategies found for channel %q\n", channelKey)
		exitReport(1)
	}

	channelStates := &AppState{Strategies: map[string]*StrategyState{}}
	for _, sc := range chStrats {
		if ss := state.Strategies[sc.ID]; ss != nil {
			channelStates.Strategies[sc.ID] = ss
		}
	}
	plan := planPricesFor(chStrats, channelStates)
	reads := startPriceViews(plan)
	if plan.binanceUSOnly(chStrats) {
		if why := reads.binanceUSFailure(); why != "" {
			fmt.Fprintln(os.Stderr, why)
			exitReport(1)
		}
	}
	reads.waitWithin(priceViewWait, plan.lanes()...)
	book := reads.book()

	summaryWalletBalances, _ := fetchSharedWalletBalances(cfg.Strategies, nil)
	summaryAccountShared := detectSharedWallets(cfg.Strategies)

	closedByStrategy := LoadClosedPositionsByStrategy(sdb, cfg)
	rfr := RiskFreeRateOrDefault(cfg)
	lifetimeStats := loadLifetimeStatsBestEffort(sdb, "[summary]")
	assetGroups, assetKeys := groupByAsset(chStrats)
	if len(assetKeys) <= 1 {
		chAdj, _ := computeSubsetDisplayValue(chStrats, state, book, summaryWalletBalances, summaryAccountShared)
		chSharpe := aggregateSharpe(closedByStrategy, chStrats, state, rfr)
		msgs := FormatCategorySummary(state.CycleCount, 0, 0, 0, chAdj, book, nil, chStrats, state, channelKey, "", cfg.IntervalSeconds, chSharpe, lifetimeStats, cfg.Regime)
		for _, msg := range msgs {
			notifier.SendToChannel(channelKey, channelKey, msg)
			fmt.Println(msg)
		}
	} else {
		for _, asset := range assetKeys {
			assetStrats := assetGroups[asset]
			assetAdj, _ := computeSubsetDisplayValue(assetStrats, state, book, summaryWalletBalances, summaryAccountShared)
			assetSharpe := aggregateSharpe(closedByStrategy, assetStrats, state, rfr)
			msgs := FormatCategorySummary(state.CycleCount, 0, 0, 0, assetAdj, book, nil, assetStrats, state, channelKey, asset, cfg.IntervalSeconds, assetSharpe, lifetimeStats, cfg.Regime)
			for _, msg := range msgs {
				notifier.SendToChannel(channelKey, channelKey, msg)
				fmt.Println(msg)
			}
		}
	}

	fmt.Printf("-summary=%s: posted, exiting.\n", channelKey)
	exitReport(0)
}

func spotSymbol(args []string) string {
	if len(args) >= 2 {
		return args[1]
	}
	return ""
}

func spotCheckScriptArgs(sc StrategyConfig, posCtx PositionCtx, regime *RegimeConfig, atrMethod string) ([]string, error) {
	args := append([]string{}, sc.Args...)
	args = appendOpenCloseArgs(args, sc, posCtx)
	if sc.HTFFilter {
		args = append(args, "--htf-filter")
	}
	args = appendRegimeArgs(args, sc, regime)
	args = appendStrategyRegimeWindowArgs(args, sc, regime)
	args = appendRegimePayloadArg(args, sc, regime)
	args = appendATRMethodArg(args, atrMethod)
	args = appendClosedBarDecisionArgs(args, sc, regime)
	refsArgs, err := buildStrategyRefsArg(sc, "", false)
	if err == nil && len(refsArgs) > 0 {
		args = append(args, refsArgs...)
	}
	args = spotPaperDispatchArgs(sc, args)
	return appendAllowNoEdgeArg(args, sc), err
}

func runSpotCheck(sc StrategyConfig, prices map[string]float64, posCtx PositionCtx, regime *RegimeConfig, atrMethod string, notifier *MultiNotifier, logger *StrategyLogger) (*SpotResult, string, float64, bool) {
	args, err := spotCheckScriptArgs(sc, posCtx, regime, atrMethod)
	if err != nil {
		logger.Warn("Failed to marshal strategy refs: %v", err)
	}
	logger.Running(sc.Script, args)

	result, stderr, err := RunSpotCheck(checkChildPriority(sc), sc.Script, args)
	if err != nil {
		logger.RunningOnFailure(sc.Script, args)
		logger.Error("Script failed: %v", err)
		if stderr != "" {
			logger.Error("stderr: %s", stderr)
		}
		notifyScriptFailure(notifier, sc, scriptFailureCrash, err.Error())
		return nil, "", 0, false
	}
	return finishSpotCheck(sc, prices, regime, notifier, logger, result, stderr, func() { logger.RunningOnFailure(sc.Script, args) })
}

func runSpotDecision(sc StrategyConfig, prices map[string]float64, posCtx PositionCtx, regime *RegimeConfig, atrMethod string, notifier *MultiNotifier, logger *StrategyLogger, feed *marketFeedContext) (*SpotResult, string, float64, bool) {
	if observeStrategyEngine(sc, regime, feed, logger).Engine != strategyEngineGo {
		return runSpotCheck(sc, prices, posCtx, regime, atrMethod, notifier, logger)
	}
	result, notes, err := runSpotEngineCheck(sc, posCtx, regime, atrMethod, feed)
	strategyEngineStatus.checked(sc.ID, err != nil)
	if err != nil {
		result = &SpotResult{Error: engineErrorPrefix + err.Error()}
	}
	return finishSpotCheck(sc, prices, regime, notifier, logger, result, notes, func() {})
}

func finishSpotCheck(sc StrategyConfig, prices map[string]float64, regime *RegimeConfig, notifier *MultiNotifier, logger *StrategyLogger, result *SpotResult, stderr string, onFailure func()) (*SpotResult, string, float64, bool) {
	logger.ScriptStderr(stderr)

	msg := result.Error
	if msg == "" {
		msg = closedBarDecisionContractError(sc, result.StrategyDecisionFields)
	}
	if msg == "" {
		msg = regimeOverrideContractError(sc, regime, result.StrategyDecisionFields)
	}
	if msg == "" {
		msg = htfFilterContractError(sc, result.StrategyDecisionFields, htfFilterContext{})
	}
	if msg != "" {
		onFailure()
		logger.Error("Script returned error: %s", msg)
		notifyScriptFailure(notifier, sc, scriptFailureError, msg)
		return nil, "", 0, false
	}
	observeHTFFilterResult(notifier, sc, result.StrategyDecisionFields)
	clearScriptFailure(notifier, sc)

	signalStr := "HOLD"
	if result.Signal == 1 {
		signalStr = "BUY"
	} else if result.Signal == -1 {
		signalStr = "SELL"
	}
	logger.InfoOrDebug(result.Signal != 0 || result.CloseFraction > 0, "Signal: %s | %s @ $%s", signalStr, result.Symbol, formatSignalPrice(result.Price))

	price := result.Price
	if price <= 0 {
		if p, ok := prices[result.Symbol]; ok {
			price = p
		}
	}

	if price <= 0 {
		logger.Error("No price available for %s", result.Symbol)
		return nil, "", 0, false
	}

	return result, signalStr, price, true
}

func executeSpotResult(sc StrategyConfig, s *StrategyState, db *StateDB, result *SpotResult, signalStr string, price float64, regime *RegimeConfig, cfg *Config, hurst HurstGateDecision, logger *StrategyLogger) (int, string) {
	var exec SignalExecutionResult
	var err error
	withTradeExecReference(s, signalTradeReference(result.Symbol, price, isLiveArgs(sc.Args), false), func() {
		exec, err = ExecuteSpotSignalWithFillFeeSizedDeferredOpen(s, result.Signal, result.Symbol, price, 0, 0, "", result.CloseFraction, hurst.OpenSizeMult(), logger)
	})
	if err != nil {
		logger.Error("Trade execution failed: %v", err)
		return 0, ""
	}
	trades := exec.TradesExecuted
	closedBarStampEntryATR(sc, s, result.Symbol, exec.OpenTrade != nil, result.StrategyDecisionFields, result.Indicators)
	if exec.OpenTrade != nil {
		stampPositionRegimeIfOpened(s, result.Symbol, regimePayloadValue(result.Regime), sc, regime)
	}
	stampDirectionCertifiedAtOpenIfOpened(s, result.Symbol, exec.OpenTrade != nil, sc, regime)
	stampATRMethodAtOpenIfOpened(s, result.Symbol, exec.OpenTrade != nil, sc, cfg)
	stampHurstGateAtOpenIfOpened(s, result.Symbol, exec.OpenTrade != nil, hurst)
	if pos, ok := s.Positions[result.Symbol]; ok {
		recordPositionOpen(s, sc, exec.OpenTrade, pos)
	}
	queueLLMEntryAnalysisIfOpened(sc, s, result.Symbol, trades, exec.OpenTrade, result.Indicators)

	detail := ""
	if trades > 0 {
		detail = fmt.Sprintf("[%s] %s %s @ $%s", sc.ID, signalStr, result.Symbol, formatSignalPrice(price))
	}
	return trades, detail
}

func stampPositionRegimeIfOpened(s *StrategyState, symbol string, payload RegimePayload, sc StrategyConfig, regime *RegimeConfig) {
	stampPositionRegimeFromPayload(s, symbol, payload, sc, regime)
}

func stampEntryATRIfOpened(s *StrategyState, symbol string, indicators map[string]interface{}) {
	if s == nil {
		return
	}
	atr, ok := indicatorFloat(indicators, "atr")
	if !ok || atr <= 0 {
		return
	}
	pos, exists := s.Positions[symbol]
	if !exists || pos == nil || pos.EntryATR != 0 {
		return
	}
	if atr != atr || (pos.AvgCost > 0 && atr > pos.AvgCost*0.5) {
		return
	}
	pos.EntryATR = atr
}

func indicatorsATRValue(indicators map[string]interface{}) float64 {
	atr, ok := indicatorFloat(indicators, "atr")
	if !ok || atr <= 0 {
		return 0
	}
	return atr
}

func indicatorFloat(indicators map[string]interface{}, key string) (float64, bool) {
	if indicators == nil {
		return 0, false
	}
	value, ok := indicators[key]
	if !ok {
		return 0, false
	}
	switch v := value.(type) {
	case float64:
		return v, true
	case float32:
		return float64(v), true
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	case json.Number:
		f, err := v.Float64()
		return f, err == nil
	default:
		return 0, false
	}
}

func optionsCheckScriptArgs(sc StrategyConfig, now time.Time) ([]string, error) {
	args := append([]string{}, sc.Args...)
	if raw, ok := globalRegimeStore.InjectionJSONForStrategy(sc, nil); ok {
		args = append(args, "--regime-payload-json="+raw)
	}
	arg, ok, err := optionCalendarArg(optionsCheckArgsPlatform(sc.Args), optionsConfigUnderlying(sc.Args), now)
	if ok {
		args = append(args, arg)
	}
	return args, err
}

func runOptionsCheck(sc StrategyConfig, posJSON string, notifier *MultiNotifier, logger *StrategyLogger) (*OptionsResult, string, bool) {
	args, err := optionsCheckScriptArgs(sc, tradingNow())
	if err != nil {
		logger.Error("Option calendar context failed: %v", err)
		notifyScriptFailure(notifier, sc, scriptFailureError, err.Error())
		return nil, "", false
	}
	logger.Running(sc.Script, args)

	result, stderr, err := RunOptionsCheckWithStdin(checkChildPriority(sc), sc.Script, args, posJSON)
	if err != nil {
		logger.RunningOnFailure(sc.Script, args)
		logger.Error("Script failed: %v", err)
		if stderr != "" {
			logger.Error("stderr: %s", stderr)
		}
		notifyScriptFailure(notifier, sc, scriptFailureCrash, err.Error())
		return nil, "", false
	}
	return finishOptionsCheck(sc, result, stderr, notifier, logger, func() { logger.RunningOnFailure(sc.Script, args) })
}

func finishOptionsCheck(sc StrategyConfig, result *OptionsResult, stderr string, notifier *MultiNotifier, logger *StrategyLogger, onFailure func()) (*OptionsResult, string, bool) {
	logger.ScriptStderr(stderr)

	if result.Error != "" {
		onFailure()
		logger.Error("Script returned error: %s", result.Error)
		notifyScriptFailure(notifier, sc, scriptFailureError, result.Error)
		return nil, "", false
	}
	if err := optionsResultContractError(sc.Platform, result); err != nil {
		onFailure()
		logger.Error("Script contract failure: %v", err)
		notifyScriptFailure(notifier, sc, scriptFailureError, err.Error())
		return nil, "", false
	}
	if check := checkOptionsStructures(result); len(check.Refusals) > 0 {
		msg := "options structure contract: " + strings.Join(check.Refusals, "; ")
		onFailure()
		logger.Error("Script structure failure: %s", msg)
		notifyScriptFailure(notifier, sc, scriptFailureError, msg)
		result.Actions = check.Actions
	} else {
		clearScriptFailure(notifier, sc)
	}

	signalStr := "HOLD"
	if result.Signal == 1 {
		signalStr = "BULLISH"
	} else if result.Signal == -1 {
		signalStr = "BEARISH"
	}
	rank := formatOptionsIVRank(result)
	if result.VolMetricsError != "" {
		rank += " (" + result.VolMetricsError + ")"
	}
	logger.InfoOrDebug(result.Signal != 0 || len(result.Actions) > 0, "Signal: %s | %s spot=$%s | IV rank=%s | %d actions",
		signalStr, result.Underlying, formatSignalPrice(result.SpotPrice), rank, len(result.Actions))

	return result, signalStr, true
}

func shouldSkipZeroCapital(sc StrategyConfig) bool {
	return sc.CapitalPct > 0 && sc.Capital <= 0 && !sc.sharedWalletModeDeferred
}

func notifyPerStrategyCircuitBreaker(sc StrategyConfig, reason string, portfolioValue float64, notifier *MultiNotifier, portfolioKillSwitchFired bool) {
	notifyPerStrategyCircuitBreakerWithSnapshot(sc, perStrategyCircuitBreakerSnapshot{}, reason, portfolioValue, 0, nil, notifier, portfolioKillSwitchFired)
}

func notifyPerStrategyCircuitBreakerWithSnapshot(sc StrategyConfig, snap perStrategyCircuitBreakerSnapshot, reason string, strategyValue, totalPortfolioValue float64, sdb *StateDB, notifier *MultiNotifier, portfolioKillSwitchFired bool) {
	if notifier == nil || !notifier.HasBackends() || portfolioKillSwitchFired || !isFreshPerStrategyCircuitBreaker(reason) {
		return
	}
	var recent []Trade
	if sdb != nil {
		rows, err := sdb.RecentTradesForStrategy(sc.ID, circuitBreakerAlertMaxRows)
		if err != nil {
			fmt.Printf("[WARN] circuit-breaker recent-trade lookup failed for %s: %v\n", sc.ID, err)
		} else {
			recent = rows
		}
	}
	msg := formatPerStrategyCircuitBreakerBlock(perStrategyCircuitBreakerFormatInput{
		Strategy:            sc,
		Snapshot:            snap,
		Reason:              reason,
		StrategyValue:       strategyValue,
		TotalPortfolioValue: totalPortfolioValue,
		RecentTrades:        recent,
	})
	notifier.SendToAllChannels(msg)
	notifier.SendOwnerDM(msg)
}

func perStrategyCircuitBreakerAlertEnabled(cfg *Config, sc StrategyConfig) bool {
	if portfolioScopeFor(sc) == ScopeLive {
		return true
	}
	return cfg.NotifyPaperCircuitBreakersEnabled()
}

func isFreshPerStrategyCircuitBreaker(reason string) bool {
	if reason == "" || reason == RiskReasonCircuitBreakerActive {
		return false
	}
	return strings.HasPrefix(reason, RiskReasonMaxDrawdownExceeded) ||
		strings.HasPrefix(reason, RiskReasonConsecutiveLosses)
}

func routeCycleTrades(sc StrategyConfig, trades int, detail string, detailLines []string, notifier *MultiNotifier, channelTrades map[string]int, channelTradeDetails map[string][]string) bool {
	if trades <= 0 || (detail == "" && len(detailLines) == 0) {
		return false
	}
	if chKey := notifier.resolveChannelKey(sc.Platform, sc.Type, isLiveArgs(sc.Args), sc.PaperSource); chKey != "" {
		channelTrades[chKey] += trades
		key := chKey + "|" + extractAsset(sc)
		if len(detailLines) > 0 {
			channelTradeDetails[key] = append(channelTradeDetails[key], detailLines...)
		} else {
			channelTradeDetails[key] = append(channelTradeDetails[key], detail)
		}
	}
	return true
}

func sendTradeAlerts(sc StrategyConfig, stratState *StrategyState, trades int, mu *sync.RWMutex, notifier tradeAlertRouter, rc *RegimeConfig) {
	mu.RLock()
	n := len(stratState.TradeHistory)
	if n == 0 || trades <= 0 {
		mu.RUnlock()
		return
	}
	start := n - trades
	if start < 0 {
		start = 0
	}
	newTrades := make([]Trade, trades)
	copy(newTrades, stratState.TradeHistory[start:n])
	mu.RUnlock()
	sendTradeAlertRows(sc, newTrades, notifier, rc)
}

func sendTradeAlertRows(sc StrategyConfig, newTrades []Trade, notifier tradeAlertRouter, rc *RegimeConfig) {
	isLive := isLiveArgs(sc.Args)
	mode := "paper"
	if isLive {
		mode = "live"
	}

	for _, route := range notifier.tradeAlertRoutes(sc.Platform, sc.Type, isLive, sc.PaperSource) {
		for _, t := range newTrades {
			var msg string
			if route.plainText {
				msg = FormatTradeDMPlain(sc, t, mode, rc)
			} else {
				msg = FormatTradeDM(sc, t, mode, rc)
			}
			msg += regimeOverrideTradeAlertSuffix(t)
			if route.dmDest != "" {
				if err := sendTradeDestination(route.notifier, route.dmDest, msg); err != nil {
					fmt.Printf("[notify] DM trade alert failed: %v\n", err)
				}
			}
			if route.channel != "" {
				if err := route.notifier.SendMessage(route.channel, msg); err != nil {
					fmt.Printf("[notify] Channel trade alert failed: %v\n", err)
				}
			}
			if route.liveChan != "" {
				if err := route.notifier.SendMessage(route.liveChan, msg); err != nil {
					fmt.Printf("[notify] Live channel trade alert failed: %v\n", err)
				}
			}
		}
	}
}

func hyperliquidIsLive(args []string) bool {
	return isLiveArgs(args)
}

func hyperliquidSymbol(args []string) string {
	if len(args) >= 2 {
		return args[1]
	}
	return ""
}

func isHLLiveReconcilable(sc StrategyConfig) bool {
	return sc.Platform == "hyperliquid" &&
		(sc.Type == "perps" || sc.Type == "manual") &&
		hyperliquidIsLive(sc.Args)
}

var runHyperliquidCheckFn = RunHyperliquidCheck

var runHyperliquidCheckWithStdinFn = RunHyperliquidCheckWithStdin

func runHyperliquidCheck(sc *StrategyConfig, prices map[string]float64, posCtx PositionCtx, regime *RegimeConfig, atrMethod string, notifier *MultiNotifier, logger *StrategyLogger, batch *hlBatchCycleResults, feed *marketFeedContext) (*HyperliquidResult, string, float64, bool) {
	if why := quoteDispatchRefusal(*sc); why != "" {
		if logger != nil {
			logger.Error("%s", why)
		}
		return nil, "", 0, false
	}
	closeOwner := hlCloseOwnerForCheck(*sc, posCtx)
	sentInvert := hlInvertOpenSignalForCheck(*sc, posCtx, regime)
	sentSide := regimeSideRequestForCheck(*sc, posCtx, regime)
	if closeStrategySuppressedByOnChainProtection(*sc) {
		if closeOwner == "" && posCtx.Quantity > 0 {
			notifyHLOnChainTPUnplaceable(notifier, logger, *sc, hyperliquidSymbol(sc.Args), posCtx.OnChainTPBlocked)
		} else {
			clearHLOnChainTPUnplaceable(sc.ID, hyperliquidSymbol(sc.Args))
		}
	}
	choice := observeStrategyEngine(*sc, regime, feed, logger)
	engine := choice.Engine
	engineMark := 0.0
	if mid := prices[hyperliquidSymbol(sc.Args)]; mid > 0 {
		engineMark = mid
	}
	if outcome, ok := batch.lookup(sc.ID); ok && engine != strategyEngineGo {
		fp, fpErr := hyperliquidBatchSlotFingerprintWithSide(*sc, posCtx, regime, sentSide)
		if fpErr == nil && fp == outcome.Fingerprint && outcome.RegimeSide == sentSide {
			result := outcome.Result
			submitEngineComparison(choice, sc.ID, outcome.shadow, enginePythonCheck{Raw: outcome.raw(sc.ID), Err: outcome.Err, Crashed: outcome.Mode == scriptFailureCrash})
			if result != nil {
				res := *result
				res.StrategyEngine = engine
				if sym := hyperliquidSymbol(sc.Args); sym != "" {
					if mid, ok := prices[sym]; ok && mid > 0 {
						res.Price = mid
					}
				}
				result = &res
			}
			if outcome.Err == "" && result != nil && result.Degraded == "" && feed.covers(*sc) {
				feed.clearDegradedFor(notifier, sc.ID)
			}
			return finishHyperliquidCheckWithSide(sc, prices, posCtx, regime, notifier, logger,
				result, outcome.Stderr, outcome.Err, outcome.Mode, sentInvert, outcome.RegimeSide)
		}
		logger.Warn("Batched check inputs changed since the pre-pass snapshot; running this strategy's own check (#1442)")
	}
	var marketStdin []byte
	var market *marketPayload
	if feed.covers(*sc) {
		entry, _ := feed.entryFor(sc.ID)
		degradedReason := ""
		degradedKey := entry.Signal
		if hold := feed.holdFor(*sc); hold.Held && !hold.EntryOnly {
			degradedReason, degradedKey = hold.Reason, hold.Key
		} else if sym := hyperliquidSymbol(sc.Args); feed.sharedMarkMissing(prices, sym) {
			degradedReason = fmt.Sprintf("no verified mark for %s: the sealed mid is older than %s and the REST mark fallback returned none", sym, feedMidStaleAfter)
		} else if payload, err := feed.singleCheckMarket(*sc, engine == strategyEngineGo); err != nil {
			degradedReason = err.Error()
		} else if engine != strategyEngineGo {
			market = payload
			if marketStdin, err = marketStdinJSON(payload); err != nil {
				degradedReason = err.Error()
			}
		}
		if degradedReason != "" {
			skipEngineComparison(choice, sc.ID, engineOutcomeDegraded)
			logger.Warn("Market feed: %s - this evaluation is degraded, so no candle-derived signal runs; verified protection continues (#1524)", degradedReason)
			notifyMarketFeedDegraded(notifier, degradedKey, feed.snapshotID(), degradedReason)
			price := degradedFeedPrice(feed, prices, hyperliquidSymbol(sc.Args))
			if price <= 0 {
				logger.Error("Market feed: no verified mark for %s while the sealed snapshot is degraded - skipping this strategy this cycle", hyperliquidSymbol(sc.Args))
				return nil, "", 0, false
			}
			result := degradedHyperliquidResult(*sc, hyperliquidSymbol(sc.Args), hyperliquidModeFromArgs(sc.Args), degradedReason, price)
			return finishHyperliquidCheckWithSide(sc, prices, posCtx, regime, notifier, logger, result, "", "", scriptFailureError, sentInvert, sentSide)
		}
		feed.clearDegradedFor(notifier, sc.ID)
	}
	if engine == strategyEngineGo {
		var lot hlLotLookup
		if hyperliquidIsLive(sc.Args) {
			lot = feed.lotReading(hyperliquidSymbol(sc.Args))
			observeStrategyEngineLot(*sc, lot, logger)
		}
		result, notes, err := runStrategyEngineCheck(*sc, posCtx, regime, atrMethod, engineMark, sentSide, feed, lot)
		strategyEngineStatus.checked(sc.ID, err != nil)
		errMsg := ""
		if err != nil {
			errMsg, result = engineErrorPrefix+err.Error(), nil
		} else if result != nil {
			result.StrategyEngine = engine
		}
		return finishHyperliquidCheckWithSide(sc, prices, posCtx, regime, notifier, logger, result, notes, errMsg, scriptFailureError, sentInvert, sentSide)
	}
	args := append([]string{}, sc.Args...)
	args = appendOpenCloseArgs(args, *sc, posCtx)
	if sc.HTFFilter {
		args = append(args, "--htf-filter")
	}
	args = appendRegimeArgs(args, *sc, regime)
	args = appendStrategyRegimeWindowArgs(args, *sc, regime)
	args = appendRegimePayloadArg(args, *sc, regime)
	args = appendATRMethodArg(args, atrMethod)
	args = appendClosedBarDecisionArgs(args, *sc, regime)
	withRule, ruleErr := appendRestingTPRuleArg(args, posCtx)
	if ruleErr != nil {
		logger.Error("Resting take-profit rule request could not be encoded: %v - skipping this strategy this cycle (#1727)", ruleErr)
		skipEngineComparison(choice, sc.ID, engineOutcomePythonFailed)
		return nil, "", 0, false
	}
	args = withRule
	withStopATR, stopATRErr := appendStopATRArg(args, posCtx)
	if stopATRErr != nil {
		logger.Error("live_atr_stop observation request could not be encoded: %v - the check runs without it and the ATR update holds (#2216)", stopATRErr)
	} else {
		args = withStopATR
	}
	if refsArgs, err := buildStrategyRefsArgWithSide(*sc, closeOwner, sentInvert, sentSide.sentSide()); err != nil {
		if sc.RegimeSide {
			logger.Error("Strategy refs with the regime_side request could not be encoded: %v - skipping this strategy this cycle", err)
			skipEngineComparison(choice, sc.ID, engineOutcomePythonFailed)
			return nil, "", 0, false
		}
		logger.Warn("Failed to marshal strategy refs: %v", err)
	} else if len(refsArgs) > 0 {
		args = append(args, refsArgs...)
	}
	if sym := hyperliquidSymbol(sc.Args); sym != "" {
		if mid, ok := prices[sym]; ok && mid > 0 {
			args = append(args, fmt.Sprintf("--mark-price=%g", mid))
		}
	}
	args = appendAllowNoEdgeArg(args, *sc)
	if marketStdin != nil {
		args = append(args, marketStdinFlag)
	}
	var shadow *engineCheckCapture
	if choice.Compare {
		shadow = captureEngineCheck(*sc, posCtx, regime, atrMethod, engineMark, sentSide, feed, market)
	}
	logger.Running(sc.Script, args)

	var result *HyperliquidResult
	var stderr string
	var err error
	if marketStdin != nil && feed != nil && feed.StdinRun != nil {
		result, stderr, err = runHyperliquidCheckStdout(feed.StdinRun(sc.Script, args, marketStdin))
	} else if marketStdin != nil {
		result, stderr, err = runHyperliquidCheckWithStdinFn(checkChildPriority(*sc), sc.Script, args, marketStdin)
	} else {
		result, stderr, err = runHyperliquidCheckFn(checkChildPriority(*sc), sc.Script, args)
	}
	errMsg, mode := "", scriptFailureCrash
	switch {
	case err != nil:
		errMsg, result = err.Error(), nil
	case result.Error != "":
		errMsg, mode, result = result.Error, scriptFailureError, nil
	default:
		result.StrategyEngine = engine
	}
	python := enginePythonCheck{Err: errMsg, Crashed: errMsg != "" && mode == scriptFailureCrash}
	if result != nil {
		python.Raw = result.raw
	}
	submitEngineComparison(choice, sc.ID, shadow, python)
	if errMsg != "" {
		logger.RunningOnFailure(sc.Script, args)
	}
	return finishHyperliquidCheckWithSide(sc, prices, posCtx, regime, notifier, logger, result, stderr, errMsg, mode, sentInvert, sentSide)
}

func finishHyperliquidCheck(sc *StrategyConfig, prices map[string]float64, posCtx PositionCtx, regime *RegimeConfig, notifier *MultiNotifier, logger *StrategyLogger, result *HyperliquidResult, stderr, errMsg string, mode scriptFailureMode, sentInvert bool) (*HyperliquidResult, string, float64, bool) {
	return finishHyperliquidCheckWithSide(sc, prices, posCtx, regime, notifier, logger, result, stderr, errMsg, mode, sentInvert, regimeSideResolution{})
}

func finishHyperliquidCheckWithSide(sc *StrategyConfig, prices map[string]float64, posCtx PositionCtx, regime *RegimeConfig, notifier *MultiNotifier, logger *StrategyLogger, result *HyperliquidResult, stderr, errMsg string, mode scriptFailureMode, sentInvert bool, sentSide regimeSideResolution) (*HyperliquidResult, string, float64, bool) {
	if result != nil && errMsg == "" && result.Degraded == "" {
		if want := hlCloseOwnerForCheck(*sc, posCtx); want != "" && result.CloseOwner != want {
			errMsg = fmt.Sprintf("close-owner contract mismatch: sent close_owner=%q but the check returned close_owner=%q; holding this signal because the check script may have evaluated a close the on-chain take-profit owns (redeploy with scripts/update.sh so Go and Python match)", want, result.CloseOwner)
			mode = scriptFailureError
			result = nil
		} else if result.OpenSignalInverted != sentInvert {
			errMsg = fmt.Sprintf("open-signal-inverted contract mismatch: sent invert_open_signal=%t but the check returned open_signal_inverted=%t; holding this signal because the check script may have inverted a side Go did not ask for (redeploy with scripts/update.sh so Go and Python match)", sentInvert, result.OpenSignalInverted)
			mode = scriptFailureError
			result = nil
		} else if msg := closedBarDecisionContractError(*sc, result.StrategyDecisionFields); msg != "" {
			errMsg = msg
			mode = scriptFailureError
			result = nil
		} else if msg := regimeOverrideContractError(*sc, regime, result.StrategyDecisionFields); msg != "" {
			errMsg = msg
			mode = scriptFailureError
			result = nil
		} else if msg := restingTPRuleContractError(posCtx.RestingTP, posCtx.Side, result.StrategyDecisionFields); msg != "" {
			errMsg = msg
			mode = scriptFailureError
			result = nil
		} else if msg := htfFilterContractError(*sc, result.StrategyDecisionFields, htfFilterContext{}); msg != "" {
			errMsg = msg
			mode = scriptFailureError
			result = nil
		} else if msg := regimeSideContractError(*sc, sentSide, result.StrategyDecisionFields); msg != "" {
			errMsg = msg
			mode = scriptFailureError
			result = nil
		}
	}
	if errMsg != "" {
		switch {
		case mode == scriptFailureCrash:
			logger.Error("Script failed: %v", errMsg)
			if stderr != "" {
				logger.Error("stderr: %s", stderr)
			}
			notifyScriptFailure(notifier, *sc, scriptFailureCrash, errMsg)
		default:
			if stderr != "" {
				logger.Info("stderr: %s", stderr)
			}
			logger.Error("Script returned error: %s", errMsg)
			notifyScriptFailure(notifier, *sc, scriptFailureError, errMsg)
		}
		return nil, "", 0, false
	}
	logger.ScriptStderr(stderr)
	if result.Degraded == "" {
		observeHTFFilterResult(notifier, *sc, result.StrategyDecisionFields)
		clearScriptFailure(notifier, *sc)
		logRestingTPRule(*sc, posCtx, result.StrategyDecisionFields, logger)
	}
	overrides := applyCheckDirectionalOverrides(sc, regimeOverrideEffectivePayload(*sc, regimePayloadValue(result.Regime), regime), posCtx, regime)
	if overrides.PolicyApplied {
		regimeKey := effectiveRegimeForPolicy(overrides.CurrentLabel, posCtx.DirectionalRegime, posCtx.Quantity)
		logger.InfoOnChange("directional-policy", fmt.Sprintf("%s|%s|%t", regimeKey, overrides.PolicyEntry.Direction, overrides.PolicyEntry.InvertSignal),
			"Regime directional policy: regime=%s -> direction=%q invert_signal=%t",
			regimeKey, overrides.PolicyEntry.Direction, overrides.PolicyEntry.InvertSignal)
		if overrides.LegacyFallback {
			if _, loaded := regimeDirectionalLegacyWarned.LoadOrStore(sc.ID, struct{}{}); !loaded {
				logger.Warn("Regime directional policy: open position has no stamped regime (legacy pre-#741); resolving against current regime=%q. Hold-on-transition not guaranteed for this position; self-heals on next entry.", regimeKey)
			}
		}
	}
	if overrides.DivergenceConfigured {
		divResult := overrides.Divergence
		result.Divergence = divResult
		if divResult.IsActive() && posCtx.Quantity <= 0 {
			logger.InfoOnChange("divergence", "override|"+divResult.ShortLabel+"|"+divResult.MediumLabel+"|"+divResult.OverrideDir,
				"Regime divergence override: short=%s medium=%s -> direction=%q (was policy-resolved)",
				divResult.ShortLabel, divResult.MediumLabel, divResult.OverrideDir)
		} else if divResult.Kind == DivergenceHard {
			logger.InfoOnChange("divergence", "hard|"+divResult.ShortLabel+"|"+divResult.MediumLabel,
				"Regime divergence: hard divergence short=%s medium=%s (position open, holding direction)",
				divResult.ShortLabel, divResult.MediumLabel)
		} else if divResult.Kind == DivergenceSoft {
			logger.InfoOnChange("divergence", "soft|"+divResult.ShortLabel+"|"+divResult.MediumLabel,
				"Regime divergence: soft divergence short=%s medium=%s (no override)",
				divResult.ShortLabel, divResult.MediumLabel)
		} else {
			logger.Changed("divergence", "none")
		}
	}
	result.RegimeSide = sentSide
	if sentSide.Enabled && result.Degraded == "" {
		recomputed := resolveRegimeSide(*sc, posCtx.Quantity, regimeOverrideEffectivePayload(*sc, regimePayloadValue(result.Regime), regime), regime, currentRegimeSideEvidence(), time.Now().UTC())
		if posCtx.Quantity <= 0 && recomputed.Side != sentSide.Side {
			if result.Signal != 0 {
				logger.Warn("Regime side: the check returned regime evidence that selects %q (%s) but %q was sent; holding the entry this cycle", recomputed.Side, recomputed.HoldReason, sentSide.Side)
			}
			result.Signal = 0
		}
		if sentSide.Side == regimeSideNone && sentSide.HoldReason != "" {
			logger.InfoOnChange("regime-side", sentSide.HoldReason, "Regime side: entries held — %s", sentSide.HoldReason)
		} else {
			logger.InfoOnChange("regime-side", sentSide.Window+"|"+sentSide.Label+"|"+sentSide.Side, "Regime side: window %s label %s -> %s (%s)", sentSide.Window, sentSide.Label, sentSide.Side, sentSide.Evidence)
		}
	}
	if effective := sc.Type != "manual" && sc.InvertSignal; effective != sentInvert {
		logger.Warn("invert_open_signal changed between the check and this result (sent %t, effective %t); holding this signal for one cycle", sentInvert, effective)
		result.Signal = 0
		result.CloseFraction = 0
	}

	signalStr := signalLabel(result.Signal)
	logger.InfoOrDebug(result.Signal != 0 || result.CloseFraction > 0, "Signal: %s | %s @ $%s [%s]", signalStr, result.Symbol, formatSignalPrice(result.Price), result.Mode)
	if result.CloseGate != "" {
		logger.Info("Venue close gate for %s: partial close rewritten to noop (%s); no order this cycle", result.Symbol, result.CloseGate)
	}

	price := result.Price
	if price <= 0 {
		if p, ok := prices[result.Symbol]; ok {
			price = p
		}
	}
	if price <= 0 {
		logger.Error("No price available for %s", result.Symbol)
		return nil, "", 0, false
	}
	return result, signalStr, price, true
}

func formatSignalPrice(v float64) string {
	if v > 0 && v < 1 {
		return fmt.Sprintf("%.6g", v)
	}
	return fmt.Sprintf("%.2f", v)
}

func signalLabel(signal int) string {
	switch signal {
	case 1:
		return "BUY"
	case -1:
		return "SELL"
	default:
		return "HOLD"
	}
}

func shouldCloseFullPosition(closeFraction float64, symbol string, hlLiveAll []StrategyConfig) bool {
	if closeFraction != 1.0 {
		return false
	}
	return len(hlLiveStrategiesForCoin(symbol, hlLiveAll)) <= 1
}

func runHyperliquidExecuteOrder(sc StrategyConfig, result *HyperliquidResult, price, cash float64, poolBalanceKnown bool, posQty float64, posSide string, avgCost, posLeverage float64, existingStopLossOID int64, existingTPOIDs []int64, hlLiveAll []StrategyConfig, walletSnapshot hlExecuteSnapshot, closeCtx hlCloseContext, hurst HurstGateDecision, notifier *MultiNotifier, logger *StrategyLogger) (*HyperliquidExecuteResult, bool) {
	if applyRegimeReadinessHold(result.RegimeReadinessHold, &result.Signal, &result.CloseFraction, posQty, posSide, PerpsAllowsLong(sc), PerpsAllowsShort(sc), logger) {
		return nil, false
	}
	if why := quoteDispatchRefusal(sc); why != "" {
		logger.Error("%s", why)
		return nil, false
	}
	if result.Signal == 0 {
		logger.Info("Skipping live order for %s: no signal", result.Symbol)
		return nil, false
	}
	directionEnum := EffectiveDirection(sc)
	if reason := PerpsOrderSkipReason(result.Signal, posSide, directionEnum); reason != "" {
		logger.Info("Skipping live order for %s: %s", result.Symbol, reason)
		return nil, false
	}
	isBuy := result.Signal == 1
	sizing := withEntrySizeMult(withSharedWalletPoolSizing(
		sc,
		PerpsSizingFor(sc, price, indicatorsATRValue(result.Indicators)),
		posQty,
		price,
		avgCost,
		posLeverage,
		poolBalanceKnown,
	), hurst.OpenSizeMult())
	size, orderKind, ok, reason := perpsLiveOrderSizeKind(result.Signal, price, cash, posQty, avgCost, sizing, posSide, directionEnum, result.CloseFraction)
	if !ok {
		logger.Info("%s for %s", reason, result.Symbol)
		return nil, false
	}

	side := "buy"
	if !isBuy {
		side = "sell"
	}

	pureClose := perpsCloseActionSuppressesNewSL(result.Signal, posSide, PerpsAllowsLong(sc), PerpsAllowsShort(sc), result.CloseFraction)
	partialClose := result.CloseFraction > 0 && result.CloseFraction < 1
	flipping := EffectiveDirection(sc) == DirectionBoth && posQty > 0 && result.CloseFraction == 0 && ((result.Signal == 1 && posSide == "short") || (result.Signal == -1 && posSide == "long"))
	var cancelOID int64
	if existingStopLossOID > 0 && posQty > 0 && !partialClose {
		cancelOID = existingStopLossOID
	}
	var extraCancelOIDs []int64
	if posQty > 0 && !partialClose {
		extraCancelOIDs = append(extraCancelOIDs, existingTPOIDs...)
	}
	var slPct float64
	if !pureClose && !partialClose {
		slPct = EffectiveStopLossPct(sc)
	}
	var prevPosQty float64
	if flipping {
		prevPosQty = posQty
	}

	marginMode := ""
	leverageForOpen := 0.0
	if posQty == 0 && sc.Platform == "hyperliquid" && sc.Type == "perps" && sc.MarginMode != "" {
		marginMode = sc.MarginMode
		leverageForOpen = EffectiveExchangeLeverage(sc)
		if leverageForOpen <= 0 {
			leverageForOpen = 1
		}
	}

	closeFullPosition := shouldCloseFullPosition(result.CloseFraction, result.Symbol, hlLiveAll)
	if result.ForceFullClose && result.CloseFraction == 1.0 {
		closeFullPosition = true
	}
	direction := directionOpen
	if side == "sell" {
		direction = directionClose
	}
	closeMode := hlCloseModeNone
	if closeFullPosition {
		closeMode = hlCloseModeWhole
		result.SizedClosePreSend = hlCloseViewOf(closeCtx.OnChain, result.Symbol, hlCloseViewCycleStart)
		logger.Info("Final-tier full close %s (close_fraction=1.0) — using market_close(sz=None)", result.Symbol)
	} else if orderKind == perpsLiveOrderClose {
		plan := resolveHLCloseOrder(result.Symbol, posSide, posQty, size, closeCtx)
		switch plan.Action {
		case hlCloseSkip:
			logger.Error("CRITICAL: sized close %s not sent: %s", result.Symbol, plan.Reason)
			notifyLiveExecFailure(notifier, sc, direction, result.Symbol, "sized close not sent: "+plan.Reason)
			return nil, false
		case hlCloseDefer:
			logger.Warn("Sized close %s deferred to the next cycle: %s", result.Symbol, plan.Reason)
			return nil, false
		}
		if plan.Capped {
			logger.Warn("Sized close %s capped from %.6f to %.6f by the on-chain position: %s", result.Symbol, size, plan.Size, plan.Reason)
		}
		size = plan.Size
		closeMode = plan.Mode
		result.SizedClosePreSend = plan.PreSend
		logger.Info("Sized close %s sent as %s: %s", result.Symbol, closeMode, plan.Reason)
	}

	if slPct > 0 || cancelOID > 0 || prevPosQty > 0 || marginMode != "" {
		logger.Info("Placing live %s %s size=%.6f (sl_pct=%.2f cancel_oid=%d prev_pos_qty=%.6f margin_mode=%q leverage=%g)",
			side, result.Symbol, size, slPct, cancelOID, prevPosQty, marginMode, leverageForOpen)
	} else {
		logger.Info("Placing live %s %s size=%.6f", side, result.Symbol, size)
	}
	execAuth := hlStrategyWriteAuth(sc, result.Symbol, hlWriteExecute)
	if err := execAuth.check(hlWriteExecute, result.Symbol, 0); err != nil {
		refusedDirection := directionOpen
		if posQty > 0 && ((posSide == "long" && side == "sell") || (posSide == "short" && side == "buy")) {
			refusedDirection = directionClose
		}
		logger.Error("CRITICAL: live %s %s not sent: %v", side, result.Symbol, err)
		notifyLiveExecFailure(notifier, sc, refusedDirection, result.Symbol, err.Error())
		return nil, false
	}
	if result.EntrySubmitGate != nil {
		tags, gateErr := result.EntrySubmitGate(side, size, slPct)
		if gateErr != nil {
			logger.Error("Live entry %s not sent: the durable submission record failed: %v (#1769)", result.Symbol, gateErr)
			return nil, false
		}
		walletSnapshot.Entry = tags
	}
	kind, entryKind := hlIntentSignal, entryIncreaseOpen.String()
	switch {
	case closeMode != hlCloseModeNone:
		kind = hlIntentClose
	case flipping:
		entryKind = hlRecoveredFlipKind
	}
	execAuth = result.SendRecord.attach(execAuth, sc.ID, kind, hlSendRequest{BookQty: posQty, Entry: entryIntentRequest{Kind: entryKind, Signal: result.Signal, PrevPosQty: posQty, PrevPosSide: posSide, PrevAvgCost: avgCost, Price: price, EntryATR: indicatorsATRValue(result.Indicators)}})
	result.LiveOrderSubmitted = true
	result.LiveOrderCancelRequested = cancelOID > 0 || len(extraCancelOIDs) > 0
	execResult, stderr, err := runHyperliquidExecuteFn(execAuth, sc.Script, result.Symbol, side, size, slPct, cancelOID, prevPosQty, marginMode, leverageForOpen, closeMode, walletSnapshot, extraCancelOIDs...)
	if stderr != "" {
		logger.Info("execute stderr: %s", stderr)
	}
	execResult, err = confirmHyperliquidExecuteFill(execResult, err)
	if err != nil {
		logger.Error("Live execute failed: %v", err)
		if result.ForceFullClose && closeFullPosition && isHLMinOrderValueRejection(err.Error()) {
			remainderUSD := posQty * price
			result.SharedCloseStrandedUSD = remainderUSD
			logger.Error("Escalated whole-position close %s was rejected below the venue minimum ($%.2f) — holding the close and alerting once", result.Symbol, remainderUSD)
			notifySharedCloseStranded(notifier, sc, result.Symbol, remainderUSD, fmt.Sprintf("Every peer is flat, but the venue also rejected the whole-position reduce-only close (%s).", err.Error()), hlSharedCloseHoldVenueReject)
			return execResult, false
		}
		if result.ForceFullClose && closeFullPosition {
			result.SharedCloseEscalateFailedUSD = posQty * price
			result.SharedCloseEscalateFailureError = err.Error()
		}
		notifyLiveExecFailure(notifier, sc, direction, result.Symbol, err.Error())
		return execResult, false
	}
	clearLiveExecThrottle(sc, direction, result.Symbol)
	if execResult.CancelStopLossError != "" {
		logger.Warn("SL cancel failed (non-fatal): %s", execResult.CancelStopLossError)
	}
	if (closeMode == hlCloseModeReduceOnly || closeMode == hlCloseModeCross) && !partialClose {
		if bookedQty, _, bookedFull := manualCloseFillAttribution(posQty, execResult.Execution.Fill); !bookedFull {
			result.SizedCloseBookFraction = bookedQty / posQty
			result.SizedCloseBookedQty = bookedQty
			result.SizedCloseCanceledOIDs = hyperliquidExecuteSucceededCancelOIDs(execResult, append([]int64{cancelOID}, extraCancelOIDs...))
			logger.Error("CRITICAL: sized close %s filled %.6f of the %.6f book (sent %.6f); booking the filled quantity and keeping the %.6f remainder on the book", result.Symbol, bookedQty, posQty, size, posQty-bookedQty)
		}
	}
	if execResult.StopLossError != "" {
		if isHLOpenOrderCapRejection(execResult.StopLossError) {
			logger.Error("CRITICAL: HL open-order-cap rejected SL placement for %s — position is unprotected: %s",
				result.Symbol, execResult.StopLossError)
			if notifier != nil && notifier.HasBackends() {
				msg := fmt.Sprintf("**HL OPEN-ORDER CAP HIT** [%s] %s position is UNPROTECTED — SL placement rejected: %s",
					sc.ID, result.Symbol, execResult.StopLossError)
				notifier.SendToAllChannels(msg)
				notifier.SendOwnerDM(msg)
			}
		} else {
			logger.Warn("SL placement failed (non-fatal): %s", execResult.StopLossError)
		}
	}
	if execResult.StopLossFilledImmediately {
		logger.Warn("SL trigger filled at submit (price was already through the level) for %s — position is flat on-chain", result.Symbol)
	}
	return execResult, true
}

func isHLOpenOrderCapRejection(errStr string) bool {
	lower := strings.ToLower(errStr)
	hasCapVerb := strings.Contains(lower, "too many") || strings.Contains(lower, "rate limit") || strings.Contains(lower, "max") || strings.Contains(lower, "limit") || strings.Contains(lower, "exceed")
	if !hasCapVerb {
		return false
	}
	return strings.Contains(lower, "trigger order") || strings.Contains(lower, "open order") || strings.Contains(lower, "open orders")
}

func executeHyperliquidResult(sc StrategyConfig, s *StrategyState, result *HyperliquidResult, execResult *HyperliquidExecuteResult, signalStr string, price float64, regime *RegimeConfig, cfg *Config, hurst HurstGateDecision, logger *StrategyLogger) (int, string) {
	trades, detail, openTrade, _ := executeHyperliquidResultDeferredOpen(sc, s, result, execResult, signalStr, price, regime, cfg, hurst, logger)
	if openTrade != nil {
		var pos *Position
		if p, ok := s.Positions[result.Symbol]; ok {
			pos = p
		}
		recordPositionOpen(s, sc, openTrade, pos)
	}
	return trades, detail
}

func paperTierFillPrice(sc StrategyConfig, result *HyperliquidResult, execResult *HyperliquidExecuteResult) float64 {
	if execResult != nil || result == nil || sc.Platform != "hyperliquid" || hyperliquidIsLive(sc.Args) {
		return 0
	}
	if result.ForceFullClose || result.CloseFraction <= 0 || result.Signal == 0 {
		return 0
	}
	px := result.CloseTierFillPrice
	if math.IsNaN(px) || math.IsInf(px, 0) || px <= 0 {
		return 0
	}
	return px
}

func paperTierFillQty(pos *Position, closeFraction float64) float64 {
	if pos == nil || pos.Quantity <= 0 || closeFraction <= 0 {
		return 0
	}
	if closeFraction >= 1 {
		return pos.Quantity
	}
	return pos.Quantity * closeFraction
}

func executeHyperliquidResultDeferredOpen(sc StrategyConfig, s *StrategyState, result *HyperliquidResult, execResult *HyperliquidExecuteResult, signalStr string, price float64, regime *RegimeConfig, cfg *Config, hurst HurstGateDecision, logger *StrategyLogger) (int, string, *Trade, *RatchetTriggerAlert) {
	if execResult != nil {
		if _, err := confirmHyperliquidExecuteFill(execResult, nil); err != nil {
			return 0, "", nil, nil
		}
	}
	fillPrice := price
	var fillQty float64
	if execResult != nil && execResult.Execution != nil && execResult.Execution.Fill != nil && execResult.Execution.Fill.AvgPx > 0 {
		fillPrice = execResult.Execution.Fill.AvgPx
		fillQty = execResult.Execution.Fill.TotalSz
		logger.Info("Live fill at $%.2f qty=%.6f (mid was $%.2f)", fillPrice, fillQty, price)
	}

	sizing := withEntrySizeMult(PerpsSizingFor(sc, fillPrice, indicatorsATRValue(result.Indicators)), hurst.OpenSizeMult())

	var fillOID string
	var fillFee float64
	if execResult != nil && execResult.Execution != nil && execResult.Execution.Fill != nil {
		fill := execResult.Execution.Fill
		if fill.OID != 0 {
			fillOID = fmt.Sprintf("%d", fill.OID)
		}
		fillFee = fill.Fee
	}

	bookCloseFraction := result.CloseFraction
	if result.SizedCloseBookFraction > 0 && result.SizedCloseBookFraction < 1 {
		bookCloseFraction = result.SizedCloseBookFraction
	}
	preCloseQty, preCloseInit := 0.0, 0.0
	if prePos := s.Positions[result.Symbol]; prePos != nil {
		preCloseQty = prePos.Quantity
		preCloseInit = prePos.InitialQuantity
	}
	bookPrice := fillPrice
	execRef := signalTradeReference(result.Symbol, price, hyperliquidIsLive(sc.Args), execResult != nil && fillQty > 0)
	if tierPx := paperTierFillPrice(sc, result, execResult); tierPx > 0 {
		if qty := paperTierFillQty(s.Positions[result.Symbol], result.CloseFraction); qty > 0 {
			bookPrice = tierPx
			fillQty = qty
			execRef = &tradeExecReference{Symbol: result.Symbol, Price: tierPx, Source: tradeReferencePaperTier}
			logger.Info("Paper take-profit tier fill at tier price $%.4f qty=%.6f (mid was $%.4f)%s", tierPx, qty, price, restingTPFillLogSuffix(result))
		}
	}

	lotPolicy := newHLPaperLotPolicy(sc, result.Symbol, price, execResult != nil)
	var exec SignalExecutionResult
	var err error
	withTradeExecReference(s, execRef, func() {
		exec, err = executePerpsSignalWithLotPolicyDeferredOpen(s, result.Signal, result.Symbol, bookPrice, sizing, fillQty, fillOID, fillFee, EffectiveDirection(sc), bookCloseFraction, logger, lotPolicy)
	})
	if err != nil {
		logger.Error("Trade execution failed: %v", err)
		return 0, "", nil, nil
	}
	trades := exec.TradesExecuted
	if trades == 0 && exec.HoldReason != "" {
		if preCloseQty > 0 {
			result.PaperPartialCloseHold = exec.HoldReason
		}
		return 0, "", nil, nil
	}
	if trades > 0 && paperSignalCloseOwnsUnifiedTier(sc, result) {
		if pos := s.Positions[result.Symbol]; pos != nil && pos.Quantity > 0 && preCloseQty > pos.Quantity+1e-9 {
			recordPaperUnifiedTPConsumptionAtLot(sc, pos, preCloseQty, preCloseInit, lotPolicy.bookedLot())
		}
	}
	if trades > 0 && len(result.SizedCloseCanceledOIDs) > 0 {
		if pos, ok := s.Positions[result.Symbol]; ok && pos != nil {
			clearHyperliquidProtectionOIDsMatching(pos, result.SizedCloseCanceledOIDs)
		}
	}
	openTrade := exec.OpenTrade
	if openTrade != nil {
		openTrade.RegimeSideNote = formatRegimeSideNote(result.RegimeSide)
	}
	closedBarStampEntryATR(sc, s, result.Symbol, openTrade != nil, result.StrategyDecisionFields, result.Indicators)
	if exec.OpenTrade != nil {
		stampPositionRegimeIfOpened(s, result.Symbol, regimePayloadValue(result.Regime), sc, regime)
	}
	stampDirectionCertifiedAtOpenIfOpened(s, result.Symbol, openTrade != nil, sc, regime)
	stampATRMethodAtOpenIfOpened(s, result.Symbol, openTrade != nil, sc, cfg)
	stampHurstGateAtOpenIfOpened(s, result.Symbol, openTrade != nil, hurst)
	if pos, ok := s.Positions[result.Symbol]; ok {
		stampPositionProtectionSnapshot(pos, sc)
	}
	var ratchetAlert *RatchetTriggerAlert
	if trades > 0 {
		if pos, ok := s.Positions[result.Symbol]; ok {
			_, ratchetAlert = applyTrailingTPRatchetToPosition(sc, pos, result.Symbol, price, logger)
		}
	}
	if trades > 0 && fillOID != "" {
		logger.Info("Exchange order ID: %s", fillOID)
	}
	if trades > 0 {
		if pos, ok := s.Positions[result.Symbol]; ok && effectiveTrailingStopPct(sc, pos) > 0 {
			pos.StopLossHighWaterPx = fillPrice
		}
	}

	if trades > 0 && openTrade != nil && execResult == nil && !hyperliquidIsLive(sc.Args) {
		if breach, stopPx, stopReason := armPaperStopLossAtOpen(sc, s, result.Symbol, price, logger); breach {
			var pos *Position
			if p, ok := s.Positions[result.Symbol]; ok {
				pos = p
			}
			if pos != nil {
				stopPx = paperStopBookPx(pos.Side, stopPx)
			}
			if recordPositionOpen(s, sc, openTrade, pos) {
				openTrade = nil
			}
			if recordPerpsStopLossClose(s, result.Symbol, stopPx, stopReason, logger) {
				trades++
			}
		}
	}

	if trades > 0 && execResult != nil && execResult.Execution != nil && execResult.Execution.Fill != nil {
		if slOID := execResult.Execution.Fill.StopLossOID; slOID > 0 {
			if pos, ok := s.Positions[result.Symbol]; ok {
				pos.StopLossOID = slOID
				pos.StopLossTriggerPx = execResult.Execution.Fill.StopLossTriggerPx
				logger.Info("SL trigger placed oid=%d @ $%.4f", slOID, execResult.Execution.Fill.StopLossTriggerPx)
			}
		}
	}

	if trades > 0 && execResult != nil && execResult.StopLossFilledImmediately &&
		execResult.Execution != nil && execResult.Execution.Fill != nil {
		var pos *Position
		if p, ok := s.Positions[result.Symbol]; ok {
			pos = p
		}
		if recordPositionOpen(s, sc, openTrade, pos) {
			openTrade = nil
		}
		triggerPx := execResult.Execution.Fill.StopLossTriggerPx
		if recordPerpsStopLossClose(s, result.Symbol, triggerPx, "stop_loss_immediate", logger) {
			trades++
		}
	}

	queueLLMEntryAnalysisIfOpened(sc, s, result.Symbol, trades, openTrade, result.Indicators)

	detail := ""
	if trades > 0 {
		prefix := ""
		if execResult != nil {
			prefix = "LIVE "
		}
		detail = fmt.Sprintf("[%s] %s%s %s @ $%.2f", sc.ID, prefix, signalStr, result.Symbol, bookPrice)
	}
	if execResult == nil {
		var pos *Position
		if p, ok := s.Positions[result.Symbol]; ok {
			pos = p
		}
		if recordPositionOpen(s, sc, openTrade, pos) {
			openTrade = nil
		}
	}
	return trades, detail, openTrade, ratchetAlert
}

func topstepIsLive(args []string) bool {
	return isLiveArgs(args)
}

func topstepSymbol(args []string) string {
	if len(args) >= 2 {
		return args[1]
	}
	return ""
}

func runTopStepCheck(sc StrategyConfig, prices map[string]float64, posCtx PositionCtx, regime *RegimeConfig, atrMethod string, notifier *MultiNotifier, logger *StrategyLogger) (*TopStepResult, string, float64, bool) {
	args := append([]string{}, sc.Args...)
	args = appendOpenCloseArgs(args, sc, posCtx)
	if sc.HTFFilter {
		args = append(args, "--htf-filter")
	}
	args = appendRegimeArgs(args, sc, regime)
	args = appendStrategyRegimeWindowArgs(args, sc, regime)
	args = appendRegimePayloadArg(args, sc, regime)
	args = appendATRMethodArg(args, atrMethod)
	args = appendClosedBarDecisionArgs(args, sc, regime)
	if refsArgs, err := buildStrategyRefsArg(sc, "", false); err != nil {
		logger.Warn("Failed to marshal strategy refs: %v", err)
	} else if len(refsArgs) > 0 {
		args = append(args, refsArgs...)
	}
	args = appendAllowNoEdgeArg(args, sc)
	logger.Running(sc.Script, args)

	result, stderr, err := RunTopStepCheck(checkChildPriority(sc), sc.Script, args)
	if err != nil {
		logger.RunningOnFailure(sc.Script, args)
		logger.Error("Script failed: %v", err)
		if stderr != "" {
			logger.Error("stderr: %s", stderr)
		}
		notifyScriptFailure(notifier, sc, scriptFailureCrash, err.Error())
		return nil, "", 0, false
	}
	logger.ScriptStderr(stderr)
	if result.Error != "" {
		logger.RunningOnFailure(sc.Script, args)
		logger.Error("Script returned error: %s", result.Error)
		notifyScriptFailure(notifier, sc, scriptFailureError, result.Error)
		return nil, "", 0, false
	}
	if msg := closedBarDecisionContractError(sc, result.StrategyDecisionFields); msg != "" {
		logger.RunningOnFailure(sc.Script, args)
		logger.Error("Script returned error: %s", msg)
		notifyScriptFailure(notifier, sc, scriptFailureError, msg)
		return nil, "", 0, false
	}
	if msg := htfFilterContractError(sc, result.StrategyDecisionFields, topStepHTFFilterContext(result)); msg != "" {
		logger.RunningOnFailure(sc.Script, args)
		logger.Error("Script returned error: %s", msg)
		notifyScriptFailure(notifier, sc, scriptFailureError, msg)
		return nil, "", 0, false
	}
	observeHTFFilterResult(notifier, sc, result.StrategyDecisionFields)
	clearScriptFailure(notifier, sc)

	if result.MarketOpen == nil || !*result.MarketOpen {
		logger.InfoOnChange("market", "closed", "Market closed for %s, skipping", result.Symbol)
		return nil, "", 0, false
	}
	logger.Changed("market", "open")

	signalStr := "HOLD"
	if result.Signal == 1 {
		signalStr = "BUY"
	} else if result.Signal == -1 {
		signalStr = "SELL"
	}
	logger.InfoOrDebug(result.Signal != 0 || result.CloseFraction > 0, "Signal: %s | %s @ $%s [%s]", signalStr, result.Symbol, formatSignalPrice(result.Price), result.Mode)

	price := result.Price
	if price <= 0 {
		if p, ok := prices[result.Symbol]; ok {
			price = p
		}
	}
	if price <= 0 {
		logger.Error("No price available for %s", result.Symbol)
		return nil, "", 0, false
	}
	return result, signalStr, price, true
}

func runTopStepExecuteOrder(sc StrategyConfig, result *TopStepResult, price, cash, posQty float64, posSide string, hurst HurstGateDecision, notifier *MultiNotifier, logger *StrategyLogger) (*TopStepExecuteResult, bool) {
	if reason := FuturesOrderSkipReason(result.Signal, posSide); reason != "" {
		logger.Info("Skipping live order for %s: %s", result.Symbol, reason)
		return nil, false
	}
	isBuy := result.Signal == 1
	var contracts int
	if isBuy && !(posSide == "short" && result.CloseFraction > 0) {
		budget := cash
		margin := result.ContractSpec.Margin
		if margin <= 0 {
			margin = price * result.ContractSpec.Multiplier
		}
		if budget < 1 || price <= 0 || margin <= 0 {
			logger.Info("Insufficient cash ($%.2f) for live buy", cash)
			return nil, false
		}
		contracts = int(budget * hurst.OpenSizeMult() / margin)
		if sc.FuturesConfig != nil && sc.FuturesConfig.MaxContracts > 0 && contracts > sc.FuturesConfig.MaxContracts {
			contracts = sc.FuturesConfig.MaxContracts
		}
		if contracts < 1 {
			logger.Info("Insufficient cash ($%.2f) for even 1 contract (margin=$%.0f)", cash, margin)
			return nil, false
		}
	} else {
		if posQty <= 0 {
			logger.Info("No position to close for %s", result.Symbol)
			return nil, false
		}
		contracts = int(posQty)
		if result.CloseFraction > 0 && result.CloseFraction < 1 {
			partial := int(float64(contracts) * result.CloseFraction)
			if partial < 1 {
				logger.Info("Partial-close fraction %.4f rounds to 0 contracts for %s; skipping live order", result.CloseFraction, result.Symbol)
				return nil, false
			}
			if partial < contracts {
				contracts = partial
			}
		}
	}

	side := "buy"
	if !isBuy {
		side = "sell"
	}
	logger.Info("Placing live %s %s contracts=%d", side, result.Symbol, contracts)

	execResult, stderr, err := RunTopStepExecute(sc.Script, result.Symbol, side, contracts)
	if stderr != "" {
		logger.Info("execute stderr: %s", stderr)
	}
	direction := directionOpen
	if side == "sell" {
		direction = directionClose
	}
	if err != nil {
		logger.Error("Live execute failed: %v", err)
		notifyLiveExecFailure(notifier, sc, direction, result.Symbol, err.Error())
		return nil, false
	}
	if execResult.Error != "" {
		logger.Error("Live execute returned error: %s", execResult.Error)
		notifyLiveExecFailure(notifier, sc, direction, result.Symbol, execResult.Error)
		return nil, false
	}
	clearLiveExecThrottle(sc, direction, result.Symbol)
	return execResult, true
}

func executeTopStepResult(sc StrategyConfig, s *StrategyState, db *StateDB, result *TopStepResult, execResult *TopStepExecuteResult, signalStr string, price float64, regime *RegimeConfig, cfg *Config, hurst HurstGateDecision, logger *StrategyLogger) (int, string) {
	fillPrice := price
	var fillContracts int
	var fillFee float64
	var fillOID string
	if execResult != nil && execResult.Execution != nil && execResult.Execution.Fill != nil && execResult.Execution.Fill.AvgPx > 0 {
		fillPrice = execResult.Execution.Fill.AvgPx
		fillContracts = execResult.Execution.Fill.TotalContracts
		fillFee = execResult.Execution.Fill.Fee
		fillOID = execResult.Execution.Fill.OID
		logger.Info("Live fill at $%s contracts=%d (signal was $%s)", formatSignalPrice(fillPrice), fillContracts, formatSignalPrice(price))
	}

	var feePerContract float64
	var maxContracts int
	if sc.FuturesConfig != nil {
		feePerContract = sc.FuturesConfig.FeePerContract
		maxContracts = sc.FuturesConfig.MaxContracts
	}

	var exec SignalExecutionResult
	var err error
	withTradeExecReference(s, signalTradeReference(result.Symbol, price, topstepIsLive(sc.Args), fillContracts > 0), func() {
		exec, err = ExecuteFuturesSignalWithFillFeeSizedDeferredOpen(s, result.Signal, result.Symbol, fillPrice, result.ContractSpec, feePerContract, maxContracts, fillContracts, fillFee, fillOID, result.CloseFraction, hurst.OpenSizeMult(), logger)
	})
	if err != nil {
		logger.Error("Trade execution failed: %v", err)
		return 0, ""
	}
	trades := exec.TradesExecuted
	closedBarStampEntryATR(sc, s, result.Symbol, exec.OpenTrade != nil, result.StrategyDecisionFields, result.Indicators)
	if exec.OpenTrade != nil {
		stampPositionRegimeIfOpened(s, result.Symbol, regimePayloadValue(result.Regime), sc, regime)
	}
	stampDirectionCertifiedAtOpenIfOpened(s, result.Symbol, exec.OpenTrade != nil, sc, regime)
	stampATRMethodAtOpenIfOpened(s, result.Symbol, exec.OpenTrade != nil, sc, cfg)
	stampHurstGateAtOpenIfOpened(s, result.Symbol, exec.OpenTrade != nil, hurst)
	if pos, ok := s.Positions[result.Symbol]; ok {
		recordPositionOpen(s, sc, exec.OpenTrade, pos)
	}
	queueLLMEntryAnalysisIfOpened(sc, s, result.Symbol, trades, exec.OpenTrade, result.Indicators)

	detail := ""
	if trades > 0 {
		prefix := ""
		if execResult != nil {
			prefix = "LIVE "
		}
		detail = fmt.Sprintf("[%s] %s%s %s @ $%s", sc.ID, prefix, signalStr, result.Symbol, formatSignalPrice(fillPrice))
	}
	return trades, detail
}

func robinhoodIsLive(args []string) bool {
	return isLiveArgs(args)
}

func robinhoodSymbol(args []string) string {
	if len(args) >= 2 {
		return args[1]
	}
	return ""
}

func robinhoodCheckScriptArgs(sc StrategyConfig, posCtx PositionCtx, regime *RegimeConfig, atrMethod string) ([]string, error) {
	args := append([]string{}, sc.Args...)
	args = appendOpenCloseArgs(args, sc, posCtx)
	if sc.HTFFilter {
		args = append(args, "--htf-filter")
	}
	args = appendRegimeArgs(args, sc, regime)
	args = appendStrategyRegimeWindowArgs(args, sc, regime)
	args = appendRegimePayloadArg(args, sc, regime)
	args = appendATRMethodArg(args, atrMethod)
	args = appendClosedBarDecisionArgs(args, sc, regime)
	refsArgs, err := buildStrategyRefsArg(sc, "", false)
	return appendAllowNoEdgeArg(append(args, refsArgs...), sc), err
}

func runRobinhoodCheck(sc StrategyConfig, prices map[string]float64, posCtx PositionCtx, regime *RegimeConfig, atrMethod string, notifier *MultiNotifier, logger *StrategyLogger) (*RobinhoodResult, string, float64, bool) {
	args, err := robinhoodCheckScriptArgs(sc, posCtx, regime, atrMethod)
	if err != nil {
		logger.Warn("Failed to marshal strategy refs: %v", err)
	}
	result, stderr, ok := launchRobinhoodCheck(sc, args, notifier, logger)
	if !ok {
		return nil, "", 0, false
	}
	return finishRobinhoodCheck(sc, prices, notifier, logger, result, stderr, func() { logger.RunningOnFailure(sc.Script, args) })
}

func launchRobinhoodCheck(sc StrategyConfig, args []string, notifier *MultiNotifier, logger *StrategyLogger) (*RobinhoodResult, string, bool) {
	logger.Running(sc.Script, args)
	result, stderr, err := RunRobinhoodCheck(checkChildPriority(sc), sc.Script, args)
	if err != nil {
		logger.RunningOnFailure(sc.Script, args)
		logger.Error("Script failed: %v", err)
		if stderr != "" {
			logger.Error("stderr: %s", stderr)
		}
		notifyScriptFailure(notifier, sc, scriptFailureCrash, err.Error())
		return nil, "", false
	}
	return result, stderr, true
}

func finishRobinhoodCheck(sc StrategyConfig, prices map[string]float64, notifier *MultiNotifier, logger *StrategyLogger, result *RobinhoodResult, stderr string, onFailure func()) (*RobinhoodResult, string, float64, bool) {
	logger.ScriptStderr(stderr)
	msg := result.Error
	if msg == "" {
		msg = closedBarDecisionContractError(sc, result.StrategyDecisionFields)
	}
	if msg == "" {
		msg = htfFilterContractError(sc, result.StrategyDecisionFields, htfFilterContext{})
	}
	if want := robinhoodSymbol(sc.Args); msg == "" && result.Symbol != want {
		msg = fmt.Sprintf("robinhood check returned symbol %q, but the configured coin is %q; the order path uses one canonical coin identity (#1908)", result.Symbol, want)
	}
	if msg != "" {
		onFailure()
		logger.Error("Script returned error: %s", msg)
		notifyScriptFailure(notifier, sc, scriptFailureError, msg)
		return nil, "", 0, false
	}
	observeHTFFilterResult(notifier, sc, result.StrategyDecisionFields)
	clearScriptFailure(notifier, sc)

	signalStr := "HOLD"
	if result.Signal == 1 {
		signalStr = "BUY"
	} else if result.Signal == -1 {
		signalStr = "SELL"
	}
	logger.InfoOrDebug(result.Signal != 0 || result.CloseFraction > 0, "Signal: %s | %s @ $%s [%s]", signalStr, result.Symbol, formatSignalPrice(result.Price), result.Mode)

	price := result.Price
	if price <= 0 {
		if p, ok := prices[result.Symbol]; ok {
			price = p
		}
	}
	if price <= 0 {
		logger.Error("No price available for %s", result.Symbol)
		return nil, "", 0, false
	}
	return result, signalStr, price, true
}

var robinhoodExecuteFn = executeRobinhoodOrder
var okxExecuteFn = RunOKXExecute

func runRobinhoodExecuteOrder(store *StateStore, state *AppState, mu *sync.RWMutex, sc StrategyConfig, s *StrategyState, result *RobinhoodResult, signalStr string, price, cash float64, cashReconcileRequired bool, posQty float64, posSide string, hurst HurstGateDecision, cfgs []StrategyConfig, notifier *MultiNotifier, logger *StrategyLogger) (*robinhoodOrderAttempt, bool) {
	if reason := SpotOrderSkipReason(result.Signal, posSide); reason != "" {
		logger.Info("Skipping live order for %s: %s", result.Symbol, reason)
		return nil, false
	}
	isBuy := result.Signal == 1
	var amountUSD float64
	var quantity float64
	var sellArgs RobinhoodSellArgs
	side := "buy"

	if isBuy {
		if cashReconcileBlocksLiveBuy(cashReconcileRequired, true) {
			logger.Warn("Skipping live buy for %s: cash reconcile required (#1394)", result.Symbol)
			return nil, false
		}
		amountUSD = cash * hurst.OpenSizeMult()
		if amountUSD < 1 || price <= 0 {
			logger.Info("Insufficient cash ($%.2f) for live buy", cash)
			return nil, false
		}
	} else {
		side = "sell"
		if posQty <= 0 {
			logger.Info("No position to close for %s", result.Symbol)
			return nil, false
		}
		quantity = posQty
		sellArgs.CloseKind = robinhoodCloseKindWhole
		if result.CloseFraction > 0 && result.CloseFraction < 1 {
			quantity = posQty * result.CloseFraction
			sellArgs.CloseKind = robinhoodCloseKindPartial
		}
		owners := robinhoodLiveOwnersForCoin(result.Symbol, cfgs)
		sellArgs.SoleOwner = len(owners) == 1 && owners[0].ID == sc.ID
	}
	direction := directionOpen
	if side == "sell" {
		direction = directionClose
	}

	accountKey := robinhoodAccountKey()
	if accountKey == "" {
		logger.Error("Live %s %s held: ROBINHOOD_USERNAME is not set, so the order cannot be bound to an account (#1815)", side, result.Symbol)
		notifyLiveExecFailure(notifier, sc, direction, result.Symbol, "ROBINHOOD_USERNAME is not set; no order was sent")
		return nil, false
	}
	release, locked := tryLockRobinhoodCoin(accountKey, result.Symbol)
	if !locked {
		logger.Warn("Live %s %s held: another Robinhood order for this coin is being resolved (#1815)", side, result.Symbol)
		return nil, false
	}
	defer release()

	now := time.Now()
	mu.RLock()
	prev := robinhoodUnresolvedForCoinLocked(state, accountKey, result.Symbol)
	var prevPositionID string
	var prevQty float64
	var bookSnap *robinhoodBookEntry
	accountState := robinhoodAccountCurrent
	if pos := s.Positions[result.Symbol]; pos != nil {
		prevPositionID = pos.TradePositionID
		prevQty = pos.Quantity
		entry := robinhoodBookEntryOf(s.ID, pos)
		bookSnap = &entry
		if robinhoodPositionHeld(pos) {
			accountState = robinhoodBookAccountState(pos, accountKey, "")
		}
	}
	mu.RUnlock()
	if accountState != robinhoodAccountCurrent {
		why := robinhoodAccountHoldReason(accountState, bookSnap.AccountKey, bookSnap.VenueAccountID, accountKey, "")
		logger.Error("CRITICAL: live %s %s held: the %.10g %s book is %s (%s); no Robinhood order is reserved or sent until the owner runs /%s%s (#1921)", side, result.Symbol, bookSnap.Quantity, result.Symbol, accountState, why, commandPrefix, robinhoodAccountCommandName)
		return nil, false
	}
	expectedAccountID := ""
	if side == "sell" {
		if bookSnap == nil || bookSnap.VenueAccountID == "" {
			logger.Error("CRITICAL: live sell %s held: the book has no venue account binding (#1921)", result.Symbol)
			return nil, false
		}
		expectedAccountID = bookSnap.VenueAccountID
		sellArgs.ExpectedAccountID = expectedAccountID
	}
	recheck := func() error {
		if robinhoodAccountKey() != accountKey {
			return fmt.Errorf("the configured Robinhood account changed before the order was saved")
		}
		pos := s.Positions[result.Symbol]
		switch {
		case bookSnap == nil && pos != nil:
			return fmt.Errorf("a %s book appeared before the order was saved", result.Symbol)
		case bookSnap != nil && !bookSnap.matches(pos):
			return fmt.Errorf("the %s book, its quantity or its account binding changed before the order was saved", result.Symbol)
		case pos != nil && robinhoodPositionHeld(pos) && robinhoodBookAccountState(pos, accountKey, "") != robinhoodAccountCurrent:
			return fmt.Errorf("the %s book is not bound to the configured account", result.Symbol)
		}
		return nil
	}
	if prev != nil {
		logger.Error("CRITICAL: live %s %s held: Robinhood attempt %s is unresolved (#1815)", side, result.Symbol, prev.AttemptID)
		notifyRobinhoodOrderHold(notifier, prev.StrategyID, prev, fmt.Sprintf("a new %s from %s was refused while this attempt is unresolved", side, sc.ID), now)
		return nil, false
	}

	frozen, err := json.Marshal(result)
	if err != nil {
		logger.Error("Live %s %s held: the signal could not be frozen: %v (#1815)", side, result.Symbol, err)
		notifyLiveExecFailure(notifier, sc, direction, result.Symbol, "the signal could not be saved; no order was sent")
		return nil, false
	}
	req := robinhoodOrderRequest{
		Signal:            result.Signal,
		SignalStr:         signalStr,
		CloseFraction:     result.CloseFraction,
		AmountUSD:         amountUSD,
		Quantity:          quantity,
		Price:             price,
		PrevPositionID:    prevPositionID,
		PrevPosSide:       posSide,
		PrevPosQty:        prevQty,
		ExpectedAccountID: expectedAccountID,
		CloseKind:         sellArgs.CloseKind,
		SoleOwner:         sellArgs.SoleOwner,
		Result:            frozen,
		Hurst:             hurst,
		Script:            sc.Script,
	}
	a, err := reserveRobinhoodAttemptChecked(store, state, s, mu, result.Symbol, robinhoodOriginSignal, side, req, now, recheck)
	if err != nil {
		logger.Error("Live %s %s held: the attempt could not be saved before sending, so nothing was sent: %v (#1815)", side, result.Symbol, err)
		notifyLiveExecFailure(notifier, sc, direction, result.Symbol, fmt.Sprintf("the attempt could not be saved before sending; no order was sent: %v", err))
		return nil, false
	}

	if side == "sell" {
		logger.Info("Placing live sell %s asking qty=%.10g close=%s sole_owner=%v (attempt %s, ref_id %s)", result.Symbol, quantity, sellArgs.CloseKind, sellArgs.SoleOwner, a.AttemptID, a.RefID)
	} else {
		logger.Info("Placing live %s %s amount_usd=%.2f (attempt %s, ref_id %s)", side, result.Symbol, amountUSD, a.AttemptID, a.RefID)
	}

	execResult, stderr, runErr := robinhoodExecuteFn(sc.Script, result.Symbol, side, amountUSD, quantity, a.RefID, sellArgs)
	if stderr != "" {
		logger.Info("execute stderr: %s", stderr)
	}
	class, detail := classifyRobinhoodOrderOutcome(execResult, runErr, a, 0)
	recordRes := execResult
	var sizing *RobinhoodSellSizing
	if side == "sell" {
		var sizeErr error
		if execResult == nil {
			sizeErr = fmt.Errorf("the order operation gave no result")
		} else {
			sizing, sizeErr = checkRobinhoodSellSizing(execResult.Sizing, req, execResult)
		}
		if sizeErr != nil {
			sizing = nil
			if class == robinhoodOrderConfirmed {
				class, detail = robinhoodOrderUnknown, "the sell result has no valid sent_quantity: "+sizeErr.Error()
			}
			if execResult != nil && execResult.RequestedQuantity != 0 {
				cp := *execResult
				cp.RequestedQuantity = 0
				recordRes = &cp
			}
		}
	}
	if execResult != nil {
		logRobinhoodPricingDiagnostics(logger, robinhoodPricingDiagnostics(side, result.Symbol, a.AttemptID, amountUSD, execResult.RequestedQuantity, execResult.BuySizing, execResult.SellPrice, execResult.EchoProblems))
	}
	mu.Lock()
	recordErr := recordRobinhoodOrderOutcomeLocked(store, s, a, recordRes, class, detail, sizing, time.Now())
	mu.Unlock()
	if sizing != nil {
		logRobinhoodSellSizing(logger, result.Symbol, a.AttemptID, sizing)
	}
	switch class {
	case robinhoodOrderConfirmed:
		if recordErr != nil {
			logger.Error("CRITICAL: Robinhood attempt %s filled but the fill could not be saved: %v — the attempt holds the coin and recovery resolves it (#1815)", a.AttemptID, recordErr)
			notifyRobinhoodOrderHold(notifier, sc.ID, a, fmt.Sprintf("the confirmed fill could not be saved (%v)", recordErr), time.Now())
			return nil, false
		}
		clearLiveExecThrottle(sc, direction, result.Symbol)
		return a, true
	case robinhoodOrderNoFill:
		logger.Error("Live %s %s: Robinhood attempt %s ended with no fill: %s", side, result.Symbol, a.AttemptID, detail)
		if recordErr != nil {
			logger.Error("CRITICAL: Robinhood attempt %s: the no-fill result could not be saved: %v — the coin stays held (#1815)", a.AttemptID, recordErr)
			notifyRobinhoodOrderHold(notifier, sc.ID, a, fmt.Sprintf("the no-fill result could not be saved (%v)", recordErr), time.Now())
			return nil, false
		}
		notifyLiveExecFailure(notifier, sc, direction, result.Symbol, detail)
		return nil, false
	}
	if recordErr != nil {
		logger.Error("CRITICAL: Robinhood attempt %s: saving the %s evidence failed: %v (the submitting record already holds the coin) (#1815)", a.AttemptID, class, recordErr)
	}
	logger.Error("CRITICAL: live %s %s unresolved (%s): %s (#1815)", side, result.Symbol, class, detail)
	notifyRobinhoodOrderHold(notifier, sc.ID, a, detail, time.Now())
	return nil, false
}

func logRobinhoodPricingDiagnostics(logger *StrategyLogger, lines []robinhoodDiagLine) {
	if logger == nil {
		return
	}
	for _, l := range lines {
		switch l.Level {
		case "CRITICAL":
			logger.Error("CRITICAL: %s", l.Msg)
		case "WARN":
			logger.Warn("%s", l.Msg)
		default:
			logger.Info("%s", l.Msg)
		}
	}
}

func logRobinhoodSellSizing(logger *StrategyLogger, coin, attemptID string, sz *RobinhoodSellSizing) {
	if logger == nil || sz == nil {
		return
	}
	switch {
	case sz.Swept:
		logger.Warn("Robinhood sell %s swept sub-minimum dust: requested %.10g, available %.10g, sent %.10g (attempt %s) (#1819)", coin, sz.AskedQuantity, sz.AccountAvailable, sz.SentQuantity, attemptID)
	case sz.Capped:
		logger.Warn("Robinhood sell %s capped: requested %.10g, available %.10g, sent %.10g (attempt %s) (#1819)", coin, sz.AskedQuantity, sz.AccountAvailable, sz.SentQuantity, attemptID)
	}
	if !sz.Swept && sz.CloseKind == robinhoodCloseKindWhole && sz.AccountAvailable-sz.SentQuantity >= sz.MinOrderSize*(1-robinhoodQtyTolerance) && sz.AccountAvailable-sz.SentQuantity > 0 {
		logger.Warn("Robinhood sell %s whole close leaves %.10g on the account for a peer or the operator: requested %.10g, available %.10g, sent %.10g (attempt %s) (#1819)", coin, sz.AccountAvailable-sz.SentQuantity, sz.AskedQuantity, sz.AccountAvailable, sz.SentQuantity, attemptID)
	}
}

func executeRobinhoodLiveSignal(store *StateStore, state *AppState, mu *sync.RWMutex, sc StrategyConfig, s *StrategyState, stratDB *StateDB, result *RobinhoodResult, signalStr string, price, cash float64, cashReconcileRequired bool, posQty float64, posSide string, hurst HurstGateDecision, cfg *Config, notifier *MultiNotifier, logger *StrategyLogger) (int, string) {
	var cfgs []StrategyConfig
	if cfg != nil {
		cfgs = cfg.Strategies
	}
	attempt, ok := runRobinhoodExecuteOrder(store, state, mu, sc, s, result, signalStr, price, cash, cashReconcileRequired, posQty, posSide, hurst, cfgs, notifier, logger)
	if !ok {
		return 0, ""
	}
	dup, dupErr := store.HasTradeWithExchangeOrderID(sc.ID, attempt.VenueOrderID)
	if dupErr != nil {
		logger.Error("CRITICAL: Robinhood attempt %s: the duplicate-booking check failed: %v — settlement waits for recovery (#1815)", attempt.AttemptID, dupErr)
		return 0, ""
	}
	mu.Lock()
	settled := settleRobinhoodSignalAttemptLocked(store, sc, s, stratDB, attempt, dup, cfg, logger)
	mu.Unlock()
	if settled.Hold != "" {
		notifyRobinhoodOrderHold(notifier, sc.ID, attempt, settled.Hold, time.Now())
	}
	if settled.Shortfall != "" {
		notifyRobinhoodBookShortfall(notifier, attempt.AttemptID, settled.Shortfall)
	}
	if settled.CashAlert != "" {
		notifySpotLiveCashOverBudget(notifier, settled.CashAlert)
		mu.RLock()
		ids, _ := collectCashReconcileRequiredSnapshots(state)
		mu.RUnlock()
		globalSpotCashReconcileReminder.MarkNotified(strings.Join(ids, ","), time.Now().UTC())
	}
	return settled.Trades, settled.Detail
}

func executeRobinhoodResult(sc StrategyConfig, s *StrategyState, db *StateDB, result *RobinhoodResult, execResult *RobinhoodExecuteResult, signalStr string, price float64, regime *RegimeConfig, cfg *Config, hurst HurstGateDecision, logger *StrategyLogger) (int, string, string) {
	if robinhoodIsLive(sc.Args) && result.Signal != 0 {
		var fill *RobinhoodFill
		if execResult != nil && execResult.Execution != nil {
			fill = execResult.Execution.Fill
		}
		if err := confirmRobinhoodFill(fill, 0); err != nil {
			logger.Error("CRITICAL: live Robinhood %s %s refused at booking: %v — nothing booked (#1815)", signalStr, result.Symbol, err)
			return 0, "", ""
		}
	}
	fillPrice := price
	var fillQty float64
	var fillFee float64
	var fillOID string
	if execResult != nil && execResult.Execution != nil && execResult.Execution.Fill != nil && execResult.Execution.Fill.AvgPx > 0 {
		fillPrice = execResult.Execution.Fill.AvgPx
		fillQty = execResult.Execution.Fill.Quantity
		fillFee = execResult.Execution.Fill.Fee
		fillOID = execResult.Execution.Fill.OID
		logger.Info("Live fill at $%s qty=%.6f (mid was $%s)", formatSignalPrice(fillPrice), fillQty, formatSignalPrice(price))
	}

	var soldQty float64
	if robinhoodIsLive(sc.Args) && result.Signal == -1 && !(result.CloseFraction > 0 && result.CloseFraction < 1) {
		soldQty = fillQty
	}
	var execRef *tradeExecReference
	if !robinhoodIsLive(sc.Args) {
		execRef = signalTradeReference(result.Symbol, price, false, fillQty > 0)
	}
	var exec SignalExecutionResult
	var err error
	withTradeExecReference(s, execRef, func() {
		exec, err = ExecuteSpotSignalWithFillFeeSoldDeferredOpen(s, result.Signal, result.Symbol, fillPrice, fillQty, fillFee, fillOID, result.CloseFraction, hurst.OpenSizeMult(), soldQty, logger)
	})
	if err != nil {
		logger.Error("Trade execution failed: %v", err)
		return 0, "", ""
	}
	trades := exec.TradesExecuted
	closedBarStampEntryATR(sc, s, result.Symbol, exec.OpenTrade != nil, result.StrategyDecisionFields, result.Indicators)
	if exec.OpenTrade != nil {
		stampPositionRegimeIfOpened(s, result.Symbol, regimePayloadValue(result.Regime), sc, regime)
	}
	stampDirectionCertifiedAtOpenIfOpened(s, result.Symbol, exec.OpenTrade != nil, sc, regime)
	stampATRMethodAtOpenIfOpened(s, result.Symbol, exec.OpenTrade != nil, sc, cfg)
	stampHurstGateAtOpenIfOpened(s, result.Symbol, exec.OpenTrade != nil, hurst)
	if pos, ok := s.Positions[result.Symbol]; ok {
		recordPositionOpen(s, sc, exec.OpenTrade, pos)
	}
	queueLLMEntryAnalysisIfOpened(sc, s, result.Symbol, trades, exec.OpenTrade, result.Indicators)

	detail := ""
	if trades > 0 {
		prefix := ""
		if execResult != nil {
			prefix = "LIVE "
		}
		detail = fmt.Sprintf("[%s] %s%s %s @ $%s", sc.ID, prefix, signalStr, result.Symbol, formatSignalPrice(fillPrice))
	}
	cashAlert := ""
	if exec.CashReconcileRequired {
		cashAlert = exec.CashOverBudgetAlert
	}
	return trades, detail, cashAlert
}

func okxIsLive(args []string) bool {
	return isLiveArgs(args)
}

func okxSymbol(args []string) string {
	if len(args) >= 2 {
		return args[1]
	}
	return ""
}

func okxInstType(args []string) string {
	for _, arg := range args {
		if strings.HasPrefix(arg, "--inst-type=") {
			return strings.TrimPrefix(arg, "--inst-type=")
		}
	}
	return "swap"
}

func runOKXCheck(sc StrategyConfig, prices map[string]float64, posCtx PositionCtx, regime *RegimeConfig, atrMethod string, notifier *MultiNotifier, logger *StrategyLogger) (*OKXResult, string, float64, bool) {
	args := append([]string{}, sc.Args...)
	args = appendOpenCloseArgs(args, sc, posCtx)
	if sc.HTFFilter {
		args = append(args, "--htf-filter")
	}
	args = appendRegimeArgs(args, sc, regime)
	args = appendStrategyRegimeWindowArgs(args, sc, regime)
	args = appendRegimePayloadArg(args, sc, regime)
	args = appendATRMethodArg(args, atrMethod)
	args = appendClosedBarDecisionArgs(args, sc, regime)
	if refsArgs, err := buildStrategyRefsArg(sc, "", false); err != nil {
		logger.Warn("Failed to marshal strategy refs: %v", err)
	} else if len(refsArgs) > 0 {
		args = append(args, refsArgs...)
	}
	args = appendAllowNoEdgeArg(args, sc)
	logger.Running(sc.Script, args)

	result, stderr, err := RunOKXCheck(checkChildPriority(sc), sc.Script, args)
	return completeOKXCheck(sc, args, result, stderr, err, prices, notifier, logger)
}

func completeOKXCheck(sc StrategyConfig, args []string, result *OKXResult, stderr string, err error, prices map[string]float64, notifier *MultiNotifier, logger *StrategyLogger) (*OKXResult, string, float64, bool) {
	if err == nil && result == nil {
		err = fmt.Errorf("the check returned no result")
	}
	if err != nil {
		logger.RunningOnFailure(sc.Script, args)
		logger.Error("Script failed: %v", err)
		if stderr != "" {
			logger.Error("stderr: %s", stderr)
		}
		notifyScriptFailure(notifier, sc, scriptFailureCrash, err.Error())
		return nil, "", 0, false
	}
	logger.ScriptStderr(stderr)
	if result.Error != "" {
		logger.RunningOnFailure(sc.Script, args)
		logger.Error("Script returned error: %s", result.Error)
		notifyScriptFailure(notifier, sc, scriptFailureError, result.Error)
		return nil, "", 0, false
	}
	if msg := closedBarDecisionContractError(sc, result.StrategyDecisionFields); msg != "" {
		logger.RunningOnFailure(sc.Script, args)
		logger.Error("Script returned error: %s", msg)
		notifyScriptFailure(notifier, sc, scriptFailureError, msg)
		return nil, "", 0, false
	}
	if msg := regimeOverrideContractError(sc, nil, result.StrategyDecisionFields); msg != "" {
		logger.RunningOnFailure(sc.Script, args)
		logger.Error("Script returned error: %s", msg)
		notifyScriptFailure(notifier, sc, scriptFailureError, msg)
		return nil, "", 0, false
	}
	if msg := htfFilterContractError(sc, result.StrategyDecisionFields, htfFilterContext{}); msg != "" {
		logger.RunningOnFailure(sc.Script, args)
		logger.Error("Script returned error: %s", msg)
		notifyScriptFailure(notifier, sc, scriptFailureError, msg)
		return nil, "", 0, false
	}
	observeHTFFilterResult(notifier, sc, result.StrategyDecisionFields)
	clearScriptFailure(notifier, sc)

	signalStr := "HOLD"
	if result.Signal == 1 {
		signalStr = "BUY"
	} else if result.Signal == -1 {
		signalStr = "SELL"
	}
	logger.InfoOrDebug(result.Signal != 0 || result.CloseFraction > 0, "Signal: %s | %s @ $%s [%s]", signalStr, result.Symbol, formatSignalPrice(result.Price), result.Mode)

	price := result.Price
	if !okxUsablePrice(price) {
		if p, ok := prices[result.Symbol]; ok {
			price = p
		}
	}
	if !okxUsablePrice(price) {
		logger.Error("No price available for %s", result.Symbol)
		return nil, "", 0, false
	}
	return result, signalStr, price, true
}

func runOKXExecuteOrder(sc StrategyConfig, result *OKXResult, price, cash float64, poolBalanceKnown, cashReconcileRequired bool, posQty float64, posSide string, avgCost, posLeverage float64, hurst HurstGateDecision, notifier *MultiNotifier, logger *StrategyLogger) (*OKXExecuteResult, bool) {
	var skip string
	if sc.Type == "perps" {
		skip = PerpsOrderSkipReason(result.Signal, posSide, EffectiveDirection(sc))
	} else {
		skip = SpotOrderSkipReason(result.Signal, posSide)
	}
	if skip != "" {
		logger.Info("Skipping live order for %s: %s", result.Symbol, skip)
		return nil, false
	}
	isBuy := result.Signal == 1
	if sc.Type != "perps" && cashReconcileBlocksLiveBuy(cashReconcileRequired, isBuy) {
		logger.Warn("Skipping live buy for %s: cash reconcile required (#1394)", result.Symbol)
		return nil, false
	}
	sizing := withEntrySizeMult(withSharedWalletPoolSizing(
		sc,
		PerpsSizingFor(sc, price, indicatorsATRValue(result.Indicators)),
		posQty,
		price,
		avgCost,
		posLeverage,
		poolBalanceKnown,
	), hurst.OpenSizeMult())
	var size float64
	if sc.Type == "perps" {
		var ok bool
		var reason string
		size, ok, reason = perpsLiveOrderSize(result.Signal, price, cash, posQty, avgCost, sizing, posSide, EffectiveDirection(sc), result.CloseFraction)
		if !ok {
			logger.Info("%s for %s", reason, result.Symbol)
			return nil, false
		}
	} else {
		if isBuy {
			budget := cash * hurst.OpenSizeMult()
			if budget < 1 || price <= 0 {
				logger.Info("Insufficient cash ($%.2f) for live buy %s", cash, result.Symbol)
				return nil, false
			}
			size = budget / price
		} else {
			if posQty <= 0 {
				logger.Info("No position to close for %s", result.Symbol)
				return nil, false
			}
			size = posQty
			if result.CloseFraction > 0 && result.CloseFraction < 1 {
				size = posQty * result.CloseFraction
			}
		}
	}

	side := "buy"
	if !isBuy {
		side = "sell"
	}
	instType := okxInstType(sc.Args)
	var opts okxExecuteOptions
	if okxStopWanted(sc) && result.EntrySubmitGate != nil {
		ref, err := okxPreflightAllowsEntry(result.Symbol, strconv.FormatFloat(size, 'f', -1, 64))
		if err != nil {
			logger.Warn("OKX stop entry held: %v", err)
			return nil, false
		}
		size, err = strconv.ParseFloat(ref.Contracts, 64)
		if err != nil || !okxUsablePrice(size) {
			logger.Warn("OKX stop entry held: no executable contract size")
			return nil, false
		}
	}
	if result.EntrySubmitGate != nil {
		tags, gateErr := result.EntrySubmitGate(side, size)
		if gateErr != nil {
			logger.Error("Live entry %s not sent: the durable submission record failed: %v (#1769)", result.Symbol, gateErr)
			return nil, false
		}
		opts.ClientOrderID = tags.ClientOrderID
		opts.ExpiresAfterMs = tags.ExpiresAfterMs
	}
	opts.ReduceOnly = result.CloseReduceOnly && sc.Type == "perps"
	logger.Info("Placing live %s %s size=%.6f inst_type=%s", side, result.Symbol, size, instType)

	result.OrderSubmitted = true
	var execResult *OKXExecuteResult
	var stderr string
	var err error
	if opts.ClientOrderID != "" || opts.ReduceOnly {
		execResult, stderr, err = okxExecuteGuardedFn(sc.Script, result.Symbol, side, size, instType, opts)
	} else {
		execResult, stderr, err = okxExecuteFn(sc.Script, result.Symbol, side, size, instType)
	}
	if stderr != "" {
		logger.Info("execute stderr: %s", stderr)
	}
	direction := directionOpen
	if side == "sell" {
		direction = directionClose
	}
	if err != nil {
		logger.Error("Live execute failed: %v", err)
		notifyLiveExecFailure(notifier, sc, direction, result.Symbol, err.Error())
		return execResult, false
	}
	if execResult == nil {
		logger.Error("OKX execute returned no order result")
		return nil, false
	}
	if execResult.Error != "" {
		logger.Error("Live execute returned error: %s", execResult.Error)
		notifyLiveExecFailure(notifier, sc, direction, result.Symbol, execResult.Error)
		return execResult, false
	}
	if opts.ClientOrderID != "" {
		if confirmErr := confirmOKXEntryFill(execResult); confirmErr != nil {
			logger.Error("CRITICAL: live entry %s has no confirmed fill (%v); nothing is booked and the entry stays held until the venue order resolves (#1769)", result.Symbol, confirmErr)
			notifyLiveExecFailure(notifier, sc, direction, result.Symbol, confirmErr.Error())
			return execResult, false
		}
	}
	clearLiveExecThrottle(sc, direction, result.Symbol)
	return execResult, true
}

var okxExecuteGuardedFn = RunOKXExecuteWithOptions

func confirmOKXEntryFill(res *OKXExecuteResult) error {
	if res == nil {
		return fmt.Errorf("exchange returned no order result")
	}
	if res.OrderOutcome != "filled" {
		return fmt.Errorf("order outcome %q is not a confirmed fill", res.OrderOutcome)
	}
	if res.Execution == nil || res.Execution.Fill == nil {
		return fmt.Errorf("exchange returned no fill")
	}
	f := res.Execution.Fill
	if !(f.AvgPx > 0) || !(f.TotalSz > 0) || math.IsInf(f.AvgPx, 0) || math.IsInf(f.TotalSz, 0) || math.IsNaN(f.Fee) || math.IsInf(f.Fee, 0) {
		return fmt.Errorf("exchange returned no confirmed fill (sz=%.8f px=%.8f)", f.TotalSz, f.AvgPx)
	}
	return nil
}

func executeOKXResult(sc StrategyConfig, s *StrategyState, db *StateDB, result *OKXResult, execResult *OKXExecuteResult, signalStr string, price float64, regime *RegimeConfig, cfg *Config, hurst HurstGateDecision, logger *StrategyLogger) (int, string, string) {
	fillPrice := price
	fillQty := result.PaperOpenQty
	if fillQty > 0 {
		fillPrice = ApplyAdverseSlippage(price, result.Signal > 0)
	}
	var fillFee float64
	var fillOID string
	if execResult != nil && execResult.Execution != nil && execResult.Execution.Fill != nil && execResult.Execution.Fill.AvgPx > 0 {
		fillPrice = execResult.Execution.Fill.AvgPx
		fillQty = execResult.Execution.Fill.TotalSz
		fillFee = execResult.Execution.Fill.Fee
		fillOID = execResult.Execution.Fill.OID
		logger.Info("Live fill at $%s qty=%.6f (mid was $%s)", formatSignalPrice(fillPrice), fillQty, formatSignalPrice(price))
	}

	var exec SignalExecutionResult
	var err error
	liveOKXFill := execResult != nil && execResult.Execution != nil && execResult.Execution.Fill != nil && execResult.Execution.Fill.AvgPx > 0
	withTradeExecReference(s, signalTradeReference(result.Symbol, price, isLiveArgs(sc.Args), liveOKXFill), func() {
		if sc.Type == "perps" {
			exec, err = ExecutePerpsSignalWithLeverageDeferredOpen(s, result.Signal, result.Symbol, fillPrice, withEntrySizeMult(PerpsSizingFor(sc, fillPrice, indicatorsATRValue(result.Indicators)), hurst.OpenSizeMult()), fillQty, fillOID, fillFee, EffectiveDirection(sc), result.CloseFraction, logger)
		} else {
			exec, err = ExecuteSpotSignalWithFillFeeSizedDeferredOpen(s, result.Signal, result.Symbol, fillPrice, fillQty, fillFee, fillOID, result.CloseFraction, hurst.OpenSizeMult(), logger)
		}
	})
	if err != nil {
		logger.Error("Trade execution failed: %v", err)
		return 0, "", ""
	}
	trades := exec.TradesExecuted
	closedBarStampEntryATR(sc, s, result.Symbol, exec.OpenTrade != nil, result.StrategyDecisionFields, result.Indicators)
	if exec.OpenTrade != nil {
		stampPositionRegimeIfOpened(s, result.Symbol, regimePayloadValue(result.Regime), sc, regime)
	}
	stampDirectionCertifiedAtOpenIfOpened(s, result.Symbol, exec.OpenTrade != nil, sc, regime)
	stampATRMethodAtOpenIfOpened(s, result.Symbol, exec.OpenTrade != nil, sc, cfg)
	stampHurstGateAtOpenIfOpened(s, result.Symbol, exec.OpenTrade != nil, hurst)
	if pos, ok := s.Positions[result.Symbol]; ok {
		recordPositionOpen(s, sc, exec.OpenTrade, pos)
	}
	queueLLMEntryAnalysisIfOpened(sc, s, result.Symbol, trades, exec.OpenTrade, result.Indicators)

	detail := ""
	if trades > 0 {
		prefix := ""
		if execResult != nil {
			prefix = "LIVE "
		}
		detail = fmt.Sprintf("[%s] %s%s %s @ $%s", sc.ID, prefix, signalStr, result.Symbol, formatSignalPrice(fillPrice))
	}
	cashAlert := ""
	if exec.CashReconcileRequired {
		cashAlert = exec.CashOverBudgetAlert
	}
	return trades, detail, cashAlert
}

func findLeaderboardSummariesByChannel(cfg *Config, channelID string) []LeaderboardSummaryConfig {
	var out []LeaderboardSummaryConfig
	for _, lc := range cfg.LeaderboardSummaries {
		if lc.Channel == channelID {
			out = append(out, lc)
		}
	}
	return out
}

func runLeaderboardSummariesAndExit(lcs []LeaderboardSummaryConfig, cfg *Config, state *AppState, sdb *StateStore, notifier *MultiNotifier) {
	book := readPriceViews(planPricesFor(cfg.Strategies, state))
	sharpeByStrategy := ComputeSharpeByStrategy(LoadClosedPositionsByStrategy(sdb, cfg), cfg, state)
	lifetimeStats := loadLifetimeStatsBestEffort(sdb, "[leaderboard]")
	walletBalances, _ := fetchSharedWalletBalances(cfg.Strategies, nil)
	accountShared := detectSharedWallets(cfg.Strategies)
	posted := 0
	for _, lc := range lcs {
		msg := BuildLeaderboardSummary(lc, cfg, state, book, sharpeByStrategy, lifetimeStats, walletBalances, accountShared)
		if msg == "" {
			fmt.Fprintf(os.Stderr, "No strategies match leaderboard summary platform=%s ticker=%s\n", lc.Platform, lc.Ticker)
			continue
		}
		if err := notifier.SendMessage(lc.Channel, msg); err != nil {
			fmt.Fprintf(os.Stderr, "[WARN] Send to channel %s failed: %v\n", lc.Channel, err)
		}
		fmt.Println(msg)
		fmt.Printf("-summary=%s: posted leaderboard summary (platform=%s, ticker=%s)\n", lc.Channel, lc.Platform, lc.Ticker)
		posted++
	}
	if posted == 0 {
		os.Exit(1)
	}
	fmt.Printf("-summary=%s: posted %d leaderboard summaries, exiting.\n", lcs[0].Channel, posted)
	os.Exit(0)
}

func loadLifetimeStatsBestEffort(sdb *StateStore, logPrefix string) map[string]LifetimeTradeStats {
	if sdb == nil {
		return nil
	}
	stats, err := sdb.LifetimeTradeStatsAll()
	if err != nil {
		fmt.Printf("%s lifetime trade stats unavailable: %v\n", logPrefix, err)
		return nil
	}
	return stats
}

func cloneTimeMap(in map[string]time.Time) map[string]time.Time {
	out := make(map[string]time.Time, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

type pendingLeaderboardSummary struct {
	channel string
	msg     string
	key     string
	topN    int
}

func collectDueLeaderboardSummaries(cfg *Config, state *AppState, book *markBook, sharpeByStrategy map[string]float64, lifetimeStats map[string]LifetimeTradeStats, walletBalances map[SharedWalletKey]float64, accountShared map[SharedWalletKey][]string) []pendingLeaderboardSummary {
	if len(cfg.LeaderboardSummaries) == 0 {
		return nil
	}
	if state.LastLeaderboardSummaries == nil {
		state.LastLeaderboardSummaries = make(map[string]time.Time)
	}
	now := time.Now().UTC()
	var pending []pendingLeaderboardSummary
	for _, lc := range cfg.LeaderboardSummaries {
		freq := lc.ParsedFrequency()
		if freq <= 0 {
			continue
		}
		key := lc.Key()
		last := state.LastLeaderboardSummaries[key]
		if !last.IsZero() && now.Sub(last) < freq {
			continue
		}
		msg := BuildLeaderboardSummary(lc, cfg, state, book, sharpeByStrategy, lifetimeStats, walletBalances, accountShared)
		if msg == "" {
			continue
		}
		state.LastLeaderboardSummaries[key] = now
		pending = append(pending, pendingLeaderboardSummary{
			channel: lc.Channel,
			msg:     msg,
			key:     key,
			topN:    lc.TopN,
		})
	}
	return pending
}
