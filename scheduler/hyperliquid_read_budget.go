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
	mu.RLock()
	for _, s := range state.Strategies {
		if s == nil {
			continue
		}
		for _, pos := range s.Positions {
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
	demand := hlProtectiveDemandOf(cfg, hlProtectiveLoadOf(cfg, state, orders, mu, time.Now().UTC()))
	budget.ledger.setProtectiveDemand(demand)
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

func hlReadBudgetWarnings(cfg *Config, demand int) []string {
	perMinute := hlReadWeightPerMinute(cfg)
	var out []string
	if perMinute < demand {
		out = append(out, fmt.Sprintf("the Hyperliquid read allocation of %d weight per minute is below the protective demand %d; protective reads go first, and other reads and entries can hold", perMinute, demand))
	}
	if perMinute < hlReadFullScanWeight {
		out = append(out, fmt.Sprintf("the Hyperliquid read allocation of %d weight per minute is below %d, the weight of one limit order proof that scans nearly 10000 fills", perMinute, hlReadFullScanWeight))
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
