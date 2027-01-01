package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"trading-scheduler/internal/hlsign"
)

const hlReadsAccount = "0xabababababababababababababababababababab"

type hlReadsRequest struct {
	Type      string
	Path      string
	Agent     string
	OID       any
	StartTime int64
	EndTime   int64
	Coin      string
}

type hlReadsVenue struct {
	t        *testing.T
	srv      *httptest.Server
	mu       sync.Mutex
	statuses map[string]map[string]any
	open     []map[string]any
	frontend []map[string]any
	fills    []map[string]any
	events   map[string][]map[string]any
	pageSize int
	position any
	coins    []map[string]any
	fault    func(r hlReadsRequest, nth int, w http.ResponseWriter) bool
	mids     map[string]any
	exchange func(w http.ResponseWriter, r *http.Request, body []byte)
	requests []hlReadsRequest
}

func newHLReadsVenue(t *testing.T) *hlReadsVenue {
	t.Helper()
	v := &hlReadsVenue{t: t, statuses: map[string]map[string]any{}, pageSize: 500,
		position: map[string]any{"marginSummary": map[string]any{"accountValue": "0.0"}, "assetPositions": []any{}, "withdrawable": "0.0"}, mids: map[string]any{"BTC": "2000", "ETH": "2000"},
		coins: []map[string]any{{"name": "BTC", "szDecimals": 5, "maxLeverage": 50}, {"name": "ETH", "szDecimals": 4, "maxLeverage": 50}}}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	v.srv = &httptest.Server{Listener: ln, Config: &http.Server{Handler: v}}
	v.srv.Start()
	t.Cleanup(v.srv.Close)
	return v
}

func (v *hlReadsVenue) set(fn func()) {
	v.mu.Lock()
	defer v.mu.Unlock()
	fn()
}

func (v *hlReadsVenue) count(reqType string, agent string) int {
	v.mu.Lock()
	defer v.mu.Unlock()
	n := 0
	for _, r := range v.requests {
		if (reqType == "" || r.Type == reqType) && strings.Contains(r.Agent, agent) {
			n++
		}
	}
	return n
}

func (v *hlReadsVenue) order(oid int64, cloid, coin, status, orig, left string, placedMs, statusMs int64) {
	reply := map[string]any{"status": "order", "order": map[string]any{"status": status, "statusTimestamp": statusMs, "order": map[string]any{
		"oid": oid, "cloid": nil, "coin": coin, "side": "B", "limitPx": "2000", "sz": left, "origSz": orig, "timestamp": placedMs, "triggerPx": "0.0", "isTrigger": false}}}
	if cloid != "" {
		reply["order"].(map[string]any)["order"].(map[string]any)["cloid"] = cloid
	}
	v.set(func() {
		v.statuses[strconv.FormatInt(oid, 10)] = reply
		if cloid != "" {
			v.statuses[strings.ToLower(cloid)] = reply
		}
	})
}

func hlReadsFill(oid, tid int64, coin, size, px, fee string, timeMs int64) map[string]any {
	return map[string]any{"coin": coin, "px": px, "sz": size, "side": "B", "time": timeMs, "startPosition": "0.0", "dir": "Open Long", "closedPnl": "1.25",
		"hash": fmt.Sprintf("0x%064x", tid), "oid": oid, "crossed": true, "fee": fee, "tid": tid, "feeToken": "USDC", "twapId": nil}
}

func (v *hlReadsVenue) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	if r.URL.Path == "/exchange" && v.exchange != nil {
		v.exchange(w, r, body)
		return
	}
	var req struct {
		Type      string `json:"type"`
		OID       any    `json:"oid"`
		StartTime int64  `json:"startTime"`
		EndTime   int64  `json:"endTime"`
		Req       struct {
			Coin      string `json:"coin"`
			Interval  string `json:"interval"`
			StartTime int64  `json:"startTime"`
			EndTime   int64  `json:"endTime"`
		} `json:"req"`
	}
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.UseNumber()
	_ = dec.Decode(&req)
	rec := hlReadsRequest{Type: req.Type, Path: r.URL.Path, Agent: r.UserAgent(), OID: req.OID, StartTime: req.StartTime, EndTime: req.EndTime, Coin: req.Req.Coin}
	v.mu.Lock()
	v.requests = append(v.requests, rec)
	nth := 0
	for _, prior := range v.requests {
		if prior.Type == rec.Type {
			nth++
		}
	}
	fault := v.fault
	v.mu.Unlock()
	if fault != nil && fault(rec, nth, w) {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	var out any
	switch req.Type {
	case "meta":
		out = map[string]any{"universe": v.coins, "marginTables": []any{}}
	case "metaAndAssetCtxs":
		ctxs := make([]any, len(v.coins))
		for i := range ctxs {
			ctxs[i] = map[string]any{"funding": "0.0000125", "markPx": "2000", "oraclePx": "2000", "midPx": "2000", "openInterest": "1000", "premium": "0", "dayNtlVlm": "1000000", "prevDayPx": "2000"}
		}
		out = []any{map[string]any{"universe": v.coins}, ctxs}
	case "spotMeta":
		out = map[string]any{"universe": []any{}, "tokens": []any{}}
	case "allMids":
		out = v.mids
	case "clearinghouseState":
		out = v.position
	case "openOrders":
		out = append([]map[string]any{}, v.open...)
	case "frontendOpenOrders":
		out = append([]map[string]any{}, v.frontend...)
	case "orderStatus":
		if reply, ok := v.statuses[strings.ToLower(fmt.Sprint(req.OID))]; ok {
			out = reply
		} else {
			out = map[string]any{"status": "unknownOid"}
		}
	case "userFillsByTime":
		page := []map[string]any{}
		for _, f := range v.fills {
			at, timed := f["time"].(int64)
			if timed && (at < req.StartTime || (req.EndTime > 0 && at > req.EndTime)) {
				continue
			}
			if page = append(page, f); len(page) == v.pageSize {
				break
			}
		}
		out = page
	case "userFunding", "userNonFundingLedgerUpdates":
		page := []map[string]any{}
		for _, ev := range v.events[req.Type] {
			if ev["time"].(int64) >= req.StartTime && len(page) < v.pageSize {
				page = append(page, ev)
			}
		}
		out = page
	case "candleSnapshot":
		step, _ := hlCandleIntervalMs(req.Req.Interval)
		rows := []map[string]any{}
		for open := req.Req.StartTime / step * step; open <= req.Req.EndTime && len(rows) < 5000; open += step {
			if open < req.Req.StartTime {
				continue
			}
			px := 50 + float64((open/step)%97)*0.37
			rows = append(rows, map[string]any{"t": open, "T": open + step - 1, "s": req.Req.Coin, "i": req.Req.Interval, "o": fmt.Sprint(px), "c": fmt.Sprint(px + 0.1),
				"h": fmt.Sprint(px + 1.3), "l": fmt.Sprint(px - 0.9), "v": "12.5", "n": 7})
		}
		out = rows
	default:
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	_ = json.NewEncoder(w).Encode(out)
}

func useHLReads(t *testing.T, mode, mainnet, testnet string) {
	t.Helper()
	useHLInfoURLs(t, mainnet, testnet)
	t.Setenv("HYPERLIQUID_ACCOUNT_ADDRESS", hlReadsAccount)
	prevSel, prevBudget, prevLots := hlReadSelectionState.Load(), hlReadBudgetState.Load(), hlLotMetadata
	t.Cleanup(func() {
		hlReadSelectionState.Store(prevSel)
		hlReadBudgetState.Store(prevBudget)
		hlLotMetadata = prevLots
	})
	hlLotMetadata = newHLLotMetadataCache(context.Background())
	hlReadBudgetState.Store(newHLReadBudget(nil))
	hlReadSelectionState.Store(&hlReadSelection{Mode: mode, Generation: 1})
}

func hlReadsPosition(coin, size string) map[string]any {
	return map[string]any{"withdrawable": "812.5", "marginSummary": map[string]any{"accountValue": "10000.0"}, "assetPositions": []any{map[string]any{"type": "oneWay", "position": map[string]any{
		"coin": coin, "szi": size, "entryPx": "2000", "liquidationPx": "1500.5", "leverage": map[string]any{"type": "cross", "value": 5}}}}}
}

func hlReadsLimitFixture(t *testing.T, v *hlReadsVenue) (*Config, *AppState, *StateDB, StrategyConfig, func() []manualAlert) {
	t.Helper()
	sc, state := newLimitTestStrategy()
	cfg := &Config{Strategies: []StrategyConfig{sc}}
	db := newLimitTestStateDB(t)
	withStubbedLimitDeps(t, RunHyperliquidLimitStatus, noCancelExpected(t))
	limitFillExposureAlerts.reset()
	placed := time.Now().Add(-10 * time.Minute)
	if _, err := db.InsertPendingLimitOrder(PendingLimitOrder{StrategyID: sc.ID, Symbol: "ETH", Side: "long", OrderOID: 9001,
		LimitPrice: 2000, OrderSize: 0.5, TIF: "Alo", EntryATR: 50, CreatedAt: placed.UTC()}); err != nil {
		t.Fatal(err)
	}
	v.order(9001, "", "ETH", "open", "0.5", "0.2", placed.UnixMilli(), placed.UnixMilli())
	v.set(func() {
		v.open = []map[string]any{{"coin": "ETH", "oid": 9001, "side": "B", "limitPx": "2000", "sz": "0.2", "origSz": "0.5", "timestamp": placed.UnixMilli()}}
		v.position = hlReadsPosition("ETH", "0.3")
		v.fills = nil
		for i := int64(0); i < 500; i++ {
			v.fills = append(v.fills, hlReadsFill(700, 1000+i, "BTC", "0.1", "100", "0.01", placed.UnixMilli()+1+i))
		}
		v.fills = append(v.fills, hlReadsFill(9001, 1, "ETH", "0.1", "1999", "0.1", placed.UnixMilli()+600),
			hlReadsFill(9001, 2, "ETH", "0.2", "1996", "0.2", placed.UnixMilli()+601))
	})
	var mu sync.RWMutex
	return cfg, state, db, sc, func() []manualAlert {
		hlReadBudgetState.Store(newHLReadBudget(nil))
		return reconcilePendingLimitOrders(state, cfg, openTestStore(t, db), &mu, nil, nil)
	}
}

func TestHLReadsLimitOrdersBookOnceAfterFailedReads(t *testing.T) {
	v, mainnet := newHLReadsVenue(t), newHLReadsVenue(t)
	useHLReads(t, hlReadsGo, mainnet.srv.URL, v.srv.URL)
	t.Setenv("HYPERLIQUID_TESTNET", "1")
	_, state, db, sc, poll := hlReadsLimitFixture(t, v)

	replies := map[string]func(w http.ResponseWriter){
		"closed": func(w http.ResponseWriter) {
			if c, _, err := w.(http.Hijacker).Hijack(); err == nil {
				c.Close()
			}
		},
		"429":     func(w http.ResponseWriter) { w.WriteHeader(http.StatusTooManyRequests) },
		"500":     func(w http.ResponseWriter) { w.WriteHeader(http.StatusInternalServerError) },
		"garbage": func(w http.ResponseWriter) { _, _ = w.Write([]byte("<html>")) },
		"null":    func(w http.ResponseWriter) { _, _ = w.Write([]byte("null")) },
		"object":  func(w http.ResponseWriter) { _, _ = w.Write([]byte("{}")) },
	}
	for _, at := range []struct {
		reqType string
		nth     int
	}{{"meta", 1}, {"orderStatus", 1}, {"openOrders", 1}, {"userFillsByTime", 1}, {"userFillsByTime", 2}, {"clearinghouseState", 1}} {
		for _, kind := range sortedStringKeys(replies) {
			t.Run(fmt.Sprintf("%s-%d-%s", at.reqType, at.nth, kind), func(t *testing.T) {
				hlLotMetadata = newHLLotMetadataCache(context.Background())
				var hit atomic.Bool
				v.set(func() {
					v.requests = nil
					v.fault = func(r hlReadsRequest, nth int, w http.ResponseWriter) bool {
						if r.Type != at.reqType || nth != at.nth {
							return false
						}
						hit.Store(true)
						replies[kind](w)
						return true
					}
				})
				if alerts := poll(); len(alerts) != 0 {
					t.Fatalf("a failed read booked a fill: %+v", alerts)
				}
				if !hit.Load() {
					t.Fatalf("the pass never sent %s request %d", at.reqType, at.nth)
				}
				rows, err := db.LoadPendingLimitOrders()
				if err != nil || len(rows) != 1 || rows[0].FilledSize != 0 || state.Strategies[sc.ID].Positions["ETH"] != nil {
					t.Fatalf("a failed read changed the row or the book: rows=%+v err=%v pos=%+v", rows, err, state.Strategies[sc.ID].Positions["ETH"])
				}
			})
		}
	}

	v.set(func() { v.fault = nil; v.requests = nil })
	if alerts := poll(); len(alerts) != 1 {
		t.Fatalf("the good poll booked %d alerts, want 1", len(alerts))
	}
	pos := state.Strategies[sc.ID].Positions["ETH"]
	if pos == nil || pos.Quantity != 0.3 || pos.AvgCost != 1997 {
		t.Fatalf("booked position %+v, want 0.3 at 1997", pos)
	}
	if alerts := poll(); len(alerts) != 0 || pos.Quantity != 0.3 {
		t.Fatalf("the same fill was booked twice: alerts=%d qty=%v", len(alerts), pos.Quantity)
	}

	placed := time.Now().Add(-10 * time.Minute).UnixMilli()
	v.order(9001, "", "ETH", "canceled", "0.5", "0.2", placed, placed+1000)
	poll()
	if rows, _ := db.LoadPendingLimitOrders(); len(rows) != 1 {
		t.Fatalf("a cancelled order that the open list still carries lost its row: %+v", rows)
	}
	v.set(func() { v.open = nil })
	poll()
	if rows, _ := db.LoadPendingLimitOrders(); len(rows) != 0 {
		t.Fatalf("the row of a cancelled, off-book and fully booked order stayed: %+v", rows)
	}
	if n := mainnet.count("", ""); n != 0 {
		t.Fatalf("a testnet pass sent %d requests to mainnet: %+v", n, mainnet.requests)
	}
}

func TestHLReadsEntryRecoveryBooksOnceAndHoldsOnConflicts(t *testing.T) {
	for _, tc := range []struct {
		name   string
		broken bool
	}{{name: "conflicting duplicate fill", broken: true}, {name: "proven fill"}} {
		t.Run(tc.name, func(t *testing.T) {
			clk := bindEntryTestClock(t, 0)
			env, sc := entryTestUnknownAttempt(t, clk)
			v := newHLReadsVenue(t)
			useHLReads(t, hlReadsGo, v.srv.URL, "http://127.0.0.1:1")
			t.Setenv("HYPERLIQUID_ACCOUNT_ADDRESS", entryTestHLAddress)
			backdateEntryDeadlines(t, clk, env, sc.ID)
			var in *entryIntent
			for _, i := range env.strat(sc.ID).EntryGuard.Intents {
				in = i
			}
			req, err := parseEntryIntentRequest(in)
			if err != nil {
				t.Fatal(err)
			}
			at := req.SubmittedAtMs + 1000
			v.order(901, in.ClientOrderID, "BTC", "filled", "0.4", "0.0", at, at)
			v.order(902, in.InitialStopClientID, "BTC", "open", "0.4", "0.4", at, at)
			v.set(func() {
				v.fills = []map[string]any{hlReadsFill(901, 1, "BTC", "0.25", "100", "0.01", at), hlReadsFill(901, 2, "BTC", "0.15", "101", "0.008", at)}
				if tc.broken {
					v.fills = append(v.fills, hlReadsFill(901, 2, "BTC", "0.15", "109", "0.008", at))
				}
			})
			recoverEntryIntents(env.cfg, env.state, env.store, &env.mu, nil, nil, clk.now())
			qty, _ := env.position(sc.ID, "BTC")
			if tc.broken {
				if qty != 0 || env.openTradeRows(sc.ID) != 0 || env.intentStatuses(sc.ID)[0] == entryIntentCommitted {
					t.Fatalf("conflicting fill evidence resolved the attempt: qty=%v statuses=%v", qty, env.intentStatuses(sc.ID))
				}
				return
			}
			if qty != 0.4 || env.openTradeRows(sc.ID) != 1 || env.intentStatuses(sc.ID)[0] != entryIntentCommitted {
				t.Fatalf("recovery booked qty=%v trades=%d statuses=%v", qty, env.openTradeRows(sc.ID), env.intentStatuses(sc.ID))
			}
			if oid := env.strat(sc.ID).Positions["BTC"].StopLossOID; oid != 902 {
				t.Fatalf("recovered stop %d, want 902", oid)
			}
		})
	}
}

func TestHLReadsBudgetKeepsRoomForProtectiveReads(t *testing.T) {
	v := newHLReadsVenue(t)
	useHLReads(t, hlReadsGo, v.srv.URL, "http://127.0.0.1:1")
	e := newFAEnv(t)
	o := e.owner("embedded", &feedBudgetConfig{PerMinute: 1000, Startup: 1, WeightPerMinute: feedIntPtr(400), WeightStartup: feedIntPtr(0), WeightReserve: feedIntPtr(100)})
	e.settle(o)
	hlReadBudgetState.Store(newHLReadBudget(o.l))
	at := time.Now().Add(-time.Minute).UnixMilli()
	v.order(9001, "", "ETH", "filled", "0.5", "0.0", at, at)
	v.set(func() { v.fills = []map[string]any{hlReadsFill(9001, 1, "ETH", "0.5", "2000", "0.1", at)} })

	o.l.setProtectiveDemand(300)
	refused := 0
	for i := 0; i < 8 && refused == 0; i++ {
		if err := faFetch(e, o, string(feedRestCorrection)); err != nil {
			refused = i
			if !strings.Contains(err.Error(), feedWeightCauseExhausted) {
				t.Fatalf("feed refusal %v, want %s", err, feedWeightCauseExhausted)
			}
		}
	}
	if refused == 0 {
		t.Fatal("feed reads used the room that belongs to protective reads")
	}
	res, _, err := RunHyperliquidLimitStatus(hyperliquidCheckScript, "ETH", []int64{9001}, at)
	if err != nil || res.Error != "" || len(res.Orders) != 1 || !*res.Orders[0].FillsProven || res.Orders[0].FilledSize != 0.5 {
		t.Fatalf("the protective read beside a refused feed read: %+v err=%v", res, err)
	}
	charged, _, permits := faCharged(e.record(), o.a.key)
	if permits != 0 || charged <= 100 {
		t.Fatalf("the host record holds charged=%d permits=%d, so the read is outside the shared record", charged, permits)
	}

	owner := hlOrdersStrategy("perps")
	t.Setenv("HYPERLIQUID_SECRET_KEY", hlOrdersTestKey)
	hlReadSelectionState.Store(&hlReadSelection{Mode: hlReadsGo, Orders: hlReadsGo, Generation: 1})
	var signed atomic.Int64
	v.set(func() {
		v.open = []map[string]any{{"coin": "ETH", "oid": 41, "side": "A", "sz": "0.5"}}
		v.exchange = func(w http.ResponseWriter, _ *http.Request, _ []byte) {
			signed.Add(1)
			hlExchangeReply(w, "cancel", "success")
		}
	})
	cancel := func() *HyperliquidStopLossUpdateResult {
		stop, _, _ := RunHyperliquidUpdateStopLoss(hlStrategyWriteAuth(owner, "ETH", hlWriteStop), owner.Script, "ETH", "long", 0, 0, 41)
		return stop
	}
	o.l.setActionDemand(200)
	exhausted := false
	for i := 0; i < 20 && !exhausted; i++ {
		status, _, _ := RunHyperliquidLimitStatus(hyperliquidCheckScript, "ETH", []int64{9001}, at)
		exhausted = status == nil || status.Error != "" || len(status.Orders) == 0 || !*status.Orders[0].FillsProven
	}
	if stop := cancel(); !exhausted || !stop.CancelStopLossSucceeded || signed.Load() != 1 {
		t.Fatalf("a signed cancel beside refused feed and protective reads (refused=%t): %+v sent=%d", exhausted, stop, signed.Load())
	}

	store := openTestStore(t, newLimitTestStateDB(t))
	entry := func() *HyperliquidExecuteResult {
		res, _, _ := RunHyperliquidExecute(hlOrdersRecord(store, owner, hlIntentSignal, 0, hlWriteExecute), owner.Script, "ETH", "buy", 0.5, 0, 0, 0, "", 0, hlCloseModeNone, hlExecuteSnapshot{})
		return res
	}
	alerts := func() (out []string) {
		for _, ev := range o.a.sharedReport() {
			if ev.Kind == "protective_unrecorded" {
				out = append(out, formatFeedSharedAlert(ev, "fixture", "i", o.a.key))
			}
		}
		return out
	}
	broken := func(name string, fail func(point string) error, repair func(), sent int64) {
		e.settle(o)
		charged, _, _ := faCharged(e.record(), o.a.key)
		feedAuthorityHook = fail
		before := v.count("", "")
		res, _, err := RunHyperliquidLimitStatus(hyperliquidCheckScript, "ETH", []int64{9001}, at)
		refused := entry()
		if err != nil || *res.Orders[0].FillsProven || res.Orders[0].FillsReason != "retryable" || refused.OrderOutcome != hlOrderOutcomeNotSent || !strings.Contains(refused.Error, feedWeightCauseSharedStorage) || v.count("", "") != before || signed.Load() != sent {
			t.Fatalf("%s must refuse the read and the entry unsent: %+v %+v err=%v sent=%d", name, res, refused, err, v.count("", "")-before)
		}
		time.Sleep(feedAuthorityFaultRetry + 50*time.Millisecond)
		began := time.Now()
		first, second := cancel(), cancel()
		took := time.Since(began)
		feedAuthorityHook = nil
		repair()
		if !first.CancelStopLossSucceeded || !second.CancelStopLossSucceeded || signed.Load() != sent+2 || took > 3*time.Second {
			t.Fatalf("%s must not stop or repeat a signed cancel: %+v %+v sent=%d in %s", name, first, second, signed.Load()-sent, took)
		}
		time.Sleep(feedAuthorityFaultRetry + 50*time.Millisecond)
		o.a.heartbeatOnce(context.Background())
		o.a.heartbeatOnce(context.Background())
		after, _, open := faCharged(e.record(), o.a.key)
		if want := 2 * (hlReadOpenOrdersWeight + 1); after-charged != want || open != 0 {
			t.Fatalf("%s: the record gained %d weight and %d open, want %d", name, after-charged, open, want)
		}
		t.Logf("%s: 2 signed cancels in %s, entry and read held, %d weight added to the record later", name, took.Round(time.Millisecond), after-charged)
	}
	o.l.setProtectiveDemand(0)
	o.l.setActionDemand(0)
	alerts()
	lock, err := os.OpenFile(o.a.lockPath(), os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	broken("a record that another process locks", func(point string) error {
		if point == "reserve:before" {
			return syscall.Flock(int(lock.Fd()), syscall.LOCK_EX)
		}
		return nil
	}, func() { syscall.Flock(int(lock.Fd()), syscall.LOCK_UN) }, 1)
	if got := alerts(); len(got) != 0 {
		t.Fatalf("a busy record sent %q", got)
	}
	broken("a failed shared record", func(point string) error { return fmt.Errorf("controlled shared storage failure at %s", point) }, func() {}, 3)
	if got := alerts(); len(got) != 1 || !strings.Contains(got[0], "OUTSIDE THE SHARED WEIGHT RECORD") {
		t.Fatalf("owner messages for one outage: %q", got)
	}
	broken("a record that cannot be saved", func(point string) error {
		if point == "write" {
			return errors.New("controlled full disk")
		}
		return nil
	}, func() {}, 5)
	if got := alerts(); len(got) != 0 {
		t.Fatalf("a repeated outage sent %q again", got)
	}
	e.settle(o)
	feedAuthorityHook = func(point string) error { return fmt.Errorf("controlled long outage at %s", point) }
	if stop := cancel(); !stop.CancelStopLossSucceeded {
		t.Fatalf("a signed cancel at the start of a long outage: %+v", stop)
	}
	if got := alerts(); len(got) != 0 {
		t.Fatalf("an outage inside the alert gap sent %q", got)
	}
	o.a.reportMu.Lock()
	o.a.unrecordedAt = time.Now().Add(-feedUnrecordedAlertGap)
	o.a.reportMu.Unlock()
	cancel()
	cancel()
	if got := alerts(); len(got) != 1 || !strings.Contains(got[0], "OUTSIDE THE SHARED WEIGHT RECORD") {
		t.Fatalf("an outage that continues past the alert gap must give one owner message: %q", got)
	}
	cancel()
	if got := alerts(); len(got) != 0 {
		t.Fatalf("one long outage sent %q again", got)
	}
	feedAuthorityHook = nil
	o.a.heartbeatOnce(context.Background())
	want := signed.Load()
	for saves := 1; saves <= 5; saves++ {
		e.settle(o)
		charged, _, _ := faCharged(e.record(), o.a.key)
		seen := 0
		feedAuthorityHook = func(point string) error {
			if point == "write" {
				if seen++; seen > saves {
					return errors.New("controlled full disk")
				}
			}
			return nil
		}
		stop := cancel()
		feedAuthorityHook = nil
		o.a.heartbeatOnce(context.Background())
		want++
		after, _, open := faCharged(e.record(), o.a.key)
		if !stop.CancelStopLossSucceeded || signed.Load() != want || after-charged != hlReadOpenOrdersWeight+1 || open != 0 {
			t.Fatalf("a record that fails after %d saves: %+v sent=%d of %d, weight %d, open %d", saves, stop, signed.Load(), want, after-charged, open)
		}
	}
	e.settle(o)
	if err := os.Remove(o.a.recordPath()); err != nil {
		t.Fatal(err)
	}
	o.a.heartbeatOnce(context.Background())
	if refused := entry(); !strings.Contains(refused.Error, feedWeightCauseSharedHold) || e.record().Recovery == nil {
		t.Fatalf("an entry in a recovery hold: %+v", refused)
	}
	if stop := cancel(); !stop.CancelStopLossSucceeded || signed.Load() != want+1 {
		t.Fatalf("a signed cancel in a recovery hold: %+v sent=%d", stop, signed.Load())
	}
	e.settle(o)
	if res := entry(); res.OrderOutcome == hlOrderOutcomeNotSent {
		t.Fatalf("an entry after the record works again: %+v", res)
	}
}

func TestHLReadsRefusalsAndExceptionsPerProcess(t *testing.T) {
	v := newHLReadsVenue(t)
	useHLReads(t, hlReadsGo, v.srv.URL, "http://127.0.0.1:1")

	t.Setenv("HYPERLIQUID_SECRET_KEY", hlOrdersTestKey)
	owner := hlOrdersStrategy("perps")
	cancel := func() string {
		hlReadSelectionState.Store(&hlReadSelection{Mode: hlReadsGo, Orders: hlReadsGo, Generation: currentHLReadSelection().Generation})
		res, _, err := RunHyperliquidCancelOrder(hlStrategyWriteAuth(owner, "ETH", hlWriteCancel).forOrder(5), owner.Script, "ETH", 5)
		if n := v.count("exchange/cancel", ""); err != nil || res == nil || n != 0 {
			t.Fatalf("a refused cancel sent %d requests: %+v err=%v", n, res, err)
		}
		return res.Error
	}
	hlReadBudgetState.Store(nil)
	if msg := cancel(); !strings.Contains(msg, errHLReadBudgetNotReady.Error()) {
		t.Fatalf("a signed cancel before the budget: %q", msg)
	}
	if _, readErr, err := RunHyperliquidListOpenOrderOIDs(hyperliquidCheckScript, "ETH"); err != nil || readErr != errHLReadBudgetNotReady.Error() {
		t.Fatalf("a read before the budget: readErr=%q err=%v", readErr, err)
	}

	websocket := newFeedRequestLedger(nil, false, nil)
	installHLReadBudget(websocket)
	v.set(func() {
		v.fault = func(r hlReadsRequest, _ int, w http.ResponseWriter) bool {
			if r.Type != "allMids" {
				return false
			}
			w.WriteHeader(http.StatusTooManyRequests)
			return true
		}
	})
	if _, err := hlPostInfoTo(withFeedReason(withFeedLedger(context.Background(), websocket), string(feedRestCorrection)), v.srv.URL, map[string]string{"type": "allMids"}, 1<<20); err == nil {
		t.Fatal("the feed read must fail on 429")
	}
	if _, readErr, _ := RunHyperliquidListOpenOrderOIDs(hyperliquidCheckScript, "ETH"); readErr == "" || v.count("frontendOpenOrders", "") != 0 {
		t.Fatalf("a read during the feed's host pause: readErr=%q sent=%d", readErr, v.count("frontendOpenOrders", ""))
	}
	if msg := cancel(); !strings.Contains(msg, errFeedHostPaused.Error()) {
		t.Fatalf("a signed cancel during the feed's host pause: %q", msg)
	}
	publishHLReadSelection(&Config{HyperliquidClient: &HyperliquidClientConfig{Reads: hlReadsPython}})
	publishHLReadSelection(&Config{HyperliquidClient: &HyperliquidClientConfig{Reads: hlReadsGo, Orders: hlReadsGo}})
	status := hlReadsStatus([]StrategyConfig{{ID: "x", Platform: "hyperliquid", Script: "custom/check.py"}})
	if status.Configured != hlReadsGo || status.Effective != hlReadsMixed || status.Generation != 3 || len(status.Budget.HostPause) == 0 {
		t.Fatalf("status after two reloads %+v budget %+v", status, status.Budget)
	}
	t.Setenv("HYPERLIQUID_ACCOUNT_ADDRESS", "")
	noAccount := hlReadsStatus([]StrategyConfig{owner})
	t.Setenv("HYPERLIQUID_ACCOUNT_ADDRESS", hlReadsAccount)
	if status.OrdersConfigured != hlReadsGo || status.OrdersEffective != hlReadsMixed || noAccount.OrdersEffective != hlReadsPython {
		t.Fatalf("order engines: custom script %+v, no account %+v", status, noAccount)
	}

	v.set(func() {
		v.frontend = []map[string]any{{"coin": "ETH", "oid": 5, "side": "A", "sz": "bad"}}
		v.fault = nil
	})
	hlReadBudgetState.Store(newHLReadBudget(nil))
	if _, readErr, _ := RunHyperliquidListOpenOrderOIDs(hyperliquidCheckScript, "ETH"); !strings.Contains(readErr, "no usable size") {
		t.Fatalf("a malformed order was not refused: %q", readErr)
	}
	child := map[string]any{"oid": 8, "side": "A", "sz": "0.5", "isTrigger": true, "triggerPx": "1900", "reduceOnly": true, "orderType": "Stop Market"}
	v.set(func() {
		v.frontend = []map[string]any{{"coin": "ETH", "oid": 7, "side": "B", "sz": "0.5", "isTrigger": false, "triggerPx": "0.0", "orderType": "Limit", "children": []any{child}},
			{"coin": "BTC", "oid": 9, "side": "B", "sz": "1", "orderType": "Limit"}}
	})
	all, err := RunHyperliquidListAllOpenOrders(hyperliquidCheckScript)
	if err != nil || all.ReadErr != "" || len(all.Orders) != 3 || all.Orders[1].Coin != "ETH" || all.Orders[1].TriggerPx != 1900 ||
		all.Decimals["ETH"] != 4 || all.Decimals["BTC"] != 5 {
		t.Fatalf("all open orders %+v err=%v", all, err)
	}
}

func hlAccountLedgerEvent(at int64, delta map[string]any) map[string]any {
	return map[string]any{"time": at, "hash": fmt.Sprintf("0x%064x", at), "delta": delta}
}

func TestHLAccountReads(t *testing.T) {
	reads := map[feedRestReason]func() error{
		feedRestHLCycleState: func() error {
			state, err := readHyperliquidAccountState(hlReadsAccount, feedRestHLCycleState)
			if err == nil && (state.Target.Endpoint != hlInfoEndpoint() || state.Balance != 10000 || len(state.Positions) != 1) {
				return fmt.Errorf("account state %+v", state)
			}
			return err
		},
		feedRestHLCloseSizing: func() error {
			_, err := hlOnChainRefetcher(hlReadsAccount)()
			return err
		},
		feedRestHLCircuitClose: func() error { _, err := defaultHLStateFetcher(hlReadsAccount); return err },
		feedRestHLCapitalBasis: func() error { _, err := startupSharedWalletBalance("hyperliquid"); return err },
		feedRestHLBalanceReport: func() error {
			_, err := FetchPlatformBalance("hyperliquid", feedRestHLBalanceReport)
			return err
		},
		feedRestHLAccountJournal: func() error {
			_, fills := fetchHyperliquidUserFillsByTime(hlReadsAccount, 1)
			_, funding := fetchHyperliquidUserFunding(hlReadsAccount, 1)
			_, transfers := fetchHyperliquidLedgerUpdates(hlReadsAccount, 1)
			return errors.Join(fills, funding, transfers)
		},
		feedRestHLFillEvidence: func() error {
			_, err := readHyperliquidFillEvidence(hlReadsAccount, nil, time.Now())
			return err
		},
		feedRestTuningFlat: func() error {
			_, err := readHyperliquidFlatEvidence()(context.Background(), hlReadsAccount, "ETH")
			return err
		},
	}
	setup := func(t *testing.T, mode string) (mainnet, testnet *hlReadsVenue) {
		t.Helper()
		mainnet, testnet = newHLReadsVenue(t), newHLReadsVenue(t)
		useHLReads(t, mode, mainnet.srv.URL, testnet.srv.URL)
		hlReadBudgetState.Store(nil)
		installHLReadBudget(nil)
		for _, v := range []*hlReadsVenue{mainnet, testnet} {
			v.position = hlReadsPosition("ETH", "0.5")
		}
		return mainnet, testnet
	}
	for _, mode := range []string{hlReadsGo, hlReadsPython} {
		for _, network := range []string{"", "1"} {
			t.Run(fmt.Sprintf("one network and one ledger with %s reads and testnet=%q", mode, network), func(t *testing.T) {
				used, other := setup(t, mode)
				if network == "1" {
					used, other = other, used
				}
				t.Setenv("HYPERLIQUID_TESTNET", network)
				ledger := hlReadBudgetState.Load().ledger
				for reason, read := range reads {
					if err := read(); err != nil {
						t.Fatalf("%s: %v", reason, err)
					}
					if ledger.snapshot().ByReason[string(reason)] == 0 {
						t.Fatalf("%s is not in the process record: %v", reason, ledger.snapshot().ByReason)
					}
				}
				if sent := ledger.snapshot().Total; sent != used.count("", "") || other.count("", "") != 0 {
					t.Fatalf("the record holds %d requests; the selected venue saw %d and the other venue saw %d", sent, used.count("", ""), other.count("", ""))
				}
				before := used.count("", "")
				if _, _, err := fetchHyperliquidState("0x00000000000000000000000000000000000000ff", feedRestHLCycleState); err == nil || used.count("", "") != before {
					t.Fatalf("a read of a different account: err=%v", err)
				}
			})
		}
	}
	t.Run("a venue pause stops every later read of each ledger", func(t *testing.T) {
		v, _ := setup(t, hlReadsPython)
		feed := newFeedRequestLedger(wtPolicy(1000, 0, 0), false, nil)
		hlReadBudgetState.Store(nil)
		installHLReadBudget(feed)
		v.set(func() {
			v.fault = func(r hlReadsRequest, _ int, w http.ResponseWriter) bool {
				w.Header().Set("Retry-After", "30")
				w.WriteHeader(http.StatusTooManyRequests)
				return true
			}
		})
		if err := reads[feedRestHLBalanceReport](); !errors.Is(err, errHLInfoRateLimited) {
			t.Fatalf("the read that meets the rate limit: %v", err)
		}
		v.set(func() { v.fault = nil })
		before := v.count("", "")
		for reason, read := range reads {
			if err := read(); !errors.Is(err, errFeedHostPaused) {
				t.Fatalf("%s in the pause: %v", reason, err)
			}
		}
		target := hlPositionTarget{Account: hlReadsAccount, Endpoint: hlInfoEndpoint()}
		_, killSwitch := newHLKillSwitchPositionReader(context.Background())(context.Background(), target)
		hlLotMetadata.RefreshInBackground()
		lots := hlLotMetadata.awaitRefresh(context.Background())
		_, mids := fetchHyperliquidMidsCtx(withFeedLedger(context.Background(), feed), []string{"ETH"})
		if !errors.Is(killSwitch, errFeedHostPaused) || !errors.Is(mids, errFeedHostPaused) || lots == nil || !strings.Contains(lots.Error(), "paused") || v.count("", "") != before {
			t.Fatalf("other ledgers in the pause: kill switch %v, lot sizes %v, feed %v, sent %d", killSwitch, lots, mids, v.count("", "")-before)
		}
	})
	t.Run("a used allowance holds the journal and sends protective reads as debt", func(t *testing.T) {
		v, _ := setup(t, hlReadsGo)
		at := time.Now().Add(-time.Hour).UnixMilli()
		v.set(func() {
			for i := range int64(400) {
				v.fills = append(v.fills, hlReadsFill(700+i, i+1, "ETH", "0.1", "2000", "0.01", at+i))
			}
		})
		l := hlReadBudgetState.Load().ledger
		if fills, err := fetchHyperliquidUserFillsByTime(hlReadsAccount, at); err != nil || len(fills) != 400 || l.weightStatus().SteadyUsed != 40 {
			t.Fatalf("400 fills charged %d weight, want 40: %d rows, %v", l.weightStatus().SteadyUsed, len(fills), err)
		}
		for reads[feedRestHLBalanceReport]() == nil {
		}
		before := v.count("", "")
		if err := reads[feedRestHLAccountJournal](); !errors.Is(err, errFeedBudgetExhausted) || v.count("", "") != before {
			t.Fatalf("a journal read with no allowance: %v, sent %d", err, v.count("", "")-before)
		}
		for _, reason := range []feedRestReason{feedRestHLCycleState, feedRestHLCloseSizing, feedRestHLCircuitClose, feedRestHLCapitalBasis} {
			if err := reads[reason](); err != nil {
				t.Fatalf("%s with no allowance: %v", reason, err)
			}
		}
		if st := l.weightStatus(); v.count("", "") != before+4 || st.Totals.Debt != 8 {
			t.Fatalf("protective reads sent %d with debt %d, want 4 and 8", v.count("", "")-before, st.Totals.Debt)
		}
	})
	t.Run("journals of two networks stay apart and read every page", func(t *testing.T) {
		mainnet, testnet := setup(t, hlReadsPython)
		db := newLimitTestStateDB(t)
		key := SharedWalletKey{Platform: "hyperliquid", Account: hlReadsAccount}
		start := time.Now().Add(-3 * time.Hour).Truncate(time.Second)
		cycle := func(network string, balance float64, now time.Time) *cashflowJournalReconcile {
			t.Helper()
			t.Setenv("HYPERLIQUID_TESTNET", network)
			ingestWalletLedgerEvents(db, NewAppState(), fetchWalletLedgerEvents(db, key, now), nil)
			rec := reconcileCashflowJournal(db, key, balance, 0, now)
			if rec == nil {
				return &cashflowJournalReconcile{}
			}
			return rec
		}
		cycle("", 1000, start)
		cycle("1", 50, start)
		for i := range int64(1200) {
			ev := hlAccountLedgerEvent(start.UnixMilli()+1000+i/2, map[string]any{"type": "funding", "coin": "ETH", "usdc": "0.5", "szi": "1", "fundingRate": "0.0001"})
			ev["hash"] = fmt.Sprintf("0x%064x", i)
			mainnet.events = map[string][]map[string]any{"userFunding": append(mainnet.events["userFunding"], ev)}
		}
		testnet.events = map[string][]map[string]any{"userNonFundingLedgerUpdates": {hlAccountLedgerEvent(start.UnixMilli()+2000, map[string]any{"type": "deposit", "usdc": "25"})}}
		var rec *cashflowJournalReconcile
		passes := 0
		for now := start.Add(time.Hour); passes < 6; now = now.Add(time.Minute) {
			rec = cycle("", 1600, now)
			passes++
			if rec.Usable {
				break
			}
		}
		if !rec.Usable || passes != 3 || math.Abs(rec.Drift) > 1e-6 {
			t.Fatalf("mainnet after %d passes: %+v", passes, rec)
		}
		if got := cycle("1", 75, start.Add(time.Hour)); !got.Usable || math.Abs(got.Drift) > 1e-6 || got.SettledSum != 25 {
			t.Fatalf("testnet beside the mainnet history: %+v", got)
		}
		if got := cycle("", 1600, start.Add(2*time.Hour)); !got.Usable || math.Abs(got.Drift) > 1e-6 || got.SettledSum != 600 {
			t.Fatalf("mainnet after the return: %+v", got)
		}
		for account, want := range map[string]float64{hlReadsAccount: 600, hlTestnetLedgerPrefix + hlReadsAccount: 25} {
			if sum, err := db.SumWalletTransfers("hyperliquid", account); err != nil || math.Abs(sum-want) > 1e-6 {
				t.Fatalf("wallet history of %s holds %v, want %v (%v)", account, sum, want, err)
			}
		}
	})
	t.Run("one fill history serves each candidate and a failed one proves nothing", func(t *testing.T) {
		v, _ := setup(t, hlReadsGo)
		withFastFillRetries(t)
		at := time.Now().Add(-time.Minute).UnixMilli()
		v.set(func() {
			v.fills = []map[string]any{hlReadsFill(41, 1, "ETH", "0.2", "1900", "0.2", at), hlReadsFill(41, 2, "ETH", "0.3", "1910", "0.3", at+1), hlReadsFill(77, 3, "BTC", "0.1", "60000", "1", at+2)}
			v.position = map[string]any{"marginSummary": map[string]any{"accountValue": "10000.0"}, "assetPositions": []any{}}
		})
		strategies := []StrategyConfig{{ID: "hl-a", Platform: "hyperliquid", Type: "perps", Args: []string{"hold", "ETH", "1h", "--mode=live"}},
			{ID: "hl-b", Platform: "hyperliquid", Type: "perps", Args: []string{"hold", "BTC", "1h", "--mode=live"}}}
		sync1 := func() *AppState {
			t.Helper()
			state := &AppState{Strategies: map[string]*StrategyState{
				"hl-a": {ID: "hl-a", Platform: "hyperliquid", Type: "perps", Cash: 1000, Positions: map[string]*Position{"ETH": {Symbol: "ETH", Quantity: 0.5, AvgCost: 2000, Side: "long",
					Multiplier: 1, Leverage: 5, OwnerStrategyID: "hl-a", StopLossOID: 41, StopLossTriggerPx: 1905}}},
				"hl-b": {ID: "hl-b", Platform: "hyperliquid", Type: "perps", Cash: 1000, Positions: map[string]*Position{"BTC": {Symbol: "BTC", Quantity: 0.1, AvgCost: 59000, Side: "long",
					Multiplier: 1, Leverage: 5, OwnerStrategyID: "hl-b"}}},
			}}
			logs, err := NewLogManager(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			var mu sync.RWMutex
			syncHyperliquidAccountPositions(strategies, state, &mu, logs, nil)
			return state
		}
		state := sync1()
		if reads := v.count("userFillsByTime", ""); reads != 1 {
			t.Fatalf("two closed positions read the fill history %d times, want 1", reads)
		}
		if h := state.Strategies["hl-a"].TradeHistory; len(h) != 1 || h[0].ExchangeOrderID != "41" || math.Abs(h[0].ExchangeFee-0.5) > 1e-9 {
			t.Fatalf("the stop fill is booked as %+v", h)
		}
		if h := state.Strategies["hl-b"].TradeHistory; len(h) != 1 || math.Abs(h[0].ExchangeFee-1) > 1e-9 {
			t.Fatalf("the external close is booked as %+v", h)
		}
		v.set(func() {
			v.fault = func(r hlReadsRequest, _ int, w http.ResponseWriter) bool {
				if r.Type != "userFillsByTime" {
					return false
				}
				_, _ = w.Write([]byte(`{"error":"temporary"}`))
				return true
			}
		})
		if h := sync1().Strategies["hl-a"].TradeHistory; len(h) != 1 || h[0].ExchangeOrderID == "41" || h[0].ExchangeFee == 0.5 {
			t.Fatalf("an unreadable fill history confirmed a stop fill: %+v", h)
		}
	})
}

func TestHLReadsNeverLeaveAFailedRequiredProxy(t *testing.T) {
	ca := newEgressTestCA(t)
	venue := startEgressFakeVenue(t, ca)
	down, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	proxy := startEgressTestProxy(t, "http", "", "", venue.addr, nil)
	useHLReads(t, hlReadsGo, "https://api.hyperliquid.xyz", "http://127.0.0.1:1")
	installTestEgress(t, proxy.url("127.0.0.1"), ca.pool, nil)
	if _, readErr, err := RunHyperliquidListOpenOrderOIDs(hyperliquidCheckScript, "ETH"); err != nil || readErr == "" || len(venue.seen()) != 1 {
		t.Fatalf("a read through the required proxy: readErr=%q err=%v seen=%v", readErr, err, venue.seen())
	}
	t.Setenv("HYPERLIQUID_SECRET_KEY", hlOrdersTestKey)
	signed := func() hlSendReply {
		op, err := beginHLOrderOp(hlStrategyWriteAuth(hlOrdersStrategy("perps"), "ETH", hlWriteCancel).withEngine(&hlReadSelection{Mode: hlReadsGo, Orders: hlReadsGo}), "ETH", feedRestHLSignedCancel, 10*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer op.end()
		return op.send(hlsign.Cancel{Asset: 1, OID: 5}, hlSendOptions{Reason: feedRestHLSignedCancel})
	}
	if reply := signed(); reply.Class != hlSendUnknown || !strings.Contains(reply.Detail, "http 404") {
		t.Fatalf("a signed action through the required proxy did not reach the venue: %+v", reply)
	}
	down.Close()
	installTestEgress(t, "http://"+down.Addr().String(), ca.pool, nil)
	for name, read := range map[string]func() string{
		"open orders": func() string {
			_, readErr, _ := RunHyperliquidListOpenOrderOIDs(hyperliquidCheckScript, "ETH")
			return readErr
		},
		"limit status": func() string {
			res, _, _ := RunHyperliquidLimitStatus(hyperliquidCheckScript, "ETH", []int64{1}, 1)
			return res.Orders[0].StatusError
		},
		"exposure": func() string {
			_, err := goHyperliquidExposure(currentHLReadSelection())
			return fmt.Sprint(err)
		},
		"account state": func() string {
			_, _, err := fetchHyperliquidState(hlReadsAccount, feedRestHLCycleState)
			return fmt.Sprint(err)
		},
		"account journal": func() string {
			_, err := fetchHyperliquidUserFunding(hlReadsAccount, 1)
			return fmt.Sprint(err)
		},
		"fill evidence": func() string {
			_, err := readHyperliquidFillEvidence(hlReadsAccount, nil, time.Now())
			return fmt.Sprint(err)
		},
	} {
		if msg := read(); !strings.Contains(msg, "proxy") {
			t.Errorf("%s with a failed proxy: %q", name, msg)
		}
	}
	if reply := signed(); reply.Class != hlSendNotSent || !strings.Contains(reply.Detail, "proxy") {
		t.Errorf("a signed action with a failed proxy: %+v", reply)
	}
	if seen := venue.seen(); len(seen) != 1 {
		t.Fatalf("the venue was reached after the proxy failed: %v", seen)
	}
}

func TestHLReadsDeadlineBoundsEveryPage(t *testing.T) {
	v := newHLReadsVenue(t)
	useHLReads(t, hlReadsGo, v.srv.URL, "http://127.0.0.1:1")
	at := time.Now().Add(-time.Hour).UnixMilli()
	v.set(func() {
		for i := int64(0); i < 1500; i++ {
			v.fills = append(v.fills, hlReadsFill(700, i+1, "BTC", "0.1", "100", "0.01", at+i))
		}
		v.fault = func(r hlReadsRequest, nth int, w http.ResponseWriter) bool {
			if r.Type == "userFillsByTime" {
				time.Sleep(700 * time.Millisecond)
			}
			return false
		}
	})
	began := time.Now()
	res, err := runFetchHLUserFillsWithTimeout(time.UnixMilli(at), time.Second, feedRestHLCloseFills)
	if res != nil || err == nil || time.Since(began) > 1800*time.Millisecond {
		t.Fatalf("a slow second page: res=%+v err=%v after %s", res, err, time.Since(began))
	}
	v.set(func() {
		v.fault = func(r hlReadsRequest, nth int, w http.ResponseWriter) bool {
			if r.Type == "userFillsByTime" && r.StartTime > at {
				w.WriteHeader(http.StatusInternalServerError)
				return true
			}
			return false
		}
	})
	hlReadBudgetState.Store(newHLReadBudget(nil))
	res, err = defaultHLKillSwitchNoFillRecoverer(time.UnixMilli(at))
	if err != nil || res.Error == "" || len(res.ByOID) != 0 {
		t.Fatalf("a failed second page kept partial fills: %+v err=%v", res, err)
	}
	if got := hlReadBudgetState.Load().ledger.snapshot().ByReason; !slices.Contains(sortedStringKeys(got), string(feedRestHLCloseFills)) {
		t.Fatalf("the kill switch history read has no protective reason: %v", got)
	}

	gate := make(chan struct{})
	arrived := make(chan struct{}, 8)
	hold := func(r hlReadsRequest, _ int, w http.ResponseWriter) bool {
		if r.Type == "openOrders" {
			arrived <- struct{}{}
			<-gate
		}
		return false
	}
	v.order(9001, "", "ETH", "filled", "0.5", "0.0", at, at)
	v.set(func() {
		v.fills = []map[string]any{hlReadsFill(9001, 1, "ETH", "0.5", "2000", "0.1", at)}
		v.fault = hold
	})
	hlReadBudgetState.Store(newHLReadBudget(nil))
	done := make(chan *HyperliquidLimitStatusResult, 1)
	read := func() {
		res, _, _ := RunHyperliquidLimitStatus(hyperliquidCheckScript, "ETH", []int64{9001}, at)
		done <- res
	}
	go read()
	<-arrived
	publishHLReadSelection(&Config{HyperliquidClient: &HyperliquidClientConfig{Reads: hlReadsPython}})
	close(gate)
	if res := <-done; !*res.Orders[0].FillsProven || currentHLReadSelection().Mode != hlReadsPython || v.count("userFillsByTime", "python") != 0 {
		t.Fatalf("a reload changed the engine of a read in progress: %+v", res)
	}

	publishHLReadSelection(&Config{HyperliquidClient: &HyperliquidClientConfig{Reads: hlReadsGo}})
	prev := shutdownSideEffectCtx
	ctx, cancel := context.WithCancel(context.Background())
	shutdownSideEffectCtx = ctx
	t.Cleanup(func() { shutdownSideEffectCtx = prev })
	gate = make(chan struct{})
	defer close(gate)
	go read()
	<-arrived
	cancel()
	drained := make(chan struct{})
	go func() { sideEffectWG.Wait(); close(drained) }()
	select {
	case <-drained:
	case <-time.After(3 * time.Second):
		t.Fatal("a cancelled read kept the shutdown drain open")
	}
	if res := <-done; *res.Orders[0].FillsProven || res.Orders[0].FillsReason != "retryable" {
		t.Fatalf("a read cancelled at the drain limit gave proof: %+v", res.Orders[0])
	}
}
