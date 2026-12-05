package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"
)

const (
	marketSnapshotVersion = 4
	marketPayloadMaxBytes = 8 << 20
)

type marketFrame struct {
	Rows               []hlCandleRow      `json:"rows"`
	Required           int                `json:"required"`
	Bars               int                `json:"bars"`
	CoverageShort      bool               `json:"coverage_short"`
	FirstOpenMs        int64              `json:"first_open_ms"`
	LastOpenMs         int64              `json:"last_open_ms"`
	LastCloseMs        int64              `json:"last_close_ms"`
	LastRecvAtMs       int64              `json:"last_recv_at_ms"`
	Source             string             `json:"source"`
	Ready              bool               `json:"ready"`
	Stale              bool               `json:"stale,omitempty"`
	StaleReason        string             `json:"stale_reason,omitempty"`
	FormingBarIncluded bool               `json:"forming_bar_included"`
	Timing             *marketFrameTiming `json:"timing,omitempty"`
}

type marketFrameTiming struct {
	Rule       string   `json:"rule"`
	IntervalMs int64    `json:"interval_ms"`
	Bars       [][3]any `json:"bars"`
}

const marketFrameTimingRuleHyperliquid = "hyperliquid_native_close"

type marketMidPayload struct {
	Px        float64 `json:"px"`
	RecvAtMs  int64   `json:"recv_at_ms"`
	Source    string  `json:"source"`
	AgeMs     int64   `json:"age_ms"`
	Stale     bool    `json:"stale,omitempty"`
	Confirmed bool    `json:"confirmed"`
}

type marketFundingPayload struct {
	Current     float64             `json:"current"`
	Avg7d       float64             `json:"avg_7d"`
	HasScalar   bool                `json:"has_scalar"`
	Records     []feedFundingRecord `json:"records,omitempty"`
	HasRecords  bool                `json:"has_records"`
	FetchedAtMs int64               `json:"fetched_at_ms"`
	Source      string              `json:"source"`
	Error       string              `json:"error,omitempty"`

	ScalarError      string `json:"scalar_error,omitempty"`
	RecordsError     string `json:"records_error,omitempty"`
	RecordsContract  int    `json:"records_contract,omitempty"`
	RecordsFromMs    int64  `json:"records_from_ms,omitempty"`
	RecordsToMs      int64  `json:"records_to_ms,omitempty"`
	RecordsThroughMs int64  `json:"records_through_ms,omitempty"`
}

type marketPayload struct {
	Version          int                                   `json:"version"`
	SnapshotID       string                                `json:"snapshot_id"`
	Generation       uint64                                `json:"generation"`
	SealedAtMs       int64                                 `json:"sealed_at_ms"`
	Frames           map[string]marketFrame                `json:"frames"`
	Mids             map[string]marketMidPayload           `json:"mids,omitempty"`
	Funding          map[string]marketFundingPayload       `json:"funding,omitempty"`
	Observations     map[string]marketObservationPayload   `json:"observations,omitempty"`
	TradeFlows       map[string]marketTradeFlowPayload     `json:"trade_flows,omitempty"`
	VolumeProfiles   map[string]marketVolumeProfilePayload `json:"volume_profiles,omitempty"`
	L2Books          map[string]marketL2BookPayload        `json:"l2_books,omitempty"`
	L2BooksRefused   string                                `json:"l2_books_refused,omitempty"`
	Premiums         map[string]marketPremiumPayload       `json:"perp_premiums,omitempty"`
	MacroEvents      map[string]marketMacroEventsPayload   `json:"macro_events,omitempty"`
	MacroQuotes      map[string]marketMacroQuotesPayload   `json:"macro_quotes,omitempty"`
	FeedComplete     bool                                  `json:"feed_complete"`
	DecisionCutoffMs int64                                 `json:"decision_cutoff_ms,omitempty"`
}

type marketSnapshotKey struct {
	Key               marketFeedKey
	IntervalMs        int64
	Bars              []feedBar
	Readiness         feedKeyReadiness
	FilledFrom        string
	restVerified      bool
	FormingBarOmitted bool
}

type marketSnapshot struct {
	Version           int
	EvaluationID      string
	ConfigGeneration  uint64
	SealedAt          time.Time
	Connected         bool
	Metrics           feedMetrics
	Deadline          time.Time
	MarksAgeFromNow   bool
	CorrectionUnknown bool

	keys         map[marketFeedKey]*marketSnapshotKey
	mids         map[string]feedMid
	funding      map[string]feedFunding
	observations map[feedObservationKey]*marketSnapshotObservation
	tradeFlows   map[feedObservationKey]*marketSnapshotTradeFlow
	profiles     map[feedObservationKey]*marketSnapshotProfile
	books        map[feedObservationKey]*marketSnapshotBook
	premiums     map[feedObservationKey]*marketSnapshotPremium
	macro        map[feedMacroKey]*marketSnapshotMacro

	accountingFunding map[string]feedAccountingFunding
}

type cycleMarketRequirement struct {
	Key      marketFeedKey
	Required int
}

type cycleMarketRequirements struct {
	Keys            []cycleMarketRequirement
	Coins           []string
	Funding         map[string]feedFundingNeed
	FundingCoverage string
	Observations    map[feedObservationKey]int64
	AccountingCoins []string
	Macro           map[feedMacroKey]int64
	Books           map[feedObservationKey]feedBookNeed
}

func cycleRequirementsForDue(due []StrategyConfig, req feedRequirements) cycleMarketRequirements {
	need := make(map[marketFeedKey]int)
	coins := make(map[string]bool)
	funding := make(map[string]feedFundingNeed)
	observations := make(map[feedObservationKey]int64)
	macro := make(map[feedMacroKey]int64)
	books := make(map[feedObservationKey]feedBookNeed)
	raise := func(key marketFeedKey, required int) {
		if existing, ok := need[key]; !ok || required > existing {
			need[key] = required
		}
	}
	for _, sc := range due {
		entry, ok := req.Strategies[sc.ID]
		if !ok {
			continue
		}
		raise(entry.Signal, entry.SignalLookback)
		coins[entry.Coin] = true
		if entry.HasHTF {
			raise(entry.HTF, entry.HTFLookback)
		}
		if entry.HasRegime {
			raise(entry.Regime, entry.RegimeLookback)
		}
		if entry.HasLeader {
			raise(entry.Leader, entry.LeaderLookback)
		}
		if entry.HasResearchHTF {
			raise(entry.ResearchHTF, entry.ResearchHTFRow)
		}
		if entry.FundingScalar || entry.FundingRecords {
			funding[entry.Coin] = funding[entry.Coin].merge(entry.fundingNeed())
		}
		for key, window := range entry.observationNeeds() {
			if existing, ok := observations[key]; !ok || window > existing {
				observations[key] = window
			}
		}
		for key, window := range entry.macroNeeds() {
			if existing, ok := macro[key]; !ok || window > existing {
				macro[key] = window
			}
		}
		for key, bn := range entry.bookNeeds() {
			addBookNeed(books, key, bn, nil)
		}
	}
	for _, coin := range req.MidCoins {
		coins[coin] = true
	}
	out := cycleMarketRequirements{Funding: funding, FundingCoverage: fundingCoverageID(req.Funding), Observations: observations, Macro: macro, Books: books}
	out.AccountingCoins = append(out.AccountingCoins, req.AccountingCoins...)
	for key, required := range need {
		out.Keys = append(out.Keys, cycleMarketRequirement{Key: key, Required: required})
	}
	sort.Slice(out.Keys, func(i, j int) bool { return marketFeedKeyLess(out.Keys[i].Key, out.Keys[j].Key) })
	for coin := range coins {
		out.Coins = append(out.Coins, coin)
	}
	sort.Strings(out.Coins)
	return out
}

func (o *marketFeedOwner) publishedKey(key marketFeedKey) bool {
	o.feedMu.Lock()
	defer o.feedMu.Unlock()
	return o.published[key]
}

func (o *marketFeedOwner) recoverKeyOnce(ctx context.Context, key marketFeedKey) error {
	return o.fetchIncremental(ctx, key, feedRestRecovery)
}

func sealCycleMarketSnapshot(ctx context.Context, o *marketFeedOwner, reqs cycleMarketRequirements,
	evaluationID string, now time.Time) *marketSnapshot {
	if o == nil {
		return nil
	}
	prepareMarketSnapshot(ctx, o, reqs)
	return freezeMarketSnapshot(o, reqs, evaluationID, now, now)
}

func prepareMarketSnapshot(ctx context.Context, o *marketFeedOwner, reqs cycleMarketRequirements) {
	for _, cr := range reqs.Keys {
		readiness, tracked := o.readinessFor(cr.Key)
		if !tracked {
			continue
		}
		if readiness.Ready && !readiness.Stale {
			continue
		}
		if err := o.recoverKeyOnce(ctx, cr.Key); err != nil {
			if feedFetchTypedResult(err) {
				continue
			}
			o.logf("[feed] %s: cycle recovery failed: %v", cr.Key, err)
			if !feedRateLimitErr(err) && !errors.Is(err, errFeedWeightRefused) {
				o.raiseAlert(cr.Key, "recovery_failed", err.Error())
			}
		}
	}
	o.EnsureFunding(ctx, feedFundingPlan{Needs: reqs.Funding, CoverageID: reqs.FundingCoverage})
}

func freezeMarketSnapshot(o *marketFeedOwner, reqs cycleMarketRequirements, evaluationID string, now, cutoff time.Time) *marketSnapshot {
	o.feedMu.Lock()
	defer o.feedMu.Unlock()
	snap := &marketSnapshot{
		Version:          marketSnapshotVersion,
		EvaluationID:     evaluationID,
		ConfigGeneration: o.gen,
		SealedAt:         now.UTC(),
		Connected:        o.connected,
		Metrics:          o.metrics,
		keys:             make(map[marketFeedKey]*marketSnapshotKey, len(reqs.Keys)),
		mids:             make(map[string]feedMid, len(reqs.Coins)),
		funding:          make(map[string]feedFunding),
		observations:     make(map[feedObservationKey]*marketSnapshotObservation, len(reqs.Observations)),
		tradeFlows:       make(map[feedObservationKey]*marketSnapshotTradeFlow),
		profiles:         make(map[feedObservationKey]*marketSnapshotProfile),
		books:            make(map[feedObservationKey]*marketSnapshotBook, len(reqs.Books)),
		premiums:         make(map[feedObservationKey]*marketSnapshotPremium),
		macro:            make(map[feedMacroKey]*marketSnapshotMacro, len(reqs.Macro)),
	}
	connected := o.connectedForReadinessLocked(now)
	for _, cr := range reqs.Keys {
		st := o.keys[cr.Key]
		if st == nil || !o.published[cr.Key] {
			continue
		}
		frozen := &marketSnapshotKey{
			Key:          cr.Key,
			IntervalMs:   st.IntervalMs,
			Bars:         append([]feedBar(nil), st.Bars...),
			Readiness:    keyReadiness(st, now, connected),
			restVerified: st.restVerified,
		}
		snap.keys[cr.Key] = frozen
	}
	for _, coin := range reqs.Coins {
		if mid, ok := o.mids[coin]; ok {
			snap.mids[coin] = mid
		}
	}
	coverageOK := o.coverageMatchesLocked(reqs.FundingCoverage)
	for coin, need := range reqs.Funding {
		if !need.Scalar && !need.Records {
			continue
		}
		if f, ok := o.freezeFundingLocked(coin, need, now.UTC(), coverageOK); ok {
			snap.funding[coin] = f
		}
	}
	o.tickTradeFlowsLocked(now.UTC().UnixMilli())
	o.tickPremiumsLocked(now.UTC().UnixMilli())
	for key, window := range reqs.Observations {
		if key.Kind == feedObservationPerpPremium {
			if st := o.premiums[key]; st != nil {
				snap.premiums[key] = freezePremium(st, window, cutoff.UTC().UnixMilli(), now.UTC().UnixMilli())
			}
			continue
		}
		if key.Kind == feedObservationTradeFlow {
			if st := o.tradeFlows[key]; st != nil {
				snap.tradeFlows[key] = freezeTradeFlow(st, window, cutoff.UTC().UnixMilli(), now.UTC().UnixMilli())
			}
			continue
		}
		if key.Kind == feedObservationVolumeProfile {
			snap.profiles[key] = freezeVolumeProfile(o.profileStateLocked(key.Coin), key, window, cutoff.UTC().UnixMilli(), now.UTC().UnixMilli())
			continue
		}
		st := o.observations[key]
		if st == nil {
			continue
		}
		snap.observations[key] = freezeObservation(st, window, cutoff.UTC().UnixMilli(), now.UTC().UnixMilli())
	}
	for key, window := range reqs.Macro {
		snap.macro[key] = freezeMacroLocked(o.macro[key], key, window, cutoff.UTC().UnixMilli())
	}
	o.tickBooksLocked(now.UTC().UnixMilli())
	for key, need := range reqs.Books {
		if st := o.books[key]; st != nil {
			snap.books[key] = freezeBook(st, need, o.bookInstance, cutoff.UTC().UnixMilli(), now.UTC().UnixMilli())
		}
	}
	o.freezeAccountingFundingLocked(snap, reqs.AccountingCoins)
	return snap
}

func (o *marketFeedOwner) readinessFor(key marketFeedKey) (feedKeyReadiness, bool) {
	o.feedMu.Lock()
	defer o.feedMu.Unlock()
	st := o.keys[key]
	if st == nil {
		return feedKeyReadiness{Key: key}, false
	}
	now := o.now()
	return keyReadiness(st, now, o.connectedForReadinessLocked(now)), true
}

func (s *marketSnapshot) age(now time.Time) time.Duration {
	if s == nil {
		return 0
	}
	age := now.UTC().Sub(s.SealedAt)
	if !s.Deadline.IsZero() {
		if sinceDeadline := now.UTC().Sub(s.Deadline); sinceDeadline > age {
			age = sinceDeadline
		}
	}
	return age
}

func feedDecisionAgeLimit(intervalSeconds int) time.Duration {
	half := time.Duration(intervalSeconds) * time.Second / 2
	if half < feedDecisionAgeFloor {
		return feedDecisionAgeFloor
	}
	return half
}

func (s *marketSnapshot) decisionCutoff() time.Time {
	if s == nil {
		return time.Time{}
	}
	if !s.Deadline.IsZero() && s.Deadline.Before(s.SealedAt) {
		return s.Deadline.UTC()
	}
	return s.SealedAt.UTC()
}

func (s *marketSnapshot) frameFor(key marketFeedKey, required int) (marketFrame, bool) {
	return s.frameWithTiming(key, required, false)
}

func (s *marketSnapshot) formingBarHold(key marketFeedKey, closedOnly bool) string {
	if entry := s.keys[key]; !closedOnly && entry != nil && entry.FormingBarOmitted {
		return fmt.Sprintf("sealed snapshot reused %s without the forming bar this strategy needs", key.PayloadID())
	}
	return ""
}

func (s *marketSnapshot) frameWithTiming(key marketFeedKey, required int, timing bool) (marketFrame, bool) {
	if s == nil {
		return marketFrame{}, false
	}
	entry, ok := s.keys[key]
	if !ok || entry == nil {
		return marketFrame{}, false
	}
	if !entry.Readiness.Ready {
		return marketFrame{}, false
	}
	if required > 0 && entry.Readiness.Required < required {
		return marketFrame{}, false
	}
	bars := entry.Bars
	if required > 0 && len(bars) > required {
		bars = bars[len(bars)-required:]
	}
	if len(bars) == 0 {
		return marketFrame{}, false
	}
	rows := make([]hlCandleRow, 0, len(bars))
	for _, b := range bars {
		rows = append(rows, b.row())
	}
	frame := marketFrame{
		Rows:               rows,
		Required:           required,
		Bars:               len(bars),
		CoverageShort:      len(bars) < required,
		FirstOpenMs:        bars[0].OpenMs,
		LastOpenMs:         bars[len(bars)-1].OpenMs,
		LastCloseMs:        bars[len(bars)-1].CloseMs,
		Source:             entry.Readiness.Source,
		Ready:              entry.Readiness.Ready,
		Stale:              entry.Readiness.Stale,
		StaleReason:        entry.Readiness.StaleReason,
		FormingBarIncluded: !entry.FormingBarOmitted,
	}
	if !entry.Readiness.LastRecvAt.IsZero() {
		frame.LastRecvAtMs = entry.Readiness.LastRecvAt.UTC().UnixMilli()
	}
	if timing {
		t := &marketFrameTiming{
			Rule:       marketFrameTimingRuleHyperliquid,
			IntervalMs: entry.IntervalMs,
			Bars:       make([][3]any, 0, len(bars)),
		}
		for _, b := range bars {
			t.Bars = append(t.Bars, [3]any{b.OpenMs, b.CloseMs, b.HasClose})
		}
		frame.Timing = t
	}
	return frame, true
}

func (s *marketSnapshot) coverageGap(key marketFeedKey, required int) (int, bool) {
	if s == nil || required <= 0 {
		return 0, false
	}
	entry, ok := s.keys[key]
	if !ok || entry == nil || !entry.Readiness.Ready {
		return 0, false
	}
	if entry.Readiness.Required < required {
		return entry.Readiness.Required, true
	}
	return 0, false
}

func (s *marketSnapshot) keyFailed(key marketFeedKey) bool {
	if s == nil {
		return false
	}
	entry, ok := s.keys[key]
	return !ok || entry == nil || !entry.Readiness.Ready
}

func (s *marketSnapshot) midFor(coin string) (float64, bool) {
	if s == nil {
		return 0, false
	}
	mid, ok := s.mids[coin]
	if !ok || mid.Px <= 0 {
		return 0, false
	}
	ref := s.SealedAt
	if s.MarksAgeFromNow {
		if now := time.Now().UTC(); now.After(ref) {
			ref = now
		}
	}
	if ref.Sub(mid.RecvAt) > feedMidStaleAfter {
		return 0, false
	}
	return mid.Px, true
}

func (s *marketSnapshot) freshMids() map[string]float64 {
	out := make(map[string]float64)
	if s == nil {
		return out
	}
	for coin := range s.mids {
		if px, ok := s.midFor(coin); ok {
			out[coin] = px
		}
	}
	return out
}

type marketPayloadFrameSpec struct {
	Key        marketFeedKey
	Required   int
	Timing     bool
	Optional   bool
	ClosedOnly bool
}

func marketPayloadFor(s *marketSnapshot, frames []marketPayloadFrameSpec, coins []string) (*marketPayload, error) {
	if s == nil {
		return nil, fmt.Errorf("no sealed market snapshot")
	}
	payload := &marketPayload{
		Version:      s.Version,
		SnapshotID:   s.EvaluationID,
		Generation:   s.ConfigGeneration,
		SealedAtMs:   s.SealedAt.UnixMilli(),
		Frames:       make(map[string]marketFrame, len(frames)),
		FeedComplete: true,
	}
	for _, spec := range frames {
		if why := s.formingBarHold(spec.Key, spec.ClosedOnly); why != "" {
			if spec.Optional {
				continue
			}
			return nil, errors.New(why)
		}
		frame, ok := s.frameWithTiming(spec.Key, spec.Required, spec.Timing)
		if !ok {
			if spec.Optional {
				continue
			}
			if covered, gap := s.coverageGap(spec.Key, spec.Required); gap {
				return nil, fmt.Errorf("sealed snapshot frame for %s covers a %d-bar history lookback, below the %d bars this consumer needs", spec.Key, covered, spec.Required)
			}
			return nil, fmt.Errorf("sealed snapshot has no ready frame for %s", spec.Key)
		}
		payload.Frames[spec.Key.PayloadID()] = frame
		if spec.Timing {
			payload.DecisionCutoffMs = s.decisionCutoff().UnixMilli()
		}
	}
	for _, coin := range coins {
		mid, ok := s.mids[coin]
		if !ok {
			continue
		}
		age := s.SealedAt.Sub(mid.RecvAt)
		if payload.Mids == nil {
			payload.Mids = make(map[string]marketMidPayload, len(coins))
		}
		payload.Mids[coin] = marketMidPayload{
			Px:        mid.Px,
			RecvAtMs:  mid.RecvAt.UnixMilli(),
			Source:    mid.Source,
			AgeMs:     age.Milliseconds(),
			Stale:     age > feedMidStaleAfter,
			Confirmed: mid.Px > 0,
		}
	}
	for _, coin := range coins {
		f, ok := s.funding[coin]
		if !ok {
			continue
		}
		if payload.Funding == nil {
			payload.Funding = make(map[string]marketFundingPayload, len(coins))
		}
		payload.Funding[coin] = marketFundingPayload{
			Current:     f.Current,
			Avg7d:       f.Avg7d,
			HasScalar:   f.HasScalar,
			Records:     f.Records,
			HasRecords:  f.HasRecords,
			FetchedAtMs: f.FetchedAt.UnixMilli(),
			Source:      f.Source,
			Error:       f.Err,

			ScalarError:      f.ScalarErr,
			RecordsError:     f.RecordsErr,
			RecordsContract:  f.RecordsContract,
			RecordsFromMs:    f.RecordsFromMs,
			RecordsToMs:      f.RecordsToMs,
			RecordsThroughMs: f.RecordsThroughMs,
		}
	}
	return payload, nil
}

type marketStdinEnvelope struct {
	Version int            `json:"v"`
	Market  *marketPayload `json:"market"`
}

func marketStdinJSON(payload *marketPayload) ([]byte, error) {
	if payload == nil {
		return nil, fmt.Errorf("no market payload to send")
	}
	blob, err := json.Marshal(marketStdinEnvelope{Version: hlBatchProtocolVersionMarket, Market: payload})
	if err != nil {
		return nil, fmt.Errorf("marshal market stdin envelope: %w", err)
	}
	if len(blob) > marketPayloadMaxBytes {
		return nil, fmt.Errorf("market payload is %d bytes, over the %d-byte cap", len(blob), marketPayloadMaxBytes)
	}
	return blob, nil
}

func marketPayloadJSON(payload *marketPayload) ([]byte, error) {
	blob, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal market payload: %w", err)
	}
	if len(blob) > marketPayloadMaxBytes {
		return nil, fmt.Errorf("market payload is %d bytes, over the %d-byte cap", len(blob), marketPayloadMaxBytes)
	}
	return blob, nil
}

func marketSnapshotHealth(s *marketSnapshot, reqs cycleMarketRequirements) string {
	if s == nil {
		return ""
	}
	ready, stale := 0, 0
	for _, entry := range s.keys {
		if entry.Readiness.Ready {
			ready++
		}
		if entry.Readiness.Stale {
			stale++
		}
	}
	return fmt.Sprintf("keys=%d ready=%d stale=%d", len(reqs.Keys), ready, stale)
}

func marketSnapshotLogLine(s *marketSnapshot, reqs cycleMarketRequirements) string {
	if s == nil {
		return ""
	}
	metrics := formatFeedMetrics(s.Metrics)
	if s.CorrectionUnknown {
		metrics = fmt.Sprintf("rest{bootstrap,repair,recovery}=%d,%d,%d correction=n/a steady_candle_rest=%d",
			s.Metrics.BootstrapCalls, s.Metrics.RepairCalls, s.Metrics.RecoveryCalls, s.Metrics.SteadyCandleCalls)
	}
	return fmt.Sprintf("[feed] snapshot=%s/%d %s %s",
		s.EvaluationID, s.ConfigGeneration, marketSnapshotHealth(s, reqs), metrics)
}

func (o *marketFeedOwner) advisoryFrame(key marketFeedKey, need int, cutoff time.Time, gen uint64) (marketFrame, string) {
	if o == nil {
		return marketFrame{}, "no embedded feed owner"
	}
	if need <= 0 || cutoff.IsZero() {
		return marketFrame{}, "no closed-candle requirement or cutoff"
	}
	if !o.feedMu.TryLock() {
		return marketFrame{}, "feed_busy"
	}
	defer o.feedMu.Unlock()
	if o.gen != gen {
		return marketFrame{}, "generation_changed"
	}
	st := o.keys[key]
	if st == nil || !o.published[key] {
		return marketFrame{}, "untracked: no independently maintained coverage for " + key.PayloadID()
	}
	now := o.now()
	readiness := keyReadiness(st, now, o.connectedForReadinessLocked(now))
	if !readiness.Ready || readiness.Stale {
		return marketFrame{}, "coverage not ready for " + key.PayloadID()
	}
	if readiness.Required < need {
		return marketFrame{}, fmt.Sprintf("coverage for %s holds %d bars, below the %d this profile needs", key.PayloadID(), readiness.Required, need)
	}
	cutoffMs := cutoff.UTC().UnixMilli()
	end := 0
	for i, b := range st.Bars {
		if b.OpenMs+st.IntervalMs <= cutoffMs {
			end = i + 1
		}
	}
	if end < need {
		return marketFrame{}, fmt.Sprintf("coverage for %s holds %d closed bars at the cutoff, below %d", key.PayloadID(), end, need)
	}
	bars := append([]feedBar(nil), st.Bars[end-need:end]...)
	rows := make([]hlCandleRow, 0, len(bars))
	timing := &marketFrameTiming{Rule: marketFrameTimingRuleHyperliquid, IntervalMs: st.IntervalMs, Bars: make([][3]any, 0, len(bars))}
	for _, b := range bars {
		rows = append(rows, b.row())
		timing.Bars = append(timing.Bars, [3]any{b.OpenMs, b.CloseMs, b.HasClose})
	}
	return marketFrame{
		Rows:        rows,
		Required:    need,
		Bars:        len(bars),
		FirstOpenMs: bars[0].OpenMs,
		LastOpenMs:  bars[len(bars)-1].OpenMs,
		LastCloseMs: bars[len(bars)-1].CloseMs,
		Source:      readiness.Source,
		Ready:       true,
		Timing:      timing,
	}, ""
}

func (o *marketFeedOwner) advisoryClosedTail(key marketFeedKey, maxBars int, cutoff time.Time, gen uint64) ([]feedBar, int64, string) {
	if o == nil {
		return nil, 0, "no embedded feed owner"
	}
	if maxBars <= 0 || cutoff.IsZero() {
		return nil, 0, "no bar limit or cutoff"
	}
	if !o.feedMu.TryLock() {
		return nil, 0, "feed_busy"
	}
	defer o.feedMu.Unlock()
	if o.gen != gen {
		return nil, 0, "generation_changed"
	}
	st := o.keys[key]
	if st == nil || !o.published[key] {
		return nil, 0, "untracked: no independently maintained coverage for " + key.PayloadID()
	}
	now := o.now()
	readiness := keyReadiness(st, now, o.connectedForReadinessLocked(now))
	if !readiness.Ready || readiness.Stale {
		return nil, 0, "coverage not ready for " + key.PayloadID()
	}
	cutoffMs := cutoff.UTC().UnixMilli()
	end := 0
	for i, b := range st.Bars {
		if b.HasClose && b.OpenMs+st.IntervalMs <= cutoffMs {
			end = i + 1
		}
	}
	start := end - maxBars
	if start < 0 {
		start = 0
	}
	return append([]feedBar(nil), st.Bars[start:end]...), st.IntervalMs, ""
}
