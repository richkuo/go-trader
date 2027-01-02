//go:build pyintegration

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const entryReviewPythonSite = hlReadsPythonSite + `
import socket
_refuse_review = os.environ.get("REVIEW_TEST_REFUSE", "")
if _refuse_review and os.path.exists(_refuse_review) and "--probe-only" in sys.orig_argv and any("llm_review.py" in a for a in sys.orig_argv):
    os.write(2, b"the fixture refuses the review probe\n")
    os._exit(3)
os.environ["YF_DISABLE_CURL_CFFI"] = "1"
_connect = socket.socket.connect
def _loopback_only(self, address, *args, **kwargs):
    if self.family in (socket.AF_INET, socket.AF_INET6) and address[0] not in ("127.0.0.1", "::1"):
        raise OSError("the review fixture refuses %r" % (address,))
    return _connect(self, address, *args, **kwargs)
socket.socket.connect = _loopback_only

_HOSTS = {"https://api.anthropic.com": "REVIEW_MODEL_URL", "https://api.hyperliquid-testnet.xyz": "REVIEW_TESTNET_URL", "https://www.okx.com": "REVIEW_OKX_URL"}
_HOSTS.update({"https://%s.yahoo.com" % h: "REVIEW_YAHOO_URL" for h in ("query1.finance", "query2.finance", "fc", "guce")})
_mainnet = requests.Session.request
def _review_request(self, method, url, *args, **kwargs):
    for host, name in _HOSTS.items():
        if url.startswith(host) and os.environ.get(name):
            url = os.environ[name] + url[len(host):]
    return _mainnet(self, method, url, *args, **kwargs)
requests.Session.request = _review_request
`

const (
	entryReviewText   = "the move looks steady"
	entryReviewJudged = `{"verdict":"mixed","rationale":"both sides have a point"}`
)

type entryReviewSend struct {
	Headers map[string]string
	Body    any
}

type entryReviewModel struct {
	t       testing.TB
	srv     *httptest.Server
	mu      sync.Mutex
	sends   map[string][]entryReviewSend
	moved   int
	replies map[string]func(w http.ResponseWriter, r *http.Request, judge bool, nth int)
}

var entryReviewStrategy = regexp.MustCompile(`^Strategy (\S+) just opened`)

func entryReviewEngineOf(r *http.Request) string {
	if strings.HasPrefix(r.UserAgent(), "python") {
		return supportJobEnginePython
	}
	return supportJobEngineGo
}

func newEntryReviewModel(t testing.TB) *entryReviewModel {
	m := &entryReviewModel{t: t, sends: map[string][]entryReviewSend{}, replies: map[string]func(http.ResponseWriter, *http.Request, bool, int){}}
	m.srv = httptest.NewServer(http.HandlerFunc(m.serve))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *entryReviewModel) url() string { return m.srv.URL + "/v1/messages" }

func (m *entryReviewModel) sent(engine, id string) []entryReviewSend {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.sends[engine+"/"+id])
}

func (m *entryReviewModel) serve(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	if r.URL.Path != "/v1/messages" {
		m.mu.Lock()
		m.moved++
		m.mu.Unlock()
		entryReviewReply(w, entryReviewText)
		return
	}
	decoded, err := decodeHLReply(raw)
	body, _ := decoded.(map[string]any)
	messages, _ := body["messages"].([]any)
	output, _ := body["output_config"].(map[string]any)
	var user string
	if len(messages) == 1 {
		user, _ = messages[0].(map[string]any)["content"].(string)
	}
	named := entryReviewStrategy.FindStringSubmatch(user)
	if err != nil || named == nil {
		m.t.Errorf("the model stub got an unknown request: %v %s", err, raw)
		w.WriteHeader(http.StatusTeapot)
		return
	}
	send := entryReviewSend{Headers: map[string]string{"method": r.Method}, Body: decoded}
	for _, name := range []string{"Content-Type", "X-Api-Key", "Anthropic-Version"} {
		send.Headers[name] = strings.Join(r.Header.Values(name), "|")
	}
	key := entryReviewEngineOf(r) + "/" + named[1]
	m.mu.Lock()
	m.sends[key] = append(m.sends[key], send)
	nth, reply := len(m.sends[key]), m.replies[named[1]]
	m.mu.Unlock()
	judge := output["format"] != nil
	switch {
	case reply != nil:
		reply(w, r, judge, nth)
	case judge:
		entryReviewReply(w, entryReviewJudged)
	default:
		entryReviewReply(w, fmt.Sprintf("%s in note %d", entryReviewText, nth))
	}
}

func entryReviewBody(stop string, usage any, text string) map[string]any {
	return map[string]any{"type": "message", "model": "stub", "stop_reason": stop, "usage": usage, "content": []any{map[string]any{"type": "text", "text": text}}}
}

var entryReviewUsage = map[string]any{"input_tokens": 100, "output_tokens": 10}

func entryReviewReply(w http.ResponseWriter, text string) {
	_ = json.NewEncoder(w).Encode(entryReviewBody("end_turn", entryReviewUsage, text))
}

type entryReviewVenue struct {
	srv     *httptest.Server
	mu      sync.Mutex
	hits    map[string]int
	coins   []string
	candles map[string][]map[string]any
	funding map[string]string
	history map[string]string
	metaBad bool
	limited bool
	next    http.Handler
}

func newEntryReviewVenue(t testing.TB) *entryReviewVenue {
	v := &entryReviewVenue{hits: map[string]int{}, candles: map[string][]map[string]any{}, funding: map[string]string{}, history: map[string]string{}}
	v.srv = httptest.NewServer(http.HandlerFunc(v.serve))
	t.Cleanup(v.srv.Close)
	return v
}

func (v *entryReviewVenue) total(engine string) int {
	v.mu.Lock()
	defer v.mu.Unlock()
	n := 0
	for key, hits := range v.hits {
		if strings.HasPrefix(key, engine+"/") {
			n += hits
		}
	}
	return n
}

func entryReviewCandles(coin string, bars, ageBars int) []map[string]any {
	const hour = int64(3_600_000)
	rows := []map[string]any{}
	last := time.Now().UnixMilli()/hour*hour - int64(ageBars)*hour
	for i := range bars {
		open := last - int64(bars-1-i)*hour
		px := 50 + float64(i%37)*0.37
		rows = append(rows, map[string]any{"t": open, "T": open + hour - 1, "s": coin, "i": "1h", "o": fmt.Sprint(px), "c": fmt.Sprint(px + 0.1), "h": fmt.Sprint(px + 1.3), "l": fmt.Sprint(px - 0.9), "v": "12.5", "n": 7})
	}
	return rows
}

func (v *entryReviewVenue) serve(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Type string `json:"type"`
		Coin string `json:"coin"`
		Req  struct {
			Coin      string `json:"coin"`
			StartTime int64  `json:"startTime"`
		} `json:"req"`
	}
	raw, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(raw, &req)
	v.mu.Lock()
	defer v.mu.Unlock()
	v.hits[entryReviewEngineOf(r)+"/"+req.Type+"/"+req.Coin+req.Req.Coin]++
	if v.limited {
		w.WriteHeader(http.StatusTooManyRequests)
		return
	}
	universe, contexts := []any{}, []any{}
	for _, coin := range v.coins {
		universe = append(universe, map[string]any{"name": coin, "szDecimals": 2, "maxLeverage": 50})
		if raw, ok := v.funding[coin]; ok {
			contexts = append(contexts, json.RawMessage(raw))
		}
	}
	var out any
	switch req.Type {
	case "meta":
		out = map[string]any{"universe": universe, "marginTables": []any{}}
	case "spotMeta":
		out = map[string]any{"universe": []any{}, "tokens": []any{}}
	case "metaAndAssetCtxs":
		if v.metaBad {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		out = []any{map[string]any{"universe": universe}, contexts}
	case "candleSnapshot":
		out = slices.DeleteFunc(append([]map[string]any{}, v.candles[req.Req.Coin]...), func(row map[string]any) bool { return row["t"].(int64) < req.Req.StartTime })
	case "fundingHistory":
		raw := v.history[req.Coin]
		if raw == "" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		out = json.RawMessage(raw)
	default:
		if v.next == nil {
			w.WriteHeader(http.StatusTeapot)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(raw))
		v.next.ServeHTTP(w, r)
		return
	}
	_ = json.NewEncoder(w).Encode(out)
}

type entryReviewCase struct {
	id, platform, kind, symbol, timeframe string
	rounds, bars, ageBars                 int
	price, leverage, atr                  float64
	regime                                string
	indicators                            map[string]interface{}
	funding, history                      string
	wantFunding                           string
	wantNoCandles                         bool
	reply                                 func(w http.ResponseWriter, r *http.Request, judge bool, nth int)
	timeoutS                              int
}

type entryReviewRig struct {
	t       *testing.T
	model   *entryReviewModel
	logs    *tfaLockedLog
	workers []*llmEntryAnalysisWorker
	next    int
	mu      sync.Mutex
	digests map[string]string
}

func newEntryReviewRig(t *testing.T, logs *tfaLockedLog, mainnet, testnet *entryReviewVenue, yahoo *rhYahooServer, okx string) *entryReviewRig {
	t.Helper()
	rig := &entryReviewRig{t: t, model: newEntryReviewModel(t), logs: logs, digests: map[string]string{}}
	site := t.TempDir()
	if err := os.WriteFile(filepath.Join(site, "sitecustomize.py"), []byte(entryReviewPythonSite), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{"PYTHONPATH": site, "HL_READS_TEST_URL": mainnet.srv.URL, "REVIEW_TESTNET_URL": testnet.srv.URL, "REVIEW_MODEL_URL": rig.model.srv.URL,
		"REVIEW_YAHOO_URL": yahoo.srv.URL + "/live", "REVIEW_OKX_URL": okx, "OKX_API_KEY": "", "HYPERLIQUID_TESTNET": "", anthropicTestURLEnv: rig.model.url(), "HOME": t.TempDir()} {
		t.Setenv(name, value)
	}
	useHLReads(t, hlReadsGo, mainnet.srv.URL, testnet.srv.URL)
	previousYahoo, previousQueue, previousCalls := yahooVenue, llmEntryAnalysisEnqueue, modelCallsState.Load()
	yahooVenue = newYahooClient(yahoo.srv.URL + "/live")
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		yahooVenue, llmEntryAnalysisEnqueue = previousYahoo, previousQueue
		modelCallsState.Store(previousCalls)
	})
	for range 4 {
		w := newLLMEntryAnalysisWorker(runEntryAnalysis, nil, func(job llmEntryAnalysisJob, res *LLMEntryAnalysisResult) {
			rig.mu.Lock()
			defer rig.mu.Unlock()
			rig.digests[job.Engine+"/"+job.StrategyID] = formatLLMEntryAnalysisDigest(job, res, true)
		})
		rig.workers = append(rig.workers, w)
		go w.run(ctx)
	}
	llmEntryAnalysisEnqueue = func(job llmEntryAnalysisJob) bool {
		rig.next++
		return rig.workers[rig.next%len(rig.workers)].Enqueue(job)
	}
	return rig
}

func (rig *entryReviewRig) start(engine string, c entryReviewCase) {
	rig.t.Helper()
	sc := StrategyConfig{ID: c.id, Type: c.kind, Platform: c.platform, Args: []string{"hold", c.symbol, c.timeframe, "--mode=paper"},
		LLMEntryAnalysis: &LLMEntryAnalysisConfig{Enabled: true, Model: "stub-model", MaxDebateRounds: &c.rounds, TimeoutS: c.timeoutS}}
	publishModelCallsSelection(&Config{SupportJobs: &SupportJobsConfig{ModelCalls: engine}, HyperliquidClient: &HyperliquidClientConfig{Reads: hlReadsGo}, Strategies: []StrategyConfig{sc}})
	pos := &Position{Symbol: c.symbol, TradePositionID: "pos-" + c.id, Side: "long", Quantity: 2, AvgCost: c.price, Leverage: c.leverage, EntryATR: c.atr, Regime: c.regime}
	queueLLMEntryAnalysisIfOpened(sc, &StrategyState{ID: c.id, Positions: map[string]*Position{c.symbol: pos}}, c.symbol, 1, &Trade{}, c.indicators)
}

func (rig *entryReviewRig) outcome(engine string, c entryReviewCase) string {
	rig.t.Helper()
	prefix, suffix := fmt.Sprintf("[llm-analysis] %s %s: ", c.id, c.symbol), "; engine="+engine
	for deadline := time.Now().Add(150 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		var found []string
		for _, line := range strings.Split(rig.logs.String(), "\n") {
			if at := strings.Index(line, prefix); at >= 0 && strings.HasSuffix(line, suffix) {
				found = append(found, strings.TrimSuffix(line[at+len(prefix):], suffix))
			}
		}
		if len(found) == 1 {
			return found[0]
		}
		if len(found) > 1 {
			rig.t.Fatalf("%s on %s logged %d outcomes: %q", c.id, engine, len(found), found)
		}
	}
	rig.t.Fatalf("%s on %s logged no outcome:\n%s", c.id, engine, rig.logs.String())
	return ""
}

func (rig *entryReviewRig) run(cases []entryReviewCase) map[string]string {
	rig.t.Helper()
	out := map[string]string{}
	for _, c := range cases {
		if c.reply != nil {
			rig.model.mu.Lock()
			rig.model.replies[c.id] = c.reply
			rig.model.mu.Unlock()
		}
		rig.start(supportJobEnginePython, c)
	}
	for _, c := range cases {
		hlReadBudgetState.Store(newHLReadBudget(nil))
		rig.start(supportJobEngineGo, c)
		out["go/"+c.id] = rig.outcome(supportJobEngineGo, c)
	}
	for _, c := range cases {
		out["python/"+c.id] = rig.outcome(supportJobEnginePython, c)
	}
	return out
}

func (rig *entryReviewRig) sameRequests(c entryReviewCase) int {
	t := rig.t
	t.Helper()
	python, engine := rig.model.sent(supportJobEnginePython, c.id), rig.model.sent(supportJobEngineGo, c.id)
	if len(python) != len(engine) {
		t.Errorf("%s: Python sent %d requests, Go %d", c.id, len(python), len(engine))
		return 0
	}
	for i := range python {
		if !reflect.DeepEqual(python[i], engine[i]) {
			a, _ := json.Marshal(python[i])
			b, _ := json.Marshal(engine[i])
			t.Errorf("%s request %d differs\nPython %s\nGo     %s", c.id, i+1, a, b)
		}
	}
	return len(python)
}

func entryReviewUserText(send entryReviewSend) string {
	return send.Body.(map[string]any)["messages"].([]any)[0].(map[string]any)["content"].(string)
}

func entryReviewEnginesAgree(t *testing.T, logs *tfaLockedLog, yahoo *rhYahooServer) {
	mainnet, testnet := newEntryReviewVenue(t), newEntryReviewVenue(t)
	hours := rhYahooBuyRows("", yahooIntervalHour)
	var yahooLimited atomic.Bool
	yahoo.scene("live", rhYahooScene{fault: func(w http.ResponseWriter, r *http.Request) bool {
		if yahooLimited.Load() {
			w.WriteHeader(http.StatusTooManyRequests)
			return true
		}
		ticker := strings.TrimPrefix(r.URL.Path, "/live"+yahooChartPath)
		doc := rhYahooDocument(t, rhYahooFixtureBody(ticker, r.URL.Query().Get("interval"), hours))
		zone := "UTC"
		if ticker == "SPY" {
			zone = robinhoodStockZone
		}
		doc.meta["exchangeTimezoneName"], doc.meta["timezone"], doc.meta["gmtoffset"] = zone, zone, 0
		for _, period := range doc.meta["tradingPeriods"].([]any) {
			maps.Copy(period.([]any)[0].(map[string]any), map[string]any{"timezone": zone, "gmtoffset": 0})
		}
		w.Write(doc.body(t))
		return true
	}})
	okx := entryReviewOKX(t)
	rig := newEntryReviewRig(t, logs, mainnet, testnet, yahoo, okx.URL)

	at := time.Now().Add(-time.Hour).UnixMilli()
	row := func(rate string, hoursAgo int64) string {
		return fmt.Sprintf(`{"coin":"X","fundingRate":%s,"premium":"0","time":%d}`, rate, at-hoursAgo*3_600_000)
	}
	rows := func(all ...string) string { return "[" + strings.Join(all, ",") + "]" }
	long := strings.Repeat("word\x1cnext ", 40)
	nested := map[string]interface{}{"rsi": 55.5, "whole": 3.0, "minus_zero": math.Copysign(0, -1), "small": 1.5e-7, "large": 1e22, "text": "é\u2028\"<&>", "none": nil,
		"deep": map[string]interface{}{"z": []interface{}{1.0, true, 0.1}, "a": map[string]interface{}{}}}
	hl := func(c entryReviewCase) entryReviewCase {
		c.platform, c.kind, c.timeframe = markVenueHyperliquid, "perps", "1h"
		if c.price == 0 {
			c.price = 61234.5
		}
		return c
	}
	cases := []entryReviewCase{
		hl(entryReviewCase{id: "one-round", symbol: "AA", rounds: 1, bars: 160, leverage: 2.5, atr: 12.345, regime: "tendência ↑", indicators: nested,
			funding: `{"funding":"0.0000125"}`, history: rows(row(`"0.1"`, 3), row(`"0.2"`, 2), row(`"0.3"`, 1), row(`0.1`, 0)), wantFunding: `{"current_rate": 1.25e-05, "avg_rate_3d": 0.175, "samples_3d": 4}`}),
		hl(entryReviewCase{id: "no-round", symbol: "AB", bars: 51, price: 0.00001234, funding: `{"funding":"0.0"}`, history: rows(row(`"0.0"`, 1)), wantFunding: `{"current_rate": 0.0, "avg_rate_3d": 0.0, "samples_3d": 1}`}),
		hl(entryReviewCase{id: "three-rounds", symbol: "AC", rounds: 3, bars: 50, price: 100, leverage: 1000000, indicators: map[string]interface{}{"n": 100.0}, funding: `{"funding":-0.0000125}`, history: rows(),
			wantFunding: `{"current_rate": -1.25e-05}`, reply: func(w http.ResponseWriter, _ *http.Request, judge bool, nth int) {
				if judge {
					raw, _ := json.Marshal(map[string]string{"verdict": "bearish", "rationale": long + "end"})
					entryReviewReply(w, string(raw))
					return
				}
				entryReviewReply(w, fmt.Sprintf("\x1f %d %s", nth, long))
			}}),
		hl(entryReviewCase{id: "four-bars", symbol: "AD", bars: 4, funding: `{"markPx":"1"}`, history: rows(row(`"0.1"`, 1)), wantNoCandles: true}),
		hl(entryReviewCase{id: "five-bars", symbol: "AE", bars: 5, atr: 2, funding: `{"funding":null}`, history: rows(row(`"0.1"`, 1))}),
		hl(entryReviewCase{id: "not-finite", symbol: "AF", bars: 21, funding: `{"funding":"NaN"}`, history: rows(row(`"0.1"`, 1))}),
		hl(entryReviewCase{id: "underscore", symbol: "AG", bars: 20, funding: `{"funding":"1_0"}`, history: rows(row(`"0.1"`, 1))}),
		hl(entryReviewCase{id: "stale-bars", symbol: "AH", bars: 120, ageBars: 3, funding: `{"funding":"1e-4"}`, history: rows(row(`"0.1"`, 1), row(`null`, 0)), wantFunding: `{"current_rate": 0.0001}`, wantNoCandles: true}),
		hl(entryReviewCase{id: "no-history", symbol: "AI", bars: 120, funding: `{"funding":"0.0001"}`, wantFunding: `{"current_rate": 0.0001}`}),
		hl(entryReviewCase{id: "no-coin", symbol: "ZZ", wantNoCandles: true}),
		hl(entryReviewCase{id: "no-context", symbol: "AZ", bars: 120, history: rows(row(`"0.1"`, 1))}),
		{id: "binanceus", platform: markVenueBinanceUS, kind: "spot", symbol: "BTC/USDT", timeframe: "1h", price: 100, wantNoCandles: true},
		{id: "rh-crypto", platform: markVenueRobinhood, kind: "spot", symbol: "BTC", timeframe: "1h", price: 100.5},
		{id: "rh-stock-hour", platform: markVenueRobinhood, kind: "options", symbol: "SPY", timeframe: "1h", price: 2.5},
	}
	for _, c := range cases {
		if c.platform != markVenueHyperliquid || c.id == "no-coin" {
			continue
		}
		mainnet.coins = append(mainnet.coins, c.symbol)
		mainnet.candles[c.symbol], mainnet.history[c.symbol] = entryReviewCandles(c.symbol, c.bars, c.ageBars), c.history
		if c.funding != "" {
			mainnet.funding[c.symbol] = c.funding
		}
	}
	compared := 0
	check := func(cases []entryReviewCase, outcomes map[string]string) {
		t.Helper()
		for _, c := range cases {
			compared += rig.sameRequests(c)
			sent := rig.model.sent(supportJobEngineGo, c.id)
			want := 2 + 2*c.rounds
			if c.wantFunding != "" {
				want++
			}
			usage := fmt.Sprintf("usage calls=%d input_tokens=%d output_tokens=%d", want, want*100, want*10)
			for _, engine := range []string{"python", "go"} {
				if got := outcomes[engine+"/"+c.id]; len(sent) != want || !strings.HasPrefix(got, "verdict ") || !strings.HasSuffix(got, usage) {
					t.Errorf("%s on %s: %d requests, outcome %q, want %d and %s", c.id, engine, len(sent), got, want, usage)
				}
			}
			if len(sent) != want {
				continue
			}
			if got := strings.Contains(entryReviewUserText(sent[0]), `"ohlcv_summary": null}`); got != c.wantNoCandles {
				t.Errorf("%s: absent candle statistics = %v, want %v: %s", c.id, got, c.wantNoCandles, entryReviewUserText(sent[0]))
			}
			if c.wantFunding != "" && !strings.Contains(entryReviewUserText(sent[1]), "\n"+c.wantFunding+"\n") {
				t.Errorf("%s: funding data lacks %s: %s", c.id, c.wantFunding, entryReviewUserText(sent[1]))
			}
			rig.mu.Lock()
			python, engine := rig.digests["python/"+c.id], rig.digests["go/"+c.id]
			rig.mu.Unlock()
			if python == "" || python != engine {
				t.Errorf("%s digests differ\nPython %q\nGo     %q", c.id, python, engine)
			}
		}
	}
	check(cases, rig.run(cases))
	if n := testnet.total("go") + testnet.total("python"); n != 0 {
		t.Errorf("mainnet reviews sent %d testnet requests", n)
	}

	t.Setenv("HYPERLIQUID_TESTNET", "1")
	testnet.coins, testnet.candles["TN"], testnet.funding["TN"], testnet.history["TN"] = []string{"TN"}, entryReviewCandles("TN", 120, 0), `{"funding":"0.0003"}`, rows(row(`"0.0005"`, 1))
	before := mainnet.total("go") + mainnet.total("python")
	onTestnet := []entryReviewCase{hl(entryReviewCase{id: "testnet", symbol: "TN", wantFunding: `{"current_rate": 0.0003, "avg_rate_3d": 0.0005, "samples_3d": 1}`})}
	check(onTestnet, rig.run(onTestnet))
	testnet.mu.Lock()
	testnet.metaBad = true
	testnet.mu.Unlock()
	failed := []entryReviewCase{hl(entryReviewCase{id: "failed-read", symbol: "TN"})}
	check(failed, rig.run(failed))
	if n := mainnet.total("go") + mainnet.total("python"); n != before || testnet.total("go") == 0 || testnet.total("python") == 0 {
		t.Errorf("testnet reviews: %d mainnet requests, want %d; testnet %v", n, before, testnet.hits)
	}
	t.Setenv("HYPERLIQUID_TESTNET", "")

	for id, want := range map[string]string{"okx-missing": "", "okx-zero": `{"current_rate": 0.0, "avg_rate_3d": 0.0002, "samples_3d": 1}`} {
		c := entryReviewCase{id: id, platform: "okx", kind: "perps", symbol: map[string]string{"okx-missing": "ETH", "okx-zero": "BTC"}[id], timeframe: "1h", price: 100}
		rig.start(supportJobEngineGo, c)
		outcome, sent := rig.outcome(supportJobEnginePython, c), rig.model.sent(supportJobEnginePython, id)
		if want == "" && len(sent) != 2 || want != "" && (len(sent) != 3 || !strings.Contains(entryReviewUserText(sent[1]), "\n"+want+"\n")) {
			t.Errorf("%s: %q after %d requests %+v", id, outcome, len(sent), sent)
		}
	}
	paused := []struct {
		id    string
		count func() int
		limit func(on bool)
	}{
		{"hl-paused", func() int { return mainnet.total("go") }, func(on bool) {
			mainnet.mu.Lock()
			defer mainnet.mu.Unlock()
			mainnet.limited = on
		}},
		{"rh-paused", func() int { return yahoo.seen(func(h rhYahooHit) bool { return h.Go }) }, func(on bool) { yahooLimited.Store(on) }},
	}
	hlReadBudgetState.Store(newHLReadBudget(nil))
	for _, p := range paused {
		first := hl(entryReviewCase{id: p.id + "-first", symbol: "AA"})
		if p.id == "rh-paused" {
			first.platform, first.kind, first.symbol = markVenueRobinhood, "spot", "BTC"
		}
		second := first
		second.id = p.id + "-second"
		p.limit(true)
		rig.start(supportJobEngineGo, first)
		held := rig.outcome(supportJobEngineGo, first)
		p.limit(false)
		before := p.count()
		rig.start(supportJobEngineGo, second)
		after := rig.outcome(supportJobEngineGo, second)
		if p.count() != before {
			t.Errorf("%s: a review read the paused host %d times", p.id, p.count()-before)
		}
		for _, c := range []entryReviewCase{first, second} {
			sent := rig.model.sent(supportJobEngineGo, c.id)
			if len(sent) != 2 || !strings.Contains(entryReviewUserText(sent[0]), `"ohlcv_summary": null}`) || !strings.HasPrefix(held, "verdict mixed") || !strings.HasPrefix(after, "verdict mixed") {
				t.Errorf("%s: %q, %q and %d requests, want a finished review without market data", c.id, held, after, len(sent))
			}
		}
	}
	t.Logf("compared %d ordered requests of %d reviews on both engines", compared, len(cases)+2)
	entryReviewFailuresAgree(t, rig)
}

func entryReviewOKX(t testing.TB) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, inst := []any{}, r.URL.Query().Get("instId")
		stamp := fmt.Sprint(time.Now().Add(-time.Hour).UnixMilli())
		switch r.URL.Path {
		case "/api/v5/public/instruments":
			if r.URL.Query().Get("instType") == "SWAP" {
				for _, coin := range []string{"BTC", "ETH"} {
					data = append(data, map[string]any{"instType": "SWAP", "instId": coin + "-USDT-SWAP", "uly": coin + "-USDT", "instFamily": coin + "-USDT", "settleCcy": "USDT", "ctVal": "0.01", "ctMult": "1", "ctValCcy": coin,
						"ctType": "linear", "tickSz": "0.1", "lotSz": "0.01", "minSz": "0.01", "state": "live", "lever": "100", "listTime": "1611916828000"})
				}
			}
		case "/api/v5/public/funding-rate":
			rate := map[string]any{"instType": "SWAP", "instId": inst, "fundingTime": stamp, "nextFundingTime": stamp}
			if inst == "BTC-USDT-SWAP" {
				rate["fundingRate"] = "0"
			}
			data = append(data, rate)
		case "/api/v5/public/funding-rate-history":
			data = append(data, map[string]any{"instType": "SWAP", "instId": inst, "fundingRate": "0.0002", "realizedRate": "0.0002", "fundingTime": stamp})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": "0", "msg": "", "data": data})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func entryReviewFailuresAgree(t *testing.T, rig *entryReviewRig) {
	status := func(code int, message string) func(http.ResponseWriter, *http.Request, bool, int) {
		return func(w http.ResponseWriter, r *http.Request, _ bool, _ int) {
			w.Header().Set("Location", rig.model.srv.URL+"/moved")
			w.WriteHeader(code)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": strings.ReplaceAll(message, "KEY", r.Header.Get("x-api-key"))}})
		}
	}
	body := func(change func(reply map[string]any, key string)) func(http.ResponseWriter, *http.Request, bool, int) {
		return func(w http.ResponseWriter, r *http.Request, _ bool, _ int) {
			reply := entryReviewBody("end_turn", entryReviewUsage, entryReviewText)
			change(reply, r.Header.Get("x-api-key"))
			_ = json.NewEncoder(w).Encode(reply)
		}
	}
	raw := func(write func(w http.ResponseWriter)) func(http.ResponseWriter, *http.Request, bool, int) {
		return func(w http.ResponseWriter, _ *http.Request, _ bool, _ int) { write(w) }
	}
	judged := func(text func(key string) string) func(http.ResponseWriter, *http.Request, bool, int) {
		return func(w http.ResponseWriter, r *http.Request, judge bool, _ int) {
			if judge {
				entryReviewReply(w, text(r.Header.Get("x-api-key")))
				return
			}
			entryReviewReply(w, entryReviewText)
		}
	}
	escaped := func(key string) string {
		var out strings.Builder
		for _, c := range key {
			fmt.Fprintf(&out, `\u%04x`, c)
		}
		return `{"verdict":"mixed","rationale":"` + out.String() + `"}`
	}
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	type failure struct {
		id, want    string
		sends, paid int
		reply       func(http.ResponseWriter, *http.Request, bool, int)
	}
	failures := []failure{
		{"unauthorized", "API HTTP 401: invalid x-api-key [redacted]", 1, 0, status(401, "invalid x-api-key KEY")},
		{"rate-limited", "API HTTP 429: slow down", 1, 0, status(429, "slow down")},
		{"server-error", "API HTTP 500: broken", 1, 0, status(500, "broken")},
		{"overloaded", "API HTTP 529: busy", 1, 0, status(529, "busy")},
		{"redirect", "API HTTP 307: moved", 1, 0, status(307, "moved")},
		{"found", "API HTTP 302: moved", 1, 0, status(302, "moved")},
		{"disconnect", "", 1, 0, raw(func(w http.ResponseWriter) {
			if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
				conn.Close()
			}
		})},
		{"refusal", "model refused (category: cyber)", 1, 1, body(func(r map[string]any, _ string) {
			r["stop_reason"], r["stop_details"] = "refusal", map[string]any{"category": "cyber"}
		})},
		{"cut-off", "reply cut off at max_tokens=16000", 1, 1, body(func(r map[string]any, _ string) { r["stop_reason"] = "max_tokens" })},
		{"other-stop", "unexpected stop_reason", 1, 1, body(func(r map[string]any, _ string) { r["stop_reason"] = "pause_turn" })},
		{"blank", "empty completion", 1, 1, body(func(r map[string]any, _ string) {
			r["content"] = []any{map[string]any{"type": "text", "text": " \x1c\n"}}
		})},
		{"key-text", "the model reply contains the API key", 1, 1, body(func(r map[string]any, key string) {
			r["content"] = []any{map[string]any{"type": "text", "text": "the key is " + key}}
		})},
		{"oversized", "API reply is larger than 4194304 bytes", 1, 0, body(func(r map[string]any, _ string) { r["padding"] = strings.Repeat("x", 4<<20) })},
		{"malformed", "", 1, 0, raw(func(w http.ResponseWriter) { fmt.Fprint(w, `{"stop_reason":`) })},
		{"not-object", "API response is not a JSON object", 1, 0, raw(func(w http.ResponseWriter) { fmt.Fprint(w, `[]`) })},
		{"judge-prose", "judge output is not valid JSON", 2, 2, judged(func(string) string { return "bullish" })},
		{"judge-extra", "judge output does not match the verdict schema", 2, 2, judged(func(string) string { return `{"verdict":"mixed","Rationale":"x"}` })},
		{"judge-verdict", "is not one of bullish, bearish, mixed", 2, 2, judged(func(string) string { return `{"verdict":"Bullish","rationale":"x"}` })},
		{"judge-blank", "judge rationale is empty", 2, 2, judged(func(string) string { return `{"verdict":"mixed","rationale":" \u001c"}` })},
		{"judge-key", "the model reply contains the API key", 2, 2, judged(escaped)},
	}
	lookup, cases := map[string]failure{}, []entryReviewCase{}
	for _, f := range failures {
		lookup[f.id] = f
		cases = append(cases, entryReviewCase{id: f.id, platform: markVenueBinanceUS, kind: "spot", symbol: "BTC/USDT", timeframe: "1h", price: 100, reply: f.reply})
	}
	checkFailures := func(cases []entryReviewCase, outcomes map[string]string) {
		t.Helper()
		for _, c := range cases {
			f := lookup[c.id]
			usage := fmt.Sprintf("; usage calls=%d input_tokens=%d output_tokens=%d", f.paid, f.paid*100, f.paid*10)
			for _, engine := range []string{"python", "go"} {
				got, sends := outcomes[engine+"/"+c.id], len(rig.model.sent(engine, c.id))
				if sends != f.sends || !strings.HasPrefix(got, "analysis failed: ") || !strings.Contains(got, f.want) || !strings.HasSuffix(got, usage) {
					t.Errorf("%s on %s: %d sends, outcome %q; want %d, %q and %q", c.id, engine, sends, got, f.sends, f.want, usage)
				}
				rig.mu.Lock()
				if digest := rig.digests[engine+"/"+c.id]; digest != "" {
					t.Errorf("%s on %s sent the digest %q", c.id, engine, digest)
				}
				rig.mu.Unlock()
			}
			rig.sameRequests(c)
		}
	}
	checkFailures(cases, rig.run(cases))
	if rig.model.moved != 0 {
		t.Errorf("a redirect target got %d requests", rig.model.moved)
	}

	oddUsage := entryReviewCase{id: "odd-usage", platform: markVenueBinanceUS, kind: "spot", symbol: "BTC/USDT", timeframe: "1h", price: 100,
		reply: func(w http.ResponseWriter, _ *http.Request, judge bool, _ int) {
			text, usage := entryReviewText, any("none")
			if judge {
				text, usage = entryReviewJudged, map[string]any{"input_tokens": -5, "output_tokens": 7, "other": true}
			}
			_ = json.NewEncoder(w).Encode(entryReviewBody("end_turn", usage, text))
		}}
	held := entryReviewCase{id: "held", platform: markVenueBinanceUS, kind: "spot", symbol: "BTC/USDT", timeframe: "1h", price: 100, timeoutS: 12,
		reply: func(w http.ResponseWriter, r *http.Request, judge bool, _ int) {
			if judge {
				select {
				case <-release:
				case <-r.Context().Done():
				}
				return
			}
			entryReviewReply(w, entryReviewText)
		}}
	for id, outcomes := range rig.run([]entryReviewCase{oddUsage, held}) {
		engine, name, _ := strings.Cut(id, "/")
		want := "verdict mixed; usage calls=2 input_tokens=0 output_tokens=7"
		if name == "held" {
			want = "; usage calls=1 input_tokens=100 output_tokens=10"
		}
		if sends := len(rig.model.sent(engine, name)); sends != 2 || !strings.HasSuffix(outcomes, want) {
			t.Errorf("%s: %d sends, outcome %q, want %q", id, sends, outcomes, want)
		}
	}

	t.Setenv(anthropicTestEntryLimitEnv, "500")
	limited := held
	limited.id, limited.timeoutS = "limited", 60
	rig.model.replies["limited"] = held.reply
	started := time.Now()
	rig.start(supportJobEngineGo, limited)
	if got := rig.outcome(supportJobEngineGo, limited); !strings.Contains(got, "deadline exceeded") || !strings.HasSuffix(got, "; usage calls=1 input_tokens=100 output_tokens=10") || time.Since(started) > 30*time.Second {
		t.Errorf("a held Go review passed the limit of one call after %s: %q", time.Since(started), got)
	}
	t.Setenv(anthropicTestEntryLimitEnv, "")

	for id, key := range map[string]string{"no-key": "", "bad-key": tfaAPISecret + "\n"} {
		t.Setenv(llmEntryAnalysisAPIKeyEnv, key)
		lookup[id] = failure{id: id, want: map[string]string{"no-key": "ANTHROPIC_API_KEY is not set", "bad-key": "holds a character that a request header cannot carry; nothing was sent"}[id]}
		c := []entryReviewCase{{id: id, platform: markVenueBinanceUS, kind: "spot", symbol: "BTC/USDT", timeframe: "1h", price: 100}}
		checkFailures(c, rig.run(c))
	}
	t.Setenv(llmEntryAnalysisAPIKeyEnv, tfaAPISecret)
	t.Setenv(anthropicTestURLEnv, "http://192.0.2.1:80/v1/messages")
	outside := entryReviewCase{id: "outside", platform: markVenueBinanceUS, kind: "spot", symbol: "BTC/USDT", timeframe: "1h", price: 100}
	rig.start(supportJobEngineGo, outside)
	if got := rig.outcome(supportJobEngineGo, outside); !strings.Contains(got, "must be an http URL with a loopback IP address and a port; nothing was sent") {
		t.Errorf("a remote test address: %q", got)
	}

	rig.mu.Lock()
	digests := strings.Join(slices.Collect(maps.Values(rig.digests)), "\n")
	rig.mu.Unlock()
	for name, text := range map[string]string{"log": rig.logs.String(), "digests": digests} {
		if strings.Contains(text, tfaAPISecret) || strings.Contains(text, tfaAPISecret[12:]) {
			t.Errorf("the %s holds the API key", name)
		}
	}
	t.Logf("%d failures sent one request for each stage on both engines", len(failures)+1)
}
