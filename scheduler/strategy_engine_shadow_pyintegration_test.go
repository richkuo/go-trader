//go:build pyintegration

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

type engineLiveEnv struct {
	*latrITEnv
	children *engineChildren
	venue    *latrVenue
	alerts   *mockNotifier
	store    *StateStore
	state    *AppState
	mu       sync.RWMutex
	step     int
	refused  *httptest.Server
	contacts int
}

func useEngineShadow(t *testing.T, queue int, deadline time.Duration, run bool) *engineShadow {
	t.Helper()
	previous, tracker, failures := strategyEngineShadows, strategyEngineStatus, scriptFailureTracker
	strategyEngineShadows, strategyEngineStatus, scriptFailureTracker = newEngineShadow(queue, deadline), &strategyEngineTracker{since: time.Now(), views: map[string]*strategyEngineView{}}, &ScriptFailureTracker{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	shadow := strategyEngineShadows
	go func() {
		defer close(done)
		if run {
			shadow.run(ctx)
		}
	}()
	t.Cleanup(func() {
		cancel()
		<-done
		strategyEngineShadows, strategyEngineStatus, scriptFailureTracker = previous, tracker, failures
	})
	return shadow
}

func engineLiveStrategy(id, engine string, extra map[string]any) map[string]any {
	out := latrITStrategy(id, "live", map[string]any{"direction": "both", "stop_loss_pct": 20,
		"close_strategy": map[string]any{"name": "tiered_tp_pct", "params": map[string]any{"tp_tiers": []any{map[string]any{"profit_pct": 0.05, "close_fraction": 0.5}, map[string]any{"profit_pct": 0.2, "close_fraction": 1.0}}}}})
	if engine != "" {
		out["strategy_engine"] = engine
	}
	for k, v := range extra {
		out[k] = v
	}
	return out
}

var engineSchedulerDir, _ = os.Getwd()

func newEngineLiveEnv(t *testing.T, strategies ...map[string]any) *engineLiveEnv {
	t.Helper()
	t.Chdir(engineSchedulerDir)
	setNoEdgeLiveCredentials(t)
	resetBatchFallback(t)
	x := &engineLiveEnv{alerts: &mockNotifier{}}
	x.refused = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		x.mu.Lock()
		x.contacts++
		x.mu.Unlock()
		http.Error(w, "the test venue answers no request", http.StatusTeapot)
	}))
	t.Cleanup(x.refused.Close)
	useHLInfoURLs(t, x.refused.URL, x.refused.URL)
	x.latrITEnv = latrITSetup(t, 100, 1, 1, strategies...)
	x.venue = newLatrVenue(t, x.root, []map[string]any{})
	x.children = useEngineChildren(t, map[string]int{"BTC": 5})
	store, err := openToolStateStore(x.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	x.store = store
	x.state, _ = latrITState(x.latrITEnv, x.cfg.Strategies[0], nil)
	previous := fetchHyperliquidStateFn
	fetchHyperliquidStateFn = func(string) (float64, []HLPosition, error) { return 10000, x.positions(), nil }
	t.Cleanup(func() { fetchHyperliquidStateFn = previous })
	strategyEngineShadows.sync(x.cfg)
	x.seal(100)
	return x
}

func (x *engineLiveEnv) positions() []HLPosition {
	size := 0.0
	for _, s := range x.state.Strategies {
		if p := s.Positions["BTC"]; p != nil && p.Side == "short" {
			size -= p.Quantity
		} else if p != nil {
			size += p.Quantity
		}
	}
	if size == 0 {
		return nil
	}
	return []HLPosition{{Coin: "BTC", Size: size, EntryPrice: 100, Leverage: 1, MarginMode: "isolated"}}
}

func (x *engineLiveEnv) seal(price float64) {
	x.venue.t.Helper()
	snap, _ := latrITSnapshot(100, 1, 1)
	bars := snap.keys[feedKeyFor("BTC", "1h")].Bars
	last := &bars[len(bars)-1]
	last.High, last.Low, last.Close = math.Max(100, price)+0.5, math.Min(100, price)-0.5, price
	snap.mids["BTC"] = feedMid{Px: price, RecvAt: snap.SealedAt, Source: "test"}
	req, err := deriveFeedRequirements(x.cfg)
	if err != nil {
		x.venue.t.Fatal(err)
	}
	x.feed = &marketFeedContext{Enabled: true, Requirements: req, Snapshot: snap, Interval: x.cfg.IntervalSeconds}
	x.prices = map[string]float64{"BTC": price}
	x.venue.set("px", price)
	held := 0.0
	for _, p := range x.positions() {
		held = math.Abs(p.Size)
	}
	x.venue.set("position", held)
}

func (x *engineLiveEnv) notifier() *MultiNotifier {
	return NewMultiNotifier(notifierBackend{notifier: x.alerts, ownerID: "owner", channels: map[string]string{"hyperliquid": "c"}, tradeAlertChannels: map[string]string{"hyperliquid": "c"}})
}

func (x *engineLiveEnv) prepass() *hlBatchCycleResults {
	return runHyperliquidBatchPrePass(x.cfg.Strategies, x.state, &x.mu, x.cfg, x.prices, x.notifier(), func(f string, a ...any) { fmt.Fprintf(x.log, f+"\n", a...) }, x.feed)
}

func (x *engineLiveEnv) run(id string, batch *hlBatchCycleResults) {
	t := x.venue.t
	t.Helper()
	sc := x.sc(t, id)
	s := x.state.Strategies[id]
	db, err := x.store.dbForStrategy(id)
	if err != nil {
		t.Fatal(err)
	}
	part := partitionFor(sc)
	x.mu.RLock()
	pos, has := readHLPerpsPosition(sc, s, "BTC", x.cfg.Regime)
	cash := s.Cash
	x.mu.RUnlock()
	step := &hlPerpsStep{sc: sc, mu: &x.mu, logger: x.logger(id), stratState: s, notifier: x.notifier(), cfg: x.cfg, stratDB: db, store: x.store, state: x.state,
		sr: &scopeCycleRisk{Partition: part, Config: partitionRiskConfig(x.cfg, part), EquityAvailable: true, EquityTrusted: true}, prices: x.prices, feedCtx: x.feed, hlBatchResults: batch,
		intervals: map[string]int{id: 3600}, stratScope: part.Scope, hlScaleInCash: cash, hlCash: cash, hlPoolBalanceKnown: true, hlLiquidationPx: map[string]float64{},
		hlNetSideByCoin: map[string]string{}, hlOnChainAbsQty: map[string]float64{}, hlStateFetched: true, hlAddr: "0x0000000000000000000000000000000000000001", hlPositions: x.positions(), hlReconcileAll: x.cfg.Strategies}
	for _, p := range x.positions() {
		step.hlOnChainAbsQty["BTC"] = math.Abs(p.Size)
		step.hlNetSideByCoin["BTC"] = map[bool]string{true: "long", false: "short"}[p.Size > 0]
	}
	if alloc := sc.RegimeProfileAllocation; alloc.IsConfigured() {
		label := globalRegimeStore.PayloadForStrategy(sc, x.cfg.Regime).Label(alloc.Window, x.cfg.Regime)
		step.hlProfileActive, step.hlProfileNext = resolveRegimeProfile(alloc, label, globalRegimeStore.BarTimeForStrategy(sc, x.cfg.Regime), s.RegimeProfile, pos.Ctx.Quantity, pos.Ctx.Profile)
		applyRegimeProfileParams(&step.sc, alloc, step.hlProfileActive)
		step.hlProfileResolved = true
	}
	if has {
		step.hlPosCtx, step.hlPosSide, step.hlPosQty, step.hlAvgCost = pos.Ctx, pos.Ctx.Side, pos.Ctx.Quantity, pos.Ctx.AvgCost
		step.hlPosLeverage, step.hlEntryATR, step.hlPosSnapshot = pos.Leverage, pos.EntryATR, pos.Snapshot
		step.hlStopLossOID, step.hlTPOIDs, step.hlStopLossTriggerPx, step.hlStopLossHighWaterPx = pos.StopLossOID, pos.TPOIDs, pos.StopLossTriggerPx, pos.StopLossHighWaterPx
	}
	runHyperliquidPerpsStep(step)
}

func (x *engineLiveEnv) settle(id string, checks int64) *engineComparisonView {
	t := x.venue.t
	t.Helper()
	limit := time.Now().Add(20 * time.Second)
	for {
		v := strategyEngineShadows.view(id)
		if v != nil && v.Checks == checks && v.Pending == 0 {
			return v
		}
		if time.Now().After(limit) {
			t.Fatalf("%s: want %d settled checks, got %s\n%s", id, checks, engineValueText(v), x.log)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

var engineVolatile = regexp.MustCompile(`"(OpenedAt|TradePositionID|Timestamp|timestamp|opened_at|trade_position_id|position_id|PositionID|date|EntryAdmissionID)":("[^"]*"|[0-9]+)|0x[0-9a-f]{32}|--[a-z-]*expires[a-z-]*=[0-9]+|pid=\d+`)

func (x *engineLiveEnv) evidence() map[string]string {
	t := x.venue.t
	t.Helper()
	out := map[string]string{"orders": strings.Join(x.children.orders(t), "\n")}
	venue := x.venue.read()
	venue.Calls = nil
	books := map[string]any{}
	for id, s := range x.state.Strategies {
		books[id] = map[string]any{"positions": s.Positions, "cash": s.Cash, "trades": s.TradeHistory}
	}
	for name, v := range map[string]any{"protection": venue, "books": books} {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		out[name] = string(raw)
	}
	x.alerts.mu.Lock()
	out["alerts"] = fmt.Sprint(x.alerts.messages, x.alerts.dms)
	x.alerts.mu.Unlock()
	for name, text := range out {
		out[name] = engineVolatile.ReplaceAllString(text, "*")
	}
	return out
}

func engineChecks(lines []string) (checks int) {
	for _, line := range lines {
		if strings.Contains(line, "check_hyperliquid.py") && !strings.Contains(line, "--probe-only") && !strings.Contains(line, "--execute") && !strings.Contains(line, "--sync-protection") && !strings.Contains(line, "--update-stop-loss") &&
			!strings.Contains(line, "--list-open-order-oids") {
			checks++
		}
	}
	return checks
}

func TestLiveEngineModesSendTheSameOrders(t *testing.T) {
	for _, batched := range []bool{false, true} {
		t.Run(fmt.Sprintf("batch=%t", batched), func(t *testing.T) {
			results := map[string]map[string]string{}
			for _, engine := range []string{"", strategyEngineShadow, strategyEngineGo} {
				useEngineShadow(t, engineShadowQueueSize, engineShadowDeadline, true)
				t.Run("engine="+engine, func(t *testing.T) {
					strategies := []map[string]any{engineLiveStrategy("a", engine, nil)}
					if batched {
						strategies = append(strategies, engineLiveStrategy("b", engine, map[string]any{"capital": 500}))
					}
					x := newEngineLiveEnv(t, strategies...)
					for _, price := range []float64{100, 110, 117, 118, 134, 80} {
						x.seal(price)
						var batch *hlBatchCycleResults
						if batched {
							batch = x.prepass()
						}
						for _, sc := range x.cfg.Strategies {
							x.run(sc.ID, batch)
						}
					}
					results[engine] = x.evidence()
					orders := x.children.orders(t)
					if len(orders) < 4*len(strategies) {
						t.Fatalf("each strategy must open, close a part, close the rest and reverse, got %d orders\n%s\n%s", len(orders), strings.Join(orders, "\n"), x.log)
					}
					checks := engineChecks(x.children.started(t))
					wantChecks := map[string]int{"": 6, strategyEngineShadow: 6}[engine]
					if checks != wantChecks {
						t.Fatalf("got %d Python checks, want %d\n%s", checks, wantChecks, strings.Join(x.children.started(t), "\n"))
					}
					if x.contacts != 0 {
						t.Fatalf("the run contacted the venue information service %d times", x.contacts)
					}
					for _, sc := range x.cfg.Strategies {
						if engine != strategyEngineShadow {
							if v := strategyEngineShadows.view(sc.ID); v != nil {
								t.Fatalf("%s: engine %q must keep no comparison, got %+v", sc.ID, engine, v)
							}
							continue
						}
						v := x.settle(sc.ID, 6)
						if !v.Complete || v.Matched != 6 || v.Compared != 6 || v.Differing != 0 || v.InputMismatch != 0 || v.Coverage.PartialClose == 0 || v.Coverage.FullClose == 0 || v.Coverage.Flat == 0 || v.Coverage.KnownLot != 6 {
							t.Fatalf("%s: comparison %s", sc.ID, engineValueText(v))
						}
						if view := strategyEngineStatus.view(sc); view.Running != strategyEnginePython || view.GoChecks != 0 || view.Configured != strategyEngineShadow {
							t.Fatalf("%s: a shadow run must report Python as the running engine, got %+v", sc.ID, view)
						}
					}
				})
			}
			for _, engine := range []string{strategyEngineShadow, strategyEngineGo} {
				for name, want := range results[""] {
					if got := results[engine][name]; got != want {
						t.Errorf("%s: %s differs from the Python run\npython: %s\n%s: %s", engine, name, want, engine, got)
					}
				}
			}
			t.Logf("orders:\n%s", results[""]["orders"])
		})
	}
}

func (x *engineLiveEnv) hold(id, side string, quantity float64) {
	pos := latrITPosition(id, side, 2, 80)
	pos.Quantity, pos.InitialQuantity, pos.StopLossOID = quantity, quantity, 501
	x.venue.set("orders", []map[string]any{latrStopOrder(501, side, quantity, 80)})
	x.state.Strategies[id].Positions["BTC"] = pos
}

func (x *engineLiveEnv) editPython(t *testing.T, edit func(doc map[string]any)) {
	t.Helper()
	previous := runHyperliquidCheckWithStdinFn
	t.Cleanup(func() { runHyperliquidCheckWithStdinFn = previous })
	runHyperliquidCheckWithStdinFn = func(prio pythonChildPriority, script string, args []string, stdin []byte) (*HyperliquidResult, string, error) {
		result, stderr, err := previous(prio, script, args, stdin)
		if err != nil {
			return result, stderr, err
		}
		doc, err := decodeEngineDocument(result.raw.Stdout)
		if err != nil {
			t.Fatal(err)
		}
		edit(doc)
		raw, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		return runHyperliquidCheckStdout(raw, []byte(stderr), nil)
	}
}

func TestLiveEngineShadowRecordsEachCheckOnce(t *testing.T) {
	type pathCase struct {
		name   string
		before func(t *testing.T, x *engineLiveEnv)
		after  func(x *engineLiveEnv)
		checks int
	}
	dropSlot := func(t *testing.T, edit func(out *HyperliquidBatchResult) error) {
		previous := runHyperliquidBatchCheckFn
		t.Cleanup(func() { runHyperliquidBatchCheckFn = previous })
		runHyperliquidBatchCheckFn = func(prio pythonChildPriority, script string, args []string, stdin []byte) (*HyperliquidBatchResult, string, error) {
			out, stderr, err := previous(prio, script, args, stdin)
			if err == nil {
				err = edit(out)
			}
			return out, stderr, err
		}
	}
	for _, c := range []pathCase{
		{name: "accepted slot", checks: 1},
		{name: "changed input", checks: 3, after: func(x *engineLiveEnv) {
			for _, s := range x.state.Strategies {
				s.Positions["BTC"].Quantity *= 0.9
			}
		}},
		{name: "missing slot", checks: 2, before: func(t *testing.T, x *engineLiveEnv) {
			dropSlot(t, func(out *HyperliquidBatchResult) error { out.Results = out.Results[1:]; return nil })
		}},
		{name: "shared failure", checks: 3, before: func(t *testing.T, x *engineLiveEnv) {
			dropSlot(t, func(*HyperliquidBatchResult) error { return errors.New("forced batch failure") })
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			results := map[string]map[string]string{}
			for _, engine := range []string{strategyEnginePython, strategyEngineShadow} {
				t.Run(engine, func(t *testing.T) {
					useEngineShadow(t, engineShadowQueueSize, engineShadowDeadline, true)
					x := newEngineLiveEnv(t, engineLiveStrategy("a", engine, nil), engineLiveStrategy("b", engine, nil))
					x.hold("a", "long", 1)
					x.hold("b", "long", 2)
					x.seal(110)
					if c.before != nil {
						c.before(t, x)
					}
					batch := x.prepass()
					if c.after != nil {
						c.after(x)
					}
					for _, id := range []string{"a", "b"} {
						x.run(id, batch)
						if engine == strategyEngineShadow {
							if v := x.settle(id, 1); v.Matched != 1 || !v.Complete {
								t.Fatalf("%s: comparison %s\n%s", id, engineValueText(v), x.log)
							}
						}
					}
					if got := engineChecks(x.children.started(t)); got != c.checks {
						t.Fatalf("%d Python checks, want %d\n%s", got, c.checks, x.log)
					}
					results[engine] = x.evidence()
				})
			}
			for name, want := range results[strategyEnginePython] {
				if got := results[strategyEngineShadow][name]; got != want {
					t.Errorf("%s differs\npython: %s\nshadow: %s", name, want, got)
				}
			}
			if !strings.Contains(results[strategyEngineShadow]["orders"], "market_close_sized") {
				t.Errorf("the case sent no close: %v", results[strategyEngineShadow]["orders"])
			}
		})
	}
}

func TestLiveEngineShadowReportsOneChangedField(t *testing.T) {
	timed := map[string]any{"closed_bar_decisions": true}
	for _, c := range []struct {
		name     string
		quantity float64
		extra    map[string]any
		field    string
		edit     func(doc map[string]any)
	}{
		{"one millisecond", 1, timed, "closed_bar_decision.cutoff_ms", func(doc map[string]any) {
			block := doc["closed_bar_decision"].(map[string]any)
			n, _ := block["cutoff_ms"].(json.Number).Int64()
			block["cutoff_ms"] = n + 1
		}},
		{"gate detail", 0.0002, nil, "close_gate_detail.floored_qty", func(doc map[string]any) { doc["close_gate_detail"].(map[string]any)["floored_qty"] = 0.00011 }},
		{"label", 1, map[string]any{"open_strategy": map[string]any{"name": "ease_of_movement_breakout"}, "allow_no_edge": true}, "indicator_labels.eom_reason", func(doc map[string]any) {
			doc["indicator_labels"].(map[string]any)["eom_reason"] = "changed"
		}},
		{"future field", 1, nil, "added_later", func(doc map[string]any) { doc["added_later"] = "x" }},
	} {
		t.Run(c.name, func(t *testing.T) {
			useEngineShadow(t, engineShadowQueueSize, engineShadowDeadline, true)
			x := newEngineLiveEnv(t, engineLiveStrategy("a", strategyEngineShadow, c.extra))
			x.hold("a", "long", c.quantity)
			x.seal(110)
			x.run("a", nil)
			if v := x.settle("a", 1); v.Matched != 1 {
				t.Fatalf("the unchanged check must match, got %s\n%s", engineValueText(v.LastDifference), x.log)
			}
			fields := 0
			x.editPython(t, func(doc map[string]any) { fields++; c.edit(doc) })
			x.hold("a", "long", c.quantity)
			x.run("a", nil)
			v := x.settle("a", 2)
			if fields != 1 || v.Differing != 1 || v.LastDifference == nil || v.LastDifference.Field != c.field {
				t.Fatalf("want one difference at %s, got %s", c.field, engineValueText(v))
			}
		})
	}
	t.Run("missing evidence", func(t *testing.T) {
		useEngineShadow(t, engineShadowQueueSize, engineShadowDeadline, true)
		x := newEngineLiveEnv(t, engineLiveStrategy("a", strategyEngineShadow, nil))
		x.hold("a", "long", 1)
		x.seal(110)
		x.editPython(t, func(doc map[string]any) { delete(doc, "close_gate_input") })
		x.run("a", nil)
		if v := x.settle("a", 1); v.Compared != 0 || v.NotCompared[engineOutcomeNoEvidence] != 1 || v.Complete {
			t.Fatalf("a result with no lot evidence is not a comparison, got %s", engineValueText(v))
		}
	})
}

func useEngineRun(t *testing.T, run func(e *engineCheck) (*HyperliquidResult, error)) {
	t.Helper()
	previous := runEngineCheckFn
	runEngineCheckFn = run
	t.Cleanup(func() { runEngineCheckFn = previous })
}

func TestLiveEngineShadowFaultsLeavePythonInCharge(t *testing.T) {
	scenario := func(t *testing.T, engine string) (*engineLiveEnv, map[string]string) {
		x := newEngineLiveEnv(t, engineLiveStrategy("a", engine, nil))
		x.hold("a", "long", 1)
		x.seal(110)
		started := time.Now()
		x.run("a", nil)
		if took := time.Since(started); took > 15*time.Second {
			t.Fatalf("the check waited %s for the comparison", took)
		}
		return x, x.evidence()
	}
	useEngineShadow(t, engineShadowQueueSize, engineShadowDeadline, true)
	_, want := scenario(t, strategyEnginePython)
	same := func(t *testing.T, got map[string]string) {
		t.Helper()
		for name := range want {
			if got[name] != want[name] {
				t.Errorf("%s differs\npython: %s\nshadow: %s", name, want[name], got[name])
			}
		}
		if !strings.Contains(got["orders"], "market_close_sized") {
			t.Errorf("the Python decision sent no close: %q", got["orders"])
		}
	}
	for name, run := range map[string]func(*engineCheck) (*HyperliquidResult, error){
		"error": func(*engineCheck) (*HyperliquidResult, error) { return nil, errors.New("forced failure") },
		"panic": func(*engineCheck) (*HyperliquidResult, error) { panic("forced failure") },
	} {
		t.Run(name, func(t *testing.T) {
			useEngineRun(t, run)
			useEngineShadow(t, engineShadowQueueSize, engineShadowDeadline, true)
			x, got := scenario(t, strategyEngineShadow)
			v := x.settle("a", 1)
			if v.GoErrors != 1 || v.Differing != 1 || v.Matched != 0 || v.LastDifference.Field != "error" || !strings.Contains(v.LastDifference.Go, "forced failure") {
				t.Fatalf("comparison %s", engineValueText(v))
			}
			same(t, got)
		})
	}
	t.Run("slow comparison and a new session", func(t *testing.T) {
		release, entered := make(chan struct{}), make(chan struct{}, 8)
		run := runEngineCheckFn
		useEngineRun(t, func(e *engineCheck) (*HyperliquidResult, error) {
			entered <- struct{}{}
			<-release
			return run(e)
		})
		shadow := useEngineShadow(t, 1, 700*time.Millisecond, true)
		x, got := scenario(t, strategyEngineShadow)
		same(t, got)
		<-entered
		if v := x.settle("a", 1); v.NotCompared[engineOutcomeTimedOut] != 1 || v.Compared != 0 || v.Complete {
			t.Fatalf("a stuck comparison must time out, got %s", engineValueText(v))
		}
		x.hold("a", "long", 1)
		x.run("a", nil)
		x.hold("a", "long", 1)
		x.run("a", nil)
		if v := x.settle("a", 3); v.NotCompared[engineOutcomeSaturated] != 1 || v.NotCompared[engineOutcomeTimedOut] != 2 {
			t.Fatalf("a full queue must be reported, got %s", engineValueText(v))
		}
		changed, err := latrITLoad(x.dir, t, engineLiveStrategy("a", strategyEngineShadow, map[string]any{"close_strategy": map[string]any{"name": "tiered_tp_pct"}}))
		if err != nil {
			t.Fatal(err)
		}
		shadow.sync(x.cfg)
		if v := shadow.view("a"); v.Session != 1 || v.Checks != 3 {
			t.Fatalf("an unchanged reload must keep the session, got %s", engineValueText(v))
		}
		shadow.sync(changed)
		close(release)
		x.run("a", nil)
		if v := x.settle("a", 1); v.Session != 2 || v.Compared != 1 || len(v.NotCompared) != 0 {
			t.Fatalf("late work must not change the new session, got %s", engineValueText(v))
		}
	})
	t.Run("crash and script error of Python", func(t *testing.T) {
		useEngineShadow(t, engineShadowQueueSize, engineShadowDeadline, true)
		x := newEngineLiveEnv(t, engineLiveStrategy("a", strategyEngineShadow, nil))
		previous := runHyperliquidCheckWithStdinFn
		t.Cleanup(func() { runHyperliquidCheckWithStdinFn = previous })
		runHyperliquidCheckWithStdinFn = func(pythonChildPriority, string, []string, []byte) (*HyperliquidResult, string, error) {
			return nil, "", errors.New("forced crash")
		}
		x.run("a", nil)
		if v := x.settle("a", 1); v.NotCompared[engineOutcomePythonFailed] != 1 || v.Compared != 0 {
			t.Fatalf("a crash gives no comparison, got %s", engineValueText(v))
		}
		runHyperliquidCheckWithStdinFn = func(pythonChildPriority, string, []string, []byte) (*HyperliquidResult, string, error) {
			return &HyperliquidResult{Error: "forced script error"}, "", nil
		}
		x.run("a", nil)
		if v := x.settle("a", 2); v.Differing != 1 || v.LastDifference.Field != "error" {
			t.Fatalf("Python fails and Go decides, so the engines differ, got %s", engineValueText(v))
		}
	})
	t.Run("degraded and unsupported", func(t *testing.T) {
		useEngineShadow(t, engineShadowQueueSize, engineShadowDeadline, true)
		x := newEngineLiveEnv(t, engineLiveStrategy("a", strategyEngineShadow, nil))
		entry := x.feed.Snapshot.keys[feedKeyFor("BTC", "1h")]
		entry.Readiness.Ready, entry.Readiness.Status = false, feedStatusFailed
		x.run("a", nil)
		if v := x.settle("a", 1); v.NotCompared[engineOutcomeDegraded] != 1 {
			t.Fatalf("degraded: %s", engineValueText(v))
		}
		x.feed = nil
		runHyperliquidCheckFn = func(pythonChildPriority, string, []string) (*HyperliquidResult, string, error) {
			return nil, "", errors.New("no candles in this test")
		}
		t.Cleanup(func() { runHyperliquidCheckFn = RunHyperliquidCheck })
		x.run("a", nil)
		if v := x.settle("a", 2); v.NotCompared[engineOutcomeUnsupported] != 1 || v.Compared != 0 {
			t.Fatalf("unsupported: %s", engineValueText(v))
		}
	})
	t.Run("manual close", func(t *testing.T) {
		manual := func(engine string) map[string]any {
			return latrITStrategy("a", "live", map[string]any{"strategy_engine": engine, "type": "manual", "symbol": "BTC", "timeframe": "1h", "args": []any{"hold", "BTC", "1h", "--mode=live"},
				"close_strategy": engineLiveStrategy("a", engine, nil)["close_strategy"], "stop_loss_atr_mult": 2})
		}
		var decided []string
		for _, engine := range []string{strategyEnginePython, strategyEngineShadow, strategyEngineGo} {
			useEngineShadow(t, engineShadowQueueSize, engineShadowDeadline, true)
			x := newEngineLiveEnv(t, manual(engine))
			x.hold("a", "long", 1)
			x.seal(110)
			result, fraction, price, ok, _ := runManualCloseEval(x.sc(t, "a"), x.state.Strategies["a"], x.cfg, x.notifier(), x.logger("a"), x.feed)
			if !ok || fraction != 0.5 {
				t.Fatalf("%s: ok=%t fraction=%g\n%s", engine, ok, fraction, x.log)
			}
			decided = append(decided, fmt.Sprint(result.Signal, result.CloseStrategy, result.OpenAction, fraction, price))
			if engine == strategyEngineShadow {
				if v := x.settle("a", 1); v.Matched != 1 || v.Coverage.PartialClose != 1 {
					t.Fatalf("comparison %s", engineValueText(v))
				}
			}
		}
		if decided[0] != decided[1] || decided[0] != decided[2] {
			t.Fatalf("the engines give different manual closes: %v", decided)
		}
	})
}

func TestLiveEngineLotReadingsNeverDelayACheck(t *testing.T) {
	const good = `{"name":"BTC","szDecimals":5}`
	live := func(t *testing.T, engine string) (*engineLiveEnv, *hlMetaServer, *hlLotTestClock) {
		useEngineShadow(t, engineShadowQueueSize, engineShadowDeadline, true)
		x := newEngineLiveEnv(t, engineLiveStrategy("a", engine, nil))
		srv := newHLMetaServer(t, hlMetaBody(good))
		useHLInfoURLs(t, srv.srv.URL, x.refused.URL)
		cache, clock, _ := newHLLotTestCache(t, withFeedLedger(context.Background(), newFeedRequestLedger(nil, false, nil)))
		hlLotMetadata = cache
		return x, srv, clock
	}
	check := func(t *testing.T, x *engineLiveEnv) *HyperliquidResult {
		t.Helper()
		x.hold("a", "long", 0.0001)
		x.seal(110)
		pos, _ := readHLPerpsPosition(x.sc(t, "a"), x.state.Strategies["a"], "BTC", nil)
		sc := x.sc(t, "a")
		started := time.Now()
		result, _, _, ok := runHyperliquidCheck(&sc, x.prices, pos.Ctx, nil, ATRMethodSimple, x.notifier(), x.logger("a"), nil, x.feed)
		if !ok {
			t.Fatalf("the check failed\n%s", x.log)
		}
		if took := time.Since(started); sc.StrategyEngine == strategyEngineGo && took > 2*time.Second {
			t.Fatalf("the check took %s", took)
		}
		return result
	}
	refresh := func(t *testing.T, x *engineLiveEnv, srv *hlMetaServer, want int64) {
		t.Helper()
		refreshStrategyEngineLots(x.cfg)
		limit := time.Now().Add(5 * time.Second)
		for {
			hlLotMetadata.mu.Lock()
			busy := len(hlLotMetadata.inflight)
			hlLotMetadata.mu.Unlock()
			if busy == 0 && srv.requests.Load() == want {
				return
			}
			if time.Now().After(limit) {
				t.Fatalf("%d metadata requests, want %d", srv.requests.Load(), want)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	unknown := func(t *testing.T, x *engineLiveEnv, reason string) {
		t.Helper()
		if r := check(t, x); r.CloseGate != "" || r.CloseFraction != 0.5 || r.CloseGateInput == nil || r.CloseGateInput.LotDecimals != nil {
			t.Fatalf("an unknown lot size must skip the gate, got %s", engineValueText(r.StrategyDecisionFields))
		}
		if !strings.Contains(x.log.String(), reason) {
			t.Fatalf("the log does not name %q\n%s", reason, x.log)
		}
	}
	gated := func(t *testing.T, x *engineLiveEnv) {
		t.Helper()
		if r := check(t, x); r.CloseGate != venueCloseGateBelowMinimum || r.CloseFraction != 0 || r.CloseGateDetail == nil || r.CloseGateDetail.LotDecimals != 5 {
			t.Fatalf("a known lot size must gate the close, got %s\n%s", engineValueText(r.StrategyDecisionFields), x.log)
		}
	}
	t.Run("cold, delayed, known and expired", func(t *testing.T) {
		x, srv, clock := live(t, strategyEngineGo)
		srv.gate, srv.entered = make(chan struct{}), make(chan struct{}, 4)
		refreshStrategyEngineLots(x.cfg)
		<-srv.entered
		refreshStrategyEngineLots(x.cfg)
		unknown(t, x, "no venue metadata fetched yet")
		unknown(t, x, "no venue metadata fetched yet")
		if n := strings.Count(x.log.String(), "is unknown ("); n != 1 {
			t.Fatalf("the reason must be logged once, got %d", n)
		}
		close(srv.gate)
		srv.mu.Lock()
		srv.gate, srv.entered = nil, nil
		srv.mu.Unlock()
		refresh(t, x, srv, 1)
		gated(t, x)
		clock.Advance(hlLotMetadataExpiry + time.Minute)
		srv.set(http.StatusTooManyRequests, "slow down")
		refresh(t, x, srv, 2)
		unknown(t, x, "venue metadata expired")
		refresh(t, x, srv, 2)
		srv.set(http.StatusOK, hlMetaBody(good))
		clock.Advance(hlLotMetadataRetryMax)
		if ledger := feedLedgerFrom(hlLotMetadata.baseCtx); ledger == nil {
			t.Fatal("the cache must send through the request ledger")
		}
	})
	t.Run("absent, invalid and another endpoint", func(t *testing.T) {
		for body, reason := range map[string]string{`{"name":"ETH","szDecimals":4}`: "coin absent", `{"name":"BTC","szDecimals":4.5}`: "is unknown ("} {
			x, srv, _ := live(t, strategyEngineGo)
			srv.set(http.StatusOK, hlMetaBody(body))
			refresh(t, x, srv, 1)
			unknown(t, x, reason)
		}
		x, srv, _ := live(t, strategyEngineGo)
		refresh(t, x, srv, 1)
		gated(t, x)
		t.Setenv("HYPERLIQUID_TESTNET", "1")
		unknown(t, x, "no venue metadata fetched yet")
	})
	t.Run("one reading for a cycle", func(t *testing.T) {
		x, srv, _ := live(t, strategyEngineGo)
		x.seal(110)
		before := x.feed.lotReading("BTC")
		refresh(t, x, srv, 1)
		if after := x.feed.lotReading("BTC"); before.Known || after != before {
			t.Fatalf("the reading changed inside one cycle: %+v, %+v", before, after)
		}
	})
	t.Run("refused by the local budget", func(t *testing.T) {
		x, srv, clock := live(t, strategyEngineGo)
		hlLotMetadata.baseCtx = newHLLotMetadataCache(nil).baseCtx
		srv.set(http.StatusOK, "not json")
		for i := range hlLotMetadataLedgerPerMinute + 1 {
			refresh(t, x, srv, int64(min(i+1, hlLotMetadataLedgerPerMinute)))
			clock.Advance(hlLotMetadataRetryMax)
		}
		if reason := hlLotMetadata.lastErr[srv.srv.URL]; !strings.Contains(reason, errFeedBudgetExhausted.Error()) {
			t.Fatalf("last error %q", reason)
		}
		unknown(t, x, errFeedBudgetExhausted.Error())
	})
	t.Run("shadow sends no request and reports a mismatch", func(t *testing.T) {
		x, srv, _ := live(t, strategyEngineShadow)
		refreshStrategyEngineLots(x.cfg)
		if r := check(t, x); r.CloseGate != venueCloseGateBelowMinimum {
			t.Fatalf("Python must gate with its own file, got %s", engineValueText(r.StrategyDecisionFields))
		}
		v := x.settle("a", 1)
		if v.InputMismatch != 1 || v.Matched != 0 || v.Differing != 0 || v.Compared != 1 || !v.LastInputMismatch.DecisionChanges || v.LastInputMismatch.Field != "lot_decimals" {
			t.Fatalf("known against unknown is an input mismatch, got %s", engineValueText(v))
		}
		hlLotMetadata.Ensure("BTC")
		x.children.setLots(t, map[string]int{"BTC": 6})
		check(t, x)
		if v = x.settle("a", 2); v.InputMismatch != 2 || v.Matched != 0 || v.LastInputMismatch.DecisionChanges != true {
			t.Fatalf("6 against 5 decimals is an input mismatch, got %s", engineValueText(v))
		}
		x.children.setLots(t, map[string]int{"BTC": 5})
		check(t, x)
		if v = x.settle("a", 3); v.Matched != 1 {
			t.Fatalf("equal lot sizes must match, got %s", engineValueText(v))
		}
		if n := srv.requests.Load(); n != 1 {
			t.Fatalf("shadow caused %d metadata requests beside the one of this test", n-1)
		}
	})
}

func TestLiveEngineLotReadingOutlivesALongCheckInterval(t *testing.T) {
	const day = 86400
	start := func(t *testing.T, interval int, stop string, value float64) (*engineLiveEnv, *hlMetaServer, *hlLotTestClock) {
		useEngineShadow(t, engineShadowQueueSize, engineShadowDeadline, true)
		x := newEngineLiveEnv(t, engineLiveStrategy("a", strategyEngineGo, map[string]any{"interval_seconds": interval, "stop_loss_pct": nil, stop: value}))
		srv := newHLMetaServer(t, hlMetaBody(`{"name":"BTC","szDecimals":5}`))
		useHLInfoURLs(t, srv.srv.URL, x.refused.URL)
		cache, clock, _ := newHLLotTestCache(t, withFeedLedger(context.Background(), newFeedRequestLedger(nil, false, nil)))
		hlLotMetadata = cache
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			keepStrategyEngineLots(ctx, cache, time.Millisecond)
		}()
		t.Cleanup(func() {
			cancel()
			<-done
			strategyEngineLotsNeeded.Store(false)
		})
		refreshStrategyEngineLots(x.cfg)
		return x, srv, clock
	}
	await := func(t *testing.T, srv *hlMetaServer, want int64) {
		t.Helper()
		for limit := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
			hlLotMetadata.mu.Lock()
			busy := len(hlLotMetadata.inflight)
			hlLotMetadata.mu.Unlock()
			if busy == 0 && srv.requests.Load() == want {
				return
			}
			if time.Now().After(limit) {
				t.Fatalf("%d metadata requests, want %d", srv.requests.Load(), want)
			}
		}
	}
	for _, c := range []struct {
		stop  string
		value float64
		child string
	}{{"trailing_stop_pct", 3, "--update-stop-loss"}, {"stop_loss_atr_mult", 2, "--sync-protection"}} {
		t.Run("the second daily check keeps the minimum rule and "+c.stop, func(t *testing.T) {
			x, srv, clock := start(t, day, c.stop, c.value)
			await(t, srv, 1)
			x.seal(100)
			x.run("a", nil)
			refreshStrategyEngineLots(x.cfg)
			x.hold("a", "long", 0.1)
			for hour := range int64(day / 3600) {
				clock.Advance(time.Hour)
				await(t, srv, hour+2)
			}
			orders, started := len(x.children.orders(t)), len(x.children.started(t))
			x.seal(110)
			x.run("a", nil)
			if got := x.children.orders(t); len(got) != orders {
				t.Fatalf("a close below the minimum reached the venue: %v\n%s", got[orders:], x.log)
			}
			if !strings.Contains(x.log.String(), "partial close rewritten to noop ("+venueCloseGateBelowMinimum+")") {
				t.Fatalf("the log names no refused close\n%s", x.log)
			}
			if v := strategyEngineStatus.view(x.sc(t, "a")); v.GoChecks != 2 || v.GoErrors != 0 {
				t.Fatalf("both checks must succeed in Go, got %+v\n%s", v, x.log)
			}
			children := strings.Join(x.children.started(t)[started:], "\n")
			if !strings.Contains(children, c.child) {
				t.Fatalf("no %s ran\n%s\n%s", c.child, children, x.log)
			}
			if pos := x.state.Strategies["a"].Positions["BTC"]; pos.Quantity != 0.1 || c.child == "--update-stop-loss" && pos.StopLossTriggerPx <= 80 {
				t.Fatalf("quantity %g, stop trigger %g\n%s", pos.Quantity, pos.StopLossTriggerPx, x.log)
			}
			t.Logf("%s\n%s", x.log, children)
		})
	}
	t.Run("a failed refresh recovers before a check in four hours", func(t *testing.T) {
		x, srv, clock := start(t, 4*3600, "trailing_stop_pct", 3)
		await(t, srv, 1)
		srv.set(http.StatusInternalServerError, "down")
		clock.Advance(hlLotMetadataRefreshAfter)
		await(t, srv, 2)
		srv.set(http.StatusOK, hlMetaBody(`{"name":"BTC","szDecimals":5}`))
		clock.Advance(hlLotMetadataRetryInitial)
		await(t, srv, 3)
		clock.Advance(3*time.Hour - hlLotMetadataRetryInitial)
		x.seal(110)
		if lot := x.feed.lotReading("BTC"); !lot.Known || lot.SzDecimals != 5 {
			t.Fatalf("the reading after the recovery is %+v", lot)
		}
	})
	for _, engine := range []string{strategyEnginePython, strategyEngineShadow} {
		t.Run("a reload from go to "+engine+" stops the requests", func(t *testing.T) {
			x, srv, clock := start(t, day, "trailing_stop_pct", 3)
			await(t, srv, 1)
			clock.Advance(hlLotMetadataRefreshAfter)
			await(t, srv, 2)
			next := *x.cfg
			next.Strategies = append([]StrategyConfig(nil), x.cfg.Strategies...)
			next.Strategies[0].StrategyEngine = engine
			if _, err := applyHotReloadConfig(x.cfg, &next, x.state, nil, nil); err != nil {
				t.Fatal(err)
			}
			refreshStrategyEngineLots(x.cfg)
			for range 5 {
				clock.Advance(hlLotMetadataExpiry)
				time.Sleep(20 * time.Millisecond)
			}
			if n := srv.requests.Load(); n != 2 {
				t.Fatalf("%d metadata requests after the reload", n-2)
			}
		})
	}
}

func TestLiveEngineRegimeProfilesChooseTheEngine(t *testing.T) {
	const day = 86400
	short := map[string]any{"slow_period": 15}
	sets := func(first, second any) map[string]any {
		return map[string]any{"first": map[string]any{"fast_period": first}, "second": map[string]any{"fast_period": second}}
	}
	profiled := func(id, engine string, base, params map[string]any) map[string]any {
		return engineLiveStrategy(id, engine, map[string]any{"args": []any{"sma_crossover", "BTC", "1h", "--mode=live"}, "allow_no_edge": true, "interval_seconds": day,
			"stop_loss_pct": nil, "stop_loss_atr_mult": 2, "open_strategy": map[string]any{"name": "sma_crossover", "params": base},
			"regime_profile_allocation": map[string]any{"window": "medium", "profiles": map[string]any{"trending_up": "first", "trending_down": "first", "ranging": "first"},
				"param_sets": params, "confirm_bars": 12, "initial_profile": "first"}})
	}
	start := func(t *testing.T, strategies ...map[string]any) (*engineLiveEnv, *hlMetaServer, *hlLotTestClock) {
		t.Helper()
		useEngineShadow(t, engineShadowQueueSize, engineShadowDeadline, true)
		plain := make([]map[string]any, len(strategies))
		for i, sc := range strategies {
			plain[i] = engineLiveStrategy(sc["id"].(string), "", nil)
		}
		x := newEngineLiveEnv(t, plain...)
		doc := map[string]any{}
		if err := json.Unmarshal(latrITConfigBytes(t, x.dir, strategies...), &doc); err != nil {
			t.Fatal(err)
		}
		doc["regime"] = map[string]any{"enabled": true, "timeframe": "1h", "windows": map[string]any{"medium": map[string]any{"classifier": "adx", "period": 14}}}
		blob, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(x.dir, "profiles.json")
		if err := os.WriteFile(path, blob, 0o600); err != nil {
			t.Fatal(err)
		}
		if x.cfg, err = LoadConfigReadOnly(path); err != nil {
			t.Fatal(err)
		}
		strategyEngineShadows.sync(x.cfg)
		srv := newHLMetaServer(t, hlMetaBody(`{"name":"BTC","szDecimals":5}`))
		useHLInfoURLs(t, srv.srv.URL, x.refused.URL)
		cache, clock, _ := newHLLotTestCache(t, withFeedLedger(context.Background(), newFeedRequestLedger(nil, false, nil)))
		hlLotMetadata = cache
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			keepStrategyEngineLots(ctx, cache, time.Millisecond)
		}()
		t.Cleanup(func() {
			cancel()
			<-done
			strategyEngineLotsNeeded.Store(false)
			globalRegimeStore.resetForCycle(time.Now())
		})
		refreshStrategyEngineLots(x.cfg)
		return x, srv, clock
	}
	await := func(t *testing.T, srv *hlMetaServer, want int64) {
		t.Helper()
		for limit := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
			hlLotMetadata.mu.Lock()
			busy := len(hlLotMetadata.inflight)
			hlLotMetadata.mu.Unlock()
			if busy == 0 && srv.requests.Load() == want {
				return
			}
			if time.Now().After(limit) {
				t.Fatalf("%d metadata requests, want %d", srv.requests.Load(), want)
			}
		}
	}
	cycle := func(t *testing.T, x *engineLiveEnv, price float64) {
		t.Helper()
		x.seal(price)
		globalRegimeStore.resetForCycle(time.Now())
		populateRegimeStore(globalRegimeStore, x.cfg.Strategies, x.cfg.Regime, x.notifier(), x.feed)
		batch := x.prepass()
		for _, sc := range x.cfg.Strategies {
			x.run(sc.ID, batch)
		}
	}
	activate := func(x *engineLiveEnv, id, profile string) {
		x.state.Strategies[id].RegimeProfile = &RegimeProfileState{ActiveProfile: profile}
	}
	inspect := func(t *testing.T, x *engineLiveEnv, id, line, effective string) {
		t.Helper()
		out := map[string]interface{}{}
		strategyEngineInspectJSON(x.sc(t, id), x.cfg, out)
		if got := formatStrategyEngineInspect(x.sc(t, id), x.cfg); !strings.Contains(got, line) || out["strategy_engine_effective"] != effective {
			t.Errorf("inspect gives %q and %v, want %q and %s", got, out, line, effective)
		}
	}
	ran := func(t *testing.T, x *engineLiveEnv, id, engine string) {
		t.Helper()
		if v := strategyEngineStatus.view(x.sc(t, id)); v == nil || v.Running != engine || v.GoErrors != 0 {
			t.Errorf("%s: the check ran on %s, want %s\n%s", id, engineValueText(v), engine, x.log)
		}
	}
	for _, c := range []struct {
		name      string
		base      map[string]any
		sets      map[string]any
		line      string
		effective string
	}{
		{"refused base and two accepted sets", short, sets(5, 8), "go (per-strategy)", strategyEngineGo},
		{"accepted base, one accepted and one refused set", map[string]any{}, sets(5, 90), "go (per-strategy); regime profile first: the check runs Go; regime profile second: the check runs Python: open strategy sma_crossover", strategyEngineMixed},
		{"refused base, one accepted and one refused set", short, sets(5, 90), "regime profile second: the check runs Python: open strategy sma_crossover", strategyEngineMixed},
	} {
		t.Run(c.name, func(t *testing.T) {
			x, srv, clock := start(t, profiled("a", strategyEngineGo, c.base, c.sets))
			await(t, srv, 1)
			inspect(t, x, "a", c.line, c.effective)
			cycle(t, x, 100)
			refreshStrategyEngineLots(x.cfg)
			x.hold("a", "long", 0.1)
			for hour := range int64(day / 3600) {
				clock.Advance(time.Hour)
				await(t, srv, hour+2)
			}
			orders, started := len(x.children.orders(t)), len(x.children.started(t))
			cycle(t, x, 110)
			ran(t, x, "a", strategyEngineGo)
			if got := x.children.orders(t); len(got) != orders {
				t.Fatalf("a close below the minimum reached the venue: %v\n%s", got[orders:], x.log)
			}
			if !strings.Contains(x.log.String(), "partial close rewritten to noop ("+venueCloseGateBelowMinimum+")") {
				t.Fatalf("the log names no refused close\n%s", x.log)
			}
			children := x.children.started(t)[started:]
			if n := engineChecks(children); n != 0 || !strings.Contains(strings.Join(children, "\n"), "--sync-protection") {
				t.Fatalf("%d Python checks started, want none and one protection sync\n%s\n%s", n, strings.Join(children, "\n"), x.log)
			}
			t.Logf("%s\n%s", x.log, strings.Join(children, "\n"))
		})
	}
	for _, engine := range []string{strategyEnginePython, strategyEngineShadow} {
		t.Run("a reload from go to "+engine+" stops the requests", func(t *testing.T) {
			x, srv, clock := start(t, profiled("a", strategyEngineGo, short, sets(5, 8)))
			await(t, srv, 1)
			clock.Advance(hlLotMetadataRefreshAfter)
			await(t, srv, 2)
			next := *x.cfg
			next.Strategies = append([]StrategyConfig(nil), x.cfg.Strategies...)
			next.Strategies[0].StrategyEngine = engine
			changes, err := applyHotReloadConfig(x.cfg, &next, x.state, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			refreshStrategyEngineLots(x.cfg)
			for range 5 {
				clock.Advance(hlLotMetadataExpiry)
				time.Sleep(20 * time.Millisecond)
			}
			if n := srv.requests.Load(); n != 2 {
				t.Fatalf("%d metadata requests after the reload", n-2)
			}
			next.Strategies = append([]StrategyConfig(nil), x.cfg.Strategies...)
			next.Strategies[0].StrategyEngine = strategyEngineGo
			back, err := applyHotReloadConfig(x.cfg, &next, x.state, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			refreshStrategyEngineLots(x.cfg)
			await(t, srv, 3)
			want := map[string]string{strategyEnginePython: "python decides, comparison off)", strategyEngineShadow: "python decides, comparison on)"}[engine]
			if first, last := strings.Join(changes, "\n"), strings.Join(back, "\n"); !strings.Contains(first, want) || !strings.Contains(last, "go decides, comparison off)") {
				t.Fatalf("the reload lines are %q and %q", first, last)
			}
		})
	}
	t.Run("a batch leaves out the members that decide in Go", func(t *testing.T) {
		x, _, _ := start(t, profiled("a", strategyEngineGo, short, sets(5, 8)), profiled("b", strategyEngineGo, short, sets(8, 5)))
		cycle(t, x, 100)
		for _, id := range []string{"a", "b"} {
			ran(t, x, id, strategyEngineGo)
		}
		if n := engineChecks(x.children.started(t)); n != 0 {
			t.Fatalf("%d Python checks started for two strategies that decide in Go\n%s", n, strings.Join(x.children.started(t), "\n"))
		}
	})
	t.Run("shadow compares each profile that Go accepts", func(t *testing.T) {
		x, srv, _ := start(t, profiled("a", strategyEngineShadow, short, sets(5, 8)), profiled("b", strategyEngineShadow, short, sets(90, 8)))
		inspect(t, x, "a", "shadow (per-strategy); the check runs Python; the Go comparison is on", strategyEnginePython)
		inspect(t, x, "b", "regime profile first: the check runs Python; no comparison runs: open strategy sma_crossover", strategyEnginePython)
		activate(x, "b", "second")
		cycle(t, x, 100)
		for _, id := range []string{"a", "b"} {
			v := x.settle(id, 1)
			for limit := time.Now().Add(10 * time.Second); v.Regime.Pending > 0 && time.Now().Before(limit); v = strategyEngineShadows.view(id) {
				time.Sleep(10 * time.Millisecond)
			}
			if v.Status != engineSessionCollecting || v.Matched != 1 || v.Regime.Matched != 1 || (id == "b") != strings.Contains(v.Reason, "regime profile first: ") {
				t.Errorf("%s: %s\n%s", id, engineValueText(v), x.log)
			}
			ran(t, x, id, strategyEnginePython)
		}
		if n := srv.requests.Load(); n != 0 {
			t.Errorf("shadow sent %d metadata requests", n)
		}
	})
}

func TestLiveEngineDecidingFailure(t *testing.T) {
	results := map[string]map[string]string{}
	for _, engine := range []string{strategyEnginePython, strategyEngineGo} {
		useEngineShadow(t, engineShadowQueueSize, engineShadowDeadline, true)
		x := newEngineLiveEnv(t, engineLiveStrategy("a", engine, map[string]any{"stop_loss_pct": nil, "trailing_stop_pct": 3}))
		x.hold("a", "long", 1)
		x.seal(110)
		if engine == strategyEngineGo {
			useEngineRun(t, func(*engineCheck) (*HyperliquidResult, error) { panic("forced failure") })
		} else {
			previous := runHyperliquidCheckWithStdinFn
			t.Cleanup(func() { runHyperliquidCheckWithStdinFn = previous })
			runHyperliquidCheckWithStdinFn = func(pythonChildPriority, string, []string, []byte) (*HyperliquidResult, string, error) {
				return &HyperliquidResult{Error: "strategy engine: strategy engine panic: forced failure"}, "", nil
			}
		}
		for range scriptFailureAlertThreshold + 1 {
			x.run("a", nil)
		}
		results[engine] = x.evidence()
		if orders := x.children.orders(t); len(orders) != 0 {
			t.Fatalf("%s: a failed check sent %v", engine, orders)
		}
		if n := engineChecks(x.children.started(t)); n != 0 {
			t.Fatalf("%s: %d Python checks started", engine, n)
		}
		if n := strings.Count(results[engine]["alerts"], "SIGNAL SCRIPT FAILING"); n == 0 || strings.Contains(results[engine]["alerts"], "goroutine") {
			t.Fatalf("%s: the owner needs one alert with no stack, got %s", engine, results[engine]["alerts"])
		}
		if x.state.Strategies["a"].Positions["BTC"].Quantity != 1 {
			t.Fatalf("%s: the position changed", engine)
		}
		if engine == strategyEngineGo {
			if view := strategyEngineStatus.view(x.sc(t, "a")); view.GoErrors != scriptFailureAlertThreshold+1 {
				t.Fatalf("status %+v", view)
			}
			useEngineRun(t, func(*engineCheck) (*HyperliquidResult, error) {
				t.Error("a degraded feed or a quote owner reached the engine")
				return nil, errors.New("unreachable")
			})
			entry := x.feed.Snapshot.keys[feedKeyFor("BTC", "1h")]
			entry.Readiness.Ready, entry.Readiness.Status = false, feedStatusFailed
			x.run("a", nil)
			if !strings.Contains(x.log.String(), "this evaluation is degraded") {
				t.Fatalf("no degraded branch\n%s", x.log)
			}
			x.seal(110)
			x.state.Strategies["a"].Quote = &quoteOwnerState{}
			x.run("a", nil)
			if !strings.Contains(x.log.String(), "quote-owned strategy a") || len(x.children.orders(t)) != 0 {
				t.Fatalf("a quote owner must not be dispatched\n%s", x.log)
			}
		}
	}
	for name, want := range results[strategyEnginePython] {
		if got := results[strategyEngineGo][name]; got != want {
			t.Errorf("%s differs\npython: %s\ngo: %s", name, want, got)
		}
	}
}

func TestLiveEngineRegimeBundlesFollowTheReaders(t *testing.T) {
	regime := map[string]any{"enabled": true, "timeframe": "1h", "windows": map[string]any{"short": map[string]any{"classifier": "adx", "period": 14}, "medium": map[string]any{"classifier": "composite", "period": 30}}}
	run := func(t *testing.T, prepare func(x *engineLiveEnv), strategies ...map[string]any) *engineLiveEnv {
		t.Helper()
		useEngineShadow(t, engineShadowQueueSize, engineShadowDeadline, true)
		x := newEngineLiveEnv(t, strategies...)
		doc := map[string]any{}
		if err := json.Unmarshal(latrITConfigBytes(t, x.dir, strategies...), &doc); err != nil {
			t.Fatal(err)
		}
		doc["regime"] = regime
		blob, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(x.dir, "regime.json")
		if err := os.WriteFile(path, blob, 0o600); err != nil {
			t.Fatal(err)
		}
		if x.cfg, err = LoadConfigReadOnly(path); err != nil {
			t.Fatal(err)
		}
		strategyEngineShadows.sync(x.cfg)
		x.seal(110)
		if prepare != nil {
			prepare(x)
		}
		globalRegimeStore.resetForCycle(time.Now())
		populateRegimeStore(globalRegimeStore, x.cfg.Strategies, x.cfg.Regime, x.notifier(), x.feed)
		t.Cleanup(func() { globalRegimeStore.resetForCycle(time.Now()) })
		for _, sc := range x.cfg.Strategies {
			if payload := globalRegimeStore.PayloadForStrategy(sc, x.cfg.Regime); payload.IsEmpty() {
				t.Fatalf("%s has no regime bundle", sc.ID)
			}
			x.run(sc.ID, nil)
		}
		return x
	}
	bundles := func(t *testing.T, x *engineLiveEnv) (n int) {
		for _, line := range x.children.started(t) {
			if strings.Contains(line, "check_regime.py") {
				n++
			}
		}
		return n
	}
	live := func(id, engine string) map[string]any { return engineLiveStrategy(id, engine, nil) }
	other := func(id, engine string) map[string]any {
		return engineLiveStrategy(id, engine, map[string]any{"args": []any{"breakout", "ETH", "1h", "--mode=live"}})
	}
	t.Run("all Go", func(t *testing.T) {
		x := run(t, nil, live("a", strategyEngineGo))
		if n := bundles(t, x) + engineChecks(x.children.started(t)); n != 0 {
			t.Fatalf("an all-Go cycle started %d Python checks", n)
		}
		if orders := x.children.orders(t); len(orders) != 1 || !strings.Contains(orders[0], "market_open") {
			t.Fatalf("the Python sender must get the order, got %v\n%s", orders, x.log)
		}
	})
	routes := []struct {
		name  string
		first StrategyConfig
		want  string
	}{}
	base := StrategyConfig{ID: "a", Type: "perps", Platform: "hyperliquid", Script: hyperliquidCheckScript, Args: []string{"breakout", "BTC", "1h", "--mode=live"}, StrategyEngine: strategyEngineGo, OpenStrategy: StrategyRef{Name: "breakout"}}
	add := func(name, want string, change func(sc *StrategyConfig)) {
		sc := base
		change(&sc)
		routes = append(routes, struct {
			name  string
			first StrategyConfig
			want  string
		}{name, sc, want})
	}
	add("Go reader", strategyEngineGo, func(*StrategyConfig) {})
	add("Python reader", strategyEnginePython, func(sc *StrategyConfig) { sc.StrategyEngine = "" })
	add("shadow reader", strategyEnginePython, func(sc *StrategyConfig) { sc.StrategyEngine = strategyEngineShadow })
	add("fallback reader", strategyEnginePython, func(sc *StrategyConfig) { sc.Args = append(append([]string{}, sc.Args...), "--python-only") })
	add("unsupported profile", strategyEnginePython, func(sc *StrategyConfig) {
		sc.RegimeProfileAllocation = &RegimeProfileAllocation{Window: "medium", Profiles: map[string]string{"trending_up": "good"}, ParamSets: map[string]map[string]interface{}{"good": {"lookback": 25.0}, "bad": {"lookback": "text"}}}
	})
	add("supported profiles", strategyEngineGo, func(sc *StrategyConfig) {
		sc.RegimeProfileAllocation = &RegimeProfileAllocation{Window: "medium", Profiles: map[string]string{"trending_up": "good"}, ParamSets: map[string]map[string]interface{}{"good": {"lookback": 25.0}, "wide": {"lookback": 40.0}}}
	})
	t.Run("routes", func(t *testing.T) {
		x := run(t, nil, live("a", strategyEngineGo))
		second := base
		second.ID = "b"
		elsewhere := base
		elsewhere.ID, elsewhere.Args = "c", []string{"breakout", "ETH", "1h", "--mode=live"}
		for _, r := range routes {
			due := []StrategyConfig{r.first, second, elsewhere}
			feed := *x.feedFor(due)
			for _, req := range collectRegimeBundleRequests(due, x.cfg.Regime) {
				want := r.want
				if req.Key.Symbol == "ETH" {
					want = strategyEngineGo
				}
				if got := regimeBundleEngine(req, due, x.cfg.Regime, &feed); got != want {
					t.Errorf("%s: %s runs %s, want %s", r.name, req.Key, got, want)
				}
			}
		}
	})
	t.Run("mixed cycle", func(t *testing.T) {
		x := run(t, func(x *engineLiveEnv) { x.copyMarket("BTC", "ETH") }, live("a", strategyEngineGo), live("b", strategyEnginePython), other("c", strategyEngineGo))
		var symbols []string
		for _, line := range x.children.started(t) {
			if strings.Contains(line, "check_regime.py") {
				symbols = append(symbols, line)
			}
		}
		if len(symbols) != 1 || !strings.Contains(symbols[0], "BTC") {
			t.Fatalf("Python must run only for the bundle that needs it, got %v", symbols)
		}
		if n := engineChecks(x.children.started(t)); n != 1 {
			t.Fatalf("%d Python checks, want 1", n)
		}
	})
	t.Run("two shadow readers", func(t *testing.T) {
		x := run(t, nil, live("a", strategyEngineShadow), live("b", strategyEngineShadow))
		for _, id := range []string{"a", "b"} {
			v := x.settle(id, 1)
			for limit := time.Now().Add(10 * time.Second); v.Regime.Pending > 0 && time.Now().Before(limit); v = strategyEngineShadows.view(id) {
				time.Sleep(10 * time.Millisecond)
			}
			if v.Regime.Checks != 1 || v.Regime.Matched != 1 || v.Matched != 1 {
				t.Fatalf("%s: %s", id, engineValueText(v))
			}
		}
		if n := bundles(t, x); n != 1 {
			t.Fatalf("%d Python bundles, want 1", n)
		}
	})
	for name, change := range map[string]func(*RegimeBundle) error{
		"changed label": func(b *RegimeBundle) error {
			changed := strings.Replace(b.RawRegimeJSON, `"ranging"`, `"trending_up"`, 1)
			if changed == b.RawRegimeJSON {
				return errors.New("the bundle holds no ranging label")
			}
			b.RawRegimeJSON, b.Payload = changed, RegimePayload{}
			return json.Unmarshal([]byte(changed), &b.Payload)
		},
		"failed bundle": func(*RegimeBundle) error { return errors.New("forced bundle failure") },
	} {
		t.Run(name, func(t *testing.T) {
			previous := runRegimeBundleCheckFn
			t.Cleanup(func() { runRegimeBundleCheckFn = previous })
			var x *engineLiveEnv
			runRegimeBundleCheckFn = func(ctx context.Context, req regimeBundleRequest, stdin []byte) (*RegimeBundle, error) {
				b, err := previous(ctx, req, stdin)
				if err != nil {
					return nil, err
				}
				injected := *b
				if err := change(&injected); err != nil {
					return nil, err
				}
				return &injected, nil
			}
			useEngineShadow(t, engineShadowQueueSize, engineShadowDeadline, true)
			x = newEngineLiveEnv(t, live("a", strategyEngineShadow))
			x.cfg.Regime = &RegimeConfig{Enabled: true, Period: 14, ADXThreshold: 22}
			x.seal(110)
			populateRegimeStore(globalRegimeStore, x.cfg.Strategies, x.cfg.Regime, x.notifier(), x.feed)
			t.Cleanup(func() { globalRegimeStore.resetForCycle(time.Now()) })
			x.run("a", nil)
			v := x.settle("a", 1)
			for limit := time.Now().Add(10 * time.Second); v.Regime.Pending > 0 && time.Now().Before(limit); v = strategyEngineShadows.view("a") {
				time.Sleep(10 * time.Millisecond)
			}
			if v.Matched != 1 {
				t.Fatalf("both engines read the same bundle, so the check must match, got %s", engineValueText(v))
			}
			if name == "failed bundle" && (v.Regime.NotCompared[engineOutcomePythonFailed] != 1 || v.Regime.Compared != 0) || name == "changed label" && v.Regime.Differing != 1 {
				t.Fatalf("regime comparison %s", engineValueText(v.Regime))
			}
		})
	}
}

func (x *engineLiveEnv) feedFor(strategies []StrategyConfig) *marketFeedContext {
	cfg := *x.cfg
	cfg.Strategies = strategies
	req, err := deriveFeedRequirements(&cfg)
	if err != nil {
		x.venue.t.Fatal(err)
	}
	return &marketFeedContext{Enabled: true, Requirements: req, Snapshot: x.feed.Snapshot, Interval: x.cfg.IntervalSeconds}
}

func (x *engineLiveEnv) copyMarket(from, to string) {
	for key, entry := range x.feed.Snapshot.keys {
		if key.Symbol == from {
			next := *entry
			next.Key.Symbol = to
			next.Readiness.Key.Symbol = to
			x.feed.Snapshot.keys[feedKeyFor(to, key.Timeframe)] = &next
		}
	}
	x.feed.Snapshot.mids[to] = x.feed.Snapshot.mids[from]
	x.prices[to] = x.prices[from]
}

func TestLiveEnginePromotionAndScopes(t *testing.T) {
	setNoEdgeLiveCredentials(t)
	dir := t.TempDir()
	load := func(t *testing.T, root string, strategies ...map[string]any) (*Config, error) {
		t.Helper()
		doc := map[string]any{}
		if err := json.Unmarshal(latrITConfigBytes(t, dir, strategies...), &doc); err != nil {
			t.Fatal(err)
		}
		if root != "" {
			doc["strategy_engine"] = root
		}
		raw, err := json.MarshalIndent(doc, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "config.json")
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		return LoadConfigReadOnly(path)
	}
	paper := latrITStrategy("a", "paper", map[string]any{"strategy_engine": "go"})
	cfg, err := load(t, "go", paper)
	if err != nil {
		t.Fatal(err)
	}
	if got := strategyEngineByConfig(cfg.Strategies[0], cfg); got.Engine != strategyEngineGo {
		t.Fatalf("the paper strategy runs %+v", got)
	}
	path := filepath.Join(dir, "config.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	root := map[string]json.RawMessage{}
	if err := json.Unmarshal(raw, &root); err != nil {
		t.Fatal(err)
	}
	if _, _, err := flipStrategyToLive(root, "a"); err != nil {
		t.Fatal(err)
	}
	if raw, err = json.Marshal(root); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if cfg, err = LoadConfigReadOnly(path); err != nil {
		t.Fatal(err)
	}
	if sc := cfg.Strategies[0]; !isLiveArgs(sc.Args) || sc.StrategyEngine != "" || strategyEngineByConfig(sc, cfg).Engine != strategyEnginePython || strings.Contains(string(root["strategies"]), "strategy_engine") {
		t.Fatalf("a promoted strategy must start on Python, got %+v", sc)
	}
	manual := map[string]any{"id": "m", "type": "manual", "platform": "hyperliquid", "script": hyperliquidCheckScript, "symbol": "BTC", "timeframe": "1h", "capital": 1000, "leverage": 1, "max_drawdown_pct": 90}
	if cfg, err = load(t, "go", latrITStrategy("a", "live", nil), latrITStrategy("b", "live", map[string]any{"strategy_engine": ""}), manual); err != nil {
		t.Fatal(err)
	}
	for _, sc := range cfg.Strategies {
		if got := strategyEngineByConfig(sc, cfg); got.Engine != strategyEnginePython || got.Configured != strategyEnginePython || !strings.HasPrefix(formatStrategyEngineInspect(sc, cfg), "python (") {
			t.Errorf("%s: a root go must not reach a live strategy, got %+v", sc.ID, got)
		}
	}
	for _, c := range []struct {
		root     string
		strategy map[string]any
	}{
		{"shadow", latrITStrategy("a", "live", nil)},
		{"", latrITStrategy("a", "paper", map[string]any{"strategy_engine": "shadow"})},
		{"", map[string]any{"id": "s", "type": "spot", "platform": "binanceus", "script": "shared_scripts/check_strategy.py", "args": []any{"sma_crossover", "BTC/USDT", "1h"}, "capital": 1000, "max_drawdown_pct": 90, "strategy_engine": "shadow"}},
	} {
		if _, err := load(t, c.root, c.strategy); err == nil || !strings.Contains(err.Error(), "strategy_engine") || !strings.Contains(err.Error(), "Hyperliquid perps") {
			t.Errorf("root %q strategy %v: want a refusal that names the valid scope, got %v", c.root, c.strategy["strategy_engine"], err)
		}
	}
	for engine, want := range map[string]string{"shadow": "Go comparison is on", "go": "go (per-strategy)"} {
		if cfg, err = load(t, "", latrITStrategy("a", "live", map[string]any{"strategy_engine": engine})); err != nil {
			t.Fatal(err)
		}
		if got := formatStrategyEngineInspect(cfg.Strategies[0], cfg); !strings.Contains(got, want) {
			t.Errorf("%s: inspect says %q", engine, got)
		}
	}
}

func TestLiveEngineShadowReportsARefusedOrderBook(t *testing.T) {
	useEngineShadow(t, engineShadowQueueSize, engineShadowDeadline, true)
	t.Chdir(pyRepoRoot(t))
	useEngineChildren(t, map[string]int{"ETH": 2})
	useHLLotMetadataForTest(t, map[string]int{"ETH": 2})
	globalRegimeStore.resetForCycle(time.Now())
	sc := StrategyConfig{ID: "book", Type: "perps", Platform: "hyperliquid", Script: hyperliquidCheckScript, Args: []string{orderBookImbalanceStrategyName, "ETH", "1h", "--mode=paper"},
		StrategyEngine: strategyEngineShadow, OpenStrategy: StrategyRef{Name: orderBookImbalanceStrategyName, Params: engineTestParams(orderBookImbalanceStrategyName, "1h")}}
	cfg := &Config{IntervalSeconds: 300, MarketFeed: marketFeedWebsocket, Strategies: []StrategyConfig{sc}}
	strategyEngineShadows.sync(cfg)
	req, err := deriveFeedRequirements(cfg)
	if err != nil {
		t.Fatal(err)
	}
	snap := engineTestSnapshot(req, feedKeyFor("ETH", "1h"), engineMarketShape{offset: 13*time.Hour + 25*time.Minute, midAge: time.Second}, 1)
	feed := &marketFeedContext{Enabled: true, Requirements: req, Snapshot: snap, Interval: 300}
	key, _ := hlBatchKeyForStrategy(sc, cfg)
	x := &engineLiveEnv{latrITEnv: &latrITEnv{log: &bytes.Buffer{}}, venue: &latrVenue{t: t}}
	for i, refuse := range []bool{false, true} {
		slot, err := buildHyperliquidBatchSlot(sc, PositionCtx{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		request := hlBatchRequest{Version: hlBatchProtocolVersionMarket, Slots: []hlBatchSlot{slot}}
		if request.Market, err = feed.batchPayload(key, cfg.Strategies); err != nil {
			t.Fatal(err)
		}
		if refuse && !refuseAllL2BookSections(request.Market, "refused in this test") {
			t.Fatal("the payload holds no order book")
		}
		capture := captureEngineCheck(sc, PositionCtx{}, nil, key.ATRMethod, 0, regimeSideResolution{}, feed, request.Market)
		stdin, err := json.Marshal(request)
		if err != nil {
			t.Fatal(err)
		}
		out, stderr, err := runHyperliquidBatchCheck(pythonPriorityDefault, hyperliquidCheckScript, hlBatchSharedArgs(key, nil, "", false, 0, true, ""), stdin)
		if err != nil || len(out.Results) != 1 || out.Results[0].Error != "" {
			t.Fatalf("%v %+v\n%s", err, out, stderr)
		}
		capture.submit(enginePythonCheck{Raw: engineRawOutput{Stdout: out.stdout, SlotID: sc.ID}})
		v := x.settle(sc.ID, int64(i+1))
		if v.Differing != 0 || v.InputMismatch != int64(i) || v.Matched != 1 || refuse && (v.LastInputMismatch.Field != engineBookGroup || !v.LastInputMismatch.DecisionChanges) {
			t.Fatalf("refused=%t: %s", refuse, engineValueText(v))
		}
	}
}
