package main

import "maps"

func capGatePricePlan(cfg *Config, state *AppState, parts []RiskPartition, exclude string) *pricePlan {
	if cfg == nil || state == nil {
		return nil
	}
	held := &AppState{Strategies: map[string]*StrategyState{}}
	var owners []StrategyConfig
	for _, part := range parts {
		pr := partitionRiskConfig(cfg, part)
		if !exposureCapConfigured(pr) && (pr == nil || pr.MaxNotionalUSD <= 0) {
			continue
		}
		for id, s := range filterStatesByPartition(state.Strategies, cfg.Strategies, part) {
			if s != nil && id != exclude && len(s.Positions) > 0 {
				held.Strategies[id] = s
			}
		}
	}
	for _, sc := range cfg.Strategies {
		if held.Strategies[sc.ID] != nil {
			owners = append(owners, StrategyConfig{ID: sc.ID, Platform: sc.Platform, Type: sc.Type})
		}
	}
	plan := planPricesFor(owners, held)
	if len(plan.bindings) == 0 {
		return nil
	}
	return plan
}

type entryGateMarks struct {
	cfg       *Config
	readState func(read func(state *AppState)) error
	book      *markBook

	loadsStoredLegs bool
	legSpots        map[string]optionLegSpot
}

func (g *entryGateMarks) collect(strategyID string) error {
	if g == nil {
		return nil
	}
	parts := activePartitions(configStrategyList(g.cfg))
	if part, known := partitionOfStrategyID(configStrategyList(g.cfg), strategyID); known {
		parts = []RiskPartition{part}
	}
	at := tradingNow().UTC()
	var plan *pricePlan
	var legs map[string][]optionLegRequest
	if err := g.readState(func(state *AppState) {
		plan = capGatePricePlan(g.cfg, state, parts, "")
		if g.loadsStoredLegs {
			legs = optionLegsForSpots(g.cfg, state, parts, at)
		}
	}); err != nil {
		return err
	}
	spots := make(chan map[string]optionLegSpot, 1)
	go func() { spots <- readOptionLegSpots(g.cfg, legs, at, priceViewWait) }()
	g.book = nil
	if plan != nil {
		g.book = readPriceViews(plan)
	}
	g.legSpots = <-spots
	return nil
}

func (g *entryGateMarks) applyLegSpots(state *AppState) {
	if g == nil || state == nil {
		return
	}
	for id, s := range state.Strategies {
		if s == nil {
			continue
		}
		for key, leg := range s.OptionPositions {
			spot, ok := g.legSpots[optionLegSpotKey(id, key)]
			if !ok || leg == nil || leg.TradePositionID != spot.tradePositionID {
				continue
			}
			leg.markSpot, leg.MarkError = spot.price, spot.reason
		}
	}
}

func (g *entryGateMarks) marks() strategyMarks {
	if g == nil || g.book == nil {
		return nil
	}
	return g.book
}

func capGateConfigured(cfg *Config) bool {
	for _, part := range activePartitions(configStrategyList(cfg)) {
		if pr := partitionRiskConfig(cfg, part); pr != nil && (pr.MaxNotionalUSD > 0 || exposureCapConfigured(pr)) {
			return true
		}
	}
	return false
}

func newCLIEntryGateMarks(cfg *Config, store *StateStore) *entryGateMarks {
	if !capGateConfigured(cfg) {
		return nil
	}
	return &entryGateMarks{cfg: cfg, loadsStoredLegs: true, readState: func(read func(state *AppState)) error {
		state, _, err := LoadStateWithStore(cfg, store)
		if err != nil {
			return err
		}
		read(state)
		return nil
	}}
}

type marksWithOwn struct {
	strategyMarks
	id     string
	prices map[string]float64
}

func (m marksWithOwn) view(id string) map[string]float64 {
	if id == m.id {
		return maps.Clone(m.prices)
	}
	return marksFor(m.strategyMarks, id)
}

func (m marksWithOwn) why(id, key string) string {
	return missingMarkReason(m.strategyMarks, id, key)
}
