package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

const siaToken = "sia-status-token-for-tests"

var (
	siaAuth   = map[string]string{"Authorization": "Bearer " + siaToken, "Content-Type": "application/json"}
	siaCutoff = time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	siaBase   = time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
)

func siaAt(hours float64) time.Time {
	return siaBase.Add(time.Duration(hours * float64(time.Hour)))
}

type siaProvider struct {
	mu      sync.Mutex
	calls   int
	result  string
	block   chan struct{}
	started chan string
	err     error
}

func (p *siaProvider) Available() (bool, string) { return true, "" }

func (p *siaProvider) Prepare(tradeFeedbackAnalysisSubmit, *tradeFeedbackBundleBuild) (tradeFeedbackAdmission, *tradeReviewError) {
	return tradeFeedbackAdmission{}, nil
}

func (p *siaProvider) Run(ctx context.Context, job *tradeFeedbackAnalysisJob) (tradeFeedbackProviderOutput, error) {
	p.mu.Lock()
	p.calls++
	result, block, started, err := p.result, p.block, p.started, p.err
	p.mu.Unlock()
	if started != nil {
		started <- job.RequestID
	}
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return tradeFeedbackProviderOutput{}, ctx.Err()
		}
	}
	return tradeFeedbackProviderOutput{Result: json.RawMessage(result), Model: job.Admission.Model, ModelVerification: "stub"}, err
}

func (p *siaProvider) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

func siaResult(ids ...string) string {
	var props []map[string]interface{}
	for _, id := range ids {
		props = append(props, map[string]interface{}{"strategy_id": id, "loss_source": "exit_quality",
			"change":    map[string]interface{}{"surface": "open", "param": "fast_period", "values": []int{4, 5}},
			"evidence":  []string{improvementEvidenceKey(id, attributionGroupExitReason, "signal")},
			"rationale": "<img src=x onerror=alert(1)> exits give back gains"})
	}
	if props == nil {
		props = []map[string]interface{}{}
	}
	raw, _ := json.Marshal(map[string]interface{}{"summary": "exits leak", "confidence": "medium", "proposals": props})
	return string(raw)
}

func siaStubValidator(configPath, digest string) tradeFeedbackValidator {
	return func(ctx context.Context, bundle []byte, result json.RawMessage, timeout time.Duration) ([]byte, string, error) {
		var text string
		if err := json.Unmarshal(result, &text); err == nil {
			result = json.RawMessage(text)
		}
		var r struct {
			Summary   string `json:"summary"`
			Proposals []struct {
				StrategyID string          `json:"strategy_id"`
				LossSource string          `json:"loss_source"`
				Change     json.RawMessage `json:"change"`
				Evidence   []string        `json:"evidence"`
				Rationale  string          `json:"rationale"`
			} `json:"proposals"`
		}
		if err := json.Unmarshal(result, &r); err != nil || r.Summary == "bad" {
			out, _ := json.Marshal(map[string]interface{}{"outcome": "invalid", "reasons": []string{"refused by the stub"}, "proposals": []interface{}{}, "overrides": map[string]interface{}{}})
			return out, tradeFeedbackAnalysisInvalid, nil
		}
		props := []map[string]interface{}{}
		overrides := map[string]interface{}{}
		for i, p := range r.Proposals {
			props = append(props, map[string]interface{}{"index": i, "strategy_id": p.StrategyID, "loss_source": p.LossSource, "surface": "open",
				"param": "fast_period", "values": []int{4, 5}, "dimension": "open", "candidates": 3, "incumbent": 3,
				"evidence": p.Evidence, "rationale": p.Rationale})
			overrides[p.StrategyID] = map[string]interface{}{"params": map[string]interface{}{"fast_period": []int{4, 5}}, "freeze": []string{"slow_period"}}
		}
		out, _ := json.Marshal(map[string]interface{}{"outcome": "ok", "reasons": []string{}, "config_sha256": digest, "summary": r.Summary,
			"confidence": "medium", "proposals": props, "overrides": overrides})
		return out, tradeFeedbackAnalysisOK, nil
	}
}

func siaAllowlist(digest string, ids []string, cutoff time.Time) *improvementAllowlist {
	start := formatTime(cutoff)
	mid := formatTime(cutoff.Add(90 * 24 * time.Hour))
	out := &improvementAllowlist{Schema: improvementAllowlistSchema, ConfigSHA256: digest, EvidenceCutoff: start,
		ScoringWindows: map[string][]*string{"is": {&start, &mid}, "oos": {&mid, nil}}, Stage2Windows: []string{"is", "oos"},
		MaxValues: 16, MaxCandidates: 64, Strategies: map[string]improvementAllowlistStrategy{}}
	for _, id := range ids {
		out.Strategies[id] = improvementAllowlistStrategy{OK: true, Dimensions: map[string]improvementDimensionSupport{
			"open": {Supported: true, Status: "supported", Tunables: []improvementTunable{{Surface: "open", Param: "fast_period", Type: "int", Incumbent: json.RawMessage("3")}}},
			"exit": {Supported: false, Status: "unsupported", Reason: "unsupported_exit_family:none", Tunables: []improvementTunable{}},
			"gate": {Supported: false, Status: "unsupported", Reason: "unsupported_gate_off", Tunables: []improvementTunable{}},
		}}
	}
	return out
}

type siaRunner struct {
	mu      sync.Mutex
	calls   int
	values  map[string][]float64
	fail    error
	block   chan struct{}
	started chan string
}

func (r *siaRunner) run(ctx context.Context, job tuningRunJob) error {
	r.mu.Lock()
	r.calls++
	values, fail, block, started := r.values, r.fail, r.block, r.started
	r.mu.Unlock()
	if started != nil {
		started <- job.ID
	}
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if fail != nil {
		return fail
	}
	var strategies []interface{}
	for _, id := range job.Spec.StrategyIDs {
		rows := []interface{}{map[string]interface{}{"key": "baseline", "verdict": "baseline", "params": map[string]interface{}{"fast_period": 3}}}
		vals := values[id]
		if vals == nil {
			vals = []float64{1.5, 1.5}
		}
		for i, v := range vals {
			key := fmt.Sprintf("cand_%d", i)
			rows = append(rows, map[string]interface{}{"key": key, "verdict": "survivor", "params": map[string]interface{}{"fast_period": 4 + i},
				"patch":            map[string]interface{}{"strategy_id": id, "open_strategy": map[string]interface{}{"name": "momentum", "params": map[string]interface{}{"fast_period": 4 + i}}, "param_changes": map[string]interface{}{"fast_period": 4 + i}},
				"limitations":      []string{"stub"},
				"improvement_rank": map[string]interface{}{"schema": improvementRankSchema, "complete": true, "value": v, "unit": "percentage_points", "cells": []interface{}{}, "problems": []string{}}})
		}
		strategies = append(strategies, map[string]interface{}{"strategy_id": id, "dimension": "open", "status": "ranked", "ranked": rows})
	}
	return writeTuningJSON(filepath.Join(job.RunDir, tuningRunResultsFile), map[string]interface{}{
		"schema_version": 4, "tool": "tune_live", "config_digest": job.Spec.ExpectedConfigSHA256, "strategies": strategies})
}

func (r *siaRunner) callCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

type siaEnv struct {
	t          *testing.T
	dir        string
	configPath string
	cfgs       []StrategyConfig
	store      *StateStore
	ss         *StatusServer
	lane       *tradeFeedbackAnalysisManager
	tuning     *tuningRunManager
	svc        *strategyImprovementService
	provider   *siaProvider
	runner     *siaRunner
	metaCalls  int
	metaMu     sync.Mutex
	cutoff     time.Time
	cancel     context.CancelFunc
	retained   int
	real       bool
}

func siaConfigs() []StrategyConfig {
	return []StrategyConfig{
		{ID: "hl-a", Type: "perps", Platform: "hyperliquid", Symbol: "ETH", Timeframe: "1h", Args: []string{"momentum", "ETH", "1h", "--mode=paper"}},
		{ID: "hl-b", Type: "perps", Platform: "hyperliquid", Symbol: "ETH", Timeframe: "1h", Args: []string{"momentum", "ETH", "1h", "--mode=paper"}},
		{ID: "hl-c", Type: "perps", Platform: "hyperliquid", Symbol: "BTC", Timeframe: "1h", Args: []string{"momentum", "BTC", "1h", "--mode=paper"}},
		{ID: "opt-a", Type: "options", Platform: "deribit", Symbol: "BTC", Args: []string{"vol", "BTC", "1h", "--mode=paper"}},
	}
}

func siaWriteConfig(t *testing.T, path string, cfgs []StrategyConfig, extra map[string]interface{}) {
	t.Helper()
	var list []map[string]interface{}
	for _, sc := range cfgs {
		list = append(list, map[string]interface{}{"id": sc.ID, "type": sc.Type, "platform": sc.Platform, "args": sc.Args})
	}
	root := map[string]interface{}{"config_version": 17, "strategies": list}
	for k, v := range extra {
		root[k] = v
	}
	raw, _ := json.MarshalIndent(root, "", "  ")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func newSIAEnv(t *testing.T) *siaEnv {
	t.Helper()
	dir := t.TempDir()
	e := &siaEnv{t: t, dir: dir, configPath: filepath.Join(dir, "config.json"), cfgs: siaConfigs(), cutoff: siaCutoff,
		provider: &siaProvider{}, runner: &siaRunner{}}
	e.provider.result = siaResult("hl-a")
	siaWriteConfig(t, e.configPath, e.cfgs, nil)
	db, err := openStateDBFromTemplate(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	e.store = singleFileStore(db)
	return e
}

func (e *siaEnv) start() {
	e.t.Helper()
	state := NewAppState()
	for _, sc := range e.cfgs {
		state.Strategies[sc.ID] = NewStrategyState(sc)
	}
	e.ss = NewStatusServer(state, &sync.RWMutex{}, siaToken, e.cfgs, e.store)
	five := 5
	model := "claude-opus-5-5"
	e.ss.SetConfigContext(e.configPath, &Config{Strategies: e.cfgs, StrategyImprovementAnalysis: &StrategyImprovementAnalysisConfig{MinClosedTrades: &five, APIModel: &model}})
	if !e.real {
		e.ss.improvementMeta = func(ctx context.Context, path, digest string, ids []string) (*improvementAllowlist, error) {
			e.metaMu.Lock()
			e.metaCalls++
			e.metaMu.Unlock()
			return siaAllowlist(digest, ids, e.cutoff), nil
		}
		e.ss.improvementProviderOverride = e.provider
		e.ss.improvementValidatorOverride = siaStubValidator
	}
	e.ss.feedbackAnalysisAdapters = map[string]tradeFeedbackAnalysisAdapter{}
	e.lane = startTradeFeedbackAnalysis(e.ss, e.store, siaToken, tfaStubValidator)
	if e.lane == nil {
		e.t.Fatalf("lane: %s", e.ss.feedbackAnalysisDown)
	}
	mgr, err := newTuningRunManager(e.configPath, e.runner.run, e.retained)
	if err != nil {
		e.t.Fatal(err)
	}
	e.tuning = mgr
	e.ss.tuning = mgr
	e.svc = startStrategyImprovement(e.ss, e.store, mgr, e.lane)
	ctx, cancel := context.WithCancel(context.Background())
	e.cancel = cancel
	go mgr.run(ctx)
	e.t.Cleanup(e.stop)
}

func (e *siaEnv) stop() {
	if e.cancel != nil {
		e.cancel()
		e.cancel = nil
	}
	if e.svc != nil {
		e.svc.stop()
	}
	if e.lane != nil {
		e.lane.shutdown()
	}
}

func (e *siaEnv) seedPosition(id, pid string, open time.Time, gross float64) {
	e.t.Helper()
	s := attrSeeder{t: e.t, store: e.store}
	s.trade(id, withRef(attrOpen("ETH", pid, open, "buy", 2, 100, 0.1), 99.9, tradeReferenceSignalMark))
	s.trade(id, attrFunding("ETH", pid, open.Add(30*time.Minute), -0.05))
	s.trade(id, withRef(attrClose("ETH", pid, open.Add(time.Hour), "sell", 2, 100+gross/2, 0.1, gross), 100+gross/2+0.1, tradeReferenceSignalMark))
	s.diag(attrDiag(id, pid, "ETH", "long", open, open.Add(time.Hour), "signal", "ranging", 104))
}

func (e *siaEnv) seedEligible(id string, n int) {
	for i := 0; i < n; i++ {
		e.seedPosition(id, fmt.Sprintf("%s-p%d", id, i), siaAt(float64(i*5)), -1)
	}
}

func (e *siaEnv) do(method, target string, body []byte, hdr map[string]string) *httptest.ResponseRecorder {
	e.t.Helper()
	req := httptest.NewRequest(method, target, bytes.NewReader(body))
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	e.ss.handleAPIImprovementAnalyses(rec, req)
	return rec
}

func (e *siaEnv) list(view string) map[string]json.RawMessage {
	e.t.Helper()
	q := "/api/improvement-analyses?partition=paper"
	if view != "" {
		q += "&view=" + view
	}
	rec := e.do(http.MethodGet, q, nil, siaAuth)
	if rec.Code != http.StatusOK {
		e.t.Fatalf("list = %d: %s", rec.Code, rec.Body.String())
	}
	var out map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		e.t.Fatal(err)
	}
	return out
}

func (e *siaEnv) analyses() []improvementRequestView {
	e.t.Helper()
	var out []improvementRequestView
	if err := json.Unmarshal(e.list("history")["analyses"], &out); err != nil {
		e.t.Fatal(err)
	}
	return out
}

func (e *siaEnv) submit() *httptest.ResponseRecorder {
	return e.do(http.MethodPost, "/api/improvement-analyses?partition=paper", []byte(`{"provider":"anthropic_api"}`), siaAuth)
}

func siaRequestID(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	if rec.Code != http.StatusAccepted {
		t.Fatalf("submit = %d: %s", rec.Code, rec.Body.String())
	}
	var out struct {
		RequestID string `json:"request_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.RequestID == "" {
		t.Fatalf("decode submit: %v (%s)", err, rec.Body.String())
	}
	return out.RequestID
}

func (e *siaEnv) request(id string) *improvementRequest {
	e.t.Helper()
	req, err := e.store.primary().ReadImprovementRequest("paper", id)
	if err != nil {
		e.t.Fatal(err)
	}
	return req
}

func (e *siaEnv) waitStatus(id string, want ...string) *improvementRequest {
	e.t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	var last string
	for time.Now().Before(deadline) {
		req := e.request(id)
		last = improvementRequestStatus(req)
		for _, w := range want {
			if last == w {
				return req
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	e.t.Fatalf("analysis %s stayed %s, want %v", id, last, want)
	return nil
}

func siaKinds(t *testing.T, db *StateDB, requestID string) []string {
	t.Helper()
	rows, err := db.db.Query(`SELECT event_kind FROM strategy_improvement_events WHERE request_id = ? ORDER BY rowid`, requestID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			t.Fatal(err)
		}
		out = append(out, k)
	}
	return out
}

func siaFileSHA(t *testing.T, path string) string {
	t.Helper()
	d, err := tradeFeedbackConfigDigest(path)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func (e *siaEnv) build() *improvementBuild {
	e.t.Helper()
	b, rerr := e.ss.buildImprovementBundle(context.Background(), defaultPaperPartition, e.ss.currentImprovementSettings(), time.Time{})
	if rerr != nil {
		e.t.Fatalf("build: %d %s", rerr.Status, rerr.Msg)
	}
	return b
}

func siaExclusion(b *improvementBuild, id string) string {
	for _, x := range b.bundle.Exclusions {
		if x.StrategyID == id {
			return x.Reason
		}
	}
	return ""
}

func TestStrategyImprovementConfigLoadAndReload(t *testing.T) {
	sc := noEdgeHLStrategy("hl-eth", "momentum", "ETH", "1h", "--mode=paper")
	load := func(block interface{}) (*Config, error) {
		extra := map[string]interface{}{}
		if block != nil {
			extra[strategyImprovementConfigKey] = block
		}
		return LoadConfigReadOnly(writeNoEdgeConfigRoot(t, CurrentConfigVersion, extra, sc))
	}
	cfg, err := load(nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.strategyImprovementSettings(); got != (strategyImprovementSettings{TimeoutS: 600, MinClosedTrades: 30, MaxStrategies: 25, APIEffort: "high"}) {
		t.Fatalf("defaults = %+v", got)
	}
	cfg, err = load(map[string]interface{}{"timeout_s": 900, "min_closed_trades": 5, "max_strategies": 100, "api_model": "claude-opus-5-5", "api_effort": "xhigh"})
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.strategyImprovementSettings(); got != (strategyImprovementSettings{TimeoutS: 900, MinClosedTrades: 5, MaxStrategies: 100, APIModel: "claude-opus-5-5", APIEffort: "xhigh"}) {
		t.Fatalf("settings = %+v", got)
	}
	for _, block := range []interface{}{
		nil, "x", []int{1},
		map[string]interface{}{"timeout_s": 0}, map[string]interface{}{"timeout_s": 901}, map[string]interface{}{"timeout_s": 1.5},
		map[string]interface{}{"timeout_s": nil}, map[string]interface{}{"min_closed_trades": 4}, map[string]interface{}{"min_closed_trades": 1001},
		map[string]interface{}{"max_strategies": 0}, map[string]interface{}{"max_strategies": 101}, map[string]interface{}{"api_model": "claude opus"},
		map[string]interface{}{"api_model": nil}, map[string]interface{}{"api_effort": "extreme"}, map[string]interface{}{"api_key": "sk-x"},
	} {
		raw := map[string]interface{}{}
		if block != nil {
			raw[strategyImprovementConfigKey] = block
		} else {
			raw[strategyImprovementConfigKey] = json.RawMessage("null")
		}
		if _, err := LoadConfigReadOnly(writeNoEdgeConfigRoot(t, CurrentConfigVersion, raw, sc)); err == nil {
			t.Errorf("block %#v was accepted", block)
		}
	}

	e := newSIAEnv(t)
	e.seedEligible("hl-a", 5)
	e.start()
	if b := e.build(); len(b.eligible) != 1 || b.bundle.Settings.MinClosedTrades != 5 {
		t.Fatalf("eligible %v settings %+v", b.eligible, b.bundle.Settings)
	}
	six := 6
	model := "claude-opus-5-5"
	e.ss.SetConfigContext(e.configPath, &Config{Strategies: e.cfgs, StrategyImprovementAnalysis: &StrategyImprovementAnalysisConfig{MinClosedTrades: &six, APIModel: &model}})
	if b := e.build(); len(b.eligible) != 0 || siaExclusion(b, "hl-a") != improvementExInsufficient {
		t.Fatalf("after reload eligible %v exclusions %+v", b.eligible, b.bundle.Exclusions)
	}
}

func TestStrategyImprovementEventStore(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")
	db, err := OpenStateDB(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.Exec(`DROP TABLE strategy_improvement_events`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	db, err = OpenStateDB(path)
	if err != nil {
		t.Fatalf("reopen migrates: %v", err)
	}
	db.Close()
	db, err = OpenStateDB(path)
	if err != nil {
		t.Fatalf("second open is a no-op: %v", err)
	}
	defer db.Close()
	acc := &improvementEvent{Partition: "paper", RequestID: "sia-1", BundleSHA256: "b", BundleJSON: "{}", ConfigSHA256: "c"}
	if err := db.InsertImprovementAccepted(acc, nil); err != nil {
		t.Fatal(err)
	}
	if err := db.InsertImprovementAccepted(&improvementEvent{Partition: "live", RequestID: "sia-1", BundleSHA256: "b", BundleJSON: "{}"}, nil); err == nil {
		t.Fatal("one request id was accepted in two partitions of one file")
	}
	if _, err := db.AppendImprovementEvent(&improvementEvent{Partition: "live", RequestID: "sia-1", Kind: improvementFailed}, nil); err == nil {
		t.Fatal("an outcome crossed into another partition")
	}
	ok := &improvementEvent{Partition: "paper", RequestID: "sia-1", Kind: improvementOK, SpecSHA256: "s", PayloadJSON: `{"spec":{}}`}
	if ins, err := db.AppendImprovementEvent(ok, nil); err != nil || !ins {
		t.Fatalf("ok = %v %v", ins, err)
	}
	dup := *ok
	if ins, err := db.AppendImprovementEvent(&dup, nil); err != nil || ins {
		t.Fatalf("identical repeat = %v %v", ins, err)
	}
	if _, err := db.AppendImprovementEvent(&improvementEvent{Partition: "paper", RequestID: "sia-1", Kind: improvementFailed}, nil); err == nil {
		t.Fatal("a conflicting outcome was accepted")
	}
	if _, err := db.AppendImprovementEvent(&improvementEvent{Partition: "paper", RequestID: "sia-1", Kind: improvementTuningRequested, Attempt: 2}, nil); err == nil {
		t.Fatal("attempt 2 started before attempt 1")
	}
	if _, err := db.AppendImprovementEvent(&improvementEvent{Partition: "paper", RequestID: "sia-1", Kind: improvementTuningStarted, Attempt: 1, RunID: "r"}, nil); err == nil {
		t.Fatal("a start without a request was accepted")
	}
	if _, err := db.AppendImprovementEvent(&improvementEvent{Partition: "paper", RequestID: "sia-1", Kind: improvementTuningRequested, Attempt: 1}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := db.AppendImprovementEvent(&improvementEvent{Partition: "paper", RequestID: "sia-1", Kind: improvementTuningRequested, Attempt: 2}, nil); err == nil {
		t.Fatal("two attempts were active at once")
	}
	if _, err := db.AppendImprovementEvent(&improvementEvent{Partition: "paper", RequestID: "sia-1", Kind: improvementRanked, Attempt: 1}, nil); err == nil {
		t.Fatal("a ranking without a start was accepted")
	}
	if _, err := db.AppendImprovementEvent(&improvementEvent{Partition: "paper", RequestID: "sia-1", Kind: improvementTuningStarted, Attempt: 1, RunID: "r1"}, nil); err != nil {
		t.Fatal(err)
	}
	ranked := &improvementEvent{Partition: "paper", RequestID: "sia-1", Attempt: 1, RunID: "r1", PayloadJSON: "{}"}
	if _, err := db.AppendImprovementRanking(ranked, []improvementEvent{{StrategyID: "hl-a", SuggestionKey: "cand_0", PayloadJSON: "{}"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.AppendImprovementEvent(&improvementEvent{Partition: "paper", RequestID: "sia-1", Kind: improvementTuningFailed, Attempt: 1}, nil); err == nil {
		t.Fatal("an attempt ended twice")
	}
	rej := improvementEvent{Partition: "paper", RequestID: "sia-1", Kind: improvementRejected, Attempt: 1, StrategyID: "hl-a", SuggestionKey: "cand_0"}
	r1 := rej
	if ins, err := db.AppendImprovementEvent(&r1, nil); err != nil || !ins {
		t.Fatalf("reject = %v %v", ins, err)
	}
	r2 := rej
	if ins, err := db.AppendImprovementEvent(&r2, nil); err != nil || ins {
		t.Fatalf("repeat reject = %v %v", ins, err)
	}
	r3 := rej
	r3.SuggestionKey = "cand_9"
	if _, err := db.AppendImprovementEvent(&r3, nil); err == nil {
		t.Fatal("a reject of an unknown suggestion was accepted")
	}
	r4 := rej
	r4.Attempt = 2
	if _, err := db.AppendImprovementEvent(&r4, nil); err == nil {
		t.Fatal("a reject of a stale attempt was accepted")
	}
	if _, err := db.db.Exec(`UPDATE strategy_improvement_events SET error = 'x'`); err == nil {
		t.Fatal("update was allowed")
	}
	if _, err := db.db.Exec(`DELETE FROM strategy_improvement_events`); err == nil {
		t.Fatal("delete was allowed")
	}
	if _, err := db.db.Exec(`INSERT INTO strategy_improvement_events (partition, request_id, event_kind, created_at) VALUES ('paper', 'sia-none', 'ok', 'x')`); err == nil {
		t.Fatal("an event without an accepted request was inserted")
	}
	if _, err := db.db.Exec(`INSERT INTO strategy_improvement_events (partition, request_id, event_kind, created_at) VALUES ('paper:zz', 'sia-wrong', 'accepted', 'x')`); err != nil {
		t.Fatal(err)
	}
	db.Close()

	cfgPath := writeNoEdgeConfigRoot(t, CurrentConfigVersion, map[string]interface{}{"db_file": path},
		noEdgeHLStrategy("hl-a", "momentum", "ETH", "1h", "--mode=paper"))
	cfg, err := LoadConfigReadOnly(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	si, err := inspectStorageLayoutForConfig(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	addImprovementInspection(&si, cfg, openStateDBReadOnly)
	if si.OK() || !strings.Contains(strings.Join(si.Rejections, ";"), "sia-wrong") {
		t.Fatalf("inspection did not reject the wrong-file row: %+v", si.Rejections)
	}
}

func TestStrategyImprovementSplitPartitions(t *testing.T) {
	dir := t.TempDir()
	mk := func(id, src, mode string) StrategyConfig {
		return StrategyConfig{ID: id, PaperSource: src, Type: "perps", Platform: "hyperliquid", Symbol: "ETH", Timeframe: "1h",
			Args: []string{"momentum", "ETH", "1h", "--mode=" + mode}}
	}
	cfg := &Config{DBFile: filepath.Join(dir, "live.db"), PaperDBFile: filepath.Join(dir, "paper.db"),
		PaperSources: []PaperSourceConfig{{ID: "s1", DBFile: filepath.Join(dir, "s1.db")}},
		Strategies:   []StrategyConfig{mk("live-a", "", "live"), mk("paper-a", "", "paper"), mk("s1-a", "s1", "paper")}}
	store := openSplitStore(t, cfg)
	s1 := RiskPartition{Scope: ScopePaper, Source: "s1"}
	db, err := store.improvementFile(s1)
	if err != nil {
		t.Fatal(err)
	}
	if db != store.file(paperSourceRole("s1")) {
		t.Fatal("paper:s1 events do not live in the source file")
	}
	if err := db.InsertImprovementAccepted(&improvementEvent{Partition: s1.String(), RequestID: "sia-s1", BundleSHA256: "b", BundleJSON: "{}"}, nil); err != nil {
		t.Fatal(err)
	}
	for _, p := range []RiskPartition{livePartition, defaultPaperPartition} {
		other, err := store.improvementFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := other.ReadImprovementRequest(p.String(), "sia-s1"); err == nil {
			t.Fatalf("partition %s read a paper:s1 request", p)
		}
	}
	if _, err := store.improvementFile(RiskPartition{Scope: ScopePaper, Source: "nope"}); err == nil {
		t.Fatal("an unowned partition resolved to a file")
	}
}

func TestStrategyImprovementBundle(t *testing.T) {
	e := newSIAEnv(t)
	e.seedEligible("hl-a", 6)
	e.seedEligible("hl-b", 3)
	e.seedEligible("hl-c", 6)
	e.seedPosition("hl-c", "hl-c-straddle", siaCutoff.Add(-30*time.Minute), -1)
	s := attrSeeder{t: t, store: e.store}
	s.trade("hl-c", attrFunding("ETH", "", siaAt(3), 0.07))
	e.start()
	b := e.build()
	if len(b.eligible) != 1 || b.eligible[0] != "hl-a" {
		t.Fatalf("eligible = %v (%+v)", b.eligible, b.bundle.Exclusions)
	}
	if siaExclusion(b, "hl-b") != improvementExInsufficient || siaExclusion(b, "hl-c") != improvementExUnresolved ||
		siaExclusion(b, "opt-a") != improvementExUnsupportedType {
		t.Fatalf("exclusions = %+v", b.bundle.Exclusions)
	}
	st := b.bundle.Strategies[0]
	if st.Positions != 6 || st.LossSource == "" || st.LossValue >= 0 {
		t.Fatalf("strategy = %+v", st)
	}
	fees := st.Contributions.Fees
	if fees.Value == nil || *fees.Value >= 0 {
		t.Fatalf("fees contribution must be negative for a positive fee: %+v", fees)
	}
	for _, g := range st.Evidence {
		if g.Positions == 0 || !strings.HasPrefix(g.Key, "ek_") {
			t.Fatalf("evidence group %+v", g)
		}
	}
	total := 0
	for _, g := range st.Evidence {
		if g.Grouping == attributionGroupExitReason {
			total += g.Positions
		}
	}
	if total != st.Positions {
		t.Fatalf("groups cover %d positions, total %d", total, st.Positions)
	}
	if b.bundle.EvidenceCutoff != formatTime(siaCutoff) {
		t.Fatalf("cutoff %s", b.bundle.EvidenceCutoff)
	}
	again := e.build()
	if again.digest() != b.digest() || again.evidence.digest != b.evidence.digest {
		t.Fatal("two builds differ")
	}
	e.seedPosition("hl-a", "after-1", siaCutoff.Add(24*time.Hour), -3)
	e.seedPosition("hl-a", "after-2", siaCutoff.Add(48*time.Hour), 5)
	if later := e.build(); later.digest() != b.digest() || later.evidence.digest != b.evidence.digest {
		t.Fatal("trades after the cutoff changed the digests")
	}
	s.trade("hl-a", attrClose("ETH", "hl-a-p0", siaCutoff.Add(time.Hour), "sell", 0, 100, 0.01, 0))
	if moved := e.build(); moved.evidence.digest == b.evidence.digest || moved.bundle.Strategies[0].Positions != 5 {
		t.Fatalf("a position that reaches the scoring window still counts: %+v", moved.bundle.Strategies)
	}
	e.seedPosition("hl-a", "pre-new", siaAt(200), -2)
	if pre := e.build(); pre.evidence.digest == b.evidence.digest {
		t.Fatal("a new pre-cutoff position did not change the snapshot digest")
	}

	one, five := 1, 5
	model := "claude-opus-5-5"
	for i := 0; i < 6; i++ {
		e.seedPosition("hl-b", fmt.Sprintf("hl-b-x%d", i), siaAt(float64(400+i*5)), -1)
	}
	e.ss.SetConfigContext(e.configPath, &Config{Strategies: e.cfgs, StrategyImprovementAnalysis: &StrategyImprovementAnalysisConfig{
		MinClosedTrades: &five, MaxStrategies: &one, APIModel: &model}})
	capped := e.build()
	if len(capped.eligible) != 1 || capped.eligible[0] != "hl-a" || siaExclusion(capped, "hl-b") != improvementExOverMaxStrategies {
		t.Fatalf("cap: eligible %v exclusions %+v", capped.eligible, capped.bundle.Exclusions)
	}

	want := e.build().evidence.digest
	if err := b.verifySnapshot(e.store, want); err != nil {
		t.Fatalf("an unchanged snapshot failed the recheck: %v", err)
	}
	e.seedPosition("hl-a", "race", siaAt(300), -2)
	if err := b.verifySnapshot(e.store, want); err == nil || !errors.Is(err, errImprovementConflict) {
		t.Fatalf("a racing pre-cutoff write passed the snapshot recheck: %v", err)
	}
}

func TestStrategyImprovementZeroEligibleAndUnprovenCutoff(t *testing.T) {
	e := newSIAEnv(t)
	e.seedEligible("hl-b", 2)
	e.start()
	rec := e.submit()
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "insufficient_sample") {
		t.Fatalf("zero eligible = %d %s", rec.Code, rec.Body.String())
	}
	if e.provider.callCount() != 0 {
		t.Fatal("the provider ran with nothing eligible")
	}
}

func TestStrategyImprovementEndpointGuards(t *testing.T) {
	e := newSIAEnv(t)
	e.seedEligible("hl-a", 5)
	e.start()
	post := func(path, body string, hdr map[string]string) int {
		return e.do(http.MethodPost, path, []byte(body), hdr).Code
	}
	paths := []string{"/api/improvement-analyses?partition=paper",
		"/api/improvement-analyses/sia-20261130T000000-0123456789abcdef/decisions?partition=paper",
		"/api/improvement-analyses/sia-20261130T000000-0123456789abcdef/tuning?partition=paper"}
	for _, p := range paths {
		if c := post(p, `{}`, map[string]string{"Content-Type": "application/json"}); c != http.StatusUnauthorized {
			t.Errorf("%s no bearer = %d", p, c)
		}
		if c := post(p, `{}`, map[string]string{"Authorization": "Bearer wrong", "Content-Type": "application/json"}); c != http.StatusUnauthorized {
			t.Errorf("%s wrong bearer = %d", p, c)
		}
		if c := post(p, `{}`, map[string]string{"Authorization": "Bearer " + siaToken, "Content-Type": "application/json", "Origin": "http://evil.example"}); c != http.StatusForbidden {
			t.Errorf("%s cross origin = %d", p, c)
		}
		if c := post(p, `{}`, map[string]string{"Authorization": "Bearer " + siaToken, "Content-Type": "text/plain"}); c != http.StatusUnsupportedMediaType {
			t.Errorf("%s content type = %d", p, c)
		}
		if c := post(p, `{"provider":"anthropic_api","x":1}`, siaAuth); c != http.StatusBadRequest {
			t.Errorf("%s unknown field = %d", p, c)
		}
		if c := post(p, `{} {}`, siaAuth); c != http.StatusBadRequest {
			t.Errorf("%s trailing data = %d", p, c)
		}
		if c := post(p, `{"provider":"`+strings.Repeat("a", 2<<20)+`"}`, siaAuth); c != http.StatusRequestEntityTooLarge {
			t.Errorf("%s oversized = %d", p, c)
		}
		bare := strings.Split(p, "?")[0]
		if c := post(bare, `{}`, siaAuth); c != http.StatusBadRequest {
			t.Errorf("%s no partition = %d", p, c)
		}
		if c := post(bare+"?partition=paper:nope", `{}`, siaAuth); c != http.StatusNotFound {
			t.Errorf("%s unowned partition = %d", p, c)
		}
		if c := post(bare+"?partition=bogus%20x", `{}`, siaAuth); c != http.StatusBadRequest {
			t.Errorf("%s unparseable partition = %d", p, c)
		}
	}
	if c := e.do(http.MethodGet, "/api/improvement-analyses", nil, siaAuth).Code; c != http.StatusBadRequest {
		t.Errorf("GET without a partition = %d", c)
	}
	if c := e.do(http.MethodGet, "/api/improvement-analyses?partition=live", nil, siaAuth).Code; c != http.StatusNotFound {
		t.Errorf("GET unowned live partition = %d", c)
	}
	if c := e.do(http.MethodGet, "/api/improvement-analyses?partition=paper&view=full", nil, siaAuth).Code; c != http.StatusBadRequest {
		t.Errorf("GET bad view = %d", c)
	}
	if c := post(paths[0], `{"provider":"claude_code"}`, siaAuth); c != http.StatusBadRequest {
		t.Errorf("wrong provider = %d", c)
	}
	if c := post(paths[2], `{}`, siaAuth); c != http.StatusNotFound {
		t.Errorf("retry of an unknown request = %d", c)
	}
	if c := post(paths[1], `{"attempt":1,"strategy_id":"hl-a","suggestion_key":"cand_0","decision":"rejected"}`, siaAuth); c != http.StatusNotFound {
		t.Errorf("decision on an unknown request = %d", c)
	}

	noToken := NewStatusServer(NewAppState(), &sync.RWMutex{}, "", e.cfgs, e.store)
	for _, p := range paths {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, p, strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		noToken.handleAPIImprovementAnalyses(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("%s without a configured token = %d", p, rec.Code)
		}
	}
	resetShutdownState(t)
	t.Cleanup(func() { resetShutdownState(t) })
	beginDrain()
	for _, p := range paths {
		if c := post(p, `{}`, siaAuth); c != http.StatusServiceUnavailable {
			t.Errorf("%s while draining = %d", p, c)
		}
	}
}

func TestStrategyImprovementLifecycleAndDecisions(t *testing.T) {
	e := newSIAEnv(t)
	e.seedEligible("hl-a", 6)
	e.start()
	cfgBefore := siaFileSHA(t, e.configPath)
	id := siaRequestID(t, e.submit())
	req := e.waitStatus(id, improvementRanked, improvementRankingFailed, improvementTuningFailed)
	if got := siaKinds(t, e.store.primary(), id); strings.Join(got, ",") != "accepted,ok,tuning_requested,tuning_started,ranked,suggestion" {
		t.Fatalf("event order = %v (%+v)", got, req.latest().End)
	}
	if e.provider.callCount() != 1 || e.runner.callCount() != 1 || len(e.tuning.list()) != 1 {
		t.Fatalf("calls provider=%d runner=%d runs=%d", e.provider.callCount(), e.runner.callCount(), len(e.tuning.list()))
	}
	a := req.latest()
	if len(a.Suggestions) != 1 || a.Suggestions[0].SuggestionKey != "cand_0" || a.Suggestions[0].StrategyID != "hl-a" {
		t.Fatalf("tie must resolve to cand_0: %+v", a.Suggestions)
	}
	if siaFileSHA(t, e.configPath) != cfgBefore {
		t.Fatal("the analysis changed the config file")
	}
	root, _, _ := resolveTuningPaths(e.configPath)
	if _, err := os.Stat(filepath.Join(root, "promotions.json")); err == nil {
		t.Fatal("the analysis wrote a promotion record")
	}
	views := e.analyses()
	if len(views) != 1 || views[0].Status != improvementRanked || len(views[0].Attempts) != 1 {
		t.Fatalf("views = %+v", views)
	}
	sv := views[0].Attempts[0].Suggestions[0]
	if !strings.Contains(sv.Detail.Rationale, "<img") || sv.Detail.Measure.Value == nil || *sv.Detail.Measure.Value != 1.5 {
		t.Fatalf("suggestion view = %+v", sv)
	}
	if rec := e.do(http.MethodPost, "/api/improvement-analyses/"+id+"/tuning?partition=paper", []byte(`{}`), siaAuth); rec.Code != http.StatusConflict {
		t.Fatalf("retry of a ranked attempt = %d %s", rec.Code, rec.Body.String())
	}
	body := `{"attempt":1,"strategy_id":"hl-a","suggestion_key":"cand_0","decision":"rejected"}`
	for i, want := range []string{"recorded", "unchanged"} {
		rec := e.do(http.MethodPost, "/api/improvement-analyses/"+id+"/decisions?partition=paper", []byte(body), siaAuth)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), want) {
			t.Fatalf("decision %d = %d %s", i, rec.Code, rec.Body.String())
		}
	}
	stale := `{"attempt":2,"strategy_id":"hl-a","suggestion_key":"cand_0","decision":"rejected"}`
	if rec := e.do(http.MethodPost, "/api/improvement-analyses/"+id+"/decisions?partition=paper", []byte(stale), siaAuth); rec.Code != http.StatusConflict {
		t.Fatalf("stale decision = %d", rec.Code)
	}
	if siaFileSHA(t, e.configPath) != cfgBefore {
		t.Fatal("a rejection changed the config file")
	}
	views = e.analyses()
	sv = views[0].Attempts[0].Suggestions[0]
	if !sv.Rejected || sv.Apply.Available {
		t.Fatalf("a rejected suggestion keeps approval: %+v", sv)
	}
	if n := len(siaKinds(t, e.store.primary(), id)); n != 7 {
		t.Fatalf("events after one rejection = %d", n)
	}

	e.stop()
	path := e.store.primary().path
	e.store.primary().Close()
	db, err := OpenStateDB(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	reopened, err := db.ReadImprovementRequest("paper", id)
	if err != nil || improvementRequestStatus(reopened) != improvementRanked || len(reopened.latest().Rejections) != 1 {
		t.Fatalf("audit after reopen: %v %+v", err, reopened)
	}
}

func TestStrategyImprovementInvalidAndPendingAdmission(t *testing.T) {
	e := newSIAEnv(t)
	e.seedEligible("hl-a", 6)
	e.provider.block = make(chan struct{})
	e.provider.started = make(chan string, 4)
	e.provider.result = `{"summary":"bad","confidence":"low","proposals":[]}`
	e.start()
	id := siaRequestID(t, e.submit())
	<-e.provider.started
	if rec := e.submit(); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "waiting for its provider outcome") {
		t.Fatalf("second submit while pending = %d %s", rec.Code, rec.Body.String())
	}
	close(e.provider.block)
	req := e.waitStatus(id, improvementInvalid)
	if len(req.Attempts) != 0 || e.runner.callCount() != 0 {
		t.Fatal("an invalid result started research")
	}
	e.provider.mu.Lock()
	e.provider.block = nil
	e.provider.result = siaResult()
	e.provider.mu.Unlock()
	id2 := siaRequestID(t, e.submit())
	req2 := e.waitStatus(id2, "completed_no_proposals")
	if len(req2.Attempts) != 0 || e.runner.callCount() != 0 {
		t.Fatal("zero proposals started research")
	}
}

func TestStrategyImprovementSharesPaidLane(t *testing.T) {
	e := newSIAEnv(t)
	e.seedEligible("hl-a", 6)
	e.start()
	block := make(chan struct{})
	started := make(chan string, 8)
	e.provider.mu.Lock()
	e.provider.block, e.provider.started = block, started
	e.provider.mu.Unlock()
	db := e.store.primary()
	var reservations []*tradeFeedbackReservation
	first := siaRequestID(t, e.submit())
	<-started
	for i := 0; i < tradeFeedbackAnalysisQueueCap; i++ {
		res, status, msg := e.lane.reserve()
		if status != 0 {
			t.Fatalf("reserve %d = %d %s", i, status, msg)
		}
		reservations = append(reservations, res)
	}
	if _, status, _ := e.lane.reserve(); status != http.StatusTooManyRequests {
		t.Fatalf("fifth waiting slot = %d", status)
	}
	if rec := e.submit(); rec.Code != http.StatusConflict {
		t.Fatalf("submit with a pending request = %d", rec.Code)
	}
	for _, r := range reservations {
		e.lane.release(r)
	}
	e.lane.shutdown()
	req := e.waitStatus(first, improvementFailed)
	if !strings.Contains(req.Outcome.Error, "stopped") {
		t.Fatalf("shutdown outcome = %+v", req.Outcome)
	}
	if got := siaKinds(t, db, first); strings.Join(got, ",") != "accepted,failed" {
		t.Fatalf("events = %v", got)
	}
}

func siaID(n int) string {
	return fmt.Sprintf("sia-20261130T0000%02d-%016x", n, n)
}

func siaTuningRoot(t *testing.T, configPath string) string {
	t.Helper()
	root, _, err := resolveTuningPaths(configPath)
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func TestStrategyImprovementRecovery(t *testing.T) {
	e := newSIAEnv(t)
	e.seedEligible("hl-a", 6)
	e.retained = 1
	db := e.store.primary()
	digest := siaFileSHA(t, e.configPath)
	spec := tuningRunSpec{SchemaVersion: 1, StrategyIDs: []string{"hl-a"}, Overrides: map[string]tuningStrategyOverrides{
		"hl-a": {Params: map[string][]json.RawMessage{"fast_period": {json.RawMessage("4")}}, Freeze: []string{"slow_period"}}}}
	specDigest, err := improvementSpecDigest(spec)
	if err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(improvementOutcomePayload{Validation: &improvementValidation{Outcome: "ok",
		Proposals: []improvementProposal{{StrategyID: "hl-a", LossSource: "exit_quality", Surface: "open", Param: "fast_period", Values: json.RawMessage("[4]")}}}, Spec: &spec})
	accept := func(id string) {
		if err := db.InsertImprovementAccepted(&improvementEvent{Partition: "paper", RequestID: id, Provider: improvementProvider, BundleSHA256: "b",
			BundleJSON: `{"bundle_version":1,"strategies":[]}`, ConfigSHA256: digest, EvidenceCutoff: formatTime(siaCutoff)}, nil); err != nil {
			t.Fatal(err)
		}
	}
	appendEv := func(ev improvementEvent) {
		if _, err := db.AppendImprovementEvent(&ev, nil); err != nil {
			t.Fatalf("%s %s: %v", ev.RequestID, ev.Kind, err)
		}
	}
	okEv := func(id string) {
		appendEv(improvementEvent{Partition: "paper", RequestID: id, Kind: improvementOK, SpecSHA256: specDigest, PayloadJSON: string(payload)})
	}
	root := siaTuningRoot(t, e.configPath)
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	seedRun := func(id string, status tuningRunStatus, req string, attempt int, results bool) {
		dir := filepath.Join(root, id)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		origin := &tuningRunOrigin{Kind: improvementOriginKind, Partition: "paper", RequestID: req, Attempt: attempt, SpecSHA256: specDigest}
		s := spec
		s.Origin, s.ExpectedConfigSHA256, s.EvidenceBefore = origin, digest, formatTime(siaCutoff)
		now := time.Now().UTC()
		rec := tuningRunRecord{ID: id, Status: status, StrategyIDs: []string{"hl-a"}, CreatedAt: now, Origin: origin}
		if tuningRunStatusIsTerminal(status) {
			rec.CompletedAt = &now
		}
		if err := writeTuningJSON(filepath.Join(dir, tuningRunSpecFile), s); err != nil {
			t.Fatal(err)
		}
		if err := writeTuningJSON(filepath.Join(dir, tuningRunRecordFile), rec); err != nil {
			t.Fatal(err)
		}
		if results {
			if err := (&siaRunner{}).run(context.Background(), tuningRunJob{ID: id, RunDir: dir, Spec: s}); err != nil {
				t.Fatal(err)
			}
		}
	}

	accept(siaID(1))
	accept(siaID(2))
	okEv(siaID(2))
	accept(siaID(3))
	okEv(siaID(3))
	appendEv(improvementEvent{Partition: "paper", RequestID: siaID(3), Kind: improvementTuningRequested, Attempt: 1, SpecSHA256: specDigest})
	accept(siaID(4))
	okEv(siaID(4))
	appendEv(improvementEvent{Partition: "paper", RequestID: siaID(4), Kind: improvementTuningRequested, Attempt: 1, SpecSHA256: specDigest})
	seedRun("20261130T000000000000000Z-queuedaa", tuningRunQueued, siaID(4), 1, false)
	accept(siaID(5))
	okEv(siaID(5))
	appendEv(improvementEvent{Partition: "paper", RequestID: siaID(5), Kind: improvementTuningRequested, Attempt: 1, SpecSHA256: specDigest})
	seedRun("20261130T000000000000000Z-rejectaa", tuningRunRejected, siaID(5), 1, false)
	accept(siaID(6))
	okEv(siaID(6))
	appendEv(improvementEvent{Partition: "paper", RequestID: siaID(6), Kind: improvementTuningRequested, Attempt: 1, SpecSHA256: specDigest})
	appendEv(improvementEvent{Partition: "paper", RequestID: siaID(6), Kind: improvementTuningStarted, Attempt: 1, RunID: "20261130T000000000000000Z-runningaa"})
	seedRun("20261130T000000000000000Z-runningaa", tuningRunRunning, siaID(6), 1, false)
	accept(siaID(7))
	okEv(siaID(7))
	appendEv(improvementEvent{Partition: "paper", RequestID: siaID(7), Kind: improvementTuningRequested, Attempt: 1, SpecSHA256: specDigest})
	appendEv(improvementEvent{Partition: "paper", RequestID: siaID(7), Kind: improvementTuningStarted, Attempt: 1, RunID: "20261130T000000000000000Z-completed"})
	seedRun("20261130T000000000000000Z-completed", tuningRunCompleted, siaID(7), 1, true)
	accept(siaID(8))
	okEv(siaID(8))
	appendEv(improvementEvent{Partition: "paper", RequestID: siaID(8), Kind: improvementTuningRequested, Attempt: 1, SpecSHA256: specDigest})
	appendEv(improvementEvent{Partition: "paper", RequestID: siaID(8), Kind: improvementTuningStarted, Attempt: 1, RunID: "20261130T000000000000000Z-missingaa"})
	accept(siaID(9))
	okEv(siaID(9))
	appendEv(improvementEvent{Partition: "paper", RequestID: siaID(9), Kind: improvementTuningRequested, Attempt: 1, SpecSHA256: specDigest})
	appendEv(improvementEvent{Partition: "paper", RequestID: siaID(9), Kind: improvementTuningStarted, Attempt: 1, RunID: "20261130T000000000000000Z-rankedaaa"})
	if _, err := db.AppendImprovementRanking(&improvementEvent{Partition: "paper", RequestID: siaID(9), Attempt: 1, RunID: "20261130T000000000000000Z-rankedaaa", PayloadJSON: "{}"}, nil); err != nil {
		t.Fatal(err)
	}
	seedRun("20261130T000000000000000Z-rankedaaa", tuningRunCompleted, siaID(9), 1, true)
	seedTuningTerminalRun(t, root, "20261129T000000000000000Z-plainaaa", tuningRunCompleted, time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC))

	e.start()
	if e.svc == nil {
		t.Fatalf("recovery failed: %s", e.ss.improvementDown)
	}
	want := map[string]string{
		siaID(1): improvementFailed,
		siaID(2): improvementTuningFailed,
		siaID(3): improvementTuningFailed,
		siaID(4): improvementTuningInterrupted,
		siaID(5): improvementTuningFailed,
		siaID(6): improvementTuningInterrupted,
		siaID(7): improvementRanked,
		siaID(8): improvementRankingFailed,
		siaID(9): improvementRanked,
	}
	for id, w := range want {
		if got := improvementRequestStatus(e.request(id)); got != w {
			t.Errorf("%s recovered to %s, want %s", id, got, w)
		}
	}
	if e.provider.callCount() != 0 || e.runner.callCount() != 0 {
		t.Fatalf("recovery called the provider %d times and ran %d runs", e.provider.callCount(), e.runner.callCount())
	}
	if req := e.request(siaID(7)); len(req.latest().Suggestions) != 1 {
		t.Fatalf("recovered ranking = %+v", req.latest())
	}
	if req := e.request(siaID(4)); req.latest().Started == nil || req.latest().Started.RunID != "20261130T000000000000000Z-queuedaa" {
		t.Fatalf("an intent with an admitted run must bind it: %+v", req.latest())
	}
	runs := e.tuning.list()
	if len(runs) != 1 {
		ids := []string{}
		for _, r := range runs {
			ids = append(ids, r.ID)
		}
		sort.Strings(ids)
		t.Fatalf("after recovery and pruning to 1 run, runs = %v held = %d", ids, len(e.tuning.heldRuns()))
	}
	again, err := e.svc.recover(time.Now().UTC())
	if err != nil || again != 0 {
		t.Fatalf("a second recovery changed %d events: %v", again, err)
	}

	retry := e.do(http.MethodPost, "/api/improvement-analyses/"+siaID(2)+"/tuning?partition=paper", []byte(`{}`), siaAuth)
	if retry.Code != http.StatusConflict || !strings.Contains(retry.Body.String(), "bundle digest") {
		t.Fatalf("retry with a changed bundle = %d %s", retry.Code, retry.Body.String())
	}
	if e.runner.callCount() != 0 {
		t.Fatal("a refused retry started research")
	}
}

func TestStrategyImprovementRetentionHold(t *testing.T) {
	e := newSIAEnv(t)
	e.seedEligible("hl-a", 6)
	e.retained = 1
	release := make(chan struct{})
	e.runner.block = release
	e.runner.started = make(chan string, 4)
	e.start()
	id := siaRequestID(t, e.submit())
	runID := <-e.runner.started
	root := siaTuningRoot(t, e.configPath)
	e.tuning.mu.Lock()
	newer := time.Now().UTC().Truncate(time.Second)
	for i, suffix := range []string{"plainbbb", "plainccc"} {
		at := newer.AddDate(0, 0, 1+i)
		rid := at.Format("20060102T150405") + "000000000Z-" + suffix
		seedTuningTerminalRun(t, root, rid, tuningRunCompleted, at)
		var rec tuningRunRecord
		if err := readTuningJSON(filepath.Join(root, rid, tuningRunRecordFile), &rec); err != nil {
			t.Fatal(err)
		}
		e.tuning.runs[rid] = rec
	}
	e.tuning.mu.Unlock()
	e.svc.mu.Lock()
	close(release)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if rec, ok := e.tuning.record(runID); ok && tuningRunStatusIsTerminal(rec.Status) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	e.tuning.setMaxRetainedRuns(1)
	_, statErr := os.Stat(filepath.Join(root, runID))
	e.svc.mu.Unlock()
	if statErr != nil {
		t.Fatalf("a linked terminal run was pruned before its audit event committed: %v", statErr)
	}
	e.waitStatus(id, improvementRanked)
	if len(e.tuning.heldRuns()) != 0 {
		t.Fatalf("held runs after the ranking = %d", len(e.tuning.heldRuns()))
	}
	if _, err := os.Stat(filepath.Join(root, runID)); !os.IsNotExist(err) {
		t.Fatalf("the released older run must be pruned once its audit event committed: %v", err)
	}
	views := e.analyses()
	if sv := views[0].Attempts[0].Suggestions[0]; sv.Apply.Available || !strings.Contains(sv.Apply.Reason, "gone") {
		t.Fatalf("approval with removed artifacts = %+v", sv.Apply)
	}
}

func TestStrategyImprovementLaunchBinding(t *testing.T) {
	e := newSIAEnv(t)
	e.seedEligible("hl-a", 6)
	e.runner.fail = fmt.Errorf("worker refused")
	e.start()
	id := siaRequestID(t, e.submit())
	req := e.waitStatus(id, improvementTuningFailed)
	if !strings.Contains(req.latest().End.Error, "worker refused") {
		t.Fatalf("failed attempt = %+v", req.latest().End)
	}
	e.runner.mu.Lock()
	e.runner.fail = nil
	e.runner.mu.Unlock()
	cfgs := append([]StrategyConfig(nil), e.cfgs...)
	siaWriteConfig(t, e.configPath, cfgs, map[string]interface{}{"status_port": 9999})
	rec := e.do(http.MethodPost, "/api/improvement-analyses/"+id+"/tuning?partition=paper", []byte(`{}`), siaAuth)
	if rec.Code != http.StatusConflict {
		t.Fatalf("retry after a config edit = %d %s", rec.Code, rec.Body.String())
	}
	siaWriteConfig(t, e.configPath, cfgs, nil)
	var wg sync.WaitGroup
	codes := make([]int, 2)
	for i := range codes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i] = e.do(http.MethodPost, "/api/improvement-analyses/"+id+"/tuning?partition=paper", []byte(`{}`), siaAuth).Code
		}(i)
	}
	wg.Wait()
	sort.Ints(codes)
	if codes[0] != http.StatusAccepted || codes[1] != http.StatusConflict {
		t.Fatalf("simultaneous retries = %v", codes)
	}
	req = e.waitStatus(id, improvementRanked)
	if len(req.Attempts) != 2 || e.runner.callCount() != 2 || e.provider.callCount() != 1 {
		t.Fatalf("attempts=%d runs=%d provider=%d", len(req.Attempts), e.runner.callCount(), e.provider.callCount())
	}
	if rerr := e.svc.launch(context.Background(), defaultPaperPartition, id, true); rerr == nil || rerr.Status != http.StatusConflict {
		t.Fatalf("launch after a ranked attempt = %+v", rerr)
	}
}

func (e *siaEnv) laneWaiting() int {
	e.lane.mu.Lock()
	defer e.lane.mu.Unlock()
	return e.lane.waiting
}

func (e *siaEnv) waitLaneWaiting(n int) {
	e.t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for e.laneWaiting() != n {
		if time.Now().After(deadline) {
			e.t.Fatalf("lane waiting = %d, want %d", e.laneWaiting(), n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (e *siaEnv) waitPartitionStatus(p RiskPartition, id string, want string) {
	e.t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	last := ""
	for time.Now().Before(deadline) {
		req, err := e.store.primary().ReadImprovementRequest(p.String(), id)
		if err != nil {
			e.t.Fatal(err)
		}
		if last = improvementRequestStatus(req); last == want {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	e.t.Fatalf("analysis %s in %s stayed %s, want %s", id, p, last, want)
}

func (e *siaEnv) submitHeld(partitions ...string) []*httptest.ResponseRecorder {
	e.t.Helper()
	before := e.laneWaiting()
	out := make([]*httptest.ResponseRecorder, len(partitions))
	var wg sync.WaitGroup
	e.ss.configWriteMu.Lock()
	for i, part := range partitions {
		wg.Add(1)
		go func(i int, part string) {
			defer wg.Done()
			out[i] = e.do(http.MethodPost, "/api/improvement-analyses?partition="+part, []byte(`{"provider":"anthropic_api"}`), siaAuth)
		}(i, part)
	}
	e.waitLaneWaiting(before + len(partitions))
	e.ss.configWriteMu.Unlock()
	wg.Wait()
	return out
}

func TestStrategyImprovementConcurrentAdmission(t *testing.T) {
	e := newSIAEnv(t)
	e.cfgs = append(e.cfgs, StrategyConfig{ID: "hl-live", Type: "perps", Platform: "hyperliquid", Symbol: "ETH", Timeframe: "1h",
		Args: []string{"momentum", "ETH", "1h", "--mode=live"}})
	siaWriteConfig(t, e.configPath, e.cfgs, nil)
	e.seedEligible("hl-a", 6)
	e.seedEligible("hl-live", 6)
	e.provider.result = siaResult()
	e.start()

	both := e.submitHeld("live", "paper")
	liveID, paperID := siaRequestID(t, both[0]), siaRequestID(t, both[1])
	e.waitPartitionStatus(livePartition, liveID, "completed_no_proposals")
	e.waitPartitionStatus(defaultPaperPartition, paperID, "completed_no_proposals")
	if n := e.provider.callCount(); n != 2 {
		t.Fatalf("provider calls after one request per partition = %d, want 2", n)
	}

	race := e.submitHeld("paper", "paper")
	var won string
	conflicts := 0
	for _, rec := range race {
		switch rec.Code {
		case http.StatusAccepted:
			if won != "" {
				t.Fatal("two simultaneous requests for one partition were both accepted")
			}
			won = siaRequestID(t, rec)
		case http.StatusConflict:
			if !strings.Contains(rec.Body.String(), "waiting for its provider outcome") {
				t.Fatalf("simultaneous refusal = %s", rec.Body.String())
			}
			conflicts++
		default:
			t.Fatalf("simultaneous submit = %d %s", rec.Code, rec.Body.String())
		}
	}
	if won == "" || conflicts != 1 {
		t.Fatalf("simultaneous submits: accepted %q, conflicts %d", won, conflicts)
	}
	e.waitPartitionStatus(defaultPaperPartition, won, "completed_no_proposals")
	if n := e.provider.callCount(); n != 3 {
		t.Fatalf("provider calls after the simultaneous pair = %d, want 3", n)
	}
	if e.laneWaiting() != 0 {
		t.Fatalf("the refused request kept a lane slot: %d", e.laneWaiting())
	}

	after := siaRequestID(t, e.submit())
	e.waitPartitionStatus(defaultPaperPartition, after, "completed_no_proposals")
	if n := e.provider.callCount(); n != 4 {
		t.Fatalf("provider calls after the outcome committed = %d, want 4", n)
	}

	db := e.store.primary()
	before := e.provider.callCount()
	var raced *httptest.ResponseRecorder
	var wg sync.WaitGroup
	e.ss.configWriteMu.Lock()
	wg.Add(1)
	go func() {
		defer wg.Done()
		raced = e.submit()
	}()
	e.waitLaneWaiting(1)
	e.seedPosition("hl-a", "race-admission", siaAt(300), -2)
	e.ss.configWriteMu.Unlock()
	wg.Wait()
	if raced.Code != http.StatusConflict || !strings.Contains(raced.Body.String(), "evidence before the cutoff changed") {
		t.Fatalf("a pre-cutoff write between the build and the admission = %d %s", raced.Code, raced.Body.String())
	}
	if e.provider.callCount() != before || e.laneWaiting() != 0 {
		t.Fatalf("the refused admission called the provider (%d) or kept a slot (%d)", e.provider.callCount()-before, e.laneWaiting())
	}
	refused := ""
	for _, a := range e.analyses() {
		if a.Status == improvementFailed {
			refused = a.RequestID
		}
	}
	if refused == "" {
		t.Fatal("the refused admission left no failed analysis")
	}
	if got := strings.Join(siaKinds(t, db, refused), ","); got != "accepted,failed" {
		t.Fatalf("refused admission events = %s", got)
	}
	if req := e.request(refused); !strings.Contains(req.Outcome.Error, "the provider was not called") {
		t.Fatalf("refused admission outcome = %+v", req.Outcome)
	}
	next := siaRequestID(t, e.submit())
	e.waitPartitionStatus(defaultPaperPartition, next, "completed_no_proposals")
}

func TestStrategyImprovementMetadataCacheKeepsOneDigest(t *testing.T) {
	e := newSIAEnv(t)
	e.seedEligible("hl-a", 6)
	e.start()
	for i := 0; i < 100; i++ {
		siaWriteConfig(t, e.configPath, e.cfgs, map[string]interface{}{"edit": i})
		e.list("")
		digest := siaFileSHA(t, e.configPath)
		improvementMetaMu.Lock()
		heads := len(improvementMetaHead)
		_, current := improvementMetaHead[digest]
		stale := 0
		for k := range improvementMetaCache {
			if !strings.HasPrefix(k, digest+"\x00") {
				stale++
			}
		}
		improvementMetaMu.Unlock()
		if heads != 1 || !current || stale != 0 {
			t.Fatalf("edit %d: %d cached digests (current cached %v), %d entries of other digests", i, heads, current, stale)
		}
	}
	e.metaMu.Lock()
	calls := e.metaCalls
	e.metaMu.Unlock()
	id := siaRequestID(t, e.submit())
	e.waitStatus(id, improvementRanked)
	if e.runner.callCount() != 1 {
		t.Fatalf("tuning runs = %d, want 1", e.runner.callCount())
	}
	e.metaMu.Lock()
	defer e.metaMu.Unlock()
	if e.metaCalls != calls {
		t.Fatalf("an admission and its launch under an unchanged config read the metadata again: %d calls, want %d", e.metaCalls, calls)
	}
}
