package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func hlCaseManualPctStop(t *testing.T) { hlCaseManualPctStopOn(t, hlReadsGo) }

type pctStopBench struct {
	t      *testing.T
	env    *entryTestEnv
	v      *hlOrdersVenue
	sc     StrategyConfig
	sink   *mockNotifier
	notify *MultiNotifier
	clock  *simulatedClock
}

func newPctStopBench(t *testing.T, engine string, sc StrategyConfig, others ...StrategyConfig) *pctStopBench {
	t.Helper()
	b := &pctStopBench{t: t, sc: sc, v: newHLOrdersVenue(t, true), sink: &mockNotifier{}, clock: &simulatedClock{now: time.Now().UTC()}}
	useHLOrders(t, engine, b.v)
	t.Setenv("HL_READS_TEST_URL", b.v.srv.URL)
	owner := "pct-stop:" + t.Name()
	if err := bindTradingClock(owner, b.clock.Now); err != nil {
		t.Fatal(err)
	}
	prevNonce, prevRead, prevHook := hlNonceNow, hlReadNow, storeCommitHook
	hlNonceNow, hlReadNow = b.clock.Now, b.clock.Now
	t.Cleanup(func() {
		unbindTradingClock(owner)
		hlNonceNow, hlReadNow, storeCommitHook = prevNonce, prevRead, prevHook
		setHLActiveCycleShare(nil)
		sendStopHoldNotices(nil)
	})
	b.notify = NewMultiNotifier(notifierBackend{notifier: b.sink, ownerID: "owner", channels: map[string]string{"hyperliquid": "hl-ch"}})
	b.env = openEntryTestEnv(t, newEntryTestConfig(t, append([]StrategyConfig{sc}, others...)...))
	useEntryTradeRecorder(t, b.env.store)
	b.env.saveAll()
	return b
}

func (b *pctStopBench) deps() manualCoreDeps {
	return newCLIManualCoreDeps(b.env.cfg, b.env.store, b.notify)
}

func (b *pctStopBench) open(side string) (*manualCoreResult, error) {
	return manualOpenCore(b.deps(), b.sc, manualOpenInputs{StrategyID: b.sc.ID, Side: side, Size: 0.5, ATR: 40, SLPct: 2})
}

func (b *pctStopBench) mustOpen(side string) *manualCoreResult {
	b.t.Helper()
	res, err := b.open(side)
	if err != nil {
		b.t.Fatalf("open: %v", err)
	}
	return res
}

func (b *pctStopBench) restart() {
	b.t.Helper()
	b.env = b.env.restart()
	useEntryTradeRecorder(b.t, b.env.store)
}

func (b *pctStopBench) queue() []PendingManualAction {
	b.t.Helper()
	rows, err := b.env.store.LoadPendingManualActions()
	if err != nil {
		b.t.Fatal(err)
	}
	return rows
}

func (b *pctStopBench) pos() *Position { return b.env.strat(b.sc.ID).Positions["ETH"] }

func (b *pctStopBench) dms(part string) int {
	b.sink.mu.Lock()
	defer b.sink.mu.Unlock()
	n := 0
	for _, m := range b.sink.dms {
		if strings.Contains(m.content, part) {
			n++
		}
	}
	return n
}

func (b *pctStopBench) dmText() string {
	b.sink.mu.Lock()
	defer b.sink.mu.Unlock()
	var out []string
	for _, m := range b.sink.dms {
		out = append(out, m.content)
	}
	return strings.Join(out, "\n")
}

func (b *pctStopBench) advance(d time.Duration) {
	b.t.Helper()
	if err := b.clock.Set(b.clock.Now().Add(d)); err != nil {
		b.t.Fatal(err)
	}
}

func (b *pctStopBench) liquidationAt(px string) {
	b.v.set(func() {
		state, _ := b.v.position.(map[string]any)
		for _, raw := range state["assetPositions"].([]any) {
			raw.(map[string]any)["position"].(map[string]any)["liquidationPx"] = px
		}
	})
}

func (b *pctStopBench) cycle() {
	b.t.Helper()
	b.advance(2 * time.Minute)
	hlReadBudgetState.Store(newHLReadBudget(nil))
	e, now := b.env, b.clock.Now()
	e.mu.Lock()
	_, criticals := drainPendingManualActions(e.state, e.cfg, e.store)
	e.mu.Unlock()
	for _, msg := range criticals {
		notifyCloseRearm(b.notify, msg)
	}
	recoverHLSendIntents(e.cfg, e.state, e.store, &e.mu, b.notify, nil, now)
	holds := stopHoldLane{cfg: e.cfg, state: e.state, store: e.store, mu: &e.mu, notifier: b.notify}
	holds.run(now)
	if b.v.size("ETH") < 0 {
		b.liquidationAt("2600")
	}
	addr := os.Getenv("HYPERLIQUID_ACCOUNT_ADDRESS")
	_, positions, err := fetchHyperliquidState(addr, feedRestHLCycleState)
	if err != nil {
		b.t.Fatal(err)
	}
	abs, liq, side := buildHLLiquidationMaps(positions)
	live := e.cfg.Strategies
	share := newHLCycleShare(hlOnChainCoinView{Known: true, AbsQty: abs, NetSide: side}, nil, hlOnChainRefetcher(addr), e.state.Strategies, live, b.notify)
	setHLActiveCycleShare(share)
	prices := map[string]float64{"ETH": 2000}
	logs, err := NewLogManager("")
	if err != nil {
		b.t.Fatal(err)
	}
	reconcileHyperliquidAccountPositions(live, live, e.state, &e.mu, logs, nil, positions, prices, addr, b.notify, true)
	share.markReconciled(live)
	runHyperliquidLiquidationAudit(live, e.state, liq, side, abs, true, &e.mu, b.notify, now)
	listed, err := runHyperliquidListAllOpenOrdersFn(b.sc.Script)
	runHyperliquidShareResize(live, e.state, share, listed, err != nil, e.store, &e.mu, b.notify)
	runHyperliquidShareRearm(live, e.state, share, prices, liq, side, nil, e.store, &e.mu, b.notify)
	for _, sc := range live {
		s := e.strat(sc.ID)
		if sc.Type != "manual" || s.Positions["ETH"] == nil {
			continue
		}
		logger := silentStrategyLogger(sc.ID)
		db := e.fileFor(sc.ID)
		runHyperliquidProtectionSync(sc, s, db, "ETH", &e.mu, b.notify, logger, "HL manual protection synced", nil, liq, side, hlProtectionGuardFull, share)
		runPostTPStopLossAdjustment(sc, s, "ETH", 2000, e.cfg, &e.mu, b.notify, logger, share, liq, side)
		if strategyUsesTrailingTPRatchetClose(sc) {
			applyTrailingTPRatchet(sc, s, "ETH", 2100, &e.mu, logger)
		}
		if s.Positions["ETH"] != nil {
			runManualTrailingStopUpdate(sc, s, e.state.Strategies, live, share, liq, side, 2100, false, &e.mu, b.notify, logger)
		}
	}
	holds.finish()
	e.saveAll()
}

func (b *pctStopBench) stopOrders() (n int) {
	b.v.mu.Lock()
	defer b.v.mu.Unlock()
	for _, a := range b.v.sent {
		if kind, _ := a.order()["t"].(map[string]any); kind != nil {
			if trigger, ok := kind["trigger"].(map[string]any); ok && trigger["tpsl"] == "sl" {
				n++
			}
		}
	}
	return n
}

func (b *pctStopBench) slOnVenue() (oids []int64, size, trigger float64) {
	b.v.mu.Lock()
	defer b.v.mu.Unlock()
	for _, row := range b.v.open {
		if row["orderType"] != "Stop Market" {
			continue
		}
		px, _ := strconv.ParseFloat(fmt.Sprint(row["triggerPx"]), 64)
		if long := row["side"] == "A"; row["isTrigger"] != true || (long && px > 2000) || (!long && px < 2000) {
			continue
		}
		oids = append(oids, row["oid"].(int64))
		size, _ = strconv.ParseFloat(fmt.Sprint(row["sz"]), 64)
		trigger = px
	}
	return oids, size, trigger
}

func (b *pctStopBench) wantOneStop(when string, size, trigger float64) {
	b.t.Helper()
	oids, sz, px := b.slOnVenue()
	pos := b.pos()
	if len(oids) != 1 || math.Abs(sz-size) > 1e-9 || math.Abs(px-trigger) > 1e-6 {
		b.t.Fatalf("%s: the venue rests stops %v of %v at %v, want one of %v at %v", when, oids, sz, px, size, trigger)
	}
	if pos == nil || pos.StopLossOID != oids[0] || math.Abs(pos.StopLossTriggerPx-trigger) > 1e-6 || stopOverrideHold(pos) != "" {
		b.t.Fatalf("%s: the book holds %+v override %+v, the venue stop is %d", when, pos, pos.StopOverride, oids[0])
	}
	db := b.env.fileFor(b.sc.ID)
	var oid int64
	var tradePx float64
	var raw string
	if err := db.db.QueryRow(`SELECT stop_loss_oid, stop_loss_trigger_px, stop_override_json FROM trades WHERE position_id = ? AND is_close = 0 ORDER BY timestamp LIMIT 1`, pos.TradePositionID).Scan(&oid, &tradePx, &raw); err != nil {
		b.t.Fatal(err)
	}
	if oid != oids[0] || math.Abs(tradePx-trigger) > 1e-6 || raw != marshalManualStopOverride(pos.StopOverride) {
		b.t.Fatalf("%s: the opening trade names stop %d at %v with %s", when, oid, tradePx, raw)
	}
}

func (b *pctStopBench) tradeRows() (opens, closes int, cash float64) {
	b.t.Helper()
	db := b.env.fileFor(b.sc.ID)
	if err := db.db.QueryRow(`SELECT (SELECT COUNT(*) FROM trades WHERE is_close = 0), (SELECT COUNT(*) FROM trades WHERE is_close = 1), (SELECT cash FROM strategies LIMIT 1)`).Scan(&opens, &closes, &cash); err != nil {
		b.t.Fatal(err)
	}
	return opens, closes, cash
}

func isPctStopOrder(a hlSentAction) bool {
	kind, _ := a.order()["t"].(map[string]any)
	_, ok := kind["trigger"].(map[string]any)
	return a.Type == "order" && ok
}

func (b *pctStopBench) fillStop(size, status, left string) {
	b.v.script = func(a hlSentAction, _ int, w http.ResponseWriter) bool {
		if !isPctStopOrder(a) {
			return false
		}
		order := a.order()
		b.v.nextOID++
		oid := b.v.nextOID
		b.v.fillSize = size
		reply := b.v.fill(oid, order, "ETH")
		b.v.fillSize = ""
		b.v.record(oid, order, "ETH", status, left)
		reply(w)
		return true
	}
}

func pctStopStrategy(mult float64) StrategyConfig {
	sc := hlOrdersStrategy("manual")
	sc.StopLossATRMult = &mult
	return sc
}

func hlCaseManualPctStopOn(t *testing.T, engine string) {
	for _, side := range []string{"long", "short"} {
		trigger := map[string]float64{"long": 1960, "short": 2040}[side]
		for name, mult := range map[string]float64{"no ATR default": 0, "a different ATR trigger": 2, "an equal ATR trigger": 1} {
			t.Run(side+" with "+name, func(t *testing.T) {
				b := newPctStopBench(t, engine, pctStopStrategy(mult))
				res := b.mustOpen(side)
				rows := b.queue()
				oids, size, px := b.slOnVenue()
				if len(rows) != 1 || len(oids) != 1 || rows[0].StopLossOID != oids[0] || rows[0].StopLossTriggerPx != trigger || px != trigger || size != 0.5 || b.stopOrders() != 1 {
					t.Fatalf("the venue rests stops %v (%v at %v) of %d sent; the queue holds %+v\n%s", oids, size, px, b.stopOrders(), rows, res.uiMessage())
				}
				for range 3 {
					b.cycle()
				}
				b.wantOneStop("after three cycles", 0.5, trigger)
				b.restart()
				b.cycle()
				b.wantOneStop("after a restart", 0.5, trigger)
				if n := b.stopOrders(); n != 1 {
					t.Fatalf("%d stops were sent, want one", n)
				}
			})
		}
	}
	t.Run("a refused stop is reported and not repeated", func(t *testing.T) {
		b := newPctStopBench(t, engine, pctStopStrategy(1))
		b.v.script = func(a hlSentAction, _ int, w http.ResponseWriter) bool {
			if !isPctStopOrder(a) {
				return false
			}
			hlExchangeReply(w, "order", map[string]any{"error": "Too many open orders 0x" + strings.Repeat("ab", 32) + strings.Repeat(" padding", 200)})
			return true
		}
		res := b.mustOpen("long")
		if msg := res.uiMessage(); !strings.Contains(msg, "did not rest") || strings.Contains(msg, strings.Repeat("ab", 32)) || len(msg) > 1500 {
			t.Fatalf("dashboard message %q", msg)
		}
		if b.dms("did not rest") != 1 || strings.Contains(b.dmText(), strings.Repeat("ab", 32)) {
			t.Fatalf("owner alerts: %s", b.dmText())
		}
		for range 3 {
			b.cycle()
		}
		if pos := b.pos(); pos == nil || stopOverrideHold(pos) != stopHoldRefused || pos.StopLossOID != 0 || pos.StopLossTriggerPx != 0 || b.stopOrders() != 1 {
			t.Fatalf("position %+v after %d stop orders", pos, b.stopOrders())
		}
		b.restart()
		view, err := json.Marshal(b.pos())
		if err != nil || !strings.Contains(string(view), "NO STOP (percent stop refused)") || strings.Contains(string(view), hlReadsAccount) || strings.Contains(string(view), b.pos().StopOverride.StopCloid) {
			t.Fatalf("status view %s err=%v", view, err)
		}
		if lines := stopHoldStartupLines(b.env.state); len(lines) != 1 || !strings.Contains(lines[0], "refused") {
			t.Fatalf("startup lines %v", lines)
		}
		b.v.script = nil
		if _, err := manualUpdateSLCore(b.deps(), b.sc, manualSLInputs{StrategyID: b.sc.ID, Trigger: 1950}); err != nil {
			t.Fatal(err)
		}
		b.cycle()
		b.wantOneStop("after manual-update-sl", 0.5, 1950)
	})
	t.Run("an unanswered stop that rests is adopted once", func(t *testing.T) {
		b := newPctStopBench(t, engine, pctStopStrategy(1))
		b.v.after = func(a hlSentAction, w http.ResponseWriter) bool { return isPctStopOrder(a) && hlTestHangUp(w) }
		deaf := true
		b.v.fault = func(r hlReadsRequest, _ int, w http.ResponseWriter) bool {
			if deaf && r.Type == "orderStatus" {
				w.WriteHeader(http.StatusInternalServerError)
				return true
			}
			return false
		}
		res := b.mustOpen("long")
		if rows := b.queue(); len(rows) != 1 || rows[0].StopOverride == nil || rows[0].StopOverride.Hold != stopHoldUnresolved || rows[0].StopLossOID != 0 || rows[0].StopLossTriggerPx != 1960 || !strings.Contains(res.uiMessage(), "is unknown") {
			t.Fatalf("queue %+v\n%s", rows, res.uiMessage())
		}
		b.cycle()
		if pos := b.pos(); stopOverrideHold(pos) != stopHoldUnresolved || b.stopOrders() != 1 {
			t.Fatalf("a failed lookup changed the hold: %+v", pos)
		}
		if engine == hlReadsPython {
			hlReadSelectionState.Store(&hlReadSelection{Mode: hlReadsGo, Orders: hlReadsGo, Generation: 2})
		}
		b.v.set(func() { deaf = false })
		b.cycle()
		b.wantOneStop("after the lookup", 0.5, 1960)
		for range 2 {
			b.cycle()
		}
		b.restart()
		b.cycle()
		b.wantOneStop("after a restart", 0.5, 1960)
		if b.stopOrders() != 1 || b.dms("HL STOP FOUND") != 1 {
			t.Fatalf("%d stops sent; alerts: %s", b.stopOrders(), b.dmText())
		}
	})
	t.Run("an unanswered stop that never arrived becomes refused", func(t *testing.T) {
		b := newPctStopBench(t, engine, pctStopStrategy(1))
		b.v.script = func(a hlSentAction, _ int, w http.ResponseWriter) bool { return isPctStopOrder(a) && hlTestHangUp(w) }
		b.mustOpen("long")
		b.cycle()
		if _, err := manualUpdateSLCore(b.deps(), b.sc, manualSLInputs{StrategyID: b.sc.ID, Trigger: 1950}); err == nil || !strings.Contains(err.Error(), "not resolved") {
			t.Fatalf("a stop edit during the hold: %v", err)
		}
		for range 5 {
			b.cycle()
		}
		if pos := b.pos(); stopOverrideHold(pos) != stopHoldRefused || b.stopOrders() != 1 || b.dms("never accepted") != 1 {
			t.Fatalf("position %+v override %+v after %d stop orders: %s", pos, pos.StopOverride, b.stopOrders(), b.dmText())
		}
	})
	t.Run("a stop that fills at once books one round trip", func(t *testing.T) {
		b := newPctStopBench(t, engine, pctStopStrategy(1))
		b.fillStop("", "filled", "0.0")
		b.mustOpen("long")
		sent := len(b.v.sentTypes())
		if sent != 2 || b.v.size("ETH") != 0 {
			t.Fatalf("sent %v, venue size %v", b.v.sentTypes(), b.v.size("ETH"))
		}
		failed := false
		storeCommitHook = func(storageRole) error {
			failed = true
			return errors.New("disk full")
		}
		b.env.mu.Lock()
		drainPendingManualActions(b.env.state, b.env.cfg, b.env.store)
		b.env.mu.Unlock()
		storeCommitHook = nil
		if opens, closes, _ := b.tradeRows(); !failed || opens != 0 || closes != 0 {
			t.Fatalf("a failed save left %d opens and %d closes", opens, closes)
		}
		b.restart()
		for range 2 {
			b.cycle()
		}
		b.restart()
		b.cycle()
		opens, closes, cash := b.tradeRows()
		if opens != 1 || closes != 1 || b.pos() != nil || len(b.queue()) != 0 || math.Abs(cash-(10000-0.84)) > 1e-6 || len(b.v.sentTypes()) != sent {
			t.Fatalf("opens %d closes %d cash %v position %+v queue %d sent %v", opens, closes, cash, b.pos(), len(b.queue()), b.v.sentTypes())
		}
	})
	t.Run("a partial stop fill books only its own size", func(t *testing.T) {
		b := newPctStopBench(t, engine, pctStopStrategy(1))
		b.fillStop("0.2", "canceled", "0.3")
		res := b.mustOpen("long")
		if !strings.Contains(res.uiMessage(), "filled 0.2") {
			t.Fatalf("message %q", res.uiMessage())
		}
		for range 3 {
			b.cycle()
		}
		opens, closes, _ := b.tradeRows()
		if pos := b.pos(); pos == nil || math.Abs(pos.Quantity-0.3) > 1e-9 || stopOverrideHold(pos) != stopHoldRefused || opens != 1 || closes != 1 || b.stopOrders() != 1 {
			t.Fatalf("position %+v override %+v, %d opens %d closes: %s", pos, pos.StopOverride, opens, closes, b.dmText())
		}
	})
	t.Run("a stop that fills after a lost reply is booked once at its own price", func(t *testing.T) {
		b := newPctStopBench(t, engine, pctStopStrategy(1))
		b.v.after = func(a hlSentAction, w http.ResponseWriter) bool { return isPctStopOrder(a) && hlTestHangUp(w) }
		deaf := true
		b.v.fault = func(r hlReadsRequest, _ int, w http.ResponseWriter) bool {
			if deaf && r.Type == "orderStatus" {
				w.WriteHeader(http.StatusInternalServerError)
				return true
			}
			return false
		}
		b.mustOpen("long")
		b.v.set(func() {
			deaf = false
			b.v.after = nil
			for _, a := range b.v.sent {
				if isPctStopOrder(a) {
					oid := b.v.nextOID
					b.v.drop(oid)
					b.v.fillSize = "0.2"
					b.v.fill(oid, a.order(), "ETH")
					b.v.fillSize = ""
					b.v.record(oid, a.order(), "ETH", "triggered", "0.3")
				}
			}
		})
		b.cycle()
		if pos := b.pos(); stopOverrideHold(pos) != stopHoldUnresolved || b.stopOrders() != 1 {
			t.Fatalf("a triggered stop: %+v", pos)
		}
		b.v.set(func() {
			for _, a := range b.v.sent {
				if isPctStopOrder(a) {
					oid := b.v.nextOID
					b.v.fillSize = "0.3"
					b.v.fill(oid, a.order(), "ETH")
					b.v.fillSize = ""
				}
			}
			for i := range b.v.fills {
				b.v.fills[i]["tid"] = 9000 + i
			}
		})
		for range 3 {
			b.cycle()
		}
		var closed float64
		if err := b.env.fileFor(b.sc.ID).db.QueryRow(`SELECT SUM(quantity) FROM trades WHERE is_close = 1`).Scan(&closed); err != nil {
			t.Fatal(err)
		}
		if b.pos() != nil || math.Abs(closed-0.5) > 1e-9 || b.v.size("ETH") != 0 {
			t.Fatalf("position %+v, closed %v, venue %v: %s", b.pos(), closed, b.v.size("ETH"), b.dmText())
		}
	})
	t.Run("a lost entry reply names both orders when no record exists", func(t *testing.T) {
		b := newPctStopBench(t, engine, pctStopStrategy(1))
		b.v.after = func(a hlSentAction, w http.ResponseWriter) bool { return a.Type == "order" && hlTestHangUp(w) }
		b.v.fault = func(r hlReadsRequest, _ int, w http.ResponseWriter) bool {
			if r.Type == "orderStatus" {
				w.WriteHeader(http.StatusInternalServerError)
			}
			return r.Type == "orderStatus"
		}
		res, err := b.open("long")
		if err == nil || len(b.queue()) != 0 || len(b.v.sentTypes()) != 1 {
			t.Fatalf("err %v queue %+v sent %v", err, b.queue(), b.v.sentTypes())
		}
		want := 0
		if engine == hlReadsPython {
			want = 1
		}
		if b.dms("no order record is saved") != want || strings.Contains(res.uiMessage(), "no order record is saved") != (want == 1) {
			t.Fatalf("alerts: %s\n%s", b.dmText(), res.uiMessage())
		}
	})
	t.Run("a conflict or an invalid percentage sends nothing", func(t *testing.T) {
		b := newPctStopBench(t, engine, pctStopStrategy(1))
		for _, in := range []manualOpenInputs{
			{Side: "long", Size: 0.5, SLPct: 2, SLATRMult: 1.5}, {Side: "long", Size: 0.5, SLPct: -1}, {Side: "short", Size: 0.5, SLPct: math.NaN()},
			{Side: "long", Size: 0.5, SLPct: math.Inf(1)}, {Side: "long", Size: 0.5, SLPct: 100}, {Side: "long", Size: 0.5, SLPct: 2, SLATRMult: 1, DryRun: true},
		} {
			in.StrategyID = b.sc.ID
			if _, err := manualOpenCore(b.deps(), b.sc, in); err == nil || manualCoreExitCode(err) != 2 {
				t.Fatalf("%+v gave %v", in, err)
			}
		}
		if n := len(b.v.sentTypes()); n != 0 || len(b.queue()) != 0 {
			t.Fatalf("%d signed requests, queue %+v", n, b.queue())
		}
	})
	t.Run("safety moves and closes keep one owner", func(t *testing.T) { pctStopSafetyCase(t, engine) })
	t.Run("only a tighter move after a take-profit applies", func(t *testing.T) { pctStopTighteningCase(t, engine) })
	t.Run("a full close removes the stop and spares a peer", func(t *testing.T) { pctStopCloseCase(t, engine) })
	t.Run("a close during an unresolved stop", func(t *testing.T) { pctStopUnresolvedCloseCase(t, engine) })
	t.Run("a ratchet or a regime stop never replaces it", func(t *testing.T) { pctStopOtherOwnersCase(t, engine) })
	if engine == hlReadsGo {
		t.Run("a crash before the queue row keeps one stop", func(t *testing.T) { pctStopCrashCase(t, engine) })
	}
	t.Run("stored records", func(t *testing.T) { pctStopStorageCase(t, engine) })
	t.Run("a failed queue insert", func(t *testing.T) { pctStopQueueFailureCase(t, engine) })
}

func pctStopTiered(sc StrategyConfig, after map[string]any) StrategyConfig {
	tiers := []any{map[string]any{"atr_multiple": 2.0, "close_fraction": 0.5}, map[string]any{"atr_multiple": 4.0, "close_fraction": 1.0}}
	if after != nil {
		tiers[0].(map[string]any)["sl_after"] = after
	}
	sc.CloseStrategy = &StrategyRef{Name: "tiered_tp_atr_live", Params: map[string]interface{}{"tp_tiers": tiers}}
	return sc
}

func pctStopSafetyCase(t *testing.T, engine string) {
	b := newPctStopBench(t, engine, pctStopTiered(pctStopStrategy(1), nil))
	b.mustOpen("long")
	for range 10 {
		b.cycle()
	}
	b.wantOneStop("after ten cycles", 0.5, 1960)
	if pos := b.pos(); len(pos.TPOIDs) != 2 || pos.TPOIDs[0] <= 0 || pos.TPOIDs[1] <= 0 || pos.StopLossATRMult != nil || b.stopOrders() != 1 {
		t.Fatalf("position %+v after %d stop orders", pos, b.stopOrders())
	}
	if _, err := manualAddCore(b.deps(), b.sc, manualAddInputs{StrategyID: b.sc.ID, Size: 0.25}); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		b.cycle()
	}
	b.wantOneStop("after manual-add", 0.75, 1960)
	b.liquidationAt("1970")
	b.cycle()
	b.wantOneStop("inside a near liquidation price", 0.75, 1979.8)
	b.liquidationAt("1500.5")
	b.cycle()
	b.wantOneStop("after the liquidation price moved away", 0.75, 1979.8)

	refuse := true
	b.v.script = func(a hlSentAction, _ int, w http.ResponseWriter) bool {
		if refuse && a.Type == "order" && !isPctStopOrder(a) {
			hlExchangeReply(w, "order", map[string]any{"error": "Order could not immediately match"})
			return true
		}
		return false
	}
	if _, err := manualCloseCore(b.deps(), b.sc, manualCloseInputs{StrategyID: b.sc.ID}); err == nil {
		t.Fatal("a refused close succeeded")
	}
	b.v.set(func() { refuse = false })
	for range 2 {
		b.cycle()
	}
	b.wantOneStop("after a refused close", 0.75, 1979.8)
	b.v.set(func() { b.v.fillSize = "0.25" })
	if _, err := manualCloseCore(b.deps(), b.sc, manualCloseInputs{StrategyID: b.sc.ID}); err != nil {
		t.Fatal(err)
	}
	b.v.set(func() { b.v.fillSize = "" })
	for range 2 {
		b.cycle()
	}
	b.wantOneStop("after a short close", 0.5, 1979.8)

	oid := b.pos().StopLossOID
	b.v.set(func() {
		b.v.drop(oid)
		b.v.statuses[strconv.FormatInt(oid, 10)]["order"].(map[string]any)["status"] = "canceled"
	})
	if _, err := manualUpdateSLCore(b.deps(), b.sc, manualSLInputs{StrategyID: b.sc.ID, Trigger: 1900}); err != nil {
		t.Fatal(err)
	}
	b.cycle()
	b.wantOneStop("after an operator edit", 0.5, 1900)
	if _, err := manualCancelSLCore(b.deps(), b.sc, manualSLInputs{StrategyID: b.sc.ID}); err != nil {
		t.Fatal(err)
	}
	sent := b.stopOrders()
	b.cycle()
	b.restart()
	for range 3 {
		b.cycle()
	}
	if oids, _, _ := b.slOnVenue(); len(oids) != 0 || b.stopOrders() != sent || stopOverrideHold(b.pos()) != stopHoldOperatorCancelled {
		t.Fatalf("after manual-cancel-sl the venue rests %v and %d stops were sent", oids, b.stopOrders()-sent)
	}

}

func pctStopTighteningCase(t *testing.T, engine string) {
	for name, tc := range map[string]struct {
		after   map[string]any
		trigger float64
	}{
		"a looser rule":   {map[string]any{"kind": "atr_offset", "atr_mult": -2.0}, 1960},
		"a tighter rule":  {map[string]any{"kind": "atr_offset", "atr_mult": -0.5}, 1980},
		"a trailing rule": {map[string]any{"kind": "trail_from_here", "atr_mult": 0.25}, 1990},
	} {
		t.Run(name, func(t *testing.T) {
			b := newPctStopBench(t, engine, pctStopTiered(pctStopStrategy(1), tc.after))
			b.mustOpen("long")
			b.cycle()
			tp := b.pos().TPOIDs[0]
			b.v.set(func() {
				b.v.drop(tp)
				b.v.fillSize = "0.25"
				b.v.fill(tp, map[string]any{"b": false, "p": "2080", "s": "0.25", "r": true}, "ETH")
				b.v.fillSize = ""
			})
			for range 4 {
				b.cycle()
			}
			b.wantOneStop(name, 0.25, tc.trigger)
			if pos := b.pos(); pos.SLAdjustedTiersProcessed != 1 || pos.PostTPTrailingATRMult != nil {
				t.Fatalf("processed tiers %d trailing %v", pos.SLAdjustedTiersProcessed, pos.PostTPTrailingATRMult)
			}
		})
	}

	losses := map[string]string{"a cancelled stop is set again at its trigger": "", "a refused re-arm is tried again": "refused", "an unanswered re-arm is not repeated": "unknown"}
	if engine == hlReadsGo {
		losses["an unsent re-arm is tried again"] = "not sent"
	}
	for name, reply := range losses {
		t.Run(name, func(t *testing.T) { pctStopLossCase(t, engine, reply) })
	}
	pctStopMissingCase(t, engine)
}

func (b *pctStopBench) endStop(oid int64, status string) {
	b.v.drop(oid)
	b.v.statuses[strconv.FormatInt(oid, 10)]["order"].(map[string]any)["status"] = status
}

func (b *pctStopBench) wantNoNewStop(when string, oid int64, sent, cycles int) {
	b.t.Helper()
	for n := 1; n <= cycles; n++ {
		b.cycle()
		if pos := b.pos(); pos == nil || pos.StopLossOID != oid || stopOverrideHold(pos) != "" || b.stopOrders() != sent {
			b.t.Fatalf("%s, cycle %d: %d stop orders, want %d; position %+v:\n%s", when, n, b.stopOrders(), sent, pos, b.dmText())
		}
	}
}

func (b *pctStopBench) wantSetAgain(when string, oid int64, sent int) {
	b.t.Helper()
	for range 2 {
		b.cycle()
	}
	b.wantOneStop(when, 0.5, 1960)
	b.restart()
	b.cycle()
	b.wantOneStop(when+" and a restart", 0.5, 1960)
	if n := b.stopOrders() - sent; n != 1 || b.dms(fmt.Sprintf("percent stop order %d left the exchange", oid)) != 1 || b.dms("HL STOP RE-ARMED") != 1 {
		b.t.Fatalf("%s: %d new stops were sent:\n%s", when, n, b.dmText())
	}
	b.t.Logf("%s: stop %d ended, one new stop %d rests at $%.0f, one owner alert for the loss", when, oid, b.pos().StopLossOID, b.pos().StopLossTriggerPx)
}

func pctStopMissingCase(t *testing.T, engine string) {
	opened := func(t *testing.T) (*pctStopBench, int64, int) {
		b := newPctStopBench(t, engine, pctStopStrategy(2))
		b.mustOpen("long")
		b.cycle()
		return b, b.pos().StopLossOID, b.stopOrders()
	}
	failing := func(kinds ...string) func(hlReadsRequest, int, http.ResponseWriter) bool {
		return func(r hlReadsRequest, _ int, w http.ResponseWriter) bool {
			if !slices.Contains(kinds, r.Type) {
				return false
			}
			w.WriteHeader(http.StatusInternalServerError)
			return true
		}
	}
	t.Run("a stop cancelled on the exchange is set again once", func(t *testing.T) {
		b, oid, sent := opened(t)
		b.v.set(func() { b.endStop(oid, "canceled") })
		b.wantSetAgain("after an outside cancel", oid, sent)
	})
	t.Run("a stop lost by a refused edit is set again once", func(t *testing.T) {
		b, oid, _ := opened(t)
		b.v.set(func() {
			b.v.script = func(a hlSentAction, _ int, w http.ResponseWriter) bool {
				if a.Type != "batchModify" {
					return false
				}
				b.endStop(oid, "canceled")
				hlExchangeReply(w, "order", map[string]any{"error": "Too many open orders"})
				return true
			}
		})
		_, err := manualUpdateSLCore(b.deps(), b.sc, manualSLInputs{StrategyID: b.sc.ID, Trigger: 1950})
		if err == nil || !strings.Contains(err.Error(), "sets the stop again at $1960.0000") || len(b.queue()) != 0 {
			t.Fatalf("edit: %v, queue %+v", err, b.queue())
		}
		b.wantSetAgain("after a refused edit", oid, b.stopOrders())
	})
	t.Run("an edit with a lost reply keeps one stop", func(t *testing.T) {
		b, oid, _ := opened(t)
		b.v.set(func() {
			b.v.after = func(a hlSentAction, w http.ResponseWriter) bool {
				if a.Type != "batchModify" {
					return false
				}
				b.v.fault = failing("orderStatus", "openOrders", "frontendOpenOrders")
				return hlTestHangUp(w)
			}
		})
		if _, err := manualUpdateSLCore(b.deps(), b.sc, manualSLInputs{StrategyID: b.sc.ID, Trigger: 1950}); err == nil || len(b.queue()) != 0 {
			t.Fatalf("edit: %v, queue %+v", err, b.queue())
		}
		b.v.set(func() { b.v.after, b.v.fault = nil, nil })
		sent := b.stopOrders()
		b.wantNoNewStop("with an unnamed stop", oid, sent, 4)
		oids, _, px := b.slOnVenue()
		if len(oids) != 1 || px != 1950 || b.dms("no book names it") != 1 {
			t.Fatalf("the venue rests %v at %v:\n%s", oids, px, b.dmText())
		}
		b.v.set(func() { b.endStop(oids[0], "canceled") })
		b.wantSetAgain("after the unnamed stop ended", oid, sent)
	})
	t.Run("a live stop that the open orders omit is kept", func(t *testing.T) {
		b, oid, sent := opened(t)
		b.v.set(func() { b.v.drop(oid) })
		b.wantNoNewStop("a live stop", oid, sent, 3)
		if b.dms("left the exchange") != 0 {
			t.Fatalf("alerts:\n%s", b.dmText())
		}
	})
	t.Run("failed order reads place nothing", func(t *testing.T) {
		b, oid, sent := opened(t)
		b.v.set(func() {
			b.endStop(oid, "canceled")
			b.v.fault = failing("orderStatus")
		})
		b.wantNoNewStop("with an unreadable status", oid, sent, 3)
		b.v.set(func() { b.v.fault = failing("openOrders", "frontendOpenOrders") })
		b.wantNoNewStop("with unreadable open orders", oid, sent, 2)
		if b.dms("no new stop is placed") != 1 || b.dms("left the exchange") != 0 {
			t.Fatalf("alerts:\n%s", b.dmText())
		}
		b.v.set(func() { b.v.fault = nil })
		b.wantSetAgain("after the reads recovered", oid, sent)
	})
	t.Run("a stop that filled is booked and not placed again", func(t *testing.T) {
		b, oid, sent := opened(t)
		b.v.set(func() { b.endStop(oid, "filled") })
		b.v.set(func() {
			b.v.statuses[strconv.FormatInt(oid, 10)]["order"].(map[string]any)["order"].(map[string]any)["sz"] = "0.0"
		})
		b.wantNoNewStop("before the account shows the fill", oid, sent, 2)
		b.v.set(func() { b.v.fill(oid, map[string]any{"b": false, "p": "1960", "s": "0.5", "r": true}, "ETH") })
		for range 3 {
			b.cycle()
		}
		if opens, closes, _ := b.tradeRows(); b.pos() != nil || opens != 1 || closes != 1 || b.stopOrders() != sent {
			t.Fatalf("position %+v, %d opens, %d closes, %d stop orders", b.pos(), opens, closes, b.stopOrders())
		}
	})
}

func pctStopLossCase(t *testing.T, engine, reply string) {
	b := newPctStopBench(t, engine, pctStopStrategy(2))
	b.mustOpen("long")
	b.cycle()
	b.env.mu.Lock()
	oid := b.pos().StopLossOID
	clearRecordedStopLoss(b.pos())
	b.env.mu.Unlock()
	cycles, perCycle := 3, 1
	b.v.set(func() {
		b.v.drop(oid)
		switch reply {
		case "refused":
			b.v.script = func(a hlSentAction, _ int, w http.ResponseWriter) bool {
				if !isPctStopOrder(a) {
					return false
				}
				hlExchangeReply(w, "order", map[string]any{"error": "Too many open orders"})
				return true
			}
		case "not sent":
			cycles, perCycle = 1, 0
			reads := 0
			b.v.fault = func(r hlReadsRequest, _ int, _ http.ResponseWriter) bool {
				if r.Type == "clearinghouseState" {
					if reads++; reads == 2 {
						b.v.srv.Listener.Close()
					}
				}
				return false
			}
		case "unknown":
			b.v.script = func(a hlSentAction, _ int, w http.ResponseWriter) bool { return isPctStopOrder(a) && hlTestHangUp(w) }
			b.v.fault = func(r hlReadsRequest, _ int, w http.ResponseWriter) bool {
				if r.Type == "openOrders" {
					w.WriteHeader(http.StatusInternalServerError)
				}
				return r.Type == "openOrders"
			}
		}
	})
	sent := b.stopOrders()
	if reply != "" {
		for n := 1; n <= cycles; n++ {
			b.cycle()
			want := sent + n*perCycle
			if reply == "unknown" {
				want = sent + 1
			}
			if pos := b.pos(); b.stopOrders() != want || stopOverrideHold(pos) != "" || pos.StopLossOID != 0 || pos.StopOverride.LastTriggerPx != 1960 {
				t.Fatalf("%s, cycle %d: %d stop orders, want %d; position %+v override %+v", reply, n, b.stopOrders(), want, pos, pos.StopOverride)
			}
		}
		alert := map[string]string{"refused": "the re-arm at $1960.0000 did not rest; the liquidation audit sets the percent stop again", "not sent": "the re-arm at $1960.0000 did not rest; the liquidation audit sets the percent stop again", "unknown": "returned an outcome that could NOT be read"}[reply]
		if n := b.dms(alert); n != 1 || b.dms("the percent stop of the open did not rest") != 0 {
			t.Fatalf("%s: %d owner alerts:\n%s", reply, n, b.dmText())
		}
		t.Logf("%s: %d cycles sent %d stop orders and one owner alert; hold %q, last trigger $%.0f", reply, cycles, b.stopOrders()-sent, stopOverrideHold(b.pos()), b.pos().StopOverride.LastTriggerPx)
	}
	b.v.set(func() { b.v.script, b.v.fault = nil, nil })
	if reply == "not sent" {
		again, err := net.Listen("tcp", b.v.srv.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { again.Close() })
		go http.Serve(again, b.v.srv.Config.Handler)
	}
	if reply != "" {
		b.restart()
	}
	total := b.stopOrders()
	for range 2 {
		b.cycle()
	}
	if reply == "unknown" {
		if oids, _, _ := b.slOnVenue(); len(oids) != 0 || b.stopOrders() != total {
			t.Fatalf("an unread re-arm was repeated: %v", oids)
		}
		return
	}
	b.wantOneStop("after the loss", 0.5, 1960)
	if n := b.stopOrders() - total; n != 1 {
		t.Fatalf("%d stops were sent after the restart, want one", n)
	}
}

func pctStopCloseCase(t *testing.T, engine string) {
	peer := pctStopStrategy(0)
	peer.ID = "hl-orders-peer"
	b := newPctStopBench(t, engine, pctStopStrategy(1), peer)
	b.mustOpen("long")
	b.cycle()
	if _, err := manualOpenCore(b.deps(), peer, manualOpenInputs{StrategyID: peer.ID, Side: "long", Size: 0.5, ATR: 40, SLPct: 3}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		b.cycle()
	}
	own, other := b.pos().StopLossOID, b.env.strat(peer.ID).Positions["ETH"].StopLossOID
	if resting := b.v.restingStops(); len(resting) != 2 || !slices.Contains(resting, own) || !slices.Contains(resting, other) || own == other {
		t.Fatalf("stops %v, own %d peer %d", resting, own, other)
	}
	b.v.set(func() { b.endStop(own, "canceled") })
	for range 3 {
		b.cycle()
	}
	again := b.pos().StopLossOID
	if resting := b.v.restingStops(); again <= 0 || again == own || math.Abs(b.pos().StopLossTriggerPx-1960) > 1e-6 || len(resting) != 2 || !slices.Contains(resting, again) || !slices.Contains(resting, other) || b.env.strat(peer.ID).Positions["ETH"].StopLossOID != other {
		t.Fatalf("after an outside cancel the venue rests %v, own %d peer %d: %s", resting, again, other, b.dmText())
	}
	if _, err := manualCloseCore(b.deps(), b.sc, manualCloseInputs{StrategyID: b.sc.ID}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		b.cycle()
	}
	if resting := b.v.restingStops(); b.pos() != nil || len(resting) != 1 || resting[0] != other || b.dms("still unresolved") != 0 {
		t.Fatalf("after the close the venue rests %v, the peer owns %d: %s", resting, other, b.dmText())
	}

}

func pctStopUnresolvedCloseCase(t *testing.T, engine string) {
	for _, found := range []bool{true, false} {
		t.Run(fmt.Sprintf("lookup works %t", found), func(t *testing.T) {
			b := newPctStopBench(t, engine, pctStopStrategy(1))
			b.v.after = func(a hlSentAction, w http.ResponseWriter) bool { return isPctStopOrder(a) && hlTestHangUp(w) }
			deaf := true
			b.v.fault = func(r hlReadsRequest, _ int, w http.ResponseWriter) bool {
				if deaf && r.Type == "orderStatus" {
					w.WriteHeader(http.StatusInternalServerError)
					return true
				}
				return false
			}
			b.mustOpen("long")
			b.cycle()
			b.v.set(func() { deaf = !found })
			res, err := manualCloseCore(b.deps(), b.sc, manualCloseInputs{StrategyID: b.sc.ID})
			if err != nil {
				t.Fatal(err)
			}
			b.cycle()
			resting := len(b.v.restingStops())
			if b.pos() != nil || b.v.size("ETH") != 0 {
				t.Fatalf("position %+v, venue %v", b.pos(), b.v.size("ETH"))
			}
			if found && (resting != 0 || b.dms("still unresolved") != 0) {
				t.Fatalf("%d stops rest: %s", resting, b.dmText())
			}
			if !found && (b.dms("still unresolved") != 1 || !strings.Contains(res.uiMessage(), "is not resolved")) {
				t.Fatalf("no notice of the unresolved stop: %s\n%s", b.dmText(), res.uiMessage())
			}
		})
	}
}

func pctStopQueueFailureCase(t *testing.T, engine string) {
	fail := func(b *pctStopBench) (*manualCoreResult, error) {
		if _, err := b.env.fileFor(b.sc.ID).db.Exec(`CREATE TRIGGER no_queue BEFORE INSERT ON pending_manual_actions BEGIN SELECT RAISE(ABORT, 'disk full'); END`); err != nil {
			b.t.Fatal(err)
		}
		res, err := b.open("long")
		if err == nil {
			b.t.Fatal("the open reported success without a queue row")
		}
		if _, derr := b.env.fileFor(b.sc.ID).db.Exec(`DROP TRIGGER no_queue`); derr != nil {
			b.t.Fatal(derr)
		}
		return res, err
	}
	t.Run("closes the size and the stop", func(t *testing.T) {
		b := newPctStopBench(t, engine, pctStopStrategy(1))
		fail(b)
		if b.v.size("ETH") != 0 || len(b.v.restingStops()) != 0 || b.dms("auto-flattened") != 1 {
			t.Fatalf("venue size %v stops %v: %s", b.v.size("ETH"), b.v.restingStops(), b.dmText())
		}
	})
	t.Run("does not close after a full stop fill", func(t *testing.T) {
		b := newPctStopBench(t, engine, pctStopStrategy(1))
		b.fillStop("", "filled", "0.0")
		res, _ := fail(b)
		if n := len(b.v.sentTypes()); n != 2 || b.dms("No close was sent") != 1 || !strings.Contains(res.uiMessage(), "No close was sent") {
			t.Fatalf("sent %v: %s", b.v.sentTypes(), b.dmText())
		}
		for range 4 {
			b.cycle()
		}
		opens, closes, _ := b.tradeRows()
		want := 0
		if engine == hlReadsGo {
			want = 1
		}
		if opens != want || closes != want || b.pos() != nil || len(b.v.sentTypes()) != 2 {
			t.Fatalf("opens %d closes %d, want %d of each: %s", opens, closes, want, b.dmText())
		}
	})
	t.Run("reports an unproven stop", func(t *testing.T) {
		b := newPctStopBench(t, engine, pctStopStrategy(1))
		b.v.script = func(a hlSentAction, _ int, w http.ResponseWriter) bool { return isPctStopOrder(a) && hlTestHangUp(w) }
		res, _ := fail(b)
		if b.v.size("ETH") != 0 || b.dms("is not proven") == 0 || b.dms("auto-flattened") != 0 || !strings.Contains(res.uiMessage(), "is not proven") {
			t.Fatalf("venue size %v: %s", b.v.size("ETH"), b.dmText())
		}
		pctStopNeverBooked(t, b, "")
		b.v.set(func() { b.v.script = nil })
		b.mustOpen("long")
		b.cycle()
		b.wantOneStop("after the next open", 0.5, 1960)
	})
	t.Run("finds and cancels a stop that rests after a lost reply", func(t *testing.T) {
		b := newPctStopBench(t, engine, pctStopStrategy(1))
		b.v.after = func(a hlSentAction, w http.ResponseWriter) bool { return isPctStopOrder(a) && hlTestHangUp(w) }
		fail(b)
		if b.v.size("ETH") != 0 || len(b.v.restingStops()) != 0 || b.dms("auto-flattened") != 1 || b.dms("is not proven") != 0 {
			t.Fatalf("venue size %v stops %v: %s", b.v.size("ETH"), b.v.restingStops(), b.dmText())
		}
	})
	if engine != hlReadsGo {
		return
	}
	hangUp := func(a hlSentAction, _ int, w http.ResponseWriter) bool { return isPctStopOrder(a) && hlTestHangUp(w) }
	isClose := func(a hlSentAction) bool { return a.Type == "order" && !isPctStopOrder(a) && a.order()["r"] == true }
	for name, tc := range map[string]struct {
		lookup, settle, kept bool
		setup                func(b *pctStopBench)
		size                 float64
	}{
		"the stop never arrived": {lookup: true, settle: true, setup: func(b *pctStopBench) { b.v.script = hangUp }},
		"the stop rests and the lookup fails": {settle: true, setup: func(b *pctStopBench) {
			b.v.after = func(a hlSentAction, w http.ResponseWriter) bool { return hangUp(a, 0, w) }
		}},
		"the stop filled in part": {lookup: true, settle: true, setup: func(b *pctStopBench) { b.fillStop("0.2", "canceled", "0.3") }},
		"the venue refuses the cancel of the stop": {lookup: true, settle: true, setup: func(b *pctStopBench) {
			b.v.script = func(a hlSentAction, _ int, w http.ResponseWriter) bool {
				if a.Type != "cancel" && a.Type != "cancelByCloid" {
					return false
				}
				hlExchangeReply(w, "cancel", map[string]any{"error": "Cannot cancel now"})
				return true
			}
		}},
		"the order record cannot be settled": {lookup: true, kept: true, setup: func(b *pctStopBench) { b.v.script = hangUp }},
		"the cleanup close fills in part": {lookup: true, settle: true, kept: true, size: 0.3, setup: func(b *pctStopBench) {
			b.v.script = func(a hlSentAction, nth int, w http.ResponseWriter) bool {
				if isClose(a) {
					b.v.fillSize = "0.2"
				}
				return hangUp(a, nth, w)
			}
		}},
		"the cleanup close fills and its reply is lost": {lookup: true, settle: true, kept: true, setup: func(b *pctStopBench) {
			b.v.script = hangUp
			b.v.after = func(a hlSentAction, w http.ResponseWriter) bool { return isClose(a) && hlTestHangUp(w) }
		}},
	} {
		for _, shared := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, peer on the coin %t", name, shared), func(t *testing.T) {
				peer := pctStopStrategy(0)
				peer.ID = "hl-orders-peer"
				b := newPctStopBench(t, engine, pctStopStrategy(1), peer)
				held := tc.size
				if shared {
					held += 0.5
					if _, err := manualOpenCore(b.deps(), peer, manualOpenInputs{StrategyID: peer.ID, Side: "long", Size: 0.5, ATR: 40, SLPct: 3}); err != nil {
						t.Fatal(err)
					}
					b.cycle()
				}
				tc.setup(b)
				if !tc.lookup {
					b.v.fault = func(r hlReadsRequest, _ int, w http.ResponseWriter) bool {
						if r.Type == "orderStatus" {
							w.WriteHeader(http.StatusInternalServerError)
						}
						return r.Type == "orderStatus"
					}
				}
				db := b.env.fileFor(b.sc.ID).db
				if !tc.settle {
					if _, err := db.Exec(`CREATE TRIGGER no_settle BEFORE UPDATE ON hl_send_intents WHEN NEW.status = 'settled' AND NEW.kind = 'manual' BEGIN SELECT RAISE(ABORT, 'disk full'); END`); err != nil {
						t.Fatal(err)
					}
				}
				res, _ := fail(b)
				if !tc.settle {
					if _, err := db.Exec(`DROP TRIGGER no_settle`); err != nil {
						t.Fatal(err)
					}
				}
				if got := b.v.size("ETH"); math.Abs(got-held) > 1e-9 {
					t.Fatalf("the venue holds %v, want %v: %s", got, held, b.dmText())
				}
				b.v.set(func() { b.v.script, b.v.after, b.v.fault, b.v.fillSize = nil, nil, nil, "" })
				peerID := ""
				if shared {
					peerID = peer.ID
				}
				pctStopNeverBooked(t, b, peerID)
				if why := newHLSendRecord(b.env.store, nil).attach(hlStrategyWriteAuth(b.sc, "ETH", hlWriteExecute), b.sc.ID, hlIntentManual, hlSendRequest{}).record.entryHold("ETH"); (why != "") != tc.kept {
					t.Fatalf("the order record holds new entries: %q, want a hold %t\n%s", why, tc.kept, b.dmText())
				}
				if !tc.kept {
					b.mustOpen("long")
				} else if _, err := b.open("long"); err == nil {
					t.Fatal("a new entry passed the kept order record")
				}
				t.Logf("venue %v, hold kept %t, alerts:\n%s\n%s", b.v.size("ETH"), tc.kept, b.dmText(), res.uiMessage())
			})
		}
	}
	t.Run("a cleanup close that never arrived leaves one tracked open", func(t *testing.T) {
		b := newPctStopBench(t, engine, pctStopStrategy(1))
		b.v.script = func(a hlSentAction, nth int, w http.ResponseWriter) bool {
			return hangUp(a, nth, w) || (isClose(a) && hlTestHangUp(w))
		}
		fail(b)
		b.v.set(func() { b.v.script = nil })
		for range 6 {
			b.cycle()
		}
		if opens, closes, _ := b.tradeRows(); opens != 1 || closes != 0 || b.pos() == nil || b.pos().Quantity != 0.5 || b.v.size("ETH") != 0.5 {
			t.Fatalf("opens %d closes %d position %+v: %s", opens, closes, b.pos(), b.dmText())
		}
	})
}

func pctStopNeverBooked(t *testing.T, b *pctStopBench, peerID string) {
	t.Helper()
	sent := len(b.v.sentTypes())
	for n := range 4 {
		if n == 3 {
			b.restart()
		}
		b.cycle()
		if b.pos() != nil || len(b.queue()) != 0 || len(b.env.strat(b.sc.ID).TradeHistory) != 0 {
			t.Fatalf("cycle %d booked the closed open: position %+v queue %+v\n%s", n, b.pos(), b.queue(), b.dmText())
		}
		if peerID == "" {
			continue
		}
		if pos := b.env.strat(peerID).Positions["ETH"]; pos == nil || pos.Quantity != 0.5 || len(b.env.strat(peerID).TradeHistory) != 1 {
			t.Fatalf("cycle %d changed the peer: %+v\n%s", n, pos, b.dmText())
		}
	}
	if got := len(b.v.sentTypes()); got != sent {
		t.Fatalf("the cycles sent %d more signed requests: %v", got-sent, b.v.sentTypes()[sent:])
	}
}

func pctStopOtherOwnersCase(t *testing.T, engine string) {
	mult, wide := 0.5, 2.0
	ratchet, trailing, regime := hlOrdersStrategy("manual"), hlOrdersStrategy("manual"), hlOrdersStrategy("manual")
	ratchet.TrailingStopATRMult, trailing.TrailingStopATRMult = &wide, &mult
	ratchet.CloseStrategy = &StrategyRef{Name: "trailing_tp_ratchet", Params: map[string]interface{}{
		"tp_tiers": []any{map[string]any{"atr_multiple": 2.0, "close_fraction": 0.0, "trailing_mult_after": 0.5}}}}
	regime.StopLossATRMultRegime = &RegimeATRBlock{TrendRegime: map[string]RegimeATREntry{"trending_up": {ATR: 1.5}, "trending_down": {ATR: 1.5}, "ranging": {ATR: 0.75}}}
	for name, sc := range map[string]StrategyConfig{"ratchet": ratchet, "trailing ATR": trailing, "regime ATR": regime} {
		t.Run(name, func(t *testing.T) {
			b := newPctStopBench(t, engine, sc)
			b.mustOpen("long")
			b.cycle()
			b.env.mu.Lock()
			b.pos().Regime = "ranging"
			b.env.mu.Unlock()
			for range 5 {
				b.cycle()
			}
			if name == "regime ATR" {
				b.env.cfg.Strategies[0].StopLossATRMultRegime, b.env.cfg.Strategies[0].StopLossATRMult = nil, &mult
			}
			b.restart()
			for range 4 {
				b.cycle()
			}
			b.wantOneStop("after ten cycles, a reload and a restart", 0.5, 1960)
			if n := b.stopOrders(); n != 1 {
				t.Fatalf("%d stops were sent, want one", n)
			}
			if _, err := manualAddCore(b.deps(), b.env.cfg.Strategies[0], manualAddInputs{StrategyID: sc.ID, Size: 0.25}); err != nil {
				t.Fatal(err)
			}
			for range 3 {
				b.cycle()
			}
			b.wantOneStop("after manual-add", 0.75, 1960)
		})
	}
}

func pctStopCrashCase(t *testing.T, engine string) {
	for _, reply := range []string{"rests", "fills", "is refused", "is lost"} {
		t.Run("the stop "+reply, func(t *testing.T) {
			b := newPctStopBench(t, engine, pctStopStrategy(1))
			switch reply {
			case "fills":
				b.fillStop("", "filled", "0.0")
			case "is refused":
				b.v.script = func(a hlSentAction, _ int, w http.ResponseWriter) bool {
					if isPctStopOrder(a) {
						hlExchangeReply(w, "order", map[string]any{"error": "Too many open orders"})
					}
					return isPctStopOrder(a)
				}
			case "is lost":
				b.v.after = func(a hlSentAction, w http.ResponseWriter) bool { return isPctStopOrder(a) && hlTestHangUp(w) }
			}
			prev := runHyperliquidExecuteFn
			runHyperliquidExecuteFn = func(auth hlWriteAuth, script, symbol, side string, size, stopLossPct float64, cancelOID int64, prevQty float64, marginMode string, leverage float64, mode hlCloseMode, snapshot hlExecuteSnapshot, extra ...int64) (*HyperliquidExecuteResult, string, error) {
				_, _, _ = RunHyperliquidExecute(auth, script, symbol, side, size, stopLossPct, cancelOID, prevQty, marginMode, leverage, mode, snapshot, extra...)
				panic(hlOrdersCrash{})
			}
			t.Cleanup(func() { runHyperliquidExecuteFn = prev })
			if !hlOrdersUntilCrash(func() { _, _ = b.open("long") }) {
				t.Fatal("the open did not reach the crash point")
			}
			runHyperliquidExecuteFn = prev
			sent := len(b.v.sentTypes())
			b.restart()
			for range 8 {
				b.cycle()
			}
			opens, closes, _ := b.tradeRows()
			switch reply {
			case "fills":
				if opens != 1 || closes != 1 || b.pos() != nil {
					t.Fatalf("opens %d closes %d position %+v: %s", opens, closes, b.pos(), b.dmText())
				}
			case "is refused":
				if opens != 1 || closes != 0 || stopOverrideHold(b.pos()) != stopHoldRefused {
					t.Fatalf("opens %d closes %d position %+v: %s", opens, closes, b.pos(), b.dmText())
				}
			default:
				b.wantOneStop("after recovery", 0.5, 1960)
			}
			if got := len(b.v.sentTypes()); got != sent {
				t.Fatalf("recovery sent %d more signed requests", got-sent)
			}
		})
	}
}

func pctStopStorageCase(t *testing.T, engine string) {
	t.Run("an older file opens twice", func(t *testing.T) {
		b := newPctStopBench(t, engine, pctStopStrategy(1))
		b.env.strat(b.sc.ID).Positions["ETH"] = &Position{Symbol: "ETH", TradePositionID: "old", Quantity: 0.5, InitialQuantity: 0.5, AvgCost: 2000, Side: "long", Multiplier: 1, Leverage: 1, OwnerStrategyID: b.sc.ID, EntryATR: 40, OpenedAt: b.clock.Now()}
		b.env.saveAll()
		for _, table := range []string{"positions", "trades", "pending_manual_actions"} {
			if _, err := b.env.fileFor(b.sc.ID).db.Exec("ALTER TABLE " + table + " DROP COLUMN stop_override_json"); err != nil {
				t.Fatal(err)
			}
		}
		for range 2 {
			b.restart()
			if pos := b.pos(); pos == nil || pos.Quantity != 0.5 || pos.StopOverride != nil {
				t.Fatalf("position %+v", pos)
			}
			b.env.saveAll()
		}
	})
	t.Run("an unreadable record holds and an operator clears it", func(t *testing.T) {
		b := newPctStopBench(t, engine, pctStopStrategy(1))
		b.mustOpen("long")
		b.cycle()
		oid := b.pos().StopLossOID
		if _, err := b.env.fileFor(b.sc.ID).db.Exec(`UPDATE positions SET stop_override_json = '{"version":'`); err != nil {
			t.Fatal(err)
		}
		sent := b.stopOrders()
		b.restart()
		for range 3 {
			b.cycle()
		}
		if stopOverrideHold(b.pos()) != stopHoldUnresolved || b.pos().StopLossOID != oid || b.stopOrders() != sent || b.dms("cannot be looked up") != 1 {
			t.Fatalf("position %+v after %d more stops: %s", b.pos(), b.stopOrders()-sent, b.dmText())
		}
		if _, err := manualUpdateSLCore(b.deps(), b.sc, manualSLInputs{StrategyID: b.sc.ID, Trigger: 1950}); err != nil {
			t.Fatal(err)
		}
		b.cycle()
		b.wantOneStop("after the operator set a stop", 0.5, 1950)
	})
}
