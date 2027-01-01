package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
	"golang.org/x/crypto/sha3"

	"trading-scheduler/internal/hlsign"
)

const hlOrdersTestKey = "0x0101010101010101010101010101010101010101010101010101010101010107"

type hlSentAction struct {
	Type    string
	Agent   string
	Body    string
	Nonce   uint64
	Expires int64
	Hash    string
	Action  map[string]any
}

func (a hlSentAction) order() map[string]any {
	rows, _ := a.Action["orders"].([]any)
	if a.Type == "batchModify" {
		rows, _ = a.Action["modifies"].([]any)
		row, _ := rows[0].(map[string]any)
		order, _ := row["order"].(map[string]any)
		return order
	}
	if len(rows) == 0 {
		return nil
	}
	order, _ := rows[0].(map[string]any)
	return order
}

type hlOrdersVenue struct {
	*hlReadsVenue
	mainnet  bool
	signer   string
	sent     []hlSentAction
	nextOID  int64
	fillSize string
	script   func(a hlSentAction, nth int, w http.ResponseWriter) bool
	after    func(a hlSentAction, w http.ResponseWriter) bool
	bad      []string
}

func newHLOrdersVenue(t *testing.T, mainnet bool) *hlOrdersVenue {
	t.Helper()
	key, err := hlsign.ParseKey(hlOrdersTestKey)
	if err != nil {
		t.Fatal(err)
	}
	v := &hlOrdersVenue{hlReadsVenue: newHLReadsVenue(t), mainnet: mainnet, signer: key.Address(), nextOID: 5000}
	v.exchange = v.serveExchange
	v.position = hlOrdersFlat()
	t.Cleanup(func() {
		if len(v.bad) != 0 {
			t.Errorf("the venue refused signed requests: %v", v.bad)
		}
	})
	return v
}

func hlOrdersFlat() map[string]any {
	return map[string]any{"assetPositions": []any{}, "withdrawable": "0.0", "marginSummary": map[string]any{"accountValue": "10000.0"}}
}

func useHLOrders(t *testing.T, mode string, v *hlOrdersVenue) {
	t.Helper()
	if v.mainnet {
		useHLReads(t, hlReadsGo, v.srv.URL, "http://127.0.0.1:1")
	} else {
		useHLReads(t, hlReadsGo, "http://127.0.0.1:1", v.srv.URL)
		t.Setenv("HYPERLIQUID_TESTNET", "1")
	}
	hlReadSelectionState.Store(&hlReadSelection{Mode: hlReadsGo, Orders: mode, Generation: 1})
	t.Setenv("HYPERLIQUID_SECRET_KEY", hlOrdersTestKey)
	prevDelay := hlFeeLookupDelay
	hlFeeLookupDelay = 0
	t.Cleanup(func() { hlFeeLookupDelay = prevDelay })
}

func hlTestKeccak(parts ...[]byte) []byte {
	h := sha3.NewLegacyKeccak256()
	for _, p := range parts {
		h.Write(p)
	}
	return h.Sum(nil)
}

func hlTestMsgpack(out []byte, dec *json.Decoder) []byte {
	tok, err := dec.Token()
	if err != nil {
		panic(err)
	}
	str := func(out []byte, s string) []byte {
		if len(s) < 32 {
			return append(append(out, 0xa0|byte(len(s))), s...)
		}
		return append(append(out, 0xd9, byte(len(s))), s...)
	}
	switch x := tok.(type) {
	case json.Delim:
		var body []byte
		n := 0
		for dec.More() {
			if x == '{' {
				key, _ := dec.Token()
				body = str(body, key.(string))
			}
			body = hlTestMsgpack(body, dec)
			n++
		}
		_, _ = dec.Token()
		head := byte(0x90)
		if x == '{' {
			head = 0x80
		}
		return append(append(out, head|byte(n)), body...)
	case string:
		return str(out, x)
	case bool:
		if x {
			return append(out, 0xc3)
		}
		return append(out, 0xc2)
	case json.Number:
		n, err := strconv.ParseUint(x.String(), 10, 64)
		if err != nil {
			panic(err)
		}
		switch {
		case n < 1<<7:
			return append(out, byte(n))
		case n < 1<<8:
			return append(out, 0xcc, byte(n))
		case n < 1<<16:
			return binary.BigEndian.AppendUint16(append(out, 0xcd), uint16(n))
		case n < 1<<32:
			return binary.BigEndian.AppendUint32(append(out, 0xce), uint32(n))
		}
		return binary.BigEndian.AppendUint64(append(out, 0xcf), n)
	}
	panic(fmt.Sprintf("unexpected action token %v", tok))
}

func (v *hlOrdersVenue) decode(body []byte) (hlSentAction, error) {
	var req struct {
		Action    json.RawMessage `json:"action"`
		Nonce     uint64          `json:"nonce"`
		Signature struct {
			R, S string
			V    byte
		} `json:"signature"`
		Vault   any    `json:"vaultAddress"`
		Expires *int64 `json:"expiresAfter"`
	}
	out := hlSentAction{Body: string(body)}
	if err := json.Unmarshal(body, &req); err != nil {
		return out, err
	}
	dec := json.NewDecoder(bytes.NewReader(req.Action))
	dec.UseNumber()
	data := append(binary.BigEndian.AppendUint64(hlTestMsgpack(nil, dec), req.Nonce), 0)
	if req.Expires != nil {
		out.Expires = *req.Expires
		data = binary.BigEndian.AppendUint64(append(data, 0), uint64(*req.Expires))
	}
	action := json.NewDecoder(bytes.NewReader(req.Action))
	action.UseNumber()
	if err := action.Decode(&out.Action); err != nil {
		return out, err
	}
	out.Type, _ = out.Action["type"].(string)
	out.Nonce = req.Nonce
	hash := hlTestKeccak(data)
	out.Hash = hex.EncodeToString(hash)
	source := "b"
	if v.mainnet {
		source = "a"
	}
	domain := hlTestKeccak(hlTestKeccak([]byte("EIP712Domain(string name,string version,uint256 chainId,address verifyingContract)")),
		hlTestKeccak([]byte("Exchange")), hlTestKeccak([]byte("1")), big.NewInt(1337).FillBytes(make([]byte, 32)), make([]byte, 32))
	digest := hlTestKeccak([]byte{0x19, 0x01}, domain, hlTestKeccak(hlTestKeccak([]byte("Agent(string source,bytes32 connectionId)")), hlTestKeccak([]byte(source)), hash))
	compact := make([]byte, 65)
	compact[0] = req.Signature.V
	for i, text := range []string{req.Signature.R, req.Signature.S} {
		n, ok := new(big.Int).SetString(strings.TrimPrefix(text, "0x"), 16)
		if !ok {
			return out, fmt.Errorf("signature part %q", text)
		}
		n.FillBytes(compact[1+32*i : 33+32*i])
	}
	pub, _, err := ecdsa.RecoverCompact(compact, digest)
	if err != nil {
		return out, err
	}
	if got := hlsign.PublicAddress(pub); got != v.signer || req.Vault != nil {
		return out, fmt.Errorf("signer %s vault %v, want %s and no vault", got, req.Vault, v.signer)
	}
	return out, nil
}

func hlExchangeReply(w http.ResponseWriter, kind string, status any) {
	_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "response": map[string]any{"type": kind, "data": map[string]any{"statuses": []any{status}}}})
}

func (v *hlOrdersVenue) serveExchange(w http.ResponseWriter, r *http.Request, body []byte) {
	a, err := v.decode(body)
	a.Agent = r.UserAgent()
	v.mu.Lock()
	defer v.mu.Unlock()
	if err != nil {
		v.bad = append(v.bad, err.Error())
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	v.sent = append(v.sent, a)
	v.requests = append(v.requests, hlReadsRequest{Type: "exchange/" + a.Type, Path: r.URL.Path, Agent: a.Agent})
	nth := 0
	for _, s := range v.sent {
		if s.Type == a.Type {
			nth++
		}
	}
	if v.script != nil && v.script(a, nth, w) {
		return
	}
	reply := v.apply(a)
	if v.after != nil && v.after(a, w) {
		return
	}
	reply(w)
}

func (v *hlOrdersVenue) coinOf(asset any) string {
	n, _ := asset.(json.Number).Int64()
	name, _ := v.coins[n]["name"].(string)
	return name
}

func (v *hlOrdersVenue) size(coin string) float64 {
	state, _ := v.position.(map[string]any)
	rows, _ := state["assetPositions"].([]any)
	for _, raw := range rows {
		pos := raw.(map[string]any)["position"].(map[string]any)
		if pos["coin"] == coin {
			size, _ := strconv.ParseFloat(fmt.Sprint(pos["szi"]), 64)
			return size
		}
	}
	return 0
}

func hlTestDrop(rows []map[string]any, oid int64) ([]map[string]any, bool) {
	out, found := []map[string]any{}, false
	for _, row := range rows {
		if fmt.Sprint(row["oid"]) == strconv.FormatInt(oid, 10) {
			found = true
			continue
		}
		out = append(out, row)
	}
	return out, found
}

func (v *hlOrdersVenue) drop(oid int64) bool {
	var found bool
	v.open, found = hlTestDrop(v.open, oid)
	v.frontend, _ = hlTestDrop(v.frontend, oid)
	return found
}

func (v *hlOrdersVenue) record(oid int64, order map[string]any, coin, status, left string) {
	at := hlNonceNow().UnixMilli()
	triggerPx := any("0.0")
	if kind, _ := order["t"].(map[string]any); kind != nil {
		if trigger, ok := kind["trigger"].(map[string]any); ok {
			triggerPx = trigger["triggerPx"]
		}
	}
	reply := map[string]any{"status": "order", "order": map[string]any{"status": status, "statusTimestamp": at, "order": map[string]any{
		"oid": oid, "cloid": order["c"], "coin": coin, "side": hlTestSide(order), "limitPx": order["p"], "sz": left, "origSz": order["s"], "timestamp": at, "triggerPx": triggerPx, "isTrigger": triggerPx != "0.0"}}}
	v.statuses[strconv.FormatInt(oid, 10)] = reply
	if cloid, _ := order["c"].(string); cloid != "" {
		v.statuses[strings.ToLower(cloid)] = reply
	}
}

func hlTestSide(order map[string]any) string {
	if order["b"] == true {
		return "B"
	}
	return "A"
}

func (v *hlOrdersVenue) rest(oid int64, order map[string]any, coin string) {
	kind, _ := order["t"].(map[string]any)
	row := map[string]any{"coin": coin, "oid": oid, "side": hlTestSide(order), "limitPx": order["p"], "sz": order["s"], "origSz": order["s"],
		"reduceOnly": order["r"], "isTrigger": false, "triggerPx": "0.0", "orderType": "Limit", "children": []any{}}
	if trigger, ok := kind["trigger"].(map[string]any); ok {
		row["isTrigger"], row["triggerPx"], row["orderType"] = true, trigger["triggerPx"], "Stop Market"
	}
	v.open, v.frontend = append(v.open, row), append(v.frontend, row)
	v.record(oid, order, coin, "open", fmt.Sprint(order["s"]))
}

func (v *hlOrdersVenue) stop(oid int64, coin, side, size, trigger string) {
	v.set(func() {
		v.rest(oid, map[string]any{"b": side == "B", "p": trigger, "s": size, "r": true, "t": map[string]any{"trigger": map[string]any{"triggerPx": trigger}}}, coin)
	})
}

func (v *hlOrdersVenue) apply(a hlSentAction) func(w http.ResponseWriter) {
	switch a.Type {
	case "updateLeverage":
		return func(w http.ResponseWriter) {
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "response": map[string]any{"type": "default"}})
		}
	case "cancel", "cancelByCloid":
		row := a.Action["cancels"].([]any)[0].(map[string]any)
		oid := int64(0)
		if a.Type == "cancel" {
			oid, _ = row["o"].(json.Number).Int64()
		} else if known, ok := v.statuses[strings.ToLower(fmt.Sprint(row["cloid"]))]; ok {
			oid = known["order"].(map[string]any)["order"].(map[string]any)["oid"].(int64)
		}
		if !v.drop(oid) {
			return func(w http.ResponseWriter) {
				hlExchangeReply(w, "cancel", map[string]any{"error": "Order was never placed, already canceled, or filled."})
			}
		}
		if known, ok := v.statuses[strconv.FormatInt(oid, 10)]; ok {
			known["order"].(map[string]any)["status"] = "canceled"
		}
		return func(w http.ResponseWriter) { hlExchangeReply(w, "cancel", "success") }
	}
	order := a.order()
	if a.Type == "batchModify" {
		old, _ := a.Action["modifies"].([]any)[0].(map[string]any)["oid"].(json.Number).Int64()
		v.drop(old)
		if known, ok := v.statuses[strconv.FormatInt(old, 10)]; ok {
			known["order"].(map[string]any)["status"] = "canceled"
		}
		order = map[string]any{"a": order["a"], "b": order["b"], "p": order["p"], "s": order["s"], "r": order["r"], "t": order["t"], "c": order["c"]}
	}
	coin := v.coinOf(order["a"])
	v.nextOID++
	oid := v.nextOID
	limit, _ := order["t"].(map[string]any)["limit"].(map[string]any)
	if limit["tif"] != "Ioc" {
		v.rest(oid, order, coin)
		return func(w http.ResponseWriter) {
			hlExchangeReply(w, "order", map[string]any{"resting": map[string]any{"oid": oid}})
		}
	}
	return v.fill(oid, order, coin)
}

func (v *hlOrdersVenue) fill(oid int64, order map[string]any, coin string) func(w http.ResponseWriter) {
	size := fmt.Sprint(order["s"])
	if v.fillSize != "" {
		size = v.fillSize
	}
	px, qty := fmt.Sprint(v.mids[coin]), 0.0
	qty, _ = strconv.ParseFloat(size, 64)
	signed := qty
	if order["b"] != true {
		signed = -qty
	}
	net, _ := strconv.ParseFloat(strconv.FormatFloat(v.size(coin)+signed, 'f', 8, 64), 64)
	v.position = hlOrdersFlat()
	if net != 0 {
		v.position = hlReadsPosition(coin, strconv.FormatFloat(net, 'f', -1, 64))
	}
	v.record(oid, order, coin, "filled", "0.0")
	f := hlReadsFill(oid, oid*10, coin, size, px, "0.42", hlNonceNow().UnixMilli())
	f["cloid"], f["side"] = order["c"], hlTestSide(order)
	v.fills = append(v.fills, f)
	return func(w http.ResponseWriter) {
		hlExchangeReply(w, "order", map[string]any{"filled": map[string]any{"oid": oid, "totalSz": size, "avgPx": px}})
	}
}

func (v *hlOrdersVenue) sentTypes() []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	out := make([]string, 0, len(v.sent))
	for _, a := range v.sent {
		out = append(out, a.Type)
	}
	return out
}

func hlTestHangUp(w http.ResponseWriter) bool {
	if c, _, err := w.(http.Hijacker).Hijack(); err == nil {
		c.Close()
	}
	return true
}

func hlOrdersStrategy(kind string) StrategyConfig {
	return StrategyConfig{ID: "hl-orders-" + kind, Type: kind, Platform: "hyperliquid", Symbol: "ETH", Script: hyperliquidCheckScript, Direction: DirectionBoth,
		Args: []string{"hold", "ETH", "1h", "--mode=live"}, Capital: 10000, Leverage: 1, SizingLeverage: 1, MaxDrawdownPct: 50}
}

func hlOrdersRecord(store *StateStore, sc StrategyConfig, kind string, bookQty float64, ops hlWriteOp) hlWriteAuth {
	return newHLSendRecord(store, nil).attach(hlStrategyWriteAuth(sc, "ETH", ops), sc.ID, kind, hlSendRequest{BookQty: bookQty})
}

func (v *hlOrdersVenue) restingStops() []int64 {
	v.mu.Lock()
	defer v.mu.Unlock()
	var out []int64
	for _, row := range v.open {
		if row["isTrigger"] == true {
			out = append(out, row["oid"].(int64))
		}
	}
	return out
}

func TestHLOrdersSendOnceWithUniqueNonces(t *testing.T) {
	sc := hlOrdersStrategy("perps")
	open := func(store *StateStore) *HyperliquidExecuteResult {
		t.Helper()
		res, _, err := RunHyperliquidExecute(hlOrdersRecord(store, sc, hlIntentSignal, 0, hlWriteExecute), sc.Script, "ETH", "buy", 0.5, 0, 0, 0, "", 0, hlCloseModeNone, hlExecuteSnapshot{})
		if res == nil {
			t.Fatalf("the open returned no result: %v", err)
		}
		return res
	}
	for name, reply := range map[string]func(w http.ResponseWriter) bool{
		"timeout":    func(http.ResponseWriter) bool { time.Sleep(2500 * time.Millisecond); return true },
		"disconnect": hlTestHangUp,
		"redirect": func(w http.ResponseWriter) bool {
			w.Header().Set("Location", "/exchange")
			w.WriteHeader(http.StatusTemporaryRedirect)
			return true
		},
		"rate limited": func(w http.ResponseWriter) bool { w.WriteHeader(http.StatusTooManyRequests); return true },
		"server error": func(w http.ResponseWriter) bool { w.WriteHeader(http.StatusInternalServerError); return true },
		"bad body":     func(w http.ResponseWriter) bool { _, _ = w.Write([]byte(`{"status":"ok"`)); return true },
	} {
		t.Run(name, func(t *testing.T) {
			v := newHLOrdersVenue(t, true)
			useHLOrders(t, hlReadsGo, v)
			store := openTestStore(t, newLimitTestStateDB(t))
			prev := shutdownSideEffectCtx
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			shutdownSideEffectCtx = ctx
			defer func() { shutdownSideEffectCtx = prev; cancel() }()
			v.after = func(_ hlSentAction, w http.ResponseWriter) bool { return reply(w) }
			res := open(store)
			if got := v.sentTypes(); len(got) != 1 || res.OrderOutcome != "unknown" || res.Execution != nil {
				t.Fatalf("sent %v with outcome %q execution %+v, want one request and unknown", got, res.OrderOutcome, res.Execution)
			}
			rows, err := store.unresolvedHLSendIntents()
			if err != nil || len(rows) != 1 || rows[0].Status != hlIntentUnknown {
				t.Fatalf("the uncertain send left the records %+v err=%v", rows, err)
			}
			again := open(store)
			if got := v.sentTypes(); len(got) != 1 || again.OrderOutcome != hlOrderOutcomeNotSent || !strings.Contains(again.Error, rows[0].ID) {
				t.Fatalf("a second open during the uncertain one: sent %v result %+v", got, again)
			}
			if paused := hlReadBudgetState.Load().ledger.pausedUntil(feedHostOf(v.srv.URL)).After(time.Now()); paused != (name == "rate limited") {
				t.Fatalf("host pause %t after %s", paused, name)
			}
		})
	}

	t.Run("concurrent sends", func(t *testing.T) {
		v := newHLOrdersVenue(t, false)
		useHLOrders(t, hlReadsGo, v)
		prev := hlNonceNow
		t.Cleanup(func() { hlNonceNow = prev })
		start := time.Now().Add(time.Hour)
		var calls atomic.Int64
		hlNonceNow = func() time.Time { return start.Add(-time.Duration(calls.Add(1)/10) * time.Second) }
		const n = 30
		for i := int64(0); i < n; i++ {
			v.stop(100+i, "ETH", "A", "0.1", "1900")
		}
		var wg sync.WaitGroup
		for i := int64(0); i < n; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if i == n/2 {
					publishHLReadSelection(&Config{HyperliquidClient: &HyperliquidClientConfig{Reads: hlReadsGo, Orders: hlReadsGo}})
				}
				res, _, err := RunHyperliquidCancelOrder(hlStrategyWriteAuth(sc, "ETH", hlWriteCancel).forOrder(100+i), sc.Script, "ETH", 100+i)
				if err != nil || res.Error != "" {
					t.Errorf("cancel %d: %+v err=%v", 100+i, res, err)
				}
			}()
		}
		wg.Wait()
		seen := map[uint64]bool{}
		for _, a := range v.sent {
			if seen[a.Nonce] || a.Nonce < uint64(start.Add(-time.Minute).UnixMilli()) {
				t.Fatalf("nonce %d is repeated or behind the counter", a.Nonce)
			}
			seen[a.Nonce] = true
		}
		if len(seen) != n || len(v.restingStops()) != 0 {
			t.Fatalf("%d nonces for %d cancels, %d orders left", len(seen), n, len(v.restingStops()))
		}
	})

	t.Run("reload during one close", func(t *testing.T) {
		v := newHLOrdersVenue(t, true)
		useHLOrders(t, hlReadsGo, v)
		v.stop(41, "ETH", "A", "0.7", "1900")
		v.set(func() { v.position = hlReadsPosition("ETH", "0.7") })
		v.script = func(_ hlSentAction, nth int, _ http.ResponseWriter) bool {
			if nth == 1 {
				publishHLReadSelection(&Config{HyperliquidClient: &HyperliquidClientConfig{Reads: hlReadsPython}})
			}
			return false
		}
		size := 0.3
		auth := hlOrdersRecord(openTestStore(t, newLimitTestStateDB(t)), sc, hlIntentClose, 0.7, hlWriteClose)
		res, _, err := RunHyperliquidClose(auth, hyperliquidLiveCloseScript, "ETH", &size, []int64{41})
		if err != nil || res.OrderOutcome != "filled" || strings.Join(v.sentTypes(), " ") != "cancel order" || v.sent[0].Nonce >= v.sent[1].Nonce || v.size("ETH") != 0.4 {
			t.Fatalf("the close sent %v with result %+v err=%v, venue %v", v.sentTypes(), res, err, v.size("ETH"))
		}
		if _, inGo := routeHLOrder(auth, hyperliquidLiveCloseScript); inGo {
			t.Fatal("the next operation ignores the accepted selection")
		}
	})

	t.Run("used nonce", func(t *testing.T) {
		prev := hlUsedNonceEvidence
		t.Cleanup(func() { hlUsedNonceEvidence = prev })
		if len(prev) != 0 {
			t.Fatalf("the shipped evidence table holds %d entries without a recorded testnet run", len(prev))
		}
		entry := hlNonceEvidence{Pattern: regexp.MustCompile(`^nonce [0-9]+ was used$`), Evidence: "test", Date: "test", Testnet: true}
		for _, tc := range []struct {
			name     string
			mainnet  bool
			table    []hlNonceEvidence
			refusals int
			sent     int
			outcome  string
		}{
			{name: "empty table", refusals: 1, sent: 1, outcome: "rejected"},
			{name: "testnet entry", table: []hlNonceEvidence{entry}, refusals: 1, sent: 2, outcome: "filled"},
			{name: "testnet entry on mainnet", mainnet: true, table: []hlNonceEvidence{entry}, refusals: 1, sent: 1, outcome: "rejected"},
			{name: "second refusal is final", table: []hlNonceEvidence{entry}, refusals: 2, sent: 2, outcome: "rejected"},
		} {
			v := newHLOrdersVenue(t, tc.mainnet)
			useHLOrders(t, hlReadsGo, v)
			hlUsedNonceEvidence = tc.table
			v.script = func(a hlSentAction, nth int, w http.ResponseWriter) bool {
				if nth > tc.refusals {
					return false
				}
				_, _ = fmt.Fprintf(w, `{"status":"err","response":"nonce %d was used"}`, a.Nonce)
				return true
			}
			res := open(openTestStore(t, newLimitTestStateDB(t)))
			if len(v.sent) != tc.sent || res.OrderOutcome != tc.outcome {
				t.Fatalf("%s: sent %d with outcome %q, want %d and %q", tc.name, len(v.sent), res.OrderOutcome, tc.sent, tc.outcome)
			}
			if tc.sent == 2 && (v.sent[0].Nonce >= v.sent[1].Nonce || v.sent[0].Expires != v.sent[1].Expires || v.sent[0].order()["c"] != v.sent[1].order()["c"]) {
				t.Fatalf("%s: the second send changed the action: %+v then %+v", tc.name, v.sent[0], v.sent[1])
			}
			if want := map[bool]float64{true: 0.5}[tc.outcome == "filled"]; v.size("ETH") != want {
				t.Fatalf("%s: the venue holds %v, want %v", tc.name, v.size("ETH"), want)
			}
		}
	})
}

func hlOrdersUseAllowance(t *testing.T, v *hlOrdersVenue) *feedRequestLedger {
	t.Helper()
	l := hlReadBudgetState.Load().ledger
	for {
		permit, err := l.acquire(feedHostOf(v.srv.URL), string(feedRestHLWalletCheck), "orderStatus", "fixture", 0)
		if err != nil {
			break
		}
		if err := permit.beginSend(); err != nil {
			t.Fatal(err)
		}
		permit.settle(0)
	}
	if used := l.weightStatus().SteadyUsed; used != hlReadLedgerPerMinute {
		t.Fatalf("the fixture used %d weight, want all of %d", used, hlReadLedgerPerMinute)
	}
	return l
}

func TestHLOrdersKeepProtectionOnStrictRefusals(t *testing.T) {
	sc := hlOrdersStrategy("perps")
	stopPct := 5.0
	sc.StopLossPct = &stopPct
	fail := func(types ...string) func(r hlReadsRequest, _ int, w http.ResponseWriter) bool {
		return func(r hlReadsRequest, _ int, w http.ResponseWriter) bool {
			for _, kind := range types {
				if r.Type == kind {
					w.WriteHeader(http.StatusInternalServerError)
					return true
				}
			}
			return false
		}
	}
	setup := func(t *testing.T) *hlOrdersVenue {
		v := newHLOrdersVenue(t, true)
		useHLOrders(t, hlReadsGo, v)
		v.stop(41, "ETH", "A", "0.7", "1900")
		v.set(func() { v.position = hlReadsPosition("ETH", "0.7") })
		return v
	}
	update := func(old int64) *HyperliquidStopLossUpdateResult {
		res, _, _ := RunHyperliquidUpdateStopLoss(hlStrategyWriteAuth(sc, "ETH", hlWriteStop), sc.Script, "ETH", "long", 0.7, 1912, old)
		return res
	}
	protect := func(stop int64, tiers bool) *HyperliquidProtectionSyncResult {
		plan := hlProtectionPlan{Symbol: "ETH", Side: "long", Size: 0.7, AvgCost: 2000, EntryATR: 40, StopLossATRMult: 1.5, StopLossOID: stop, ForceSLReplace: stop > 0}
		if tiers {
			plan.Tiers = []hlProtectionTier{{Multiple: 1, Fraction: 0.5}, {Multiple: 2, Fraction: 1}}
		}
		res, _, _ := RunHyperliquidSyncProtection(hlStrategyWriteAuth(sc, "ETH", hlWriteProtection), sc.Script, plan, nil)
		return res
	}
	oldKept := func(t *testing.T, v *hlOrdersVenue, sent string) {
		t.Helper()
		if got := v.restingStops(); len(got) != 1 || got[0] != 41 || strings.Join(v.sentTypes(), " ") != sent {
			t.Fatalf("resting stops %v after sending %v, want only 41 and %q", got, v.sentTypes(), sent)
		}
	}
	t.Run("missing metadata", func(t *testing.T) {
		v := setup(t)
		v.fault = fail("meta")
		res, _, _ := runHyperliquidClose(hlAccountRecoveryWriteAuth("ETH", hlWriteClose), hyperliquidLiveCloseScript, "ETH", nil, []int64{41}, false)
		if res == nil || res.OrderOutcome != hlOrderOutcomeNotSent || update(41).StopLossOID != 0 {
			t.Fatalf("close without metadata: %+v", res)
		}
		oldKept(t, v, "")
	})
	t.Run("used allowance", func(t *testing.T) {
		v := setup(t)
		l := hlOrdersUseAllowance(t, v)
		at := time.Now().Add(-time.Minute).UnixMilli()
		execute := func(side string, size float64, mode hlCloseMode) *HyperliquidExecuteResult {
			t.Helper()
			kind, book := hlIntentClose, 0.7
			if mode == hlCloseModeNone {
				kind, book = hlIntentSignal, 0
			}
			res, _, err := RunHyperliquidExecute(hlOrdersRecord(openTestStore(t, newLimitTestStateDB(t)), sc, kind, book, hlWriteExecute), sc.Script, "ETH", side, size, 0, 0, 0, "", 0, mode, hlExecuteSnapshot{})
			if res == nil {
				t.Fatal(err)
			}
			return res
		}
		held := func(when string) {
			t.Helper()
			sent, reads := len(v.sent), v.count("", "")
			if res := execute("buy", 0.5, hlCloseModeNone); res.OrderOutcome != hlOrderOutcomeNotSent || !strings.Contains(res.Error, "exhausted") {
				t.Fatalf("an entry %s: %+v", when, res)
			}
			if res, _, _ := RunHyperliquidLimitStatus(hyperliquidCheckScript, "ETH", []int64{41}, at); res == nil || *res.Orders[0].FillsProven {
				t.Fatalf("an ordinary read %s: %+v", when, res)
			}
			if len(v.sent) != sent || v.count("", "") != reads {
				t.Fatalf("held work reached the venue %s: %v", when, v.sentTypes())
			}
		}
		held("before the protective work")
		moved := update(41)
		if got := v.restingStops(); len(got) != 1 || moved.StopLossOID != got[0] || got[0] == 41 {
			t.Fatalf("the stop replacement: %+v with stops %v", moved, got)
		}
		orders, readErr, err := RunHyperliquidListOpenOrderOIDs(sc.Script, "ETH")
		if err != nil || readErr != "" || len(orders) != 1 {
			t.Fatalf("the open order read of a stop check: %v %q %v", orders, readErr, err)
		}
		if closed := execute("sell", 0.2, hlCloseModeReduceOnly); closed.OrderOutcome != "filled" || v.size("ETH") != 0.5 {
			t.Fatalf("the reduce-only close: %+v with %v on the venue", closed, v.size("ETH"))
		}
		held("after the protective work")
		snap, err := newHLKillSwitchPositionReader(withFeedLedger(context.Background(), l))(context.Background(), hlPositionTarget{Account: hlReadsAccount, Endpoint: v.srv.URL})
		if err != nil || len(snap.Positions) != 1 {
			t.Fatalf("the kill switch position read: %+v err=%v", snap, err)
		}
		if res, _, err := runHyperliquidClose(hlAccountRecoveryWriteAuth("ETH", hlWriteClose), hyperliquidLiveCloseScript, "ETH", nil, v.restingStops(), false); err != nil || res.OrderOutcome != "filled" || v.size("ETH") != 0 {
			t.Fatalf("the whole close: %+v err=%v", res, err)
		}
		if got := strings.Join(v.sentTypes(), " "); got != "batchModify order cancel order" {
			t.Fatalf("sent %q, want each protective action one time", got)
		}
		st := l.weightStatus()
		if over := st.SteadyUsed - st.PerMinute; over <= 0 || st.Totals.Debt != over || st.Pending != 0 || st.InFlight != 0 {
			t.Fatalf("the ledger holds %+v, want the protective weight as debt", st)
		}
		t.Logf("sent %q; weight used %d of %d, debt %d", v.sentTypes(), st.SteadyUsed, st.PerMinute, st.Totals.Debt)
		v.fault = func(_ hlReadsRequest, _ int, w http.ResponseWriter) bool {
			w.WriteHeader(http.StatusTooManyRequests)
			return true
		}
		if stop := update(41); stop.OpenOrderCheckError == "" {
			t.Fatalf("a stop change on a rate-limited venue: %+v", stop)
		}
		reads := v.count("", "")
		if stop := update(41); !strings.Contains(stop.OpenOrderCheckError, "paused") || v.count("", "") != reads || len(v.sent) != 4 {
			t.Fatalf("a stop change in the venue pause: %+v", stop)
		}
	})
	t.Run("flip with a used allowance", func(t *testing.T) {
		v := setup(t)
		hlOrdersUseAllowance(t, v)
		store := openTestStore(t, newLimitTestStateDB(t))
		res, _, err := RunHyperliquidExecute(hlOrdersRecord(store, sc, hlIntentSignal, 0.7, hlWriteExecute), sc.Script, "ETH", "sell", 1.2, 5, 41, 0.7, "", 0, hlCloseModeNone, hlExecuteSnapshot{})
		if err != nil || res.OrderOutcome != "filled" || v.size("ETH") != -0.5 || res.StopLossError != "" || strings.Join(v.sentTypes(), " ") != "cancel order order" {
			t.Fatalf("a flip out of a held position: %+v err=%v sent %v", res, err, v.sentTypes())
		}
	})
	t.Run("refused cancel", func(t *testing.T) {
		v := setup(t)
		v.script = func(a hlSentAction, _ int, w http.ResponseWriter) bool {
			hlExchangeReply(w, "cancel", map[string]any{"error": "Cancel refused"})
			return a.Type == "cancel"
		}
		if res := protect(41, false); res.StopLossOID != 0 || res.CancelStopLossError == "" {
			t.Fatalf("a refused cancel: %+v", res)
		}
		oldKept(t, v, "cancel")
	})
	t.Run("unclear change that was not applied", func(t *testing.T) {
		v := setup(t)
		v.script = func(_ hlSentAction, _ int, w http.ResponseWriter) bool { return hlTestHangUp(w) }
		if res := update(41); !res.StopLossOutcomeUnknown || !res.StopLossOldStillOpen {
			t.Fatalf("an unclear stop change: %+v", res)
		}
		oldKept(t, v, "batchModify")
	})
	t.Run("unclear change that was applied", func(t *testing.T) {
		v := setup(t)
		v.after = func(_ hlSentAction, w http.ResponseWriter) bool { return hlTestHangUp(w) }
		res := update(41)
		if got := v.restingStops(); len(got) != 1 || got[0] == 41 || res.StopLossOID != got[0] || len(v.sent) != 1 {
			t.Fatalf("stops %v result %+v", got, res)
		}
	})
	t.Run("unclear placements of a stop and two tiers", func(t *testing.T) {
		v := setup(t)
		v.after = func(a hlSentAction, w http.ResponseWriter) bool { return a.Type == "order" && hlTestHangUp(w) }
		first := protect(41, true)
		if len(v.restingStops()) != 1 || first.StopLossOID != v.restingStops()[0] || len(v.open) != 3 || len(first.TPOIDs) != 2 || first.TPOIDs[0] <= 0 || first.TPOIDs[1] <= 0 {
			t.Fatalf("open orders %v result %+v", v.open, first)
		}
	})
	t.Run("unreadable evidence for a missing stop", func(t *testing.T) {
		v := setup(t)
		v.fault = fail("userFillsByTime", "orderStatus")
		if res := update(77); res.StopLossOID != 0 || res.StopLossError == "" {
			t.Fatalf("a stop with unreadable evidence: %+v", res)
		}
		if res := protect(77, false); res.StopLossOID != 0 || res.StopLossError == "" {
			t.Fatalf("a protection sync with unreadable evidence: %+v", res)
		}
		oldKept(t, v, "")
	})
	t.Run("a close refused after its cancel re-arms one stop", func(t *testing.T) {
		v := setup(t)
		state := NewStrategyState(sc)
		state.Positions["ETH"] = &Position{Symbol: "ETH", Quantity: 0.7, InitialQuantity: 0.7, AvgCost: 2000, Side: "long", Multiplier: 1, OwnerStrategyID: sc.ID, StopLossOID: 41, StopLossTriggerPx: 1900, EntryATR: 40}
		refetch := hlOnChainRefetcher(hlReadsAccount)
		view, err := refetch()
		if err != nil {
			t.Fatal(err)
		}
		plan := planHLCloseOrder("ETH", "long", 0.7, 0.7, 0, 0, view)
		v.script = func(a hlSentAction, nth int, w http.ResponseWriter) bool {
			if a.Type != "order" || nth != 1 {
				return false
			}
			hlExchangeReply(w, "order", map[string]any{"error": "Price too far from oracle"})
			return true
		}
		res, _, err := RunHyperliquidExecute(hlStrategyWriteAuth(sc, "ETH", hlWriteExecute), sc.Script, "ETH", "sell", plan.Size, 0, 41, 0, "", 0, plan.Mode, hlExecuteSnapshot{})
		if res == nil || res.OrderOutcome != "rejected" || !res.CancelStopLossSucceeded || len(v.restingStops()) != 0 {
			t.Fatalf("refused close %+v err=%v stops=%v", res, err, v.restingStops())
		}
		var mu sync.RWMutex
		rearmAfterSizedClose(sc, state, nil, "ETH", "long", 0.7, hlExecuteFillOutcome(res, err, 0.7),
			hlCloseRearmContext{Price: 2000, PrevStopOID: 41, PrevTriggerPx: 1900, Backing: hlCloseBacking{PreSend: plan.PreSend, Refetch: refetch}}, &mu, nil, silentStrategyLogger(sc.ID))
		got := v.restingStops()
		if pos := state.Positions["ETH"]; len(got) != 1 || pos.StopLossOID != got[0] || pos.StopLossTriggerPx != 1900 {
			t.Fatalf("stops %v on the venue and %+v on the book after the re-arm", got, pos)
		}
	})
	t.Run("kill switch needs a strict flat read", func(t *testing.T) {
		v := setup(t)
		run := func() KillSwitchClosePlan {
			_, positions, err := fetchHyperliquidState(hlReadsAccount, feedRestHLCycleState)
			if err != nil {
				t.Fatal(err)
			}
			return planKillSwitchClose(KillSwitchCloseInputs{HLAddr: hlReadsAccount, HLEndpoint: hlInfoEndpoint(), HLLiveAll: []StrategyConfig{sc}, HLCloser: defaultHyperliquidLiveCloser,
				HLReader: newHLKillSwitchPositionReader(context.Background()), HLNoFillRecoverer: defaultHLKillSwitchNoFillRecoverer, HLStopLossOIDs: map[string][]int64{"ETH": {41}},
				HLCycleStart:    &hlStrictPositionSnapshot{Target: hlPositionTarget{Account: hlReadsAccount, Endpoint: hlMainnetURL}, Positions: positions},
				PortfolioReason: "test", CloseTimeout: 30 * time.Second})
		}
		v.fillSize = "0.4"
		if plan := run(); plan.OnChainConfirmedFlat || v.size("ETH") != 0.3 {
			t.Fatalf("a short fill reported flat=%t with %v on the venue", plan.OnChainConfirmedFlat, v.size("ETH"))
		}
		v.set(func() {
			v.fillSize = ""
			v.after = func(a hlSentAction, w http.ResponseWriter) bool { return a.Type == "order" && hlTestHangUp(w) }
		})
		if plan := run(); !plan.OnChainConfirmedFlat || v.size("ETH") != 0 {
			t.Fatalf("the strict read shows %v, but flat=%t: %v", v.size("ETH"), plan.OnChainConfirmedFlat, plan.LogLines)
		}
	})
	restLimit := func(t *testing.T, v *hlOrdersVenue, store *StateStore, owner string) {
		t.Helper()
		v.set(func() {
			v.rest(61, map[string]any{"b": true, "p": "1950", "s": "0.5", "r": false, "t": map[string]any{"limit": map[string]any{"tif": "Alo"}}}, "ETH")
		})
		if _, err := store.InsertPendingLimitOrder(PendingLimitOrder{StrategyID: owner, Symbol: "ETH", Side: "long", OrderOID: 61, LimitPrice: 1950, OrderSize: 0.5, TIF: "Alo", EntryATR: 40, CreatedAt: time.Now().Add(-time.Minute).UTC()}); err != nil {
			t.Fatal(err)
		}
	}
	ordinaryHeld := func(t *testing.T, v *hlOrdersVenue) {
		t.Helper()
		reads := v.count("", "")
		res, _, _ := runHyperliquidLimitStatusFn(feedRestHLLimitStatus, hyperliquidCheckScript, "ETH", []int64{61}, time.Now().Add(-time.Minute).UnixMilli())
		if res == nil || *res.Orders[0].FillsProven || v.count("", "") != reads {
			t.Fatalf("the ordinary limit order poll must stay held: %+v with %d new reads", res, v.count("", "")-reads)
		}
	}
	t.Run("kill switch clears an ownerless limit order with a used allowance", func(t *testing.T) {
		for _, paused := range []bool{false, true} {
			v := setup(t)
			store := openTestStore(t, newLimitTestStateDB(t))
			restLimit(t, v, store, sc.ID)
			l := hlOrdersUseAllowance(t, v)
			ordinaryHeld(t, v)
			if paused {
				v.fault = func(_ hlReadsRequest, _ int, w http.ResponseWriter) bool {
					w.WriteHeader(http.StatusTooManyRequests)
					return true
				}
				update(41)
				v.set(func() { v.fault = nil })
			}
			reads := v.count("", "")
			report := cancelKillSwitchRestingLimitOrders(store.LoadPendingLimitOrders, []StrategyConfig{sc}, killSwitchLimitOrderDeps{
				Cancel: func(script, symbol string, oid int64) (*HyperliquidCancelOrderResult, string, error) {
					return runHyperliquidCancelOrderFn(hlAccountRecoveryWriteAuth(symbol, hlWriteCancel).forOrder(oid), script, symbol, oid)
				},
				Status:              killSwitchLimitStatus,
				Delete:              store.DeletePendingLimitOrderIfUnchanged,
				MarkCancelRequested: store.MarkPendingLimitOrderCancelRequested,
			}, time.Minute)
			rows, err := store.LoadPendingLimitOrders()
			if err != nil {
				t.Fatal(err)
			}
			sent := strings.Join(v.sentTypes(), " ")
			if paused {
				if sent != "" || v.count("", "") != reads || len(rows) != 1 || report.ConfirmedClear() || !strings.Contains(strings.Join(report.Unresolved, " "), "paused") {
					t.Fatalf("a venue pause must hold the pass: sent %q, %d reads, %d rows, %+v", sent, v.count("", "")-reads, len(rows), report)
				}
				continue
			}
			if sent != "cancel" || len(rows) != 0 || !report.ConfirmedClear() || v.count("orderStatus", "") < 2 {
				t.Fatalf("the kill switch must read, cancel one time and read again: sent %q, %d status reads, %d rows, %+v", sent, v.count("orderStatus", ""), len(rows), report)
			}
			st := l.weightStatus()
			if over := st.SteadyUsed - st.PerMinute; over <= 0 || st.Totals.Debt != over {
				t.Fatalf("the ledger holds %+v, want the kill switch weight as debt", st)
			}
			ordinaryHeld(t, v)
			t.Logf("sent %q after %d status reads; debt %d", sent, v.count("orderStatus", ""), st.Totals.Debt)
		}
	})
	t.Run("kill switch books a leg that its stop closed with a used allowance", func(t *testing.T) {
		v := setup(t)
		v.fault = func(r hlReadsRequest, nth int, _ http.ResponseWriter) bool {
			if r.Type == "clearinghouseState" && nth == 2 {
				v.set(func() {
					v.position = hlOrdersFlat()
					v.drop(41)
					fill := hlReadsFill(41, 410, "ETH", "0.7", "1897.5", "0.61", time.Now().UnixMilli())
					fill["side"], fill["dir"], fill["closedPnl"] = "A", "Close Long", "-71.75"
					v.fills = append(v.fills, fill)
				})
			}
			return false
		}
		hlOrdersUseAllowance(t, v)
		plan := planKillSwitchClose(KillSwitchCloseInputs{HLAddr: hlReadsAccount, HLEndpoint: hlInfoEndpoint(), HLLiveAll: []StrategyConfig{sc}, HLCloser: defaultHyperliquidLiveCloser,
			HLReader: newHLKillSwitchPositionReader(context.Background()), HLNoFillRecoverer: defaultHLKillSwitchNoFillRecoverer, HLStopLossOIDs: map[string][]int64{"ETH": {41}},
			PortfolioReason: "test", CloseTimeout: 30 * time.Second})
		fill, ok := plan.CloseReport.Fills["ETH"]
		if !ok || !plan.OnChainConfirmedFlat || math.Abs(fill.AvgPx-1897.5) > 1e-9 || fill.Fee != 0.61 || fill.OID != 41 || strings.Contains(strings.Join(v.sentTypes(), " "), "order") {
			t.Fatalf("recovered fill %+v flat=%t sent %v: %v", fill, plan.OnChainConfirmedFlat, v.sentTypes(), plan.LogLines)
		}
		s := NewStrategyState(sc)
		s.Positions["ETH"] = &Position{Symbol: "ETH", Quantity: 0.7, InitialQuantity: 0.7, AvgCost: 2000, Side: "long", Multiplier: 1, OwnerStrategyID: sc.ID, StopLossOID: 41}
		forceCloseKillSwitchPositions(s, sc, map[string]float64{"ETH": 1800}, plan.CloseReport.Fills, []StrategyConfig{sc}, nil, nil, nil)
		if len(s.Positions) != 0 || len(s.TradeHistory) != 1 || math.Abs(s.TradeHistory[0].Price-1897.5) > 1e-9 || s.TradeHistory[0].ExchangeFee != 0.61 {
			t.Fatalf("the book must use the venue price and fee: %+v", s.TradeHistory)
		}
		t.Logf("booked %.1f with fee %.2f while the mark is 1800", s.TradeHistory[0].Price, s.TradeHistory[0].ExchangeFee)
	})
	t.Run("manual close after a limit remainder with a used allowance", func(t *testing.T) {
		v := setup(t)
		manual := hlOrdersStrategy("manual")
		env := openEntryTestEnv(t, newEntryTestConfig(t, manual))
		useEntryTradeRecorder(t, env.store)
		env.strat(manual.ID).Positions["ETH"] = &Position{Symbol: "ETH", Quantity: 0.7, InitialQuantity: 0.7, AvgCost: 2000, Side: "long", Multiplier: 1, Leverage: 1, OwnerStrategyID: manual.ID, EntryATR: 40, StopLossOID: 41, StopLossTriggerPx: 1900, OpenedAt: time.Now().UTC(), TradePositionID: "p1"}
		env.saveAll()
		restLimit(t, v, env.store, manual.ID)
		hlOrdersUseAllowance(t, v)
		ordinaryHeld(t, v)
		res, err := manualCloseCore(newCLIManualCoreDeps(env.cfg, env.store, nil), manual, manualCloseInputs{StrategyID: manual.ID})
		if err != nil || v.size("ETH") != 0 || strings.Count(strings.Join(v.sentTypes(), " "), "order") != 1 {
			t.Fatalf("the manual close: %+v err=%v with %v on the venue after %v", res, err, v.size("ETH"), v.sentTypes())
		}
	})
	t.Run("limit fill gets its measured stop distance with a used allowance", func(t *testing.T) {
		v := newHLOrdersVenue(t, true)
		useHLOrders(t, hlReadsGo, v)
		cfg, state, db, manual, _ := hlReadsLimitFixture(t, v.hlReadsVenue)
		mult := 1.5
		manual.StopLossATRMult = &mult
		cfg.Strategies[0] = manual
		if _, err := db.db.Exec("UPDATE pending_limit_orders SET entry_atr = 0"); err != nil {
			t.Fatal(err)
		}
		runHyperliquidLimitStatusFn = func(reason feedRestReason, script, symbol string, oids []int64, sinceMs int64) (*HyperliquidLimitStatusResult, string, error) {
			res, stderr, err := runHyperliquidLimitStatusFor(reason, script, symbol, oids, sinceMs)
			hlOrdersUseAllowance(t, v)
			return res, stderr, err
		}
		var mu sync.RWMutex
		reconcilePendingLimitOrders(state, cfg, openTestStore(t, db), &mu, nil, nil)
		pos := state.Strategies[manual.ID].Positions["ETH"]
		if pos == nil || pos.Quantity != 0.3 || v.count("candleSnapshot", "") == 0 {
			t.Fatalf("the proven fill was not booked with a measured ATR: %+v with %d candle reads", pos, v.count("candleSnapshot", ""))
		}
		if fallback, _ := computeFallbackATR(pos.AvgCost, manual.Leverage); pos.EntryATR <= 0 || pos.EntryATR == fallback {
			t.Fatalf("the stop distance uses ATR %v, the fallback is %v", pos.EntryATR, fallback)
		}
	})
}

type hlOrdersCrash struct{}

func hlOrdersUntilCrash(run func()) (crashed bool) {
	defer func() {
		if r := recover(); r != nil {
			if _, ours := r.(hlOrdersCrash); !ours {
				panic(r)
			}
			crashed = true
		}
	}()
	run()
	return false
}

func TestHLOrdersRestartSettlesEachSendOnce(t *testing.T) {
	t.Run("manual percent stop", hlCaseManualPctStop)
	type bookedState struct {
		position        float64
		side            string
		trades          int
		actions, limits int
	}
	signal := func(env *entryTestEnv, sc StrategyConfig, sig int) {
		s := env.strat(sc.ID)
		qty, side := env.position(sc.ID, "ETH")
		result := &HyperliquidResult{Symbol: "ETH", Signal: sig, Price: 2000, Indicators: map[string]interface{}{"atr": 40.0}, SendRecord: newHLSendRecord(env.store, nil)}
		runHyperliquidExecuteOrder(sc, result, 2000, s.Cash, true, qty, side, 2000, 1, 0, nil, []StrategyConfig{sc}, hlExecuteSnapshot{}, hlCloseContext{}, HurstGateDecision{}, nil, silentStrategyLogger(sc.ID))
	}
	hedged := withHedge(hlOrdersStrategy("perps"), &HedgeConfig{Enabled: true, Symbol: "BTC", Ratio: 1, Leverage: 3, MarginMode: "cross"})
	stopPct := 2.0
	stopped := hlOrdersStrategy("perps")
	stopped.StopLossPct = &stopPct
	kinds := []struct {
		name  string
		sc    StrategyConfig
		coin  string
		held  float64
		send  func(env *entryTestEnv, sc StrategyConfig)
		after bookedState
	}{
		{name: "signal", sc: stopped, coin: "ETH", send: func(env *entryTestEnv, sc StrategyConfig) { signal(env, sc, 1) }, after: bookedState{side: "long", trades: 1}},
		{name: "flip", sc: stopped, coin: "ETH", held: 0.3, send: func(env *entryTestEnv, sc StrategyConfig) { signal(env, sc, -1) }, after: bookedState{side: "short", trades: 2}},
		{name: "hedge", sc: hedged, coin: "BTC", held: 0.3, send: func(env *entryTestEnv, sc StrategyConfig) {
			runHedgeSync(sc, env.strat(sc.ID), &env.mu, defaultHedgeExecutor(env.store, nil), hedgeSyncInputs{PrimaryPx: 2000, HedgePx: 2000, Live: true}, nil, silentStrategyLogger(sc.ID))
		}, after: bookedState{position: 0.3, side: "short", trades: 1}},
		{name: "manual", sc: hlOrdersStrategy("manual"), coin: "ETH", send: func(env *entryTestEnv, sc StrategyConfig) {
			d := newCLIManualCoreDeps(env.cfg, env.store, nil)
			_, _ = manualOpenCore(d, sc, manualOpenInputs{StrategyID: sc.ID, Side: "long", Size: 0.5, ATR: 40, SLPct: 2})
		}, after: bookedState{actions: 1}},
		{name: "limit", sc: hlOrdersStrategy("manual"), coin: "ETH", send: func(env *entryTestEnv, sc StrategyConfig) {
			runManualLimitOpen(env.cfg, sc, env.store, manualLimitOpenInputs{strategyID: sc.ID, side: "long", openSide: "buy", tif: "Alo", size: 0.5, limitPrice: 1950, atr: 40})
		}, after: bookedState{limits: 1}},
	}
	bind := func(t *testing.T, v *hlOrdersVenue) *simulatedClock {
		clock := &simulatedClock{now: time.Now().UTC()}
		owner := "hl-orders:" + t.Name()
		if err := bindTradingClock(owner, clock.Now); err != nil {
			t.Fatal(err)
		}
		prevNonce, prevRead, prevHook := hlNonceNow, hlReadNow, storeCommitHook
		hlNonceNow, hlReadNow = clock.Now, clock.Now
		t.Cleanup(func() {
			unbindTradingClock(owner)
			hlNonceNow, hlReadNow, storeCommitHook = prevNonce, prevRead, prevHook
		})
		return clock
	}
	begin := func(t *testing.T, sc StrategyConfig, held float64) (*entryTestEnv, *hlOrdersVenue, *simulatedClock) {
		v := newHLOrdersVenue(t, true)
		useHLOrders(t, hlReadsGo, v)
		clock := bind(t, v)
		env := openEntryTestEnv(t, newEntryTestConfig(t, sc))
		useEntryTradeRecorder(t, env.store)
		if held > 0 {
			env.strat(sc.ID).Positions["ETH"] = &Position{Symbol: "ETH", Quantity: held, InitialQuantity: held, AvgCost: 2000, Side: "long", Multiplier: 1, Leverage: 1, OwnerStrategyID: sc.ID, EntryATR: 40, OpenedAt: clock.Now()}
			v.set(func() { v.position = hlReadsPosition("ETH", strconv.FormatFloat(held, 'f', -1, 64)) })
		}
		env.saveAll()
		return env, v, clock
	}
	observe := func(t *testing.T, env *entryTestEnv, sc StrategyConfig, coin string) bookedState {
		t.Helper()
		out := bookedState{}
		out.position, out.side = env.position(sc.ID, coin)
		db := env.fileFor(sc.ID)
		if err := db.db.QueryRow(`SELECT (SELECT COUNT(*) FROM trades WHERE symbol = ?), (SELECT COUNT(*) FROM pending_manual_actions), (SELECT COUNT(*) FROM pending_limit_orders)`, coin).Scan(&out.trades, &out.actions, &out.limits); err != nil {
			t.Fatal(err)
		}
		return out
	}
	recoverAll := func(env *entryTestEnv, clock *simulatedClock) {
		hlReadBudgetState.Store(newHLReadBudget(nil))
		recoverHLSendIntents(env.cfg, env.state, env.store, &env.mu, nil, nil, clock.Now())
	}
	advance := func(t *testing.T, clock *simulatedClock, d time.Duration) {
		t.Helper()
		if err := clock.Set(clock.Now().Add(d)); err != nil {
			t.Fatal(err)
		}
	}
	for _, kind := range kinds {
		for _, point := range []string{"before the send", "after the send", "after the reply", "before the booking"} {
			t.Run(kind.name+" "+point, func(t *testing.T) {
				env, v, clock := begin(t, kind.sc, kind.held)
				before := observe(t, env, kind.sc, kind.coin)
				switch point {
				case "before the send":
					v.script = func(a hlSentAction, _ int, w http.ResponseWriter) bool { return a.Type == "order" && hlTestHangUp(w) }
				case "after the send":
					v.after = func(a hlSentAction, w http.ResponseWriter) bool { return a.Type == "order" && hlTestHangUp(w) }
				}
				commits := 0
				if point == "before the booking" {
					prevExec, prevLimit := runHyperliquidExecuteFn, runHyperliquidLimitOpenFn
					runHyperliquidExecuteFn = func(auth hlWriteAuth, script, symbol, side string, size, stopLossPct float64, cancelOID int64, prevQty float64, marginMode string, leverage float64, mode hlCloseMode, snapshot hlExecuteSnapshot, extra ...int64) (*HyperliquidExecuteResult, string, error) {
						_, _, _ = RunHyperliquidExecute(auth, script, symbol, side, size, stopLossPct, cancelOID, prevQty, marginMode, leverage, mode, snapshot, extra...)
						panic(hlOrdersCrash{})
					}
					runHyperliquidLimitOpenFn = func(auth hlWriteAuth, script, symbol, side string, size, px float64, tif, marginMode string, leverage float64, snapshot hlExecuteSnapshot) (*HyperliquidLimitOpenResult, string, error) {
						_, _, _ = RunHyperliquidLimitOpen(auth, script, symbol, side, size, px, tif, marginMode, leverage, snapshot)
						panic(hlOrdersCrash{})
					}
					t.Cleanup(func() { runHyperliquidExecuteFn, runHyperliquidLimitOpenFn = prevExec, prevLimit })
				} else {
					storeCommitHook = func(storageRole) error {
						if commits++; commits == 2 {
							panic(hlOrdersCrash{})
						}
						return nil
					}
				}
				if !hlOrdersUntilCrash(func() { kind.send(env, kind.sc) }) {
					t.Fatalf("the send never reached the crash point; sent %v", v.sentTypes())
				}
				storeCommitHook = nil
				sent := len(v.sentTypes())
				if sent == 0 {
					t.Fatal("nothing reached the venue")
				}

				env = env.restart()
				useEntryTradeRecorder(t, env.store)
				lines, err := hlSendIntentStartupLines(env.store)
				if err != nil || len(lines) != 1 {
					t.Fatalf("startup names %v err=%v", lines, err)
				}
				recoverAll(env, clock)
				if point == "after the reply" && observe(t, env, kind.sc, kind.coin) != before {
					t.Fatal("recovery booked while the sender could still be alive")
				}
				rows, _ := env.store.unresolvedHLSendIntents()
				if len(rows) == 1 {
					hold := newHLSendRecord(env.store, nil).attach(hlStrategyWriteAuth(kind.sc, "ETH", hlWriteExecute), kind.sc.ID, rows[0].Kind, hlSendRequest{}).record.entryHold(kind.coin)
					if hold == "" {
						t.Fatal("the unresolved order does not hold new entries")
					}
					hlReadSelectionState.Store(&hlReadSelection{Mode: hlReadsGo, Orders: hlReadsPython, Generation: 2})
					if res, _, err := RunHyperliquidExecute(newHLSendRecord(env.store, nil).attach(hlStrategyWriteAuth(kind.sc, "ETH", hlWriteExecute), kind.sc.ID, hlIntentSignal, hlSendRequest{}), kind.sc.Script, kind.coin, "buy", 0.1, 0, 0, 0, "", 0, hlCloseModeNone, hlExecuteSnapshot{}); kind.coin == "ETH" && (err != nil || res.OrderOutcome != hlOrderOutcomeNotSent) {
						t.Fatalf("the rollback to Python released the hold: %+v err=%v", res, err)
					}
				}
				for range 3 {
					advance(t, clock, 6*time.Minute)
					recoverAll(env, clock)
				}
				want := kind.after
				if point == "before the send" {
					want = before
				} else if kind.coin == "ETH" && kind.after.trades > 0 {
					want.position = math.Abs(v.size("ETH"))
				}
				check := func(when string) {
					t.Helper()
					if got := observe(t, env, kind.sc, kind.coin); got != want {
						rows, _ := env.store.unresolvedHLSendIntents()
						why := ""
						for _, in := range rows {
							why += in.summary()
						}
						t.Fatalf("%s: booked %+v, want %+v; open %s", when, got, want, why)
					}
				}
				check("after recovery")
				if rows, _ := env.store.unresolvedHLSendIntents(); len(rows) != 0 {
					t.Fatalf("recovery left %s", rows[0].summary())
				}
				env.saveAll()
				env = env.restart()
				useEntryTradeRecorder(t, env.store)
				advance(t, clock, 6*time.Minute)
				recoverAll(env, clock)
				check("after the second restart")
				if got := len(v.sentTypes()); got != sent {
					t.Fatalf("recovery sent %d more signed requests", got-sent)
				}
			})
		}
	}

	t.Run("a lost close reply is not sent again", func(t *testing.T) {
		sc := hlOrdersStrategy("perps")
		env, v, _ := begin(t, sc, 0.7)
		v.after = func(_ hlSentAction, w http.ResponseWriter) bool { return hlTestHangUp(w) }
		run := func() *HyperliquidCloseResult {
			res, _, _ := RunHyperliquidSizedClose(hyperliquidLiveCloseScript, hlSizedCloseRequest{Symbol: "ETH", Side: "sell", Mode: hlCloseModeReduceOnly, Size: 0.3, BookQty: 0.7,
				Auth: hlOrdersRecord(env.store, sc, hlIntentClose, 0.7, hlWriteClose)})
			return res
		}
		if first := run(); first.OrderOutcome != "unknown" {
			t.Fatalf("the lost reply gave %+v", first)
		}
		second := run()
		if len(v.sent) != 1 || second.OrderOutcome != "filled" || second.Close == nil || second.Close.Fill == nil || second.Close.Fill.TotalSz != 0.3 || v.size("ETH") != 0.4 {
			t.Fatalf("sent %d, venue holds %v, second result %+v", len(v.sent), v.size("ETH"), second)
		}
	})

	closeBy := map[string]func(env *entryTestEnv, sc StrategyConfig, mode hlCloseMode) (string, float64){
		"sized": func(env *entryTestEnv, sc StrategyConfig, mode hlCloseMode) (string, float64) {
			res, _, _ := RunHyperliquidSizedClose(hyperliquidLiveCloseScript, hlSizedCloseRequest{Symbol: "ETH", Side: "sell", Mode: mode, Size: 0.3, BookQty: 0.7, Auth: hlOrdersRecord(env.store, sc, hlIntentClose, 0.7, hlWriteClose)})
			if res.Close == nil || res.Close.Fill == nil {
				return res.OrderOutcome, 0
			}
			return res.OrderOutcome, res.Close.Fill.TotalSz
		},
		"execute": func(env *entryTestEnv, sc StrategyConfig, mode hlCloseMode) (string, float64) {
			res, _, _ := RunHyperliquidExecute(hlOrdersRecord(env.store, sc, hlIntentClose, 0.7, hlWriteExecute), sc.Script, "ETH", "sell", 0.3, 0, 0, 0, "", 0, mode, hlExecuteSnapshot{})
			if res.Execution == nil || res.Execution.Fill == nil {
				return res.OrderOutcome, 0
			}
			return res.OrderOutcome, res.Execution.Fill.TotalSz
		},
	}
	for name, send := range closeBy {
		start := func(t *testing.T) (StrategyConfig, *entryTestEnv, *hlOrdersVenue, *simulatedClock, func() error) {
			sc := hlOrdersStrategy("perps")
			env, v, clock := begin(t, sc, 0.7)
			v.set(func() { v.position = hlReadsPosition("ETH", "-0.3") })
			v.script = func(_ hlSentAction, nth int, w http.ResponseWriter) bool { return nth == 1 && hlTestHangUp(w) }
			if outcome, _ := send(env, sc, hlCloseModeCross); outcome != "unknown" || len(v.sent) != 1 {
				t.Fatalf("the lost cross close gave %q after %d sends", outcome, len(v.sent))
			}
			return sc, env, v, clock, func() error {
				v.mu.Lock()
				defer v.mu.Unlock()
				if v.sent[0].Expires <= clock.Now().UnixMilli() {
					return errors.New("expired")
				}
				v.apply(v.sent[0])
				return nil
			}
		}
		t.Run(name+" cross close that arrives after the reply is lost", func(t *testing.T) {
			sc, env, v, clock, arrive := start(t)
			advance(t, clock, 36*time.Second)
			recoverAll(env, clock)
			if outcome, _ := send(env, sc, hlCloseModeCross); outcome != hlOrderOutcomeNotSent || len(v.sent) != 1 {
				t.Fatalf("36 s after the send: outcome %q, %d sends", outcome, len(v.sent))
			}
			advance(t, clock, 4*time.Second)
			if err := arrive(); err != nil {
				t.Fatal(err)
			}
			hlReadBudgetState.Store(newHLReadBudget(nil))
			if outcome, size := send(env, sc, hlCloseModeCross); outcome != "filled" || size != 0.3 || len(v.sent) != 1 || v.size("ETH") != -0.6 {
				t.Fatalf("after the late fill: outcome %q size %v, %d sends, venue %v", outcome, size, len(v.sent), v.size("ETH"))
			}
		})
		t.Run(name+" cross close that never arrives", func(t *testing.T) {
			sc, env, v, clock, arrive := start(t)
			advance(t, clock, hlEntryOrderExpiry+entryRecoveryGrace)
			if outcome, _ := send(env, sc, hlCloseModeCross); outcome != hlOrderOutcomeNotSent || len(v.sent) != 1 {
				t.Fatalf("at the end of the grace: outcome %q, %d sends", outcome, len(v.sent))
			}
			advance(t, clock, time.Second)
			hlReadBudgetState.Store(newHLReadBudget(nil))
			recoverAll(env, clock)
			if rows, err := env.store.unresolvedHLSendIntents(); err != nil || len(rows) != 0 {
				t.Fatalf("the absent close is still open: %v err=%v", rows, err)
			}
			if outcome, size := send(env, sc, hlCloseModeCross); outcome != "filled" || size != 0.3 || len(v.sent) != 2 {
				t.Fatalf("after the proof: outcome %q size %v, %d sends", outcome, size, len(v.sent))
			}
			if err := arrive(); err == nil || v.size("ETH") != -0.6 {
				t.Fatalf("the venue took the expired first close: err=%v, venue %v", err, v.size("ETH"))
			}
		})
		t.Run(name+" close keeps its engine when a reload lands in the proof of an earlier one", func(t *testing.T) {
			sc, env, v, clock, _ := start(t)
			advance(t, clock, hlEntryOrderExpiry+entryRecoveryGrace+time.Second)
			hlReadBudgetState.Store(newHLReadBudget(nil))
			v.fault = func(r hlReadsRequest, _ int, _ http.ResponseWriter) bool {
				if r.Type == "orderStatus" {
					publishHLReadSelection(&Config{HyperliquidClient: &HyperliquidClientConfig{Reads: hlReadsGo, Orders: hlReadsPython}})
				}
				return false
			}
			if outcome, size := send(env, sc, hlCloseModeCross); outcome != "filled" || size != 0.3 || len(v.sent) != 2 || currentHLReadSelection().ordersInGo() {
				t.Fatalf("outcome %q size %v after %d sends, selection %+v", outcome, size, len(v.sent), currentHLReadSelection())
			}
		})
		for _, skew := range []time.Duration{2 * time.Minute, -10 * time.Minute} {
			t.Run(fmt.Sprintf("%s reduce-only close with the clock off by %s", name, skew), func(t *testing.T) {
				sc := hlOrdersStrategy("perps")
				env, v, clock := begin(t, sc, 0.7)
				venueNow := clock.Now().Add(-skew).UnixMilli()
				v.script = func(a hlSentAction, _ int, w http.ResponseWriter) bool {
					if a.Expires == 0 || a.Expires > venueNow {
						return false
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"status": "err", "response": "expired"})
					return true
				}
				if outcome, size := send(env, sc, hlCloseModeReduceOnly); outcome != "filled" || size != 0.3 || len(v.sent) != 1 || v.sent[0].Expires != 0 {
					t.Fatalf("outcome %q size %v, sent %+v", outcome, size, v.sent)
				}
			})
		}
	}

	t.Run("a failed save refuses risk only", func(t *testing.T) {
		sc := hlOrdersStrategy("perps")
		env, v, _ := begin(t, sc, 0.7)
		v.stop(41, "ETH", "A", "0.7", "1900")
		storeCommitHook = func(storageRole) error { return errors.New("disk full") }
		res, _, _ := RunHyperliquidExecute(hlOrdersRecord(env.store, sc, hlIntentSignal, 0.7, hlWriteExecute), sc.Script, "ETH", "buy", 0.1, 0, 0, 0, "", 0, hlCloseModeNone, hlExecuteSnapshot{})
		if len(v.sent) != 0 || res.OrderOutcome != hlOrderOutcomeNotSent {
			t.Fatalf("an entry with no record: sent %v result %+v", v.sentTypes(), res)
		}
		stop, _, _ := RunHyperliquidUpdateStopLoss(hlStrategyWriteAuth(sc, "ETH", hlWriteStop), sc.Script, "ETH", "long", 0.7, 1912, 41)
		partial, _, _ := RunHyperliquidSizedClose(hyperliquidLiveCloseScript, hlSizedCloseRequest{Symbol: "ETH", Side: "sell", Mode: hlCloseModeReduceOnly, Size: 0.3, BookQty: 0.7,
			Auth: hlOrdersRecord(env.store, sc, hlIntentClose, 0.7, hlWriteClose)})
		whole, _, _ := runHyperliquidClose(hlOrdersRecord(env.store, sc, hlIntentClose, 0.4, hlWriteClose), hyperliquidLiveCloseScript, "ETH", nil, []int64{stop.StopLossOID}, false)
		if stop.StopLossOID <= 0 || partial.OrderOutcome != "filled" || whole.Close == nil || v.size("ETH") != 0 || len(v.restingStops()) != 0 {
			t.Fatalf("stop %+v partial %+v whole %+v venue %v", stop, partial, whole, v.size("ETH"))
		}
	})

	t.Run("the drain cap leaves an open record", func(t *testing.T) {
		sc := hlOrdersStrategy("perps")
		env, v, clock := begin(t, sc, 0)
		prev := shutdownSideEffectCtx
		ctx, cancel := context.WithCancel(context.Background())
		shutdownSideEffectCtx = ctx
		defer func() { shutdownSideEffectCtx = prev }()
		v.after = func(_ hlSentAction, w http.ResponseWriter) bool {
			cancel()
			time.Sleep(300 * time.Millisecond)
			return true
		}
		signal(env, sc, 1)
		rows, _ := env.store.unresolvedHLSendIntents()
		if len(rows) != 1 || rows[0].Status != hlIntentUnknown {
			t.Fatalf("records at the drain cap: %+v", rows)
		}
		shutdownSideEffectCtx = prev
		env = env.restart()
		useEntryTradeRecorder(t, env.store)
		advance(t, clock, 6*time.Minute)
		recoverAll(env, clock)
		if got := observe(t, env, sc, "ETH"); got.trades != 1 || got.position != v.size("ETH") {
			t.Fatalf("after the drain cap the book holds %+v and the venue %v", got, v.size("ETH"))
		}
	})
}
