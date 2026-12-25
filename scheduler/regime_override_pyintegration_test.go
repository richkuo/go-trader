//go:build pyintegration

package main

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func roPyStrategy(id string) map[string]any {
	return map[string]any{
		"id": id, "type": "perps", "platform": "hyperliquid", "strategy_engine": "python", "script": "shared_scripts/check_hyperliquid.py",
		"args": []any{"breakout", "BTC", "1h", "--mode=paper"}, "capital": 1000, "leverage": 1, "max_drawdown_pct": 90,
		"regime_gate_window":      "macro",
		"allowed_regimes":         []any{"trending_up_clean", "ranging_quiet"},
		"close_strategy":          map[string]any{"name": "tiered_tp_pct"},
		"regime_override_allowed": true,
	}
}

func roPyPublish(t *testing.T, views map[string]regimeOverrideView) {
	t.Helper()
	globalRegimeOverrides.publish(views, time.Now().UTC())
	t.Cleanup(func() { globalRegimeOverrides.publish(map[string]regimeOverrideView{}, time.Now().UTC()) })
}

func TestRegimeOverrideCheckContractIntegration(t *testing.T) {
	t.Run("SingleAndBatchCarryTheRevisionAndKeepMeasuredOutput", func(t *testing.T) {
		env := rsITSetup(t, rsITSnap{Spike: "up"}, roPyStrategy("ro-a"), roPyStrategy("ro-b"))
		rsITSetRegime(t, env.cfg, "ranging_quiet", true)
		roPyPublish(t, map[string]regimeOverrideView{
			"ro-a": {StrategyID: "ro-a", Status: regimeOverrideViewActive, Label: "trending_up_clean", Revision: 7, Windows: []string{"macro"}},
		})
		resA := env.single(t, "ro-a", PositionCtx{})
		if resA == nil || resA.RegimeOverride == nil {
			t.Fatalf("the overridden check must return an echo, got %+v\n%s", resA, env.log.String())
		}
		echo := resA.RegimeOverride
		if echo.Revision != 7 || echo.Label != "trending_up_clean" {
			t.Fatalf("echo must carry revision 7 and the override label, got %+v", echo)
		}
		for key := range echo.Applied {
			if key != "macro" {
				t.Fatalf("the override must apply only to the macro decision window, got %+v", echo.Applied)
			}
		}
		if resA.Regime != nil {
			if snap, ok := resA.Regime.Windows["macro"]; ok && snap.Regime == "trending_up_clean" && echo.Applied["macro"] != "trending_up_clean" {
				t.Fatalf("the stdout regime must stay measured, got %+v", resA.Regime.Windows)
			}
		}
		resB := env.single(t, "ro-b", PositionCtx{})
		if resB == nil || resB.RegimeOverride != nil {
			t.Fatalf("a strategy with no override must get no echo, got %+v\n%s", resB, env.log.String())
		}

		store := openSourceStore(t, env.cfg)
		state := NewAppState()
		for _, sc := range env.cfg.Strategies {
			state.Strategies[sc.ID] = NewStrategyState(sc)
		}
		mu := &sync.RWMutex{}
		batch := runHyperliquidBatchPrePass(env.cfg.Strategies, state, mu, env.cfg, env.prices, NewMultiNotifier(), func(format string, a ...any) { fmt.Fprintf(env.log, format+"\n", a...) }, env.feed)
		outA, ok := batch.lookup("ro-a")
		if !ok || outA.Result == nil || outA.Result.RegimeOverride == nil || outA.Result.RegimeOverride.Revision != 7 {
			t.Fatalf("batch slot ro-a must echo revision 7, got %+v\n%s", outA, env.log.String())
		}
		if outA.Result.Signal != resA.Signal {
			t.Fatalf("batch and single decisions must agree for ro-a: batch %d single %d", outA.Result.Signal, resA.Signal)
		}
		outB, ok := batch.lookup("ro-b")
		if !ok || outB.Result == nil || outB.Result.RegimeOverride != nil {
			t.Fatalf("batch slot ro-b must have no echo, got %+v", outB)
		}
		for _, sc := range env.cfg.Strategies {
			htfITHLStep(t, env.cfg, sc, state, store, mu, env.prices, env.feed, batch, env.logger(sc.ID))
		}
		if strings.Contains(env.log.String(), "regime override contract mismatch") {
			t.Fatalf("the steps must accept the echoes\n%s", env.log.String())
		}
		if strings.Contains(env.log.String(), "Batched check inputs changed") {
			t.Fatalf("the steps must consume the batch results\n%s", env.log.String())
		}
	})

	t.Run("ARevisionChangeAfterThePrePassRunsTheSingleCheck", func(t *testing.T) {
		env := rsITSetup(t, rsITSnap{Spike: "up"}, roPyStrategy("ro-a"), roPyStrategy("ro-b"))
		rsITSetRegime(t, env.cfg, "ranging_quiet", true)
		roPyPublish(t, map[string]regimeOverrideView{
			"ro-a": {StrategyID: "ro-a", Status: regimeOverrideViewActive, Label: "trending_up_clean", Revision: 3, Windows: []string{"macro"}},
		})
		store := openSourceStore(t, env.cfg)
		state := NewAppState()
		for _, sc := range env.cfg.Strategies {
			state.Strategies[sc.ID] = NewStrategyState(sc)
		}
		mu := &sync.RWMutex{}
		batch := runHyperliquidBatchPrePass(env.cfg.Strategies, state, mu, env.cfg, env.prices, NewMultiNotifier(), func(format string, a ...any) { fmt.Fprintf(env.log, format+"\n", a...) }, env.feed)
		if out, ok := batch.lookup("ro-a"); !ok || out.Result == nil || out.Result.RegimeOverride == nil || out.Result.RegimeOverride.Revision != 3 {
			t.Fatalf("the pre-pass must echo revision 3, got %+v\n%s", out, env.log.String())
		}
		globalRegimeOverrides.publish(map[string]regimeOverrideView{
			"ro-a": {StrategyID: "ro-a", Status: regimeOverrideViewActive, Label: "ranging_quiet", Revision: 4, Windows: []string{"macro"}},
		}, time.Now().UTC())
		htfITHLStep(t, env.cfg, env.cfg.Strategies[0], state, store, mu, env.prices, env.feed, batch, env.logger("ro-a"))
		if !strings.Contains(env.log.String(), "Batched check inputs changed") {
			t.Fatalf("a new revision must invalidate the batch slot\n%s", env.log.String())
		}
		if strings.Contains(env.log.String(), "regime override contract mismatch") {
			t.Fatalf("the single-check fallback must carry the new revision\n%s", env.log.String())
		}
	})
}
