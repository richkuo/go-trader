//go:build pyintegration

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

const bnPythonSite = `import json, os, sys
_target = os.environ["BN_TEST_URL"]
_log = os.environ.get("BN_TEST_LOG", "")
if _log:
    with open(_log, "a") as fh:
        fh.write(json.dumps(sys.orig_argv[1:]) + "\n")
_refuse = os.environ.get("BN_TEST_REFUSE_CANDLES", "")
if _refuse and os.path.exists(_refuse) and "--probe-only" in sys.orig_argv and any("fetch_candles.py" in a for a in sys.orig_argv):
    os.write(2, b"the fixture refuses the candle probe\n")
    os._exit(3)
import requests
_send = requests.Session.request
def _request(self, method, url, *args, **kwargs):
    host = "https://api.binance.us"
    if url.startswith(host):
        url = _target + url[len(host):]
    return _send(self, method, url, *args, **kwargs)
requests.Session.request = _request
if os.environ.get("BN_TEST_CHANGE"):
    _load = json.load
    def _changed(fh, **kwargs):
        doc = _load(fh, **kwargs)
        for candles in (doc.get("replies") or {}).get("candles", []) if isinstance(doc, dict) else []:
            rows = json.loads(candles["body"])
            rows[-1][4] = "119.5"
            candles["body"] = json.dumps(rows)
        return doc
    json.load = _changed
`

func bnPythonDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "sitecustomize.py"), []byte(bnPythonSite), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func bnPriceLaunches(t *testing.T, path string) (prices, all int) {
	t.Helper()
	blob, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return strings.Count(string(blob), "check_price.py"), strings.Count(string(blob), "\n")
}

func bnPythonEnv(t *testing.T, v *bnVenue) string {
	t.Helper()
	launches := filepath.Join(t.TempDir(), "python.log")
	t.Setenv("PYTHONPATH", bnPythonDir(t))
	t.Setenv("BN_TEST_URL", v.srv.URL)
	t.Setenv("BN_TEST_LOG", launches)
	return launches
}

func bnCaseReadersAgree(t *testing.T) {
	qpRoot(t)
	v := newBNVenue(t)
	want := map[string]float64{}
	symbols := []string{"btc/usdt", "btcusdt", "BTC", "BTCU/SDT", "NOPE/USDT", "XBT/USD", "BTC/USDT:USDT"}
	add := func(base, quote, status, last, symbol string, px float64) {
		v.market(base, quote, status, last)
		symbols = append(symbols, symbol)
		if px > 0 {
			want[symbol] = px
		}
	}
	add("BTC", "USDT", "TRADING", `"65000.50000000"`, "BTC/USDT", 65000.5)
	add("ETH", "USDT", "TRADING", `1999.7`, "ETH/USDT", 1999.7)
	add("PEPE", "USDT", "TRADING", `"0.00001234"`, "PEPE/USDT", 0.00001234)
	add("SHIB", "USDT", "TRADING", `1.234e-05`, "SHIB/USDT", 0.00001234)
	add("YFI", "USDT", "TRADING", `"123456789.12345678"`, "YFI/USDT", 123456789.12345678)
	add("BIG", "USDT", "TRADING", `250000`, "BIG/USDT", 250000)
	add("XBT", "USD", "TRADING", `"65001.25"`, "BTC/USD", 65001.25)
	add("SOL", "USD", "TRADING", `"150.10"`, "SOLUSD", 150.1)
	add("HALT", "USDT", "BREAK", `"3.5"`, "HALT/USDT", 3.5)
	add("ZERO", "USDT", "TRADING", `"0.00000000"`, "ZERO/USDT", 0)
	add("NULL", "USDT", "TRADING", `null`, "NULL/USDT", 0)
	add("BOOL", "USDT", "TRADING", `true`, "BOOL/USDT", 0)
	add("NANS", "USDT", "TRADING", `"NaN"`, "NANS/USDT", 0)
	add("NANN", "USDT", "TRADING", `NaN`, "NANN/USDT", 0)
	add("INFS", "USDT", "TRADING", `"Infinity"`, "INFS/USDT", 0)
	add("INFN", "USDT", "TRADING", `Infinity`, "INFN/USDT", 0)
	add("HUGE", "USDT", "TRADING", `"1e999"`, "HUGE/USDT", 0)
	add("TEXT", "USDT", "TRADING", `"n/a"`, "TEXT/USDT", 0)
	add("GONE", "USDT", "TRADING", ``, "GONE/USDT", 0)
	launches := bnPythonEnv(t, v)

	useBinanceUSReads(t, binanceUSReadsPython, v.srv.URL)
	python, err := currentBinanceUSReadSelection().FetchPrices(symbols, venueRequestTrading)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(v.goRequests()); n != 0 {
		t.Fatalf("the python reader sent %d Go request(s)", n)
	}
	if n, _ := bnPriceLaunches(t, launches); n != 1 {
		t.Fatalf("the python reader started %d check_price.py children, want 1", n)
	}
	publishBinanceUSReadSelection(&Config{BinanceUSClient: &BinanceUSClientConfig{Reads: binanceUSReadsGo}})
	got, err := currentBinanceUSReadSelection().FetchPrices(symbols, venueRequestTrading)
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := bnPriceLaunches(t, launches); n != 1 {
		t.Fatalf("the go reader started a check_price.py child")
	}
	if !maps.Equal(python, want) || !maps.Equal(got, want) {
		t.Fatalf("prices differ\npython %v\ngo     %v\nwant   %v", python, got, want)
	}
	for _, r := range v.goRequests() {
		if r.Path == "/api/v3/exchangeInfo" && r.Query != "showPermissionSets=false" || r.Path != "/api/v3/exchangeInfo" && r.Path != "/api/v3/ticker/24hr" {
			t.Fatalf("unexpected Go request %+v", r)
		}
	}
	if n := len(v.goRequests()); n != 1+len(want)+10 {
		t.Fatalf("the Go batch sent %d requests, want one for the market list and one for each listed symbol", n)
	}
}

type bnClock struct {
	mu sync.Mutex
	at time.Time
}

func (c *bnClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *bnClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}

func bnSettleMarkets(c *binanceUSClient) {
	c.mu.Lock()
	load := c.loading
	c.mu.Unlock()
	if load != nil {
		<-load.done
	}
}

func bnCaseReadFaults(t *testing.T) {
	setup := func(t *testing.T) (*bnVenue, *binanceUSClient, *bnClock) {
		v := newBNVenue(t)
		for _, base := range []string{"A", "B", "C", "D", "E", "F"} {
			v.market(base, "USDT", "TRADING", `"10.5"`)
		}
		c := useBinanceUSReads(t, binanceUSReadsGo, v.srv.URL)
		clock := &bnClock{at: time.Now()}
		c.budget.now = clock.now
		t.Cleanup(func() { bnSettleMarkets(c) })
		return v, c, clock
	}
	batch := []string{"A/USDT", "B/USDT", "C/USDT", "D/USDT", "E/USDT", "F/USDT"}
	read := func(t *testing.T, class venueRequestClass, symbols ...string) map[string]float64 {
		t.Helper()
		got, err := currentBinanceUSReadSelection().FetchPrices(symbols, class)
		if err != nil {
			t.Fatalf("a venue failure must leave symbols out with no batch error: %v", err)
		}
		return got
	}
	only := func(symbol string, f func(http.ResponseWriter)) func(bnRequest, http.ResponseWriter) bool {
		return func(r bnRequest, w http.ResponseWriter) bool {
			if r.Symbol != symbol {
				return false
			}
			f(w)
			return true
		}
	}

	t.Run("one_bad_symbol_leaves_the_others", func(t *testing.T) {
		v, c, _ := setup(t)
		c.requestTimeout = 300 * time.Millisecond
		for name, f := range map[string]func(http.ResponseWriter){
			"status 500":      func(w http.ResponseWriter) { w.WriteHeader(http.StatusInternalServerError) },
			"body":            func(w http.ResponseWriter) { fmt.Fprint(w, `{"symbol":"BUSDT","lastPrice":"1"`) },
			"trailing data":   func(w http.ResponseWriter) { fmt.Fprint(w, `{"symbol":"BUSDT","lastPrice":"1"} {}`) },
			"wrong symbol":    func(w http.ResponseWriter) { fmt.Fprint(w, `{"symbol":"AUSDT","lastPrice":"1"}`) },
			"negative":        func(w http.ResponseWriter) { fmt.Fprint(w, `{"symbol":"BUSDT","lastPrice":"-1"}`) },
			"derived price":   func(w http.ResponseWriter) { fmt.Fprint(w, `{"symbol":"BUSDT","openPrice":"9","priceChange":"1"}`) },
			"timeout":         func(http.ResponseWriter) { time.Sleep(600 * time.Millisecond) },
			"redirect status": func(w http.ResponseWriter) { w.Header().Set("Location", "/api/v3/ping"); w.WriteHeader(302) },
		} {
			v.set(func() { v.fault = only("BUSDT", f) })
			got := read(t, venueRequestTrading, batch...)
			if _, ok := got["B/USDT"]; ok || len(got) != len(batch)-1 {
				t.Errorf("%s: prices %v, want every symbol except B/USDT", name, got)
			}
		}
	})

	t.Run("failed_market_list_is_tried_once_per_batch", func(t *testing.T) {
		v, _, _ := setup(t)
		v.set(func() { v.fault = bnStatus(http.StatusInternalServerError) })
		for want := 1; want <= 2; want++ {
			if got := read(t, venueRequestTrading, batch...); len(got) != 0 || len(v.goRequests()) != want {
				t.Fatalf("batch %d: prices %v after %d requests", want, got, len(v.goRequests()))
			}
		}
		v.set(func() {
			v.fault = func(r bnRequest, w http.ResponseWriter) bool {
				fmt.Fprint(w, `{"symbols":[]}`)
				return true
			}
		})
		if got := read(t, venueRequestTrading, batch...); len(got) != 0 || len(v.goRequests()) != 3 {
			t.Fatalf("an empty market list gave %v after %d requests", got, len(v.goRequests()))
		}
	})

	for _, tc := range []struct {
		name       string
		status     int
		retryAfter func(now time.Time) string
		pause      time.Duration
	}{
		{"429_seconds", 429, func(time.Time) string { return "37" }, 37 * time.Second},
		{"418_seconds", 418, func(time.Time) string { return "7200" }, 2 * time.Hour},
		{"429_missing", 429, nil, time.Minute},
		{"429_malformed", 429, func(time.Time) string { return "soon" }, time.Minute},
		{"429_zero", 429, func(time.Time) string { return "0" }, time.Minute},
		{"418_missing", 418, nil, 2 * time.Minute},
		{"418_past_date", 418, func(now time.Time) string { return now.Add(-time.Hour).UTC().Format(http.TimeFormat) }, 2 * time.Minute},
		{"429_date", 429, func(now time.Time) string { return now.Add(10 * time.Minute).UTC().Format(http.TimeFormat) }, 10*time.Minute - time.Second},
		{"418_too_large", 418, func(time.Time) string { return "99999999999999999999" }, 72 * time.Hour},
		{"418_longer_than_a_ban", 418, func(time.Time) string { return "604800" }, 72 * time.Hour},
		{"418_below_the_overflow_guard", 418, func(time.Time) string { return "9000000000" }, 72 * time.Hour},
		{"429_date_after_a_ban", 429, func(now time.Time) string { return now.Add(240 * time.Hour).UTC().Format(http.TimeFormat) }, 72 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v, _, clock := setup(t)
			read(t, venueRequestTrading, "A/USDT")
			var headers []string
			if tc.retryAfter != nil {
				headers = []string{"Retry-After", tc.retryAfter(clock.now())}
			}
			v.set(func() { v.fault = bnStatus(tc.status, headers...) })
			sent := len(v.goRequests())
			if got := read(t, venueRequestTrading, batch...); len(got) != 0 || len(v.goRequests()) != sent+1 {
				t.Fatalf("the limited batch gave %v after %d request(s), want none after 1", got, len(v.goRequests())-sent)
			}
			clock.advance(tc.pause - time.Second)
			publishBinanceUSReadSelection(&Config{BinanceUSClient: &BinanceUSClientConfig{Reads: binanceUSReadsPython}})
			publishBinanceUSReadSelection(&Config{BinanceUSClient: &BinanceUSClientConfig{Reads: binanceUSReadsGo}})
			if got := read(t, venueRequestTrading, batch...); len(got) != 0 || len(v.goRequests()) != sent+1 {
				t.Fatalf("a request left %s after a %s pause began", tc.pause-time.Second, tc.pause)
			}
			clock.advance(2 * time.Second)
			if got := read(t, venueRequestTrading, batch...); len(got) != 0 || len(v.goRequests()) != sent+2 {
				t.Fatalf("after the pause the batch sent %d request(s), want one probe that is limited again", len(v.goRequests())-sent-1)
			}
			v.set(func() { v.fault = nil })
			clock.advance(73 * time.Hour)
			if got := read(t, venueRequestTrading, batch...); len(got) != len(batch) {
				t.Fatalf("prices after the pause: %v", got)
			}
		})
	}

	t.Run("market_list_refresh_failure_keeps_the_old_list", func(t *testing.T) {
		v, c, clock := setup(t)
		read(t, venueRequestTrading, batch...)
		v.set(func() {
			v.fault = func(r bnRequest, w http.ResponseWriter) bool {
				if r.Path != "/api/v3/exchangeInfo" {
					return false
				}
				w.WriteHeader(http.StatusInternalServerError)
				return true
			}
		})
		lists := func() int {
			n := 0
			for _, r := range v.goRequests() {
				if r.Path == "/api/v3/exchangeInfo" {
					n++
				}
			}
			return n
		}
		clock.advance(time.Hour + time.Second)
		for range 2 {
			if got := read(t, venueRequestTrading, batch...); len(got) != len(batch) {
				t.Fatalf("a failed refresh lost prices: %v", got)
			}
			bnSettleMarkets(c)
		}
		if n := lists(); n != 2 {
			t.Fatalf("the market list was requested %d times, want the first load and one refresh", n)
		}
		v.set(func() { v.fault = nil })
		v.market("NEW", "USDT", "TRADING", `"4"`)
		clock.advance(time.Minute + time.Second)
		read(t, venueRequestTrading, "A/USDT")
		bnSettleMarkets(c)
		if got := read(t, venueRequestTrading, "NEW/USDT"); got["NEW/USDT"] != 4 {
			t.Fatalf("the refreshed list lacks the new market: %v", got)
		}
	})

	t.Run("budget_keeps_a_share_for_trading_reads", func(t *testing.T) {
		v, c, clock := setup(t)
		v.set(func() { v.limit, v.used = 100, "49" })
		if got := read(t, venueRequestTrading, "A/USDT"); len(got) != 1 {
			t.Fatalf("first read: %v", got)
		}
		if view := c.budget.view(); view.Limit != 100 || view.LimitSource != venueLimitVenue || view.Used != 49 {
			t.Fatalf("budget view %+v", view)
		}
		v.set(func() { v.used = "50" })
		sent := len(v.goRequests())
		if got := read(t, venueRequestView, batch...); len(got) != 1 || len(v.goRequests()) != sent+1 {
			t.Fatalf("a view batch at 49 of 100 read %d symbols, want one request up to its half", len(got))
		}
		if got := read(t, venueRequestTrading, "A/USDT", "B/USDT"); len(got) != 2 {
			t.Fatalf("a trading batch above the view share: %v", got)
		}
		v.set(func() { v.used = "100" })
		if got := read(t, venueRequestTrading, batch...); len(got) != 1 {
			t.Fatalf("a trading batch passed the venue limit: %v", got)
		}
		sent = len(v.goRequests())
		if got := read(t, venueRequestTrading, batch...); len(got) != 0 || len(v.goRequests()) != sent {
			t.Fatalf("a full budget still sent %d request(s)", len(v.goRequests())-sent)
		}
		v.set(func() { v.used = "1" })
		clock.advance(time.Minute)
		if got := read(t, venueRequestTrading, batch...); len(got) != len(batch) {
			t.Fatalf("the next window: %v", got)
		}
	})

	t.Run("the_batch_wait_is_bounded_and_keeps_early_prices", func(t *testing.T) {
		v, c, _ := setup(t)
		read(t, venueRequestTrading, "A/USDT")
		c.batchTimeout = 700 * time.Millisecond
		v.set(func() {
			v.fault = func(r bnRequest, _ http.ResponseWriter) bool {
				if r.Symbol != "AUSDT" {
					time.Sleep(2 * time.Second)
				}
				return false
			}
		})
		start := time.Now()
		if got := read(t, venueRequestTrading, batch...); len(got) != 1 || time.Since(start) > 1900*time.Millisecond {
			t.Fatalf("prices %v after %s, want the early one only", got, time.Since(start))
		}
		got, err := currentBinanceUSReadSelection().FetchPrices([]string{"B/USDT"}, venueRequestTrading)
		if !errors.Is(err, context.DeadlineExceeded) || len(got) != 0 {
			t.Fatalf("a batch that ended with no price: %v %v", got, err)
		}
	})
}

type bnDaemonFixture struct {
	t        *testing.T
	root     string
	dir      string
	cfgPath  string
	launches string
	env      []string
	v        *bnVenue
}

func newBNDaemonFixture(t *testing.T) *bnDaemonFixture {
	t.Helper()
	f := &bnDaemonFixture{t: t, root: entryOperatorRepoRoot(t), dir: t.TempDir(), v: newBNVenue(t)}
	f.cfgPath, f.launches = filepath.Join(f.dir, "config.json"), filepath.Join(f.dir, "python.log")
	f.v.market("A", "USDT", "TRADING", `"100"`)
	f.v.market("B", "USDT", "TRADING", `"0.00001234"`)
	f.env = append(os.Environ(), "PYTHONPATH="+bnPythonDir(t), "BN_TEST_URL="+f.v.srv.URL, "BN_TEST_LOG="+f.launches, binanceUSTestURLEnv+"="+f.v.srv.URL,
		"HOME="+f.dir, "DISCORD_BOT_TOKEN=", "TELEGRAM_BOT_TOKEN=", "STATUS_AUTH_TOKEN=fixture-status-token",
		"HTTP_PROXY=http://127.0.0.1:9", "HTTPS_PROXY=http://127.0.0.1:9", "NO_PROXY=127.0.0.1,localhost")
	return f
}

func (f *bnDaemonFixture) write(client any) {
	f.t.Helper()
	strategies := []any{}
	for _, base := range []string{"A", "B"} {
		strategies = append(strategies, map[string]any{"id": "bn-" + strings.ToLower(base), "type": "spot", "platform": "binanceus", "script": "shared_scripts/check_strategy.py",
			"args": []any{"hold", base + "/USDT", "1h", "--mode=paper"}, "capital": 1000, "max_drawdown_pct": 90, "strategy_engine": "python"})
	}
	doc := map[string]any{"config_version": CurrentConfigVersion, "interval_seconds": 5, "db_file": filepath.Join(f.dir, "state.db"),
		"log_dir": filepath.Join(f.dir, "logs"), "log_level": "debug", "auto_update": "off", "status_token": "fixture-status-token", "strategies": strategies}
	if client != nil {
		doc["binanceus_client"] = client
	}
	blob, err := json.Marshal(doc)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(f.cfgPath, blob, 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *bnDaemonFixture) start() *mrpDaemon {
	f.t.Helper()
	port := htfITFreePort(f.t)
	d := &mrpDaemon{t: f.t, port: port, exited: make(chan struct{})}
	d.cmd = exec.Command(pyintegrationBinary(f.t), "--config", f.cfgPath, "--status-port", strconv.Itoa(port))
	d.cmd.Dir, d.cmd.Env, d.cmd.Stdout, d.cmd.Stderr = f.root, f.env, d, d
	if err := d.cmd.Start(); err != nil {
		f.t.Fatal(err)
	}
	go func() {
		d.cmd.Wait()
		close(d.exited)
	}()
	f.t.Cleanup(func() {
		select {
		case <-d.exited:
		default:
			d.cmd.Process.Kill()
			<-d.exited
		}
	})
	return d
}

func (f *bnDaemonFixture) command(args ...string) (string, int) {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, pyintegrationBinary(f.t), args...)
	cmd.Dir, cmd.Env = f.root, f.env
	out, _ := cmd.CombinedOutput()
	return string(out), cmd.ProcessState.ExitCode()
}

type bnStatusBody struct {
	Prices map[string]float64       `json:"prices"`
	Client *binanceUSReadStatusView `json:"binanceus_client"`
}

func bnGetStatus(t *testing.T, port int) bnStatusBody {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/status", port), nil)
	req.Header.Set("Authorization", "Bearer fixture-status-token")
	resp, err := (&http.Client{Timeout: 60 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body bnStatusBody
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil || body.Client == nil {
		t.Fatalf("status: %v %+v", err, body)
	}
	return body
}

const bnSkipLine = "skipping cycle"

func bnCaseReadsProcessTrace(t *testing.T) {
	t.Parallel()
	t.Run("reload_faults_and_saved_book", func(t *testing.T) {
		t.Parallel()
		f := newBNDaemonFixture(t)
		f.write(map[string]any{"reads": "go"})
		cfg, err := LoadConfig(f.cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		db := func() string {
			env := openEntryTestEnv(t, cfg)
			defer env.store.Close()
			s := env.strat("bn-a")
			blob, err := json.Marshal([]any{s.Positions, s.TradeHistory, s.Cash})
			if err != nil {
				t.Fatal(err)
			}
			return string(blob)
		}
		env := openEntryTestEnv(t, cfg)
		opened := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
		s := env.strat("bn-a")
		s.Cash = 900
		s.Positions["A/USDT"] = &Position{Symbol: "A/USDT", TradePositionID: "bn-1", Quantity: 1, InitialQuantity: 1, AvgCost: 100, Side: "long",
			OwnerStrategyID: "bn-a", StopLossTriggerPx: 80, EntryATR: 2, OpenedAt: opened}
		s.TradeHistory = append(s.TradeHistory, Trade{Timestamp: opened, StrategyID: "bn-a", Symbol: "A/USDT", PositionID: "bn-1", Side: "buy", Quantity: 1, Price: 100, Value: 100, TradeType: "spot"})
		env.saveAll()
		env.store.Close()
		before := db()
		if !strings.Contains(before, `"bn-1"`) {
			t.Fatalf("the seeded book was not saved: %s", before)
		}

		d := f.start()
		tickers := func() int {
			n := 0
			for _, r := range f.v.goRequests() {
				if r.Path == "/api/v3/ticker/24hr" {
					n++
				}
			}
			return n
		}
		cycles := func(out string) int { return strings.Count(out, "=== Cycle ") }
		reload := func(client any) {
			t.Helper()
			f.write(client)
			if err := d.cmd.Process.Signal(syscall.SIGHUP); err != nil {
				t.Fatal(err)
			}
		}
		noPriceChild := func(when string, want int) {
			t.Helper()
			if n, all := bnPriceLaunches(t, f.launches); n != want || all == 0 {
				t.Fatalf("%s: %d check_price.py launches of %d Python launches, want %d", when, n, all, want)
			}
		}
		d.waitLog("two priced cycles", 180*time.Second, func(out string) bool { return cycles(out) >= 3 })
		st := bnGetStatus(t, d.port)
		if st.Prices["A/USDT"] != 100 || st.Prices["B/USDT"] != 0.00001234 || st.Client.Effective != "go" || st.Client.Generation != 1 ||
			st.Client.Budget.Limit != 6000 || st.Client.Budget.LimitSource != venueLimitVenue || st.Client.Markets != 2 || st.Client.MarketsAgeSecs == nil {
			t.Fatalf("status in go mode %+v %+v", st, st.Client)
		}
		noPriceChild("go cycles and /status", 0)
		if out := d.output(); !strings.Contains(out, "[binanceus-reads] mode=go generation=1") || strings.Contains(out, bnSkipLine) {
			t.Fatalf("go cycles:\n%s", out)
		}

		f.v.market("B", "USDT", "TRADING", "")
		d.waitLog("the missing symbol line", 60*time.Second, func(out string) bool { return strings.Contains(out, "no price for B/USDT in a trading read") })
		n := cycles(d.output())
		d.waitLog("a cycle beside a missing symbol", 60*time.Second, func(out string) bool { return cycles(out) > n })
		if strings.Contains(d.output(), bnSkipLine) {
			t.Fatal("one missing symbol skipped the cycle")
		}
		f.v.market("B", "USDT", "TRADING", `"0.00001234"`)

		f.v.set(func() { f.v.fault = bnStatus(http.StatusInternalServerError) })
		d.waitLog("a skipped cycle", 60*time.Second, func(out string) bool {
			return strings.Contains(out, "All prices are zero/missing — skipping cycle")
		})
		f.v.set(func() { f.v.fault = nil })
		n = cycles(d.output())
		reload(map[string]any{"reads": "rust"})
		d.waitLog("the refused reload and the cycle that it wakes", 20*time.Second, func(out string) bool {
			return strings.Contains(out, "binanceus_client.reads must be") && cycles(out) > n
		})
		if st := bnGetStatus(t, d.port); st.Client.Configured != "go" || st.Client.Generation != 1 {
			t.Fatalf("a refused reload changed the reader: %+v", st.Client)
		}

		const pause = 25 * time.Second
		var limited time.Time
		f.v.set(func() {
			f.v.fault = func(r bnRequest, w http.ResponseWriter) bool {
				if !r.fromGo() {
					return false
				}
				f.v.set(func() {
					if limited.IsZero() {
						limited = time.Now()
					}
				})
				w.Header().Set("Retry-After", strconv.Itoa(int(pause/time.Second)))
				w.WriteHeader(http.StatusTooManyRequests)
				return true
			}
		})
		d.waitLog("the limit reply", 60*time.Second, func(string) bool {
			f.v.mu.Lock()
			defer f.v.mu.Unlock()
			return !limited.IsZero()
		})
		f.v.set(func() { f.v.fault = nil })
		if st := bnGetStatus(t, d.port); st.Client.Budget.PausedUntil == "" || st.Prices["A/USDT"] != 0 {
			t.Fatalf("status during the pause: %+v %+v", st.Prices, st.Client)
		}
		reload(map[string]any{"reads": "python"})
		d.waitLog("a python price child", 60*time.Second, func(string) bool { n, _ := bnPriceLaunches(t, f.launches); return n > 0 })
		reload(map[string]any{"reads": "go"})
		d.waitLog("the third generation", 60*time.Second, func(string) bool { return bnGetStatus(t, d.port).Client.Generation == 3 })
		python, _ := bnPriceLaunches(t, f.launches)
		sent := tickers()
		d.waitLog("go prices after the pause", 90*time.Second, func(string) bool { return tickers() >= sent+4 })
		noPriceChild("go after the reload", python)
		for _, r := range f.v.goRequests() {
			if since := r.At.Sub(limited); since > 2*time.Second && since < pause {
				t.Fatalf("a request left %s after a %s pause began: %+v", since, pause, r)
			}
		}
		d.stop()
		if after := db(); after != before {
			t.Fatalf("the saved book changed\nbefore %s\nafter  %s", before, after)
		}
	})

	t.Run("skipped_cycles_wait_and_once_exits", func(t *testing.T) {
		t.Parallel()
		f := newBNDaemonFixture(t)
		f.write(map[string]any{"reads": "go"})
		f.v.set(func() { f.v.fault = bnStatus(http.StatusTeapot, "Retry-After", "3600") })
		skips := func(out string) int { return strings.Count(out, bnSkipLine) }

		start := time.Now()
		out, code := f.command("--config", f.cfgPath, "--once", "--status-port", strconv.Itoa(htfITFreePort(t)))
		if code != 1 || skips(out) != 1 || !strings.Contains(out, "the cycle was skipped because no price was available") || !strings.Contains(out, "[shutdown] State saved.") {
			t.Fatalf("--once with no price: exit %d after %s, %d skips\n%s", code, time.Since(start), skips(out), out)
		}
		if n := len(f.v.goRequests()); n != 1 {
			t.Fatalf("--once sent %d requests, want the one that was limited", n)
		}

		d := f.start()
		d.waitLog("the first skipped cycle", 120*time.Second, func(out string) bool { return skips(out) == 1 })
		first := time.Now()
		time.Sleep(6 * time.Second)
		if n := skips(d.output()); n != 1 {
			t.Fatalf("%d skipped cycles in the first 6 seconds of the wait", n)
		}
		if err := d.cmd.Process.Signal(syscall.SIGHUP); err != nil {
			t.Fatal(err)
		}
		d.waitLog("the cycle that a reload wakes", 15*time.Second, func(out string) bool { return skips(out) == 2 })
		woke := time.Now()
		d.waitLog("the cycle after the full wait", 60*time.Second, func(out string) bool { return skips(out) == 3 })
		if waited := time.Since(woke); waited < skippedCycleRetryDelay-2*time.Second || waited > skippedCycleRetryDelay+15*time.Second {
			t.Fatalf("a skipped cycle was tried again after %s, want about %s", waited, skippedCycleRetryDelay)
		}
		stopped := time.Now()
		d.stop()
		if took := time.Since(stopped); took > 20*time.Second {
			t.Fatalf("a stop during the wait took %s", took)
		}
		if n := skips(d.output()); n != 3 || len(f.v.goRequests()) != 2 {
			t.Fatalf("%d skipped cycles and %d requests in %s of a pause", n, len(f.v.goRequests()), time.Since(first))
		}
	})
}

func bnCaseReadCompare(t *testing.T) {
	t.Parallel()
	f := newBNDaemonFixture(t)
	f.write(map[string]any{"reads": "python"})
	compare := []string{"binanceus-read-compare", "--config", f.cfgPath}
	out, code := f.command(compare...)
	if code != 0 || !strings.Contains(out, "EQUAL     A/USDT python=100 go=100 python=100") || !strings.Contains(out, "EQUAL     B/USDT") ||
		!strings.Contains(out, "weight_limit=6000 limit_source=venue used_weight=22") || !strings.Contains(out, "equal=2 different=0 unstable=0 failed=0") {
		t.Fatalf("equal replies: exit %d\n%s", code, out)
	}
	if n, _ := bnPriceLaunches(t, f.launches); n != 2 {
		t.Fatalf("the comparison started %d check_price.py children, want 2", n)
	}
	out, code = f.command(append(slices.Clone(compare), "--symbols", "A/USDT,BTC")...)
	if code != 1 || !strings.Contains(out, "EQUAL     A/USDT") || !strings.Contains(out, "FAILED    BTC python=missing (binanceus does not have market symbol BTC) go=missing (Binance US lists no market BTC)") ||
		!strings.Contains(out, "equal=1 different=0 unstable=0 failed=1") {
		t.Fatalf("a symbol missing in each read: exit %d\n%s", code, out)
	}

	f.v.set(func() {
		f.v.fault = func(r bnRequest, w http.ResponseWriter) bool {
			if !r.fromGo() || r.Symbol != "AUSDT" {
				return false
			}
			fmt.Fprint(w, `{"symbol":"AUSDT","lastPrice":"101"}`)
			return true
		}
	})
	if out, code = f.command(compare...); code != 1 || !strings.Contains(out, "DIFFERENT A/USDT python=100 go=101") || !strings.Contains(out, "equal=1 different=1 unstable=0 failed=0") {
		t.Fatalf("an injected difference: exit %d\n%s", code, out)
	}
	step := 0
	f.v.set(func() {
		f.v.fault = func(r bnRequest, w http.ResponseWriter) bool {
			if r.Symbol != "AUSDT" {
				return false
			}
			f.v.set(func() { step++ })
			fmt.Fprintf(w, `{"symbol":"AUSDT","lastPrice":"%d"}`, 100+step)
			return true
		}
	})
	if out, code = f.command(compare...); code != 1 || !strings.Contains(out, "UNSTABLE  A/USDT python=101 go=102 python=103") {
		t.Fatalf("a moving price: exit %d\n%s", code, out)
	}
	f.v.set(func() {
		f.v.fault = func(_ bnRequest, w http.ResponseWriter) bool {
			w.WriteHeader(http.StatusInternalServerError)
			return true
		}
	})
	if out, code = f.command(compare...); code != 1 || !strings.Contains(out, "FAILED    A/USDT") || !strings.Contains(out, "failed=2") {
		t.Fatalf("no price at all: exit %d\n%s", code, out)
	}
	f.v.set(func() { f.v.fault = nil })
	bnCompareChecks(t)

	sent := len(f.v.goRequests())
	for _, tc := range []struct {
		client any
		code   int
		want   string
	}{
		{nil, 0, "binanceus_reads:     go"},
		{map[string]any{}, 0, "binanceus_reads:     go"},
		{map[string]any{"reads": "python"}, 0, "binanceus_reads:     python"},
		{map[string]any{"reads": "go"}, 0, "binanceus_reads:     go"},
		{map[string]any{"reads": "rust"}, 1, "binanceus_client.reads must be"},
		{map[string]any{"reads": ""}, 1, "binanceus_client.reads must be"},
		{map[string]any{"read": "go"}, 1, `binanceus_client: unknown field "read"`},
		{map[string]any{"reads": nil, "x": 1}, 1, `binanceus_client: unknown field "x"`},
		{"go", 1, "Config.binanceus_client"},
	} {
		f.write(tc.client)
		if out, code := f.command("inspect", "--config", f.cfgPath, "bn-a"); code != tc.code || !strings.Contains(out, tc.want) {
			t.Errorf("inspect with %v: exit %d, want %d and %q\n%s", tc.client, code, tc.code, tc.want, out)
		}
		if tc.code != 0 {
			if out, code := f.command("--config", f.cfgPath, "--once", "--status-port", strconv.Itoa(htfITFreePort(t))); code != 1 || !strings.Contains(out, tc.want) {
				t.Errorf("startup with %v: exit %d\n%s", tc.client, code, out)
			}
		}
	}
	f.env = append(f.env, binanceUSTestURLEnv+"=https://bn.invalid")
	for _, tc := range []struct {
		client any
		want   []string
	}{
		{nil, []string{"binanceus_reads:     python", "HTTPS_PROXY is set"}},
		{map[string]any{"reads": "go"}, []string{"binanceus_reads:     go"}},
	} {
		f.write(tc.client)
		out, code := f.command("inspect", "--config", f.cfgPath, "bn-a")
		for _, want := range tc.want {
			if code != 0 || !strings.Contains(out, want) {
				t.Errorf("inspect behind a proxy with %v: exit %d, want %q\n%s", tc.client, code, want, out)
			}
		}
	}
	if n := len(f.v.goRequests()); n != sent {
		t.Fatalf("inspect and refused starts sent %d venue requests", n-sent)
	}
}
