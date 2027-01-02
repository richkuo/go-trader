//go:build pyintegration

package main

import (
	"crypto/tls"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

const paidPythonSite = `import json, os, sys
_log = os.environ.get("PAID_TEST_LOG", "")
if _log:
    with open(_log, "a") as fh:
        fh.write(json.dumps(sys.orig_argv[1:]) + "\n")
_fault = os.environ.get("PAID_TEST_FAULT", "")
_checks, _validates = "--check-ready" in sys.orig_argv, "--validate-only" in sys.orig_argv
if _fault == "missing" and _checks:
    sys.modules["jsonschema"] = None
elif _fault == "delay" and _checks:
    import time
    time.sleep(2)
elif _fault == "hang" and _checks:
    import time
    time.sleep(60)
elif _fault == "validator" and _validates:
    os.write(2, b"the fixture stops the validator\n")
    os._exit(3)
_ca = os.environ.get("PAID_TEST_CA", "")
if _ca:
    import requests
    _send = requests.Session.request
    def _request(self, method, url, *args, **kwargs):
        kwargs["verify"] = _ca
        return _send(self, method, url, *args, **kwargs)
    requests.Session.request = _request
`

type paidRig struct {
	t       *testing.T
	root    string
	stub    *tfaAPIStub
	logs    *tfaLockedLog
	engines map[string]*tfaEnv
	db      *StateDB
	row     int64
	trace   string
}

func newPaidRig(t *testing.T) *paidRig {
	t.Helper()
	r := &paidRig{t: t, root: tfaRepoRoot(t), logs: captureTFALog(t), trace: filepath.Join(t.TempDir(), "python.log")}
	site := t.TempDir()
	if err := os.WriteFile(filepath.Join(site, "sitecustomize.py"), []byte(paidPythonSite), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PYTHONPATH", site)
	t.Setenv("PAID_TEST_LOG", r.trace)
	t.Setenv("PAID_TEST_FAULT", "")
	t.Setenv(anthropicTestEntryLimitEnv, "1")
	e, stub := newTFAAPIEnv(t)
	g := newTFAEnv(t, e.store, []StrategyConfig{trConfig()})
	g.ss.feedbackAnalysisAdapters = tradeFeedbackProductionAdapters(g.ss)
	r.stub, r.db, r.engines = stub, e.store.primary(), map[string]*tfaEnv{supportJobEnginePython: e, supportJobEngineGo: g}
	for _, env := range r.engines {
		env.mgr.shutdown()
		env.mgr = startTradeFeedbackAnalysisForTest(t, env, runTradeFeedbackValidator)
	}
	t.Chdir(r.root)
	e.seedDefault()
	e.saveMark(trSID, "pos-a", "mark < \u2028 é")
	r.row = tfaLatestRecord(t, r.db, trSID).RowID
	r.configure(300)
	return r
}

func (r *paidRig) configure(timeoutS int) {
	for engine, env := range r.engines {
		cfg := tfaAPIConfig("claude-opus-5-5", "xhigh")
		cfg.TradeFeedbackAnalysis.TimeoutS, cfg.SupportJobs = &timeoutS, &SupportJobsConfig{ModelCalls: engine}
		env.ss.SetConfigContext("", cfg)
	}
}

func (r *paidRig) run(engines ...string) (views map[string]tradeFeedbackAnalysisView, sends map[string][]tfaAPIStubRequest) {
	r.t.Helper()
	before, ids := len(r.stub.calls()), map[string]string{}
	for _, engine := range engines {
		ids[engine] = tfaRequestID(r.t, r.engines[engine].submit(trSID, `{"provider":"anthropic_api"}`, nil))
	}
	views, sends = map[string]tradeFeedbackAnalysisView{}, map[string][]tfaAPIStubRequest{}
	for _, engine := range engines {
		views[engine] = r.engines[engine].waitTerminalWithin(trSID, ids[engine], 120*time.Second)
		suffix := " " + ids[engine] + ": " + views[engine].Status + "; engine=" + engine + "\n"
		for deadline := time.Now().Add(5 * time.Second); !strings.Contains(r.logs.String(), suffix); time.Sleep(50 * time.Millisecond) {
			if time.Now().After(deadline) {
				r.t.Errorf("the log has no outcome line %q", suffix)
				break
			}
		}
	}
	for _, call := range r.stub.calls()[before:] {
		sends[call.Engine] = append(sends[call.Engine], call)
	}
	return views, sends
}

func (r *paidRig) launches(engineArg string) (argv [][]string) {
	r.t.Helper()
	raw, err := os.ReadFile(r.trace)
	if err != nil && !os.IsNotExist(err) {
		r.t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var args []string
		if json.Unmarshal([]byte(line), &args) == nil && slices.Contains(args, engineArg) {
			argv = append(argv, args)
		}
	}
	return argv
}

func paidReply(change func(reply map[string]any)) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		reply := map[string]any{"type": "message", "model": "claude-stub", "stop_reason": "end_turn", "usage": map[string]any{"input_tokens": 12, "output_tokens": 3}}
		change(reply)
		_ = json.NewEncoder(w).Encode(reply)
	}
}

func paidText(text string) []any { return []any{map[string]any{"type": "text", "text": text}} }

func paidEscape(text, form string) string {
	var out strings.Builder
	for _, c := range text {
		fmt.Fprintf(&out, form, c)
	}
	return out.String()
}

const paidUsage = `{"calls":1,"input_tokens":12,"output_tokens":3}`

func paidMarksEnginesAgree(t *testing.T) {
	r := newPaidRig(t)
	both := []string{supportJobEnginePython, supportJobEngineGo}
	valid := tfaAPIResult(r.row, "")
	summary := func(text string) string { return strings.Replace(valid, "entries were late", text, 1) }
	prompts, err := paidAnalysisPrompts()
	if err != nil {
		t.Fatal(err)
	}
	status := func(code int, message string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", r.stub.srv.URL+"/moved")
			w.WriteHeader(code)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": message}})
		}
	}
	stop := func(reason string) http.HandlerFunc {
		return paidReply(func(reply map[string]any) { reply["stop_reason"], reply["content"] = reason, paidText(valid) })
	}
	cases := []struct {
		name, status, want, usage string
		reply                     http.HandlerFunc
		engines                   []string
		check                     func(v tradeFeedbackAnalysisView) bool
	}{
		{name: "valid", status: tradeFeedbackAnalysisOK, usage: paidUsage, reply: paidReply(func(reply map[string]any) { reply["content"] = paidText(valid) }),
			check: func(v tradeFeedbackAnalysisView) bool { return v.ModelVerification == "service reported claude-stub" }},
		{name: "fenced", status: tradeFeedbackAnalysisOK, usage: paidUsage, reply: paidReply(func(reply map[string]any) {
			reply["content"], reply["model"] = paidText("\u2028```json\r\n"+valid+"\u0085 ``` \x1c"), " "+strings.Repeat("é", 200)
		}), check: func(v tradeFeedbackAnalysisView) bool {
			return v.ModelVerification == "service reported "+strings.Repeat("é", 64) && strings.HasPrefix(string(v.Result), "{")
		}},
		{name: "invalid", status: tradeFeedbackAnalysisInvalid, usage: `{"calls":1,"input_tokens":0,"output_tokens":0}`, reply: paidReply(func(reply map[string]any) {
			delete(reply, "model")
			reply["content"], reply["usage"] = paidText(tfaAPIResult(999999, "")), map[string]any{"input_tokens": -4, "output_tokens": json.RawMessage("1e3")}
		}), check: func(v tradeFeedbackAnalysisView) bool {
			return v.ModelVerification == "the service reported no model id"
		}},
		{name: "prose", status: tradeFeedbackAnalysisInvalid, usage: paidUsage, reply: paidReply(func(reply map[string]any) { reply["content"] = paidText("```\nno fence end") })},
		{name: "over 512 KiB", status: tradeFeedbackAnalysisInvalid, want: "the result is larger than 524288 bytes", usage: paidUsage, reply: paidReply(func(reply map[string]any) {
			reply["content"] = paidText(summary(strings.Repeat("x", 512<<10)))
		})},
		{name: "literal key", status: tradeFeedbackAnalysisOK, usage: paidUsage, reply: paidReply(func(reply map[string]any) {
			reply["content"], reply["model"] = paidText(summary("the key "+tfaAPISecret)), strings.Repeat("m", 110)+tfaAPISecret
		}), check: func(v tradeFeedbackAnalysisView) bool {
			return strings.Contains(string(v.Result), "the key [redacted]") && v.ModelVerification == "service reported "+strings.Repeat("m", 110)+"[redacted]"
		}},
		{name: "escaped key", status: tradeFeedbackAnalysisOK, usage: paidUsage, reply: paidReply(func(reply map[string]any) {
			reply["content"], reply["model"] = paidText(summary("the key "+paidEscape(tfaAPISecret, `\u%04X`))), paidEscape(tfaAPISecret, `\\u%04x`)
		}), check: func(v tradeFeedbackAnalysisView) bool {
			return strings.Contains(string(v.Result), "the key [redacted]") && v.ModelVerification == "service reported [redacted]"
		}},
		{name: "nested key", status: tradeFeedbackAnalysisFailed, want: "provider: " + paidAnalysisAnswerWithheld, usage: paidUsage, reply: paidReply(func(reply map[string]any) {
			reply["content"] = paidText(summary(paidEscape(tfaAPISecret, `\u005cu%04x`)))
		})},
		{name: "401", status: tradeFeedbackAnalysisFailed, want: "API HTTP 401: " + strings.Repeat("y", 250) + "[redacted]", reply: status(401, strings.Repeat("y", 250)+paidEscape(tfaAPISecret, `\u%04x`))},
		{name: "429", status: tradeFeedbackAnalysisFailed, want: "API HTTP 429: slow down", reply: status(429, "slow down")},
		{name: "500", status: tradeFeedbackAnalysisFailed, want: "API HTTP 500: broken", reply: status(500, "broken")},
		{name: "redirect", status: tradeFeedbackAnalysisFailed, want: "API HTTP 307: moved", reply: status(307, "moved")},
		{name: "refusal", status: tradeFeedbackAnalysisFailed, want: "model refused (category: unspecified)", usage: paidUsage, reply: stop("refusal"), engines: both[1:]},
		{name: "cut off", status: tradeFeedbackAnalysisFailed, want: "reply cut off at max_tokens=32000", usage: paidUsage, reply: stop("max_tokens"), engines: both[1:]},
		{name: "other stop", status: tradeFeedbackAnalysisFailed, want: "unexpected stop_reason", usage: paidUsage, reply: stop("pause_turn")},
		{name: "empty", status: tradeFeedbackAnalysisFailed, want: "empty completion", usage: paidUsage, reply: paidReply(func(reply map[string]any) { reply["content"] = []any{} })},
		{name: "oversized reply", status: tradeFeedbackAnalysisFailed, want: "API reply is larger than 4194304 bytes", reply: paidReply(func(reply map[string]any) {
			reply["content"], reply["padding"] = paidText(valid), strings.Repeat("x", 4<<20)
		})},
		{name: "malformed reply", status: tradeFeedbackAnalysisFailed, reply: func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `{"stop_reason":`) }},
		{name: "disconnect", status: tradeFeedbackAnalysisFailed, reply: func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }},
	}
	for _, c := range cases {
		r.stub.answer(c.reply)
		engines := c.engines
		if engines == nil {
			engines = both
		}
		views, sends := r.run(engines...)
		for _, engine := range engines {
			v := views[engine]
			if len(sends[engine]) != 1 || v.Status != c.status || !strings.Contains(v.Error, c.want) || string(v.Usage) != c.usage || c.check != nil && !c.check(v) {
				t.Errorf("%s on %s: %d requests, %s %q, usage %q, %q, result %.300s", c.name, engine, len(sends[engine]), v.Status, v.Error, v.Usage, v.ModelVerification, v.Result)
				continue
			}
			bundle, _, _ := tfaStoredRow(t, r.db, v.RequestID, v.Status)
			if body := sends[engine][0].Body; body["system"] != prompts.TradeMarks || body["messages"].([]any)[0].(map[string]any)["content"] != bundle {
				t.Errorf("%s on %s did not send the generated prompt and the stored bundle", c.name, engine)
			}
		}
		if t.Failed() || len(engines) != 2 {
			continue
		}
		python, engine := sends[both[0]][0], sends[both[1]][0]
		if !maps.Equal(python.Headers, engine.Headers) || python.Path != engine.Path || !reflect.DeepEqual(python.Body, engine.Body) {
			t.Errorf("%s: the requests differ\nPython %v %v\nGo     %v %v", c.name, python.Headers, python.Body, engine.Headers, engine.Body)
		}
		a, b := views[both[0]], views[both[1]]
		if string(a.Result) != string(b.Result) || a.ResultText != b.ResultText || string(a.Validation) != string(b.Validation) || a.ModelVerification != b.ModelVerification || !reflect.DeepEqual(a.Research, b.Research) {
			t.Errorf("%s: the stored results differ\nPython %+v\nGo     %+v", c.name, a, b)
		}
		t.Logf("%s: %s; Python %q, Go %q", c.name, a.Status, a.Error, b.Error)
	}
	for _, call := range r.stub.calls() {
		if call.Path != "/v1/messages" {
			t.Errorf("the redirect target got a request at %s", call.Path)
		}
	}

	r.stub.answer(nil)
	r.stub.set("block", valid)
	r.configure(16)
	t.Setenv("PAID_TEST_FAULT", "delay")
	views, sends := r.run(both...)
	limit := regexpAfter(views[both[1]].Error, "the API call timed out after ")
	argv := r.launches("--timeout-s")
	python, _ := strconv.ParseFloat(argv[len(argv)-1][slices.Index(argv[len(argv)-1], "--timeout-s")+1], 64)
	for _, engine := range both {
		if views[engine].Status != tradeFeedbackAnalysisFailed || len(views[engine].Usage) != 0 || len(sends[engine]) != 1 {
			t.Errorf("a held call on %s after a slow check: %d requests, %+v", engine, len(sends[engine]), views[engine])
		}
	}
	if limit <= 0 || limit > 10*time.Second || python <= 0 || python > 10 {
		t.Errorf("a check of 2 s left %s for Go and %.3f s for Python of a 12 s budget: %q", limit, python, views[both[1]].Error)
	}

	zero := func(name, want string, engines ...string) {
		t.Helper()
		views, sends := r.run(engines...)
		for _, engine := range engines {
			if v := views[engine]; len(sends) != 0 || v.Status != tradeFeedbackAnalysisFailed || !strings.Contains(v.Error, want) || !strings.Contains(v.Error, paidAnalysisNotCalled) || len(v.Usage) != 0 {
				t.Errorf("%s on %s: %d requests, %s %q usage %s", name, engine, len(sends), v.Status, v.Error, v.Usage)
			}
		}
	}
	r.stub.set("ok", valid)
	r.configure(2)
	t.Setenv("PAID_TEST_FAULT", "hang")
	zero("a hung checker", "readiness check: ", both...)
	r.configure(300)
	t.Setenv("PAID_TEST_FAULT", "missing")
	zero("a missing dependency", "readiness check: ", both...)
	t.Setenv("PAID_TEST_FAULT", "validator")
	views, sends = r.run(both...)
	for _, engine := range both {
		if v := views[engine]; len(sends[engine]) != 1 || v.Status != tradeFeedbackAnalysisFailed || !strings.HasPrefix(v.Error, "validator: ") || string(v.Usage) != `{"calls":1,"input_tokens":1200,"output_tokens":300}` {
			t.Errorf("a validator that fails after the call on %s: %d requests, %s %q usage %s", engine, len(sends[engine]), v.Status, v.Error, v.Usage)
		}
	}
	t.Setenv("PAID_TEST_FAULT", "")

	tree := paidScriptTree(t, r.root)
	t.Chdir(tree)
	schema := filepath.Join(tree, "shared_scripts", "schemas", "trade_feedback_analysis.schema.json")
	raw, err := os.ReadFile(schema)
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range []struct{ name, text, want string }{
		{"a changed schema", strings.Replace(string(raw), `"max_result_bytes": 524288`, `"max_result_bytes": 524287`, 1), "the prompt in this scheduler binary differs"},
		{"an unusable schema", strings.Replace(string(raw), `"type": "object"`, `"type": 5`, 1), "readiness check: "},
	} {
		if err := os.Remove(schema); err != nil || change.text == string(raw) {
			t.Fatalf("%s: %v", change.name, err)
		}
		if err := os.WriteFile(schema, []byte(change.text), 0o600); err != nil {
			t.Fatal(err)
		}
		zero(change.name, change.want, supportJobEngineGo)
	}
	if err := os.Remove(filepath.Join(tree, tradeFeedbackValidatorScript)); err != nil {
		t.Fatal(err)
	}
	zero("a missing checker", "readiness check: ", both...)
	t.Chdir(r.root)

	rows, calls := tfaAnalysisRows(t, r.db), len(r.stub.calls())
	refuse := func(name, want string) {
		t.Helper()
		for engine, env := range r.engines {
			if rec := env.submit(trSID, `{"provider":"anthropic_api"}`, nil); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), want) || strings.Contains(rec.Body.String(), tfaAPISecret) {
				t.Errorf("%s on %s = %d %s", name, engine, rec.Code, rec.Body.String())
			}
		}
	}
	t.Setenv(tradeFeedbackAPIKeyEnv, tfaAPISecret+"\n")
	refuse("a key with a line end", "holds a character that a request header cannot carry; nothing was started")
	t.Setenv(tradeFeedbackAPIKeyEnv, tfaAPISecret)
	r.engines[supportJobEnginePython].saveMark(trSID, "pos-a", "my key is "+tfaAPISecret)
	refuse("a mark that holds the key", "the analysis bundle holds the value of ANTHROPIC_API_KEY")
	if after := tfaAnalysisRows(t, r.db); !maps.Equal(rows, after) || len(r.stub.calls()) != calls {
		t.Errorf("refused admissions wrote %v after %v and sent %d requests", after, rows, len(r.stub.calls())-calls)
	}
	if n := rows[tradeFeedbackAnalysisAccepted]; n != rows[tradeFeedbackAnalysisOK]+rows[tradeFeedbackAnalysisInvalid]+rows[tradeFeedbackAnalysisFailed] {
		t.Errorf("rows %v: a request has no outcome or two", rows)
	}
	for name, text := range map[string]string{"stored rows": tfaAllAnalysisText(t, r.db), "log": r.logs.String(),
		"history": r.engines[supportJobEngineGo].do(http.MethodGet, r.engines[supportJobEngineGo].analysesURL(trSID), nil, tfaAuth).Body.String()} {
		if name != "history" && strings.Contains(text, tfaAPISecret) || modelCallKeyRemains(strings.ReplaceAll(text, "my key is "+tfaAPISecret, "")) {
			t.Errorf("the %s hold the API key", name)
		}
	}
}

func regexpAfter(text, prefix string) time.Duration {
	_, rest, _ := strings.Cut(text, prefix)
	rest, _, _ = strings.Cut(rest, " ")
	d, _ := time.ParseDuration(strings.TrimRight(rest, ":;"))
	return d
}

func paidScriptTree(t *testing.T, root string) string {
	t.Helper()
	tree := t.TempDir()
	link := func(dir string, real ...string) {
		if err := os.MkdirAll(filepath.Join(tree, dir), 0o700); err != nil {
			t.Fatal(err)
		}
		entries, err := os.ReadDir(filepath.Join(root, dir))
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if name := filepath.Join(dir, entry.Name()); !slices.Contains(real, name) {
				if err := os.Symlink(filepath.Join(root, name), filepath.Join(tree, name)); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	link(".", "shared_scripts")
	link("shared_scripts", "shared_scripts/schemas")
	link("shared_scripts/schemas")
	return tree
}

func paidImprovementEnginesAgree(t *testing.T, e *siaEnv, stub *tfaAPIStub, first *improvementRequest, result string) {
	site := t.TempDir()
	if err := os.WriteFile(filepath.Join(site, "sitecustomize.py"), []byte(paidPythonSite), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PYTHONPATH", site)
	config, err := os.ReadFile(e.configPath)
	if err != nil {
		t.Fatal(err)
	}
	five, model := 5, "claude-opus-5-5"
	run := func(engine string, during func(), want ...string) (*improvementRequest, []tfaAPIStubRequest) {
		t.Helper()
		e.ss.SetConfigContext(e.configPath, &Config{Strategies: e.cfgs, SupportJobs: &SupportJobsConfig{ModelCalls: engine},
			StrategyImprovementAnalysis: &StrategyImprovementAnalysisConfig{MinClosedTrades: &five, APIModel: &model}})
		before := len(stub.calls())
		id := siaRequestID(t, e.submit())
		if during != nil {
			during()
		}
		req := e.waitStatus(id, want...)
		if err := os.WriteFile(e.configPath, config, 0o600); err != nil {
			t.Fatal(err)
		}
		return req, stub.calls()[before:]
	}
	done := []string{improvementRanked, improvementInvalid, improvementFailed}

	stub.set("ok", result)
	second, sends := run(supportJobEngineGo, nil, done...)
	python, engine := stub.calls()[0], sends[0]
	if len(sends) != 1 || python.Engine != supportJobEnginePython || engine.Engine != supportJobEngineGo || !maps.Equal(python.Headers, engine.Headers) || python.Path != engine.Path || !reflect.DeepEqual(python.Body, engine.Body) {
		t.Errorf("%d Go requests; Python %+v\nGo %+v", len(sends), python, engine)
	}
	prompts, err := paidAnalysisPrompts()
	if err != nil {
		t.Fatal(err)
	}
	var bundle string
	if err := e.store.primary().db.QueryRow(`SELECT bundle_json FROM strategy_improvement_events WHERE request_id = ? AND event_kind = ?`, second.Accepted.RequestID, improvementAccepted).Scan(&bundle); err != nil {
		t.Fatal(err)
	}
	if engine.Body["system"] != prompts.Improvement || engine.Body["messages"].([]any)[0].(map[string]any)["content"] != bundle {
		t.Error("the request does not hold the generated prompt and the stored bundle")
	}
	a, b := first.Outcome, second.Outcome
	if a.PayloadJSON != b.PayloadJSON || a.UsageJSON != b.UsageJSON || a.ModelVerification != b.ModelVerification || a.Model != b.Model || a.SpecSHA256 != b.SpecSHA256 ||
		!slices.Equal(siaKinds(t, e.store.primary(), a.RequestID), siaKinds(t, e.store.primary(), b.RequestID)) {
		t.Errorf("the stored outcomes differ\nPython %+v\nGo     %+v", a, b)
	}

	change := func() {
		if err := os.WriteFile(e.configPath, append([]byte(" "), config...), 0o600); err != nil {
			t.Error(err)
		}
	}
	const usage = `{"calls":1,"input_tokens":1200,"output_tokens":300}`
	for _, engine := range []string{supportJobEnginePython, supportJobEngineGo} {
		stub.set("ok", `{"summary":"`+strings.Repeat("x", 300000)+`","confidence":"low","proposals":[]}`)
		if req, sends := run(engine, nil, done...); req.Outcome.Kind != improvementInvalid || req.Outcome.UsageJSON != usage || len(sends) != 1 || !strings.Contains(req.Outcome.PayloadJSON, "the result is larger than 262144 bytes") {
			t.Errorf("an answer over 256 KiB on %s: %d requests, %s %q", engine, len(sends), req.Outcome.Kind, req.Outcome.Error)
		}
		stub.set("block", result)
		for len(stub.received) > 0 {
			<-stub.received
		}
		stub.mu.Lock()
		stub.release = make(chan struct{})
		stub.mu.Unlock()
		req, sends := run(engine, func() {
			<-stub.received
			change()
			stub.unblock()
		}, done...)
		if req.Outcome.Kind != improvementFailed || req.Outcome.UsageJSON != usage || len(sends) != 1 || req.Outcome.Error != "validator: the config changed after the analysis was admitted; the result was not validated" {
			t.Errorf("a config changed during the call on %s: %d requests, %s %q usage %s", engine, len(sends), req.Outcome.Kind, req.Outcome.Error, req.Outcome.UsageJSON)
		}
		stub.set("ok", result)
		t.Setenv("PAID_TEST_FAULT", "delay")
		if req, sends := run(engine, change, done...); req.Outcome.Kind != improvementFailed || req.Outcome.UsageJSON != "" || len(sends) != 0 || !strings.Contains(req.Outcome.Error, "readiness check: the config changed after the analysis was admitted; the model was not called") {
			t.Errorf("a stale config at the check on %s: %d requests, %s %q", engine, len(sends), req.Outcome.Kind, req.Outcome.Error)
		}
		t.Setenv("PAID_TEST_FAULT", "")
	}
	for mode, want := range map[string]string{"refusal": usage, "echo": ""} {
		stub.set(mode, "")
		if req, sends := run(supportJobEngineGo, nil, done...); req.Outcome.Kind != improvementFailed || req.Outcome.UsageJSON != want || len(sends) != 1 || strings.Contains(req.Outcome.Error, tfaAPISecret) {
			t.Errorf("the reply %s: %d requests, %s %q usage %s", mode, len(sends), req.Outcome.Kind, req.Outcome.Error, req.Outcome.UsageJSON)
		}
	}
	t.Setenv(tradeFeedbackAPIKeyEnv, tfaAPISecret+" ")
	if rec := e.submit(); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "holds a character that a request header cannot carry; nothing was started") {
		t.Errorf("a key with a space = %d %s", rec.Code, rec.Body.String())
	}
	if n, err := e.store.primary().pendingImprovementOutcomes("paper"); n != 0 || err != nil {
		t.Errorf("%d requests have no outcome: %v", n, err)
	}
}

func paidAnalysesUseOnlyTheProxy(t *testing.T) {
	root := tfaRepoRoot(t)
	e, stub := newTFAAPIEnv(t)
	e.mgr.shutdown()
	e.mgr = startTradeFeedbackAnalysisForTest(t, e, runTradeFeedbackValidator)
	e.seedDefault()
	e.saveMark(trSID, "pos-a", "mark")
	stub.set("ok", tfaAPIResult(tfaLatestRecord(t, e.store.primary(), trSID).RowID, ""))
	tradeFeedbackAPIURLOverride, anthropicTestUseProductionURL = "", true
	t.Cleanup(func() { anthropicTestUseProductionURL = false })
	ca := newEgressTestCA(t)
	site := httptest.NewUnstartedServer(http.HandlerFunc(stub.handle))
	site.TLS = &tls.Config{Certificates: []tls.Certificate{ca.leaf(t, "api.anthropic.com")}}
	site.StartTLS()
	t.Cleanup(site.Close)
	dir := t.TempDir()
	for name, text := range map[string][]byte{"sitecustomize.py": []byte(paidPythonSite), "ca.pem": egressPEM(ca)} {
		if err := os.WriteFile(filepath.Join(dir, name), text, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PYTHONPATH", dir)
	t.Setenv("PAID_TEST_CA", filepath.Join(dir, "ca.pem"))
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("https_proxy", "")
	t.Setenv("ALL_PROXY", "http://127.0.0.1:9")
	t.Chdir(root)
	sentinel := egressSentinel(t)
	for _, engine := range []string{supportJobEnginePython, supportJobEngineGo} {
		for name, forward := range map[string]string{"open": site.Listener.Addr().String(), "refused": "127.0.0.1:9"} {
			proxy := startEgressTestProxy(t, "http", egressTestUser, sentinel, forward, nil)
			installTestEgress(t, proxy.url("localhost"), ca.pool, nil)
			cfg := tfaAPIConfig("claude-opus-5-5", "high")
			cfg.SupportJobs = &SupportJobsConfig{ModelCalls: engine}
			e.ss.SetConfigContext("", cfg)
			before := len(stub.calls())
			v := e.waitTerminalWithin(trSID, tfaRequestID(t, e.submit(trSID, `{"provider":"anthropic_api"}`, nil)), 60*time.Second)
			sends, records := stub.calls()[before:], proxy.records()
			if name == "open" && (v.Status != tradeFeedbackAnalysisOK || len(sends) != 1 || sends[0].Engine != engine || sends[0].APIKey != tfaAPISecret) ||
				name == "refused" && (v.Status != tradeFeedbackAnalysisFailed || len(sends) != 0 || len(v.Usage) != 0 || strings.Contains(v.Error, sentinel)) {
				t.Errorf("%s with the proxy %s: %d requests, %s %q", engine, name, len(sends), v.Status, v.Error)
			}
			if len(records) != 1 || records[0].Target != "api.anthropic.com:443" || !records[0].AuthOK {
				t.Errorf("%s with the proxy %s used the targets %+v", engine, name, records)
			}
		}
	}
}
