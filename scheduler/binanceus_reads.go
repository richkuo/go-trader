package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	binanceUSReadsPython = "python"
	binanceUSReadsGo     = "go"
)

type BinanceUSClientConfig struct {
	Reads string `json:"reads,omitempty"`
}

func binanceUSClientSetting(cfg *Config) string {
	if cfg == nil || cfg.BinanceUSClient == nil {
		return ""
	}
	return cfg.BinanceUSClient.Reads
}

func binanceUSClientDefaultHold(cfg *Config) string {
	if binanceUSClientSetting(cfg) != "" || cfg.enforcesEgressProxy() {
		return ""
	}
	req, err := http.NewRequest(http.MethodGet, binanceUSVenue.base, nil)
	if err != nil {
		return ""
	}
	if proxy, err := http.ProxyFromEnvironment(req); proxy != nil || err != nil {
		return "HTTPS_PROXY is set; the Python reader connects directly and the Go reader would use that proxy"
	}
	return ""
}

func binanceUSClientReads(cfg *Config) string {
	if set := binanceUSClientSetting(cfg); set == binanceUSReadsPython || set == "" && binanceUSClientDefaultHold(cfg) != "" {
		return binanceUSReadsPython
	}
	return binanceUSReadsGo
}

func binanceUSGoHold(cfg *Config) string {
	if binanceUSClientReads(cfg) == binanceUSReadsGo {
		return ""
	}
	return hlHeldText(`binanceus_client.reads is "python"`, binanceUSClientDefaultHold(cfg))
}

func validateBinanceUSClientJSON(data []byte) []string {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(data, &root); err != nil {
		return nil
	}
	keys := make([]string, 0, len(root))
	for key := range root {
		if strings.EqualFold(key, "binanceus_client") {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	var errs []string
	for _, key := range keys {
		if key != "binanceus_client" {
			errs = append(errs, fmt.Sprintf("unknown root key %q (did you mean binanceus_client?)", key))
			continue
		}
		raw := root[key]
		if string(bytes.TrimSpace(raw)) == "null" {
			continue
		}
		var block map[string]json.RawMessage
		if err := json.Unmarshal(raw, &block); err != nil {
			errs = append(errs, "binanceus_client must be an object with the field reads")
			continue
		}
		for _, field := range sortedStringKeys(block) {
			if field != "reads" {
				errs = append(errs, fmt.Sprintf("binanceus_client: unknown field %q (allowed field: reads)", field))
				continue
			}
			var mode string
			if err := json.Unmarshal(block[field], &mode); err != nil || (mode != binanceUSReadsPython && mode != binanceUSReadsGo) {
				errs = append(errs, fmt.Sprintf("binanceus_client.reads must be %q or %q, got %s", binanceUSReadsPython, binanceUSReadsGo, string(block[field])))
			}
		}
	}
	return errs
}

type binanceUSReadSelection struct {
	Mode       string
	Hold       string
	Generation int64
}

var (
	binanceUSReadSelectionState atomic.Pointer[binanceUSReadSelection]
	binanceUSReadPublishMu      sync.Mutex
)

func currentBinanceUSReadSelection() binanceUSReadSelection {
	if sel := binanceUSReadSelectionState.Load(); sel != nil {
		return *sel
	}
	return binanceUSReadSelection{Mode: binanceUSReadsPython}
}

func binanceUSReadSelectionFor(pinned string) binanceUSReadSelection {
	sel := currentBinanceUSReadSelection()
	if pinned != "" {
		sel.Mode = pinned
	}
	return sel
}

func publishBinanceUSReadSelection(cfg *Config) binanceUSReadSelection {
	binanceUSReadPublishMu.Lock()
	defer binanceUSReadPublishMu.Unlock()
	next := binanceUSReadSelection{Mode: binanceUSClientReads(cfg), Hold: binanceUSClientDefaultHold(cfg), Generation: 1}
	cur := binanceUSReadSelectionState.Load()
	if cur != nil && cur.Mode == next.Mode && cur.Hold == next.Hold {
		return *cur
	}
	if cur != nil {
		next.Generation = cur.Generation + 1
	}
	binanceUSReadSelectionState.Store(&next)
	return next
}

func binanceUSTradingDemand(cfg *Config, state *AppState, plan *pricePlan) int {
	priced := binanceUSTickerWeight * len(plan.symbols(laneBinanceUS))
	cycles, candles := 0, 0
	for _, sc := range cfg.Strategies {
		runs := binanceUSRunsPerWindow(configuredStrategyIntervalSeconds(sc, cfg.IntervalSeconds))
		cycles += runs
		candles += runs * binanceUSCheckWeight(sc, cfg.Regime, state)
	}
	cycles = max(cycles, binanceUSRunsPerWindow(int(skippedCycleRetryDelay/time.Second)))
	return binanceUSPriceReserve(priced) + cycles*priced + candles
}

func binanceUSPriceReserve(pricedWeight int) int { return binanceUSMarketsWeight + 2*pricedWeight }

func binanceUSRunsPerWindow(intervalSeconds int) int {
	return int(venueBudgetWindow/time.Second)/max(1, intervalSeconds) + 1
}

func binanceUSCheckWeight(sc StrategyConfig, rc *RegimeConfig, state *AppState) int {
	if !strategyEngineVenueInGo(sc, rc) {
		return 0
	}
	weight := 0
	switch {
	case strategyEngineSpot(sc):
		weight = binanceUSKlinesWeight * len(spotCandleNeeds(sc, rc).needs())
	case strategyEngineIBKROptions(sc):
		var legs []optionLegRequest
		options := newOptionReadPlan(tradingNow())
		if state != nil {
			legs = collectOptionLegRequests(state.Strategies[sc.ID], sc.Platform, options.at)
		}
		options.add(sc, legs)
		weight = binanceUSKlinesWeight*len(options.needs()) + len(optionQuoteSuffixes)*(binanceUSTickerWeight*len(options.quotes)+binanceUSKlinesWeight*len(options.windows))
	default:
		return 0
	}
	if _, ok := strategyRegimeBundleRequest(sc, rc); ok {
		weight += binanceUSKlinesWeight
	}
	return weight
}

func (sel binanceUSReadSelection) FetchPrices(symbols []string, class venueRequestClass) (map[string]float64, error) {
	prices, _, err := sel.FetchPricesWithReasons(symbols, class)
	return prices, err
}

func (sel binanceUSReadSelection) FetchPricesWithReasons(symbols []string, class venueRequestClass) (map[string]float64, map[string]*binanceUSReadError, error) {
	if sel.Mode != binanceUSReadsGo {
		prices, _, err := fetchPricesPython(symbols)
		return prices, nil, err
	}
	prices, missing, err := binanceUSVenue.fetchPrices(shutdownReadOnlyCtx, symbols, class)
	if shutdownReadOnlyCtx.Err() == nil {
		logBinanceUSReads(prices, missing, class)
	}
	return prices, missing, err
}

func logBinanceUSReads(prices map[string]float64, missing map[string]*binanceUSReadError, class venueRequestClass) {
	key := func(sym string) string { return "binanceus-price|" + string(class) + "|" + sym }
	for sym := range prices {
		logChanges.changed(key(sym), "")
	}
	for _, sym := range sortedStringKeys(missing) {
		logOnChangef(key(sym), missing[sym].kind, "[binanceus-reads] WARN: no price for %s in a %s read: %v\n", sym, class, missing[sym])
	}
}

type binanceUSReadStatusView struct {
	Configured     string                 `json:"configured"`
	Effective      string                 `json:"effective"`
	DefaultHold    string                 `json:"default_hold_reason,omitempty"`
	Generation     int64                  `json:"generation"`
	Budget         venueRequestBudgetView `json:"budget"`
	Markets        int                    `json:"markets"`
	MarketsAgeSecs *int64                 `json:"markets_age_seconds,omitempty"`
}

func binanceUSReadsStatus() *binanceUSReadStatusView {
	sel := currentBinanceUSReadSelection()
	view := &binanceUSReadStatusView{Configured: sel.Mode, Effective: sel.Mode, DefaultHold: sel.Hold, Generation: sel.Generation}
	view.Budget = binanceUSVenue.budget.view()
	binanceUSVenue.mu.Lock()
	defer binanceUSVenue.mu.Unlock()
	if m := binanceUSVenue.markets; m != nil {
		age := int64(binanceUSVenue.budget.now().Sub(m.at) / time.Second)
		view.Markets, view.MarketsAgeSecs = len(m.byID), &age
	}
	return view
}

func binanceUSReadingStrategy(sc StrategyConfig) bool {
	return sc.Type == "spot" && sc.Platform == markVenueRobinhood || len(configuredPriceSymbols([]StrategyConfig{sc}, laneBinanceUS)) > 0 || strategyEngineIBKROptions(sc) && strategyEngineVenueInGo(sc, nil)
}
