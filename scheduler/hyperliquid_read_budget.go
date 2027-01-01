package main

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

const (
	hlReadLedgerPerMinute    = hlRESTWeightCeiling - hlLotMetadataLedgerPerMinute*20 - hlStrictPositionLedgerPerMin*2
	hlReadFullScanWeight     = 640
	hlReadLimitRowWeight     = 142
	hlReadEntryIntentWeight  = 204
	hlReadAccountWeight      = 2
	hlReadPassAccountWeight  = 2 * hlReadAccountWeight
	hlReadFillEvidenceWeight = 183

	hlReadKillSwitchStateWeight = 2 * hlReadAccountWeight
	hlReadKillSwitchFillsWeight = 120

	hlReadOpenOrdersWeight   = 20
	hlReadLimitCommonsWeight = 47

	hlActionCloseReadWeight = 6
	hlActionStopReadWeight  = 44
)

type hlHostPauses struct {
	mu    sync.Mutex
	until map[string]time.Time
}

func (p *hlHostPauses) note(host string, until time.Time) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if until.After(p.until[host]) {
		p.until[host] = until
	}
}

func (p *hlHostPauses) pausedUntil(host string) time.Time {
	if p == nil {
		return time.Time{}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.until[host]
}

func (p *hlHostPauses) active(now time.Time) map[string]time.Time {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make(map[string]time.Time, len(p.until))
	for host, until := range p.until {
		if now.Before(until) {
			out[host] = until
		}
	}
	return out
}

func (l *feedRequestLedger) joinHostPauses(pauses *hlHostPauses) {
	if l == nil || pauses == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.hostPauses = pauses
	for host, h := range l.hosts {
		pauses.note(host, h.until)
	}
}

func (l *feedRequestLedger) adoptHostPausesLocked(now time.Time) {
	for host, until := range l.hostPauses.active(now) {
		l.adoptPauseLocked(host, until, now, "process")
	}
}

type hlReadBudget struct {
	ledger     *feedRequestLedger
	killSwitch *feedRequestLedger
	pauses     *hlHostPauses
	coverage   string
	limitRows  atomic.Pointer[[]PendingLimitOrder]
}

var hlReadBudgetState atomic.Pointer[hlReadBudget]

func newHLReadBudget(feed *feedRequestLedger) *hlReadBudget {
	if feed.enforcesSharedWeight() {
		return &hlReadBudget{ledger: feed, coverage: feedSharedCoverageShared}
	}
	local := newFeedRequestLedger(&feedBudgetConfig{PerMinute: hlReadLedgerPerMinute / 2, Startup: 1,
		WeightPerMinute: feedIntPtr(hlReadLedgerPerMinute), WeightStartup: feedIntPtr(0), WeightReserve: feedIntPtr(0)}, true, nil)
	local.closeOnSuccess = true
	local.coverage = feedSharedCoverageHLReadsLocal
	budget := &hlReadBudget{ledger: local, killSwitch: newHLKillSwitchLedger(), pauses: &hlHostPauses{until: map[string]time.Time{}}, coverage: feedSharedCoverageHLReadsLocal}
	for _, l := range []*feedRequestLedger{local, budget.killSwitch, feed} {
		l.joinHostPauses(budget.pauses)
	}
	return budget
}

func installHLReadBudget(feed *feedRequestLedger) {
	if hlReadBudgetState.Load() != nil {
		return
	}
	budget := newHLReadBudget(feed)
	if hlReadBudgetState.CompareAndSwap(nil, budget) {
		hlWeight.join(budget.ledger, budget.killSwitch, hlLotMetadata.requestLedger())
		hlLotMetadata.requestLedger().joinHostPauses(budget.pauses)
	}
}

func hlProcessHostPauses() *hlHostPauses {
	if budget := hlReadBudgetState.Load(); budget != nil {
		return budget.pauses
	}
	return nil
}

func (b *hlReadBudget) coverageText() string {
	if b.ledger.sharedAuthority() != nil {
		return feedSharedCoverageShared
	}
	return b.coverage
}

func (b *hlReadBudget) active() bool {
	return currentHLReadSelection().Mode == hlReadsGo || b.ledger.snapshot().Total > 0
}

type hlReadBudgetView struct {
	Coverage         string                    `json:"coverage"`
	WeightPerMinute  int                       `json:"weight_per_minute"`
	Used             int                       `json:"used"`
	ProtectiveDemand int                       `json:"protective_demand"`
	ActionDemand     int                       `json:"action_demand"`
	HostPause        []feedRateLimitHostStatus `json:"host_pause"`
	ByReason         map[string]int            `json:"by_reason"`
	RefusedByReason  map[string]int            `json:"refused_by_reason"`
}

func (b *hlReadBudget) view() *hlReadBudgetView {
	if b == nil {
		return nil
	}
	st := b.ledger.status()
	return &hlReadBudgetView{
		Coverage:         b.coverageText(),
		WeightPerMinute:  st.Weight.PerMinute,
		Used:             st.Weight.SteadyUsed,
		ProtectiveDemand: b.ledger.protectiveDemand(),
		ActionDemand:     b.ledger.actionDemand(),
		HostPause:        st.RateLimit,
		ByReason:         st.Totals.ByReason,
		RefusedByReason:  st.Weight.Totals.RefusedByReason,
	}
}

type hlProtectiveLoad struct {
	StopReads    int
	SingleRows   int
	DoubleRows   int
	EntryIntents int
	Positions    int
	RestingStops int
	RestingTiers int
}

func hlActionDemandOf(cfg *Config, load hlProtectiveLoad) int {
	if hyperliquidClientOrders(cfg) != hlReadsGo {
		return 0
	}
	return hlActionWeightOf(load)
}

func hlActionKeepCap(perMinute int) int {
	return max(perMinute-hlReadFullScanWeight, perMinute/4)
}

func hlDemandShape(cfg *Config) (cycles, live int) {
	tick := max(schedulerTickSeconds(cfg), 1)
	if cfg != nil && slices.ContainsFunc(cfg.Strategies, isHLLiveReconcilable) {
		live = 1
	}
	return max((60+tick-1)/tick, 1), live
}

func hlAccountDemandOf(cfg *Config, load hlProtectiveLoad) int {
	cycles, live := hlDemandShape(cfg)
	demand := live*(cycles*hlReadPassAccountWeight+hlReadKillSwitchStateWeight) + load.Positions*hlReadAccountWeight
	if load.Positions > 0 {
		demand += hlReadFillEvidenceWeight
	}
	return demand
}

func hlProtectiveDemandOf(cfg *Config, load hlProtectiveLoad) int {
	cycles, live := hlDemandShape(cfg)
	demand := hlAccountDemandOf(cfg, load) + cycles*(hlReadOpenOrdersWeight*(live+load.StopReads)+hlReadLimitRowWeight*(load.SingleRows+2*load.DoubleRows)) +
		hlReadEntryIntentWeight*load.EntryIntents + hlReadKillSwitchFillsWeight*live
	if load.SingleRows+load.DoubleRows > 0 {
		demand += hlReadLimitCommonsWeight
	}
	return demand
}

func hlSelectedProtectiveDemand(cfg *Config, load hlProtectiveLoad) int {
	if currentHLReadSelection().Mode == hlReadsGo {
		return hlProtectiveDemandOf(cfg, load)
	}
	return hlAccountDemandOf(cfg, load)
}

func hlProtectiveLoadOf(cfg *Config, state *AppState, orders []PendingLimitOrder, mu *sync.RWMutex, now time.Time) hlProtectiveLoad {
	var load hlProtectiveLoad
	hlUnreadableStopPlace.Range(func(any, any) bool {
		load.StopReads++
		return true
	})
	live := map[string]bool{}
	for _, sc := range cfg.Strategies {
		live[sc.ID] = isHLLiveReconcilable(sc)
	}
	mu.RLock()
	for id, s := range state.Strategies {
		if s == nil {
			continue
		}
		for _, pos := range s.Positions {
			if pos != nil && pos.Quantity > 0 && live[id] {
				load.Positions++
				load.RestingTiers += len(positiveInt64s(pos.TPOIDs))
				if pos.StopLossOID > 0 {
					load.RestingStops++
				}
			}
			if pos != nil && pos.Quantity > 0 && pos.LiveATRStop != nil && pos.LiveATRStop.IntentStatus != "" {
				load.StopReads++
			}
		}
		if s.EntryGuard == nil {
			continue
		}
		for _, in := range s.EntryGuard.Intents {
			if in.unresolved() && in.Provider == entryProviderHyperliquid && !in.researchGroupOwned() {
				load.EntryIntents++
			}
		}
	}
	mu.RUnlock()
	for _, o := range orders {
		sc, known := scByIDLookup(cfg, o.StrategyID)
		expired := !o.ExpiresAt.IsZero() && now.After(o.ExpiresAt)
		if o.CancelRequested || expired || limitRowOwnerBlock(sc, known, o) != "" {
			load.DoubleRows++
		} else {
			load.SingleRows++
		}
	}
	return load
}

func refreshHLProtectiveDemand(cfg *Config, state *AppState, store *StateStore, mu *sync.RWMutex) int {
	budget := hlReadBudgetState.Load()
	if budget == nil {
		return 0
	}
	var orders []PendingLimitOrder
	if store != nil {
		rows, err := store.LoadPendingLimitOrders()
		if err != nil {
			fmt.Printf("[hl-reads] the protective weight demand keeps its last value: the limit queue could not be read: %v\n", err)
			demand := &feedAuthDemand{}
			if last := budget.limitRows.Load(); last != nil {
				demand = hlHostDemandOf(cfg, hlProtectiveLoadOf(cfg, state, *last, mu, time.Now().UTC()))
			} else if !anyHyperliquidLive(cfg) {
				demand = nil
			}
			hlWeight.publishDemand(demand)
			return budget.ledger.protectiveDemand()
		}
		orders = rows
		budget.limitRows.Store(&rows)
	}
	load := hlProtectiveLoadOf(cfg, state, orders, mu, time.Now().UTC())
	demand := hlSelectedProtectiveDemand(cfg, load)
	budget.ledger.setProtectiveDemand(demand)
	budget.ledger.setActionDemand(min(hlActionDemandOf(cfg, load), hlActionKeepCap(hlReadWeightPerMinute(cfg))))
	hlWeight.publishDemand(hlHostDemandOf(cfg, load))
	return demand
}

const hlPythonClientWeight = 40

func hlActionWeightOf(load hlProtectiveLoad) int {
	return load.Positions*(2+hlActionCloseReadWeight+hlActionStopReadWeight) + load.RestingStops + 2*load.RestingTiers
}

func hlHostDemandOf(cfg *Config, load hlProtectiveLoad) *feedAuthDemand {
	if !anyHyperliquidLive(cfg) {
		return nil
	}
	host := feedHostDemand{Protective: int64(hlProtectiveDemandOf(cfg, load)), Action: int64(hlActionWeightOf(load))}
	if hyperliquidClientOrders(cfg) != hlReadsGo && load.Positions+load.RestingStops+load.RestingTiers > 0 {
		host.Action += hlPythonClientWeight
	}
	return &feedAuthDemand{Known: true, Hosts: map[string]feedHostDemand{feedHostOf(hlInfoEndpoint()): host}}
}

func keepHLDemandCurrent(ctx context.Context, cfg *Config, state *AppState, store *StateStore, mu *sync.RWMutex) {
	ticker := time.NewTicker(feedDemandRefreshEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if hlWeight.sharing() == nil {
			continue
		}
		mu.RLock()
		view := *cfg
		view.Strategies = slices.Clone(cfg.Strategies)
		mu.RUnlock()
		if anyHyperliquidLive(&view) {
			refreshHLProtectiveDemand(&view, state, store, mu)
		}
	}
}

func hlReadWeightPerMinute(cfg *Config) int {
	if cfg != nil && cfg.marketFeedWebsocketEnabled() {
		if policy := cfg.MarketFeedWeightBudget.budget().weightPolicy(); policy != nil {
			return policy.PerMinute
		}
	}
	return hlReadLedgerPerMinute
}

func hlReadBudgetShortfall(cfg *Config, demand int) string {
	if perMinute, need := hlReadWeightPerMinute(cfg), max(demand, hlReadFullScanWeight); perMinute < need {
		return fmt.Sprintf("market_feed_weight_budget.weight_per_minute is %d, and Go reads and orders need %d or more", perMinute, need)
	}
	return ""
}

func hlReadBudgetWarnings(cfg *Config, demand int) []string {
	perMinute := hlReadWeightPerMinute(cfg)
	var out []string
	if perMinute < demand {
		out = append(out, fmt.Sprintf("the Hyperliquid read allocation of %d weight per minute is below the protective demand %d; protective reads go first, and other reads and entries can hold", perMinute, demand))
	}
	if perMinute < hlReadFullScanWeight && hyperliquidClientReads(cfg) == hlReadsGo {
		out = append(out, fmt.Sprintf("the Hyperliquid read allocation of %d weight per minute is below %d, the weight of one limit order proof that scans nearly 10000 fills", perMinute, hlReadFullScanWeight))
	}
	return out
}

func reportHLReadBudget(cfg *Config, demand int) {
	if currentHLReadSelection().Mode != hlReadsGo && !anyHyperliquidLive(cfg) {
		return
	}
	if b := hlReadBudgetState.Load(); b != nil {
		fmt.Printf("[hl-reads] coverage=%q weight_per_minute=%d protective_demand=%d\n", b.coverageText(), hlReadWeightPerMinute(cfg), demand)
	}
	for _, w := range hlReadBudgetWarnings(cfg, demand) {
		fmt.Printf("[hl-reads] WARN: %s\n", w)
	}
}
