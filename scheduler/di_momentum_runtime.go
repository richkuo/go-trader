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
	outcome  *diMomentumOutcomeLane
	evidence *diMomentumOutcomeEvidence
	gate     *diMomentumOutcomeGate
	disabled atomic.Bool
	panicked sync.Once
}

func startDIMomentumRuntime(ctx context.Context, cfg *Config, state *AppState, mu *sync.RWMutex, store *StateStore, notifier *MultiNotifier, delivery *alertDeliveryService) *diMomentumRuntime {
	rt := &diMomentumRuntime{registry: newDIMomentumRegistry(cfg), views: globalDIMomentumViews, reach: newDIMomentumReachHolder()}
	rt.views.bindRegistry(rt.registry)
	advisoryStore := newDIMomentumStore(store)
	policy := cfg.diMomentumOutcomePolicy()
	rt.worker = newDIMomentumWorker(diMomentumDeps{
		Mu: mu, State: state, Config: cfg, Store: advisoryStore, Notifier: notifier, Delivery: delivery,
		Registry: rt.registry, Views: rt.views, Reach: rt.reach, Outcome: policy,
	})
	go rt.worker.run(ctx)
	if policy != nil {
		logf := func(format string, a ...any) { fmt.Printf(format+"\n", a...) }
		rt.gate = newDIMomentumOutcomeGate(cfg)
		rt.evidence = newDIMomentumOutcomeEvidence(logf)
		rt.outcome = newDIMomentumOutcomeLane(advisoryStore, rt.evidence, rt.gate, *policy, logf)
		go rt.outcome.run(ctx)
		fmt.Printf("[di-momentum] outcome records enabled (%s; advisory only, no feed demand added)\n", policy.describe())
	}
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
	rt.gate.rebuild(cfg)
}

func (rt *diMomentumRuntime) observePublication(pub diMomentumPublication) {
	if rt == nil || rt.evidence == nil || rt.disabled.Load() {
		return
	}
	rt.evidence.observe(pub)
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
	job := diMomentumJob{Cycle: cycle, CutoffMs: cutoffMs, CapturedAt: time.Now().UTC(), Engine: currentDIMomentumEngine(), Lease: admitPythonTool(pythonToolMomentum), Items: items, Frames: frames}
	rt.worker.captures.Add(1)
	fmt.Println(diMomentumCaptureLine(job))
	rt.worker.enqueue(job)
}
