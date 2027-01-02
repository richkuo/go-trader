//go:build pyintegration

package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

const entryReviewDaemonKey = "sk-ant-daemon-fixture-3b1d7c55e2"

type entryReviewDaemon struct {
	*bnDaemonFixture
	*mrpDaemon
	t      *testing.T
	model  *entryReviewModel
	refuse string
	faults string
	sentMu sync.Mutex
	sent   []string
}

func newEntryReviewDaemon(t *testing.T, f *bnDaemonFixture) *entryReviewDaemon {
	t.Helper()
	d := &entryReviewDaemon{bnDaemonFixture: f, t: t, model: newEntryReviewModel(t), refuse: filepath.Join(t.TempDir(), "refuse"), faults: t.TempDir()}
	telegram := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Text string `json:"text"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if strings.HasSuffix(r.URL.Path, "/sendMessage") {
			d.sentMu.Lock()
			d.sent = append(d.sent, body.Text)
			d.sentMu.Unlock()
		}
		fmt.Fprint(w, `{"ok":true,"result":[]}`)
	}))
	t.Cleanup(telegram.Close)
	site := t.TempDir()
	for name, text := range map[string]string{"sitecustomize.py": bnPythonSite + "import review_site\n", "review_site.py": entryReviewPythonSite} {
		if err := os.WriteFile(filepath.Join(site, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	f.env = append(f.env, "PYTHONPATH="+site, "HL_READS_TEST_URL=http://127.0.0.1:9", "REVIEW_MODEL_URL="+d.model.srv.URL, "REVIEW_TEST_REFUSE="+d.refuse, anthropicTestURLEnv+"="+d.model.url(),
		llmEntryAnalysisAPIKeyEnv+"="+entryReviewDaemonKey, telegramTestURLEnv+"="+telegram.URL+"/bot", entryReviewTestFaultEnv+"="+d.faults, "TELEGRAM_BOT_TOKEN=fixture-bot", "HYPERLIQUID_TESTNET=")
	return d
}

func entryReviewed(sc map[string]any) map[string]any {
	sc["llm_entry_analysis"] = map[string]any{"enabled": true, "max_debate_rounds": 0, "notify_channel": true}
	return sc
}

func (d *entryReviewDaemon) configure(calls string) {
	d.editConfig(func(doc map[string]any) {
		doc["support_jobs"] = map[string]any{"model_calls": calls}
		doc["portfolio_risk"] = map[string]any{"max_drawdown_pct": 90}
		doc["telegram"] = map[string]any{"enabled": true, "channels": map[string]any{"binanceus-paper": "1", "robinhood-paper": "2", "hyperliquid-paper": "3"}}
	})
}

func (d *entryReviewDaemon) begin() {
	d.t.Helper()
	d.mrpDaemon = d.start()
	d.waitLog("the first cycle", 180*time.Second, func(out string) bool { return strings.Contains(out, "=== Cycle 1") })
}

func (d *entryReviewDaemon) until(what string, done func() bool) {
	d.t.Helper()
	d.waitLog(what, 120*time.Second, func(string) bool { return done() })
}

func (d *entryReviewDaemon) query(text string, args ...any) [][]string {
	d.t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(d.dir, "state.db")+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		d.t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query(text, args...)
	if err != nil {
		d.t.Fatal(err)
	}
	defer rows.Close()
	names, _ := rows.Columns()
	out := [][]string{}
	for rows.Next() {
		cells := make([]sql.NullString, len(names))
		into := make([]any, len(names))
		for i := range cells {
			into[i] = &cells[i]
		}
		if err := rows.Scan(into...); err != nil {
			d.t.Fatal(err)
		}
		row := make([]string, len(names))
		for i := range cells {
			row[i] = cells[i].String
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		d.t.Fatal(err)
	}
	return out
}

func (d *entryReviewDaemon) verdicts() map[string]string {
	d.t.Helper()
	out := map[string]string{}
	for _, row := range d.query(`SELECT strategy_id, llm_verdict FROM positions`) {
		out[row[0]] = row[1]
	}
	return out
}

func (d *entryReviewDaemon) digests(id string) []string {
	d.sentMu.Lock()
	defer d.sentMu.Unlock()
	var out []string
	for _, text := range d.sent {
		if strings.Contains(text, "LLM entry analysis") && strings.Contains(text, "["+id+"]") {
			out = append(out, text)
		}
	}
	return out
}

func (d *entryReviewDaemon) reviewChildren() (probes, runs int) {
	d.t.Helper()
	blob, err := os.ReadFile(d.launches)
	if err != nil && !os.IsNotExist(err) {
		d.t.Fatal(err)
	}
	for _, line := range strings.Split(string(blob), "\n") {
		switch {
		case !strings.Contains(line, "llm_review.py"):
		case strings.Contains(line, "--probe-only"):
			probes++
		default:
			runs++
		}
	}
	return probes, runs
}

type entryReviewStatus struct {
	SupportJobs supportJobsStatusView `json:"support_jobs"`
	Client      *hlReadStatusView     `json:"hyperliquid_client"`
}

func (d *entryReviewDaemon) status() (body entryReviewStatus) {
	d.t.Helper()
	req, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/status", d.port), nil)
	req.Header.Set("Authorization", "Bearer fixture-status-token")
	resp, err := (&http.Client{Timeout: 60 * time.Second}).Do(req)
	if err != nil {
		d.t.Fatal(err)
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		d.t.Fatal(err)
	}
	return body
}

func (d *entryReviewDaemon) reload(line string, change func(doc map[string]any)) {
	d.t.Helper()
	d.editConfig(change)
	seen := strings.Count(d.output(), line)
	if err := d.cmd.Process.Signal(syscall.SIGHUP); err != nil {
		d.t.Fatal(err)
	}
	d.waitLog(line, 60*time.Second, func(out string) bool { return strings.Count(out, line) > seen })
}

func (d *entryReviewDaemon) sellMarket(base string) {
	d.v.market(base, "USDT", "TRADING", `"80"`)
	for _, interval := range []string{"1h", "4h", "1d"} {
		rows := bnBuyRows(interval, time.Now(), 300)
		for i, row := range rows {
			px := 97 + 0.01*float64(i)
			if i == len(rows)-1 {
				px = 80
			}
			for cell, v := range map[int]float64{1: px, 2: px + 0.2, 3: px - 0.2, 4: px} {
				row[cell] = strconv.FormatFloat(v, 'f', 5, 64)
			}
		}
		d.v.series(base+"USDT", interval, rows)
	}
}

func (d *entryReviewDaemon) noKey() {
	d.t.Helper()
	d.sentMu.Lock()
	texts := map[string]string{"log": d.output(), "messages": strings.Join(d.sent, "\n")}
	d.sentMu.Unlock()
	if blob, err := os.ReadFile(filepath.Join(d.dir, "state.db")); err == nil {
		texts["state file"] = string(blob)
	}
	for name, text := range texts {
		if strings.Contains(text, entryReviewDaemonKey) {
			d.t.Errorf("the %s holds the API key", name)
		}
	}
}

func entryReviewDaemonCases(t *testing.T) {
	t.Run("GoReviewsOnEveryVenueAndNoReplay", entryReviewGoDaemon)
	t.Run("HeldRepliesFillTheQueue", entryReviewQueueDaemon)
	t.Run("ReloadsKeepRunningReviews", entryReviewReloadDaemon)
	t.Run("AllProxyRunsPython", entryReviewProxyDaemon)
}

func entryReviewGoDaemon(t *testing.T) {
	t.Parallel()
	f, yahoo := rhYahooDaemon(t)
	d := newEntryReviewDaemon(t, f)
	hl, book := newEntryReviewVenue(t), newHLReadsVenue(t)
	book.set(func() { book.mids = map[string]any{"BTC": "120", "ETH": "2000"} })
	hl.coins, hl.funding["BTC"], hl.next = []string{"BTC"}, `{"funding":"0.0","markPx":"120","oraclePx":"120","midPx":"120","openInterest":"1","premium":"0","dayNtlVlm":"1","prevDayPx":"120"}`, book
	hl.history["BTC"] = fmt.Sprintf(`[{"coin":"BTC","fundingRate":"0.0","premium":"0","time":%d}]`, time.Now().Add(-time.Hour).UnixMilli())
	for _, row := range rhYahooBuyRows("", yahooIntervalHour) {
		open := row[0].(int64)
		hl.candles["BTC"] = append(hl.candles["BTC"], map[string]any{"t": open, "T": open + 3_599_999, "s": "BTC", "i": "1h", "o": fmt.Sprint(row[1]), "h": fmt.Sprint(row[2]), "l": fmt.Sprint(row[3]), "c": fmt.Sprint(row[4]), "v": "10", "n": 3})
	}
	f.env = append(f.env, manualRegimeTestHLInfoEnv+"="+hl.srv.URL, "HL_READS_TEST_URL="+hl.srv.URL)
	perps := poPerps("hl-a", "BTC")
	perps["args"], perps["strategy_engine"] = []any{"sma_crossover", "BTC", "1h", "--mode=paper"}, "go"
	f.writeChecks("go", nil, entryReviewed(bnStrategy("bn-a", "sma_crossover", "A/USDT", nil)), entryReviewed(rhYahooEntry("rh-a", "sma_crossover", "BTC", "1h", nil)), entryReviewed(perps))
	d.configure("go")
	f.editConfig(func(doc map[string]any) { doc["hyperliquid_client"] = map[string]any{"reads": "go"} })

	d.begin()
	ids := []string{"bn-a", "rh-a", "hl-a"}
	want := map[string]string{"bn-a": "mixed", "rh-a": "mixed", "hl-a": "mixed"}
	d.until("three saved verdicts", func() bool { return reflect.DeepEqual(d.verdicts(), want) })
	sends := map[string]int{"bn-a": 2, "rh-a": 2, "hl-a": 3}
	check := func(when string) {
		t.Helper()
		for _, id := range ids {
			got := d.digests(id)
			if len(got) != 1 || !strings.Contains(got[0], "Verdict: MIXED — both sides have a point") || len(d.model.sent(supportJobEngineGo, id)) != sends[id] {
				t.Errorf("%s: %s sent %d requests and the digests %q", when, id, len(d.model.sent(supportJobEngineGo, id)), got)
			}
		}
		if probes, runs := d.reviewChildren(); probes != 0 || runs != 0 {
			t.Errorf("%s: the Go reviews started %d review probes and %d review children", when, probes, runs)
		}
	}
	check("after the opens")
	if sent := d.model.sent(supportJobEngineGo, "hl-a"); len(sent) == 3 && !strings.Contains(entryReviewUserText(sent[1]), `{"current_rate": 0.0, "avg_rate_3d": 0.0, "samples_3d": 1}`) {
		t.Errorf("funding request %s", entryReviewUserText(sent[1]))
	}
	for _, id := range []string{"rh-a", "hl-a"} {
		if sent := d.model.sent(supportJobEngineGo, id); len(sent) > 0 && !strings.Contains(entryReviewUserText(sent[0]), `"ohlcv_summary": {"last_close": 120.0, "bars": 100,`) {
			t.Errorf("%s has no candle statistics: %s", id, entryReviewUserText(sent[0]))
		}
	}
	st := d.status()
	routes := st.SupportJobs.ModelCalls.Routes
	if view := st.SupportJobs.ModelCalls; view.Engine != "go" || view.Source != "config" || view.Generation != 1 || view.Hold != "" || len(routes) != 3 {
		t.Errorf("status %+v", view)
	}
	for _, r := range routes {
		if r.Engine != "go" || r.Reason != "" || len(r.Strategies) != 1 {
			t.Errorf("route %+v", r)
		}
	}
	if st.Client == nil || st.Client.Budget == nil || st.Client.Budget.ByReason[string(feedRestHLEntryReview)] < 3 {
		t.Errorf("the review reads are absent from the budget: %+v", st.Client)
	}
	d.stop()
	d.noKey()
	if got := d.verdicts(); !reflect.DeepEqual(got, want) {
		t.Fatalf("verdicts after the stop = %v", got)
	}

	d.begin()
	d.waitCycles(2)
	d.sellMarket("A")
	d.until("the closed diagnostics row", func() bool {
		return reflect.DeepEqual(d.query(`SELECT llm_verdict FROM trade_diagnostics WHERE strategy_id = 'bn-a'`), [][]string{{"mixed"}})
	})
	check("after the restart and the close")
	d.stop()
	if n := yahoo.seen(func(h rhYahooHit) bool { return !h.Go }); n != 0 {
		t.Errorf("Python sent %d Yahoo requests", n)
	}
	text, code := f.command("inspect", "--config", f.cfgPath, "hl-a")
	if code != 0 || !strings.Contains(text, "model_calls:         go (config); effective go") {
		t.Errorf("inspect exit %d:\n%s", code, text)
	}
}

func entryReviewQueueDaemon(t *testing.T) {
	t.Parallel()
	d := newEntryReviewDaemon(t, newBNDaemonFixture(t))
	d.buyMarket("A")
	release := make(chan struct{})
	var once sync.Once
	free := func() { once.Do(func() { close(release) }) }
	t.Cleanup(free)
	const opened, kept = 21, 2 + 1 + llmEntryAnalysisQueueCap
	var strategies []map[string]any
	for i := range opened {
		id := fmt.Sprintf("bn-%02d", i)
		strategies = append(strategies, entryReviewed(bnStrategy(id, "sma_crossover", "A/USDT", nil)))
		d.model.replies[id] = func(w http.ResponseWriter, r *http.Request, judge bool, _ int) {
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			if judge {
				entryReviewReply(w, entryReviewJudged)
				return
			}
			entryReviewReply(w, entryReviewText)
		}
	}
	d.writeChecks("go", nil, strategies...)
	d.configure("go")
	total := func() (n int) {
		for _, sc := range strategies {
			n += len(d.model.sent(supportJobEngineGo, sc["id"].(string)))
		}
		return n
	}
	d.begin()
	d.until("21 saved positions", func() bool { return len(d.verdicts()) == opened })
	cycles := mrpCycles(d.output())
	d.waitCycles(cycles + 2)
	if n, out := total(), d.output(); n != llmEntryAnalysisMaxConcurrent || strings.Count(out, "queue full, dropping analysis") != opened-kept {
		t.Errorf("held reviews sent %d requests and dropped %d reviews, want %d and %d", n, strings.Count(out, "queue full, dropping analysis"), llmEntryAnalysisMaxConcurrent, opened-kept)
	}
	if err := os.WriteFile(filepath.Join(d.faults, "panic"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	free()
	finished := func(out string) int { return strings.Count(out, "; engine=go") }
	d.waitLog("every kept review", 60*time.Second, func(out string) bool { return finished(out) >= kept })
	out := d.output()
	if strings.Count(out, "analysis failed: panic: controlled entry review panic with [redacted]; usage calls=1 input_tokens=100 output_tokens=10; engine=go") != 1 ||
		strings.Count(out, ": verdict mixed; usage calls=2 ") != kept-1 || finished(out) != kept || total() != 2*(kept-1)+1 {
		t.Errorf("%d outcomes after %d requests:\n%s", finished(out), total(), out)
	}
	d.until("the saved verdicts", func() bool {
		n := 0
		for _, verdict := range d.verdicts() {
			if verdict == "mixed" {
				n++
			}
		}
		return n == kept-1
	})
	d.stop()
	d.noKey()
}

func entryReviewReloadDaemon(t *testing.T) {
	t.Parallel()
	d := newEntryReviewDaemon(t, newBNDaemonFixture(t))
	d.buyMarket("A")
	d.v.market("C", "USDT", "TRADING", `"100"`)
	d.v.market("D", "USDT", "TRADING", `"100"`)
	gates := map[string]chan struct{}{"go": make(chan struct{}), "python": make(chan struct{}), "never": make(chan struct{})}
	t.Cleanup(func() { close(gates["never"]) })
	reply := func(w http.ResponseWriter, r *http.Request, judge bool, _ int) {
		engine := entryReviewEngineOf(r)
		select {
		case <-gates[engine]:
		case <-r.Context().Done():
			return
		}
		if judge {
			entryReviewReply(w, fmt.Sprintf(`{"verdict":"%s","rationale":"held on %s"}`, map[string]string{"go": "bullish", "python": "bearish"}[engine], engine))
			return
		}
		entryReviewReply(w, entryReviewText)
	}
	d.model.replies["bn-a"] = reply
	d.model.replies["bn-c"] = func(_ http.ResponseWriter, r *http.Request, _ bool, _ int) {
		select {
		case <-gates["never"]:
		case <-r.Context().Done():
		}
	}
	d.writeChecks("go", nil, entryReviewed(bnStrategy("bn-a", "sma_crossover", "A/USDT", nil)), entryReviewed(bnStrategy("bn-c", "sma_crossover", "C/USDT", nil)), entryReviewed(bnStrategy("bn-d", "sma_crossover", "D/USDT", nil)))
	d.configure("go")
	support := func(calls, momentum string) func(doc map[string]any) {
		return func(doc map[string]any) {
			doc["support_jobs"] = map[string]any{"model_calls": calls, "di_momentum": momentum}
		}
	}
	wantStatus := func(when, calls string, callsGeneration int64, momentum string, momentumGeneration int64) {
		t.Helper()
		got := d.status().SupportJobs
		if got.ModelCalls.Engine != calls || got.ModelCalls.Generation != callsGeneration || got.DIMomentum.Engine != momentum || got.DIMomentum.Generation != momentumGeneration {
			t.Errorf("%s: %+v", when, got)
		}
	}
	d.begin()
	d.until("the held Go request", func() bool { return len(d.model.sent("go", "bn-a")) == 1 })
	heldAt := time.Now()
	wantStatus("at the start", "go", 1, "python", 1)
	if err := os.WriteFile(d.refuse, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	d.reload("[python-contracts] WARN: an optional tool failed its check; it is disabled and trading continues: shared_scripts/llm_review.py entry_review:", support("python", "go"))
	if out := d.output(); !strings.Contains(out, "support_jobs.model_calls: go (config) -> python (config) (a queued or running entry review keeps its engine)") || strings.Contains(out, "[reload] ERROR") {
		t.Errorf("the reload with a broken review script was not accepted\n%s", out)
	}
	wantStatus("with a broken review script", "python", 2, "go", 2)
	tools := pcWaitTools(t, d.mrpDaemon, 2, map[string]string{"entry_review": "disabled", "tuning": "available", "preview": "available"})
	d.buyMarket("D")
	d.until("an entry with no review", func() bool { return len(d.query(`SELECT position_id FROM positions WHERE strategy_id = 'bn-d'`)) == 1 })
	d.reload(`support_jobs.model_calls must be "go" or "python", got "rust"`, support("rust", "go"))
	wantStatus("after a refused reload", "python", 2, "go", 2)
	pcWaitTools(t, d.mrpDaemon, 2, map[string]string{"entry_review": "disabled"})
	if err := os.Remove(d.refuse); err != nil {
		t.Fatal(err)
	}
	d.reload("[python-contracts] optional tool works again: shared_scripts/llm_review.py entry_review", func(doc map[string]any) {
		support("python", "go")(doc)
		doc["hyperliquid_client"] = map[string]any{"reads": "python"}
	})
	wantStatus("after the repair", "python", 3, "go", 2)
	if probes, runs := d.reviewChildren(); probes != 2 || runs != 0 {
		t.Errorf("%d review probes and %d review children, want one failed and one accepted probe", probes, runs)
	}
	positions := func() [][]string {
		return d.query(`SELECT position_id, llm_analysis_requested, llm_verdict FROM positions WHERE strategy_id = 'bn-a'`)
	}
	first := positions()
	d.sellMarket("A")
	d.until("a close beside a held review", func() bool { return len(positions()) == 0 })
	d.buyMarket("A")
	d.until("a new position", func() bool { return len(positions()) == 1 })
	second := positions()
	if len(first) != 1 || first[0][0] == second[0][0] {
		t.Fatalf("positions before and after = %v %v", first, second)
	}
	t.Logf("the Go request was held %s of its %s limit", time.Since(heldAt).Round(time.Second), anthropicCallTimeout)
	close(gates["go"])
	d.until("the digest of the closed position", func() bool { return len(d.digests("bn-a")) == 1 })
	d.waitFreshCycle()
	d.waitFreshCycle()
	if got := positions(); !reflect.DeepEqual(got, second) || got[0][2] != "" || !strings.Contains(d.digests("bn-a")[0], "held on go") {
		t.Errorf("the old review stamped the replacement: %v", got)
	}
	if rows := d.query(`SELECT llm_verdict FROM trade_diagnostics WHERE strategy_id = 'bn-a'`); len(rows) != 1 || rows[0][0] != "" {
		t.Errorf("the closed row has the verdict %v", rows)
	}
	d.until("the held Python request", func() bool { return len(d.model.sent("python", "bn-a")) == 1 })
	d.reload("support_jobs.model_calls: python (config) -> go (config)", support("go", "go"))
	close(gates["python"])
	d.until("the verdict of the replacement", func() bool { got := positions(); return len(got) == 1 && got[0][2] == "bearish" })
	if out := d.output(); !strings.Contains(out, "bn-a A/USDT: verdict bullish; usage calls=2 input_tokens=200 output_tokens=20; engine=go") ||
		!strings.Contains(out, "bn-a A/USDT: verdict bearish; usage calls=2 input_tokens=200 output_tokens=20; engine=python") {
		t.Errorf("outcome lines:\n%s", out)
	}
	wantStatus("after the second reload", "go", 4, "go", 2)

	d.buyMarket("C")
	d.until("the request that the stop cancels", func() bool {
		return len(d.model.sent("go", "bn-c")) == 1 && d.verdicts()["bn-a"] == "bearish" && len(d.verdicts()) == 3
	})
	stopped := time.Now()
	d.stop()
	if waited := time.Since(stopped); waited > 30*time.Second {
		t.Errorf("the stop waited %s for a review", waited)
	}
	daemonLog := d.output()
	d.noKey()
	d.begin()
	d.waitCycles(3)
	d.stop()
	if out := daemonLog; strings.Count(out, "bn-d D/USDT: the entry review is unavailable: "+tools.Tools["entry_review"].Reason+"; this entry gets no review") != 1 || len(d.model.sent("python", "bn-d"))+len(d.model.sent("go", "bn-d")) != 0 {
		t.Errorf("the entry with the broken review has no single warning, or its review ran\n%s", out)
	}
	if got := d.verdicts(); got["bn-c"] != "" || got["bn-d"] != "" || got["bn-a"] != "bearish" || len(d.model.sent("go", "bn-c")) != 1 || len(d.model.sent("go", "bn-a")) != 2 || len(d.model.sent("python", "bn-a")) != 2 {
		t.Errorf("the restart repeated a paid request or lost a verdict: %v", got)
	}
}

func entryReviewProxyDaemon(t *testing.T) {
	t.Parallel()
	d := newEntryReviewDaemon(t, newBNDaemonFixture(t))
	d.sellMarket("A")
	d.writeChecks("go", nil, entryReviewed(bnStrategy("bn-a", "sma_crossover", "A/USDT", nil)))
	d.configure("go")
	d.env = append(d.env, "HTTP_PROXY=", "HTTPS_PROXY=", "ALL_PROXY=http://127.0.0.1:9")
	const reason = "only ALL_PROXY names a proxy, and Go requests do not use it; set HTTPS_PROXY too"
	d.begin()
	pcWaitTools(t, d.mrpDaemon, 1, map[string]string{"entry_review": "available"})
	d.buyMarket("A")
	d.until("the verdict", func() bool { return maps.Equal(d.verdicts(), map[string]string{"bn-a": "mixed"}) })
	if view := d.status().SupportJobs.ModelCalls; view.Engine != "go" || view.Hold != reason || len(view.Routes) != 1 || view.Routes[0].Engine != "python" || view.Routes[0].Reason != reason {
		t.Errorf("status %+v", view)
	}
	if out := d.output(); !strings.Contains(out, "[support-jobs] model_calls: the entry reviews of binanceus spot run in python: "+reason) || len(d.model.sent("python", "bn-a")) != 2 || len(d.model.sent("go", "bn-a")) != 0 {
		t.Errorf("the proxy hold did not run Python:\n%s", out)
	}
	d.stop()
	d.env = append(d.env, "ALL_PROXY=", "all_proxy=http://127.0.0.1:9")
	if text, code := d.command("inspect", "--config", d.cfgPath, "bn-a"); code != 0 || !strings.Contains(text, "go (config); effective python; "+reason) {
		t.Errorf("inspect exit %d:\n%s", code, text)
	}
	d.noKey()
}
