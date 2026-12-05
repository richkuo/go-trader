package main

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

type diMomentumRuntime struct {
	registry *diMomentumRegistry
	worker   *diMomentumWorker
	views    *diMomentumViewStore
	reach    *diMomentumReachHolder
	disabled atomic.Bool
	panicked sync.Once
}

func startDIMomentumRuntime(ctx context.Context, cfg *Config, state *AppState, mu *sync.RWMutex, store *StateStore, notifier *MultiNotifier) *diMomentumRuntime {
	rt := &diMomentumRuntime{registry: newDIMomentumRegistry(cfg), views: globalDIMomentumViews, reach: newDIMomentumReachHolder()}
	rt.views.bindRegistry(rt.registry)
	rt.worker = newDIMomentumWorker(diMomentumDeps{
		Mu: mu, State: state, Config: cfg, Store: newDIMomentumStore(store), Notifier: notifier,
		Registry: rt.registry, Views: rt.views, Reach: rt.reach,
	})
	go rt.worker.run(ctx)
	if anyStrategyUsesDIMomentum(cfg) {
		fmt.Println("[di-momentum] advisory momentum warnings enabled (no order, stop or size is ever changed)")
	}
	if path := cfg.diMomentumReachArtifactPath(); path != "" {
		rt.reach.start(path, diMomentumReachLoadTimeout, func(format string, a ...any) { fmt.Printf(format+"\n", a...) })
	}
	return rt
}

func (rt *diMomentumRuntime) reloadLocked(cfg *Config) {
	if rt == nil {
		return
	}
	rt.views.clearKeys(rt.registry.rebuild(cfg))
}

func (rt *diMomentumRuntime) off(where string, r any) {
	rt.disabled.Store(true)
	rt.panicked.Do(func() {
		fmt.Printf("[di-momentum] WARN: advisory %s stopped by a panic (%v); momentum warnings are off for this process (trading unaffected)\n", where, r)
	})
}

func (rt *diMomentumRuntime) captureLocked(cfg *Config, state *AppState, evaluated map[string]bool, prices map[string]float64, saveOutcomes map[RiskPartition]error) (items []diMomentumItem) {
	if rt == nil || rt.disabled.Load() || rt.registry.empty() {
		return nil
	}
	defer func() {
		if r := recover(); r != nil {
			rt.off("capture", r)
			items = nil
		}
	}()
	failed := make(map[RiskPartition]bool)
	for part, err := range saveOutcomes {
		if err != nil {
			failed[part] = true
		}
	}
	return captureDIMomentumItems(cfg, state, evaluated, prices, failed, rt.registry)
}

func (rt *diMomentumRuntime) dispatch(cycle int, items []diMomentumItem, src diMomentumFrameSource) {
	if rt == nil || len(items) == 0 || rt.disabled.Load() {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			rt.off("frame capture", r)
		}
	}()
	frames, cutoffMs := buildDIMomentumFrames(items, src, time.Now)
	job := diMomentumJob{Cycle: cycle, CutoffMs: cutoffMs, CapturedAt: time.Now().UTC(), Items: items, Frames: frames}
	rt.worker.captures.Add(1)
	fmt.Println(diMomentumCaptureLine(job))
	rt.worker.enqueue(job)
}
