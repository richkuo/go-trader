//go:build pyintegration

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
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
)

const hlReadsPythonSite = `import importlib.machinery, json, os, sys
os.environ["GO_TRADER_HL_OHLCV_CACHE"] = "0"
_target = os.environ["HL_READS_TEST_URL"]
_log = os.environ.get("HL_READS_TEST_LOG", "")
if _log:
    with open(_log, "a") as fh:
        fh.write(json.dumps(sys.orig_argv[1:]) + "\n")
import requests
_send = requests.Session.request
def _request(self, method, url, *args, **kwargs):
    for host in ("https://api.hyperliquid.xyz", "https://api.hyperliquid-testnet.xyz"):
        if url.startswith(host):
            url = _target + url[len(host):]
    return _send(self, method, url, *args, **kwargs)
requests.Session.request = _request

class _NoSharedMetaCache:
    def find_spec(self, name, path, target=None):
        if name not in ("adapter", "platforms.hyperliquid.adapter"):
            return None
        spec = importlib.machinery.PathFinder.find_spec(name, path)
        if spec is None or spec.loader is None:
            return None
        run = spec.loader.exec_module
        def exec_module(module):
            run(module)
            module._load_meta_cache = lambda *a, **k: None
            module._save_meta_cache = lambda *a, **k: None
        spec.loader.exec_module = exec_module
        return spec

sys.meta_path.insert(0, _NoSharedMetaCache())
`

const hlReadsCloid = "0x000000000000000000000000000000aa"

const hlReadsStopCloid = "0x000000000000000000000000000000bb"

func hlReadsPythonDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "sitecustomize.py"), []byte(hlReadsPythonSite), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func hlReadsRichVenue(t *testing.T) (*hlReadsVenue, int64) {
	t.Helper()
	v := newHLReadsVenue(t)
	at := time.Now().Add(-3 * time.Hour).UnixMilli()
	v.order(9001, "", "ETH", "canceled", "0.5", "0.2", at, at+5000)
	v.order(9002, "", "ETH", "open", "1.5", "1.5", at, at)
	v.order(901, hlReadsCloid, "ETH", "filled", "0.4", "0.0", at+10, at+20)
	v.set(func() {
		v.position = hlReadsPosition("ETH", "0.70")
		v.open = []map[string]any{{"coin": "ETH", "oid": 9002, "side": "B", "limitPx": "1900", "sz": "1.5", "origSz": "1.5", "timestamp": at}}
		v.frontend = []map[string]any{
			{"coin": "ETH", "oid": 9002, "side": "B", "limitPx": "1900", "sz": "1.5", "isTrigger": false, "triggerPx": "0.0", "reduceOnly": false, "orderType": "Limit", "children": []any{}},
			{"coin": "BTC", "oid": 44, "side": "A", "sz": "0.0123", "isTrigger": true, "triggerPx": "61234.5", "reduceOnly": true, "orderType": "Stop Market", "children": []any{}},
		}
		v.fills = nil
		for i := int64(0); i < 1100; i++ {
			v.fills = append(v.fills, hlReadsFill(700+i/300, 5000+i, "BTC", "0.013", "61234.5", "0.0123", at+1+i))
		}
		v.fills = append(v.fills,
			hlReadsFill(9001, 1, "ETH", "0.1", "1999.7", "0.071", at+1500), hlReadsFill(9001, 2, "ETH", "0.2", "1996.3", "-0.003", at+1501),
			hlReadsFill(901, 3, "ETH", "0.15", "2001.1", "0.0301", at+1600), hlReadsFill(901, 4, "ETH", "0.25", "2003.3", "0.0503", at+1600))
	})
	return v, at
}

func TestHLReadsCompareCommandMatchesPython(t *testing.T) {
	root := entryOperatorRepoRoot(t)
	v, at := hlReadsRichVenue(t)
	dir := t.TempDir()
	config := func(client any) string {
		doc := map[string]any{"config_version": CurrentConfigVersion, "interval_seconds": 60, "db_file": filepath.Join(dir, "state.db"),
			"log_dir": filepath.Join(dir, "logs"), "auto_update": "off", "strategies": []any{
				map[string]any{"id": "hl-reads-eth", "type": "perps", "platform": "hyperliquid", "script": hyperliquidCheckScript,
					"args": []any{"hold", "ETH", "1h", "--mode=paper"}, "capital": 1000, "leverage": 1, "max_drawdown_pct": 90}}}
		if client != nil {
			doc["hyperliquid_client"] = client
		}
		blob, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "config.json")
		if err := os.WriteFile(path, blob, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	bin, site := pyintegrationBinary(t), hlReadsPythonDir(t)
	var extraEnv []string
	run := func(args ...string) (string, int) {
		cmd := exec.Command(bin, args...)
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "PYTHONPATH="+site, "HL_READS_TEST_URL="+v.srv.URL, manualRegimeTestHLInfoEnv+"="+v.srv.URL,
			"HYPERLIQUID_SECRET_KEY=", "HYPERLIQUID_TESTNET=", "HYPERLIQUID_ACCOUNT_ADDRESS="+hlReadsAccount, "DISCORD_BOT_TOKEN=", "TELEGRAM_BOT_TOKEN=")
		cmd.Env = append(cmd.Env, extraEnv...)
		out, _ := cmd.CombinedOutput()
		return string(out), cmd.ProcessState.ExitCode()
	}

	compare := []string{"hl-read-compare", "--config", config(nil), "--symbol", "ETH", "--since-ms", strconv.FormatInt(at, 10),
		"--oids", "9001,9002", "--cloids", hlReadsCloid + "," + hlReadsStopCloid}
	out, code := run(compare...)
	if code != 0 || !strings.Contains(out, "different=0 unstable=0 failed=0") || strings.Contains(strings.ToLower(out), hlReadsAccount) {
		t.Fatalf("comparison on equal replies: exit %d\n%s", code, out)
	}
	if python, goReads := v.count("", "python"), v.count("", "Go-http-client"); python == 0 || goReads == 0 {
		t.Fatalf("the comparison did not use both engines: python=%d go=%d", python, goReads)
	}
	v.set(func() {
		for _, r := range v.requests {
			if r.Path != "/info" {
				t.Errorf("the comparison sent %s", r.Path)
			}
		}
		v.fault = func(r hlReadsRequest, _ int, w http.ResponseWriter) bool {
			if r.Type != "clearinghouseState" || !strings.Contains(r.Agent, "Go-http-client") {
				return false
			}
			_ = json.NewEncoder(w).Encode(hlReadsPosition("ETH", "0.71"))
			return true
		}
	})
	out, code = run(compare...)
	if code != 1 || !strings.Contains(out, `.size python="0.70" go="0.71"`) || !strings.Contains(out, "different=1 unstable=0 failed=0") {
		t.Fatalf("comparison with an injected difference: exit %d\n%s", code, out)
	}

	sent := v.count("", "")
	for _, tc := range []struct {
		client any
		code   int
		want   string
	}{
		{map[string]any{"reads": "go"}, 0, "hyperliquid_reads:   go; effective go"},
		{map[string]any{"reads": "python"}, 0, "hyperliquid_reads:   python"},
		{nil, 0, "hyperliquid_reads:   go; effective go"},
		{nil, 0, "hyperliquid_orders:  go; effective go"},
		{map[string]any{"reads": "python"}, 0, "hyperliquid_orders:  python"},
		{map[string]any{"reads": "rust"}, 1, "hyperliquid_client.reads must be"},
		{map[string]any{"reads": ""}, 1, "hyperliquid_client.reads must be"},
		{map[string]any{"reads": "go", "orders": "go"}, 0, "hyperliquid_orders:  go; effective go"},
		{map[string]any{"reads": "go"}, 0, "hyperliquid_orders:  go; effective go"},
		{map[string]any{"orders": "python"}, 0, "hyperliquid_orders:  python"},
		{map[string]any{"orders": "python"}, 0, "hyperliquid_reads:   go; effective go"},
		{map[string]any{"reads": "python", "orders": "go"}, 1, `hyperliquid_client.orders "go" needs hyperliquid_client.reads "go"`},
		{map[string]any{"read": "go"}, 1, `unknown field "read"`},
	} {
		if out, code := run("inspect", "--config", config(tc.client), "hl-reads-eth"); code != tc.code || !strings.Contains(out, tc.want) {
			t.Errorf("inspect with %v: exit %d, want %d and %q\n%s", tc.client, code, tc.code, tc.want, out)
		}
	}
	noProxy := []string{"HTTPS_PROXY=", "https_proxy=", "ALL_PROXY=", "all_proxy="}
	for _, tc := range []struct {
		client any
		env    []string
		want   []string
	}{
		{nil, []string{"ALL_PROXY=socks5://127.0.0.1:9"}, []string{"hyperliquid_reads:   python", "hyperliquid_orders:  python", "only ALL_PROXY names a proxy"}},
		{map[string]any{"reads": "go", "orders": "go"}, []string{"ALL_PROXY=socks5://127.0.0.1:9"}, []string{"hyperliquid_reads:   go; effective go", "hyperliquid_orders:  go; effective go"}},
		{nil, []string{"HYPERLIQUID_ACCOUNT_ADDRESS="}, []string{"hyperliquid_orders:  go; effective python"}},
		{nil, []string{"HYPERLIQUID_ACCOUNT_ADDRESS=" + hlReadsAccount[2:]}, []string{"hyperliquid_orders:  go; effective python"}},
	} {
		extraEnv = append(slices.Clone(noProxy), tc.env...)
		out, code := run("inspect", "--config", config(tc.client), "hl-reads-eth")
		for _, want := range tc.want {
			if code != 0 || !strings.Contains(out, want) {
				t.Errorf("inspect with %v and %v: exit %d, want %q\n%s", tc.client, tc.env, code, want, out)
			}
		}
	}
	if n := v.count("", ""); n != sent {
		t.Fatalf("inspect sent %d venue requests", n-sent)
	}
}

func TestHLReadsScenariosMatchPython(t *testing.T) {
	root := entryOperatorRepoRoot(t)
	t.Setenv("PYTHONPATH", hlReadsPythonDir(t))
	t.Setenv("HYPERLIQUID_SECRET_KEY", "")
	t.Chdir(root)
	at := time.Now().Add(-2 * time.Hour).UnixMilli()
	until := at + time.Hour.Milliseconds()
	many := func(v *hlReadsVenue, n int64, sameTime bool) {
		for i := int64(0); i < n; i++ {
			ms := at + 100 + i
			if sameTime {
				ms = at + 100
			}
			v.fills = append(v.fills, hlReadsFill(700, 10000+i, "BTC", "0.1", "100", "0.01", ms))
		}
	}
	for _, tc := range []struct {
		name  string
		coin  string
		want  string
		setup func(v *hlReadsVenue)
	}{
		{"stalled full page", "ETH", "a full fill page did not advance in time", func(v *hlReadsVenue) { many(v, 900, true) }},
		{"retention lost", "ETH", "permanent", func(v *hlReadsVenue) { v.pageSize = 2000; many(v, 10100, false) }},
		{"conflicting duplicate", "ETH", "1 conflicting duplicate fill row(s)", func(v *hlReadsVenue) {
			v.fills = append(v.fills, hlReadsFill(9001, 1, "ETH", "0.3", "2000", "0.1", at+50), hlReadsFill(9001, 1, "ETH", "0.3", "2001", "0.1", at+50))
		}},
		{"missing fill", "ETH", "the fill history shows 0.1 of the 0.3 the order executed", func(v *hlReadsVenue) {
			v.fills = append(v.fills, hlReadsFill(9001, 1, "ETH", "0.1", "2000", "0.1", at+50))
		}},
		{"unknown precision", "ETH", "lot metadata for ETH is unknown", func(v *hlReadsVenue) { v.coins = v.coins[:1] }},
		{"more than 40 fill orders", "ETH", "more than 40 fill orders need a client id lookup", func(v *hlReadsVenue) {
			for i := int64(0); i < 41; i++ {
				v.fills = append(v.fills, hlReadsFill(2000+i, i+1, "ETH", "0.01", "2000", "0.1", at+100+i))
				v.statuses[strconv.FormatInt(2000+i, 10)] = map[string]any{"status": "order", "order": map[string]any{"status": "filled", "statusTimestamp": at,
					"order": map[string]any{"oid": 2000 + i, "coin": "ETH", "sz": "0.0", "origSz": "0.01", "timestamp": at, "cloid": nil}}}
			}
		}},
		{"fill owner no longer retained", "ETH", "is no longer retained", func(v *hlReadsVenue) {
			v.fills = append(v.fills, hlReadsFill(2000, 1, "ETH", "0.01", "2000", "0.1", at+100))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := newHLReadsVenue(t)
			useHLReads(t, hlReadsPython, v.srv.URL, "http://127.0.0.1:1")
			t.Setenv("HL_READS_TEST_URL", v.srv.URL)
			v.order(9001, "", "ETH", "canceled", "0.5", "0.2", at, at+10)
			v.set(func() { tc.setup(v) })
			venue := newQuoteLiveVenue(hyperliquidEntryAccountKey(), "")
			reads := []hlCompareRead{
				{name: "limit status", skip: map[string]bool{"timestamp": true}, run: func() (any, error) {
					res, _, err := RunHyperliquidLimitStatus(hyperliquidCheckScript, tc.coin, []int64{9001, 77}, at)
					return res, err
				}},
				{name: "recovery", skip: map[string]bool{"checked_at_ms": true, "timestamp": true, "query_error": true}, run: func() (any, error) {
					res, _, err := RunHyperliquidRecoverEntry(hyperliquidCheckScript, tc.coin, hlReadsCloid, hlReadsStopCloid, at, until)
					return res, err
				}},
				{name: "quote fills", run: func() (any, error) { return venue.RecoverFills(shutdownReadOnlyCtx, tc.coin, at, until) }},
			}
			seen := ""
			for _, r := range reads {
				hlReadBudgetState.Store(newHLReadBudget(nil))
				py, err := hlCompareIn(hlReadsPython, r)
				if err != nil {
					t.Fatalf("%s in python: %v", r.name, err)
				}
				got, err := hlCompareIn(hlReadsGo, r)
				if err != nil {
					t.Fatalf("%s in go: %v", r.name, err)
				}
				if tc.name == "conflicting duplicate" && r.name == "recovery" {
					if got[".order.coverage.complete"] == "true" || got[".order.fills_complete"] == "true" {
						t.Fatalf("a conflicting duplicate left complete entry evidence: %v", got)
					}
					continue
				}
				if diff := hlCompareDiff(py, got, r.near); len(diff) > 0 {
					t.Errorf("%s differs:\n%s", r.name, strings.Join(diff, "\n"))
				}
				seen += fmt.Sprint(got)
			}
			if !strings.Contains(seen, tc.want) {
				t.Errorf("the scenario never reached %q: %s", tc.want, seen)
			}
		})
	}
}

func hlReadsPythonLaunches(t *testing.T, path string) map[string]int {
	t.Helper()
	blob, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	out := map[string]int{}
	for _, line := range strings.Split(string(blob), "\n") {
		if strings.Contains(line, "--probe-only") {
			continue
		}
		for _, call := range []string{"--limit-status", "--list-open-order-oids", "--recover-entry", "--fetch-atr", "--quote-status", "--quote-recover", "--quote-position", "fetch_hl_user_fills.py", "fetch_candles.py"} {
			if strings.Contains(line, `"`+call) || strings.Contains(line, call+`"`) {
				out[call]++
			}
		}
	}
	return out
}

func TestHLAccountReadsSchedulerProcessTrace(t *testing.T) {
	t.Run("shared_weight", hlCaseSharedWeight)
	root := entryOperatorRepoRoot(t)
	mainnet, testnet := newHLReadsVenue(t), newHLReadsVenue(t)
	at := time.Now().Add(-time.Minute).UnixMilli()
	for v, balance := range map[*hlReadsVenue]string{mainnet: "9000.0", testnet: "400.0"} {
		v.position = map[string]any{"marginSummary": map[string]any{"accountValue": balance}, "assetPositions": []any{}, "withdrawable": balance}
	}
	testnet.fills = []map[string]any{hlReadsFill(41, 1, "ETH", "0.5", "1900", "0.7", at)}
	dir, site := t.TempDir(), hlReadsPythonDir(t)
	cfgPath := filepath.Join(dir, "config.json")
	write := func(engine string) *Config {
		t.Helper()
		strategy := func(id, coin string) map[string]any {
			return map[string]any{"id": id, "type": "perps", "platform": "hyperliquid", "script": hyperliquidCheckScript, "allow_no_edge": true, "args": []any{"hold", coin, "1h", "--mode=live"},
				"leverage": 1, "margin_per_trade_usd": 50, "max_drawdown_pct": 90, "stop_loss_pct": 5}
		}
		blob, err := json.Marshal(map[string]any{"config_version": CurrentConfigVersion, "interval_seconds": 5, "db_file": filepath.Join(dir, "state.db"),
			"log_dir": filepath.Join(dir, "logs"), "auto_update": "off", "hyperliquid_client": map[string]any{"reads": engine},
			"strategies": []any{strategy("hl-account-eth", "ETH"), strategy("hl-account-btc", "BTC")}})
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
		return cfg
	}
	t.Setenv("HYPERLIQUID_ACCOUNT_ADDRESS", hlReadsAccount)
	t.Setenv("HYPERLIQUID_SECRET_KEY", hlAgentTestKey)
	env := openEntryTestEnv(t, write(hlReadsGo))
	env.strat("hl-account-eth").Positions["ETH"] = &Position{Symbol: "ETH", TradePositionID: "pos-account", Quantity: 0.5, InitialQuantity: 0.5, AvgCost: 2000, Side: "long", Multiplier: 1, Leverage: 1,
		OwnerStrategyID: "hl-account-eth", OpenedAt: time.Now().Add(-time.Hour), StopLossOID: 41, StopLossTriggerPx: 1900}
	env.saveAll()
	env.store.Close()

	accountReads := func(v *hlReadsVenue) (n int) {
		for _, kind := range []string{"clearinghouseState", "userFillsByTime", "userFunding", "userNonFundingLedgerUpdates", "openOrders", "frontendOpenOrders", "orderStatus"} {
			n += v.count(kind, "")
		}
		return n
	}
	for _, run := range []struct {
		engine, testnet string
		used, other     *hlReadsVenue
	}{{hlReadsGo, "1", testnet, mainnet}, {hlReadsPython, "1", testnet, mainnet}, {hlReadsPython, "", mainnet, testnet}, {hlReadsGo, "", mainnet, testnet}} {
		write(run.engine)
		before, journal := accountReads(run.other), run.used.count("userFunding", "Go-http-client")
		cmd := exec.Command(pyintegrationBinary(t), "--config", cfgPath, "--once", "--status-port", strconv.Itoa(htfITFreePort(t)))
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "PYTHONPATH="+site, "HL_READS_TEST_URL="+run.used.srv.URL, manualRegimeTestHLInfoEnv+"="+mainnet.srv.URL, hlTestnetInfoEnv+"="+testnet.srv.URL,
			"HYPERLIQUID_TESTNET="+run.testnet, "DISCORD_BOT_TOKEN=", "TELEGRAM_BOT_TOKEN=", "HTTP_PROXY=http://127.0.0.1:9", "HTTPS_PROXY=http://127.0.0.1:9", "NO_PROXY=127.0.0.1,localhost")
		raw, err := cmd.CombinedOutput()
		out := string(raw)
		if err != nil {
			t.Fatalf("%s testnet=%q: %v\n%s", run.engine, run.testnet, err, out)
		}
		if got := accountReads(run.other) - before; got != 0 || run.used.count("clearinghouseState", "Go-http-client") == 0 {
			t.Fatalf("%s testnet=%q: the other network saw %d account reads\n%s", run.engine, run.testnet, got, out)
		}
		if !strings.Contains(out, "[hl-reads] coverage=") || strings.Contains(out, "protective_demand=0") {
			t.Fatalf("%s testnet=%q: no protective demand for a live account\n%s", run.engine, run.testnet, out)
		}
		t.Logf("%s testnet=%q: %d journal reads, %d account reads on the selected network", run.engine, run.testnet, run.used.count("userFunding", "Go-http-client")-journal, accountReads(run.used))
	}

	env = openEntryTestEnv(t, write(hlReadsGo))
	defer env.store.Close()
	book := env.strat("hl-account-eth")
	if len(book.Positions) != 0 || len(book.TradeHistory) != 1 || book.TradeHistory[0].ExchangeOrderID != "41" || book.TradeHistory[0].ExchangeFee != 0.7 {
		t.Fatalf("the testnet stop fill is booked as %+v with positions %v", book.TradeHistory, book.Positions)
	}
	db, err := env.store.dbForStrategy("hl-account-eth")
	if err != nil {
		t.Fatal(err)
	}
	for account, balance := range map[string]float64{hlReadsAccount: 9000, hlTestnetLedgerPrefix + hlReadsAccount: 400} {
		if st, found, err := db.GetCashflowJournalState("hyperliquid", account); err != nil || !found || st.BaselineAccountValue != balance {
			t.Fatalf("the cash-flow journal of %s: %+v found=%t err=%v", account, st, found, err)
		}
	}
}

func TestHLReadsSchedulerProcessTrace(t *testing.T) {
	t.Run("python_contracts", pcCases)
	root := pcStage(t)
	v, at := hlReadsRichVenue(t)
	dir, site := t.TempDir(), hlReadsPythonDir(t)
	cfgPath := filepath.Join(dir, "config.json")
	launches := filepath.Join(dir, "python.log")
	const id = "hl-reads-manual"
	write := func(reads string) {
		t.Helper()
		doc := map[string]any{"config_version": CurrentConfigVersion, "interval_seconds": 5, "db_file": filepath.Join(dir, "state.db"),
			"log_dir": filepath.Join(dir, "logs"), "auto_update": "off", "status_token": "fixture-status-token",
			"hyperliquid_client": map[string]any{"reads": reads},
			"strategies": []any{map[string]any{"id": id, "type": "manual", "platform": "hyperliquid", "script": hyperliquidCheckScript, "symbol": "ETH",
				"timeframe": "1h", "args": []any{"hold", "ETH", "1h", "--mode=live"}, "capital": 1000, "leverage": 1, "max_drawdown_pct": 90, "direction": "both"}}}
		blob, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfgPath, blob, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(hlReadsGo)
	t.Setenv("HYPERLIQUID_ACCOUNT_ADDRESS", hlReadsAccount)
	t.Setenv("HYPERLIQUID_SECRET_KEY", hlAgentTestKey)
	cfg, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	env := openEntryTestEnv(t, cfg)
	db, err := env.store.dbForStrategy(id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.InsertPendingLimitOrder(PendingLimitOrder{StrategyID: id, Symbol: "ETH", Side: "long", OrderOID: 9002,
		LimitPrice: 1900, OrderSize: 1.5, TIF: "Gtc", EntryATR: 50, CreatedAt: time.UnixMilli(at).UTC()}); err != nil {
		t.Fatal(err)
	}
	env.store.Close()

	environ := append(os.Environ(), "PYTHONPATH="+site, "HL_READS_TEST_URL="+v.srv.URL, "HL_READS_TEST_LOG="+launches,
		manualRegimeTestHLInfoEnv+"="+v.srv.URL, "HYPERLIQUID_TESTNET=", "DISCORD_BOT_TOKEN=", "TELEGRAM_BOT_TOKEN=", "STATUS_AUTH_TOKEN=fixture-status-token",
		"HTTP_PROXY=http://127.0.0.1:9", "HTTPS_PROXY=http://127.0.0.1:9", "NO_PROXY=127.0.0.1,localhost")
	port := htfITFreePort(t)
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
	book := json.RawMessage(nil)
	status := func() *hlReadStatusView {
		req, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/status", port), nil)
		req.Header.Set("Authorization", "Bearer fixture-status-token")
		resp, err := (&http.Client{Timeout: 3 * time.Second}).Do(req)
		if err != nil {
			return nil
		}
		defer resp.Body.Close()
		var body struct {
			Client     *hlReadStatusView `json:"hyperliquid_client"`
			Strategies json.RawMessage   `json:"strategies"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&body)
		book = body.Strategies
		return body.Client
	}
	waitFor := func(what string, cond func() bool) {
		t.Helper()
		d.waitLog(what, 180*time.Second, func(string) bool { return cond() })
	}
	reload := func(reads string) {
		t.Helper()
		write(reads)
		if err := d.cmd.Process.Signal(syscall.SIGHUP); err != nil {
			t.Fatal(err)
		}
	}

	waitFor("two limit passes in go", func() bool { return v.count("openOrders", "Go-http-client") >= 2 })
	if got := hlReadsPythonLaunches(t, launches); len(got) != 0 {
		t.Fatalf("go mode launched Python for moved reads: %v", got)
	}
	if !strings.Contains(d.output(), "[hl-reads] mode=go generation=1") {
		t.Fatalf("no startup line for the read mode:\n%s", d.output())
	}
	s := status()
	if s == nil || s.Configured != hlReadsGo || s.Effective != hlReadsGo || s.Generation != 1 || s.Budget == nil || s.Budget.ByReason[string(feedRestHLLimitStatus)] == 0 || s.Budget.ProtectiveDemand == 0 {
		t.Fatalf("status in go mode %+v", s)
	}
	reload("rust")
	d.waitLog("the refused reload", 60*time.Second, func(out string) bool { return strings.Contains(out, "hyperliquid_client.reads must be") })
	if s := status(); s == nil || s.Configured != hlReadsGo || s.Generation != 1 {
		t.Fatalf("a refused reload changed the read mode: %+v", s)
	}
	before := string(book)
	pcBreakOperation(t, root, hyperliquidCheckScript, "--limit-status")
	reload(hlReadsPython)
	d.waitLog("the reload that the broken operation stops", 60*time.Second, func(out string) bool {
		return strings.Contains(out, "[reload] ERROR: reload rejected; keeping previous config: the required Python check failed: "+hyperliquidCheckScript+" limit_status:")
	})
	if s := status(); s == nil || s.Configured != hlReadsGo || s.Generation != 1 || len(before) < 3 || string(book) != before || len(hlReadsPythonLaunches(t, launches)) != 0 {
		t.Fatalf("a refused Python check changed the scheduler: %+v, launches %v\nbefore %s\nafter  %s", s, hlReadsPythonLaunches(t, launches), before, book)
	}
	pcRepair(t, root, hyperliquidCheckScript)
	reload(hlReadsPython)
	waitFor("the python limit pass", func() bool { return hlReadsPythonLaunches(t, launches)["--limit-status"] > 0 })
	s = status()
	if s == nil || s.Configured != hlReadsPython || s.Generation != 2 || s.Budget.ByReason[string(feedRestHLLimitStatus)] == 0 || s.Budget.ProtectiveDemand == 0 || s.Budget.ActionDemand != 0 {
		t.Fatalf("status after the reload to python %+v", s)
	}
	pcReplace(t, root, hyperliquidCheckScript, "raise SystemExit('"+pcBrokenOnPurpose+"')\n")
	reload(hlReadsGo)
	waitFor("the third generation", func() bool { s := status(); return s != nil && s.Generation == 3 && s.Configured == hlReadsGo })
	d.stop()
	if strings.Contains(d.output(), "[python-contracts] CRITICAL") {
		t.Fatalf("a listed route was reported as missed:\n%s", d.output())
	}
	if strings.Contains(strings.ToLower(d.output()), hlReadsAccount) {
		t.Fatalf("the scheduler log carries the account address")
	}

	env = openEntryTestEnv(t, cfg)
	if db, err = env.store.dbForStrategy(id); err != nil {
		t.Fatal(err)
	}
	for i, tr := range []Trade{{Side: "buy", Quantity: 0.4, Price: 2002, Value: 800.8, ExchangeOrderID: "901"},
		{Side: "sell", Quantity: 0.3, Price: 1997, Value: 599.1, ExchangeOrderID: "9001", IsClose: true, RealizedPnL: 3}} {
		tr.StrategyID, tr.Symbol, tr.TradeType, tr.PositionID, tr.Timestamp = id, "ETH", "perps", "hl-reads-1", time.UnixMilli(at+1600+int64(i)).UTC()
		if err := db.InsertTrade(id, tr); err != nil {
			t.Fatal(err)
		}
	}
	env.store.Close()
	for _, command := range []string{"hl-fees", "trade-ledger"} {
		run := func(mode string) (string, int, map[string]int) {
			write(mode)
			if err := os.WriteFile(launches, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(pyintegrationBinary(t), "backfill", command, "--config", cfgPath, "--strategy", id)
			cmd.Dir, cmd.Env = root, environ
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			_ = cmd.Run()
			return stdout.String(), cmd.ProcessState.ExitCode(), hlReadsPythonLaunches(t, launches)
		}
		python, code, spawned := run(hlReadsPython)
		if code != 0 || spawned["fetch_hl_user_fills.py"] != 1 || !strings.Contains(python, "Fetched 1104 fills across") {
			t.Fatalf("%s in python: exit %d launches %v\n%s", command, code, spawned, python)
		}
		got, code, spawned := run(hlReadsGo)
		if code != 0 || len(spawned) != 0 || got != python {
			t.Fatalf("%s in go: exit %d launches %v\npython:\n%s\ngo:\n%s", command, code, spawned, python, got)
		}
		v.set(func() {
			v.fault = func(r hlReadsRequest, _ int, w http.ResponseWriter) bool {
				if r.Type != "userFillsByTime" || r.StartTime <= at {
					return false
				}
				w.WriteHeader(http.StatusInternalServerError)
				return true
			}
		})
		if out, code, _ := run(hlReadsGo); code != 1 || strings.Contains(out, "Fetched") {
			t.Fatalf("%s with a failed second page: exit %d\n%s", command, code, out)
		}
		v.set(func() { v.fault = nil })
	}
}
