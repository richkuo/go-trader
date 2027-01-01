package main

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	hlFeedHistoryMargin    = 50
	feedMinReadyBars       = 30
	feedStaleGrace         = 60 * time.Second
	feedSilenceFloor       = 5 * time.Minute
	feedMidStaleAfter      = 15 * time.Second
	feedReconnectGrace     = 30 * time.Second
	feedDecisionAgeFloor   = 60 * time.Second
	feedPendingSocketCap   = 512
	feedAlertChannelDepth  = 128
	feedNamespacePerps     = "perps"
	feedBootstrapKeyBudget = 45 * time.Second
	feedStartupBudget      = 120 * time.Second
)

type feedBarSource string

const (
	feedBarSourceSocket feedBarSource = "ws"
	feedBarSourceREST   feedBarSource = "rest"
)

type feedKeyStatus string

const (
	feedStatusBootstrapping feedKeyStatus = "bootstrapping"
	feedStatusReady         feedKeyStatus = "ready"
	feedStatusShort         feedKeyStatus = "short"
	feedStatusStale         feedKeyStatus = "stale"
	feedStatusRepairing     feedKeyStatus = "repairing"
	feedStatusInvalid       feedKeyStatus = "invalid"
	feedStatusFailed        feedKeyStatus = "failed"
	feedStatusBudget        feedKeyStatus = "budget_exhausted"
	feedStatusRateLimited   feedKeyStatus = "rate_limited"
	feedStatusNotDue        feedKeyStatus = "not_due"
)

type marketFeedKey struct {
	Host      string
	Namespace string
	Symbol    string
	Timeframe string
}

func (k marketFeedKey) String() string {
	return k.Host + "|" + k.Namespace + "|" + k.Symbol + "|" + k.Timeframe
}

func (k marketFeedKey) PayloadID() string {
	return k.Symbol + "|" + k.Timeframe
}

func marketFeedKeyLess(a, b marketFeedKey) bool {
	if a.Host != b.Host {
		return a.Host < b.Host
	}
	if a.Namespace != b.Namespace {
		return a.Namespace < b.Namespace
	}
	if a.Symbol != b.Symbol {
		return a.Symbol < b.Symbol
	}
	return a.Timeframe < b.Timeframe
}

func sortMarketFeedKeys(keys []marketFeedKey) {
	sort.Slice(keys, func(i, j int) bool { return marketFeedKeyLess(keys[i], keys[j]) })
}

type feedBar struct {
	OpenMs     int64
	CloseMs    int64
	HasClose   bool
	Open       float64
	High       float64
	Low        float64
	Close      float64
	Volume     float64
	Seq        uint64
	RecvAt     time.Time
	Source     feedBarSource
	RestSeenAt time.Time
}

func (b feedBar) row() hlCandleRow {
	ts := b.OpenMs
	if b.HasClose {
		ts = b.CloseMs
	}
	return hlCandleRow{
		TimestampMs: ts,
		Open:        b.Open,
		High:        b.High,
		Low:         b.Low,
		Close:       b.Close,
		Volume:      b.Volume,
	}
}

func feedBarFromRaw(raw hlCandleRaw, intervalMs int64, source feedBarSource, recvAt time.Time) feedBar {
	closeMs := raw.CloseMs
	if !raw.HasClose {
		closeMs = raw.OpenMs + intervalMs - 1
	}
	return feedBar{
		OpenMs:   raw.OpenMs,
		CloseMs:  closeMs,
		HasClose: raw.HasClose,
		Open:     raw.Open,
		High:     raw.High,
		Low:      raw.Low,
		Close:    raw.Close,
		Volume:   raw.Volume,
		RecvAt:   recvAt,
		Source:   source,
	}
}

func validateFeedBar(bar feedBar, intervalMs int64) error {
	if bar.OpenMs <= 0 {
		return fmt.Errorf("open timestamp %d is not positive", bar.OpenMs)
	}
	if bar.CloseMs <= bar.OpenMs {
		return fmt.Errorf("close timestamp %d must be after the open timestamp %d", bar.CloseMs, bar.OpenMs)
	}
	if bar.CloseMs-bar.OpenMs > intervalMs {
		return fmt.Errorf("bar spans %dms, more than one %dms interval", bar.CloseMs-bar.OpenMs, intervalMs)
	}
	for name, v := range map[string]float64{"open": bar.Open, "high": bar.High, "low": bar.Low, "close": bar.Close} {
		if !isFiniteFeedPrice(v) {
			return fmt.Errorf("%s price %v is not a finite positive number", name, v)
		}
	}
	if math.IsNaN(bar.Volume) || math.IsInf(bar.Volume, 0) || bar.Volume < 0 {
		return fmt.Errorf("volume %v is negative or not finite", bar.Volume)
	}
	if bar.High < bar.Open || bar.High < bar.Close || bar.High < bar.Low {
		return fmt.Errorf("high %v is below open %v, close %v or low %v", bar.High, bar.Open, bar.Close, bar.Low)
	}
	if bar.Low > bar.Open || bar.Low > bar.Close {
		return fmt.Errorf("low %v is above open %v or close %v", bar.Low, bar.Open, bar.Close)
	}
	return nil
}

func isFiniteFeedPrice(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v > 0
}

type feedKeyState struct {
	Key          marketFeedKey
	IntervalMs   int64
	Required     int
	Capacity     int
	Bars         []feedBar
	Status       feedKeyStatus
	StatusDetail string
	LastRecvAt   time.Time
	LastSource   feedBarSource
	Pending      []feedBar
	InvalidCount int
	LastInvalid  string
	seq          uint64
	corr         feedKeyCorrection
	rlSeq        uint64
	weightHeld   bool
	sharedHeld   bool
	restVerified bool

	historyTarget   int
	historyLookback int
	historyShort    bool
	historyInflight bool
	historyErr      string
	historyFailures int
	historyRetryAt  time.Time
	repairFromMs    int64
}

func newFeedKeyState(key marketFeedKey, intervalMs int64, required int) *feedKeyState {
	capacity := required + hlFeedHistoryMargin
	return &feedKeyState{
		Key:           key,
		IntervalMs:    intervalMs,
		Required:      required,
		Capacity:      capacity,
		Status:        feedStatusBootstrapping,
		historyTarget: required,
	}
}

func (s *feedKeyState) incrementalAnchor() int64 {
	newest := s.Bars[len(s.Bars)-1].OpenMs
	if s.repairFromMs != 0 && s.repairFromMs < newest {
		return s.repairFromMs
	}
	return newest
}

func (s *feedKeyState) needsHistory() bool {
	return len(s.Bars) == 0 || s.historyLookback < s.historyTarget
}

func (s *feedKeyState) raiseRequired(required int) {
	if required <= s.Required {
		return
	}
	s.Required = required
	s.Capacity = required + hlFeedHistoryMargin
}

func (s *feedKeyState) indexOfOpen(openMs int64) (int, bool) {
	i := sort.Search(len(s.Bars), func(i int) bool { return s.Bars[i].OpenMs >= openMs })
	if i < len(s.Bars) && s.Bars[i].OpenMs == openMs {
		return i, true
	}
	return i, false
}

func (s *feedKeyState) insertAt(idx int, bar feedBar) {
	s.Bars = append(s.Bars, feedBar{})
	copy(s.Bars[idx+1:], s.Bars[idx:])
	s.Bars[idx] = bar
}

func (s *feedKeyState) trim() {
	if s.Capacity > 0 && len(s.Bars) > s.Capacity {
		s.Bars = append([]feedBar(nil), s.Bars[len(s.Bars)-s.Capacity:]...)
	}
}

func (s *feedKeyState) nextSeq() uint64 {
	s.seq++
	return s.seq
}

func (s *feedKeyState) recordInvalid(err error) {
	s.InvalidCount++
	s.LastInvalid = err.Error()
}

func applySocketBar(s *feedKeyState, bar feedBar) error {
	if err := validateFeedBar(bar, s.IntervalMs); err != nil {
		s.recordInvalid(err)
		return err
	}
	bar.Source = feedBarSourceSocket
	if s.Status == feedStatusBootstrapping {
		if len(s.Pending) >= feedPendingSocketCap {
			s.Pending = s.Pending[1:]
		}
		s.Pending = append(s.Pending, bar)
		return nil
	}
	storeSocketBar(s, bar)
	return nil
}

func storeSocketBar(s *feedKeyState, bar feedBar) {
	idx, found := s.indexOfOpen(bar.OpenMs)
	if found {
		stored := s.Bars[idx]
		if bar.CloseMs < stored.CloseMs {
			return
		}
		if stored.Source == feedBarSourceREST && bar.Volume < stored.Volume {
			return
		}
		bar.RestSeenAt = stored.RestSeenAt
		bar.Seq = s.nextSeq()
		s.Bars[idx] = bar
	} else {
		if len(s.Bars) >= s.Capacity && idx == 0 {
			return
		}
		bar.Seq = s.nextSeq()
		s.insertAt(idx, bar)
	}
	s.trim()
	if bar.RecvAt.After(s.LastRecvAt) {
		s.LastRecvAt = bar.RecvAt
	}
	s.LastSource = feedBarSourceSocket
}

func drainPendingSocketBars(s *feedKeyState) {
	pending := s.Pending
	s.Pending = nil
	for _, bar := range pending {
		storeSocketBar(s, bar)
	}
}

type mergeRestOutcome struct {
	Added    int
	Replaced int
	Kept     int
	Invalid  int
	Stored   int
}

func mergeRestRows(s *feedKeyState, raws []hlCandleRaw, requestedAt time.Time) mergeRestOutcome {
	var out mergeRestOutcome
	valid := make(map[int64]bool, len(raws))
	for _, raw := range raws {
		bar := feedBarFromRaw(raw, s.IntervalMs, feedBarSourceREST, requestedAt)
		if err := validateFeedBar(bar, s.IntervalMs); err != nil {
			s.recordInvalid(err)
			out.Invalid++
			continue
		}
		valid[bar.OpenMs] = true
		bar.RestSeenAt = requestedAt
		idx, found := s.indexOfOpen(bar.OpenMs)
		if found {
			stored := s.Bars[idx]
			replace, verified := feedRestBarDecision(stored, bar, requestedAt)
			if !replace {
				if verified && requestedAt.After(stored.RestSeenAt) {
					s.Bars[idx].RestSeenAt = requestedAt
				}
				out.Kept++
				continue
			}
			if stored.RestSeenAt.After(bar.RestSeenAt) {
				bar.RestSeenAt = stored.RestSeenAt
			}
			bar.Seq = s.nextSeq()
			s.Bars[idx] = bar
			out.Replaced++
			continue
		}
		if len(s.Bars) >= s.Capacity && idx == 0 {
			continue
		}
		bar.Seq = s.nextSeq()
		s.insertAt(idx, bar)
		out.Added++
	}
	s.trim()
	for openMs := range valid {
		if _, found := s.indexOfOpen(openMs); found {
			out.Stored++
		}
	}
	if out.Added+out.Replaced > 0 {
		if requestedAt.After(s.LastRecvAt) {
			s.LastRecvAt = requestedAt
			s.LastSource = feedBarSourceREST
		}
	}
	return out
}

type feedKeyReadiness struct {
	Key             marketFeedKey
	Bars            int
	Required        int
	Ready           bool
	Stale           bool
	StaleReason     string
	CoverageShort   bool
	Status          feedKeyStatus
	Detail          string
	FirstOpenMs     int64
	LastOpenMs      int64
	LastCloseMs     int64
	LastRecvAt      time.Time
	Source          string
	HistoryLookback int
	HistoryTarget   int
	HistoryErr      string
}

func feedReadyFloor(required int) int {
	if required < feedMinReadyBars {
		return required
	}
	return feedMinReadyBars
}

func feedSilenceLimit(intervalMs int64) time.Duration {
	limit := time.Duration(2*intervalMs) * time.Millisecond
	if limit < feedSilenceFloor {
		return feedSilenceFloor
	}
	return limit
}

func keyReadiness(s *feedKeyState, now time.Time, connected bool) feedKeyReadiness {
	out := feedKeyReadiness{
		Key:             s.Key,
		Bars:            len(s.Bars),
		Required:        s.Required,
		Status:          s.Status,
		Detail:          s.StatusDetail,
		LastRecvAt:      s.LastRecvAt,
		Source:          string(s.LastSource),
		HistoryLookback: s.historyLookback,
		HistoryTarget:   s.historyTarget,
		HistoryErr:      s.historyErr,
	}
	if s.historyLookback > 0 && s.historyLookback < out.Required {
		out.Required = s.historyLookback
	}
	if len(s.Bars) > 0 {
		out.FirstOpenMs = s.Bars[0].OpenMs
		out.LastOpenMs = s.Bars[len(s.Bars)-1].OpenMs
		out.LastCloseMs = s.Bars[len(s.Bars)-1].CloseMs
	}
	if s.Status == feedStatusFailed || s.Status == feedStatusBudget || s.Status == feedStatusRateLimited {
		return out
	}
	if s.Status == feedStatusRepairing {
		if out.Detail == "" {
			out.Detail = "awaiting reconnect repair"
		}
		return out
	}
	if len(s.Bars) == 0 {
		out.Status = feedStatusBootstrapping
		out.Detail = "no bars"
		return out
	}
	if s.historyLookback == 0 {
		out.Status = feedStatusBootstrapping
		out.Detail = "full history is not loaded"
		if s.historyErr != "" {
			out.Detail = "full history is not loaded: " + s.historyErr
		}
		return out
	}
	floor := feedReadyFloor(out.Required)
	if len(s.Bars) < floor {
		out.Status = feedStatusShort
		out.Detail = fmt.Sprintf("%d bars, below the %d-bar floor", len(s.Bars), floor)
		return out
	}
	out.CoverageShort = s.historyShort && len(s.Bars) < out.Required
	nowMs := now.UTC().UnixMilli()
	if nowMs-out.LastCloseMs > 2*s.IntervalMs+int64(feedStaleGrace/time.Millisecond) {
		out.Stale = true
		out.StaleReason = fmt.Sprintf("newest bar closed %dms ago, over %d intervals",
			nowMs-out.LastCloseMs, 2)
	} else if connected && !s.LastRecvAt.IsZero() && now.Sub(s.LastRecvAt) > feedSilenceLimit(s.IntervalMs) {
		out.Stale = true
		out.StaleReason = fmt.Sprintf("no socket update for %s while connected", now.Sub(s.LastRecvAt).Round(time.Second))
	}
	if out.Stale {
		out.Status = feedStatusStale
		out.Detail = out.StaleReason
		return out
	}
	out.Ready = true
	out.Status = feedStatusReady
	if out.CoverageShort {
		out.Detail = fmt.Sprintf("venue history is shorter than required (%d of %d bars)", len(s.Bars), out.Required)
	} else {
		out.Detail = ""
	}
	if s.historyLookback < s.historyTarget {
		pending := fmt.Sprintf("history covers a %d-bar lookback; the %d-bar load is pending", s.historyLookback, s.historyTarget)
		if s.historyErr != "" {
			pending += ": " + s.historyErr
		}
		if out.Detail != "" {
			pending = out.Detail + "; " + pending
		}
		out.Detail = pending
	}
	return out
}

type feedMid struct {
	Px     float64
	RecvAt time.Time
	Source string
}

type feedFundingRecord struct {
	Rate   float64 `json:"rate"`
	TimeMs int64   `json:"time"`
}

type feedFunding struct {
	Current    float64
	Avg7d      float64
	HasScalar  bool
	Records    []feedFundingRecord
	HasRecords bool
	FetchedAt  time.Time
	Source     string
	Err        string

	ScalarErr        string
	RecordsErr       string
	ScalarFetchedAt  time.Time
	RecordsFetchedAt time.Time
	RecordsContract  int
	RecordsFromMs    int64
	RecordsToMs      int64
	RecordsThroughMs int64

	scalarLimited     bool
	recordsLimited    bool
	scalarWeightHeld  bool
	recordsWeightHeld bool
	waitingForBars    bool
	openedAt          time.Time
	loadProgressAt    time.Time
	recordsSeq        uint64
	run               *feedFundingRun
}

type feedRestReason string

const (
	feedRestBootstrap feedRestReason = "bootstrap"
	feedRestRepair    feedRestReason = "repair"
	feedRestRecovery  feedRestReason = "recovery"
	feedRestSteady    feedRestReason = "steady"
	feedRestRefresh   feedRestReason = "refresh"
	feedRestRetry     feedRestReason = "retry"
	feedRestFunding   feedRestReason = "funding"
	feedRestMids      feedRestReason = "mids"
	feedRestLotMeta   feedRestReason = "lot_metadata"

	feedRestKillSwitch feedRestReason = "kill_switch_positions"
	feedRestTuningFlat feedRestReason = "tuning_flat_check"

	feedRestAccountingFunding feedRestReason = "accounting_funding"

	feedRestCorrection      feedRestReason = "correction"
	feedRestCorrectionRetry feedRestReason = "correction_retry"

	feedRestDrift feedRestReason = "backtest_drift"

	feedRestHLOpenOrders         feedRestReason = "hl_open_orders"
	feedRestHLLimitStatus        feedRestReason = "hl_limit_status"
	feedRestHLLimitExposure      feedRestReason = "hl_limit_exposure"
	feedRestHLCloseFills         feedRestReason = "hl_close_fills"
	feedRestHLEntryRecovery      feedRestReason = "hl_entry_recovery"
	feedRestHLManualATR          feedRestReason = "hl_manual_atr"
	feedRestHLQuoteRead          feedRestReason = "hl_quote_read"
	feedRestHLFillHistory        feedRestReason = "hl_fill_history"
	feedRestHLDiagnosticsCandles feedRestReason = "hl_diagnostics_candles"
	feedRestHLEntryReview        feedRestReason = "hl_entry_review"

	feedRestHLKillSwitchStatus feedRestReason = "hl_kill_switch_status"
	feedRestHLCloseStatus      feedRestReason = "hl_close_status"
	feedRestHLStopATR          feedRestReason = "hl_stop_atr"

	feedRestHLSignedClose  feedRestReason = "hl_signed_close"
	feedRestHLSignedStop   feedRestReason = "hl_signed_stop"
	feedRestHLSignedCancel feedRestReason = "hl_signed_cancel"
	feedRestHLSignedEntry  feedRestReason = "hl_signed_entry"
	feedRestHLFeeLookup    feedRestReason = "hl_fee_lookup"
	feedRestHLWalletCheck  feedRestReason = "hl_wallet_check"

	feedRestHLCycleState       feedRestReason = "hl_cycle_state"
	feedRestHLCloseSizing      feedRestReason = "hl_close_sizing"
	feedRestHLCircuitClose     feedRestReason = "hl_circuit_close"
	feedRestHLLiquidationAudit feedRestReason = "hl_liquidation_audit"
	feedRestHLCapitalBasis     feedRestReason = "hl_capital_basis"
	feedRestHLFillEvidence     feedRestReason = "hl_fill_evidence"
	feedRestHLBalanceReport    feedRestReason = "hl_balance_report"
	feedRestHLPythonRead       feedRestReason = "hl_python_read"
	feedRestHLTool             feedRestReason = "hl_tool"
	feedRestHLAccountJournal   feedRestReason = "hl_account_journal"
)

type feedMetrics struct {
	BootstrapCalls    int
	RepairCalls       int
	RecoveryCalls     int
	SteadyCandleCalls int
	CorrectionCalls   int
}

type feedAlert struct {
	Key    marketFeedKey
	Kind   string
	Detail string
	At     time.Time
}

type marketFeedOwner struct {
	feedMu sync.Mutex

	keys         map[marketFeedKey]*feedKeyState
	published    map[marketFeedKey]bool
	mids         map[string]feedMid
	midCoins     map[string]bool
	funding      map[string]*feedFunding
	fundingNeeds map[string]feedFundingNeed

	fundingCoverage   string
	fundingSeq        uint64
	fundingLastServed string
	accountingDue     map[string]time.Time

	observations map[feedObservationKey]*feedObservationState
	tradeFlows   map[feedObservationKey]*feedTradeFlowState
	books        map[feedObservationKey]*feedBookState
	bookSeq      uint64
	bookStates   uint64
	bookInstance string
	bookTick     time.Duration
	socketPing   time.Duration
	premiums     map[feedObservationKey]*feedPremiumState
	obsSession   uint64

	accountingCoins   map[string]bool
	accountingFunding map[string]*feedAccountingFunding
	recorder          *observationRecorder

	macro      map[feedMacroKey]*feedMacroPrepared
	macroNeeds map[feedMacroKey]feedMacroNeed

	gen        uint64
	subVersion uint64
	applySeq   uint64

	connected        bool
	lastConnectAt    time.Time
	lastDisconnectAt time.Time

	metrics feedMetrics

	corrOffsets    []time.Duration
	correction     feedCorrectionStats
	corrWindow     []time.Time
	corrPauseUntil time.Time
	corrRunning    bool
	requestLedger  *feedRequestLedger

	fetchSeq        uint64
	midsRateLimited bool
	midsWeightHeld  map[string]bool

	historyJitter  func(time.Duration) time.Duration
	historyTick    time.Duration
	historyWorkers int

	alerts chan feedAlert
	clock  func() time.Time
	logf   func(string, ...any)
}

func newMarketFeedOwner(clock func() time.Time, logf func(string, ...any)) *marketFeedOwner {
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	if logf == nil {
		logf = func(string, ...any) {}
	}
	return &marketFeedOwner{
		keys:         make(map[marketFeedKey]*feedKeyState),
		published:    make(map[marketFeedKey]bool),
		mids:         make(map[string]feedMid),
		midCoins:     make(map[string]bool),
		funding:      make(map[string]*feedFunding),
		fundingNeeds: make(map[string]feedFundingNeed),
		observations: make(map[feedObservationKey]*feedObservationState),
		tradeFlows:   make(map[feedObservationKey]*feedTradeFlowState),
		books:        make(map[feedObservationKey]*feedBookState),
		bookInstance: boundedBookInstance(newFeedInstanceID(clock().UTC())),
		bookTick:     feedBookTickEvery,
		socketPing:   feedSocketPingEvery,
		premiums:     make(map[feedObservationKey]*feedPremiumState),

		accountingCoins:   make(map[string]bool),
		accountingFunding: make(map[string]*feedAccountingFunding),
		accountingDue:     make(map[string]time.Time),
		midsWeightHeld:    make(map[string]bool),
		macro:             make(map[feedMacroKey]*feedMacroPrepared),
		macroNeeds:        make(map[feedMacroKey]feedMacroNeed),
		corrOffsets:       append([]time.Duration(nil), feedCorrectionOffsets...),
		historyJitter:     feedHistoryRandomJitter,
		historyTick:       feedHistoryTick,
		historyWorkers:    feedHistoryWorkers,
		alerts:            make(chan feedAlert, feedAlertChannelDepth),
		clock:             clock,
		logf:              logf,
	}
}

func (o *marketFeedOwner) SetRequestLedger(l *feedRequestLedger) {
	o.feedMu.Lock()
	defer o.feedMu.Unlock()
	o.requestLedger = l
}

func (o *marketFeedOwner) now() time.Time {
	return o.clock().UTC()
}

func (o *marketFeedOwner) raiseAlert(key marketFeedKey, kind, detail string) {
	select {
	case o.alerts <- feedAlert{Key: key, Kind: kind, Detail: detail, At: o.now()}:
	default:
	}
}

func (o *marketFeedOwner) DrainAlerts() []feedAlert {
	var out []feedAlert
	for {
		select {
		case a := <-o.alerts:
			out = append(out, a)
		default:
			return out
		}
	}
}

func (o *marketFeedOwner) countRestCall(reason feedRestReason) {
	o.feedMu.Lock()
	defer o.feedMu.Unlock()
	switch reason {
	case feedRestBootstrap:
		o.metrics.BootstrapCalls++
	case feedRestRepair:
		o.metrics.RepairCalls++
	case feedRestRecovery:
		o.metrics.RecoveryCalls++
	case feedRestCorrection, feedRestCorrectionRetry:
		o.metrics.CorrectionCalls++
	default:
		o.metrics.SteadyCandleCalls++
	}
}

func (o *marketFeedOwner) Metrics() feedMetrics {
	o.feedMu.Lock()
	defer o.feedMu.Unlock()
	return o.metrics
}

func (o *marketFeedOwner) Generation() uint64 {
	o.feedMu.Lock()
	defer o.feedMu.Unlock()
	return o.gen
}

func (o *marketFeedOwner) SubscriptionVersion() uint64 {
	o.feedMu.Lock()
	defer o.feedMu.Unlock()
	return o.subVersion
}

func (o *marketFeedOwner) Subscriptions() ([]marketFeedKey, []string, uint64) {
	o.feedMu.Lock()
	defer o.feedMu.Unlock()
	keys := make([]marketFeedKey, 0, len(o.keys))
	for k := range o.keys {
		keys = append(keys, k)
	}
	sortMarketFeedKeys(keys)
	coins := make([]string, 0, len(o.midCoins))
	for c := range o.midCoins {
		coins = append(coins, c)
	}
	sort.Strings(coins)
	return keys, coins, o.subVersion
}

func (o *marketFeedOwner) SetConnected(connected bool) {
	o.feedMu.Lock()
	changed := o.connected != connected
	o.connected = connected
	now := o.now()
	if changed {
		if connected {
			o.lastConnectAt = now
			o.obsSession++
		} else {
			o.lastDisconnectAt = now
			o.markObservationsDisconnectedLocked(now.UnixMilli())
			for _, st := range o.keys {
				if len(st.Bars) > 0 && st.repairFromMs == 0 {
					st.repairFromMs = st.Bars[len(st.Bars)-1].OpenMs
				}
				if st.Status == feedStatusReady || st.Status == feedStatusStale {
					st.Status = feedStatusRepairing
					st.StatusDetail = "socket disconnected"
				}
			}
		}
	}
	if changed && o.recorder != nil {
		state := "disconnected"
		if connected {
			state = "connected"
		}
		o.recorder.offer(observationRecord{Kind: "conn", State: state, RecvMs: now.UnixMilli(), Session: o.obsSession})
	}
	o.feedMu.Unlock()
}

func (o *marketFeedOwner) Connected() bool {
	o.feedMu.Lock()
	defer o.feedMu.Unlock()
	return o.connected
}

func (o *marketFeedOwner) IngestSocketCandle(key marketFeedKey, raw hlCandleRaw, recvAt time.Time) {
	o.feedMu.Lock()
	defer o.feedMu.Unlock()
	st := o.keys[key]
	if st == nil {
		return
	}
	bar := feedBarFromRaw(raw, st.IntervalMs, feedBarSourceSocket, recvAt.UTC())
	if err := applySocketBar(st, bar); err != nil {
		o.logf("[feed] %s: dropped an invalid candle update: %v", key, err)
		return
	}
}

func (o *marketFeedOwner) IngestMids(mids map[string]float64, recvAt time.Time, source string) {
	o.feedMu.Lock()
	defer o.feedMu.Unlock()
	for coin, px := range mids {
		if !o.midCoins[coin] {
			continue
		}
		if !isFiniteFeedPrice(px) {
			continue
		}
		o.mids[coin] = feedMid{Px: px, RecvAt: recvAt.UTC(), Source: source}
	}
}

func (o *marketFeedOwner) MarkKeyRecovered(key marketFeedKey) {
	o.feedMu.Lock()
	defer o.feedMu.Unlock()
	st := o.keys[key]
	if st == nil {
		return
	}
	if st.Status == feedStatusRepairing {
		st.Status = feedStatusReady
		st.StatusDetail = ""
	}
}

func (o *marketFeedOwner) keysAwaitingRepair() []marketFeedKey {
	o.feedMu.Lock()
	defer o.feedMu.Unlock()
	out := make([]marketFeedKey, 0, len(o.keys))
	for key, st := range o.keys {
		if st.Status == feedStatusRepairing {
			out = append(out, key)
		}
	}
	sortMarketFeedKeys(out)
	return out
}

func (o *marketFeedOwner) sharedHeldKeys() map[marketFeedKey]bool {
	o.feedMu.Lock()
	defer o.feedMu.Unlock()
	out := map[marketFeedKey]bool{}
	for k, st := range o.keys {
		if st.sharedHeld {
			out[k] = true
		}
	}
	return out
}

func (o *marketFeedOwner) markKeyUnready(key marketFeedKey, status feedKeyStatus, detail string) {
	o.feedMu.Lock()
	defer o.feedMu.Unlock()
	if st := o.keys[key]; st != nil {
		st.Status = status
		st.StatusDetail = detail
	}
}

func (o *marketFeedOwner) Readiness() []feedKeyReadiness {
	o.feedMu.Lock()
	defer o.feedMu.Unlock()
	now := o.now()
	out := make([]feedKeyReadiness, 0, len(o.keys))
	for _, st := range o.keys {
		out = append(out, keyReadiness(st, now, o.connectedForReadinessLocked(now)))
	}
	sort.Slice(out, func(i, j int) bool { return marketFeedKeyLess(out[i].Key, out[j].Key) })
	return out
}

func (o *marketFeedOwner) connectedForReadinessLocked(now time.Time) bool {
	if !o.connected {
		return false
	}
	if o.lastConnectAt.IsZero() {
		return true
	}
	return now.Sub(o.lastConnectAt) > feedReconnectGrace
}

type marketFeedHealth struct {
	Mode         string                    `json:"mode"`
	Connected    bool                      `json:"connected"`
	Generation   uint64                    `json:"generation"`
	LastSnapshot string                    `json:"last_snapshot,omitempty"`
	Metrics      feedMetrics               `json:"metrics"`
	Keys         []marketFeedHealthKey     `json:"keys"`
	Mids         []marketFeedHealthMid     `json:"mids,omitempty"`
	Observations []marketFeedHealthObs     `json:"observations,omitempty"`
	Shared       *sharedFeedStatus         `json:"shared,omitempty"`
	Correction   *feedCorrectionHealth     `json:"correction,omitempty"`
	Requests     *feedBudgetTotals         `json:"requests,omitempty"`
	RateLimit    []feedRateLimitHostStatus `json:"rate_limit,omitempty"`
	Weight       *feedWeightStatus         `json:"weight,omitempty"`
}

type marketFeedHealthKey struct {
	Key               string `json:"key"`
	Status            string `json:"status"`
	Bars              int    `json:"bars"`
	Required          int    `json:"required"`
	Ready             bool   `json:"ready"`
	Stale             bool   `json:"stale,omitempty"`
	CoverageShort     bool   `json:"coverage_short,omitempty"`
	Detail            string `json:"detail,omitempty"`
	LastCloseMs       int64  `json:"last_close_ms,omitempty"`
	CorrectionPending int    `json:"correction_pending,omitempty"`
	CorrectionOverdue int    `json:"correction_overdue,omitempty"`
	CorrectionError   string `json:"correction_error,omitempty"`
	HistoryLookback   int    `json:"history_lookback"`
	HistoryTarget     int    `json:"history_target"`
	HistoryError      string `json:"history_error,omitempty"`
}

type marketFeedHealthObs struct {
	Key        string `json:"key"`
	Status     string `json:"status"`
	Ready      bool   `json:"ready"`
	Samples    int    `json:"samples"`
	CoveredMs  int64  `json:"covered_ms"`
	WindowMs   int64  `json:"window_ms"`
	LastRecvMs int64  `json:"last_recv_ms,omitempty"`
	OpenGap    bool   `json:"open_gap,omitempty"`
	Received   uint64 `json:"received"`
	Refreshed  uint64 `json:"refreshed"`
	Rejected   uint64 `json:"rejected"`
	LastReject string `json:"last_reject,omitempty"`
	Detail     string `json:"detail,omitempty"`

	CompleteIntervals int    `json:"complete_intervals,omitempty"`
	FrontierMs        int64  `json:"frontier_ms,omitempty"`
	Duplicates        uint64 `json:"duplicates,omitempty"`
	Conflicts         uint64 `json:"conflicts,omitempty"`
	Late              uint64 `json:"late,omitempty"`
	Invalid           uint64 `json:"invalid_intervals,omitempty"`

	ProfileSessionMs    int64  `json:"profile_session_ms,omitempty"`
	ProfilesFinal       uint64 `json:"profiles_final,omitempty"`
	ProfilesUnavailable uint64 `json:"profiles_unavailable,omitempty"`
}

type marketFeedHealthMid struct {
	Coin     string  `json:"coin"`
	Px       float64 `json:"px"`
	AgeMs    int64   `json:"age_ms"`
	Source   string  `json:"source"`
	Stale    bool    `json:"stale,omitempty"`
	Complete bool    `json:"complete"`
}

func (o *marketFeedOwner) Health(lastSnapshotID string) marketFeedHealth {
	readiness := o.Readiness()
	obsReadiness := o.ObservationReadiness()
	tradeReadiness := o.TradeFlowReadiness()
	profileReadiness := o.VolumeProfileReadiness()
	premReady := o.PremiumReadiness()
	o.feedMu.Lock()
	now := o.now()
	health := marketFeedHealth{
		Mode:         marketFeedWebsocket,
		Connected:    o.connected,
		Generation:   o.gen,
		LastSnapshot: lastSnapshotID,
		Metrics:      o.metrics,
		Correction:   o.correctionHealthLocked(),
	}
	if o.requestLedger != nil {
		totals := o.requestLedger.snapshot()
		health.Requests = &totals
		health.RateLimit = o.requestLedger.rateLimitStatus()
		w := o.requestLedger.weightStatus()
		health.Weight = &w
	}
	perKey := make(map[marketFeedKey]feedKeyCorrection, len(o.keys))
	for k, st := range o.keys {
		perKey[k] = st.corr
	}
	coins := make([]string, 0, len(o.midCoins))
	for c := range o.midCoins {
		coins = append(coins, c)
	}
	sort.Strings(coins)
	for _, coin := range coins {
		mid, ok := o.mids[coin]
		entry := marketFeedHealthMid{Coin: coin, Complete: ok}
		if ok {
			entry.Px = mid.Px
			entry.AgeMs = now.Sub(mid.RecvAt).Milliseconds()
			entry.Source = mid.Source
			entry.Stale = now.Sub(mid.RecvAt) > feedMidStaleAfter
		}
		health.Mids = append(health.Mids, entry)
	}
	o.feedMu.Unlock()

	for _, r := range obsReadiness {
		health.Observations = append(health.Observations, marketFeedHealthObs{
			Key: r.Key.PayloadID(), Status: r.Status, Ready: r.Ready, Samples: r.Samples,
			CoveredMs: r.CoveredMs, WindowMs: r.WindowMs, LastRecvMs: r.LastRecvMs, OpenGap: r.OpenGap,
			Received: r.Stats.Received, Refreshed: r.Stats.Refreshed, Rejected: r.Stats.Rejected,
			LastReject: r.Stats.LastReject, Detail: r.Detail,
		})
	}
	for _, r := range tradeReadiness {
		health.Observations = append(health.Observations, marketFeedHealthObs{
			Key: r.Key.PayloadID(), Status: r.Status, Ready: r.Ready,
			CoveredMs: r.CoveredMs, WindowMs: r.WindowMs, OpenGap: r.OpenGap,
			Received: r.Stats.Received, Rejected: r.Stats.Rejected,
			LastReject: r.Stats.LastReject, Detail: r.Detail,
			CompleteIntervals: r.Complete, FrontierMs: r.FrontierMs, Duplicates: r.Stats.Duplicates,
			Conflicts: r.Stats.Conflicts, Late: r.Stats.Late, Invalid: r.Stats.Invalid,
		})
	}
	for _, r := range profileReadiness {
		detail := r.Detail
		if r.Code != "" {
			detail = r.Code + ": " + detail
		}
		health.Observations = append(health.Observations, marketFeedHealthObs{
			Key: r.Key.PayloadID(), Status: r.Status, Ready: r.Ready, WindowMs: feedProfileWindowMs, Detail: detail,
			Received: r.Stats.Accepted, ProfileSessionMs: r.SessionStartMs, ProfilesFinal: r.Stats.Finalized,
			ProfilesUnavailable: r.Stats.Unavailable, Invalid: r.Stats.Invalidated,
		})
	}
	for _, r := range o.BookReadiness() {
		health.Observations = append(health.Observations, marketFeedHealthObs{
			Key: r.Key.PayloadID(), Status: r.Status, Ready: r.Ready, Samples: r.Observations,
			CoveredMs: r.CoveredMs, WindowMs: r.WindowMs, LastRecvMs: r.LastRecvMs,
			Received: r.Stats.Frames, Rejected: r.Stats.Rejected, LastReject: r.Stats.LastReject, Detail: r.Detail,
			Duplicates: r.Stats.Duplicates, Conflicts: r.Stats.Conflicts, Late: r.Stats.OutOfOrder,
		})
	}
	for _, r := range premReady {
		health.Observations = append(health.Observations, marketFeedHealthObs{
			Key: r.Key.PayloadID(), Status: r.Status, Ready: r.Ready, Samples: r.Samples,
			CoveredMs: r.CoveredMs, WindowMs: r.WindowMs, LastRecvMs: r.LastRecvMs, OpenGap: r.OpenGap,
			Received: r.Stats.QuoteFrames + r.Stats.CtxFrames, Rejected: r.Stats.Rejected,
			LastReject: r.Stats.LastReject, Detail: r.Detail,
			Duplicates: r.Stats.QuoteDuplicates, Conflicts: r.Stats.QuoteConflicts, Invalid: r.Stats.Invalid,
		})
	}
	sort.SliceStable(health.Observations, func(i, j int) bool { return health.Observations[i].Key < health.Observations[j].Key })
	for _, r := range readiness {
		health.Keys = append(health.Keys, marketFeedHealthKey{
			Key:           r.Key.String(),
			Status:        string(r.Status),
			Bars:          r.Bars,
			Required:      r.Required,
			Ready:         r.Ready,
			Stale:         r.Stale,
			CoverageShort: r.CoverageShort,
			Detail:        r.Detail,
			LastCloseMs:   r.LastCloseMs,

			CorrectionPending: perKey[r.Key].pendingBars,
			CorrectionOverdue: perKey[r.Key].overdueBars,
			CorrectionError:   perKey[r.Key].lastErr,
			HistoryLookback:   r.HistoryLookback,
			HistoryTarget:     r.HistoryTarget,
			HistoryError:      r.HistoryErr,
		})
	}
	return health
}

type marketFeedStatusHolder struct {
	statusMu   sync.Mutex
	owner      *marketFeedOwner
	shared     *sharedFeedClient
	snapshotID string
}

func (h *marketFeedStatusHolder) setShared(client *sharedFeedClient) {
	h.statusMu.Lock()
	defer h.statusMu.Unlock()
	h.shared = client
}

var globalMarketFeedStatus = &marketFeedStatusHolder{}

func (h *marketFeedStatusHolder) setOwner(owner *marketFeedOwner) {
	h.statusMu.Lock()
	defer h.statusMu.Unlock()
	h.owner = owner
}

func (h *marketFeedStatusHolder) setSnapshotID(id string) {
	h.statusMu.Lock()
	defer h.statusMu.Unlock()
	h.snapshotID = id
}

func (h *marketFeedStatusHolder) read() (*marketFeedOwner, string) {
	h.statusMu.Lock()
	defer h.statusMu.Unlock()
	return h.owner, h.snapshotID
}

func marketFeedStatusBlock() *marketFeedHealth {
	globalMarketFeedStatus.statusMu.Lock()
	shared := globalMarketFeedStatus.shared
	sharedID := globalMarketFeedStatus.snapshotID
	globalMarketFeedStatus.statusMu.Unlock()
	if shared != nil {
		return &marketFeedHealth{Mode: marketFeedShared, LastSnapshot: sharedID, Keys: []marketFeedHealthKey{}, Shared: shared.status()}
	}
	owner, snapshotID := globalMarketFeedStatus.read()
	if owner == nil {
		return &marketFeedHealth{Mode: marketFeedREST}
	}
	health := owner.Health(snapshotID)
	return &health
}

func formatFeedMetrics(m feedMetrics) string {
	return fmt.Sprintf("rest{bootstrap,repair,recovery,correction}=%d,%d,%d,%d steady_candle_rest=%d",
		m.BootstrapCalls, m.RepairCalls, m.RecoveryCalls, m.CorrectionCalls, m.SteadyCandleCalls)
}

func feedKeySummary(readiness []feedKeyReadiness) string {
	parts := make([]string, 0, len(readiness))
	for _, r := range readiness {
		parts = append(parts, r.Key.PayloadID()+"="+string(r.Status))
	}
	return strings.Join(parts, " ")
}
