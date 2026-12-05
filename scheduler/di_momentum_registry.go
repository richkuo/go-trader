package main

import (
	"sort"
	"sync"
	"time"
)

type diMomentumProfileKey struct {
	StrategyID string
	Profile    string
}

type diMomentumRegistryEntry struct {
	Profile DIMomentumProfile
	Digest  string
	Epoch   uint64
	Startup bool
}

type diMomentumRegistry struct {
	mu      sync.Mutex
	next    uint64
	entries map[diMomentumProfileKey]diMomentumRegistryEntry
}

func newDIMomentumRegistry(cfg *Config) *diMomentumRegistry {
	r := &diMomentumRegistry{entries: make(map[diMomentumProfileKey]diMomentumRegistryEntry)}
	r.rebuildLocked(cfg, true)
	return r
}

func (r *diMomentumRegistry) rebuild(cfg *Config) []diMomentumProfileKey {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.rebuildLocked(cfg, false)
}

func (r *diMomentumRegistry) rebuildLocked(cfg *Config, startup bool) []diMomentumProfileKey {
	next := make(map[diMomentumProfileKey]diMomentumRegistryEntry)
	var changed []diMomentumProfileKey
	if cfg != nil {
		for _, sc := range cfg.Strategies {
			if !diMomentumEnabled(sc) {
				continue
			}
			for _, p := range sc.DIMomentumAlert.Profiles {
				key := diMomentumProfileKey{StrategyID: sc.ID, Profile: p.Name}
				digest := p.digest()
				if prev, ok := r.entries[key]; ok && prev.Digest == digest {
					prev.Profile = p
					prev.Profile.ADXThreshold = cloneFloatPtr(p.ADXThreshold)
					next[key] = prev
					continue
				}
				r.next++
				entry := diMomentumRegistryEntry{Profile: p, Digest: digest, Epoch: r.next, Startup: startup}
				entry.Profile.ADXThreshold = cloneFloatPtr(p.ADXThreshold)
				next[key] = entry
				changed = append(changed, key)
			}
		}
	}
	for key := range r.entries {
		if _, ok := next[key]; !ok {
			changed = append(changed, key)
		}
	}
	r.entries = next
	sortDIMomentumKeys(changed)
	return changed
}

func (r *diMomentumRegistry) lookup(key diMomentumProfileKey) (diMomentumRegistryEntry, bool) {
	if r == nil {
		return diMomentumRegistryEntry{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.entries[key]
	return e, ok
}

func (r *diMomentumRegistry) entriesFor(strategyID string) []diMomentumRegistryEntry {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []diMomentumRegistryEntry
	for key, e := range r.entries {
		if key.StrategyID == strategyID {
			out = append(out, e)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Profile.Name < out[j].Profile.Name })
	return out
}

func (r *diMomentumRegistry) empty() bool {
	if r == nil {
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.entries) == 0
}

func sortDIMomentumKeys(keys []diMomentumProfileKey) {
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].StrategyID != keys[j].StrategyID {
			return keys[i].StrategyID < keys[j].StrategyID
		}
		return keys[i].Profile < keys[j].Profile
	})
}

const (
	diMomentumStateAgainst     = "against"
	diMomentumStateWith        = "with"
	diMomentumStateNeutral     = "neutral"
	diMomentumStateUnavailable = "unavailable"
)

type diMomentumStopView struct {
	Kind        string   `json:"kind"`
	Label       string   `json:"label"`
	TriggerPx   float64  `json:"trigger_px"`
	DistancePct *float64 `json:"distance_pct,omitempty"`
}

type diMomentumProfileView struct {
	Profile      string                   `json:"profile"`
	Timeframe    string                   `json:"timeframe"`
	Period       int                      `json:"period"`
	ADXThreshold float64                  `json:"adx_threshold"`
	State        string                   `json:"state"`
	Reason       string                   `json:"reason,omitempty"`
	Direction    string                   `json:"direction,omitempty"`
	ADX          *float64                 `json:"adx,omitempty"`
	PlusDI       *float64                 `json:"plus_di,omitempty"`
	MinusDI      *float64                 `json:"minus_di,omitempty"`
	ATR          *float64                 `json:"atr,omitempty"`
	BarOpenMs    int64                    `json:"bar_open_ms,omitempty"`
	BarCloseMs   int64                    `json:"bar_close_ms,omitempty"`
	Symbol       string                   `json:"symbol,omitempty"`
	Side         string                   `json:"side,omitempty"`
	Quantity     float64                  `json:"quantity,omitempty"`
	Mark         float64                  `json:"mark,omitempty"`
	Stop         *diMomentumStopView      `json:"stop,omitempty"`
	Provenance   string                   `json:"provenance,omitempty"`
	Reach        *diMomentumReachSnapshot `json:"reach,omitempty"`
	UpdatedAt    time.Time                `json:"updated_at"`
	binding      *diMomentumReachViewBinding
}

type diMomentumReachViewBinding struct {
	PositionID  string
	Side        string
	Epoch       uint64
	Digest      string
	ExpiresAtMs int64
}

type diMomentumViewStore struct {
	mu       sync.Mutex
	byID     map[string]map[string]diMomentumProfileView
	registry *diMomentumRegistry
}

var globalDIMomentumViews = newDIMomentumViewStore()

func newDIMomentumViewStore() *diMomentumViewStore {
	return &diMomentumViewStore{byID: make(map[string]map[string]diMomentumProfileView)}
}

func (v *diMomentumViewStore) bindRegistry(r *diMomentumRegistry) {
	if v == nil {
		return
	}
	v.mu.Lock()
	v.registry = r
	v.mu.Unlock()
}

func (v *diMomentumViewStore) publish(strategyID string, view diMomentumProfileView) {
	if v == nil {
		return
	}
	if view.binding == nil {
		view.Reach = nil
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	m := v.byID[strategyID]
	if m == nil {
		m = make(map[string]diMomentumProfileView)
		v.byID[strategyID] = m
	}
	m[view.Profile] = view
}

func (v *diMomentumViewStore) clear(key diMomentumProfileKey) {
	if v == nil {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if m := v.byID[key.StrategyID]; m != nil {
		delete(m, key.Profile)
		if len(m) == 0 {
			delete(v.byID, key.StrategyID)
		}
	}
}

func (v *diMomentumViewStore) clearKeys(keys []diMomentumProfileKey) {
	for _, k := range keys {
		v.clear(k)
	}
}

func (v *diMomentumViewStore) strategyViews(strategyID string) []diMomentumProfileView {
	if v == nil {
		return nil
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	m := v.byID[strategyID]
	if len(m) == 0 {
		return nil
	}
	names := make([]string, 0, len(m))
	for name := range m {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]diMomentumProfileView, 0, len(names))
	for _, name := range names {
		view := m[name]
		if view.Stop != nil {
			stop := *view.Stop
			view.Stop = &stop
		}
		view.Reach = view.Reach.clone()
		out = append(out, view)
	}
	return out
}

func (v *diMomentumViewStore) strategyViewsAt(strategyID string, pos *Position, now time.Time, allowReach bool) []diMomentumProfileView {
	views := v.strategyViews(strategyID)
	var reg *diMomentumRegistry
	if v != nil {
		v.mu.Lock()
		reg = v.registry
		v.mu.Unlock()
	}
	for i := range views {
		if views[i].Reach == nil {
			continue
		}
		b := views[i].binding
		ok := allowReach && b != nil && pos != nil && pos.TradePositionID == b.PositionID && pos.Side == b.Side && now.UTC().UnixMilli() < b.ExpiresAtMs
		if ok {
			e, found := reg.lookup(diMomentumProfileKey{StrategyID: strategyID, Profile: views[i].Profile})
			ok = found && e.Epoch == b.Epoch && e.Digest == b.Digest
		}
		if !ok {
			views[i].Reach = nil
		}
		views[i].binding = nil
	}
	return views
}
