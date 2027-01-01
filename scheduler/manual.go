package main

import (
	"flag"
	"fmt"
	"os"
	"strings"
	"time"
)

const defaultManualMarginUSD = 50.0

const defaultManualStopLossATRMult = 2.0

func runManualOpen(args []string) int {
	fs := flag.NewFlagSet("manual-open", flag.ContinueOnError)
	configPath := fs.String("config", "scheduler/config.json", "Path to config file")
	side := fs.String("side", "", "Position side: long or short (default: \"long\", override via user_defaults.manual.side in config)")
	size := fs.Float64("size", 0, "Size in base units (coin qty)")
	notional := fs.Float64("notional", 0, "Size as USD notional (size = notional / price)")
	margin := fs.Float64("margin", 0, "Size as USD margin (size = margin * leverage / price)")
	atr := fs.Float64("atr", 0, "ATR value to stamp on the position (required for ATR-based stops when not auto-fetched)")
	slATRMult := fs.Float64("stop-loss-atr-mult", 0, "Override stop_loss_atr_mult for this position (0 = use strategy default)")
	slPct := fs.Float64("stop-loss-pct", 0, "Override stop_loss_pct for this position (0 = use strategy default)")
	fillPrice := fs.Float64("fill-price", 0, "Fill price for --record-only (required when --record-only is set)")
	limitPrice := fs.Float64("limit-price", 0, "Place a resting limit order at this price instead of a market order (#883). The scheduler tracks fills and arms protection post-fill.")
	tif := fs.String("tif", "Alo", "Time-in-force for --limit-price: Alo=post-only maker (default, rejects a crossed price) or Gtc=allow immediate marketable fill")
	expireAfter := fs.Duration("expire-after", 0, "Auto-cancel a resting --limit-price order after this duration (e.g. 2h, 30m); 0 = GTC, no expiry")
	recordOnly := fs.Bool("record-only", false, "Register an existing fill without placing a new on-chain order")
	dryRun := fs.Bool("dry-run", false, "Print planned action without placing order or mutating state")

	args = reorderArgsForPositional(args, collectBoolFlagNames(fs))

	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "Usage: go-trader manual-open <strategy-id> [--side long|short] [--size N | --notional N | --margin N] [flags]")
		return 2
	}
	strategyID := fs.Arg(0)

	cfg, err := LoadConfig(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to load config: %v\n", err)
		return 1
	}
	applyProcessVenueWritePolicy(cfg)
	startHLReadsForCommand(cfg)

	sc, ok := findManualStrategy(cfg, strategyID)
	if !ok {
		return 1
	}
	if !*recordOnly || *limitPrice > 0 {
		if err := manualPaperVenueActionRefusal(sc, "manual-open"); err != nil {
			fmt.Fprintln(os.Stderr, err.Error())
			return manualCoreExitCode(err)
		}
	}

	if *limitPrice > 0 {
		resolvedSide, openSide, sideErr := resolveManualOpenSide(cfg, sc, *side)
		if sideErr != nil {
			fmt.Fprintln(os.Stderr, sideErr.Error())
			return manualCoreExitCode(sideErr)
		}
		if *recordOnly {
			fmt.Fprintln(os.Stderr, "error: --limit-price cannot be combined with --record-only (a resting order has no fill to record yet)")
			return 2
		}
		resolvedMargin, marginDefaulted, sizeErr := validateManualSizing(cfg, *size, *notional, *margin, false)
		if sizeErr != nil {
			fmt.Fprintln(os.Stderr, sizeErr.Error())
			return manualCoreExitCode(sizeErr)
		}
		if marginDefaulted {
			fmt.Fprintf(os.Stderr, "[manual-open] no sizing flag provided; defaulting to --margin %g\n", resolvedMargin)
		}
		if *tif != "Alo" && *tif != "Gtc" {
			fmt.Fprintf(os.Stderr, "error: --tif must be Alo or Gtc, got %q\n", *tif)
			return 2
		}
		if *expireAfter < 0 {
			fmt.Fprintln(os.Stderr, "error: --expire-after must be non-negative")
			return 2
		}

		var admission *manualEntryAdmission
		if !*dryRun {
			admission, err = admitManualEntry(cfg, strategyID)
			if err != nil {
				fmt.Fprintf(os.Stderr, "manual limit-open held: %v\n", err)
				return 1
			}
			defer admission.Release()
		}

		stateDB, err := openToolStateStore(cfg)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to open state DB: %v\n", err)
			return 1
		}
		defer stateDB.Close()
		if err := admission.attachStore(stateDB); err != nil {
			fmt.Fprintf(os.Stderr, "manual limit-open held: %v\n", err)
			return 1
		}

		if !*dryRun {
			gate := newCLIEntryGateMarks(cfg, stateDB)
			loadErr := gate.collect(strategyID)
			var state *AppState
			if loadErr == nil {
				state, _, loadErr = LoadStateWithStore(cfg, stateDB)
			}
			if loadErr != nil {
				fmt.Fprintf(os.Stderr, "warning: could not load state for safety check: %v\n", loadErr)
			} else {
				gate.applyLegSpots(state)
				part := partitionFor(sc)
				if state.partitionLatched(part) {
					fmt.Fprintf(os.Stderr, "error: portfolio kill switch is active for the %s scope — manual-open blocked (use manual-close to flatten)\n", partitionLabel(part))
					return 1
				}
				scopedPR := partitionRiskConfig(cfg, part)
				scopedStates := filterStatesByPartition(state.Strategies, cfg.Strategies, part)
				scopedCfgs := strategiesInPartition(cfg.Strategies, part)
				if ss := state.Strategies[strategyID]; ss != nil {
					if ss.RiskState.getPendingCircuitClose(PlatformPendingCloseHyperliquid) != nil {
						fmt.Fprintln(os.Stderr, "error: strategy has a pending circuit-breaker close — manual-open blocked")
						return 1
					}
				}
				if st := evaluateDailyLossLimit(scopedPR, scopedStates, scopedCfgs, time.Now().UTC()); st.Tripped {
					fmt.Fprintf(os.Stderr, "error: %s — manual-open blocked until UTC rollover (closes and SL edits are unaffected)\n", dailyLossHoldDetail(st))
					return 1
				}
				if held, detail := evaluateNotionalCapHold(scopedPR, scopedStates, gate.marks()); held {
					fmt.Fprintf(os.Stderr, "error: %s — manual-open blocked (closes and SL edits are unaffected)\n", detail)
					return 1
				}
				capSt := manualExposureCapStatus(cfg, state, part, gate.marks())
				if blocked, why := exposureCapManualEntryBlock(capSt, extractAsset(sc), resolvedSide); blocked {
					fmt.Fprintf(os.Stderr, "error: %s — manual limit-open (%s) blocked (closes and SL edits are unaffected)\n", why, resolvedSide)
					return 1
				}
				if capSt.PVBasisMiss {
					fmt.Fprintf(os.Stderr, "warning: %s\n", exposureCapPVBasisMissWarning)
				}
			}
		}

		return runManualLimitOpen(cfg, sc, stateDB, manualLimitOpenInputs{
			strategyID:  strategyID,
			side:        resolvedSide,
			openSide:    openSide,
			size:        *size,
			notional:    *notional,
			margin:      resolvedMargin,
			limitPrice:  *limitPrice,
			tif:         *tif,
			atr:         *atr,
			slATRMult:   *slATRMult,
			slPct:       *slPct,
			expireAfter: *expireAfter,
			dryRun:      *dryRun,
			admission:   admission,
		})
	}

	var admission *manualEntryAdmission
	if !*dryRun && !*recordOnly {
		admission, err = admitManualEntry(cfg, strategyID)
		if err != nil {
			fmt.Fprintf(os.Stderr, "manual-open held: %v\n", err)
			return 1
		}
		defer admission.Release()
	}

	stateDB, err := openToolStateStore(cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to open state DB: %v\n", err)
		return 1
	}
	defer stateDB.Close()
	if err := admission.attachStore(stateDB); err != nil {
		fmt.Fprintf(os.Stderr, "manual-open held: %v\n", err)
		return 1
	}

	notifier, closeNotifier := buildNotifierFromConfig(cfg)
	defer closeNotifier()

	openDeps := newCLIManualEntryDeps(cfg, stateDB, notifier, admission)
	openDeps.tuningHold = tuningActivationEntryHold(*configPath)
	res, coreErr := manualOpenCore(openDeps, sc, manualOpenInputs{
		StrategyID: strategyID,
		Side:       *side,
		Size:       *size,
		Notional:   *notional,
		Margin:     *margin,
		ATR:        *atr,
		SLATRMult:  *slATRMult,
		SLPct:      *slPct,
		RecordOnly: *recordOnly,
		FillPrice:  *fillPrice,
		DryRun:     *dryRun,
	})
	return printManualCoreOutcome(res, coreErr)
}

func runManualAdd(args []string) int {
	fs := flag.NewFlagSet("manual-add", flag.ContinueOnError)
	configPath := fs.String("config", "scheduler/config.json", "Path to config file")
	size := fs.Float64("size", 0, "Add size in base units (coin qty)")
	notional := fs.Float64("notional", 0, "Add size as USD notional (size = notional / price)")
	margin := fs.Float64("margin", 0, "Add size as USD margin (size = margin * leverage / price)")
	fillPrice := fs.Float64("fill-price", 0, "Fill price for --record-only (required when --record-only is set)")
	recordOnly := fs.Bool("record-only", false, "Register an existing same-side add fill without placing a new on-chain order")
	dryRun := fs.Bool("dry-run", false, "Print planned action without placing order or mutating state")

	args = reorderArgsForPositional(args, collectBoolFlagNames(fs))
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "Usage: go-trader manual-add <strategy-id> [--size N | --notional N | --margin N] [--record-only --size N --fill-price P] [flags]")
		return 2
	}
	strategyID := fs.Arg(0)

	cfg, err := LoadConfig(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to load config: %v\n", err)
		return 1
	}
	applyProcessVenueWritePolicy(cfg)
	startHLReadsForCommand(cfg)
	sc, ok := findManualStrategy(cfg, strategyID)
	if !ok {
		return 1
	}
	if !*recordOnly {
		if err := manualPaperVenueActionRefusal(sc, "manual-add"); err != nil {
			fmt.Fprintln(os.Stderr, err.Error())
			return manualCoreExitCode(err)
		}
	}

	var admission *manualEntryAdmission
	if !*dryRun && !*recordOnly {
		admission, err = admitManualEntry(cfg, strategyID)
		if err != nil {
			fmt.Fprintf(os.Stderr, "manual-add held: %v\n", err)
			return 1
		}
		defer admission.Release()
	}

	stateDB, err := openToolStateStore(cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to open state DB: %v\n", err)
		return 1
	}
	defer stateDB.Close()
	if err := admission.attachStore(stateDB); err != nil {
		fmt.Fprintf(os.Stderr, "manual-add held: %v\n", err)
		return 1
	}

	addDeps := newCLIManualEntryDeps(cfg, stateDB, nil, admission)
	addDeps.tuningHold = tuningActivationEntryHold(*configPath)
	res, coreErr := manualAddCore(addDeps, sc, manualAddInputs{
		StrategyID: strategyID,
		Size:       *size,
		Notional:   *notional,
		Margin:     *margin,
		RecordOnly: *recordOnly,
		FillPrice:  *fillPrice,
		DryRun:     *dryRun,
	})
	return printManualCoreOutcome(res, coreErr)
}

func runManualClose(args []string) int {
	fs := flag.NewFlagSet("manual-close", flag.ContinueOnError)
	configPath := fs.String("config", "scheduler/config.json", "Path to config file")
	qty := fs.Float64("qty", 0, "Quantity to close in base units (0 = full position)")
	dryRun := fs.Bool("dry-run", false, "Print planned action without placing order or mutating state")

	args = reorderArgsForPositional(args, collectBoolFlagNames(fs))

	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "Usage: go-trader manual-close <strategy-id> [--qty N] [--dry-run]")
		return 2
	}
	strategyID := fs.Arg(0)

	cfg, err := LoadConfig(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to load config: %v\n", err)
		return 1
	}
	applyProcessVenueWritePolicy(cfg)
	startHLReadsForCommand(cfg)

	sc, ok := findManualStrategy(cfg, strategyID)
	if !ok {
		return 1
	}
	if err := manualPaperVenueActionRefusal(sc, "manual-close"); err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		return manualCoreExitCode(err)
	}

	stateDB, err := openToolStateStore(cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to open state DB: %v\n", err)
		return 1
	}
	defer stateDB.Close()

	notifier, closeNotifier := buildNotifierFromConfig(cfg)
	defer closeNotifier()

	res, coreErr := manualCloseCore(newCLIManualCoreDeps(cfg, stateDB, notifier), sc, manualCloseInputs{
		StrategyID: strategyID,
		Qty:        *qty,
		DryRun:     *dryRun,
	})
	return printManualCoreOutcome(res, coreErr)
}

func runForceClose(args []string) int {
	return runForceCloseWithClosers(args, defaultHyperliquidForceCloseCloser, defaultHyperliquidSizedCloser)
}

func runForceCloseWithClosers(args []string, closer HyperliquidLiveCloser, sizedCloser hlSizedCloser) int {
	fs := flag.NewFlagSet("force-close", flag.ContinueOnError)
	configPath := fs.String("config", "scheduler/config.json", "Path to config file")
	qty := fs.Float64("qty", 0, "Quantity to close in base units (0 = full strategy position)")
	dryRun := fs.Bool("dry-run", false, "Print planned action without placing order or mutating state")

	args = reorderArgsForPositional(args, collectBoolFlagNames(fs))

	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "Usage: go-trader force-close <strategy-id> [--qty N] [--dry-run]")
		return 2
	}
	strategyID := fs.Arg(0)

	cfg, err := LoadConfig(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to load config: %v\n", err)
		return 1
	}
	applyProcessVenueWritePolicy(cfg)
	startHLReadsForCommand(cfg)

	sc, sym, ok := findForceCloseStrategy(cfg, strategyID)
	if !ok {
		return 1
	}
	if err := manualPaperVenueActionRefusal(sc, "force-close"); err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		return manualCoreExitCode(err)
	}

	stateDB, err := openToolStateStore(cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to open state DB: %v\n", err)
		return 1
	}
	defer stateDB.Close()

	deps := newCLIManualCoreDeps(cfg, stateDB, nil)
	deps.closer = closer
	deps.sizedCloser = sizedCloser
	res, coreErr := forceCloseCore(deps, sc, sym, forceCloseInputs{
		StrategyID: strategyID,
		Qty:        *qty,
		DryRun:     *dryRun,
	})
	return printManualCoreOutcome(res, coreErr)
}

func printManualCoreOutcome(res *manualCoreResult, err error) int {
	if res != nil {
		for _, l := range res.lines {
			if l.stderr {
				fmt.Fprintln(os.Stderr, l.text)
			} else {
				fmt.Println(l.text)
			}
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		return manualCoreExitCode(err)
	}
	return 0
}

// staleManualActionMaxAge bounds how long a queued action that keeps failing to
// apply may stay in the table. The guard on the protection sync reads the same
// table, so an unbounded row would suppress stop-loss and take-profit placement
// for an open position forever. The bound only ever ends a row whose apply has
// already failed, so a row that recovers still applies.
const staleManualActionMaxAge = time.Hour

// manualActionRetryExpired reports whether a failing action has outlived the
// retry bound. A row with no readable insert time never expires, so a parse
// failure keeps the conservative retry behaviour.
func manualActionRetryExpired(a PendingManualAction, now time.Time) bool {
	if a.CreatedAt.IsZero() {
		return false
	}
	return now.Sub(a.CreatedAt) > staleManualActionMaxAge
}

type manualAlert struct {
	sc     StrategyConfig
	ss     *StrategyState
	trades int
	rows   []Trade
}

// drainPendingManualActions applies every queued action and records its
// acknowledgement against the scope that owns it. The acknowledgement is
// deleted by the transaction that persists the effect, so a failed action is
// never removed by a later success in this file or in the other one.
func drainPendingManualActions(state *AppState, cfg *Config, store *StateStore) ([]manualAlert, []string) {
	if store == nil {
		return nil, nil
	}
	actions, err := store.LoadPendingManualActions()
	if err != nil {
		fmt.Printf("[manual] failed to load pending actions: %v\n", err)
		return nil, nil
	}
	if len(actions) == 0 {
		return nil, nil
	}

	scByID := make(map[string]StrategyConfig, len(cfg.Strategies))
	for _, sc := range cfg.Strategies {
		scByID[sc.ID] = sc
	}

	applied := make(map[string]*manualAlert)
	var order []string
	appliedPartitions := make(map[RiskPartition]bool)
	appliedAny := false
	var criticals []string
	for _, a := range actions {
		role := a.SourceRole
		if role == "" {
			role = storageRolePrimary
		}
		if store.manualActionApplied(role, a.ID) {
			continue
		}
		part, mapped := store.partitionForStrategy(a.StrategyID)
		if !mapped {
			if store.Split() {
				fmt.Printf("[manual] action %d (%s %s) names no configured strategy; leaving it queued in the %s state file\n", a.ID, a.Action, a.StrategyID, role)
				continue
			}
			part = livePartition
		}
		var historyBefore int
		if applyState := state.Strategies[a.StrategyID]; applyState != nil {
			historyBefore = len(applyState.TradeHistory)
		}
		endDefer := func() {}
		if applyState := state.Strategies[a.StrategyID]; applyState != nil {
			endDefer = deferHLTradePersist(applyState)
		}
		actionCriticals, err := applyManualActionWithCriticals(state, cfg, scByID, a)
		endDefer()
		if err != nil {
			if !manualActionRetryExpired(a, time.Now().UTC()) {
				fmt.Printf("[manual] failed to apply action %d (%s %s): %v\n", a.ID, a.Action, a.StrategyID, err)
				continue
			}
			msg := fmt.Sprintf("CRITICAL: [%s] %s: queued manual action %d (%s) has failed to apply for longer than %s (%v) and is being acknowledged so it stops suppressing reduce-only protection placement for this symbol. Any order the action was to adopt may be resting untracked; verify the open orders on Hyperliquid and reconcile.",
				a.StrategyID, a.Symbol, a.ID, a.Action, staleManualActionMaxAge, err)
			fmt.Printf("[manual] %s\n", msg)
			criticals = append(criticals, msg)
			store.recordAppliedManualAction(a.StrategyID, role, a.ID)
			appliedPartitions[part] = true
			appliedAny = true
			continue
		}
		criticals = append(criticals, actionCriticals...)
		store.recordAppliedManualAction(a.StrategyID, role, a.ID)
		appliedPartitions[part] = true
		appliedAny = true
		booked := drainedPublicRows(state.Strategies[a.StrategyID], historyBefore)
		if len(booked) == 0 {
			continue
		}
		ma := applied[a.StrategyID]
		if ma == nil {
			ma = &manualAlert{sc: scByID[a.StrategyID], ss: state.Strategies[a.StrategyID]}
			applied[a.StrategyID] = ma
			order = append(order, a.StrategyID)
		}
		ma.rows = append(ma.rows, booked...)
		ma.trades = len(ma.rows)
	}

	// Persist at once so an on-chain fill is durable before the cycle runs.
	if appliedAny {
		if !store.Split() {
			for part, saveErr := range store.SaveAll(state) {
				if saveErr != nil {
					fmt.Printf("[manual] failed to persist drained actions for the %s scope: %v\n", partitionLabel(part), saveErr)
				}
			}
		} else {
			for _, part := range sortedAppliedPartitions(appliedPartitions) {
				if saveErr := store.SavePartition(state, part); saveErr != nil {
					fmt.Printf("[manual] failed to persist drained actions for the %s scope: %v\n", partitionLabel(part), saveErr)
				}
			}
		}
	}

	alerts := make([]manualAlert, 0, len(order))
	for _, id := range order {
		alerts = append(alerts, *applied[id])
	}
	return alerts, criticals
}

func drainedPublicRows(ss *StrategyState, before int) []Trade {
	if ss == nil || before < 0 || before >= len(ss.TradeHistory) {
		return nil
	}
	return hyperliquidPublicTradeAlertRows(ss.TradeHistory[before:])
}

type manualDrainReport struct {
	sc   StrategyConfig
	rows []Trade
}

func foldManualDrainTrades(reports []manualDrainReport, notifier *MultiNotifier, totalTrades *int, channelTrades map[string]int, channelTradeDetails map[string][]string) map[string]bool {
	drained := make(map[string]bool)
	for _, report := range reports {
		if len(report.rows) == 0 {
			continue
		}
		chKey := notifier.resolveChannelKey(report.sc.Platform, report.sc.Type, isLiveArgs(report.sc.Args), report.sc.PaperSource)
		if chKey == "" {
			continue
		}
		drained[chKey] = true
		*totalTrades += len(report.rows)
		channelTrades[chKey] += len(report.rows)
		key := chKey + "|" + extractAsset(report.sc)
		for _, row := range report.rows {
			channelTradeDetails[key] = append(channelTradeDetails[key], hlStepTradeLine(report.sc, row))
		}
	}
	return drained
}

func summaryChannelActive(notifier *MultiNotifier, chKey string, due []StrategyConfig, drained map[string]bool) bool {
	if drained[chKey] {
		return true
	}
	for _, sc := range due {
		if notifier.resolveChannelKey(sc.Platform, sc.Type, isLiveArgs(sc.Args), sc.PaperSource) == chKey {
			return true
		}
	}
	return false
}

func applyManualAction(state *AppState, cfg *Config, scByID map[string]StrategyConfig, a PendingManualAction) error {
	_, err := applyManualActionWithCriticals(state, cfg, scByID, a)
	return err
}

func applyManualActionWithCriticals(state *AppState, cfg *Config, scByID map[string]StrategyConfig, a PendingManualAction) ([]string, error) {
	var (
		criticals []string
		err       error
	)
	var ss *StrategyState
	if state != nil {
		ss = state.Strategies[a.StrategyID]
	}
	mutatePaperPerpsBook(ss, a.Symbol, func() {
		criticals, err = applyManualActionWithCriticalsInner(state, cfg, scByID, a)
	})
	return criticals, err
}

func applyManualActionWithCriticalsInner(state *AppState, cfg *Config, scByID map[string]StrategyConfig, a PendingManualAction) ([]string, error) {
	sc, hasSC := scByID[a.StrategyID]
	if !hasSC {
		return nil, fmt.Errorf("strategy %q not found in config", a.StrategyID)
	}
	if err := validatePendingManualActionStrategy(sc, a); err != nil {
		return nil, err
	}

	ss := state.Strategies[a.StrategyID]
	if ss == nil {
		return nil, fmt.Errorf("strategy state for %q not found", a.StrategyID)
	}

	now := a.CreatedAt
	if now.IsZero() {
		now = time.Now().UTC()
	}

	switch a.Action {
	case "open":
		if _, exists := ss.Positions[a.Symbol]; exists {
			return nil, fmt.Errorf("position already open for %s/%s; close it first", a.StrategyID, a.Symbol)
		}
		pos := &Position{
			Symbol:                          a.Symbol,
			Quantity:                        a.Quantity,
			InitialQuantity:                 a.Quantity,
			AvgCost:                         a.FillPrice,
			EntryATR:                        a.EntryATR,
			Side:                            a.Side,
			Multiplier:                      1,
			Leverage:                        sc.Leverage,
			OwnerStrategyID:                 a.StrategyID,
			OpenedAt:                        now,
			StopLossOID:                     a.StopLossOID,
			StopLossTriggerPx:               a.StopLossTriggerPx,
			TPOIDs:                          a.TPOIDs,
			RatchetFallbackNormalizePending: a.RatchetFallbackNormalizePending,
		}
		pos.RegimeSnapshots = cloneRegimeSnapshots(a.RegimeSnapshots)
		pos.RegimeOverrideAtOpen = cloneRegimeOverrideApplied(a.RegimeOverride)
		if a.RegimeSnapshots != nil {
			payload := RegimePayload{MultiMode: true, Windows: a.RegimeSnapshots}
			pos.RegimeWindows = payload.WindowLabels()
			pos.Regime = payload.Label(resolveStrategyRegimeWindow(sc, "gate", cfg.Regime), cfg.Regime)
		}
		pos.ATRMethodAtOpen = normalizeATRMethod(a.ATRMethod)
		if pos.ATRMethodAtOpen == "" {
			pos.ATRMethodAtOpen = resolveATRMethod(sc, cfg)
		}
		pos.TradePositionID = newTradePositionID(a.StrategyID, a.Symbol, now)
		var criticals []string
		if why := bindManualStopOverride(pos, a); why != "" {
			fmt.Printf("[manual] %s\n", why)
			criticals = append(criticals, why)
		}
		admitLiveATRStopAtOpen(sc, pos.ATRMethodAtOpen, pos)
		if paperSimQueueProofHolds(sc, a, "") {
			pos.PaperSimProof = paperSimPositionProofJSON(pos.TradePositionID)
		}
		ss.Positions[a.Symbol] = pos

		trade := Trade{
			Timestamp:         now,
			StrategyID:        a.StrategyID,
			Symbol:            a.Symbol,
			Side:              openTradeSide(a.Side),
			Quantity:          a.Quantity,
			Price:             a.FillPrice,
			Value:             a.Quantity * a.FillPrice,
			TradeType:         "perps",
			Details:           fmt.Sprintf("manual open %s %s @ $%.4f", a.Side, a.Symbol, a.FillPrice),
			PositionID:        pos.TradePositionID,
			ExchangeOrderID:   a.ExchangeOrderID,
			ExchangeFee:       a.FillFee,
			FeeSource:         FeeSourceUserFills,
			PnLGross:          true,
			EntryATR:          a.EntryATR,
			StopLossOID:       a.StopLossOID,
			StopLossTriggerPx: a.StopLossTriggerPx,
			TPOIDs:            cloneInt64s(a.TPOIDs),
			Manual:            true,
		}
		recordPositionOpen(ss, sc, &trade, pos)
		ss.Cash -= a.FillFee
		fmt.Printf("[manual] applied open: %s %s %.6f %s @ $%.4f\n",
			a.StrategyID, a.Side, a.Quantity, a.Symbol, a.FillPrice)
		if o := pos.StopOverride; o.boundTo(pos) && bookStopOverrideFill(ss, a.Symbol, nil) {
			fmt.Printf("[manual] applied percent stop fill: %s %s %.6f @ $%.4f (order %d)\n", a.StrategyID, a.Symbol, o.FillQty, o.FillAvgPx, o.StopOrderID)
		}
		return criticals, nil

	case "close":
		if a.ExchangeOrderID != "" && strategyHasCloseTradeForOID(ss, a.ExchangeOrderID) {
			if sc.Type != "manual" {
				if pos, ok := ss.Positions[a.Symbol]; ok && pos != nil {
					clearForceCloseCanceledProtectionOIDs(pos, a.StopLossOID, a.TPOIDs)
				}
			}
			fmt.Printf("[manual] skipped duplicate close: %s %s oid=%s already booked\n",
				a.StrategyID, a.Symbol, a.ExchangeOrderID)
			return nil, nil
		}
		pos, exists := ss.Positions[a.Symbol]
		if !exists || pos == nil {
			return nil, fmt.Errorf("no open position for %s/%s", a.StrategyID, a.Symbol)
		}
		if !manualPositionOwnedByStrategy(pos, a.StrategyID) {
			return nil, fmt.Errorf("position %s/%s is owned by %q, not %q", a.StrategyID, a.Symbol, pos.OwnerStrategyID, a.StrategyID)
		}
		closedFull := a.IsFullClose || pos.Quantity-a.Quantity <= 1e-9
		if closedFull && a.StopOverride.boundTo(pos) {
			pos.StopOverride = a.StopOverride
		}
		keepSimProof := paperSimPositionProofHolds(sc, pos) && paperSimQueueProofHolds(sc, a, pos.TradePositionID)
		side := closeTradeSide(pos.Side)
		closeLabel := operatorCloseLabel(sc)
		closeFeeSource := FeeSourceUserFills
		if portfolioScopeFor(sc) != ScopeLive {
			closeFeeSource = FeeSourceModeled
		}

		trade := Trade{
			Timestamp:       now,
			StrategyID:      a.StrategyID,
			Symbol:          a.Symbol,
			Side:            side,
			Quantity:        a.Quantity,
			Price:           a.FillPrice,
			Value:           a.Quantity * a.FillPrice,
			TradeType:       manualCloseTradeType(pos),
			Details:         fmt.Sprintf("%s %s @ $%.4f | PnL=$%.2f", closeLabel, a.Symbol, a.FillPrice, a.RealizedPnL),
			PositionID:      ensurePositionTradeID(a.StrategyID, a.Symbol, pos),
			ExchangeOrderID: a.ExchangeOrderID,
			ExchangeFee:     a.FillFee,
			FeeSource:       closeFeeSource,
			IsClose:         true,
			RealizedPnL:     a.RealizedPnL + a.FillFee,
			PnLGross:        true,
			Manual:          sc.Type == "manual",
		}
		RecordTrade(ss, trade)
		if sc.Type != "manual" {
			recordPositionTradeResult(ss, pos, a.RealizedPnL)
		}
		ss.Cash += a.RealizedPnL

		if closedFull {
			recordClosedPosition(ss, pos, a.FillPrice, a.RealizedPnL, operatorCloseReason(sc), now)
			delete(ss.Positions, a.Symbol)
			clearHLPerpsPositionAlertThrottles(ss, a.Symbol)
		} else {
			preReduceQty := pos.Quantity
			preReduceBasis := pos.HedgePrimaryQtyBasis
			pos.Quantity -= a.Quantity
			if !keepSimProof {
				pos.PaperSimProof = ""
			}
			if sc.Type != "manual" {
				clearForceCloseCanceledProtectionOIDs(pos, a.StopLossOID, a.TPOIDs)
			}
			if pos.isHedgeLeg() {
				pos.HedgePrimaryQtyBasis = hedgeBasisAfterPartialReduce(preReduceBasis, preReduceQty, pos.Quantity)
			}
		}
		fmt.Printf("[manual] applied %s: %s %.6f %s @ $%.4f | PnL=$%.2f\n",
			closeLabel, a.StrategyID, a.Quantity, a.Symbol, a.FillPrice, a.RealizedPnL)

	case "add":
		pos, exists := ss.Positions[a.Symbol]
		if !exists || pos == nil {
			return nil, fmt.Errorf("no open position for %s/%s; open one first", a.StrategyID, a.Symbol)
		}
		if !manualPositionOwnedByStrategy(pos, a.StrategyID) {
			return nil, fmt.Errorf("position %s/%s is owned by %q, not %q", a.StrategyID, a.Symbol, pos.OwnerStrategyID, a.StrategyID)
		}
		if a.Side != "" && a.Side != pos.Side {
			return nil, fmt.Errorf("scale-in side %q does not match open position side %q for %s/%s", a.Side, pos.Side, a.StrategyID, a.Symbol)
		}
		keepSimProof := paperSimPositionProofHolds(sc, pos) && paperSimQueueProofHolds(sc, a, pos.TradePositionID)
		applyScaleIn(pos, a.Quantity, a.FillPrice)
		if !keepSimProof {
			pos.PaperSimProof = ""
		}
		trade := Trade{
			Timestamp:       now,
			StrategyID:      a.StrategyID,
			Symbol:          a.Symbol,
			Side:            openTradeSide(pos.Side),
			Quantity:        a.Quantity,
			Price:           a.FillPrice,
			Value:           a.Quantity * a.FillPrice,
			TradeType:       scaleInTradeType,
			Details:         fmt.Sprintf("manual scale-in %s %s @ $%.4f (add #%d, new qty %.6f, avg $%.4f)", pos.Side, a.Symbol, a.FillPrice, pos.ScaleInCount, pos.Quantity, pos.AvgCost),
			PositionID:      ensurePositionTradeID(a.StrategyID, a.Symbol, pos),
			ExchangeOrderID: a.ExchangeOrderID,
			ExchangeFee:     a.FillFee,
			FeeSource:       FeeSourceUserFills,
			PnLGross:        true,
			IsClose:         false,
			Manual:          true,
		}
		trade.Regime = pos.Regime
		trade.EntryATR = pos.EntryATR
		RecordTrade(ss, trade)
		ss.Cash -= a.FillFee
		fmt.Printf("[manual] applied scale-in: %s +%.6f %s @ $%.4f (new qty %.6f, avg $%.4f)\n",
			a.StrategyID, a.Quantity, a.Symbol, a.FillPrice, pos.Quantity, pos.AvgCost)

	case "update-sl":
		pos, exists := ss.Positions[a.Symbol]
		if !exists || pos == nil {
			return nil, fmt.Errorf("no open position for %s/%s", a.StrategyID, a.Symbol)
		}
		if !manualPositionOwnedByStrategy(pos, a.StrategyID) {
			return nil, fmt.Errorf("position %s/%s is owned by %q, not %q", a.StrategyID, a.Symbol, pos.OwnerStrategyID, a.StrategyID)
		}
		pos.StopLossOID = a.StopLossOID
		pos.StopLossTriggerPx = a.StopLossTriggerPx
		pos.PaperSimProof = ""
		if pos.StopOverride != nil && a.StopLossOID > 0 && a.StopLossTriggerPx > 0 {
			pos.StopOverride = pos.StopOverride.operatorEdited(pos, "", "")
		}
		noteMovedStopTrigger(pos)
		fmt.Printf("[manual] applied update-sl: %s %s stop-loss -> $%.4f (OID=%d)\n",
			a.StrategyID, a.Symbol, a.StopLossTriggerPx, a.StopLossOID)

	case "cancel-sl":
		pos, exists := ss.Positions[a.Symbol]
		if !exists || pos == nil {
			return nil, fmt.Errorf("no open position for %s/%s", a.StrategyID, a.Symbol)
		}
		if !manualPositionOwnedByStrategy(pos, a.StrategyID) {
			return nil, fmt.Errorf("position %s/%s is owned by %q, not %q", a.StrategyID, a.Symbol, pos.OwnerStrategyID, a.StrategyID)
		}
		clearRecordedStopLoss(pos)
		if pos.StopOverride != nil && a.StopOverride != nil {
			pos.StopOverride = pos.StopOverride.operatorEdited(pos, stopHoldOperatorCancelled, "the operator cancelled the stop")
		}
		pos.PaperSimProof = ""
		fmt.Printf("[manual] applied cancel-sl: %s %s (stop-loss removed)\n",
			a.StrategyID, a.Symbol)

	case "restore-tp":
		pos, exists := ss.Positions[a.Symbol]
		if !exists || pos == nil {
			fmt.Printf("[manual] skipped stale restore-tp: %s %s has no open position in the book\n",
				a.StrategyID, a.Symbol)
			return nil, nil
		}
		if !manualPositionOwnedByStrategy(pos, a.StrategyID) {
			msg := fmt.Sprintf("CRITICAL: [%s] %s: the restored take-profit orders %v cannot be adopted — the book now records owner %q, not %q. Adopting them would attach the orders to another strategy's position, so the row is acknowledged; the restored reduce-only orders may be resting untracked. Verify the open orders on Hyperliquid and reconcile.",
				a.StrategyID, a.Symbol, a.TPOIDs, pos.OwnerStrategyID, a.StrategyID)
			fmt.Printf("[manual] %s\n", msg)
			return []string{msg}, nil
		}
		if a.PositionID != "" && pos.TradePositionID != "" && pos.TradePositionID != a.PositionID {
			fmt.Printf("[manual] skipped stale restore-tp: %s %s names trade position %q, the book now holds %q\n",
				a.StrategyID, a.Symbol, a.PositionID, pos.TradePositionID)
			return nil, nil
		}
		pos.PaperSimProof = ""
		conflicts := adoptRestoredTakeProfits(pos, a)
		fmt.Printf("[manual] applied restore-tp: %s %s take-profit OIDs -> %v (armed %v)\n",
			a.StrategyID, a.Symbol, pos.TPOIDs, pos.TPArmedTiers)
		var criticals []string
		for _, conflict := range conflicts {
			msg := fmt.Sprintf("CRITICAL: [%s] %s: the restored take-profit could not be adopted — %s. A restored reduce-only order may be resting untracked; verify the open orders on Hyperliquid and reconcile.",
				a.StrategyID, a.Symbol, conflict)
			fmt.Printf("[manual] %s\n", msg)
			criticals = append(criticals, msg)
		}
		return criticals, nil

	default:
		return nil, fmt.Errorf("unknown action %q", a.Action)
	}
	return nil, nil
}

func findManualStrategy(cfg *Config, id string) (StrategyConfig, bool) {
	sc, err := lookupManualStrategy(cfg, id)
	if err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		return StrategyConfig{}, false
	}
	return sc, true
}

func findForceCloseStrategy(cfg *Config, id string) (StrategyConfig, string, bool) {
	sc, sym, err := lookupForceCloseStrategy(cfg, id)
	if err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		return StrategyConfig{}, "", false
	}
	return sc, sym, true
}

func hyperliquidSucceededCancelOIDs(result *HyperliquidCloseResult, requested []int64) []int64 {
	if result == nil || len(requested) == 0 {
		return nil
	}
	if len(result.CancelStopLossSucceededOIDs) > 0 {
		requestedSet := make(map[int64]struct{}, len(requested))
		for _, oid := range requested {
			if oid > 0 {
				requestedSet[oid] = struct{}{}
			}
		}
		var out []int64
		seen := make(map[int64]struct{}, len(result.CancelStopLossSucceededOIDs))
		for _, oid := range result.CancelStopLossSucceededOIDs {
			if oid <= 0 {
				continue
			}
			if _, ok := requestedSet[oid]; !ok {
				continue
			}
			if _, dup := seen[oid]; dup {
				continue
			}
			out = append(out, oid)
			seen[oid] = struct{}{}
		}
		return out
	}
	if result.CancelStopLossSucceeded && result.CancelStopLossError == "" {
		return cloneInt64s(requested)
	}
	return nil
}

func forceCloseCanceledProtectionSnapshot(pos *Position, canceledOIDs []int64) (int64, []int64) {
	if pos == nil || len(canceledOIDs) == 0 {
		return 0, nil
	}
	canceled := make(map[int64]struct{}, len(canceledOIDs))
	for _, oid := range canceledOIDs {
		if oid > 0 {
			canceled[oid] = struct{}{}
		}
	}
	var slOID int64
	if pos.StopLossOID > 0 {
		if _, ok := canceled[pos.StopLossOID]; ok {
			slOID = pos.StopLossOID
		}
	}
	var tpOIDs []int64
	for idx, oid := range pos.TPOIDs {
		if oid <= 0 {
			continue
		}
		if _, ok := canceled[oid]; !ok {
			continue
		}
		if tpOIDs == nil {
			tpOIDs = make([]int64, len(pos.TPOIDs))
		}
		tpOIDs[idx] = oid
	}
	return slOID, tpOIDs
}

func clearForceCloseCanceledProtectionOIDs(pos *Position, canceledSLOID int64, canceledTPOIDs []int64) {
	if pos == nil {
		return
	}
	if canceledSLOID > 0 && pos.StopLossOID == canceledSLOID {
		clearRecordedStopLoss(pos)
	}
	for idx, canceledOID := range canceledTPOIDs {
		if canceledOID <= 0 {
			continue
		}
		if idx >= len(pos.TPOIDs) || pos.TPOIDs[idx] != canceledOID {
			continue
		}
		pos.TPOIDs[idx] = 0
		if idx < len(pos.TPArmedTiers) {
			pos.TPArmedTiers[idx] = false
		}
	}
}

func validatePendingManualActionStrategy(sc StrategyConfig, a PendingManualAction) error {
	if sc.Type == "manual" {
		return nil
	}
	if a.Action == "close" && sc.Platform == "hyperliquid" && sc.Type == "perps" && hyperliquidIsLive(sc.Args) {
		return nil
	}
	if a.Action == "close" {
		return fmt.Errorf("strategy %q close action requires type=manual or live Hyperliquid perps (got platform=%q type=%q)", a.StrategyID, sc.Platform, sc.Type)
	}
	return fmt.Errorf("strategy %q is not type=manual", a.StrategyID)
}

func operatorCloseLabel(sc StrategyConfig) string {
	if sc.Type == "perps" {
		return "force close"
	}
	return "manual close"
}

func operatorCloseReason(sc StrategyConfig) string {
	if sc.Type == "perps" {
		return "force_close"
	}
	return "manual_close"
}

func collectBoolFlagNames(fs *flag.FlagSet) map[string]bool {
	out := map[string]bool{}
	fs.VisitAll(func(f *flag.Flag) {
		type boolFlag interface{ IsBoolFlag() bool }
		if bf, ok := f.Value.(boolFlag); ok && bf.IsBoolFlag() {
			out[f.Name] = true
		}
	})
	return out
}

func reorderArgsForPositional(args []string, boolFlags map[string]bool) []string {
	var flagArgs, positional []string
	i := 0
	for i < len(args) {
		a := args[i]
		if a == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if len(a) > 1 && strings.HasPrefix(a, "-") {
			flagArgs = append(flagArgs, a)
			if strings.Contains(a, "=") {
				i++
				continue
			}
			name := strings.TrimLeft(a, "-")
			if !boolFlags[name] && i+1 < len(args) {
				flagArgs = append(flagArgs, args[i+1])
				i += 2
				continue
			}
			i++
			continue
		}
		positional = append(positional, a)
		i++
	}
	return append(flagArgs, positional...)
}

type manualMarkFetcher func(coins []string) (map[string]float64, error)

func resolveManualOpenOrderSize(sc StrategyConfig, size, notional, margin float64, fetch manualMarkFetcher) (float64, float64, error) {
	if size > 0 {
		return size, 0, nil
	}
	coin := hyperliquidConfiguredCoin(sc)
	if coin == "" {
		return 0, 0, fmt.Errorf("cannot determine HL coin for strategy %q (symbol=%q)", sc.ID, sc.Symbol)
	}
	marks, err := fetch([]string{coin})
	if err != nil {
		return 0, 0, fmt.Errorf("fetch HL mark for %s: %w", coin, err)
	}
	mark := marks[coin]
	if mark <= 0 {
		return 0, 0, fmt.Errorf("HL mark for %s missing or non-positive — cannot resolve --margin/--notional sizing", coin)
	}
	qty := resolveManualSize(size, notional, margin, mark, sc.Leverage)
	if qty <= 0 {
		return 0, mark, fmt.Errorf("resolved size is zero (size=%g notional=%g margin=%g mark=%g leverage=%g) — check --margin/--notional and strategy leverage", size, notional, margin, mark, sc.Leverage)
	}
	return qty, mark, nil
}

func resolveManualSize(size, notional, margin, price, leverage float64) float64 {
	if size > 0 {
		return size
	}
	if price <= 0 {
		return 0
	}
	if notional > 0 {
		return notional / price
	}
	if margin > 0 && leverage > 0 {
		return (margin * leverage) / price
	}
	return 0
}

func countSizingFlags(size, notional, margin float64) int {
	n := 0
	if size > 0 {
		n++
	}
	if notional > 0 {
		n++
	}
	if margin > 0 {
		n++
	}
	return n
}

func manualPositionOwnedByStrategy(pos *Position, strategyID string) bool {
	return pos == nil || pos.OwnerStrategyID == "" || pos.OwnerStrategyID == strategyID
}

func manualCloseIntentFraction(intentFullClose bool, closeQty, posQty float64) float64 {
	if intentFullClose {
		return 1.0
	}
	if posQty <= 0 {
		return 0
	}
	return closeQty / posQty
}

func hyperliquidCloseScopeStrategies(strategies []StrategyConfig) []StrategyConfig {
	out := make([]StrategyConfig, 0, len(strategies))
	for _, sc := range strategies {
		if isHLLiveReconcilable(sc) {
			out = append(out, sc)
		}
	}
	return out
}

func openTradeSide(posSide string) string {
	if posSide == "short" {
		return "sell"
	}
	return "buy"
}

func resolveManualRatchetRegimeLabel(sc StrategyConfig, cfg *Config, notifier *MultiNotifier) string {
	if cfg == nil || cfg.Regime == nil || !cfg.Regime.Enabled {
		return ""
	}
	if !strategyUsesTrailingTPRatchetClose(sc) || sc.TrailingStopATRMultRegime == nil || !sc.TrailingStopATRMultRegime.IsConfigured() {
		return ""
	}
	payload, err := resolveManualRegimePayload(sc, cfg)
	if err != nil {
		return ""
	}
	return payload.Label(resolveStrategyRegimeWindow(sc, "atr", cfg.Regime), cfg.Regime)
}

func manualRatchetOpeningTrailOrFallback(block *RegimeATRBlock, label string, fallbackMult float64) (float64, bool) {
	if block != nil && strings.TrimSpace(label) != "" {
		if mult, ok := resolveRegimeATR(*block, label); ok && mult > 0 {
			return mult, false
		}
	}
	if fallbackMult > 0 {
		return fallbackMult, true
	}
	return defaultManualStopLossATRMult, true
}

func runManualCloseEval(sc StrategyConfig, ss *StrategyState, cfg *Config, notifier *MultiNotifier, logger *StrategyLogger, feed *marketFeedContext) (*HyperliquidResult, float64, float64, bool, *stopATRRequest) {
	pos := ss.Positions[sc.Symbol]
	if pos == nil {
		return nil, 0, 0, true, nil
	}

	posCtx := positionCtxForCheck(sc, pos, cfg.Regime)
	result, _, price, ok := runHyperliquidCheck(&sc, feed.manualCheckPrices(), posCtx, cfg.Regime, resolveATRMethod(sc, cfg), notifier, logger, nil, feed)
	if !ok || result == nil {
		return nil, 0, 0, false, posCtx.StopATR
	}
	return result, result.CloseFraction, price, true, posCtx.StopATR
}

func resolveManualRegimePayload(sc StrategyConfig, cfg *Config) (RegimePayload, error) {
	if cfg == nil || cfg.Regime == nil || !cfg.Regime.Enabled {
		return RegimePayload{}, fmt.Errorf("regime processing is disabled")
	}
	if len(sc.Args) < 3 {
		sc.Args = []string{"no_edge", sc.Symbol, resolveManualATRTimeframe(sc)}
	}
	req, ok := strategyRegimeBundleRequest(sc, cfg.Regime)
	if !ok {
		return RegimePayload{}, fmt.Errorf("no regime bundle request")
	}
	if cfg.MarketFeed == "shared" || cfg.MarketFeed == "websocket" {
		if bundle, found := globalRegimeStore.manualBundle(req.Key, sc.ID); found && bundle != nil && bundle.Err == "" {
			maxAge := manualRegimeMaxAge(cfg, sc)
			age := time.Since(bundle.At)
			if age >= 0 && age <= maxAge {
				return bundle.Payload, nil
			}
		}
		return RegimePayload{}, fmt.Errorf("sealed market input unavailable for this manual action: market_feed %q forbids a private fetch, and the current cycle holds no fresh sealed regime bundle for this strategy", cfg.MarketFeed)
	}
	bundle, err := runRegimeBundleCheckFn(shutdownReadOnlyCtx, req, nil)
	if err != nil {
		return RegimePayload{}, err
	}
	return bundle.Payload, nil
}
