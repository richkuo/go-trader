package main

import (
	"fmt"
	"os"
	"sort"
	"strings"
	"time"
)

const maxTradeHistory = 1000

var tradeRecorder func(strategyID string, trade Trade) error

func suspendEagerTradePersist() func() {
	prev := tradeRecorder
	tradeRecorder = nil
	return func() { tradeRecorder = prev }
}

var tradePersistWarn func(msg string)

func RecordTrade(s *StrategyState, trade Trade) {
	if trade.StrategyID == "" {
		trade.StrategyID = s.ID
	}
	if trade.PositionID == "" {
		if pos := s.Positions[trade.Symbol]; pos != nil {
			trade.PositionID = ensurePositionTradeID(s.ID, trade.Symbol, pos)
		} else if opt := s.OptionPositions[trade.Symbol]; opt != nil {
			trade.PositionID = ensureOptionTradeID(s.ID, opt)
		}
	}
	stampTradeCostModel(&trade)
	applyTradeExecReference(s, &trade)
	stampTradeRegimeProvenance(s, &trade)
	s.TradeHistory = append(s.TradeHistory, trade)
	if trade.TradeType != TradeTypeFunding {
		s.nonFundingTrades++
	}
	if tradeRecorder == nil || s.deferTradePersist {
		return
	}
	if err := tradeRecorder(s.ID, trade); err != nil {
		msg := fmt.Sprintf("immediate trade persist failed for %s: %v", s.ID, err)
		fmt.Fprintf(os.Stderr, "[state] WARN: %s\n", msg)
		if tradePersistWarn != nil {
			tradePersistWarn(msg)
		}
		return
	}
	s.TradeHistory[len(s.TradeHistory)-1].persisted = true
}

func (s *StrategyState) TradeTotal() int {
	if s == nil {
		return 0
	}
	return s.nonFundingTrades
}

type ReconciliationGap struct {
	Coin       string    `json:"coin"`
	OnChainQty float64   `json:"on_chain_qty"`
	VirtualQty float64   `json:"virtual_qty"`
	DeltaQty   float64   `json:"delta_qty"`
	Strategies []string  `json:"strategies"`
	UpdatedAt  time.Time `json:"updated_at"`
}

type AppState struct {
	CycleCount                 int                                    `json:"cycle_count"`
	LastCycle                  time.Time                              `json:"last_cycle"`
	Strategies                 map[string]*StrategyState              `json:"strategies"`
	PortfolioRisk              map[RiskPartition]*PortfolioRiskState  `json:"portfolio_risk"`
	CorrelationSnapshot        map[RiskPartition]*CorrelationSnapshot `json:"correlation_snapshot,omitempty"`
	LatestSharedWalletBalances map[SharedWalletKey]float64            `json:"-"`
	LatestSharedWalletMembers  map[SharedWalletKey][]string           `json:"-"`
	ReconciliationGaps         map[string]*ReconciliationGap          `json:"reconciliation_gaps,omitempty"`
	LastLeaderboardPostDate    string                                 `json:"last_leaderboard_post_date,omitempty"`
	LastLeaderboardSummaries   map[string]time.Time                   `json:"last_leaderboard_summaries,omitempty"`
	LastSummaryPost            map[string]time.Time                   `json:"last_summary_post,omitempty"`
}

type StrategyState struct {
	ID                      string                     `json:"id"`
	Type                    string                     `json:"type"`
	Platform                string                     `json:"platform,omitempty"`
	Cash                    float64                    `json:"cash"`
	InitialCapital          float64                    `json:"initial_capital"`
	Positions               map[string]*Position       `json:"positions"`
	OptionPositions         map[string]*OptionPosition `json:"option_positions"`
	TradeHistory            []Trade                    `json:"trade_history"`
	RiskState               RiskState                  `json:"risk_state"`
	Regime                  string                     `json:"regime,omitempty"`
	RegimeWindows           map[string]string          `json:"regime_windows,omitempty"`
	RegimeSnapshots         map[string]RegimeSnapshot  `json:"regime_snapshots,omitempty"`
	RegimeDivergence        *RegimeDivergenceState     `json:"-"`
	RegimeMeasuredWindows   map[string]string          `json:"-"`
	RegimeMeasured          string                     `json:"-"`
	RegimeSource            string                     `json:"-"`
	RegimeOverrideRevision  int64                      `json:"-"`
	RegimeProfile           *RegimeProfileState        `json:"regime_profile,omitempty"`
	HurstGate               HurstGateState             `json:"hurst_gate_state,omitempty"`
	ClosedPositions         []ClosedPosition           `json:"-"`
	ClosedOptionPositions   []ClosedOptionPosition     `json:"-"`
	pendingTradeDiagnostics []TradeDiagnosticsRow      `json:"-"`

	SharedWalletValue           float64 `json:"-"`
	SharedWalletValueSet        bool    `json:"-"`
	SharedWalletPerformanceOnly bool    `json:"-"`
	SharedWalletPoolBudget      bool    `json:"shared_wallet_pool_budget,omitempty"`

	CashReconcileRequired bool `json:"cash_reconcile_required,omitempty"`

	ReplayMirrorWatermark       int64  `json:"replay_mirror_watermark,omitempty"`
	ReplayMirrorWatermarkSource string `json:"replay_mirror_watermark_source,omitempty"`

	PaperFunding        *paperFundingState `json:"-"`
	paperFundingRaw     string
	paperFundingCorrupt bool

	EntryGuard                    *entryGuardState     `json:"-"`
	RobinhoodOrders               *robinhoodOrderGuard `json:"-"`
	OKXProtection                 *okxProtection       `json:"-"`
	liveATRStopLoaded             bool
	Quote                         *quoteOwnerState `json:"-"`
	deferTradePersist             bool
	nonFundingTrades              int
	robinhoodPartitionSavePending bool
	replayCapture                 *[]ReplayDecision
	bookClock                     time.Time
	execReference                 *tradeExecReference
	recoveringEntry               bool
}

func strategyBookNow(s *StrategyState) time.Time {
	if s != nil && !s.bookClock.IsZero() {
		return s.bookClock.UTC()
	}
	return tradingNow().UTC()
}

func withStrategyBookClock(s *StrategyState, now time.Time, fn func()) {
	if s == nil || now.IsZero() {
		fn()
		return
	}
	prev := s.bookClock
	s.bookClock = now.UTC()
	defer func() { s.bookClock = prev }()
	fn()
}

func NewStrategyState(cfg StrategyConfig) *StrategyState {
	initCap := cfg.Capital
	if cfg.InitialCapital > 0 {
		initCap = cfg.InitialCapital
	}
	return &StrategyState{
		ID:              cfg.ID,
		Type:            cfg.Type,
		Platform:        cfg.Platform,
		Cash:            cfg.Capital,
		InitialCapital:  initCap,
		Positions:       make(map[string]*Position),
		OptionPositions: make(map[string]*OptionPosition),
		TradeHistory:    []Trade{},
		RiskState: RiskState{
			PeakValue:      cfg.Capital,
			MaxDrawdownPct: cfg.MaxDrawdownPct,
		},
	}
}

func newStrategyBook(cfg StrategyConfig, totals map[string]int) (*StrategyState, error) {
	total, ok := totals[cfg.ID]
	if !ok {
		return nil, fmt.Errorf("the lifetime trade total of strategy %q was not loaded", cfg.ID)
	}
	s := NewStrategyState(cfg)
	s.nonFundingTrades = total
	return s, nil
}

func NewAppState() *AppState {
	return &AppState{
		CycleCount:          0,
		Strategies:          make(map[string]*StrategyState),
		PortfolioRisk:       make(map[RiskPartition]*PortfolioRiskState),
		CorrelationSnapshot: make(map[RiskPartition]*CorrelationSnapshot),
	}
}

func (s *AppState) partitionRisk(p RiskPartition) *PortfolioRiskState {
	if s == nil {
		return &PortfolioRiskState{}
	}
	if s.PortfolioRisk == nil {
		s.PortfolioRisk = make(map[RiskPartition]*PortfolioRiskState)
	}
	if prs, ok := s.PortfolioRisk[p]; ok && prs != nil {
		return prs
	}
	prs := &PortfolioRiskState{}
	if p.Scope == ScopePaper {
		prs.ManualMarkBasisRebaselined = true
	}
	s.PortfolioRisk[p] = prs
	return prs
}

func (s *AppState) partitionRiskIfPresent(p RiskPartition) *PortfolioRiskState {
	if s == nil || s.PortfolioRisk == nil {
		return nil
	}
	return s.PortfolioRisk[p]
}

func (s *AppState) partitionLatched(p RiskPartition) bool {
	prs := s.partitionRiskIfPresent(p)
	return prs != nil && prs.KillSwitchActive
}

// latchedPartitions lists every latched partition in the stable order live,
// default paper, then named sources by id.
func (s *AppState) latchedPartitions() []RiskPartition {
	if s == nil {
		return nil
	}
	var sources []RiskPartition
	var out []RiskPartition
	for p, prs := range s.PortfolioRisk {
		if prs == nil || !prs.KillSwitchActive {
			continue
		}
		if p.Source != "" {
			sources = append(sources, p)
		}
	}
	if s.partitionLatched(livePartition) {
		out = append(out, livePartition)
	}
	if s.partitionLatched(defaultPaperPartition) {
		out = append(out, defaultPaperPartition)
	}
	sort.Slice(sources, func(i, j int) bool { return sources[i].Source < sources[j].Source })
	return append(out, sources...)
}

func (s *AppState) anyScopeLatched() bool {
	if s == nil {
		return false
	}
	for _, prs := range s.PortfolioRisk {
		if prs != nil && prs.KillSwitchActive {
			return true
		}
	}
	return false
}

func (s *AppState) partitionCorrelation(p RiskPartition) *CorrelationSnapshot {
	if s == nil || s.CorrelationSnapshot == nil {
		return nil
	}
	return s.CorrelationSnapshot[p]
}

func (s *AppState) setPartitionCorrelation(p RiskPartition, snap *CorrelationSnapshot) {
	if s == nil {
		return
	}
	if s.CorrelationSnapshot == nil {
		s.CorrelationSnapshot = make(map[RiskPartition]*CorrelationSnapshot)
	}
	if snap != nil {
		snap.Partition = p
	}
	s.CorrelationSnapshot[p] = snap
}

type sharedWalletPoolStateTransition string

const (
	sharedWalletPoolStateUnchanged sharedWalletPoolStateTransition = ""
	sharedWalletPoolStateEntered   sharedWalletPoolStateTransition = "entered"
	sharedWalletPoolStateLeft      sharedWalletPoolStateTransition = "left"
)

func applySharedWalletPoolStateMode(sc StrategyConfig, s *StrategyState) (sharedWalletPoolStateTransition, error) {
	if s == nil {
		return sharedWalletPoolStateUnchanged, nil
	}
	currentPool := usesSharedWalletPoolBudget(sc)
	if currentPool == s.SharedWalletPoolBudget {
		s.SharedWalletPerformanceOnly = currentPool
		return sharedWalletPoolStateUnchanged, nil
	}
	if strategyHasOpenPositions(s) {
		s.SharedWalletPerformanceOnly = s.SharedWalletPoolBudget
		return sharedWalletPoolStateUnchanged, fmt.Errorf(
			"strategy[%s]: cannot transition shared-wallet pool budgeting while positions are open",
			sc.ID)
	}

	if currentPool {
		s.SharedWalletPerformanceOnly = true
		s.SharedWalletPoolBudget = true
		s.Cash = 0
		s.InitialCapital = 0
		s.RiskState.PeakValue = 0
		s.RiskState.CurrentDrawdownPct = 0
		return sharedWalletPoolStateEntered, nil
	}

	baseline := sc.InitialCapital
	if baseline <= 0 {
		baseline = sc.Capital
	}
	if baseline <= 0 {
		s.SharedWalletPerformanceOnly = true
		return sharedWalletPoolStateUnchanged, fmt.Errorf(
			"strategy[%s]: cannot leave shared-wallet pool mode without a positive resolved capital or initial_capital",
			sc.ID)
	}

	s.SharedWalletPoolBudget = false
	s.SharedWalletPerformanceOnly = false
	s.Cash += baseline
	s.InitialCapital = baseline
	s.RiskState.PeakValue = PortfolioValue(s, nil)
	s.RiskState.CurrentDrawdownPct = 0
	return sharedWalletPoolStateLeft, nil
}

func deferSharedWalletPoolTransition(sc *StrategyConfig, transitionErr error) string {
	sc.sharedWalletModeDeferred = true
	sc.Paused = true
	return fmt.Sprintf(
		"strategy %s shared-wallet pool transition deferred: %v; running manage-only until a later flat restart can complete it",
		sc.ID, transitionErr)
}

func effectiveSharedWalletPoolBook(sc StrategyConfig, s *StrategyState) bool {
	if sc.sharedWalletModeDeferred && s != nil {
		return s.SharedWalletPoolBudget
	}
	return usesSharedWalletPoolBudget(sc)
}

func sharedWalletPoolTransitionBlockers(strategies []StrategyConfig, state *AppState) map[string]error {
	blocked := make(map[string]error)
	if state == nil {
		return blocked
	}
	groups := make(map[configuredWalletKey][]StrategyConfig)
	for _, sc := range strategies {
		if key, ok := configuredWalletKeyFor(sc); ok {
			groups[key] = append(groups[key], sc)
		}
	}
	for key, members := range groups {
		if len(members) < 2 {
			continue
		}
		transitioning := false
		var openIDs []string
		for _, sc := range members {
			ss := state.Strategies[sc.ID]
			if ss == nil {
				continue
			}
			if usesSharedWalletPoolBudget(sc) != ss.SharedWalletPoolBudget {
				transitioning = true
			}
			if strategyHasOpenPositions(ss) {
				openIDs = append(openIDs, sc.ID)
			}
		}
		if !transitioning || len(openIDs) == 0 {
			continue
		}
		sort.Strings(openIDs)
		err := fmt.Errorf(
			"shared-wallet %s/%s cannot transition pool budgeting while members have open positions: %s",
			key.Platform, key.Instrument, strings.Join(openIDs, ", "))
		for _, sc := range members {
			blocked[sc.ID] = err
		}
	}
	return blocked
}

func ValidateState(state *AppState, strategies []StrategyConfig) {
	configuredPoolIDs := make(map[string]bool)
	paperFundingIDs := make(map[string]bool)
	paperOptionsIDs := make(map[string]bool)
	for _, sc := range strategies {
		if usesSharedWalletPoolBudget(sc) {
			configuredPoolIDs[sc.ID] = true
		}
		if paperFundingEligible(sc) {
			paperFundingIDs[sc.ID] = true
		}
		if sc.Type == "options" && !partitionFor(sc).IsLive() {
			paperOptionsIDs[sc.ID] = true
		}
	}
	for id, s := range state.Strategies {
		if s.InitialCapital < 0 {
			fmt.Printf("[WARN] state: strategy %s has invalid initial_capital=%g, resetting to 0\n", id, s.InitialCapital)
			s.InitialCapital = 0
		}
		if s.Cash < 0 && !s.SharedWalletPoolBudget && !configuredPoolIDs[id] {
			if paperFundingIDs[id] {
				fmt.Printf("[INFO] state: paper strategy %s keeps negative cash=%g (paper funding debits are booked cash)\n", id, s.Cash)
			} else if paperOptionsIDs[id] {
				fmt.Printf("[INFO] state: paper options strategy %s keeps negative cash=%g (option settlement debt is booked cash)\n", id, s.Cash)
			} else {
				fmt.Printf("[WARN] state: strategy %s has negative cash=%g, clamping to 0\n", id, s.Cash)
				s.Cash = 0
			}
		}
		maybeClearCashReconcileRequired(s)
		for sym, pos := range s.Positions {
			if pos.Quantity <= 0 {
				fmt.Printf("[WARN] state: strategy %s position %s has invalid quantity=%g, removing\n", id, sym, pos.Quantity)
				delete(s.Positions, sym)
				continue
			}
			if pos.OwnerStrategyID == "" {
				pos.OwnerStrategyID = id
			}
		}
		for key, op := range s.OptionPositions {
			valid := true
			if op.Action != "buy" && op.Action != "sell" {
				fmt.Printf("[WARN] state: strategy %s option %s has invalid action=%q, removing\n", id, key, op.Action)
				valid = false
			}
			if op.OptionType != "call" && op.OptionType != "put" {
				fmt.Printf("[WARN] state: strategy %s option %s has invalid option_type=%q, removing\n", id, key, op.OptionType)
				valid = false
			}
			if op.Quantity <= 0 {
				fmt.Printf("[WARN] state: strategy %s option %s has invalid quantity=%g, removing\n", id, key, op.Quantity)
				valid = false
			}
			if !valid {
				delete(s.OptionPositions, key)
			}
		}
	}
	for _, w := range legacyCashSettledUnderlyingWarnings(state, strategies) {
		fmt.Printf("[WARN] state: %s\n", w)
	}
}

func migrateLegacyPerpsPositionMultipliers(state *AppState, cfg *Config) int {
	if state == nil {
		return 0
	}
	perpsIDs := make(map[string]bool)
	if cfg != nil {
		for _, sc := range cfg.Strategies {
			if sc.Type == "perps" {
				perpsIDs[sc.ID] = true
			}
		}
	}
	migrated := 0
	for id, s := range state.Strategies {
		if s == nil || (s.Type != "perps" && !perpsIDs[id]) {
			continue
		}
		for _, pos := range s.Positions {
			if pos == nil || pos.Multiplier > 0 {
				continue
			}
			pos.Multiplier = 1
			migrated++
		}
	}
	return migrated
}

func ValidatePerpsDirectionConfig(state *AppState, cfg *Config) []string {
	var warnings []string
	for i := range cfg.Strategies {
		sc := &cfg.Strategies[i]
		if sc.Type != "perps" {
			continue
		}
		s, ok := state.Strategies[sc.ID]
		if !ok {
			continue
		}
		baseDirection := EffectiveDirection(*sc)
		policyConfigured := sc.RegimeDirectionalPolicy != nil && sc.RegimeDirectionalPolicy.IsConfigured()
		syms := make([]string, 0, len(s.Positions))
		for sym := range s.Positions {
			syms = append(syms, sym)
		}
		sort.Strings(syms)
		for _, sym := range syms {
			pos := s.Positions[sym]
			if pos == nil || pos.Quantity <= 0 {
				continue
			}
			if pos.isHedgeLeg() {
				continue
			}
			posRegime := positionDirectionalRegimeLabel(pos, *sc)
			effectiveDir := EffectiveDirectionForPositionGated(*sc, "", posRegime, pos.Quantity, pos.DirectionCertifiedStatesAtOpen)
			if !perpsPositionConflictsDirection(pos.Side, effectiveDir) {
				continue
			}
			if policyConfigured && pos.DirectionCertifiedAtOpen && posRegime == "" && policyAllowsPositionSideGated(*sc, pos.Side, pos.DirectionCertifiedStatesAtOpen) {
				continue
			}
			conflictSide := pos.Side
			var regimeNote string
			switch {
			case !pos.DirectionCertifiedAtOpen && policyConfigured:
				regimeNote = fmt.Sprintf("effective_direction=%q (regime_directional_policy DEFAULT-OFF / uncertified #1085 → base_direction=%q; close from flat to migrate)", effectiveDir, baseDirection)
			case posRegime != "":
				regimeNote = fmt.Sprintf("effective_direction=%q from stamped regime=%q; base_direction=%q", effectiveDir, posRegime, baseDirection)
			case policyConfigured:
				regimeNote = fmt.Sprintf("effective_direction=%q (base_direction=%q; position regime unknown — validated against base only)", effectiveDir, baseDirection)
			default:
				regimeNote = fmt.Sprintf("direction=%q", baseDirection)
			}
			msg := fmt.Sprintf("perps state-vs-config gap: strategy %s has %s %s qty=%g (%s). Position was likely seeded by migration, paper→live handoff, or a prior conflicting direction. Close manually before the next signal — the executor's fresh-open sizing will otherwise desync virtual state from the exchange.", sc.ID, conflictSide, sym, pos.Quantity, regimeNote)
			fmt.Printf("[WARN] %s\n", msg)
			warnings = append(warnings, msg)
		}
	}
	return warnings
}

func ReconcileConfigInitialCapital(cfg *Config, state *AppState, store *StateStore) (infos []string, errors []string) {
	if state == nil || store == nil {
		return nil, nil
	}
	for _, sc := range cfg.Strategies {
		if sc.InitialCapital <= 0 {
			continue
		}
		s, ok := state.Strategies[sc.ID]
		if !ok || s.InitialCapital <= 0 || s.InitialCapital == sc.InitialCapital {
			continue
		}
		prev := s.InitialCapital
		if err := store.SetInitialCapital(sc.ID, sc.InitialCapital); err != nil {
			msg := fmt.Sprintf("config-driven initial_capital change for %s ($%.2f → $%.2f) failed to persist: %v — DB still holds $%.2f",
				sc.ID, prev, sc.InitialCapital, err, prev)
			fmt.Fprintf(os.Stderr, "[state] WARN: %s\n", msg)
			errors = append(errors, msg)
			continue
		}
		s.InitialCapital = sc.InitialCapital
		msg := fmt.Sprintf("config-driven initial_capital change applied for %s: $%.2f → $%.2f (#343)",
			sc.ID, prev, sc.InitialCapital)
		fmt.Fprintf(os.Stderr, "[state] %s\n", msg)
		infos = append(infos, msg)
	}
	return infos, errors
}

func assignLegacyPortfolioScope(state *AppState, cfg *Config) (RiskPartition, bool) {
	if state == nil {
		return unassignedPartition, false
	}
	legacy := state.PortfolioRisk[unassignedPartition]
	legacySnap := state.CorrelationSnapshot[unassignedPartition]
	if legacy == nil && legacySnap == nil {
		return unassignedPartition, false
	}

	target := defaultPaperPartition
	if cfg != nil && HasLiveStrategy(cfg.Strategies) {
		target = livePartition
	}
	placeLegacyPortfolioRisk(state, cfg, legacy, legacySnap, target)
	return target, true
}

// placeLegacyPortfolioRisk moves one file's unscoped legacy rows into the
// partition that file owns. The caller decides the target, so a split layout
// places each file's row from that file's own validated partition.
func placeLegacyPortfolioRisk(state *AppState, cfg *Config, legacy *PortfolioRiskState, legacySnap *CorrelationSnapshot, target RiskPartition) {
	if state == nil || (legacy == nil && legacySnap == nil) {
		return
	}

	if legacy != nil {
		existing := state.PortfolioRisk[target]
		if existing == nil {
			if target.Scope == ScopePaper {
				legacy.ManualMarkBasisRebaselined = true
			}
			for i := range legacy.Events {
				legacy.Events[i].Partition = target
			}
			state.PortfolioRisk[target] = legacy
			if target.IsLive() && cfg != nil && len(strategiesInScope(cfg.Strategies, ScopePaper)) > 0 {
				priorPeak := legacy.PeakValue
				newPeak := liveScopeRebasedPeak(state, cfg, nil)
				legacy.PeakValue = newPeak
				addKillSwitchEvent(legacy, "scope_basis_rebaseline", "equity", legacy.CurrentDrawdownPct, 0, newPeak,
					fmt.Sprintf("#1509 legacy whole-roster peak $%.2f re-based onto the live-only roster: $%.2f (sum of live per-strategy peaks, configured capital for a strategy with no peak, wallet equity for a shared-wallet pool); latch untouched", priorPeak, newPeak))
				legacy.Events[len(legacy.Events)-1].Partition = target
				fmt.Printf("[state] Legacy portfolio peak re-based for the live scope: $%.0f -> $%.0f (paper strategies now measure in their own scope)\n", priorPeak, newPeak)
			}
		} else {
			if legacy.KillSwitchActive && !existing.KillSwitchActive {
				existing.KillSwitchActive = true
				existing.KillSwitchAt = legacy.KillSwitchAt
				existing.cancelPeakRebaseline()
			}
			addKillSwitchEvent(existing, "migration_conflict", "",
				existing.CurrentDrawdownPct, 0, existing.PeakValue,
				fmt.Sprintf("legacy unscoped portfolio_risk row found alongside an existing %s row; kept the %s row and OR-ed the latch (legacy latched=%v, kept latched=%v)",
					partitionLabel(target), partitionLabel(target), legacy.KillSwitchActive, existing.KillSwitchActive))
			existing.Events[len(existing.Events)-1].Partition = target
		}
		delete(state.PortfolioRisk, unassignedPartition)
	}

	if legacySnap != nil {
		if _, ok := state.CorrelationSnapshot[target]; !ok {
			legacySnap.Partition = target
			state.CorrelationSnapshot[target] = legacySnap
		}
		delete(state.CorrelationSnapshot, unassignedPartition)
	}
}

func LoadStateWithDB(cfg *Config, sdb *StateDB) (*AppState, error) {
	state, err := sdb.LoadState()
	if err != nil {
		return nil, fmt.Errorf("sqlite load: %w", err)
	}
	if state != nil {
		stamped, err := stampLoadedOptionContractMultipliers(state, cfg)
		if err != nil {
			return nil, fmt.Errorf("sqlite load: %w", err)
		}
		if stamped > 0 {
			fmt.Printf("[state] Stamped %d legacy option leg contract size(s) from their strategy platform\n", stamped)
		}
		if target, moved := assignLegacyPortfolioScope(state, cfg); moved {
			fmt.Printf("[state] Legacy unscoped portfolio risk row placed in the %s scope\n", partitionLabel(target))
			if err := sdb.SaveState(state); err != nil {
				return nil, fmt.Errorf("persist legacy portfolio scope placement: %w", err)
			}
		}
		if migrated := migrateLegacyPerpsPositionMultipliers(state, cfg); migrated > 0 {
			fmt.Printf("[state] Migrated %d legacy perps position multiplier(s) to 1\n", migrated)
		}
		fmt.Println("[state] Loaded from SQLite")
		return state, nil
	}
	return NewAppState(), nil
}

func SaveStateWithDB(state *AppState, cfg *Config, sdb *StateDB) error {
	return sdb.SaveState(state)
}

func SaveStrategyBookWithDB(s *StrategyState, sdb *StateDB) error {
	return sdb.SaveStrategyBook(s)
}
