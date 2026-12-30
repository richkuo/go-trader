//go:build pyintegration

package main

import (
	"context"
	"math"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func constantSignalOpen(signal int) map[string]any {
	k := 1000.0
	if signal > 0 {
		k = -1000
	}
	return map[string]any{"name": "atr_band_revert", "params": map[string]any{"k_entry": k, "allow_short": false}}
}

func paperLotStrategy(id string, signal int, extra map[string]any) map[string]any {
	out := latrITStrategy(id, "paper", map[string]any{"open_strategy": constantSignalOpen(signal), "stop_loss_pct": 20,
		"args": []any{"atr_band_revert", "BTC", "1h", "--mode=paper"}})
	for k, v := range extra {
		out[k] = v
	}
	return out
}

func paperLotATRTiers(multiple float64, slAfter any) map[string]any {
	first := map[string]any{"atr_multiple": multiple, "close_fraction": 0.5}
	if slAfter != nil {
		first["sl_after"] = slAfter
	}
	return map[string]any{"name": "tiered_tp_atr", "params": map[string]any{"tp_tiers": []any{first, map[string]any{"atr_multiple": 900, "close_fraction": 1.0}}}}
}

func paperLotPctTiers(first float64) map[string]any {
	return map[string]any{"name": "tiered_tp_pct", "params": map[string]any{"tp_tiers": []any{map[string]any{"profit_pct": first, "close_fraction": 0.5}, map[string]any{"profit_pct": 900, "close_fraction": 1.0}}}}
}

func TestLiveEnginePaperLotRefreshNeverDelaysProtection(t *testing.T) {
	t.Run("a held refresh", testHeldPaperLotRefresh)
	t.Run("the scheduler start", testPaperLotSchedulerStart)
}

func testHeldPaperLotRefresh(t *testing.T) {
	useEngineShadow(t, engineShadowQueueSize, engineShadowDeadline, true)
	resting := map[string]any{"strategy_engine": strategyEnginePython, restingTPTradeThroughKey: true, "close_strategy": paperLotATRTiers(0.1, nil)}
	x := newEngineLiveEnv(t,
		paperLotStrategy("rest-a", 0, resting),
		paperLotStrategy("rest-b", 0, resting),
		paperLotStrategy("entry", 1, nil),
		paperLotStrategy("quiet", 0, map[string]any{"close_strategy": paperLotATRTiers(100, "breakeven")}),
		map[string]any{"id": "manual", "type": "manual", "platform": "hyperliquid", "script": "shared_scripts/check_hyperliquid.py", "symbol": "BTC", "timeframe": "1h",
			"args": []any{"hold", "BTC", "1h", "--mode=paper"}, "capital": 1000, "leverage": 1, "max_drawdown_pct": 90, "stop_loss_atr_mult": 2, "close_strategy": paperLotPctTiers(0.05)},
		engineLiveStrategy("live", strategyEngineGo, map[string]any{"stop_loss_pct": nil, "trailing_stop_pct": 3, "close_strategy": paperLotPctTiers(5)}))
	srv := newHLMetaServer(t, hlMetaBody(`{"name":"BTC","szDecimals":3}`))
	useHLInfoURLs(t, srv.srv.URL, x.refused.URL)
	cache, _, lines := newHLLotTestCache(t, withFeedLedger(context.Background(), newFeedRequestLedger(nil, false, nil)))
	reply, received := make(chan struct{}), make(chan struct{})
	var opened atomic.Bool
	open := func() {
		if opened.CompareAndSwap(false, true) {
			close(reply)
		}
	}
	fetch := cache.fetch
	cache.fetch = func(ctx context.Context, endpoint string) ([]byte, error) {
		data, err := fetch(ctx, endpoint)
		close(received)
		<-reply
		return data, err
	}
	hlLotMetadata = cache
	t.Cleanup(func() {
		open()
		awaitHLLotsForTest(t, cache)
		strategyEngineLotsNeeded.Store(false)
	})
	proceeds := func(what string, step func()) {
		t.Helper()
		watchdog := time.AfterFunc(time.Minute, open)
		step()
		watchdog.Stop()
		if opened.Load() {
			t.Fatalf("%s waited for the lot metadata reply\n%s", what, x.log)
		}
		refreshStrategyEngineLots(x.cfg)
	}
	queued := func() []PendingManualAction {
		t.Helper()
		rows, err := x.store.LoadPendingManualActions()
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	manualClose := func() paperManualCycleCloseOutcome {
		t.Helper()
		sc, state := x.sc(t, "manual"), x.state.Strategies["manual"]
		result, fraction, price, ok, _ := runManualCloseEval(sc, state, x.cfg, x.notifier(), x.logger("manual"), x.feed)
		if !ok || fraction != 0.5 {
			t.Fatalf("the manual evaluation gives ok=%t fraction=%g\n%s", ok, fraction, x.log)
		}
		pinned := *state.Positions["BTC"]
		return queuePaperManualCycleClose(paperManualCycleCloseInput{SC: sc, State: state, Store: x.store, Pinned: &pinned, Result: result, Price: price, Mu: &x.mu, Logger: x.logger("manual")})
	}
	for id, quantity := range map[string]float64{"rest-a": 1, "rest-b": 1, "quiet": 0.5, "manual": 0.667} {
		pos := latrITPosition(id, "long", 2, 80)
		pos.Quantity = quantity
		if id == "manual" {
			pos.InitialQuantity = quantity
		}
		x.state.Strategies[id].Positions["BTC"] = pos
	}
	x.hold("live", "long", 0.1)
	x.seal(110)

	refreshStrategyEngineLots(x.cfg)
	select {
	case <-received:
	case <-time.After(30 * time.Second):
		t.Fatal("paper demand sent no lot metadata request")
	}
	var batch *hlBatchCycleResults
	proceeds("the batch preparation", func() { batch = x.prepass() })
	for _, id := range []string{"rest-a", "rest-b"} {
		if _, ok := batch.lookup(id); !ok {
			t.Fatalf("%s has no batched check\n%s", id, x.log)
		}
		proceeds("the resting rule of "+id, func() { x.run(id, batch) })
		if pos := x.state.Strategies[id].Positions["BTC"]; pos.Quantity != 1 || pos.RestingTPReachPx <= 100.2 {
			t.Fatalf("%s must hold the crossed tier with no lot size: %+v\n%s", id, pos, x.log)
		}
	}
	proceeds("the paper entry", func() { x.run("entry", batch) })
	if s := x.state.Strategies["entry"]; len(s.Positions) != 0 || len(s.TradeHistory) != 0 || !strings.Contains(x.log.String(), "[entry] [INFO] Signal: BUY") || !strings.Contains(strings.Join(*lines, "\n"), "BTC lot size unavailable") {
		t.Fatalf("an entry with no lot size must hold: %+v %v\n%s", s.Positions, *lines, x.log)
	}
	proceeds("the quiet maintenance", func() { x.run("quiet", batch) })
	if pos := x.state.Strategies["quiet"].Positions["BTC"]; pos.StopLossTriggerPx != 100 || pos.Quantity != 0.5 {
		t.Fatalf("the quiet maintenance must move the stop to the entry price: %+v\n%s", pos, x.log)
	}
	proceeds("the manual partial close", func() {
		if out := manualClose(); out.Queued || !strings.Contains(out.Hold, hlPaperHoldLotUnknown) {
			t.Fatalf("a partial close with no lot size must hold: %+v", out)
		}
	})
	if rows := queued(); len(rows) != 0 {
		t.Fatalf("a held partial close queued %+v", rows)
	}
	before := len(x.children.started(t))
	proceeds("the live check and its protection", func() { x.run("live", batch) })
	children := strings.Join(x.children.started(t)[before:], "\n")
	if v := strategyEngineStatus.view(x.sc(t, "live")); v.GoChecks != 1 || v.GoErrors != 0 || !strings.Contains(children, "--update-stop-loss") {
		t.Fatalf("the live strategy must check in Go and move its stop, got %+v\n%s\n%s", v, children, x.log)
	}
	if stop := x.state.Strategies["live"].Positions["BTC"].StopLossTriggerPx; stop <= 80 {
		t.Fatalf("the live stop stayed at %g\n%s", stop, x.log)
	}
	if n := srv.requests.Load(); n != 1 {
		t.Fatalf("%d metadata requests while one was active, want 1", n)
	}

	x.seal(110)
	batch = x.prepass()
	checks := engineChecks(x.children.started(t))
	open()
	awaitHLLotsForTest(t, cache)
	if lot := cache.Peek("BTC"); !lot.Known || lot.SzDecimals != 3 {
		t.Fatalf("the refresh gives %+v", lot)
	}
	for _, id := range []string{"rest-a", "rest-b"} {
		x.run(id, batch)
		if pos := x.state.Strategies[id].Positions["BTC"]; pos.Quantity != 1 {
			t.Fatalf("%s changed its lot reading inside one cycle: %+v\n%s", id, pos, x.log)
		}
	}
	if got := engineChecks(x.children.started(t)); got != checks || strings.Contains(x.log.String(), "Batched check inputs changed") {
		t.Fatalf("a refresh inside the cycle started %d more Python checks\n%s", got-checks, x.log)
	}

	x.seal(110)
	batch = x.prepass()
	for _, id := range []string{"rest-a", "rest-b", "entry"} {
		x.run(id, batch)
	}
	for _, id := range []string{"rest-a", "rest-b"} {
		if pos := x.state.Strategies[id].Positions["BTC"]; pos.Quantity != 0.5 {
			t.Fatalf("%s did not fill the crossed tier with the refreshed lot size: %+v\n%s", id, pos, x.log)
		}
	}
	entry := x.state.Strategies["entry"].Positions["BTC"]
	if entry == nil || entry.Quantity != hlFloorLotSize(1000/entry.AvgCost, 3) {
		t.Fatalf("the recovered entry is %+v\n%s", entry, x.log)
	}
	if out := manualClose(); !out.Queued || math.Abs(out.Action.Quantity-0.333) > 1e-12 {
		t.Fatalf("the recovered partial close is %+v", out)
	}
	if rows := queued(); len(rows) != 1 || rows[0].StrategyID != "manual" || rows[0].Action != "close" {
		t.Fatalf("queued rows %+v", rows)
	}
	for range 3 {
		refreshStrategyEngineLots(x.cfg)
	}
	if n := srv.requests.Load(); n != 1 {
		t.Fatalf("%d metadata requests for one opportunity, want 1", n)
	}
	if orders := x.children.orders(t); len(orders) != 0 {
		t.Fatalf("the run sent venue orders: %v", orders)
	}
	t.Logf("entry %g BTC at %g\n%s\n%s", entry.Quantity, entry.AvgCost, strings.Join(*lines, "\n"), x.log)
}

func testPaperLotSchedulerStart(t *testing.T) {
	for _, held := range []bool{false, true} {
		name := "valid data sizes the first decisions"
		if held {
			name = "a held reply delays the first cycle once"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newMRPEnv(t, 40)
			cfg := e.writeConfig("lots.json", func(doc map[string]any) {
				delete(doc, "regime")
				manual := mrpPaperManualStrategy("lot-manual", "short")
				delete(manual, "regime_atr_window")
				manual["close_strategy"] = paperLotPctTiers(0.5)
				manual["stop_loss_atr_mult"] = 2
				doc["strategies"] = []any{paperLotStrategy("lot-entry", 1, map[string]any{"args": []any{"atr_band_revert", "BTC", "1m", "--mode=paper"}}), manual}
			})
			e.seedPositions(cfg, map[string]*Position{"lot-manual": {Symbol: "BTC", TradePositionID: "pos-lot-manual", Quantity: 0.666667, InitialQuantity: 0.666667, AvgCost: 50, EntryATR: 0.5, Side: "long",
				Multiplier: 1, Leverage: 1, OwnerStrategyID: "lot-manual", OpenedAt: time.Now().Add(-time.Hour), StopLossTriggerPx: 25, RiskAnchorPrice: 50, ATRMethodAtOpen: ATRMethodSimple}})
			if held {
				e.venue.holdMeta()
			}
			log := paperResearchOnce(t, e, cfg)
			if !strings.Contains(log, "[lot-entry] [INFO] Signal: BUY") || !strings.Contains(log, "--once flag set, exiting after single cycle.") {
				t.Fatalf("the first cycle must evaluate an entry and end:\n%s", log)
			}
			e.venue.mu.Lock()
			requests := e.venue.counts["meta"]
			e.venue.mu.Unlock()
			if requests != 1 {
				t.Fatalf("%d metadata requests, want 1\n%s", requests, log)
			}
			rows := e.pendingActions(cfg)
			entry := pmpPosition(t, filepath.Join(e.dir, "state.db"), "lot-entry")
			ready, late := strings.Contains(log, "[hl-lot] startup: lot sizes are ready"), strings.Contains(log, "[hl-lot] startup: lot sizes are not ready")
			if held {
				if ready || !late || entry.found || len(rows) != 0 || !strings.Contains(log, hlPaperHoldLotUnknown) {
					t.Fatalf("a held reply must give one wait and held paper work, got entry %+v rows %+v\n%s", entry, rows, log)
				}
				return
			}
			if !ready || late || !entry.found || entry.qty <= 0 || entry.qty != hlFloorLotSize(entry.qty, 5) {
				t.Fatalf("valid data must size the first entry, got %+v\n%s", entry, log)
			}
			if len(rows) != 1 || rows[0].StrategyID != "lot-manual" || rows[0].Action != "close" || math.Abs(rows[0].Quantity-0.33333) > 1e-12 {
				t.Fatalf("valid data must queue one floored partial close, got %+v\n%s", rows, log)
			}
			t.Logf("entry %g BTC\n%s", entry.qty, log)
		})
	}
}
