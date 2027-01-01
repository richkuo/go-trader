package main

import (
	"errors"
	"fmt"
	"os"
	"sync"
)

const (
	entryStyleManual  = "manual"
	entryStyleUnknown = "unknown"
)

type entryStyleSnapshot struct {
	generation uint64
	catalog    *openStrategyCatalog
}

type entryStyleCandidate struct {
	generation uint64
	catalog    *openStrategyCatalog
	err        error
}

type entryStyleRegistry struct {
	mu       sync.RWMutex
	reserved uint64
	active   entryStyleSnapshot
	fetch    func() (*openStrategyCatalog, error)
	warn     func(string)
}

var globalEntryStyles = &entryStyleRegistry{
	fetch: fetchOpenStrategyCatalog,
	warn: func(msg string) {
		fmt.Fprintf(os.Stderr, "[attribution] WARN: %s\n", msg)
	},
}

func (r *entryStyleRegistry) prepare() entryStyleCandidate {
	r.mu.Lock()
	r.reserved++
	candidate := entryStyleCandidate{generation: r.reserved}
	r.mu.Unlock()
	var catalog *openStrategyCatalog
	var err error
	if r.fetch != nil {
		catalog, err = r.fetch()
	}
	switch {
	case err != nil:
		candidate.err = err
	case catalog == nil:
		candidate.err = errors.New("strategy catalog: no data")
	default:
		candidate.catalog = catalog
	}
	return candidate
}

func (r *entryStyleRegistry) commit(candidate entryStyleCandidate) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if candidate.generation <= r.active.generation {
		return false
	}
	r.active = entryStyleSnapshot{generation: candidate.generation, catalog: candidate.catalog}
	return true
}

func (r *entryStyleRegistry) reportFailure(candidate entryStyleCandidate) {
	if candidate.err == nil || r.warn == nil {
		return
	}
	r.warn(fmt.Sprintf("the strategy catalog of this binary is unusable, so new opening rows of config generation %d record an empty entry style: %v", candidate.generation, candidate.err))
}

func (r *entryStyleRegistry) styleFor(sc StrategyConfig) string {
	tag := entryStylePlatformTag(sc)
	if tag == "" {
		return ""
	}
	r.mu.RLock()
	catalog := r.active.catalog
	r.mu.RUnlock()
	style, ok := catalog.styleFor(tag, effectiveOpenStrategy(sc))
	if !ok {
		return ""
	}
	return style
}

func entryStylePlatformTag(sc StrategyConfig) string {
	switch sc.Type {
	case "spot":
		return "spot"
	case "perps", "futures":
		return "futures"
	}
	return ""
}

func stampTradeOpenClassification(s *StrategyState, sc StrategyConfig, trade *Trade) {
	if trade == nil || trade.IsClose || trade.TradeType == TradeTypeFunding || trade.TradeType == quoteFeeAdjustmentType {
		return
	}
	if trade.openClassificationUnproven || (s != nil && s.recoveringEntry) {
		return
	}
	if trade.OpenStrategy != "" || trade.EntryStyle != "" {
		return
	}
	if trade.Manual {
		trade.OpenStrategy = entryStyleManual
		trade.EntryStyle = entryStyleManual
		return
	}
	trade.OpenStrategy = effectiveOpenStrategy(sc)
	trade.EntryStyle = globalEntryStyles.styleFor(sc)
}
