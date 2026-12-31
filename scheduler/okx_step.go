package main

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
)

type okxCheckFunc func(sc StrategyConfig, posCtx PositionCtx, logger *StrategyLogger) (res *OKXResult, signalStr string, price float64, ok bool)

type okxStepPosition struct {
	Ctx      PositionCtx
	Qty      float64
	Side     string
	AvgCost  float64
	Leverage float64
}

type okxStepContext struct {
	Cfg              *Config
	State            *AppState
	StratState       *StrategyState
	Store            *StateStore
	StratDB          *StateDB
	Mu               *sync.RWMutex
	Notifier         *MultiNotifier
	Logger           *StrategyLogger
	Prices           map[string]float64
	Risk             *scopeCycleRisk
	Scope            PortfolioScope
	PersistenceHold  bool
	Pos              okxStepPosition
	Cash             float64
	PoolBalanceKnown bool
	CashReconcile    bool
}

type okxStepResult struct {
	Trades int
	Detail string
}

func okxStepDirection(sc StrategyConfig) (allowsLong, allowsShort, ok bool) {
	switch sc.Type {
	case "spot":
		return true, false, true
	case "perps":
		return PerpsAllowsLong(sc), PerpsAllowsShort(sc), true
	}
	return false, false, false
}

func okxStepRefusal(c okxStepContext, sc StrategyConfig, check okxCheckFunc) string {
	if sc.Platform != "okx" {
		return "platform " + sc.Platform + " is not okx"
	}
	if _, _, ok := okxStepDirection(sc); !ok {
		return "strategy type " + sc.Type + " has no OKX direction rule (want spot or perps)"
	}
	switch {
	case check == nil:
		return "no check was supplied"
	case c.Cfg == nil, c.State == nil, c.StratState == nil, c.Store == nil, c.StratDB == nil, c.Mu == nil, c.Prices == nil, c.Risk == nil:
		return "the step context is missing its configuration, state, storage, lock, prices or partition risk"
	}
	return ""
}

func okxUsablePrice(p float64) bool {
	return p > 0 && !math.IsInf(p, 0)
}

func okxOrdinaryCheck(prices map[string]float64, cfg *Config, notifier *MultiNotifier) okxCheckFunc {
	return func(sc StrategyConfig, posCtx PositionCtx, logger *StrategyLogger) (*OKXResult, string, float64, bool) {
		return runOKXCheck(sc, prices, posCtx, cfg.Regime, resolveATRMethod(sc, cfg), notifier, logger)
	}
}

func runOKXStep(c okxStepContext, sc StrategyConfig, check okxCheckFunc) (out okxStepResult) {
	if why := okxStepRefusal(c, sc, check); why != "" {
		if c.Logger != nil {
			c.Logger.Error("OKX step refused for %s: %s", sc.ID, why)
		}
		return out
	}
	allowsLong, allowsShort, _ := okxStepDirection(sc)
	prices, cfg, notifier, logger := c.Prices, c.Cfg, c.Notifier, c.Logger
	okxPosCtx, okxPosQty, okxPosSide, okxAvgCost, okxPosLeverage := c.Pos.Ctx, c.Pos.Qty, c.Pos.Side, c.Pos.AvgCost, c.Pos.Leverage
	stratState, mu, sr, persistenceHold, stratScope := c.StratState, c.Mu, c.Risk, c.PersistenceHold, c.Scope
	store, stratDB, state := c.Store, c.StratDB, c.State
	okxCash, okxPoolBalanceKnown, okxCashReconcile := c.Cash, c.PoolBalanceKnown, c.CashReconcile
	var trades int
	var detail string
	if result, signalStr, price, ok := check(sc, okxPosCtx, logger); ok {
		if !okxIsLive(sc.Args) && okxStopWanted(sc) && okxPosQty > 0 {
			breached, fillPx, paperErr := okxPaperRestingStop(sc, stratState, mu, result.Symbol, okxCash, logger)
			if paperErr != nil {
				logger.Warn("OKX paper stop: %s held — %v", signalStr, paperErr)
				if result.CloseFraction == 0 && !result.CloseReduceOnly {
					result.Signal = 0
				}
			} else if breached {
				if okxPosSide == "short" {
					result.Signal = 1
				} else {
					result.Signal = -1
				}
				result.CloseFraction = 1
				price = fillPx
			}
		}
		validatedRegime := globalRegimeStore.PayloadForStrategy(sc, cfg.Regime)
		result.Regime = &validatedRegime
		prices[result.Symbol] = price
		storeRegime := globalRegimeStore.PayloadForStrategy(sc, cfg.Regime)
		result.Regime = &storeRegime
		decisionGate := closedBarGateViewFor(sc, result.StrategyDecisionFields, storeRegime, cfg.Regime)
		result.RegimeReadinessHold = regimeDependencyHold(sc, storeRegime, decisionGate.Regime, cfg.Regime, false)
		applyRegimeReadinessHold(result.RegimeReadinessHold, &result.Signal, &result.CloseFraction, okxPosQty, okxPosSide, allowsLong, allowsShort, logger)
		logClosedBarDecision(sc, result.StrategyDecisionFields, logger)
		if !decisionGate.Held {
			if gateRegime, regimeBlocked := applyRegimeGate(sc, decisionGate.Regime, cfg.Regime, okxPosQty); regimeBlocked {
				logger.Info("Regime gate: open signal blocked (%s)", regimeGateBlockDetail(gateRegime))
				result.Signal = 0
			}
		}
		hurstDecision := closedBarHurstGate(sc, decisionGate, cfg.Regime, stratState, mu, okxPosQty)
		if decisionGate.HoldReason != "" && pausedBlocksSignal(result.Signal, result.CloseFraction, okxPosQty, okxPosSide, allowsLong, allowsShort) {
			logger.Warn("Closed-bar decision: %s signal suppressed — %s (#1712)", signalStr, decisionGate.HoldReason)
			result.Signal = 0
		}
		if htfHeld, htfWhy := htfFilterHoldsSignal(sc, result.StrategyDecisionFields, result.Signal, result.CloseFraction, okxPosQty, okxPosSide, allowsLong, allowsShort); htfHeld {
			logHTFFilterHold(signalStr, htfWhy, logger)
			result.Signal = 0
		}
		applyChartPatternHTFGateHold(sc, result.Indicators, &result.Signal, &result.CloseFraction, okxPosQty, okxPosSide, allowsLong, allowsShort, signalStr, logger)
		if hurstDecision.Holds && pausedBlocksSignal(result.Signal, result.CloseFraction, okxPosQty, okxPosSide, allowsLong, allowsShort) {
			logger.Info("Hurst gate: %s signal suppressed — %s (#1411)", signalStr, hurstDecision.Detail)
			result.Signal = 0
		}
		if sc.Paused && pausedBlocksSignal(result.Signal, result.CloseFraction, okxPosQty, okxPosSide, allowsLong, allowsShort) {
			logger.Info("Paused: %s signal suppressed — position-increasing actions held while paused (#1150)", signalStr)
			result.Signal = 0
		}
		if sr.DailyLossEntriesHeld && pausedBlocksSignal(result.Signal, result.CloseFraction, okxPosQty, okxPosSide, allowsLong, allowsShort) {
			logger.Info("Daily loss limit: %s signal suppressed — entries held until UTC rollover (#1269)", signalStr)
			result.Signal = 0
		}
		if sr.NotionalBlocked && pausedBlocksSignal(result.Signal, result.CloseFraction, okxPosQty, okxPosSide, allowsLong, allowsShort) {
			logger.Warn("Notional cap: %s signal suppressed — new opens blocked, exits continue (#1344)", signalStr)
			result.Signal = 0
		}
		if why := sr.holdEntry(sc, result.Signal, result.CloseFraction, okxPosQty, okxPosSide, allowsLong, allowsShort); why != "" {
			logger.Warn("Price hold: %s signal suppressed — %s; closes, stops, ratchet and protection continue (#2329)", signalStr, why)
			result.Signal = 0
		}
		if persistenceHold && pausedBlocksSignal(result.Signal, result.CloseFraction, okxPosQty, okxPosSide, allowsLong, allowsShort) {
			logger.Warn("Persistence hold: %s signal suppressed — the %s scope has an unacknowledged state save failure, so no new exposure is taken; exits, stops, ratchet and protection continue (#1523)", signalStr, scopeLabel(stratScope))
			result.Signal = 0
		}
		if capBlocked, capWhy := exposureCapBlocksSignal(sr.ExposureCapStatus, extractAsset(sc), result.Signal, result.CloseFraction, okxPosQty, okxPosSide, allowsLong, allowsShort); capBlocked {
			logger.Warn("Exposure cap: %s signal suppressed — %s (#1270)", signalStr, capWhy)
			result.Signal = 0
		}
		entryAdm := admitClosedBarEntry(sc, stratState, mu, result.Symbol, result.StrategyDecisionFields, result.Signal, result.CloseFraction, okxPosQty, okxPosSide, tradingNow())
		if !entryAdm.Applies && okxStopWanted(sc) {
			entryAdm = admitOKXStopEntry(sc, stratState, result.Symbol, result.Signal, result.CloseFraction, okxPosQty, okxPosSide, tradingNow())
		}
		logEntryAdmission(entryAdm, signalStr, logger)
		applyEntryAdmission(entryAdm, &result.Signal, &result.CloseFraction)
		result.CloseReduceOnly = entryAdm.CloseOnly
		if okxIsLive(sc.Args) && stratState.OKXProtection.holdsNewExposure() && result.Signal != 0 && result.CloseFraction == 0 && !result.CloseReduceOnly {
			logger.Warn("OKX stop: %s held — protection %s is unresolved", signalStr, stratState.OKXProtection.AlgoClientID)
			result.Signal = 0
		}
		var paperStop okxStopGeometryResult
		if !okxIsLive(sc.Args) && okxStopWanted(sc) && result.Signal != 0 && okxPosQty == 0 && result.CloseFraction == 0 && !result.CloseReduceOnly {
			atr := indicatorsATRValue(result.Indicators)
			sizing := withEntrySizeMult(PerpsSizingFor(sc, price, atr), hurstDecision.OpenSizeMult())
			size, sizeOK, reason := perpsLiveOrderSize(result.Signal, price, okxCash, okxPosQty, okxAvgCost, sizing, okxPosSide, EffectiveDirection(sc), result.CloseFraction)
			if !sizeOK {
				logger.Warn("OKX paper stop: %s held: %s", signalStr, reason)
				result.Signal = 0
			} else {
				var err error
				result.PaperOpenQty, paperStop, err = okxPlanPaperOpen(sc, result.Symbol, signalTargetSide(result.Signal), size, ApplyAdverseSlippage(price, result.Signal > 0), atr, okxCash)
				if err != nil {
					logger.Warn("OKX paper stop: %s held: %v", signalStr, err)
					result.Signal = 0
				}
			}
		}
		mu.Lock()
		syncStrategyRegimeState(stratState, storeRegime, cfg.Regime)
		mu.Unlock()
		var execResult *OKXExecuteResult
		var okxEntryIntent *entryIntent
		liveExecFailed := false
		if okxIsLive(sc.Args) && result.Signal != 0 && entryAdm.admitted() {
			in, reserveErr := reserveLiveEntryIntent(store, sc, stratState, mu, entryAdm, entryProviderOKX, entryIntentRequest{Kind: entryAdm.Kind.String(), Signal: result.Signal, PrevPosQty: okxPosQty, PrevPosSide: okxPosSide, PrevAvgCost: okxAvgCost, Price: price, EntryATR: indicatorsATRValue(result.Indicators)}, tradingNow())
			if reserveErr != nil {
				logger.Warn("Closed-bar entry: %s held — the live attempt could not be saved before sending: %v (#1769)", signalStr, reserveErr)
				liveExecFailed = true
			} else {
				okxEntryIntent = in
				result.EntrySubmitGate = okxEntrySubmitGateFor(store, stratState, mu, in)
			}
		}
		if okxIsLive(sc.Args) && result.Signal != 0 && !liveExecFailed {
			closing := okxStopWanted(sc) && okxPosQty > 0 && signalTargetSide(result.Signal) != okxPosSide
			if closing && stratState.OKXProtection.unresolved() {
				var size *float64
				if result.CloseFraction > 0 && result.CloseFraction < 1 {
					requested := okxPosQty * result.CloseFraction
					size = &requested
				}
				mu.RLock()
				before := len(stratState.TradeHistory)
				mu.RUnlock()
				if _, err := submitOKXProtectedClose(store, sc, stratState, mu, size, false, notifier, logger); err != nil {
					logger.Warn("OKX protected close: %v", err)
				} else {
					reconcileOKXProtection(store, sc, stratState, mu, notifier, logger)
				}
				mu.RLock()
				out.Trades = len(stratState.TradeHistory) - before
				if out.Trades > 0 {
					last := stratState.TradeHistory[len(stratState.TradeHistory)-1]
					out.Detail = fmt.Sprintf("[%s] LIVE %s %s @ $%s", sc.ID, signalStr, result.Symbol, formatSignalPrice(last.Price))
				}
				mu.RUnlock()
				return out
			}
			if closing {
				result.CloseReduceOnly = true
			}
			er, ok2 := runOKXExecuteOrder(sc, result, price, okxCash, okxPoolBalanceKnown, okxCashReconcile, okxPosQty, okxPosSide, okxAvgCost, okxPosLeverage, hurstDecision, notifier, logger)
			if ok2 {
				execResult = er
			} else {
				liveExecFailed = true
				outcome, outcomeDetail := okxExecuteOutcome(er)
				finishFailedLiveEntry(store, sc, stratState, mu, okxEntryIntent, result.OrderSubmitted, outcome, outcomeDetail, notifier, logger)
			}
		}
		if !liveExecFailed {
			var cashAlert string
			mu.Lock()
			entryAt := len(stratState.TradeHistory)
			endEntryBooking := beginEntryBookingLocked(stratState, entryAdm, okxEntryIntent)
			trades, detail, cashAlert = executeOKXResult(sc, stratState, stratDB, result, execResult, signalStr, price, cfg.Regime, cfg, hurstDecision, logger)
			if paperStop.Trigger != "" && trades > 0 {
				if pos := stratState.Positions[result.Symbol]; pos != nil {
					pos.StopLossTriggerPx, _ = strconv.ParseFloat(paperStop.Trigger, 64)
					pos.StopLossHighWaterPx, _ = strconv.ParseFloat(paperStop.HighWater, 64)
				}
			}
			finishEntryBookingLocked(store, stratState, entryAdm, okxEntryIntent, entryAt, endEntryBooking(), okxEntryEvidence(execResult), logger)
			mu.Unlock()
			if okxIsLive(sc.Args) && okxEntryIntent != nil && execResult != nil && confirmOKXEntryFill(execResult) == nil && okxStopWanted(sc) {
				armOKXStopAfterEntry(store, sc, stratState, mu, okxEntryIntent, execResult.Execution.Fill, notifier, logger)
			}
			if cashAlert != "" {
				notifySpotLiveCashOverBudget(notifier, cashAlert)
				mu.RLock()
				ids, _ := collectCashReconcileRequiredSnapshots(state)
				mu.RUnlock()
				globalSpotCashReconcileReminder.MarkNotified(strings.Join(ids, ","), tradingNow().UTC())
			}
		}
	}
	out.Trades, out.Detail = trades, detail
	return out
}
