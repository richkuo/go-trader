package main

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
)

const modelCallsPythonSetting = "support_jobs.model_calls is python"

type modelCallsSelection struct {
	Mode       string
	Explicit   bool
	ProxyHold  string
	HLReads    string
	HLHold     string
	Generation int64
}

func modelCallsSelectionFor(cfg *Config) modelCallsSelection {
	want := cfg.modelCallsEngine()
	return modelCallsSelection{Mode: want.Engine, Explicit: want.Source == supportJobSourceConfig, ProxyHold: allProxyOnlyHold(cfg),
		HLReads: hyperliquidClientReads(cfg), HLHold: hyperliquidClientDefaultHold(cfg)}
}

var (
	modelCallsState     atomic.Pointer[modelCallsSelection]
	modelCallsPublishMu sync.Mutex
)

func currentModelCalls() modelCallsSelection {
	if sel := modelCallsState.Load(); sel != nil {
		return *sel
	}
	return modelCallsSelection{}
}

func publishModelCallsSelection(cfg *Config) modelCallsSelection {
	modelCallsPublishMu.Lock()
	defer modelCallsPublishMu.Unlock()
	cur := currentModelCalls()
	next := modelCallsSelectionFor(cfg)
	next.Generation = cur.Generation
	if cur == next {
		return cur
	}
	next.Generation++
	modelCallsState.Store(&next)
	return next
}

func (s modelCallsSelection) engineWithoutVenue() (engine, reason string) {
	switch {
	case s.Mode != supportJobEngineGo:
		return supportJobEnginePython, modelCallsPythonSetting
	case s.ProxyHold != "":
		return supportJobEnginePython, s.ProxyHold
	}
	return supportJobEngineGo, ""
}

func (s modelCallsSelection) route(platform string) (engine, reason string) {
	if engine, reason = s.engineWithoutVenue(); engine != supportJobEngineGo {
		return engine, reason
	}
	switch platform {
	case markVenueHyperliquid:
		if s.HLReads != hlReadsGo {
			return supportJobEnginePython, firstNonEmpty(s.HLHold, "hyperliquid_client.reads is python")
		}
	case markVenueBinanceUS, markVenueRobinhood:
	default:
		return supportJobEnginePython, "the Go review does not support platform " + platform
	}
	return supportJobEngineGo, ""
}

func (s modelCallsSelection) view() supportJobView {
	v := supportJobView{Engine: supportJobEnginePython, Source: supportJobSourceDefault, Generation: s.Generation}
	if s.Mode == supportJobEngineGo {
		v.Engine = supportJobEngineGo
	}
	if s.Explicit {
		v.Source = supportJobSourceConfig
	}
	return v
}

type modelCallsRoute struct {
	Platform   string   `json:"platform"`
	Type       string   `json:"type"`
	Engine     string   `json:"engine"`
	Reason     string   `json:"reason,omitempty"`
	Strategies []string `json:"strategies"`
}

type modelCallsView struct {
	supportJobView
	Hold      string              `json:"hold,omitempty"`
	Routes    []modelCallsRoute   `json:"routes"`
	Dashboard modelCallsDashboard `json:"dashboard"`
}

type modelCallsDashboard struct {
	Engine string `json:"engine"`
	Reason string `json:"reason,omitempty"`
}

func (s modelCallsSelection) dashboard() modelCallsDashboard {
	engine, reason := s.engineWithoutVenue()
	return modelCallsDashboard{Engine: engine, Reason: reason}
}

func (d modelCallsDashboard) String() string {
	if d.Reason == "" || d.Reason == modelCallsPythonSetting {
		return d.Engine
	}
	return d.Engine + " (" + d.Reason + ")"
}

func llmEntryAnalysisDispatches(sc StrategyConfig) bool {
	return sc.LLMEntryAnalysisEnabled() && sc.Type != "options" && sc.Type != "manual"
}

func (s modelCallsSelection) routes(strategies []StrategyConfig) []modelCallsRoute {
	out := []modelCallsRoute{}
	for _, sc := range strategies {
		if !llmEntryAnalysisDispatches(sc) {
			continue
		}
		i := slices.IndexFunc(out, func(r modelCallsRoute) bool { return r.Platform == sc.Platform && r.Type == sc.Type })
		if i < 0 {
			i = len(out)
			engine, reason := s.route(sc.Platform)
			out = append(out, modelCallsRoute{Platform: sc.Platform, Type: sc.Type, Engine: engine, Reason: reason})
		}
		out[i].Strategies = append(out[i].Strategies, sc.ID)
	}
	for i := range out {
		slices.Sort(out[i].Strategies)
	}
	slices.SortFunc(out, func(a, b modelCallsRoute) int {
		return strings.Compare(a.Platform+"\x00"+a.Type, b.Platform+"\x00"+b.Type)
	})
	return out
}

func (s modelCallsSelection) status(strategies []StrategyConfig, dashboard modelCallsSelection) modelCallsView {
	v := modelCallsView{supportJobView: s.view(), Routes: s.routes(strategies), Dashboard: dashboard.dashboard()}
	if s.Mode == supportJobEngineGo {
		v.Hold = s.ProxyHold
	}
	return v
}

func (s modelCallsSelection) lines(strategies []StrategyConfig) []string {
	out := []string{fmt.Sprintf("model_calls=%s", s.view()), fmt.Sprintf("model_calls: the dashboard analyses run in %s", s.dashboard())}
	if s.Mode != supportJobEngineGo {
		return out
	}
	for _, r := range s.routes(strategies) {
		if r.Engine != supportJobEngineGo {
			out = append(out, fmt.Sprintf("model_calls: the entry reviews of %s %s run in python: %s", r.Platform, r.Type, r.Reason))
		}
	}
	return out
}

func modelCallsNeedReviewScript(cfg *Config) bool {
	sel := modelCallsSelectionFor(cfg)
	return slices.ContainsFunc(cfg.Strategies, func(sc StrategyConfig) bool {
		if !llmEntryAnalysisDispatches(sc) {
			return false
		}
		engine, _ := sel.route(sc.Platform)
		return engine != supportJobEngineGo
	})
}

func modelCallsInspect(sc StrategyConfig, cfg *Config) (view supportJobView, effective, reason string) {
	view = cfg.modelCallsEngine()
	if !llmEntryAnalysisDispatches(sc) {
		return view, "none", fmt.Sprintf("a %s strategy never starts an entry review", sc.Type)
	}
	effective, reason = modelCallsSelectionFor(cfg).route(sc.Platform)
	return view, effective, reason
}

func formatModelCallsInspect(sc StrategyConfig, cfg *Config) string {
	view, effective, reason := modelCallsInspect(sc, cfg)
	line := fmt.Sprintf("%s; effective %s", view, effective)
	if reason != "" {
		line += "; " + reason
	}
	return line
}
