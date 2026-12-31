package main

import (
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

const (
	hlReadLedgerPerMinute    = hlRESTWeightCeiling - hlLotMetadataLedgerPerMinute*20 - hlStrictPositionLedgerPerMin*2
	hlReadFullScanWeight     = 640
	hlReadLimitRowWeight     = 142
	hlReadEntryIntentWeight  = 204
	hlReadKillSwitchWeight   = 124
	hlReadOpenOrdersWeight   = 20
	hlReadLimitCommonsWeight = 47

	hlActionCloseReadWeight = 6
	hlActionStopReadWeight  = 44
)

type hlReadBudget struct {
	ledger   *feedRequestLedger
	pauses   *feedRequestLedger
	coverage string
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
	return &hlReadBudget{ledger: local, pauses: feed, coverage: feedSharedCoverageHLReadsLocal}
}

func installHLReadBudget(feed *feedRequestLedger) {
	if hlReadBudgetState.Load() == nil {
		hlReadBudgetState.CompareAndSwap(nil, newHLReadBudget(feed))
	}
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
	pauses := st.RateLimit
	if b.pauses != nil {
		pauses = append(pauses, b.pauses.rateLimitStatus()...)
	}
	return &hlReadBudgetView{
		Coverage:         b.coverage,
		WeightPerMinute:  st.Weight.PerMinute,
		Used:             st.Weight.SteadyUsed,
		ProtectiveDemand: b.ledger.protectiveDemand(),
		ActionDemand:     b.ledger.actionDemand(),
		HostPause:        pauses,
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
	return load.Positions*(2+hlActionCloseReadWeight+hlActionStopReadWeight) + load.RestingStops + 2*load.RestingTiers
}

func hlActionKeepCap(perMinute int) int {
	return max(perMinute-hlReadFullScanWeight, perMinute/4)
}

func hlActionLoadEstimate(cfg *Config) hlProtectiveLoad {
	var load hlProtectiveLoad
	if cfg != nil {
		for _, sc := range cfg.Strategies {
			if isHLLiveReconcilable(sc) {
				load.Positions++
				load.RestingStops++
			}
		}
	}
	return load
}

func hlProtectiveDemandOf(cfg *Config, load hlProtectiveLoad) int {
	tick := max(schedulerTickSeconds(cfg), 1)
	cycles := max((60+tick-1)/tick, 1)
	live := 0
	if cfg != nil {
		for _, sc := range cfg.Strategies {
			if isHLLiveReconcilable(sc) {
				live = 1
				break
			}
		}
	}
	demand := cycles*(hlReadOpenOrdersWeight*(live+load.StopReads)+hlReadLimitRowWeight*(load.SingleRows+2*load.DoubleRows)) +
		hlReadEntryIntentWeight*load.EntryIntents + hlReadKillSwitchWeight*live
	if load.SingleRows+load.DoubleRows > 0 {
		demand += hlReadLimitCommonsWeight
	}
	return demand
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
	if currentHLReadSelection().Mode != hlReadsGo {
		budget.ledger.setProtectiveDemand(0)
		budget.ledger.setActionDemand(0)
		return 0
	}
	var orders []PendingLimitOrder
	if store != nil {
		rows, err := store.LoadPendingLimitOrders()
		if err != nil {
			fmt.Printf("[hl-reads] the protective weight demand keeps its last value: the limit queue could not be read: %v\n", err)
			return budget.ledger.protectiveDemand()
		}
		orders = rows
	}
	load := hlProtectiveLoadOf(cfg, state, orders, mu, time.Now().UTC())
	demand := hlProtectiveDemandOf(cfg, load)
	budget.ledger.setProtectiveDemand(demand)
	budget.ledger.setActionDemand(min(hlActionDemandOf(cfg, load), hlActionKeepCap(hlReadWeightPerMinute(cfg))))
	return demand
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
	if perMinute < hlReadFullScanWeight {
		out = append(out, fmt.Sprintf("the Hyperliquid read allocation of %d weight per minute is below %d, the weight of one limit order proof that scans nearly 10000 fills", perMinute, hlReadFullScanWeight))
	}
	keep := hlActionKeepCap(perMinute)
	if action := hlActionDemandOf(cfg, hlActionLoadEstimate(cfg)); action > keep {
		out = append(out, fmt.Sprintf("the Hyperliquid allocation keeps at most %d weight per minute for signed closes, stops and cancels, below the demand %d of one position for each live strategy; a protective order can hold until the next cycle", keep, action))
	}
	return out
}

func reportHLReadBudget(cfg *Config, demand int) {
	if currentHLReadSelection().Mode != hlReadsGo {
		return
	}
	if b := hlReadBudgetState.Load(); b != nil {
		fmt.Printf("[hl-reads] coverage=%q weight_per_minute=%d protective_demand=%d\n", b.coverage, hlReadWeightPerMinute(cfg), demand)
	}
	for _, w := range hlReadBudgetWarnings(cfg, demand) {
		fmt.Printf("[hl-reads] WARN: %s\n", w)
	}
}
