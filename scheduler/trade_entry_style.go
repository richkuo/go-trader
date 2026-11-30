package main

import (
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

type entryStyleRegistry struct {
	mu         sync.RWMutex
	generation uint64
	snapshot   *entryStyleSnapshot
	fetch      func() (*openStrategyCatalog, error)
	warn       func(string)
}

var globalEntryStyles = &entryStyleRegistry{
	fetch: fetchOpenStrategyCatalog,
	warn: func(msg string) {
		fmt.Fprintf(os.Stderr, "[attribution] WARN: %s\n", msg)
	},
}

func (r *entryStyleRegistry) begin(validated *openStrategyCatalog) (uint64, <-chan struct{}) {
	r.mu.Lock()
	r.generation++
	gen := r.generation
	r.snapshot = nil
	fetch, warn := r.fetch, r.warn
	r.mu.Unlock()
	done := make(chan struct{})
	if validated != nil {
		r.publish(gen, validated)
		close(done)
		return gen, done
	}
	go func() {
		defer close(done)
		cat, err := fetch()
		if err != nil {
			if warn != nil {
				warn(fmt.Sprintf("entry style refresh for config generation %d failed; new opening rows record an empty style until a later refresh succeeds: %v", gen, err))
			}
			return
		}
		r.publish(gen, cat)
	}()
	return gen, done
}

func (r *entryStyleRegistry) publish(gen uint64, cat *openStrategyCatalog) bool {
	if cat == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if gen != r.generation {
		return false
	}
	r.snapshot = &entryStyleSnapshot{generation: gen, catalog: cat}
	return true
}

func (r *entryStyleRegistry) styleFor(sc StrategyConfig) string {
	tag := entryStylePlatformTag(sc)
	if tag == "" {
		return ""
	}
	r.mu.RLock()
	snap := r.snapshot
	gen := r.generation
	r.mu.RUnlock()
	if snap == nil || snap.generation != gen {
		return ""
	}
	style, ok := snap.catalog.styleFor(tag, effectiveOpenStrategy(sc))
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
