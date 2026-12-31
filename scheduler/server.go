package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type StatusServer struct {
	state            *AppState
	mu               *sync.RWMutex
	statusToken      string
	priceSymbols     []string
	futuresSymbols   []string
	hlPerpsCoins     []string
	okxPerpsCoins    []string
	stateDB          *StateStore
	now              func() time.Time
	candles          *candleService
	tuning           *tuningRunManager
	tuningActivation *tuningActivator
	drift            *driftRunManager

	settingsJournal *settingsJournal
	stateDisk       *stateDiskMonitor

	strategiesMu      sync.RWMutex
	strategies        []StrategyConfig
	paperSourceLabels map[string]string
	configPath        string
	regime            *RegimeConfig
	configWriteMu     sync.Mutex

	intervalSeconds   int
	userCloseDefaults CloseDefaultsMap

	feedbackAnalysisSettings tradeFeedbackAnalysisSettings
	feedbackAnalysisAPI      tradeFeedbackAPISettings
	feedbackAnalysis         *tradeFeedbackAnalysisManager
	feedbackAnalysisMeta     func(context.Context, StrategyConfig, string) (tradeFeedbackStrategyMeta, error)
	feedbackAnalysisAdapters map[string]tradeFeedbackAnalysisAdapter
	feedbackAnalysisDown     string

	improvement         *strategyImprovementService
	improvementSettings strategyImprovementSettings
	improvementDown     string
	improvementMeta     improvementMetaFunc

	improvementProviderOverride  tradeFeedbackAnalysisAdapter
	improvementValidatorOverride improvementValidatorFactory

	globalNotifyRatchet *bool
	reloadConfig        func() error

	uiCfg         *Config
	uiNotifier    *MultiNotifier
	confirmMu     sync.Mutex
	confirmNonces map[string]confirmNonceEntry
	tradeActionMu sync.Mutex

	diMomentumOutcome        *DIMomentumOutcomeConfig
	diMomentumOutcomeMaxRows int

	removedMu         sync.Mutex
	removedStrategies map[string]bool
	tradeDepsHook     func(*manualCoreDeps)
	restartFn         func() error

	edgeCheckMaxRows int
	edgeCheckTimeout time.Duration

	paperCloseMarks func(StrategyConfig, *paperClosePlan) (map[string]paperCloseMark, error)

	tradeFeedbackPreWriteHook func()

	perpsErrMu              sync.Mutex
	lastFuturesErrLoggedAt  time.Time
	lastFuturesModeLoggedAt time.Time
	lastHLPerpsErrLoggedAt  time.Time
	lastOKXPerpsErrLoggedAt time.Time
}

const perpsErrLogInterval = 5 * time.Minute

const DefaultStatusPort = 8099

const statusPortMinimum = 1024

const statusPortMaxAttempts = 5

const (
	mainLoopWorkBudget = 30 * time.Minute
	mainLoopWakeGrace  = 5 * time.Minute

	skippedCycleRetryDelay = 30 * time.Second
)

var mainLoopDeadline atomic.Pointer[time.Time]

func armMainLoopDeadline(budget time.Duration) {
	deadline := time.Now().Add(budget)
	mainLoopDeadline.Store(&deadline)
}

func mainLoopOverdue(now time.Time) bool {
	deadline := mainLoopDeadline.Load()
	return deadline != nil && now.After(*deadline)
}

func NewStatusServer(state *AppState, mu *sync.RWMutex, statusToken string, strategies []StrategyConfig, stateDB *StateStore) *StatusServer {
	symbols := collectPriceSymbols(strategies)
	futuresSymbols := collectFuturesMarkSymbols(strategies)
	hlCoins, okxCoins := collectPerpsMarkSymbols(strategies)
	ss := &StatusServer{
		state:          state,
		mu:             mu,
		statusToken:    statusToken,
		priceSymbols:   symbols,
		futuresSymbols: futuresSymbols,
		hlPerpsCoins:   hlCoins,
		okxPerpsCoins:  okxCoins,
		strategies:     strategies,
		stateDB:        stateDB,
		reloadConfig:   requestSIGHUPReload,
	}
	ss.candles = newCandleService(newPublishedCandleStore(), newCandleArchiveLoader(nil), stateDB, ss.strategyConfig)
	ss.candles.now = ss.currentTime
	return ss
}

func (ss *StatusServer) currentTime() time.Time {
	if ss.now != nil {
		return ss.now()
	}
	return time.Now()
}

func (ss *StatusServer) ConfigureDashboardCandles(cfg *DashboardCandlesConfig) {
	if ss == nil {
		return
	}
	archive := newCandleArchiveLoader(cfg)
	archive.now = ss.currentTime
	ss.candles = newCandleService(ss.candles.published, archive, ss.stateDB, ss.strategyConfig)
	ss.candles.now = ss.currentTime
}

func (ss *StatusServer) StartDashboardCandles(ctx context.Context) {
	if ss == nil || ss.candles == nil || !ss.candles.archive.enabled() {
		return
	}
	fmt.Printf("[candle-archive] loading %s in the background (refresh every %s)\n", ss.candles.archive.dir, ss.candles.archive.refresh)
	go ss.candles.archive.run(ctx)
}

type dashboardCandlesStatus struct {
	candleArchiveStatus
	Service candleServiceStatus `json:"service"`
}

func (ss *StatusServer) dashboardCandlesStatus() dashboardCandlesStatus {
	if ss == nil || ss.candles == nil {
		return dashboardCandlesStatus{candleArchiveStatus: candleArchiveStatus{State: candleArchiveStateDisabled}}
	}
	return dashboardCandlesStatus{candleArchiveStatus: ss.candles.archive.status(), Service: ss.candles.status()}
}

func (ss *StatusServer) PublishMarketSnapshot(snap *marketSnapshot, reqs cycleMarketRequirements, shared bool) {
	if ss == nil || ss.candles == nil {
		return
	}
	ss.candles.published.Publish(snap, reqs, shared)
}

func (ss *StatusServer) UpdateStrategies(strategies []StrategyConfig) {
	if ss == nil {
		return
	}
	ss.strategiesMu.Lock()
	defer ss.strategiesMu.Unlock()
	ss.strategies = append([]StrategyConfig(nil), strategies...)
	ss.candles.rosterChanged()
}

// UpdatePaperSources records the display labels of the sources this process
// owns. It is refreshed with the roster on every config reload.
func (ss *StatusServer) UpdatePaperSources(sources []PaperSourceConfig) {
	if ss == nil {
		return
	}
	labels := make(map[string]string, len(sources))
	for _, src := range sources {
		labels[src.ID] = src.Label
	}
	ss.strategiesMu.Lock()
	defer ss.strategiesMu.Unlock()
	ss.paperSourceLabels = labels
}

func (ss *StatusServer) paperSourceLabel(id string) string {
	if ss == nil {
		return id
	}
	ss.strategiesMu.RLock()
	defer ss.strategiesMu.RUnlock()
	if label := strings.TrimSpace(ss.paperSourceLabels[id]); label != "" {
		return label
	}
	return id
}

func (ss *StatusServer) logFuturesErrThrottled(err error) {
	ss.perpsErrMu.Lock()
	defer ss.perpsErrMu.Unlock()
	now := time.Now()
	if !ss.lastFuturesErrLoggedAt.IsZero() && now.Sub(ss.lastFuturesErrLoggedAt) < perpsErrLogInterval {
		return
	}
	ss.lastFuturesErrLoggedAt = now
	fmt.Printf("[WARN] /status futures marks fetch failed for %v: %v — PortfolioNotional/Value will fall back to entry cost (throttled, next log in %s)\n",
		ss.futuresSymbols, err, perpsErrLogInterval)
}

func (ss *StatusServer) logFuturesModeThrottled() {
	ss.perpsErrMu.Lock()
	defer ss.perpsErrMu.Unlock()
	now := time.Now()
	if !ss.lastFuturesModeLoggedAt.IsZero() && now.Sub(ss.lastFuturesModeLoggedAt) < perpsErrLogInterval {
		return
	}
	ss.lastFuturesModeLoggedAt = now
	fmt.Printf("[WARN] /status fetch_futures_marks: live mode init failed, degraded to paper (yfinance) — check TopStepX creds and network (throttled, next log in %s)\n",
		perpsErrLogInterval)
}

func (ss *StatusServer) logHLPerpsErrThrottled(err error) {
	ss.perpsErrMu.Lock()
	defer ss.perpsErrMu.Unlock()
	now := time.Now()
	if !ss.lastHLPerpsErrLoggedAt.IsZero() && now.Sub(ss.lastHLPerpsErrLoggedAt) < perpsErrLogInterval {
		return
	}
	ss.lastHLPerpsErrLoggedAt = now
	fmt.Printf("[WARN] /status HL perps marks fetch failed for %v: %v — PortfolioNotional/Value will fall back to entry cost (throttled, next log in %s)\n",
		ss.hlPerpsCoins, err, perpsErrLogInterval)
}

func (ss *StatusServer) logOKXPerpsErrThrottled(err error) {
	ss.perpsErrMu.Lock()
	defer ss.perpsErrMu.Unlock()
	now := time.Now()
	if !ss.lastOKXPerpsErrLoggedAt.IsZero() && now.Sub(ss.lastOKXPerpsErrLoggedAt) < perpsErrLogInterval {
		return
	}
	ss.lastOKXPerpsErrLoggedAt = now
	fmt.Printf("[WARN] /status OKX perps marks fetch failed for %v: %v — PortfolioNotional/Value will fall back to entry cost (throttled, next log in %s)\n",
		ss.okxPerpsCoins, err, perpsErrLogInterval)
}

func resolveStatusPort(cliFlag, cfgPort int) int {
	if cliFlag > 0 {
		return cliFlag
	}
	if cfgPort > 0 {
		return cfgPort
	}
	return DefaultStatusPort
}

func (ss *StatusServer) diMomentumReachAllowed(r *http.Request) bool {
	return strings.TrimSpace(ss.statusToken) != "" && statusBearerAuthorized(r, ss.statusToken)
}

func (ss *StatusServer) diMomentumViews(r *http.Request, id string, sc StrategyConfig, s *StrategyState) []diMomentumProfileView {
	pos, _ := strategyOwnPrimaryPosition(sc, s)
	return globalDIMomentumViews.strategyViewsAt(id, pos, time.Now(), ss.diMomentumReachAllowed(r))
}

func statusBearerAuthorized(r *http.Request, token string) bool {
	if token == "" {
		return true
	}
	got := r.Header.Get("Authorization")
	want := "Bearer " + token
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

func listenerIsLoopback(addr net.Addr) bool {
	tcp, ok := addr.(*net.TCPAddr)
	return ok && tcp.IP != nil && tcp.IP.IsLoopback()
}

func (ss *StatusServer) registerLoopbackOnlyRoutes(mux *http.ServeMux, addr net.Addr) bool {
	if !listenerIsLoopback(addr) {
		return false
	}
	mux.HandleFunc(regimeHistoryRoute, ss.handleAPIRegimeHistory)
	return true
}

func bindWithFallback(port, maxAttempts int) (net.Listener, int, error) {
	return bindHostWithFallback(defaultStatusBindHost, port, maxAttempts)
}

func bindHostWithFallback(host string, port, maxAttempts int) (net.Listener, int, error) {
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		tryPort := port + attempt
		addr := statusListenAddr(host, tryPort)
		listener, err := net.Listen("tcp", addr)
		if err == nil {
			return listener, tryPort, nil
		}
		lastErr = err
		fmt.Printf("[server] bind %s failed: %v\n", addr, err)
	}
	return nil, 0, fmt.Errorf("could not bind after %d attempts starting from %d: %w", maxAttempts, port, lastErr)
}

func (ss *StatusServer) Start(host string, port int) {
	mux := http.NewServeMux()
	mux.HandleFunc("/status", ss.handleStatus)
	mux.HandleFunc("/status/settings-journal", ss.handleSettingsJournal)
	mux.HandleFunc("/health", ss.handleHealth)
	mux.HandleFunc("/history", ss.handleHistory)
	mux.HandleFunc("/dashboard", ss.handleDashboard)
	mux.HandleFunc("/dashboard/", ss.handleDashboard)
	mux.HandleFunc("/tuning", ss.handleTuning)
	mux.HandleFunc("/tuning/", ss.handleTuning)
	mux.HandleFunc("/reports", ss.handleReports)
	mux.HandleFunc("/reports/", ss.handleReports)
	mux.HandleFunc("/api/strategies", ss.handleAPIStrategies)
	mux.HandleFunc("/api/strategies/overview", ss.handleAPIStrategiesOverview)
	mux.HandleFunc("/api/regime", ss.handleAPIRegime)
	mux.HandleFunc(manualRegimeRoute, ss.handleAPIRegimeManual)
	mux.HandleFunc(regimeOverrideRoute, ss.handleAPIRegimeOverride)
	mux.HandleFunc("/api/regime/transitions", ss.handleAPIRegimeTransitions)
	mux.HandleFunc("/api/leaderboard", ss.handleAPILeaderboard)
	mux.HandleFunc("/api/diagnostics", ss.handleAPIDiagnostics)
	mux.HandleFunc("/api/attribution", ss.handleAPIAttribution)
	mux.HandleFunc("/api/cashflow", ss.handleAPICashflow)
	mux.HandleFunc("/api/strategies/dead", ss.handleAPIDeadStrategies)
	mux.HandleFunc("/api/strategies/edge", ss.handleAPIStrategiesEdge)
	mux.HandleFunc("/api/closing-strategies", ss.handleAPIClosingStrategies)
	mux.HandleFunc("/api/correlation", ss.handleAPICorrelation)
	mux.HandleFunc("/api/tuning/runs", ss.handleAPITuningRuns)
	mux.HandleFunc("/api/tuning/runs/", ss.handleAPITuningRun)
	mux.HandleFunc("/api/tuning/apply", ss.handleAPITuningApply)
	mux.HandleFunc("/api/tuning/support", ss.handleAPITuningSupport)
	mux.HandleFunc("/api/drift/runs", ss.handleAPIDriftRuns)
	mux.HandleFunc("/api/drift/runs/", ss.handleAPIDriftRun)
	mux.HandleFunc(improvementRoute, ss.handleAPIImprovementAnalyses)
	mux.HandleFunc(improvementRoute+"/", ss.handleAPIImprovementAnalyses)
	mux.HandleFunc("/api/config/notifications", ss.handleAPIConfigNotifications)
	mux.HandleFunc("/api/confirm", ss.handleAPIConfirm)
	mux.HandleFunc("/api/config/add-strategy", ss.handleAPIAddStrategy)
	mux.HandleFunc("/api/config/add-quote-owner", ss.handleAPIAddQuoteOwner)
	mux.HandleFunc("/api/quotes", ss.handleAPIQuotes)
	mux.HandleFunc("/api/quotes/cancel", ss.handleAPIQuoteCancel)
	mux.HandleFunc("/api/quotes/hold", ss.handleAPIQuoteHold)
	mux.HandleFunc("/api/strategies/", ss.handleAPIStrategy)
	mux.HandleFunc(diMomentumOutcomeRoute, ss.handleAPIDIMomentumOutcomes)

	attempts := statusPortMaxAttempts
	if inContainerRuntime() {
		attempts = 1
	}
	listener, boundPort, err := bindHostWithFallback(host, port, attempts)
	if err != nil {
		fmt.Printf("[server] WARNING: %v. Status endpoint unavailable.\n", err)
		return
	}
	if boundPort != port {
		fmt.Printf("[server] WARNING: requested port %d was in use, bound to %d instead — another go-trader may already be running on %d; compare /health pid across ports\n", port, boundPort, port)
	}
	if !isLoopbackBindHost(host) {
		fmt.Printf("[server] Listening on %s (container network; every API request needs the status token)\n", statusListenAddr(host, boundPort))
	}
	if !ss.registerLoopbackOnlyRoutes(mux, listener.Addr()) {
		fmt.Printf("[server] %s is not served: the listener %s is not loopback-bound\n", regimeHistoryRoute, listener.Addr())
	}
	fmt.Printf("[server] Status endpoint at http://localhost:%d/status\n", boundPort)
	fmt.Printf("[server] Dashboard at http://localhost:%d/dashboard\n", boundPort)
	fmt.Printf("[server] Tuning at http://localhost:%d/tuning\n", boundPort)
	if ss.statusToken != "" {
		fmt.Printf("[server] Dashboard API requires the configured status token\n")
	} else {
		fmt.Printf("[server] NOTE: status_token unset — dashboard mutations are open to any local (loopback) client; set status_token if other users can reach this host\n")
	}
	go func() {
		if err := http.Serve(listener, mux); err != nil {
			fmt.Printf("[server] HTTP server error: %v\n", err)
		}
	}()
}

func (ss *StatusServer) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	pid := os.Getpid()

	if isDraining() {
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(map[string]any{"status": "draining", "pid": pid})
		return
	}

	resp := map[string]any{
		"status":  "ok",
		"version": Version,
		"pid":     pid,
		"role":    configRoleScheduler,
	}
	if statusBearerAuthorized(r, ss.statusToken) {
		resp["run_evidence"] = globalRunEvidence.healthView()
		resp["config_path"] = resolvedConfigPath(ss.configPath)
		resp["feed_rate_limit"] = schedulerFeedRateLimitView()
	}
	if mainLoopOverdue(time.Now()) {
		resp["status"] = "unhealthy"
		resp["reason"] = "main loop stale"
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	json.NewEncoder(w).Encode(resp)
}

func (ss *StatusServer) handleStatus(w http.ResponseWriter, r *http.Request) {
	if !statusBearerAuthorized(r, ss.statusToken) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte(`{"error":"unauthorized"}`))
		return
	}

	prices := ss.fetchLiveMarkPrices()
	var backtestDrift map[string]any
	if ss.drift != nil {
		backtestDrift = ss.drift.statusSnapshot()
	}

	ss.mu.RLock()
	defer ss.mu.RUnlock()

	type StratStatus struct {
		ID                             string                       `json:"id"`
		Type                           string                       `json:"type"`
		Cash                           float64                      `json:"cash"`
		InitialCapital                 float64                      `json:"initial_capital"`
		Positions                      map[string]*Position         `json:"positions"`
		OptionPositions                map[string]*OptionPosition   `json:"option_positions"`
		TradeCount                     int                          `json:"trade_count"`
		PortfolioValue                 float64                      `json:"portfolio_value"`
		PnL                            float64                      `json:"pnl"`
		PnLPct                         float64                      `json:"pnl_pct"`
		PoolBudget                     bool                         `json:"pool_budget,omitempty"`
		RiskState                      RiskState                    `json:"risk_state"`
		Regime                         string                       `json:"regime,omitempty"`
		RegimeSnapshots                map[string]RegimeSnapshot    `json:"regime_snapshots,omitempty"`
		RegimeMeasuredWindows          map[string]string            `json:"regime_measured_windows,omitempty"`
		RegimeSource                   string                       `json:"regime_source,omitempty"`
		RegimeOverride                 *regimeOverrideView          `json:"regime_override,omitempty"`
		RegimeGateFailClosed           bool                         `json:"regime_gate_fail_closed,omitempty"`
		BaseDirection                  string                       `json:"base_direction,omitempty"`
		BaseInvertSignal               bool                         `json:"base_invert_signal,omitempty"`
		EffectiveDirection             string                       `json:"effective_direction,omitempty"`
		EffectiveInvertSignal          bool                         `json:"effective_invert_signal,omitempty"`
		RegimeDirectionalPolicy        bool                         `json:"regime_directional_policy,omitempty"`
		EffectivePolicyRegime          string                       `json:"effective_policy_regime,omitempty"`
		DirectionalCertificationStatus string                       `json:"directional_certification_status,omitempty"`
		DirectionalCertificationCell   string                       `json:"directional_certification_cell,omitempty"`
		RegimeDivergence               *RegimeDivergenceState       `json:"regime_divergence,omitempty"`
		RegimeProfile                  *RegimeProfileState          `json:"regime_profile,omitempty"`
		RegimeSide                     *regimeSideResolution        `json:"regime_side,omitempty"`
		Paused                         bool                         `json:"paused,omitempty"`
		Hedge                          *HedgeStatus                 `json:"hedge,omitempty"`
		Partition                      string                       `json:"partition,omitempty"`
		PaperSource                    string                       `json:"paper_source,omitempty"`
		EngineHold                     *engineHoldView              `json:"engine_hold,omitempty"`
		SettingsJournal                *settingsJournalStrategyView `json:"settings_journal,omitempty"`
		DIMomentum                     []diMomentumProfileView      `json:"di_momentum,omitempty"`
		StrategyEngine                 *strategyEngineView          `json:"strategy_engine,omitempty"`
	}

	type PaperSourceStatus struct {
		ID        string `json:"id"`
		Label     string `json:"label,omitempty"`
		Partition string `json:"partition"`
	}

	// PartitionStatus is the dashboard selector's roster. It carries every
	// partition this process owns, live and default paper included, in the
	// stable order, so the selector never has to compose one from the
	// by-scope maps.
	type PartitionStatus struct {
		Partition string `json:"partition"`
		Label     string `json:"label"`
		Scope     string `json:"scope"`
		Source    string `json:"source,omitempty"`
	}

	type StatusResp struct {
		CycleCount           int                             `json:"cycle_count"`
		Prices               map[string]float64              `json:"prices"`
		Strategies           map[string]StratStatus          `json:"strategies"`
		PortfolioRisk        PortfolioRiskState              `json:"portfolio_risk"`
		PortfolioRiskByScope map[string]PortfolioRiskState   `json:"portfolio_risk_by_scope"`
		TotalValue           float64                         `json:"total_value"`
		TotalValueByScope    map[string]float64              `json:"total_value_by_scope,omitempty"`
		TotalNotional        float64                         `json:"total_notional"`
		TotalNotionalByScope map[string]float64              `json:"total_notional_by_scope,omitempty"`
		Correlation          *CorrelationSnapshot            `json:"correlation,omitempty"`
		CorrelationByScope   map[string]*CorrelationSnapshot `json:"correlation_by_scope,omitempty"`
		ReconciliationGaps   map[string]*ReconciliationGap   `json:"reconciliation_gaps,omitempty"`
		MarketFeed           *marketFeedHealth               `json:"market_feed,omitempty"`
		PaperSources         []PaperSourceStatus             `json:"paper_sources,omitempty"`
		Partitions           []PartitionStatus               `json:"partitions,omitempty"`
		Egress               egressStatus                    `json:"egress"`
		DashboardCandles     dashboardCandlesStatus          `json:"dashboard_candles"`
		SettingsJournal      *settingsJournalStatus          `json:"settings_journal,omitempty"`
		BacktestDrift        map[string]any                  `json:"backtest_drift,omitempty"`
		StrategyEngine       *strategyEngineSummary          `json:"strategy_engine,omitempty"`
		StateDiskSpace       *stateDiskView                  `json:"state_disk_space,omitempty"`
		HyperliquidClient    *hlReadStatusView               `json:"hyperliquid_client,omitempty"`
		BinanceUSClient      *binanceUSReadStatusView        `json:"binanceus_client,omitempty"`
	}

	ss.strategiesMu.RLock()
	cfgStrategies := append([]StrategyConfig(nil), ss.strategies...)
	ss.strategiesMu.RUnlock()
	cfgByID := make(map[string]StrategyConfig, len(cfgStrategies))
	for _, sc := range cfgStrategies {
		cfgByID[sc.ID] = sc
	}

	totalValue := latestDisplayTotal(ss.state, prices)
	totalNotional := portfolioNotional(ss.state.Strategies, prices)

	// Every by-scope map is keyed by partition text, so a folded source's own
	// risk, value, notional and correlation are distinct from every other's.
	parts := activePartitions(cfgStrategies)
	riskByScope := make(map[string]PortfolioRiskState, len(parts))
	valueByScope := make(map[string]float64, len(parts))
	notionalByScope := make(map[string]float64, len(parts))
	corrByScope := make(map[string]*CorrelationSnapshot, len(parts))
	for _, part := range parts {
		key := part.String()
		if prs := ss.state.partitionRiskIfPresent(part); prs != nil {
			riskByScope[key] = *prs
		} else {
			riskByScope[key] = PortfolioRiskState{}
		}
		valueByScope[key] = latestDisplayTotalForPartition(ss.state, cfgStrategies, part, prices)
		notionalByScope[key] = portfolioNotional(filterStatesByPartition(ss.state.Strategies, cfgStrategies, part), prices)
		if snap := ss.state.partitionCorrelation(part); snap != nil {
			corrByScope[key] = snap
		}
	}
	legacyScope := statusLegacyScope(parts)
	if len(parts) > 0 {
		totalValue = valueByScope[legacyScope.String()]
		totalNotional = notionalByScope[legacyScope.String()]
	}

	resp := StatusResp{
		CycleCount:           ss.state.CycleCount,
		Prices:               prices,
		Strategies:           make(map[string]StratStatus),
		PortfolioRiskByScope: riskByScope,
		TotalValue:           totalValue,
		TotalValueByScope:    valueByScope,
		TotalNotional:        totalNotional,
		TotalNotionalByScope: notionalByScope,
		CorrelationByScope:   corrByScope,
		ReconciliationGaps:   ss.state.ReconciliationGaps,
		MarketFeed:           marketFeedStatusBlock(),
		Egress:               processEgress.status(),
		DashboardCandles:     ss.dashboardCandlesStatus(),
		HyperliquidClient:    hlReadsStatus(cfgStrategies),
		BinanceUSClient:      binanceUSReadsStatus(),
		StateDiskSpace:       ss.stateDisk.status(time.Now()),
	}
	if ss.settingsJournal != nil {
		js := ss.settingsJournal.status()
		resp.SettingsJournal = &js
	}
	// Only sources this process actually owns are listed, so the dashboard's
	// selector can never offer a deployment this process does not read.
	for _, part := range parts {
		label := partitionLabel(part)
		if part.Source != "" {
			// paperSourceLabel falls back to the id, which alone cannot be
			// told from the default paper partition in the selector, so only
			// a configured label replaces the partition text.
			if named := ss.paperSourceLabel(part.Source); named != "" && named != part.Source {
				label = named
			}
			resp.PaperSources = append(resp.PaperSources, PaperSourceStatus{
				ID:        part.Source,
				Label:     ss.paperSourceLabel(part.Source),
				Partition: part.String(),
			})
		}
		resp.Partitions = append(resp.Partitions, PartitionStatus{
			Partition: part.String(),
			Label:     label,
			Scope:     string(part.Scope),
			Source:    part.Source,
		})
	}
	if prs := ss.state.partitionRiskIfPresent(legacyScope); prs != nil {
		resp.PortfolioRisk = *prs
	}
	resp.Correlation = ss.state.partitionCorrelation(legacyScope)
	resp.BacktestDrift = backtestDrift
	resp.StrategyEngine = strategyEngineStatus.summary(cfgStrategies)

	for id, s := range ss.state.Strategies {
		pv := displayStrategyValue(s, prices)
		sc, configured := cfgByID[id]
		// A state row the roster no longer configures has no owning partition,
		// and naming one would file its alerts under a deployment it may not
		// belong to. An absent field tells the dashboard to show it always.
		partitionText := ""
		if configured {
			partitionText = partitionFor(sc).String()
		}
		initCap := EffectiveInitialCapital(sc, s)
		pnl := pv - initCap
		pnlPct := 0.0
		if initCap > 0 {
			pnlPct = (pnl / initCap) * 100
		}
		dirView := directionalStatusForStrategy(sc, s, ss.regime, time.Now().UTC())

		resp.Strategies[id] = StratStatus{
			ID:                             s.ID,
			Type:                           s.Type,
			Cash:                           s.Cash,
			InitialCapital:                 initCap,
			Positions:                      s.Positions,
			OptionPositions:                s.OptionPositions,
			TradeCount:                     nonFundingTradeCount(s.TradeHistory),
			PortfolioValue:                 pv,
			PnL:                            pnl,
			PnLPct:                         pnlPct,
			PoolBudget:                     usesSharedWalletPoolBudget(sc),
			RiskState:                      s.RiskState,
			Regime:                         strategyDisplayRegimeLabel(s, sc, ss.regime),
			RegimeSnapshots:                cloneRegimeSnapshots(s.RegimeSnapshots),
			RegimeMeasuredWindows:          cloneStringMap(s.RegimeMeasuredWindows),
			RegimeSource:                   s.RegimeSource,
			RegimeOverride:                 regimeOverrideViewPtr(id),
			RegimeGateFailClosed:           regimeGateFailClosedActive(sc, s, ss.regime),
			BaseDirection:                  dirView.BaseDirection,
			BaseInvertSignal:               dirView.BaseInvertSignal,
			EffectiveDirection:             dirView.EffectiveDirection,
			EffectiveInvertSignal:          dirView.EffectiveInvertSignal,
			RegimeDirectionalPolicy:        dirView.PolicyConfigured,
			EffectivePolicyRegime:          dirView.EffectivePolicyRegime,
			DirectionalCertificationStatus: dirView.CertStatus,
			DirectionalCertificationCell:   dirView.CertCell,
			RegimeDivergence:               s.RegimeDivergence,
			RegimeProfile:                  s.RegimeProfile,
			RegimeSide:                     regimeSideStatusForState(sc, s, ss.regime),
			Paused:                         sc.Paused,
			Hedge:                          buildHedgeStatus(sc, s),
			Partition:                      partitionText,
			PaperSource:                    sc.PaperSource,
		}
		if configured {
			st := resp.Strategies[id]
			st.EngineHold = engineHoldViewFor(sc)
			st.SettingsJournal = ss.settingsJournal.strategyView(id)
			st.DIMomentum = ss.diMomentumViews(r, id, sc, s)
			st.StrategyEngine = strategyEngineStatus.view(sc)
			resp.Strategies[id] = st
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

func (ss *StatusServer) fetchLiveMarkPrices() map[string]float64 {
	reads := currentBinanceUSReadSelection()
	symbolSet := make(map[string]bool)
	for _, sym := range ss.priceSymbols {
		symbolSet[sym] = true
	}
	ss.mu.RLock()
	for _, s := range ss.state.Strategies {
		for sym := range s.Positions {
			if strings.Contains(sym, "/") {
				symbolSet[sym] = true
			}
		}
	}
	ss.mu.RUnlock()

	symbols := make([]string, 0, len(symbolSet))
	for s := range symbolSet {
		symbols = append(symbols, s)
	}

	prices := make(map[string]float64)
	if len(symbols) > 0 {
		if p, err := reads.FetchPrices(symbols, venueRequestView); err == nil {
			prices = p
		}
	}
	if len(ss.hlPerpsCoins) > 0 {
		if hlMarks, err := fetchHyperliquidMids(ss.hlPerpsCoins); err == nil {
			mergePerpsMarks(prices, hlMarks)
		} else {
			ss.logHLPerpsErrThrottled(err)
		}
	}
	if len(ss.okxPerpsCoins) > 0 {
		if okxMarks, err := fetchOKXPerpsMids(ss.okxPerpsCoins); err == nil {
			mergePerpsMarks(prices, okxMarks)
		} else {
			ss.logOKXPerpsErrThrottled(err)
		}
	}
	if len(ss.futuresSymbols) > 0 {
		if marks, mode, err := FetchFuturesMarks(ss.futuresSymbols); err == nil {
			if mode == FuturesMarkModePaperFallback {
				ss.logFuturesModeThrottled()
			}
			mergeFuturesMarks(prices, marks)
		} else {
			ss.logFuturesErrThrottled(err)
		}
	}
	return prices
}

type directionalStatusView struct {
	BaseDirection         string
	BaseInvertSignal      bool
	EffectiveDirection    string
	EffectiveInvertSignal bool
	PolicyConfigured      bool
	EffectivePolicyRegime string
	CertStatus            string
	CertCell              string
}

func directionalStatusForStrategy(sc StrategyConfig, s *StrategyState, rc *RegimeConfig, now time.Time) directionalStatusView {
	view := directionalStatusView{
		BaseDirection:    EffectiveDirection(sc),
		BaseInvertSignal: sc.InvertSignal,
	}
	view.EffectiveDirection = view.BaseDirection
	view.EffectiveInvertSignal = view.BaseInvertSignal
	view.PolicyConfigured = sc.RegimeDirectionalPolicy.IsConfigured()
	if !view.PolicyConfigured {
		return view
	}
	posQty := 0.0
	posRegime := ""
	var certStates map[string]string
	for _, p := range s.Positions {
		if p != nil && p.Quantity > 0 {
			posQty = p.Quantity
			posRegime = positionDirectionalRegimeLabel(p, sc)
			certStates = p.DirectionCertifiedStatesAtOpen
			break
		}
	}
	currentDirRegime := strategyCurrentDirectionalRegime(s, sc)
	view.EffectivePolicyRegime = effectiveRegimeForPolicy(currentDirRegime, posRegime, posQty)
	if posQty <= 0 {
		certStates, _ = strategyDirectionalCertified(sc, rc, now)
	}
	view.EffectiveDirection = EffectiveDirectionForPositionGated(sc, currentDirRegime, posRegime, posQty, certStates)
	view.EffectiveInvertSignal = EffectiveInvertSignalForPositionGated(sc, currentDirRegime, posRegime, posQty, certStates)
	view.CertStatus = strategyDirectionalCertStatus(sc, rc, now).String()
	_, view.CertCell = directionalCertInspectStatus(sc, &Config{Regime: rc})
	return view
}

func (ss *StatusServer) handleHistory(w http.ResponseWriter, r *http.Request) {
	if !statusBearerAuthorized(r, ss.statusToken) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte(`{"error":"unauthorized"}`))
		return
	}

	if ss.stateDB == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		w.Write([]byte(`{"error":"database not available"}`))
		return
	}

	q := r.URL.Query()
	strategyID := q.Get("strategy")
	symbol := q.Get("symbol")

	limit := 50
	if v, err := strconv.Atoi(q.Get("limit")); err == nil && v > 0 {
		limit = v
	}
	offset := 0
	if v, err := strconv.Atoi(q.Get("offset")); err == nil && v >= 0 {
		offset = v
	}

	var since, until time.Time
	if s := q.Get("since"); s != "" {
		since, _ = time.Parse(time.RFC3339, s)
	}
	if u := q.Get("until"); u != "" {
		until, _ = time.Parse(time.RFC3339, u)
	}

	trades, total, err := ss.stateDB.QueryTradeHistory(strategyID, symbol, since, until, limit, offset)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	type HistoryResp struct {
		Trades []Trade `json:"trades"`
		Total  int     `json:"total"`
		Limit  int     `json:"limit"`
		Offset int     `json:"offset"`
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(HistoryResp{
		Trades: trades,
		Total:  total,
		Limit:  limit,
		Offset: offset,
	})
}

// statusLegacyScope keeps the single-value status fields on the live partition
// when one exists, else the first active partition.
func statusLegacyScope(parts []RiskPartition) RiskPartition {
	for _, part := range parts {
		if part.IsLive() {
			return livePartition
		}
	}
	if len(parts) > 0 {
		return parts[0]
	}
	return livePartition
}
