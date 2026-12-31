package main

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

const (
	markVenueHyperliquid = "hyperliquid"
	markVenueOKX         = "okx"
	markVenueRobinhood   = "robinhood"
	markVenueBinanceUS   = "binanceus"
	markVenueTopStep     = "topstep"
	markVenueDeribit     = "deribit"

	markMarketPerps   = "perps"
	markMarketSwap    = "swap"
	markMarketSpot    = "spot"
	markMarketFutures = "futures"
	markMarketStock   = "stock"
	markMarketIndex   = "index"
)

type markLane struct{ Venue, Market string }

func (l markLane) String() string { return l.Venue + " " + l.Market }

var (
	laneHyperliquid    = markLane{markVenueHyperliquid, markMarketPerps}
	laneOKXSwap        = markLane{markVenueOKX, markMarketSwap}
	laneOKXSpot        = markLane{markVenueOKX, markMarketSpot}
	laneRobinhood      = markLane{markVenueRobinhood, markMarketSpot}
	laneRobinhoodStock = markLane{markVenueRobinhood, markMarketStock}
	laneBinanceUS      = markLane{markVenueBinanceUS, markMarketSpot}
	laneFutures        = markLane{markVenueTopStep, markMarketFutures}
	laneDeribit        = markLane{markVenueDeribit, markMarketIndex}
)

type markInstrument struct {
	Venue, Market, Symbol, Quote string
}

func (i markInstrument) lane() markLane { return markLane{i.Venue, i.Market} }

func (i markInstrument) name() string {
	switch i.lane() {
	case laneOKXSwap:
		return i.Symbol + "-" + i.Quote + "-SWAP"
	case laneOKXSpot:
		return i.Symbol + "-" + i.Quote
	case laneRobinhood:
		return i.Symbol + "/" + i.Quote
	case laneDeribit:
		return deribitIndexName(i.Symbol)
	}
	return i.Symbol
}

func (i markInstrument) String() string { return i.lane().String() + " " + i.name() }

func markInstrumentFor(platform, strategyType, symbol string, hedgeLeg bool) (markInstrument, string) {
	on := func(lane markLane, quote string) (markInstrument, string) {
		return markInstrument{lane.Venue, lane.Market, symbol, quote}, ""
	}
	switch {
	case symbol == "":
		return markInstrument{}, "no instrument is configured"
	case hedgeLeg, platform == markVenueHyperliquid && (strategyType == "perps" || strategyType == "manual"):
		return on(laneHyperliquid, "USDC")
	case platform == markVenueOKX && strategyType == "perps":
		return on(laneOKXSwap, "USDT")
	case platform == markVenueOKX && strategyType == "spot":
		return on(laneOKXSpot, "USDT")
	case platform == markVenueRobinhood && strategyType == "spot":
		return on(laneRobinhood, "USD")
	case platform == markVenueTopStep && strategyType == "futures":
		return on(laneFutures, "USD")
	case strategyType == "options":
		return optionUnderlyingInstrument(platform, symbol)
	case strategyType == "spot":
		_, quote, _ := strings.Cut(symbol, "/")
		return on(laneBinanceUS, quote)
	}
	return markInstrument{}, fmt.Sprintf("no price source serves %s on platform %q with strategy type %q", symbol, platform, strategyType)
}

func optionUnderlyingInstrument(platform, underlying string) (markInstrument, string) {
	switch platform {
	case markVenueRobinhood:
		if why := robinhoodStockUnderlyingError(underlying); why != "" {
			return markInstrument{}, why
		}
		return markInstrument{markVenueRobinhood, markMarketStock, underlying, "USD"}, ""
	case markVenueOKX:
		return markInstrument{markVenueOKX, markMarketSpot, underlying, "USDT"}, ""
	case markVenueDeribit:
		return markInstrument{markVenueDeribit, markMarketIndex, underlying, "USD"}, ""
	case regimePlatformIBKR:
		return markInstrument{markVenueBinanceUS, markMarketSpot, optionCandleSymbol(underlying), "USDT"}, ""
	}
	return markInstrument{}, fmt.Sprintf("no price source serves the underlying %s of an options strategy on platform %q", underlying, platform)
}

type markBinding struct {
	instrument markInstrument
	reason     string
	held       bool
	opened     time.Time
}

type pricePlan struct {
	binanceUS   binanceUSReadSelection
	bindings    map[string]map[string]markBinding
	instruments []markInstrument
}

func configuredMarkSymbol(sc StrategyConfig) string {
	switch sc.Type {
	case "spot", "perps", "futures":
		return spotSymbol(sc.Args)
	case "manual":
		return sc.Symbol
	}
	return ""
}

func buildPricePlan(strategies []StrategyConfig, state *AppState, reads binanceUSReadSelection) *pricePlan {
	p := &pricePlan{binanceUS: reads, bindings: map[string]map[string]markBinding{}}
	bind := func(id, platform, strategyType, symbol string, hedgeLeg bool, held *Position) {
		own := p.bindings[id]
		if own == nil {
			own = map[string]markBinding{}
			p.bindings[id] = own
		}
		instrument, reason := markInstrumentFor(platform, strategyType, symbol, hedgeLeg)
		b := markBinding{instrument: instrument, reason: reason, held: held != nil}
		if held != nil {
			b.opened = held.OpenedAt
		}
		own[symbol] = b
	}
	configured := make(map[string]bool, len(strategies))
	for _, sc := range strategies {
		configured[sc.ID] = true
		if symbol := configuredMarkSymbol(sc); symbol != "" {
			if _, reason := markInstrumentFor(sc.Platform, sc.Type, symbol, false); reason == "" {
				bind(sc.ID, sc.Platform, sc.Type, symbol, false, nil)
			}
		}
		if coin := hedgeCoin(sc); coin != "" {
			bind(sc.ID, sc.Platform, sc.Type, coin, true, nil)
		}
		if state == nil || state.Strategies[sc.ID] == nil {
			continue
		}
		p.bindPositions(bind, sc.ID, sc.Platform, sc.Type, state.Strategies[sc.ID])
	}
	if state != nil {
		for id, s := range state.Strategies {
			if s != nil && !configured[id] {
				p.bindPositions(bind, id, s.Platform, s.Type, s)
			}
		}
	}
	seen := map[markInstrument]bool{}
	for _, own := range p.bindings {
		for _, b := range own {
			if b.reason == "" && !seen[b.instrument] {
				seen[b.instrument] = true
				p.instruments = append(p.instruments, b.instrument)
			}
		}
	}
	slices.SortFunc(p.instruments, func(a, b markInstrument) int { return strings.Compare(a.String(), b.String()) })
	return p
}

func (p *pricePlan) bindPositions(bind func(id, platform, strategyType, symbol string, hedgeLeg bool, held *Position), id, platform, strategyType string, s *StrategyState) {
	for symbol, pos := range s.Positions {
		if pos != nil && pos.Quantity != 0 {
			bind(id, platform, strategyType, symbol, pos.isHedgeLeg(), pos)
		}
	}
}

func (p *pricePlan) symbols(lane markLane) []string {
	var out []string
	for _, i := range p.instruments {
		if i.lane() == lane {
			out = append(out, i.Symbol)
		}
	}
	return out
}

func (p *pricePlan) heldSince(i markInstrument) time.Time {
	var first time.Time
	for _, own := range p.bindings {
		for _, b := range own {
			if b.instrument == i && !b.opened.IsZero() && (first.IsZero() || b.opened.Before(first)) {
				first = b.opened
			}
		}
	}
	return first
}

func configuredPriceSymbols(strategies []StrategyConfig, lane markLane) []string {
	return buildPricePlan(strategies, nil, binanceUSReadSelection{}).symbols(lane)
}

func (p *pricePlan) lanes() []markLane {
	var out []markLane
	for _, i := range p.instruments {
		if !slices.Contains(out, i.lane()) {
			out = append(out, i.lane())
		}
	}
	return out
}

func (p *pricePlan) heldLanes(ids ...string) []markLane {
	var out []markLane
	for _, id := range ids {
		for _, b := range p.bindings[id] {
			if b.held && b.reason == "" && !slices.Contains(out, b.instrument.lane()) {
				out = append(out, b.instrument.lane())
			}
		}
	}
	return out
}

func (p *pricePlan) binanceUSOnly(strategies []StrategyConfig) bool {
	if len(p.symbols(laneBinanceUS)) == 0 {
		return false
	}
	for _, sc := range strategies {
		if sc.Type == "options" || len(p.bindings[sc.ID]) == 0 {
			return false
		}
	}
	for _, own := range p.bindings {
		for _, b := range own {
			if b.reason != "" || b.instrument.lane() != laneBinanceUS {
				return false
			}
		}
	}
	return true
}

func (p *pricePlan) logLine() string {
	var parts []string
	for _, id := range sortedStringKeys(p.bindings) {
		for _, key := range sortedStringKeys(p.bindings[id]) {
			b := p.bindings[id][key]
			target := b.instrument.String()
			if b.reason != "" {
				target = "unavailable (" + b.reason + ")"
			}
			parts = append(parts, fmt.Sprintf("%s=%s", id, target))
		}
	}
	return "[prices] plan: " + strings.Join(parts, "; ")
}

func markSourceText(i markInstrument) string {
	switch i.lane() {
	case laneHyperliquid:
		return "the market feed mid when a feed is active, then allMids"
	case laneOKXSwap, laneOKXSpot:
		return "OKX " + i.Market + " ticker"
	case laneRobinhood:
		ticker := robinhoodYahooCryptoMap[i.Symbol]
		if ticker == "" {
			return "Robinhood quote with an open session; Yahoo has no ticker for this coin"
		}
		return "Robinhood quote with an open session, then Yahoo " + ticker + " (fallback)"
	case laneRobinhoodStock:
		return "Yahoo " + i.Symbol
	case laneDeribit:
		return "Deribit index " + i.name()
	case laneFutures:
		return "TopStep futures marks; a yfinance fallback is shown and is not used for risk"
	}
	return "Binance US price batch"
}

func strategyMarkSources(sc StrategyConfig) map[string]string {
	out := map[string]string{}
	for _, i := range buildPricePlan([]StrategyConfig{sc}, nil, binanceUSReadSelection{}).instruments {
		out[i.String()] = markSourceText(i)
	}
	return out
}
