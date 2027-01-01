//go:build pyintegration

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math/big"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"trading-scheduler/internal/hlsign"
)

const hlOrdersSDKDriver = `import json, os, sys
root = os.environ["HL_ORDERS_ROOT"]
sys.path.insert(0, root)
import hyperliquid.exchange as sdk
nonces = []
sdk.get_timestamp_ms = lambda: nonces.pop(0)
from platforms.hyperliquid.adapter import HyperliquidExchangeAdapter
adapter = HyperliquidExchangeAdapter()
for call in json.load(sys.stdin):
    nonces.append(call["nonce"])
    adapter.set_order_expiry(call.get("expiry") or None)
    getattr(adapter, call["method"])(*call["args"], **call.get("kwargs", {}))
`

func TestHLOrdersSignedRequestsMatchPythonClient(t *testing.T) {
	root := entryOperatorRepoRoot(t)
	driver := filepath.Join(t.TempDir(), "driver.py")
	if err := os.WriteFile(driver, []byte(hlOrdersSDKDriver), 0o600); err != nil {
		t.Fatal(err)
	}
	site := hlReadsPythonDir(t)
	const cloid = "0x00000000000000000000000000AbCd01"
	type call struct {
		Nonce  uint64         `json:"nonce"`
		Expiry int64          `json:"expiry,omitempty"`
		Method string         `json:"method"`
		Args   []any          `json:"args"`
		Kwargs map[string]any `json:"kwargs,omitempty"`
		action func(op *hlOrderOp) (hlsign.Action, error)
	}
	limit := func(isBuy bool, size, px float64, tif, id string, reduceOnly bool) func(op *hlOrderOp) (hlsign.Action, error) {
		return func(op *hlOrderOp) (hlsign.Action, error) {
			asset, lot, err := op.assetAndLot()
			return hlsign.Order{Asset: asset, IsBuy: isBuy, Px: hlRoundPerpsPrice(px, lot), Size: hlRoundDecimals(size, lot), Tif: tif, Cloid: id, ReduceOnly: reduceOnly}, err
		}
	}
	stop := func(size, trigger float64, isBuy bool, id string, oid int64) func(op *hlOrderOp) (hlsign.Action, error) {
		return func(op *hlOrderOp) (hlsign.Action, error) {
			asset, lot, err := op.assetAndLot()
			if err != nil {
				return nil, err
			}
			order, err := hlStopOrder(asset, lot, size, trigger, isBuy, id)
			if oid > 0 {
				return hlsign.Modify{OID: oid, Order: order}, err
			}
			return order, err
		}
	}
	market := func(isBuy bool, size float64, id string) func(op *hlOrderOp) (hlsign.Action, error) {
		return func(op *hlOrderOp) (hlsign.Action, error) {
			asset, lot, err := op.assetAndLot()
			if err != nil {
				return nil, err
			}
			mid, err := op.midPrice()
			if err != nil {
				return nil, err
			}
			px, err := hlMarketPrice(mid, isBuy, 0.01, lot)
			return hlsign.Order{Asset: asset, IsBuy: isBuy, Px: px, Size: hlRoundDecimals(size, lot), Tif: hlsign.TifIoc, Cloid: id}, err
		}
	}
	plain := func(build func(asset int) hlsign.Action) func(op *hlOrderOp) (hlsign.Action, error) {
		return func(op *hlOrderOp) (hlsign.Action, error) {
			asset, err := op.asset()
			return build(asset), err
		}
	}
	id := map[string]any{"cloid": cloid}
	base := time.Now().UnixMilli()
	calls := []call{
		{Method: "limit_open", Args: []any{"ETH", true, 0.12345, 1987.654321, "Alo"}, action: limit(true, 0.12345, 1987.654321, "Alo", "", false)},
		{Method: "limit_open", Args: []any{"ETH", false, 1.00005, 99999.95, "Gtc"}, Kwargs: map[string]any{"cloid": cloid, "reduce_only": true}, Expiry: base + 120000, action: limit(false, 1.00005, 99999.95, "Gtc", cloid, true)},
		{Method: "limit_open", Args: []any{"SOL", true, 1234567.0, 0.0123456, "Ioc"}, action: limit(true, 1234567, 0.0123456, "Ioc", "", false)},
		{Method: "market_open", Args: []any{"ETH", true, 0.7}, Kwargs: id, Expiry: base + 120000, action: market(true, 0.7, cloid)},
		{Method: "place_stop_loss", Args: []any{"ETH", 0.69999999999, 1905.123456, false}, Kwargs: id, Expiry: base + 180000, action: stop(0.69999999999, 1905.123456, false, cloid, 0)},
		{Method: "place_stop_loss", Args: []any{"SOL", 3.999, 100.0, true}, action: stop(3.999, 100, true, "", 0)},
		{Method: "modify_stop_loss", Args: []any{"ETH", 70123456789, 0.3, 1000.05, false}, action: stop(0.3, 1000.05, false, "", 70123456789)},
		{Method: "cancel_order_by_oid", Args: []any{"SOL", 4294967296}, action: plain(func(asset int) hlsign.Action { return hlsign.Cancel{Asset: asset, OID: 4294967296} })},
		{Method: "cancel_by_cloid", Args: []any{"ETH", cloid}, Expiry: base + 1, action: plain(func(asset int) hlsign.Action { return hlsign.CancelByCloid{Asset: asset, Cloid: cloid} })},
		{Method: "update_leverage", Args: []any{5, "ETH", true}, action: plain(func(asset int) hlsign.Action { return hlsign.UpdateLeverage{Asset: asset, IsCross: true, Leverage: 5} })},
		{Method: "update_leverage", Args: []any{40, "SOL", false}, action: plain(func(asset int) hlsign.Action { return hlsign.UpdateLeverage{Asset: asset, Leverage: 40} })},
	}
	for i := range calls {
		calls[i].Nonce = uint64(base + int64(i))
	}
	input, err := json.Marshal(calls)
	if err != nil {
		t.Fatal(err)
	}
	for _, mainnet := range []bool{true, false} {
		t.Run(fmt.Sprintf("mainnet=%t", mainnet), func(t *testing.T) {
			v := newHLOrdersVenue(t, mainnet)
			v.set(func() {
				v.coins = append(v.coins, map[string]any{"name": "SOL", "szDecimals": 2, "maxLeverage": 50})
				v.mids = map[string]any{"BTC": "61234.5", "ETH": "1987.65", "SOL": "100"}
			})
			useHLOrders(t, hlReadsGo, v)
			network := "1"
			if mainnet {
				network = ""
			}
			cmd := exec.Command(filepath.Join(root, ".venv", "bin", "python3"), driver)
			cmd.Dir = root
			cmd.Env = append(os.Environ(), "PYTHONPATH="+site, "HL_READS_TEST_URL="+v.srv.URL, "HL_ORDERS_ROOT="+root, "HYPERLIQUID_TESTNET="+network)
			cmd.Stdin = strings.NewReader(string(input))
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("the SDK driver failed: %v\n%s", err, out)
			}
			python := append([]hlSentAction(nil), v.sent...)
			v.set(func() { v.sent = nil })

			prev := hlNonceNow
			t.Cleanup(func() { hlNonceNow = prev; hlNonceCounters.Clear() })
			hlNonceCounters.Clear()
			for _, c := range calls {
				coin := "ETH"
				if fmt.Sprint(c.Args[0]) == "SOL" || (len(c.Args) > 1 && c.Args[1] == "SOL") {
					coin = "SOL"
				}
				op, err := beginHLOrderOp(hlWriteAuth{}, coin, feedRestHLSignedStop, scriptTimeout)
				if err != nil {
					t.Fatal(err)
				}
				action, err := c.action(op)
				if err != nil {
					t.Fatalf("%s: %v", c.Method, err)
				}
				hlNonceNow = func() time.Time { return time.UnixMilli(int64(c.Nonce)) }
				op.send(action, hlSendOptions{Reason: feedRestHLSignedStop, ExpiresAfterMs: c.Expiry})
				op.end()
			}
			if len(python) != len(calls) || len(v.sent) != len(calls) {
				t.Fatalf("requests python=%d go=%d, want %d", len(python), len(v.sent), len(calls))
			}
			types := map[string]bool{}
			for i, py := range python {
				got := v.sent[i]
				types[got.Type] = true
				if got.Body != py.Body || got.Hash != py.Hash {
					t.Errorf("%s:\npython %s\ngo     %s", calls[i].Method, py.Body, got.Body)
				}
				if want := calls[i].Expiry; got.Expires != want || got.Nonce != calls[i].Nonce {
					t.Errorf("%s carries expiry %d nonce %d, want %d and %d", calls[i].Method, got.Expires, got.Nonce, want, calls[i].Nonce)
				}
			}
			if len(types) != 5 {
				t.Fatalf("the calls cover %v, want five action types", types)
			}
			if fmt.Sprint(v.sent[0].order()["a"]) != "1" || !strings.Contains(python[0].Agent, "python") {
				t.Fatalf("asset %v agent %q", v.sent[0].order()["a"], python[0].Agent)
			}
		})
	}
}

func hlOrdersSignedTrail(v *hlOrdersVenue) []string {
	out := []string{}
	for _, a := range v.sent {
		if order := a.order(); order != nil {
			delete(order, "c")
		}
		blob, _ := json.Marshal(a.Action)
		out = append(out, string(blob))
	}
	return out
}

func TestHLOrdersFlowsMatchPython(t *testing.T) {
	t.Run("manual_percent_stop", hlCaseManualPctStopPython)
	root := entryOperatorRepoRoot(t)
	t.Chdir(root)
	t.Setenv("PYTHONPATH", hlReadsPythonDir(t))
	sc := StrategyConfig{ID: "hl-orders-eth", Type: "perps", Platform: "hyperliquid", Script: hyperliquidCheckScript, Args: []string{"hold", "ETH", "1h", "--mode=live"}}
	var store *StateStore
	auth := func(ops hlWriteOp) hlWriteAuth { return hlStrategyWriteAuth(sc, "ETH", ops) }
	recorded := func(a hlWriteAuth, kind string) hlWriteAuth {
		return newHLSendRecord(store, nil).attach(a, sc.ID, kind, hlSendRequest{BookQty: 0.7})
	}
	execute := func(side string, size, slPct float64, cancel int64, prev float64, mode hlCloseMode, snapshot hlExecuteSnapshot, margin string, extra ...int64) func() (any, error) {
		return func() (any, error) {
			kind := hlIntentClose
			if mode == hlCloseModeNone {
				kind = hlIntentSignal
			}
			res, _, err := RunHyperliquidExecute(recorded(auth(hlWriteExecute), kind), sc.Script, "ETH", side, size, slPct, cancel, prev, margin, 5, mode, snapshot, extra...)
			return res, err
		}
	}
	sized := func(side string, mode hlCloseMode, size, minFill float64, cancels ...int64) func() (any, error) {
		return func() (any, error) {
			res, _, err := RunHyperliquidSizedClose(hyperliquidLiveCloseScript, hlSizedCloseRequest{Symbol: "ETH", Side: side, Mode: mode, Size: size, CancelOIDs: cancels, CancelMinFill: minFill, BookQty: 0.7, Auth: recorded(auth(hlWriteClose), hlIntentClose)})
			return res, err
		}
	}
	whole := func(partial float64, after bool, cancels ...int64) func() (any, error) {
		return func() (any, error) {
			var part *float64
			if partial > 0 {
				part = &partial
			}
			res, _, err := runHyperliquidClose(recorded(hlAccountRecoveryWriteAuth("ETH", hlWriteClose), hlIntentClose), hyperliquidLiveCloseScript, "ETH", part, cancels, after)
			return res, err
		}
	}
	update := func(size, trigger float64, old int64) func() (any, error) {
		return func() (any, error) {
			res, _, err := RunHyperliquidUpdateStopLoss(auth(hlWriteStop), sc.Script, "ETH", "long", size, trigger, old)
			return res, err
		}
	}
	protect := func(change func(p *hlProtectionPlan), hints string) func() (any, error) {
		return func() (any, error) {
			plan := hlProtectionPlan{Symbol: "ETH", Side: "long", Size: 0.7, AvgCost: 2000.3, EntryATR: 41.7, StopLossATRMult: 1.5,
				Tiers: []hlProtectionTier{{Multiple: 1, Fraction: 0.33}, {Multiple: 2.2, Fraction: 0.66}, {Multiple: 3, Fraction: 1}}}
			change(&plan)
			res, _, err := RunHyperliquidSyncProtection(auth(hlWriteProtection), sc.Script, plan, []byte(hints))
			return res, err
		}
	}
	limitOpen := func(tif string, px float64) func() (any, error) {
		return func() (any, error) {
			res, _, err := RunHyperliquidLimitOpen(recorded(auth(hlWriteLimitOpen), hlIntentLimit), sc.Script, "ETH", "buy", 0.51237, px, tif, "cross", 5, hlExecuteSnapshot{AccountLeverage: 5, AccountMarginMode: "cross"})
			return res, err
		}
	}
	holding := func(size string) func(v *hlOrdersVenue) {
		return func(v *hlOrdersVenue) {
			v.stop(41, "ETH", "A", "0.7", "1900")
			v.stop(42, "ETH", "A", "0.2", "1890")
			v.set(func() { v.position = hlReadsPosition("ETH", size) })
		}
	}
	answer := func(kind string, nth int, reply func(w http.ResponseWriter)) func(v *hlOrdersVenue) {
		return func(v *hlOrdersVenue) {
			holding("0.7")(v)
			v.script = func(a hlSentAction, n int, w http.ResponseWriter) bool {
				if a.Type != kind || n != nth {
					return false
				}
				reply(w)
				return true
			}
		}
	}
	orderError := func(text string) func(w http.ResponseWriter) {
		return func(w http.ResponseWriter) { hlExchangeReply(w, "order", map[string]any{"error": text}) }
	}
	filled := func(size, px string) func(w http.ResponseWriter) {
		return func(w http.ResponseWriter) {
			hlExchangeReply(w, "order", map[string]any{"filled": map[string]any{"oid": 77, "totalSz": size, "avgPx": px}})
		}
	}
	tags := hlExecuteSnapshot{Entry: hlEntryOrderTags{Cloid: hlReadsCloid, StopCloid: hlReadsStopCloid, ExpiresAfterMs: time.Now().Add(2 * time.Minute).UnixMilli(), StopExpiresAfterMs: time.Now().Add(3 * time.Minute).UnixMilli()}}
	flat := func(*hlOrdersVenue) {}
	for _, tc := range []struct {
		name  string
		setup func(v *hlOrdersVenue)
		run   func() (any, error)
		sent  string
		allow string
	}{
		{name: "open with leverage and stop", setup: flat, run: execute("buy", 0.50005, 2.5, 0, 0, hlCloseModeNone, hlExecuteSnapshot{}, "cross"), sent: "updateLeverage order order"},
		{name: "guarded open with known leverage", setup: flat, run: execute("sell", 0.5, 3, 0, 0, hlCloseModeNone, hlExecuteSnapshot{AccountLeverage: 5, AccountMarginMode: "cross", Entry: tags.Entry}, "cross"), sent: "order order"},
		{name: "open with a partial fill", setup: func(v *hlOrdersVenue) { v.fillSize = "0.31" }, run: execute("buy", 0.5, 2, 0, 0, hlCloseModeNone, hlExecuteSnapshot{}, ""), sent: "order order"},
		{name: "rejected open", setup: answer("order", 1, orderError("Insufficient margin to place order. asset=1")), run: execute("buy", 0.5, 2, 0, 0, hlCloseModeNone, hlExecuteSnapshot{}, ""), sent: "order"},
		{name: "refused open request", setup: answer("order", 1, func(w http.ResponseWriter) {
			_, _ = w.Write([]byte(`{"status":"err","response":"User or API Wallet 0xabc does not exist."}`))
		}), run: execute("buy", 0.5, 2, 0, 0, hlCloseModeNone, hlExecuteSnapshot{}, ""), sent: "order"},
		{name: "open with no order status", setup: answer("order", 1, func(w http.ResponseWriter) {
			_, _ = w.Write([]byte(`{"status":"ok","response":{"type":"order","data":{"statuses":[]}}}`))
		}), run: execute("buy", 0.5, 2, 0, 0, hlCloseModeNone, hlExecuteSnapshot{}, ""), sent: "order"},
		{name: "open with a zero fill", setup: answer("order", 1, filled("0.0", "0.0")), run: execute("buy", 0.5, 2, 0, 0, hlCloseModeNone, hlExecuteSnapshot{}, ""), sent: "order"},
		{name: "flip with cancel and net stop", setup: holding("0.7"), run: execute("sell", 1.2, 2, 41, 0.7, hlCloseModeNone, hlExecuteSnapshot{}, "", 42), sent: "cancel cancel order order"},
		{name: "initial stop fills at submit", setup: answer("order", 2, filled("0.5", "1950")), run: execute("buy", 0.5, 2, 0, 0, hlCloseModeNone, hlExecuteSnapshot{}, ""), sent: "order order"},
		{name: "initial stop is rejected", setup: answer("order", 2, orderError("Invalid TP/SL price. asset=1")), run: execute("buy", 0.5, 2, 0, 0, hlCloseModeNone, hlExecuteSnapshot{}, ""), sent: "order order"},
		{name: "open with a failed fee lookup", setup: func(v *hlOrdersVenue) {
			v.fault = func(r hlReadsRequest, _ int, w http.ResponseWriter) bool {
				if r.Type != "userFillsByTime" {
					return false
				}
				w.WriteHeader(http.StatusInternalServerError)
				return true
			}
		}, run: execute("buy", 0.5, 2, 0, 0, hlCloseModeNone, hlExecuteSnapshot{}, ""), sent: "order order"},
		{name: "execute sized close with one failed cancel", setup: holding("0.7"), run: execute("sell", 0.29999999999, 0, 41, 0, hlCloseModeReduceOnly, hlExecuteSnapshot{}, "", 999), sent: "cancel cancel order"},
		{name: "execute cross close", setup: holding("0.7"), run: execute("sell", 0.3, 0, 0, 0, hlCloseModeCross, hlExecuteSnapshot{}, ""), sent: "order"},
		{name: "execute whole close", setup: holding("0.7"), run: execute("sell", 0.7, 0, 41, 0, hlCloseModeWhole, hlExecuteSnapshot{}, ""), sent: "cancel order"},

		{name: "sized close that covers its threshold", setup: holding("0.7"), run: sized("sell", hlCloseModeReduceOnly, 0.7, 0.6999, 41, 42), sent: "order cancel cancel"},
		{name: "sized close below its threshold", setup: func(v *hlOrdersVenue) { holding("0.7")(v); v.fillSize = "0.4" }, run: sized("sell", hlCloseModeReduceOnly, 0.7, 0.6999, 41), sent: "order"},
		{name: "sized cross close", setup: holding("0.7"), run: sized("sell", hlCloseModeCross, 0.123456, 0), sent: "order"},
		{name: "sized close below one lot", setup: holding("0.7"), run: sized("sell", hlCloseModeReduceOnly, 0.00001, 0), sent: ""},
		{name: "rejected sized close", setup: answer("order", 1, orderError("Order must have minimum value of $10.")), run: sized("sell", hlCloseModeReduceOnly, 0.004, 0.003, 41), sent: "order"},
		{name: "whole close", setup: holding("-0.7"), run: whole(0, false, 41, 42), sent: "cancel cancel order", allow: ".order_outcome"},
		{name: "partial close", setup: holding("0.7"), run: whole(0.25005, false, 41), sent: "cancel order", allow: ".order_outcome"},
		{name: "force close cancels after the fill", setup: holding("0.7"), run: whole(0, true, 41), sent: "order cancel", allow: ".order_outcome"},
		{name: "rejected whole close after a cancel", setup: answer("order", 1, orderError("Price too far from oracle")), run: whole(0, false, 41), sent: "cancel order", allow: ".order_outcome"},

		{name: "stop moves in place", setup: holding("0.7"), run: update(0.7, 1912.3456, 41), sent: "batchModify"},
		{name: "stop placed with no old stop", setup: flat, run: update(0.69999999999, 1912.3456, 0), sent: "order"},
		{name: "old stop already filled", setup: func(v *hlOrdersVenue) {
			at := time.Now().Add(-time.Hour).UnixMilli()
			v.order(55, "", "ETH", "filled", "0.7", "0.0", at, at)
			v.set(func() { v.fills = []map[string]any{hlReadsFill(55, 9, "ETH", "0.7", "1900", "0.2", at)} })
		}, run: update(0.7, 1912, 55), sent: ""},
		{name: "old stop cancelled earlier", setup: func(v *hlOrdersVenue) {
			at := time.Now().Add(-time.Hour).UnixMilli()
			v.order(55, "", "ETH", "canceled", "0.7", "0.7", at, at)
		}, run: update(0.7, 1912, 55), sent: "order"},
		{name: "stop fills at submit", setup: answer("order", 1, filled("0.7", "1999")), run: update(0.7, 2100, 0), sent: "order"},
		{name: "stop change refused", setup: answer("batchModify", 1, func(w http.ResponseWriter) {
			_, _ = w.Write([]byte(`{"status":"err","response":"Cannot modify canceled or filled order"}`))
		}), run: update(0.7, 1912, 41), sent: "batchModify"},
		{name: "cancel-only stop", setup: holding("0.7"), run: update(0, 0, 41), sent: "cancel"},
		{name: "open orders unreadable", setup: func(v *hlOrdersVenue) {
			v.fault = func(r hlReadsRequest, _ int, w http.ResponseWriter) bool {
				if r.Type == "openOrders" {
					w.WriteHeader(http.StatusInternalServerError)
				}
				return r.Type == "openOrders"
			}
		}, run: update(0.7, 1912, 41), sent: ""},

		{name: "protection from nothing", setup: flat, run: protect(func(*hlProtectionPlan) {}, ""), sent: "order order order order"},
		{name: "protection already rests", setup: holding("0.7"), run: protect(func(p *hlProtectionPlan) {
			p.StopLossOID, p.Tiers = 41, nil
		}, ""), sent: ""},
		{name: "forced stop replacement with a preserved trigger", setup: holding("0.7"), run: protect(func(p *hlProtectionPlan) {
			p.StopLossOID, p.ForceSLReplace, p.PreserveMovedStop, p.StopLossTriggerPx, p.Tiers = 41, true, true, 1912.34567, nil
		}, ""), sent: "cancel order"},
		{name: "surplus, armed, forced and hinted tiers", setup: holding("0.7"), run: protect(func(p *hlProtectionPlan) {
			p.StopLossOID, p.CancelTPOIDs, p.TPOIDs = 41, []int64{42}, []int64{0, 88, 0}
			p.TPArmedTiers = []bool{true, true, false}
		}, `[{"oid":88,"filled":true,"fee":0.1,"count":1}]`), sent: "cancel order"},
		{name: "tier size below one lot", setup: flat, run: protect(func(p *hlProtectionPlan) { p.Size, p.StopLossATRMult = 0.00004, 0 }, ""), sent: ""},
		{name: "protection stop fills at submit", setup: answer("order", 1, filled("0.7", "1937")), run: protect(func(*hlProtectionPlan) {}, ""), sent: "order"},

		{name: "resting limit", setup: flat, run: limitOpen("Alo", 1987.654321), sent: "order", allow: ".order_outcome"},
		{name: "marketable limit", setup: flat, run: limitOpen("Ioc", 2010), sent: "order", allow: ".order_outcome"},
		{name: "rejected limit", setup: answer("order", 1, orderError("Post only order would have immediately matched")), run: limitOpen("Alo", 2010), sent: "order", allow: ".order_outcome"},
		{name: "acknowledged cancel", setup: holding("0.7"), run: func() (any, error) {
			res, _, err := RunHyperliquidCancelOrder(auth(hlWriteCancel).forOrder(41), sc.Script, "ETH", 41)
			return res, err
		}, sent: "cancel"},
	} {
		t.Run(strings.ReplaceAll(tc.name, " ", "-"), func(t *testing.T) {
			results, trails, books := map[string]map[string]string{}, map[string][]string{}, map[string]string{}
			for _, mode := range []string{hlReadsPython, hlReadsGo} {
				v := newHLOrdersVenue(t, true)
				useHLOrders(t, mode, v)
				t.Setenv("HL_READS_TEST_URL", v.srv.URL)
				tc.setup(v)
				store = openTestStore(t, newLimitTestStateDB(t))
				res, err := tc.run()
				if res == nil {
					t.Fatalf("%s returned no result: %v", mode, err)
				}
				flat, ferr := hlCompareFlatten(res, map[string]bool{"timestamp": true})
				if ferr != nil {
					t.Fatal(ferr)
				}
				for k := range flat {
					if strings.Contains(k, "error") && !strings.HasSuffix(k, ".length") && flat[k] != `""` {
						flat[k] = "set"
					}
				}
				flat["returned an error"] = fmt.Sprint(err != nil)
				agent := map[string]string{hlReadsPython: "python", hlReadsGo: "Go-http-client"}[mode]
				if n := v.count("", ""); v.count("", agent) != n {
					t.Fatalf("%s mode mixed engines: %+v", mode, v.requests)
				}
				if got := strings.Join(v.sentTypes(), " "); got != tc.sent {
					t.Errorf("%s sent %q, want %q; result %v", mode, got, tc.sent, flat)
				}
				guarded := strings.HasPrefix(tc.name, "guarded")
				if !guarded && mode == hlReadsGo {
					signed := map[string]bool{}
					for _, a := range v.sent {
						if id, ok := a.order()["c"].(string); ok {
							signed[id] = true
						}
					}
					for _, key := range []string{".client_order_id", ".stop_client_order_id", ".stop_loss.client_order_id"} {
						if id := flat[key]; id != "" && !signed[strings.Trim(id, `"`)] {
							t.Errorf("%s reports %s %s, which no signed order carries", mode, key, id)
						}
						delete(flat, key)
					}
				}
				for i, a := range v.sent {
					order := a.order()
					risk := a.Type == "order" && (order["r"] == false || (i > 0 && v.sent[i-1].order()["r"] == false))
					if want := risk && (guarded || mode == hlReadsGo); (a.Expires > 0) != want {
						t.Errorf("%s action %d (%s) carries expiry %d, want one: %t", mode, i, a.Type, a.Expires, want)
					}
				}
				rows, rerr := store.unresolvedHLSendIntents()
				if rerr != nil {
					t.Fatal(rerr)
				}
				for _, in := range rows {
					if mode == hlReadsPython || in.Status == hlIntentSubmitting || (in.Status == hlIntentUnknown) != strings.Contains(tc.name, "no order status") {
						t.Errorf("%s left the order record %s", mode, in.summary())
					}
				}
				results[mode], trails[mode] = flat, hlOrdersSignedTrail(v)
				blob, _ := json.Marshal([]any{v.position, v.open})
				books[mode] = strings.ReplaceAll(string(blob), " ", "")
			}
			for _, diff := range hlCompareDiff(results[hlReadsPython], results[hlReadsGo], false) {
				if tc.allow == "" || !strings.HasPrefix(diff, tc.allow+" ") {
					t.Errorf("result differs: %s", diff)
				}
			}
			if py, got := strings.Join(trails[hlReadsPython], "\n"), strings.Join(trails[hlReadsGo], "\n"); py != got {
				t.Errorf("signed actions differ:\npython\n%s\ngo\n%s", py, got)
			}
			if books[hlReadsPython] != books[hlReadsGo] {
				t.Errorf("venue books differ:\npython %s\ngo     %s", books[hlReadsPython], books[hlReadsGo])
			}
		})
	}
}

func hlOrdersPythonLaunches(t *testing.T, path string) (moved, other map[string]int) {
	t.Helper()
	blob, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	moved, other = map[string]int{}, map[string]int{}
	for _, line := range strings.Split(strings.TrimSpace(string(blob)), "\n") {
		var argv []string
		if json.Unmarshal([]byte(line), &argv) != nil || len(argv) == 0 {
			continue
		}
		name := filepath.Base(argv[0])
		if slices.Contains(argv, "--probe-only") {
			other["probe "+name]++
			continue
		}
		into := other
		for _, arg := range argv {
			switch flag, _, _ := strings.Cut(arg, "="); flag {
			case "--execute", "--update-stop-loss", "--sync-protection", "--limit-open", "--cancel-order", "--quote-place", "--quote-cancel":
				name, into = flag, moved
			}
		}
		if name == "close_hyperliquid_position.py" || name == "fetch_hl_agent_status.py" {
			into = moved
		}
		into[name]++
	}
	return moved, other
}

func hlCaseDefaultEngine(t *testing.T) {
	root := entryOperatorRepoRoot(t)
	const id = "hl-default-btc"
	for _, tc := range []struct {
		name, engine, agent string
		keys                map[string]any
	}{
		{"no engine key", hlReadsGo, "Go-http-client", nil},
		{"python", hlReadsPython, "python", map[string]any{"strategy_engine": "python", "hyperliquid_client": map[string]any{"reads": "python"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v, socket := newHLOrdersVenue(t, true), newMRPSocket(t)
			useHLOrders(t, hlReadsGo, v)
			mark := strconv.FormatFloat(mrpMark(), 'f', 4, 64)
			v.set(func() {
				v.mids["BTC"], v.position = mark, hlReadsPosition("BTC", "0.5")
				v.fault = func(r hlReadsRequest, _ int, w http.ResponseWriter) bool {
					switch r.Type {
					case "candleSnapshot":
						rows := []any{}
						last := time.Now().UnixMilli() / mrpIntervalMs * mrpIntervalMs
						for open := last - 200*mrpIntervalMs; open <= last; open += mrpIntervalMs {
							rows = append(rows, mrpCandle("BTC", open))
						}
						_ = json.NewEncoder(w).Encode(rows)
					case "fundingHistory":
						_, _ = w.Write([]byte("[]"))
					default:
						return false
					}
					return true
				}
			})
			dir, site := t.TempDir(), hlReadsPythonDir(t)
			cfgPath, launches := filepath.Join(dir, "config.json"), filepath.Join(dir, "python.log")
			doc := map[string]any{"config_version": CurrentConfigVersion, "interval_seconds": 5, "db_file": filepath.Join(dir, "state.db"), "market_feed": "websocket",
				"log_dir": filepath.Join(dir, "logs"), "auto_update": "off", "status_token": "fixture-status-token",
				"strategies": []any{map[string]any{"id": id, "type": "perps", "platform": "hyperliquid", "script": hyperliquidCheckScript, "allow_no_edge": true,
					"args": []any{"hold", "BTC", "1m", "--mode=live"}, "capital": 10000, "leverage": 1, "max_drawdown_pct": 90, "stop_loss_atr_mult": 2,
					"close_strategy": map[string]any{"name": "tiered_tp_pct", "params": map[string]any{"tp_tiers": []any{map[string]any{"profit_pct": 0.03, "close_fraction": 1.0}}}}}}}
			maps.Copy(doc, tc.keys)
			blob, err := json.Marshal(doc)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(cfgPath, blob, 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadConfig(cfgPath)
			if err != nil {
				t.Fatal(err)
			}
			env := openEntryTestEnv(t, cfg)
			env.strat(id).Positions["BTC"] = &Position{Symbol: "BTC", TradePositionID: "pos-default", Quantity: 0.5, InitialQuantity: 0.5, AvgCost: 90, EntryATR: 1, Side: "long", Multiplier: 1, Leverage: 1,
				OwnerStrategyID: id, OpenedAt: time.Now().Add(-time.Hour), RiskAnchorPrice: 90, ATRMethodAtOpen: ATRMethodSimple}
			env.saveAll()
			env.store.Close()

			cmd := exec.Command(pyintegrationBinary(t), "--config", cfgPath, "--once", "--status-port", strconv.Itoa(htfITFreePort(t)))
			cmd.Dir = root
			cmd.Env = append(os.Environ(), "PYTHONPATH="+site, "HL_READS_TEST_URL="+v.srv.URL, "HL_READS_TEST_LOG="+launches,
				manualRegimeTestHLInfoEnv+"="+v.srv.URL, manualRegimeTestHLWSEnv+"="+socket.url(), "HYPERLIQUID_TESTNET=", "DISCORD_BOT_TOKEN=", "TELEGRAM_BOT_TOKEN=",
				"HTTP_PROXY=http://127.0.0.1:9", "HTTPS_PROXY=http://127.0.0.1:9", "NO_PROXY=127.0.0.1,localhost")
			raw, err := cmd.CombinedOutput()
			out := string(raw)
			if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			other := map[string]string{hlReadsGo: "python", hlReadsPython: "Go-http-client"}[tc.engine]
			if v.count("exchange/order", tc.agent) == 0 || v.count("exchange/", other)+v.count("exchange/order", other) != 0 || v.size("BTC") != 0 {
				t.Fatalf("the close went through %v, the venue holds %v\n%s", v.sentTypes(), v.size("BTC"), out)
			}
			moved, others := hlOrdersPythonLaunches(t, launches)
			checks, reads := others["check_hyperliquid.py"], hlReadsPythonLaunches(t, launches)
			if tc.engine == hlReadsGo && len(moved)+len(reads)+checks != 0 || tc.engine == hlReadsPython && (moved["--execute"] == 0 || checks == 0) {
				t.Fatalf("Python children: orders %v, reads %v, others %v\n%s", moved, reads, others, out)
			}
			for _, want := range []string{"[hl-reads] mode=" + tc.engine, "[hl-orders] mode=" + tc.engine, "[strategy-engine] checks: live go=" + map[string]string{hlReadsGo: "1 python=0", hlReadsPython: "0 python=1"}[tc.engine], "engine=" + tc.engine} {
				if !strings.Contains(out, want) {
					t.Errorf("the startup output lacks %q\n%s", want, out)
				}
			}
			t.Logf("requests by engine: orders %v; Python children %v %v %v", v.sentTypes(), moved, reads, others)
			env = openEntryTestEnv(t, cfg)
			defer env.store.Close()
			if len(env.strat(id).Positions) != 0 || len(env.strat(id).TradeHistory) == 0 {
				t.Fatalf("the close is not booked: %+v\n%s", env.strat(id).Positions, out)
			}
		})
	}
}

func TestHLOrdersSchedulerProcessTrace(t *testing.T) {
	t.Run("default_engine", hlCaseDefaultEngine)
	root := entryOperatorRepoRoot(t)
	v := newHLOrdersVenue(t, true)
	useHLOrders(t, hlReadsGo, v)
	v.set(func() {
		v.fault = func(r hlReadsRequest, _ int, w http.ResponseWriter) bool {
			switch r.Type {
			case "userRole":
				_ = json.NewEncoder(w).Encode(map[string]any{"role": "agent", "data": map[string]any{"user": hlReadsAccount}})
			case "extraAgents":
				_ = json.NewEncoder(w).Encode([]any{map[string]any{"name": "fixture", "address": v.signer, "validUntil": time.Now().Add(100 * 24 * time.Hour).UnixMilli()}})
			default:
				return false
			}
			return true
		}
	})
	dir, site := t.TempDir(), hlReadsPythonDir(t)
	cfgPath, launches := filepath.Join(dir, "config.json"), filepath.Join(dir, "python.log")
	const id = "hl-orders-manual"
	atrDefault := 1.0
	write := func(orders string) {
		t.Helper()
		blob, err := json.Marshal(map[string]any{"config_version": CurrentConfigVersion, "interval_seconds": 2, "db_file": filepath.Join(dir, "state.db"),
			"log_dir": filepath.Join(dir, "logs"), "auto_update": "off", "status_token": "fixture-status-token",
			"hyperliquid_client": map[string]any{"reads": hlReadsGo, "orders": orders},
			"strategies": []any{map[string]any{"id": id, "type": "manual", "platform": "hyperliquid", "script": hyperliquidCheckScript, "symbol": "ETH",
				"timeframe": "1h", "args": []any{"hold", "ETH", "1h", "--mode=live"}, "capital": 10000, "leverage": 1, "max_drawdown_pct": 90, "direction": "both", "stop_loss_atr_mult": atrDefault}}})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfgPath, blob, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(hlReadsGo)
	cfg, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	openEntryTestEnv(t, cfg).store.Close()

	environ := append(os.Environ(), "PYTHONPATH="+site, "HL_READS_TEST_URL="+v.srv.URL, "HL_READS_TEST_LOG="+launches,
		manualRegimeTestHLInfoEnv+"="+v.srv.URL, "HYPERLIQUID_TESTNET=", "DISCORD_BOT_TOKEN=", "TELEGRAM_BOT_TOKEN=", "STATUS_AUTH_TOKEN=fixture-status-token",
		"HTTP_PROXY=http://127.0.0.1:9", "HTTPS_PROXY=http://127.0.0.1:9", "NO_PROXY=127.0.0.1,localhost")
	seen := ""
	run := func(want int, args ...string) string {
		t.Helper()
		cmd := exec.Command(pyintegrationBinary(t), args...)
		cmd.Dir, cmd.Env = root, environ
		out, _ := cmd.CombinedOutput()
		seen += string(out)
		if code := cmd.ProcessState.ExitCode(); code != want {
			t.Fatalf("%v: exit %d, want %d\n%s", args, code, want, out)
		}
		return string(out)
	}
	command := func(want int, name string, args ...string) string {
		t.Helper()
		return run(want, append([]string{name, "--config", cfgPath}, args...)...)
	}
	port := htfITFreePort(t)
	start := func() *mrpDaemon {
		t.Helper()
		d := &mrpDaemon{t: t, port: port, exited: make(chan struct{})}
		d.cmd = exec.Command(pyintegrationBinary(t), "--config", cfgPath, "--status-port", strconv.Itoa(port))
		d.cmd.Dir, d.cmd.Env, d.cmd.Stdout, d.cmd.Stderr = root, environ, d, d
		if err := d.cmd.Start(); err != nil {
			t.Fatal(err)
		}
		go func() {
			d.cmd.Wait()
			close(d.exited)
		}()
		t.Cleanup(func() {
			select {
			case <-d.exited:
			default:
				d.cmd.Process.Kill()
				<-d.exited
			}
		})
		return d
	}
	d := start()
	status := func() (client *hlReadStatusView, body string) {
		req, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/status", port), nil)
		req.Header.Set("Authorization", "Bearer fixture-status-token")
		resp, err := (&http.Client{Timeout: 3 * time.Second}).Do(req)
		if err != nil {
			return nil, ""
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		var doc struct {
			Client *hlReadStatusView `json:"hyperliquid_client"`
		}
		_ = json.Unmarshal(raw, &doc)
		return doc.Client, string(raw)
	}
	dashboard := func(action, params string, refused ...int) {
		t.Helper()
		post := func(path, body string, want int) map[string]any {
			t.Helper()
			req, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("http://127.0.0.1:%d%s", port, path), strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer fixture-status-token")
			req.Header.Set("Content-Type", "application/json")
			resp, err := (&http.Client{Timeout: 60 * time.Second}).Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			raw, _ := io.ReadAll(resp.Body)
			seen += string(raw)
			var doc map[string]any
			if err := json.Unmarshal(raw, &doc); err != nil || resp.StatusCode != want {
				t.Fatalf("%s: http %d: %s", path, resp.StatusCode, raw)
			}
			return doc
		}
		nonce := post("/api/confirm", fmt.Sprintf(`{"action":%q,"strategy_id":%q,"params":%s}`, action, id, params), http.StatusOK)["nonce"]
		post("/api/strategies/"+id+"/"+action, fmt.Sprintf(`{"nonce":%q,"params":%s}`, nonce, params), append(refused, http.StatusOK)[0])
	}
	waitFor := func(what string, cond func() bool) {
		t.Helper()
		d.waitLog(what, 180*time.Second, func(string) bool { return cond() })
	}
	type book struct {
		qty, trigger    float64
		stop            int64
		trades, limits  int
		queued, unknown int
	}
	read := func() (b book) {
		t.Helper()
		store, err := openToolStateStore(cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		db, err := store.dbForStrategy(id)
		if err != nil {
			t.Fatal(err)
		}
		_ = db.db.QueryRow(`SELECT quantity, stop_loss_oid, stop_loss_trigger_px FROM positions WHERE strategy_id = ? AND symbol = 'ETH'`, id).Scan(&b.qty, &b.stop, &b.trigger)
		if err := db.db.QueryRow(`SELECT (SELECT COUNT(*) FROM trades WHERE trade_type != 'funding'), (SELECT COUNT(*) FROM pending_limit_orders), (SELECT COUNT(*) FROM pending_manual_actions),
			(SELECT COUNT(*) FROM hl_send_intents WHERE status IN `+hlUnresolvedIntentSQL+`)`).Scan(&b.trades, &b.limits, &b.queued, &b.unknown); err != nil {
			t.Fatal(err)
		}
		return b
	}
	booked := func(what string, qty float64, trades int) book {
		t.Helper()
		var b book
		waitFor(what, func() bool { b = read(); return b.qty == qty && b.trades == trades && b.queued == 0 })
		return b
	}
	reload := func(orders string, generation int64) {
		t.Helper()
		write(orders)
		if err := d.cmd.Process.Signal(syscall.SIGHUP); err != nil {
			t.Fatal(err)
		}
		waitFor("the reload to "+orders, func() bool {
			s, _ := status()
			return s != nil && s.Generation == generation && s.OrdersConfigured == orders && s.OrdersEffective == orders
		})
	}

	d.waitCycles(1)
	if out := d.output(); !strings.Contains(out, "[hl-orders] mode=go generation=1") || strings.Contains(out, "HL API WALLET CRITICAL") || v.count("extraAgents", "Go-http-client") == 0 {
		t.Fatalf("startup in go mode:\n%s", out)
	}
	percentOpen := func(engine string, open func()) {
		t.Helper()
		sent, earlier := len(v.sentTypes()), read().trades
		command(2, "manual-open", id, "--side", "long", "--size", "0.5", "--atr", "40", "--stop-loss-pct", "2", "--stop-loss-atr-mult", "1.5")
		dashboard("open", `{"side":"long","size":0.5,"atr":40,"sl_pct":2,"sl_atr_mult":1.5}`, http.StatusBadRequest)
		if got := len(v.sentTypes()); got != sent {
			t.Fatalf("%s: a refused open sent %d requests", engine, got-sent)
		}
		open()
		b := booked(engine+" percent open", 0.5, earlier+1)
		for range 3 {
			d.waitFreshCycle()
		}
		b = read()
		if stops := percentStops(v); len(stops) != 1 || b.stop != stops[0] || b.trigger != 1960 {
			t.Fatalf("%s: the book %+v and the venue stops %v differ", engine, b, stops)
		}
		t.Logf("%s engine: one stop %d rests at $%.0f and the book names it after 3 more cycles", engine, b.stop, b.trigger)
		command(0, "manual-close", id)
		booked(engine+" percent close", 0, earlier+2)
		if stops := v.restingStops(); len(stops) != 0 {
			t.Fatalf("%s: the full close left %v", engine, stops)
		}
	}
	percentOpen(hlReadsGo, func() {
		command(0, "manual-open", id, "--side", "long", "--size", "0.5", "--atr", "40", "--stop-loss-pct", "2")
	})
	d.stop()
	seen += d.output()
	atrDefault = 0
	write(hlReadsGo)
	d = start()
	d.waitCycles(1)
	command(0, "manual-open", id, "--side", "long", "--size", "0.3", "--limit-price", "1950", "--atr", "40")
	waitFor("the tracked limit order", func() bool { b := read(); return b.limits == 1 && b.unknown == 0 })
	command(0, "manual-cancel", id)
	waitFor("the cancelled limit order", func() bool { return read().limits == 0 })
	command(0, "manual-open", id, "--side", "long", "--size", "0.5", "--atr", "40", "--stop-loss-atr-mult", "1.5")
	opened := booked("the open", 0.5, 3)
	if stops := v.restingStops(); opened.unknown != 0 || len(stops) == 0 || opened.stop != stops[0] {
		t.Fatalf("opened book %+v with venue stops %v", opened, stops)
	}
	dashboard("add", `{"size":0.1}`)
	booked("the dashboard add", 0.6, 4)
	waitFor("the resized stop", func() bool { b := read(); return b.stop != opened.stop && slices.Contains(v.restingStops(), b.stop) })
	command(0, "manual-update-sl", id, "--trigger", "1912")
	var moved book
	waitFor("the moved stop", func() bool { moved = read(); return moved.queued == 0 && moved.trigger == 1912 })
	if row := v.restingStops(); !slices.Contains(row, moved.stop) {
		t.Fatalf("the book names stop %d, the venue rests %v", moved.stop, row)
	}

	command(0, "manual-close", id, "--qty", "0.2")
	before := booked("the partial close", 0.4, 5)
	launchedInGo, others := hlOrdersPythonLaunches(t, launches)
	if len(launchedInGo) != 0 || v.count("exchange/order", "python") != 0 || others["probe check_hyperliquid.py"] == 0 || others["check_hyperliquid.py"] == 0 {
		t.Fatalf("go mode launched Python for moved operations: %v; separate probes and checks: %v", launchedInGo, others)
	}
	t.Logf("Python children in go mode, all outside the moved operations: %v", others)

	reload(hlReadsPython, 2)
	command(0, "manual-close", id)
	if inPython, _ := hlOrdersPythonLaunches(t, launches); inPython["--execute"] == 0 || v.count("exchange/order", "python") == 0 || v.size("ETH") != 0 {
		t.Fatalf("python mode did not use the Python order path: %v, the venue holds %v", inPython, v.size("ETH"))
	}
	waitFor("the full close", func() bool { b := read(); return b.qty == 0 && b.queued == 0 })
	percentOpen(hlReadsPython, func() { dashboard("open", `{"side":"long","size":0.5,"atr":40,"sl_pct":2}`) })
	reload(hlReadsGo, 3)
	_, body := status()
	d.stop()
	run(0, "--config", cfgPath, "--once")
	if after := read(); after.qty != 0 || after.trades != before.trades+3 || after.queued != 0 || after.limits != 0 || after.unknown != 0 {
		t.Fatalf("the engine changes altered the history: before %+v after %+v", before, after)
	}

	env := openEntryTestEnv(t, cfg)
	sc, now := cfg.Strategies[0], time.Now()
	lost := &hlSendIntent{ID: "hi-lost", StrategyID: id, AccountKey: hyperliquidEntryAccountKey(), Coin: "ETH", Kind: hlIntentManual, Side: "buy", Cloid: hlReadsCloid, Status: hlIntentUnknown,
		ExpiresAfterMs: now.Add(-time.Hour).UnixMilli(), RequestJSON: "{}", CreatedAtMs: now.Add(-2 * time.Hour).UnixMilli(), UpdatedAtMs: now.UnixMilli()}
	if err := env.fileFor(id).reserveHLSendIntent(lost); err != nil {
		t.Fatal(err)
	}
	env.store.Close()
	if out := run(0, "storage-inspect", "--config", cfgPath); !strings.Contains(out, "UNRESOLVED HYPERLIQUID ORDER") || !strings.Contains(out, lost.ID) {
		t.Fatalf("storage-inspect does not list the open record:\n%s", out)
	}
	at := now.Add(-time.Hour).UnixMilli()
	command(1, "manual-clear-send-intent", lost.ID)
	v.order(77, hlReadsCloid, "ETH", "open", "0.5", "0.5", at, at)
	if out := command(1, "manual-clear-send-intent", lost.ID, "--flattened"); !strings.Contains(out, "cancel it first") {
		t.Fatalf("an open order was cleared:\n%s", out)
	}
	v.order(77, hlReadsCloid, "ETH", "canceled", "0.5", "0.5", at, at)
	trades := read().trades
	command(0, "manual-clear-send-intent", lost.ID, "--flattened")
	if b := read(); b.unknown != 0 || b.trades != trades {
		t.Fatalf("the cleared record left %+v", b)
	}
	if out := run(0, "inspect", "--config", cfgPath, sc.ID); !strings.Contains(out, "hyperliquid_orders:  go; effective go") {
		t.Fatalf("inspect:\n%s", out)
	}
	if out := run(0, "inspect", "--config", cfgPath, "--json", sc.ID); !strings.Contains(out, `"hyperliquid_client_orders_effective": "go"`) {
		t.Fatalf("inspect --json:\n%s", out)
	}

	texts := map[string]string{"daemon log": d.output(), "command output": seen, "status": body}
	files, err := filepath.Glob(filepath.Join(dir, "*"))
	if err != nil {
		t.Fatal(err)
	}
	logs, _ := filepath.Glob(filepath.Join(dir, "logs", "*"))
	for _, path := range append(files, logs...) {
		if blob, err := os.ReadFile(path); err == nil {
			texts[path] = string(blob)
		}
	}
	secret := strings.TrimPrefix(hlOrdersTestKey, "0x")
	number, _ := new(big.Int).SetString(secret, 16)
	for where, text := range texts {
		if strings.Contains(strings.ToLower(text), secret) || strings.Contains(text, number.String()) {
			t.Fatalf("%s carries the signing key", where)
		}
	}
}
