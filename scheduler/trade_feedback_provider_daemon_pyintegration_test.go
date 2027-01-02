//go:build pyintegration

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

const paidDaemonToken = "fixture-status-token"

type paidDaemon struct {
	*bnDaemonFixture
	*mrpDaemon
	t     *testing.T
	stub  *tfaAPIStub
	venue *hlOrdersVenue
	cfg   *Config
	fault string
	mu    sync.Mutex
	held  chan struct{}
}

func (d *paidDaemon) hold() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.held = make(chan struct{})
}

func (d *paidDaemon) release() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.held != nil {
		close(d.held)
		d.held = nil
	}
}

func (d *paidDaemon) answer(w http.ResponseWriter, r *http.Request) {
	calls := d.stub.calls()
	system, _ := calls[len(calls)-1].Body["system"].(string)
	d.mu.Lock()
	held := d.held
	d.mu.Unlock()
	if held != nil {
		select {
		case <-held:
		case <-r.Context().Done():
			return
		}
	}
	text := `{"summary":"late entries","findings":[],"proposals":[{"kind":"note","text":"watch funding"}],"confidence":"low"}`
	if strings.Contains(system, "loss attribution") {
		text = `{"summary":"no change","confidence":"low","proposals":[]}`
	}
	paidReply(func(reply map[string]any) { reply["content"] = paidText(text) })(w, r)
}

func newPaidDaemon(t *testing.T) *paidDaemon {
	t.Helper()
	f := newBNDaemonFixture(t)
	d := &paidDaemon{bnDaemonFixture: f, t: t, fault: t.TempDir(), stub: &tfaAPIStub{release: make(chan struct{}), received: make(chan struct{}, 1)}}
	d.stub.srv = httptest.NewServer(http.HandlerFunc(d.stub.handle))
	d.stub.answer(d.answer)
	t.Cleanup(func() {
		d.release()
		d.stub.srv.Close()
	})
	peer := poPerps("hl-peer", "ETH")
	peer["paused"], peer["leverage"] = true, 5
	tuned := poPerps("hl-sma-btc", "BTC")
	tuned["paused"], tuned["args"] = true, []any{"sma_crossover", "BTC/USDT", "1d", "--mode=paper"}
	tuned["open_strategy"] = map[string]any{"name": "sma_crossover", "params": map[string]any{"fast_period": 3, "slow_period": 8}}
	d.venue, _ = f.liveStop(make(chan struct{}), nil, nil)
	f.editConfig(func(doc map[string]any) { doc["strategies"] = append(doc["strategies"].([]any), peer, tuned) })
	f.peerPartition("hl-peer", "hl-sma-btc")
	d.models("model-a", "")
	cfg, err := LoadConfig(f.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	d.cfg = cfg
	env := openEntryTestEnv(t, cfg)
	defer env.store.Close()
	marks := newTREnvWith(t, "", env.store, cfg.Strategies)
	for _, id := range []string{"hl-live", "hl-peer"} {
		marks.seedClosedLong(id, "pos-"+id, "ETH", marks.at(2.2), marks.at(6.1))
		if rec := marks.post(id, marks.validBody("pos-"+id, id), nil); rec.Code != http.StatusOK {
			t.Fatalf("save the mark of %s = %d %s", id, rec.Code, rec.Body.String())
		}
	}
	seed := attrSeeder{t: t, store: env.store}
	for i := range 6 {
		open, pid := time.Date(2025, 3, 1+i*3, 0, 0, 0, 0, time.UTC), fmt.Sprintf("old-%d", i)
		seed.trade("hl-sma-btc", withRef(attrOpen("BTC", pid, open, "buy", 2, 100, 0.1), 99.9, tradeReferenceSignalMark))
		seed.trade("hl-sma-btc", attrFunding("BTC", pid, open.Add(30*time.Minute), -0.05))
		seed.trade("hl-sma-btc", withRef(attrClose("BTC", pid, open.Add(time.Hour), "sell", 2, 99.5, 0.1, -1), 99.6, tradeReferenceSignalMark))
		seed.diag(attrDiag("hl-sma-btc", pid, "BTC", "long", open, open.Add(time.Hour), "signal", "ranging", 104))
	}
	f.env = append(f.env, tradeFeedbackAPIKeyEnv+"="+tfaAPISecret, anthropicTestURLEnv+"="+d.stub.srv.URL+"/v1/messages", entryReviewTestFaultEnv+"="+d.fault)
	return d
}

func (d *paidDaemon) models(model, calls string) {
	d.editConfig(func(doc map[string]any) {
		doc["trade_feedback_analysis"] = map[string]any{"api_model": model, "api_effort": "low", "timeout_s": 200 + len(calls)}
		doc["strategy_improvement_analysis"] = map[string]any{"api_model": model, "api_effort": "max", "timeout_s": 400 + len(calls), "min_closed_trades": 5}
		delete(doc, "support_jobs")
		if calls != "" {
			doc["support_jobs"] = map[string]any{"model_calls": calls}
		}
	})
}

func (d *paidDaemon) request(method, path, body string) (int, string) {
	req, err := http.NewRequest(method, fmt.Sprintf("http://127.0.0.1:%d%s", d.port, path), bytes.NewReader([]byte(body)))
	if err != nil {
		return 0, err.Error()
	}
	req.Header.Set("Authorization", "Bearer "+paidDaemonToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 60 * time.Second}).Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

const paidImprovementPath = "/api/improvement-analyses?partition=paper:peer"

func (d *paidDaemon) submit(path, body string) string {
	d.t.Helper()
	code, text := d.request(http.MethodPost, path, body)
	for deadline := time.Now().Add(60 * time.Second); code == http.StatusServiceUnavailable && strings.Contains(text, pythonToolReasonPending) && time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		code, text = d.request(http.MethodPost, path, body)
	}
	var out struct {
		RequestID string `json:"request_id"`
	}
	if json.Unmarshal([]byte(text), &out); code != http.StatusAccepted || out.RequestID == "" {
		d.t.Fatalf("submit to %s = %d %s", path, code, text)
	}
	return out.RequestID
}

func (d *paidDaemon) marks(id string) string {
	d.t.Helper()
	return d.submit("/api/strategies/"+id+"/trade-feedback/analyses", `{"provider":"anthropic_api"}`)
}

func (d *paidDaemon) begin() {
	d.t.Helper()
	d.mrpDaemon = d.bnDaemonFixture.start()
	d.waitLog("the first cycle", 180*time.Second, func(out string) bool { return strings.Contains(out, "=== Cycle ") })
}

func (d *paidDaemon) hangup(line string) {
	d.t.Helper()
	seen := strings.Count(d.output(), line)
	if err := d.cmd.Process.Signal(syscall.SIGHUP); err != nil {
		d.t.Fatal(err)
	}
	d.waitLog(line, 60*time.Second, func(out string) bool { return strings.Count(out, line) > seen })
}

func (d *paidDaemon) sent(n int) []tfaAPIStubRequest {
	d.t.Helper()
	d.waitLog(fmt.Sprintf("%d model requests", n), 60*time.Second, func(string) bool { return len(d.stub.calls()) >= n })
	return d.stub.calls()
}

func (d *paidDaemon) outcome(id, want string) {
	d.t.Helper()
	d.waitLog("the outcome of "+id, 60*time.Second, func(out string) bool { return strings.Contains(out, id+": ") })
	if !strings.Contains(d.output(), id+": "+want+"\n") {
		d.t.Errorf("%s did not end as %q:\n%s", id, want, d.output())
	}
}

func (d *paidDaemon) dashboard() modelCallsDashboard {
	d.t.Helper()
	var body entryReviewStatus
	if code, text := d.request(http.MethodGet, "/status", ""); code != http.StatusOK || json.Unmarshal([]byte(text), &body) != nil {
		d.t.Fatalf("status = %d %s", code, text)
	}
	return body.SupportJobs.ModelCalls.Dashboard
}

func (d *paidDaemon) rows() map[string][]string {
	d.t.Helper()
	out := map[string][]string{}
	for file, strategy := range map[string]string{"state.db": "hl-live", "peer.db": "hl-peer"} {
		db, err := openStateDBReadOnly(filepath.Join(d.dir, file))
		if err != nil {
			d.t.Fatal(err)
		}
		for _, query := range []string{
			`SELECT request_id, event_status || ' ' || error || ' ' || strategy_id || ' ' || model || ' ' || effort || ' ' || timeout_s FROM trade_feedback_analyses ORDER BY rowid`,
			`SELECT request_id, event_kind || ' ' || error || ' ' || partition || ' ' || model || ' ' || effort || ' ' || timeout_s FROM strategy_improvement_events ORDER BY rowid`} {
			rows, err := db.db.Query(query)
			if err != nil {
				d.t.Fatal(err)
			}
			for rows.Next() {
				var id, text string
				if err := rows.Scan(&id, &text); err != nil {
					d.t.Fatal(err)
				}
				out[id] = append(out[id], text)
				if !strings.Contains(text, strategy) && !(file == "peer.db" && strings.Contains(text, "paper:peer")) {
					d.t.Errorf("%s holds %s %s", file, id, text)
				}
			}
			rows.Close()
		}
		db.Close()
	}
	return out
}

func (d *paidDaemon) book() map[string]any {
	d.t.Helper()
	env := openEntryTestEnv(d.t, d.cfg)
	defer env.store.Close()
	out := map[string]any{"resting stops": d.venue.restingStops()}
	for _, sc := range d.cfg.Strategies {
		for symbol, p := range env.strat(sc.ID).Positions {
			out[sc.ID+" "+symbol] = fmt.Sprint(p.Side, p.Quantity, p.AvgCost, p.StopLossOID, p.StopLossTriggerPx)
		}
	}
	return out
}

func (d *paidDaemon) brokenCheck(t *testing.T) {
	t.Parallel()
	d.t, d.bnDaemonFixture.t = t, t
	d.root = pcStage(t)
	d.env = append(d.env, pcUnprobed("trade_mark_analysis", "improvement_analysis"))
	d.begin()
	pcWaitTools(t, d.mrpDaemon, 1, map[string]string{"trade_mark_analysis": "available", "improvement_analysis": "available"})
	d.hold()
	sent := d.marks("hl-live")
	d.sent(1)
	waiting := d.marks("hl-peer")
	for _, script := range []string{tradeFeedbackValidatorScript, improvementScript} {
		pcBreakOperation(t, d.root, script, "--probe-only")
	}
	d.hangup("Config reload applied")
	pcWaitTools(t, d.mrpDaemon, 2, map[string]string{"trade_mark_analysis": "disabled", "improvement_analysis": "disabled"})
	for path, want := range map[string]string{"/api/strategies/hl-live/trade-feedback/analyses": "trade mark analysis is unavailable: ", paidImprovementPath: "strategy improvement analysis is unavailable: "} {
		if code, text := d.request(http.MethodPost, path, `{"provider":"anthropic_api"}`); code != http.StatusServiceUnavailable || !strings.Contains(text, want) || !strings.Contains(text, pcBrokenOnPurpose) || !strings.Contains(text, "nothing was started") {
			t.Errorf("a request to %s with a broken check = %d %s", path, code, text)
		}
	}
	d.release()
	d.outcome(sent, "ok; engine=python")
	d.waitLog("the end of the waiting request", 60*time.Second, func(out string) bool { return strings.Contains(out, waiting+": failed") })
	if rows := d.rows()[waiting]; len(rows) != 2 || !strings.Contains(rows[1], "trade mark analysis is unavailable: ") || !strings.Contains(rows[1], paidAnalysisNotCalled) {
		t.Errorf("the rows of the waiting request = %q", rows)
	}
	if n := len(d.stub.calls()); n != 1 {
		t.Errorf("%d paid requests, want the one that was sent before the reload", n)
	}
	for _, script := range []string{tradeFeedbackValidatorScript, improvementScript} {
		pcRepair(t, d.root, script)
	}
	d.hangup("Config reload applied")
	pcWaitTools(t, d.mrpDaemon, 3, map[string]string{"trade_mark_analysis": "available", "improvement_analysis": "available"})
	d.outcome(d.marks("hl-peer"), "ok; engine=python")
	d.outcome(d.submit(paidImprovementPath, `{"provider":"anthropic_api"}`), "ok; engine=python")
	if n := len(d.stub.calls()); n != 3 {
		t.Errorf("%d paid requests after the repair, want 3", n)
	}
	d.stop()
}

func (d *paidDaemon) scenario(t *testing.T) {
	t.Parallel()
	d.t, d.bnDaemonFixture.t = t, t
	d.begin()
	d.waitLog("the moved stop", 60*time.Second, func(string) bool { return len(d.venue.sentTypes()) > 0 })
	d.waitCycles(mrpCycles(d.output()) + 1)
	d.stop()
	book, actions := d.book(), d.venue.sentTypes()
	d.begin()
	if out := d.output(); d.dashboard().Engine != supportJobEnginePython || !strings.Contains(out, "[support-jobs] model_calls: the dashboard analyses run in python\n") {
		t.Errorf("the default engine is %+v:\n%s", d.dashboard(), out)
	}
	if out := d.output(); strings.Contains(out, tradeFeedbackInterruptedError) {
		t.Errorf("a first start recovered a request:\n%s", out)
	}

	d.hold()
	ids := []string{d.marks("hl-live")}
	d.sent(1)
	d.models("model-b", "go")
	d.hangup("support_jobs.model_calls for the dashboard analyses: python -> go (applies to analyses admitted after this reload)")
	if got := d.dashboard(); got != (modelCallsDashboard{Engine: supportJobEngineGo}) {
		t.Errorf("status after the reload to go = %+v", got)
	}
	ids = append(ids, d.marks("hl-live"), d.marks("hl-peer"))
	d.models("model-x", "rust")
	d.hangup(`support_jobs.model_calls must be "go" or "python", got "rust"`)
	if got := d.dashboard(); got.Engine != supportJobEngineGo {
		t.Errorf("a rejected reload changed the engine to %+v", got)
	}
	d.models("model-c", "python")
	d.hangup("support_jobs.model_calls for the dashboard analyses: go -> python (applies to analyses admitted after this reload)")
	type reply struct {
		code int
		text string
	}
	replies := make(chan reply, 2)
	for range 2 {
		go func() {
			code, text := d.request(http.MethodPost, paidImprovementPath, `{"provider":"anthropic_api"}`)
			replies <- reply{code, text}
		}()
	}
	pair := []reply{<-replies, <-replies}
	slices.SortFunc(pair, func(a, b reply) int { return a.code - b.code })
	var accepted struct {
		RequestID string `json:"request_id"`
	}
	if json.Unmarshal([]byte(pair[0].text), &accepted); pair[0].code != http.StatusAccepted || pair[1].code != http.StatusConflict || !strings.Contains(pair[1].text, "already has an analysis waiting") {
		t.Fatalf("two improvement requests at the same time = %+v", pair)
	}
	ids = append(ids, accepted.RequestID)
	code, pulled := d.request(http.MethodGet, "/api/strategies/hl-peer/trade-feedback/bundle", "")
	var bundle tradeFeedbackBundle
	if err := json.Unmarshal([]byte(pulled), &bundle); err != nil || code != http.StatusOK {
		t.Fatalf("pull = %d %v %s", code, err, pulled)
	}
	ids = append(ids, d.submit("/api/strategies/hl-peer/trade-feedback/analyses",
		tflBody("claude-local", bundle.BundleSHA256, bundle.Selection.FeedbackRowIDs, `{"summary":"local","findings":[],"proposals":[],"confidence":"low"}`)))
	if code, text := d.request(http.MethodPost, "/api/strategies/hl-live/trade-feedback/analyses", `{"provider":"anthropic_api"}`); code != http.StatusTooManyRequests {
		t.Errorf("a fifth waiting request = %d %s", code, text)
	}
	if n := len(d.stub.calls()); n != 1 {
		t.Errorf("%d requests beside the held call", n)
	}
	d.release()
	for i, want := range []string{"ok; engine=python", "ok; engine=go", "ok; engine=go", "ok; engine=python", "ok"} {
		d.outcome(ids[i], want)
	}
	for i, want := range []string{"python model-a low", "go model-b low", "go model-b low", "python model-c max"} {
		call := d.sent(4)[i]
		if got := fmt.Sprint(call.Engine, " ", call.Body["model"], " ", call.Body["output_config"].(map[string]any)["effort"]); got != want {
			t.Errorf("request %d = %s, want %s", i+1, got, want)
		}
	}
	rows := d.rows()
	for i, want := range []string{"hl-live model-a low 200", "hl-live model-b low 202", "hl-peer model-b low 202", "paper:peer model-c max 406", "hl-peer claude-local  206"} {
		if got := rows[ids[i]]; len(got) < 2 || got[0] != "accepted  "+want || !strings.HasPrefix(got[1], "ok ") {
			t.Errorf("the rows of %s = %q, want %q", ids[i], got, want)
		}
	}
	providers, checks := 0, 0
	for _, line := range strings.Split(d.launchLog(), "\n") {
		if !strings.Contains(line, "--probe-only") && (strings.Contains(line, tradeFeedbackValidatorScript) || strings.Contains(line, improvementScript)) {
			if strings.Contains(line, "--timeout-s") {
				providers++
			} else if strings.Contains(line, paidAnalysisReadyArg) {
				checks++
			}
		}
	}
	if n := len(d.stub.calls()); providers != 2 || checks != 4 || n != 4 {
		t.Errorf("%d Python provider children, %d checks and %d requests, want 2, 4 and 4", providers, checks, n)
	}

	d.models("model-d", "go")
	d.hangup("support_jobs.model_calls for the dashboard analyses: python -> go")
	if err := os.WriteFile(filepath.Join(d.fault, "dashboard-panic"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	panicked := d.marks("hl-live")
	d.outcome(panicked, "failed; engine=go")
	d.hold()
	failed := map[string]string{panicked: "provider: panic: controlled dashboard analysis panic with [redacted]"}
	stopped := []string{d.marks("hl-live"), d.marks("hl-peer"), d.submit(paidImprovementPath, `{"provider":"anthropic_api"}`)}
	d.sent(6)
	d.stop()
	for i, id := range stopped {
		failed[id] = map[bool]string{true: "provider: ", false: ""}[i == 0] + tradeFeedbackAnalysisShutdownMessage
	}

	d.begin()
	killed := []string{d.marks("hl-peer"), d.marks("hl-live"), d.submit(paidImprovementPath, `{"provider":"anthropic_api"}`)}
	d.sent(7)
	if err := d.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	<-d.exited
	d.release()
	for _, id := range killed[:2] {
		failed[id] = tradeFeedbackInterruptedError
	}
	failed[killed[2]] = improvementInterruptedMessage
	d.env = append(d.env, "HTTP_PROXY=", "HTTPS_PROXY=", "ALL_PROXY=http://127.0.0.1:9")
	const held = "only ALL_PROXY names a proxy, and Go requests do not use it; set HTTPS_PROXY too"
	for range 2 {
		d.begin()
		if got, out := d.dashboard(), d.output(); got != (modelCallsDashboard{Engine: supportJobEnginePython, Reason: held}) || !strings.Contains(out, "model_calls: the dashboard analyses run in python ("+held+")\n") {
			t.Errorf("the engine beside ALL_PROXY = %+v:\n%s", got, out)
		}
		if n := len(d.stub.calls()); n != 7 {
			t.Errorf("a restart sent %d more requests", n-7)
		}
		d.stop()
	}
	rows = d.rows()
	for id, want := range failed {
		if got := rows[id]; len(got) != 2 || !strings.HasPrefix(got[0], "accepted ") || !strings.HasPrefix(got[1], "failed "+want+" ") {
			t.Errorf("the rows of %s = %q, want one failure %q", id, got, want)
		}
	}
	d.env = append(d.env, "ALL_PROXY=", "all_proxy=http://127.0.0.1:9")
	if text, code := d.command("inspect", "--config", d.cfgPath, "hl-live"); code != 0 || !strings.Contains(text, "dashboard_analyses:  python ("+held+")") {
		t.Errorf("inspect exit %d:\n%s", code, text)
	}

	if got := d.book(); !maps.EqualFunc(got, book, func(a, b any) bool { return reflect.DeepEqual(a, b) }) || !slices.Equal(d.venue.sentTypes(), actions) {
		t.Errorf("the analyses changed the book from %v to %v or sent %v after %v", book, got, d.venue.sentTypes(), actions)
	}
	texts := map[string]string{"log": d.output()}
	for _, name := range []string{"state.db", "peer.db", "config.json", "python.log"} {
		raw, err := os.ReadFile(filepath.Join(d.dir, name))
		if err != nil {
			t.Fatal(err)
		}
		texts[name] = string(raw)
	}
	for name, text := range texts {
		if strings.Contains(text, tfaAPISecret) {
			t.Errorf("%s holds the API key", name)
		}
	}
}
