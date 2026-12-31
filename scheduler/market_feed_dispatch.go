package main

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

const marketStdinFlag = "--market-stdin"

type marketFeedContext struct {
	Enabled      bool
	Requirements feedRequirements
	Snapshot     *marketSnapshot
	Interval     int
	SharedKey    int64
	SharedPrices map[string]float64
	StdinRun     func(script string, args []string, stdin []byte) ([]byte, []byte, error)

	engineMu    sync.Mutex
	engine      *engineCycle
	spot        *engineCycle
	spotReport  chan struct{}
	options     *optionReadPlan
	yahoo       *engineCycle
	robinhood   *rhQuotes
	prices      *priceReads
	yahooReport chan struct{}
	stocks      *stockOptionPlan
	stockReport chan struct{}
	tail        *marketTail
	lots        map[string]hlLotLookup
}

const (
	pinnedLotLive    = "live"
	pinnedLotResting = "resting"
)

func (c *marketFeedContext) lotReading(coin string) hlLotLookup {
	return c.pinnedLot(pinnedLotLive, coin)
}

func (c *marketFeedContext) pinRestingTPLot(sc StrategyConfig, req *restingTPRuleRequest) {
	if c == nil || req == nil {
		return
	}
	req.SzDecimals = nil
	if lot := c.pinnedLot(pinnedLotResting, hyperliquidSymbol(sc.Args)); lot.Known {
		d := lot.SzDecimals
		req.SzDecimals = &d
	}
}

func (c *marketFeedContext) pinnedLot(kind, coin string) hlLotLookup {
	endpoint := hlLotMetadata.endpoint()
	key := kind + "|" + endpoint + "|" + coin
	c.engineMu.Lock()
	defer c.engineMu.Unlock()
	if lot, pinned := c.lots[key]; pinned {
		return lot
	}
	if c.lots == nil {
		c.lots = map[string]hlLotLookup{}
	}
	lot := hlLotMetadata.Peek(coin)
	c.lots[key] = lot
	return lot
}

func (c *marketFeedContext) logSharedPayload(kind, owner string, specs []marketPayloadFrameSpec, coins []string, payload *marketPayload) {
	if c == nil || c.SharedKey == 0 || payload == nil {
		return
	}
	blob, err := json.Marshal(payload)
	if err != nil {
		return
	}
	frames := make([]string, 0, len(specs))
	for _, spec := range specs {
		frames = append(frames, fmt.Sprintf("%s:%d", spec.Key.PayloadID(), spec.Required))
	}
	sort.Strings(frames)
	cs := append([]string(nil), coins...)
	sort.Strings(cs)
	fmt.Printf("[feed-payload] key=%d kind=%s owner=%s frames=%s coins=%s sha256=%s bytes=%d\n",
		c.SharedKey, kind, owner, strings.Join(frames, ","), strings.Join(cs, ","), feedSealHash(blob), len(blob))
}

func (c *marketFeedContext) active() bool {
	return c != nil && c.Enabled && c.Snapshot != nil
}

func (c *marketFeedContext) sharedMarkMissing(prices map[string]float64, symbol string) bool {
	if c == nil || c.SharedKey == 0 {
		return false
	}
	px, ok := prices[symbol]
	return !ok || px <= 0
}

func (c *marketFeedContext) manualCheckPrices() map[string]float64 {
	if c == nil || c.SharedKey == 0 {
		return nil
	}
	return c.SharedPrices
}

func (c *marketFeedContext) entryFor(id string) (feedStrategyRequirement, bool) {
	if c == nil {
		return feedStrategyRequirement{}, false
	}
	entry, ok := c.Requirements.Strategies[id]
	return entry, ok
}

func (c *marketFeedContext) covers(sc StrategyConfig) bool {
	if !c.active() {
		return false
	}
	_, ok := c.entryFor(sc.ID)
	return ok
}

func (c *marketFeedContext) frameSpecs(sc StrategyConfig) ([]marketPayloadFrameSpec, string, bool) {
	entry, ok := c.entryFor(sc.ID)
	if !ok {
		return nil, "", false
	}
	specs := []marketPayloadFrameSpec{{Key: entry.Signal, Required: entry.SignalLookback, Timing: entry.Timed}}
	if entry.HasHTF {
		specs = mergeFrameSpec(specs, marketPayloadFrameSpec{Key: entry.HTF, Required: entry.HTFLookback, Timing: entry.ClosedBar})
	}
	if entry.HasRegime {
		specs = mergeFrameSpec(specs, marketPayloadFrameSpec{Key: entry.Regime, Required: entry.RegimeLookback, Timing: entry.ClosedBar})
	}
	if entry.HasLeader {
		specs = mergeFrameSpec(specs, marketPayloadFrameSpec{Key: entry.Leader, Required: entry.LeaderLookback, Timing: true})
	}
	if entry.HasResearchHTF {
		specs = mergeFrameSpec(specs, marketPayloadFrameSpec{Key: entry.ResearchHTF, Required: entry.ResearchHTFRow, Timing: true, Optional: true})
	}
	for i := range specs {
		specs[i].ClosedOnly = entry.readsClosedOnly(specs[i].Key)
	}
	return specs, entry.Coin, true
}

// mergeFrameSpec keeps one request per candle series. Two readers of one series get the longer history and the row timing that either needs.
func mergeFrameSpec(specs []marketPayloadFrameSpec, spec marketPayloadFrameSpec) []marketPayloadFrameSpec {
	for i := range specs {
		if specs[i].Key == spec.Key {
			specs[i].Required = max(specs[i].Required, spec.Required)
			specs[i].Timing = specs[i].Timing || spec.Timing
			specs[i].Optional = specs[i].Optional && spec.Optional
			return specs
		}
	}
	return append(specs, spec)
}

// singleCheckMarket seals the inputs of one check. For a check that runs in this process it proves that every frame is available, and
// builds the payload only when a shared cycle logs its digest.
func (c *marketFeedContext) singleCheckMarket(sc StrategyConfig, inProcess bool) (*marketPayload, error) {
	specs, coin, ok := c.frameSpecs(sc)
	if !ok {
		return nil, fmt.Errorf("strategy %s is outside the market feed contract", sc.ID)
	}
	if inProcess && c.SharedKey == 0 {
		for _, spec := range specs {
			if _, err := c.engineCycle().frame(spec); err != nil && !spec.Optional {
				return nil, err
			}
		}
		return nil, nil
	}
	payload, err := marketPayloadFor(c.Snapshot, specs, []string{coin})
	if err != nil {
		return nil, err
	}
	entry, _ := c.entryFor(sc.ID)
	signalIntervalMs, _ := hlCandleIntervalMs(entry.Signal.Timeframe)
	attachObservationPayloads(payload, c.Snapshot, entry.observationNeeds(), signalIntervalMs)
	attachMacroPayloads(payload, c.Snapshot, entry.macroNeeds())
	attachL2BookPayloads(payload, c.Snapshot, entry.bookNeeds(), feedBookSingleReserveBytes)
	c.logSharedPayload("single", sc.ID, specs, []string{coin}, payload)
	return payload, nil
}

func (c *marketFeedContext) singleCheckPayload(sc StrategyConfig) ([]byte, error) {
	payload, err := c.singleCheckMarket(sc, false)
	if err != nil {
		return nil, err
	}
	return marketStdinJSON(payload)
}

func (c *marketFeedContext) batchPayload(key hlBatchKey, members []StrategyConfig) (*marketPayload, error) {
	seen := make(map[marketFeedKey]int)
	obsNeeds := make(map[feedObservationKey]int64)
	macroNeeds := make(map[feedMacroKey]int64)
	bookNeeds := make(map[feedObservationKey]feedBookNeed)
	var specs []marketPayloadFrameSpec
	raise := func(fk marketFeedKey, required int) {
		if existing, ok := seen[fk]; ok {
			if required > existing {
				seen[fk] = required
			}
			return
		}
		seen[fk] = required
		specs = append(specs, marketPayloadFrameSpec{Key: fk})
	}
	signalKey := feedKeyFor(key.Symbol, key.Timeframe)
	leaderTimed := make(map[marketFeedKey]bool)
	mandatory := make(map[marketFeedKey]bool)
	forming := make(map[marketFeedKey]bool)
	forming[signalKey] = true
	optionalTimed := make(map[marketFeedKey]bool)
	anyClosedBar := false
	anyTimed := false
	for _, sc := range members {
		if sc.ClosedBarDecisions {
			anyClosedBar = true
		}
		if needsTimedSignalFrame(sc) {
			anyTimed = true
		}
	}
	signalLimit := key.OhlcvLimit
	if anyTimed {
		signalLimit++
	}
	raise(signalKey, signalLimit)
	mandatory[signalKey] = true
	for _, sc := range members {
		entry, ok := c.entryFor(sc.ID)
		if !ok {
			return nil, fmt.Errorf("strategy %s is outside the market feed contract", sc.ID)
		}
		if entry.Signal != signalKey {
			return nil, fmt.Errorf("strategy %s signal key %s does not match the batch key %s", sc.ID, entry.Signal, signalKey)
		}
		if entry.HasHTF {
			raise(entry.HTF, entry.HTFLookback)
			mandatory[entry.HTF] = true
			forming[entry.HTF] = forming[entry.HTF] || !entry.readsClosedOnly(entry.HTF)
		}
		if entry.HasRegime {
			raise(entry.Regime, entry.RegimeLookback)
			mandatory[entry.Regime] = true
			forming[entry.Regime] = true
		}
		if entry.HasLeader {
			raise(entry.Signal, entry.SignalLookback)
			raise(entry.Leader, entry.LeaderLookback)
			leaderTimed[entry.Signal] = true
			leaderTimed[entry.Leader] = true
			mandatory[entry.Leader] = true
			forming[entry.Leader] = true
		}
		if entry.HasResearchHTF {
			raise(entry.ResearchHTF, entry.ResearchHTFRow)
			optionalTimed[entry.ResearchHTF] = true
			forming[entry.ResearchHTF] = forming[entry.ResearchHTF] || !entry.readsClosedOnly(entry.ResearchHTF)
		}
		if held, why := c.Snapshot.fundingReaderHold(entry); held {
			return nil, fmt.Errorf("strategy %s: %s", sc.ID, why)
		}
		for key, window := range entry.observationNeeds() {
			if existing, ok := obsNeeds[key]; !ok || window > existing {
				obsNeeds[key] = window
			}
		}
		for key, window := range entry.macroNeeds() {
			if existing, ok := macroNeeds[key]; !ok || window > existing {
				macroNeeds[key] = window
			}
		}
		for key, need := range entry.bookNeeds() {
			addBookNeed(bookNeeds, key, need, nil)
		}
	}
	for i := range specs {
		specs[i].Required = seen[specs[i].Key]
		specs[i].Timing = anyClosedBar || (anyTimed && specs[i].Key == signalKey) || leaderTimed[specs[i].Key] || optionalTimed[specs[i].Key]
		specs[i].Optional = !mandatory[specs[i].Key]
		specs[i].ClosedOnly = !forming[specs[i].Key]
	}
	payload, err := marketPayloadFor(c.Snapshot, specs, []string{key.Symbol})
	if err != nil {
		return nil, err
	}
	batchIntervalMs, _ := hlCandleIntervalMs(key.Timeframe)
	attachObservationPayloads(payload, c.Snapshot, obsNeeds, batchIntervalMs)
	attachMacroPayloads(payload, c.Snapshot, macroNeeds)
	attachL2BookPayloads(payload, c.Snapshot, bookNeeds, feedBookBatchReserveBytes)
	c.logSharedPayload("batch", key.String(), specs, []string{key.Symbol}, payload)
	return payload, nil
}

func (c *marketFeedContext) regimeBundlePayload(req regimeBundleRequest) ([]byte, error) {
	specs := []marketPayloadFrameSpec{regimeBundleFrameSpec(req)}
	payload, err := marketPayloadFor(c.Snapshot, specs, nil)
	if err != nil {
		return nil, err
	}
	c.logSharedPayload("regime", req.Key.Symbol+"|"+req.Key.Timeframe, specs, nil, payload)
	return marketStdinJSON(payload)
}

func (c *marketFeedContext) ownsRegimeBundle(req regimeBundleRequest) bool {
	if !c.active() {
		return false
	}
	if req.Key.Platform != "hyperliquid" {
		return false
	}
	_, ok := c.Requirements.Keys[feedKeyFor(req.Key.Symbol, req.Key.Timeframe)]
	return ok
}

type feedHold struct {
	Held      bool
	EntryOnly bool
	Key       marketFeedKey
	Reason    string
}

func (c *marketFeedContext) feedHoldsSignal(sc StrategyConfig) (bool, string) {
	hold := c.holdFor(sc)
	return hold.Held, hold.Reason
}

func (c *marketFeedContext) holdFor(sc StrategyConfig) feedHold {
	if !c.active() {
		return feedHold{}
	}
	entry, ok := c.entryFor(sc.ID)
	if !ok {
		return feedHold{}
	}
	for _, key := range [...]marketFeedKey{entry.Signal, entry.HTF, entry.Leader, entry.Regime} {
		if why := c.Snapshot.formingBarHold(key, entry.readsClosedOnly(key)); why != "" {
			return feedHold{Held: true, Key: key, Reason: why}
		}
	}
	if c.Snapshot.keyFailed(entry.Signal) {
		return feedHold{Held: true, Key: entry.Signal, Reason: fmt.Sprintf("no ready candle frame for %s", entry.Signal.PayloadID())}
	}
	if why, gap := c.Snapshot.coverageHold(entry.Signal, entry.SignalLookback, "candle"); gap {
		return feedHold{Held: true, Key: entry.Signal, Reason: why}
	}
	if entry.HasHTF && c.Snapshot.keyFailed(entry.HTF) {
		return feedHold{Held: true, Key: entry.HTF, Reason: fmt.Sprintf("no ready higher-timeframe frame for %s", entry.HTF.PayloadID())}
	}
	if entry.HasHTF {
		if why, gap := c.Snapshot.coverageHold(entry.HTF, entry.HTFLookback, "higher-timeframe"); gap {
			return feedHold{Held: true, Key: entry.HTF, Reason: why}
		}
	}
	if entry.HasLeader && c.Snapshot.keyFailed(entry.Leader) {
		return feedHold{Held: true, Key: entry.Leader, Reason: fmt.Sprintf("no ready leader frame for %s", entry.Leader.PayloadID())}
	}
	if entry.HasLeader {
		if why, gap := c.Snapshot.coverageHold(entry.Leader, entry.LeaderLookback, "leader"); gap {
			return feedHold{Held: true, Key: entry.Leader, Reason: why}
		}
	}
	if held, why := c.Snapshot.fundingReaderHold(entry); held {
		return feedHold{Held: true, Key: entry.Signal, Reason: why}
	}
	if held, why := c.Snapshot.macroHold(entry); held {
		return feedHold{Held: true, EntryOnly: true, Key: entry.Signal, Reason: why}
	}
	if held, why := c.Snapshot.bookHold(entry); held {
		return feedHold{Held: true, EntryOnly: true, Key: entry.Signal, Reason: why}
	}
	return feedHold{}
}

func (s *marketSnapshot) coverageHold(key marketFeedKey, required int, role string) (string, bool) {
	covered, gap := s.coverageGap(key, required)
	if !gap {
		return "", false
	}
	return fmt.Sprintf("%s frame for %s covers a %d-bar history lookback, below the %d bars this strategy needs", role, key.PayloadID(), covered, required), true
}

func (c *marketFeedContext) snapshotID() string {
	if c == nil || c.Snapshot == nil {
		return ""
	}
	return c.Snapshot.EvaluationID
}

func (c *marketFeedContext) clearDegradedFor(notifier *MultiNotifier, id string) {
	entry, ok := c.entryFor(id)
	if !ok {
		return
	}
	clearMarketFeedDegraded(notifier, entry.Signal)
	if entry.HasHTF {
		clearMarketFeedDegraded(notifier, entry.HTF)
	}
	if entry.HasLeader && entry.Leader != entry.Signal {
		clearMarketFeedDegraded(notifier, entry.Leader)
	}
}

func (c *marketFeedContext) decisionTooOld(now time.Time, intervalSeconds int) (bool, string) {
	if !c.active() {
		return false, ""
	}
	if intervalSeconds <= 0 {
		intervalSeconds = c.Interval
	}
	limit := feedDecisionAgeLimit(intervalSeconds)
	age := c.Snapshot.age(now)
	if age > limit {
		return true, fmt.Sprintf("sealed snapshot %s is %s old, over the %s decision-age limit",
			c.Snapshot.EvaluationID, age.Round(time.Second), limit)
	}
	return false, ""
}

func degradedFeedPrice(c *marketFeedContext, prices map[string]float64, symbol string) float64 {
	if c.active() {
		if px, ok := c.Snapshot.midFor(symbol); ok {
			return px
		}
	}
	if px, ok := prices[symbol]; ok && px > 0 {
		return px
	}
	return 0
}

func cycleEvaluationID(marks map[string]feedEvaluationMark, cycle int) string {
	seen := make(map[string]bool, len(marks))
	ids := make([]string, 0, len(marks))
	for _, mark := range marks {
		if seen[mark.ID] {
			continue
		}
		seen[mark.ID] = true
		ids = append(ids, mark.ID)
	}
	if len(ids) == 0 {
		return fmt.Sprintf("cycle/%d", cycle)
	}
	sort.Strings(ids)
	return strings.Join(ids, "+")
}

func degradedHyperliquidResult(sc StrategyConfig, symbol, mode, reason string, price float64) *HyperliquidResult {
	return &HyperliquidResult{
		Strategy:   strategyNameFromArgs(sc.Args),
		Symbol:     symbol,
		Timeframe:  hyperliquidTimeframe(sc.Args),
		Signal:     0,
		Price:      price,
		Indicators: map[string]interface{}{},
		Mode:       mode,
		Platform:   "hyperliquid",
		Timestamp:  time.Now().UTC().Format(time.RFC3339),
		Degraded:   reason,
	}
}

var marketFeedDegradedTracker = &ScriptFailureTracker{}

var marketFeedDegradedCycle = struct {
	sync.Mutex
	seen map[string]string
}{seen: map[string]string{}}

func marketFeedDegradedCountsThisCycle(key marketFeedKey, snapshotID string) bool {
	marketFeedDegradedCycle.Lock()
	defer marketFeedDegradedCycle.Unlock()
	id := key.String()
	if snapshotID != "" && marketFeedDegradedCycle.seen[id] == snapshotID {
		return false
	}
	marketFeedDegradedCycle.seen[id] = snapshotID
	return true
}

func marketFeedDegradedForget(key marketFeedKey) {
	marketFeedDegradedCycle.Lock()
	defer marketFeedDegradedCycle.Unlock()
	delete(marketFeedDegradedCycle.seen, key.String())
}

func marketFeedAlertConfig(key marketFeedKey) StrategyConfig {
	return StrategyConfig{
		ID:       "market-feed[" + key.PayloadID() + "]",
		Platform: "hyperliquid",
		Script:   hyperliquidCheckScript,
	}
}

func notifyMarketFeedDegraded(notifier *MultiNotifier, key marketFeedKey, snapshotID, detail string) {
	if !marketFeedDegradedCountsThisCycle(key, snapshotID) {
		return
	}
	now := time.Now().UTC()
	shouldNotify, count := marketFeedDegradedTracker.Record(key.String(), detail, now)
	if !shouldNotify || notifier == nil || !notifier.HasBackends() {
		return
	}
	msg := fmt.Sprintf("**MARKET FEED DEGRADED** [%s] %s (%d consecutive cycles): entries are held; closes, stops, ratchet and protection continue on verified inputs.",
		key.PayloadID(), detail, count)
	notifier.SendToAllChannels(msg)
	notifier.SendOwnerDM(msg)
}

func clearMarketFeedDegraded(notifier *MultiNotifier, key marketFeedKey) {
	marketFeedDegradedForget(key)
	recovered, _ := marketFeedDegradedTracker.Clear(key.String())
	if !recovered || notifier == nil || !notifier.HasBackends() {
		return
	}
	msg := fmt.Sprintf("**MARKET FEED RECOVERED** [%s]: the sealed snapshot carries a ready frame again.", key.PayloadID())
	notifier.SendToAllChannels(msg)
	notifier.SendOwnerDM(msg)
}

func formatFeedAlerts(alerts []feedAlert) []string {
	out := make([]string, 0, len(alerts))
	for _, a := range alerts {
		out = append(out, fmt.Sprintf("[feed] %s %s: %s", a.Key.PayloadID(), a.Kind, strings.TrimSpace(a.Detail)))
	}
	return out
}
