package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	actTarget = "hl-target"
	actPeer   = "hl-peer"
)

type activationHarness struct {
	t          *testing.T
	dir        string
	configPath string
	cfg        *Config
	state      *AppState
	store      *StateStore
	mu         *sync.RWMutex
	server     *StatusServer
	mgr        *tuningRunManager
	act        *tuningActivator
	venue      tuningVenueFlatReader
	reloadHook func(allow *tuningActivationMarker) error
	alertsMu   sync.Mutex
	alerts     []string
}

func activationLadder(scale float64) []any {
	return []any{
		map[string]any{"atr_multiple": 1.5 * scale, "close_fraction": 0.4},
		map[string]any{"atr_multiple": 3.0 * scale, "close_fraction": 1.0},
	}
}

func activationTargetStrategy(extra map[string]any) map[string]any {
	sc := map[string]any{
		"id": actTarget, "type": "perps", "platform": "hyperliquid", "script": "shared_scripts/check_hyperliquid.py",
		"args": []any{"sma_crossover", "BTC", "1h", "--mode=paper"}, "capital": 1000, "leverage": 2,
		"max_drawdown_pct": 40, "interval_seconds": 3600, "paused": true,
		"open_strategy":      map[string]any{"name": "sma_crossover", "params": map[string]any{}},
		"close_strategy":     map[string]any{"name": "tiered_tp_atr", "params": map[string]any{"tp_tiers": activationLadder(1)}},
		"stop_loss_atr_mult": 2.0,
	}
	for k, v := range extra {
		if v == nil {
			delete(sc, k)
			continue
		}
		sc[k] = v
	}
	return sc
}

func activationPeerStrategy() map[string]any {
	return map[string]any{
		"id": actPeer, "type": "perps", "platform": "hyperliquid", "script": "shared_scripts/check_hyperliquid.py",
		"args": []any{"sma_crossover", "ETH", "1h", "--mode=paper"}, "capital": 500, "leverage": 2,
		"max_drawdown_pct": 40, "interval_seconds": 3600,
		"open_strategy":      map[string]any{"name": "sma_crossover", "params": map[string]any{}},
		"close_strategy":     map[string]any{"name": "tiered_tp_atr", "params": map[string]any{"tp_tiers": activationLadder(1)}},
		"stop_loss_atr_mult": 2.0,
	}
}

func writeActivationConfig(t *testing.T, dir string, target map[string]any, rootExtra map[string]any) string {
	t.Helper()
	return writeActivationConfigAt(t, filepath.Join(dir, "config.json"), target, rootExtra)
}

func writeActivationConfigAt(t *testing.T, path string, target map[string]any, rootExtra map[string]any) string {
	t.Helper()
	dir := filepath.Dir(path)
	root := map[string]any{
		"config_version": 17,
		"db_file":        filepath.Join(dir, "state.db"),
		"strategies":     []any{target, activationPeerStrategy()},
	}
	for k, v := range rootExtra {
		root[k] = v
	}
	raw, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func newActivationHarnessAt(t *testing.T, configPath string, cfg *Config) *activationHarness {
	t.Helper()
	h := &activationHarness{t: t, dir: filepath.Dir(configPath), configPath: configPath, mu: &sync.RWMutex{}}
	h.cfg = cfg
	h.store = openSourceStore(t, cfg)
	state, _, err := LoadStateWithStore(cfg, h.store)
	if err != nil {
		t.Fatal(err)
	}
	for _, sc := range cfg.Strategies {
		if state.Strategies[sc.ID] == nil {
			state.Strategies[sc.ID] = NewStrategyState(sc)
		}
	}
	h.state = state
	h.server = NewStatusServer(state, h.mu, "", cfg.Strategies, h.store)
	h.server.SetConfigContext(h.configPath, cfg)
	mgr, err := newTuningRunManager(h.configPath, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	h.mgr = mgr
	h.server.tuning = mgr
	act, err := newTuningActivator(h.configPath)
	if err != nil {
		t.Fatal(err)
	}
	h.act = act
	h.server.tuningActivation = act
	return h
}

func newActivationHarness(t *testing.T, target map[string]any, rootExtra map[string]any) *activationHarness {
	t.Helper()
	dir := t.TempDir()
	path := writeActivationConfig(t, dir, target, rootExtra)
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	return newActivationHarnessAt(t, path, cfg)
}

func (h *activationHarness) restart() *activationHarness {
	h.t.Helper()
	h.store.Close()
	cfg, _, _, err := loadStartupConfig(h.configPath)
	if err != nil {
		h.t.Fatalf("startup: %v", err)
	}
	return newActivationHarnessAt(h.t, h.configPath, cfg)
}

func (h *activationHarness) reload(allow *tuningActivationMarker) error {
	if h.reloadHook != nil {
		if err := h.reloadHook(allow); err != nil {
			return err
		}
	}
	next, err := loadGatedReloadConfig(h.configPath, h.cfg, h.mu, allow, nil)
	if err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	_, err = applyHotReloadConfig(h.cfg, next, h.state, nil, h.server)
	return err
}

func (h *activationHarness) deps() tuningBoundaryDeps {
	return tuningBoundaryDeps{Cfg: h.cfg, State: h.state, Store: h.store, Mu: h.mu, Server: h.server,
		Reload: h.reload, Venue: h.venue, Notify: h.notify, Ctx: context.Background()}
}

func (h *activationHarness) notify(msg string) {
	h.alertsMu.Lock()
	h.alerts = append(h.alerts, msg)
	h.alertsMu.Unlock()
}

func (h *activationHarness) alertCount(substr string) int {
	h.alertsMu.Lock()
	defer h.alertsMu.Unlock()
	n := 0
	for _, a := range h.alerts {
		if strings.Contains(a, substr) {
			n++
		}
	}
	return n
}

func (h *activationHarness) setPaused(sid string, paused bool) int {
	h.t.Helper()
	h.server.reloadConfig = func() error { return h.reload(nil) }
	body := `{"paused":false}`
	if paused {
		body = `{"paused":true}`
	}
	req := httptest.NewRequest(http.MethodPost, "/api/strategies/"+sid+"/pause", strings.NewReader(body))
	req.Host = "localhost"
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.server.handleAPIStrategyPause(w, req, sid)
	return w.Code
}

func (h *activationHarness) boundary() { h.act.RunBoundary(h.deps()) }

func (h *activationHarness) configBytes() []byte {
	h.t.Helper()
	raw, err := os.ReadFile(h.configPath)
	if err != nil {
		h.t.Fatal(err)
	}
	return raw
}

func (h *activationHarness) record(opID string) (tuningActivationRecord, bool) {
	h.t.Helper()
	doc, _, err := readTuningActivationFile(h.act.recordPath)
	if err != nil {
		h.t.Fatalf("read activation record: %v", err)
	}
	idx := doc.find(opID)
	if idx < 0 {
		return tuningActivationRecord{}, false
	}
	return doc.Operations[idx], true
}

func (h *activationHarness) runningTarget() StrategyConfig {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for _, sc := range h.cfg.Strategies {
		if sc.ID == actTarget {
			return sc
		}
	}
	h.t.Fatal("target missing from the running roster")
	return StrategyConfig{}
}

func artifactEvidence(t *testing.T, raw []byte, dimension string) map[string]any {
	t.Helper()
	proj, err := tuningEvidenceProjectionOf(raw, actTarget)
	if err != nil {
		t.Fatal(err)
	}
	proj["schema"] = tuningBaselineSchemaFor(dimension)
	proj["comparison"] = map[string]any{"arrays": "ordered"}
	proj["captured"] = "raw config bytes"
	proj["run_capital"] = 1000.0
	return proj
}

func (h *activationHarness) seedRun(runID, dimension string, payload map[string]any, evidence map[string]any) tuningOperationKey {
	h.t.Helper()
	dir := filepath.Join(h.mgr.rootDir, runID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		h.t.Fatal(err)
	}
	if evidence == nil {
		evidence = artifactEvidence(h.t, h.configBytes(), dimension)
	}
	payloadKey := "exit"
	patch := map[string]any{"strategy_id": actTarget, "field_changes": map[string]any{}}
	if dimension == tuningDimensionGate {
		payloadKey = "gate"
		patch["effective_change"] = map[string]any{"added": []any{}, "removed": []any{}}
	} else {
		patch["provenance"] = map[string]any{"ladder": map[string]any{"source": "explicit"}, "stop": map[string]any{"source": "explicit"}}
		patch["made_explicit"] = []any{}
	}
	patch[payloadKey] = payload
	results := map[string]any{
		"schema_version": 4, "tool": "tune_live", "dimensions": []any{dimension},
		"strategies": []any{map[string]any{
			"strategy_id": actTarget, "dimension": dimension, "status": "ranked",
			"schema":            map[string]any{"dimension": dimension},
			"evidence_baseline": evidence,
			"ranked": []any{
				map[string]any{"key": "baseline", "verdict": "incumbent"},
				map[string]any{"key": "x0", "verdict": "survivor", "spec": payload, "patch": patch,
					"completeness": map[string]any{"complete": true, "reasons": []any{}}},
			},
		}},
	}
	now := time.Now().UTC()
	rec := tuningRunRecord{ID: runID, Status: tuningRunCompleted, StrategyIDs: []string{actTarget}, CreatedAt: now, CompletedAt: &now}
	h.mgr.mu.Lock()
	h.mgr.runs[runID] = rec
	h.mgr.mu.Unlock()
	if err := writeTuningJSON(filepath.Join(dir, tuningRunRecordFile), rec); err != nil {
		h.t.Fatal(err)
	}
	spec := tuningRunSpec{SchemaVersion: 1, StrategyIDs: []string{actTarget},
		Overrides: map[string]tuningStrategyOverrides{actTarget: {Dimension: dimension}}}
	if err := writeTuningJSON(filepath.Join(dir, tuningRunSpecFile), spec); err != nil {
		h.t.Fatal(err)
	}
	if err := writeTuningJSON(filepath.Join(dir, tuningRunResultsFile), results); err != nil {
		h.t.Fatal(err)
	}
	return tuningOperationKey{RunID: runID, StrategyID: actTarget, SuggestionKey: "x0"}
}

func exitPayload(scale, stop float64) map[string]any {
	return map[string]any{
		"close_strategy":     map[string]any{"name": "tiered_tp_atr", "params": map[string]any{"tp_tiers": activationLadder(scale)}},
		"stop_loss_atr_mult": stop,
	}
}

func (h *activationHarness) post(key tuningOperationKey) *httptest.ResponseRecorder {
	body, _ := json.Marshal(map[string]string{"run_id": key.RunID, "strategy_id": key.StrategyID, "suggestion_key": key.SuggestionKey})
	return postTuningApply(h.server, string(body), "", "", "localhost")
}

func (h *activationHarness) postWithBoundary(key tuningOperationKey) *httptest.ResponseRecorder {
	done := make(chan struct{})
	go func() {
		defer close(done)
		select {
		case <-h.act.Wake():
			h.boundary()
		case <-time.After(10 * time.Second):
		}
	}()
	rr := h.post(key)
	<-done
	return rr
}

func decodeApply(t *testing.T, rr *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode %q: %v", rr.Body.String(), err)
	}
	return out
}

func requireNoRecord(t *testing.T, h *activationHarness, key tuningOperationKey) {
	t.Helper()
	if rec, ok := h.record(key.id()); ok {
		t.Fatalf("a refusal before the write left a %s record", rec.State)
	}
}

func withHandlerWait(t *testing.T, d time.Duration) {
	prev := tuningActivationHandlerWaitFor
	tuningActivationHandlerWaitFor = d
	t.Cleanup(func() { tuningActivationHandlerWaitFor = prev })
}

func withWriteHook(t *testing.T, hook func(stage string) error) {
	prev := tuningActivationWriteHook
	tuningActivationWriteHook = hook
	t.Cleanup(func() { tuningActivationWriteHook = prev })
}

func TestTuningActivationExitAppliesOneAcknowledgedGeneration(t *testing.T) {
	withHandlerWait(t, 10*time.Second)
	h := newActivationHarness(t, activationTargetStrategy(nil), nil)
	before := h.configBytes()
	key := h.seedRun("20261130T000000000000000Z-exitapply1", tuningDimensionExit, exitPayload(1.25, 2.5), nil)

	rr := h.postWithBoundary(key)
	if rr.Code != http.StatusOK {
		t.Fatalf("apply = %d %s", rr.Code, rr.Body.String())
	}
	if got := decodeApply(t, rr)["reason"]; got != tuningReasonApplied {
		t.Fatalf("reason = %v", got)
	}
	rec, ok := h.record(key.id())
	if !ok || rec.State != tuningActApplied || rec.ActivatedAt == nil || rec.AppliedAt == nil {
		t.Fatalf("record = %+v", rec)
	}
	after := h.configBytes()
	if strings.Contains(string(after), tuningActivationMarkerKey) {
		t.Fatal("the marker stayed after the acknowledgement")
	}
	gen, _ := tuningConfigDigest(after)
	if gen != rec.Generation {
		t.Fatal("the config on disk is not the acknowledged generation")
	}
	inc, _ := tuningConfigDigest(before)
	if rec.IncumbentDigest != inc {
		t.Fatal("the record does not bind the incumbent")
	}
	root, _ := parseConfigRootStrict(after)
	restored := cloneRawRoot(root)
	if err := setStrategyFieldStates(restored, actTarget, rec.Before); err != nil {
		t.Fatal(err)
	}
	if d, _ := tuningRootDigest(restored); d != inc {
		t.Fatal("fields outside the approved patch changed")
	}
	sc := h.runningTarget()
	if sc.StopLossATRMult == nil || *sc.StopLossATRMult != 2.5 || !sc.Paused {
		t.Fatalf("running target stop=%v paused=%v", sc.StopLossATRMult, sc.Paused)
	}
	if got := sc.CloseStrategy.Params["tp_tiers"]; !jsonEqual(got, activationLadder(1.25)) {
		t.Fatalf("running ladder = %v", got)
	}

	retry := h.post(key)
	if retry.Code != http.StatusOK || decodeApply(t, retry)["reason"] != tuningReasonAlreadyApplied {
		t.Fatalf("retry = %d %s", retry.Code, retry.Body.String())
	}
	if string(h.configBytes()) != string(after) {
		t.Fatal("a retry of a completed apply wrote the config again")
	}
	rec2, _ := h.record(key.id())
	if rec2.Generation != rec.Generation || !rec2.ActivatedAt.Equal(*rec.ActivatedAt) {
		t.Fatal("a retry produced a second acknowledged generation")
	}
}

func TestTuningActivationGateAppliesOnlyAllowedRegimes(t *testing.T) {
	withHandlerWait(t, 10*time.Second)
	h := newActivationHarness(t, activationTargetStrategy(map[string]any{"allowed_regimes": []any{"trending_up"}}),
		map[string]any{"regime": map[string]any{"enabled": true, "period": 14, "adx_threshold": 20}})
	key := h.seedRun("20261130T000000000000000Z-gateapply1", tuningDimensionGate,
		map[string]any{"allowed_regimes": []any{"ranging", "trending_up"}}, nil)
	rr := h.postWithBoundary(key)
	if rr.Code != http.StatusOK {
		t.Fatalf("gate apply = %d %s", rr.Code, rr.Body.String())
	}
	sc := h.runningTarget()
	if strings.Join(sc.AllowedRegimes, ",") != "ranging,trending_up" || *sc.StopLossATRMult != 2.0 {
		t.Fatalf("running gate = %v stop = %v", sc.AllowedRegimes, *sc.StopLossATRMult)
	}
	rec, _ := h.record(key.id())
	if len(rec.Patch.Set) != 1 || rec.Patch.Set["allowed_regimes"] == nil || len(rec.Patch.Remove) != 0 {
		t.Fatalf("gate patch = %+v", rec.Patch)
	}

	bad := h.seedRun("20261130T000000000000000Z-gatebadlabel", tuningDimensionGate,
		map[string]any{"allowed_regimes": []any{"not_a_regime"}}, nil)
	before := h.configBytes()
	rr = h.postWithBoundary(bad)
	if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), tuningReasonUnsupportedPatch) {
		t.Fatalf("unknown label = %d %s", rr.Code, rr.Body.String())
	}
	if string(h.configBytes()) != string(before) {
		t.Fatal("a refused gate apply changed the config")
	}
	requireNoRecord(t, h, bad)
}

func TestTuningActivationRefusesBeforeWrite(t *testing.T) {
	withHandlerWait(t, 10*time.Second)
	type setup func(t *testing.T, h *activationHarness)
	cases := []struct {
		name   string
		target map[string]any
		setup  setup
		status int
		reason string
	}{
		{name: "unpaused on disk and in roster", target: activationTargetStrategy(map[string]any{"paused": false}), status: http.StatusConflict, reason: tuningReasonNotPaused},
		{name: "unpaused in the running roster only", target: activationTargetStrategy(nil), status: http.StatusConflict, reason: tuningReasonNotPaused,
			setup: func(t *testing.T, h *activationHarness) {
				h.mu.Lock()
				for i := range h.cfg.Strategies {
					if h.cfg.Strategies[i].ID == actTarget {
						h.cfg.Strategies[i].Paused = false
					}
				}
				h.mu.Unlock()
			}},
		{name: "missing from the running roster", target: activationTargetStrategy(nil), status: http.StatusConflict, reason: tuningReasonNotPaused,
			setup: func(t *testing.T, h *activationHarness) {
				h.mu.Lock()
				h.cfg.Strategies = h.cfg.Strategies[1:]
				h.mu.Unlock()
			}},
		{name: "open position row", target: activationTargetStrategy(nil), status: http.StatusConflict, reason: tuningReasonNotFlat,
			setup: func(t *testing.T, h *activationHarness) {
				h.mu.Lock()
				h.state.Strategies[actTarget].Positions["BTC"] = &Position{Symbol: "BTC", Quantity: 0.01, InitialQuantity: 0.01, AvgCost: 100, Side: "long",
					OwnerStrategyID: actTarget, TradePositionID: "p1", OpenedAt: time.Unix(1700000000, 0).UTC()}
				h.mu.Unlock()
				for part, err := range h.store.SaveAll(h.state) {
					if err != nil {
						t.Fatalf("save %v: %v", part, err)
					}
				}
				h.mu.Lock()
				delete(h.state.Strategies[actTarget].Positions, "BTC")
				h.mu.Unlock()
			}},
		{name: "queued manual action row", target: activationTargetStrategy(nil), status: http.StatusConflict, reason: tuningReasonNotFlat,
			setup: func(t *testing.T, h *activationHarness) {
				if err := h.store.InsertPendingManualAction(PendingManualAction{StrategyID: actTarget, Action: "open", Symbol: "BTC", Side: "long", Quantity: 0.01, FillPrice: 100}); err != nil {
					t.Fatal(err)
				}
			}},
		{name: "unresolved entry intent row", target: activationTargetStrategy(nil), status: http.StatusConflict, reason: tuningReasonNotFlat,
			setup: func(t *testing.T, h *activationHarness) {
				db, err := h.store.dbForStrategy(actTarget)
				if err != nil {
					t.Fatal(err)
				}
				sid, _ := db.toStorageID(actTarget)
				if _, err := db.db.Exec(`INSERT INTO entry_order_intents (intent_id, scope, strategy_id, symbol, interval_ms, target_side, bar_open_ms, decision_boundary_ms, cutoff_ms, provider, client_order_id, status, created_at_ms, updated_at_ms)
					VALUES ('i1','paper',?,'BTC',3600000,'long',1,2,3,'hyperliquid','c1','submitting',1,1)`, sid); err != nil {
					t.Fatal(err)
				}
			}},
		{name: "replay mirror in the running config", target: activationTargetStrategy(nil), status: http.StatusConflict, reason: tuningReasonNotFlat,
			setup: func(t *testing.T, h *activationHarness) {
				h.mu.Lock()
				for i := range h.cfg.Strategies {
					if h.cfg.Strategies[i].ID == actTarget {
						h.cfg.Strategies[i].ReplaySharing = ReplaySharingLiveMirror
						h.cfg.Strategies[i].ReplaySourceID = actPeer
					}
				}
				h.mu.Unlock()
			}},
		{name: "replay sharing on disk", target: activationTargetStrategy(nil), status: http.StatusConflict, reason: tuningReasonNotFlat,
			setup: func(t *testing.T, h *activationHarness) {
				root, _ := parseConfigRootStrict(h.configBytes())
				list, _ := configStrategies(root)
				var target map[string]any
				_ = json.Unmarshal(list[0], &target)
				target["replay_sharing"] = "live_mirror"
				list[0], _ = json.Marshal(target)
				_ = setConfigStrategies(root, list)
				out, _ := encodeConfigRoot(root)
				if err := os.WriteFile(h.configPath, out, 0o600); err != nil {
					t.Fatal(err)
				}
			}},
		{name: "evidence dependency drift", target: activationTargetStrategy(nil), status: http.StatusConflict, reason: tuningReasonBaselineDrift,
			setup: func(t *testing.T, h *activationHarness) {
				root, _ := parseConfigRootStrict(h.configBytes())
				list, _ := configStrategies(root)
				var peer map[string]any
				_ = json.Unmarshal(list[1], &peer)
				peer["capital"] = 777
				list[1], _ = json.Marshal(peer)
				_ = setConfigStrategies(root, list)
				out, _ := encodeConfigRoot(root)
				if err := os.WriteFile(h.configPath, out, 0o600); err != nil {
					t.Fatal(err)
				}
			}},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			h := newActivationHarness(t, tc.target, nil)
			key := h.seedRun("20261130T000000000000000Z-refuse0001", tuningDimensionExit, exitPayload(1.25, 2.5), nil)
			if tc.setup != nil {
				tc.setup(t, h)
			}
			before := h.configBytes()
			rr := h.postWithBoundary(key)
			if rr.Code != tc.status || decodeApply(t, rr)["reason"] != tc.reason {
				t.Fatalf("apply = %d %s, want %d %s", rr.Code, rr.Body.String(), tc.status, tc.reason)
			}
			if string(h.configBytes()) != string(before) {
				t.Fatal("a refusal before the write changed the config")
			}
			requireNoRecord(t, h, key)
		})
	}
}

func TestTuningActivationPauseOnlyEditKeepsEvidence(t *testing.T) {
	withHandlerWait(t, 10*time.Second)
	h := newActivationHarness(t, activationTargetStrategy(map[string]any{"paused": false}), nil)
	key := h.seedRun("20261130T000000000000000Z-pauseonly1", tuningDimensionExit, exitPayload(1.25, 2.5), nil)
	pause := httptest.NewRequest(http.MethodPost, "/api/strategies/"+actTarget+"/pause", strings.NewReader(`{"paused":true}`))
	pause.Host = "localhost"
	pause.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.server.reloadConfig = func() error { return h.reload(nil) }
	h.server.handleAPIStrategyPause(w, pause, actTarget)
	if w.Code != http.StatusOK {
		t.Fatalf("pause = %d %s", w.Code, w.Body.String())
	}
	rr := h.postWithBoundary(key)
	if rr.Code != http.StatusOK {
		t.Fatalf("apply after a pause-only edit = %d %s", rr.Code, rr.Body.String())
	}
}

type fakeVenue struct {
	mu        sync.Mutex
	orders    []string
	positions []HLPosition
	err       error
	stale     bool
	during    func()
}

func (f *fakeVenue) read(_ context.Context, account, coin string) (tuningVenueFlatEvidence, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.during != nil {
		f.during()
	}
	if f.err != nil {
		return tuningVenueFlatEvidence{}, f.err
	}
	at := time.Now().UTC()
	if f.stale {
		at = at.Add(-time.Hour)
	}
	return tuningVenueFlatEvidence{Account: account, Coin: coin, Orders: f.orders, Positions: f.positions, ReadAt: at}, nil
}

func TestTuningActivationLiveFlatProof(t *testing.T) {
	withHandlerWait(t, 10*time.Second)
	t.Setenv("HYPERLIQUID_ACCOUNT_ADDRESS", "0x"+strings.Repeat("ab", 20))
	t.Setenv("HYPERLIQUID_SECRET_KEY", "0x"+strings.Repeat("cd", 32))
	live := activationTargetStrategy(map[string]any{"args": []any{"sma_crossover", "BTC", "1h", "--mode=live"}, "allow_no_edge": true})
	cases := []struct {
		name   string
		venue  *fakeVenue
		reason string
		code   int
	}{
		{name: "flat account applies", venue: &fakeVenue{positions: []HLPosition{{Coin: "ETH", Size: 1}}}, code: http.StatusOK, reason: tuningReasonApplied},
		{name: "open order on the coin", venue: &fakeVenue{orders: []string{"42"}}, code: http.StatusConflict, reason: tuningReasonNotFlat},
		{name: "position on the coin", venue: &fakeVenue{positions: []HLPosition{{Coin: "BTC", Size: -0.1}}}, code: http.StatusConflict, reason: tuningReasonNotFlat},
		{name: "unreadable venue", venue: &fakeVenue{err: errors.New("http 500")}, code: http.StatusConflict, reason: tuningReasonNotFlat},
		{name: "stale venue evidence", venue: &fakeVenue{stale: true}, code: http.StatusConflict, reason: tuningReasonNotFlat},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			h := newActivationHarness(t, live, nil)
			h.venue = tc.venue.read
			key := h.seedRun("20261130T000000000000000Z-livevenue01", tuningDimensionExit, exitPayload(1.25, 2.5), nil)
			before := h.configBytes()
			rr := h.postWithBoundary(key)
			if rr.Code != tc.code || decodeApply(t, rr)["reason"] != tc.reason {
				t.Fatalf("apply = %d %s", rr.Code, rr.Body.String())
			}
			if tc.code != http.StatusOK {
				if string(h.configBytes()) != string(before) {
					t.Fatal("a refused live apply changed the config")
				}
				requireNoRecord(t, h, key)
			}
		})
	}
	t.Run("competing queue write during the venue read", func(t *testing.T) {
		h := newActivationHarness(t, live, nil)
		v := &fakeVenue{}
		v.during = func() {
			_ = h.store.InsertPendingManualAction(PendingManualAction{StrategyID: actTarget, Action: "open", Symbol: "BTC", Side: "long", Quantity: 0.01, FillPrice: 100})
		}
		h.venue = v.read
		key := h.seedRun("20261130T000000000000000Z-livevenue02", tuningDimensionExit, exitPayload(1.25, 2.5), nil)
		before := h.configBytes()
		rr := h.postWithBoundary(key)
		if rr.Code != http.StatusConflict || decodeApply(t, rr)["reason"] != tuningReasonNotFlat {
			t.Fatalf("apply = %d %s", rr.Code, rr.Body.String())
		}
		if string(h.configBytes()) != string(before) {
			t.Fatal("a competing write did not keep the config byte-identical")
		}
		requireNoRecord(t, h, key)
	})
	t.Run("competing config write during the venue read", func(t *testing.T) {
		h := newActivationHarness(t, live, nil)
		v := &fakeVenue{}
		v.during = func() {
			raw := h.configBytes()
			_ = os.WriteFile(h.configPath, append(raw, ' '), 0o600)
		}
		h.venue = v.read
		key := h.seedRun("20261130T000000000000000Z-livevenue03", tuningDimensionExit, exitPayload(1.25, 2.5), nil)
		rr := h.postWithBoundary(key)
		if rr.Code != http.StatusConflict || decodeApply(t, rr)["reason"] != tuningReasonBaselineDrift {
			t.Fatalf("apply = %d %s", rr.Code, rr.Body.String())
		}
		requireNoRecord(t, h, key)
	})
}

func TestTuningActivationInterruptionAndRecovery(t *testing.T) {
	withHandlerWait(t, 50*time.Millisecond)

	t.Run("before the config write", func(t *testing.T) {
		h := newActivationHarness(t, activationTargetStrategy(nil), nil)
		key := h.seedRun("20261130T000000000000000Z-intrbefore", tuningDimensionExit, exitPayload(1.25, 2.5), nil)
		before := h.configBytes()
		withWriteHook(t, func(stage string) error {
			if stage == "config" {
				return errors.New("injected crash before the rename")
			}
			return nil
		})
		_ = h.post(key)
		h.boundary()
		if string(h.configBytes()) != string(before) {
			t.Fatal("an interrupted write changed the config")
		}
		requireNoRecord(t, h, key)
	})

	crashAfterWrite := func(t *testing.T, h *activationHarness, key tuningOperationKey) {
		t.Helper()
		calls := 0
		withWriteHook(t, func(stage string) error {
			if stage == "record" {
				calls++
				if calls == 2 {
					return errors.New("injected crash after the config write")
				}
			}
			return nil
		})
		_ = h.post(key)
		h.boundary()
		tuningActivationWriteHook = nil
		if !strings.Contains(string(h.configBytes()), tuningActivationMarkerKey) {
			t.Fatal("the crash left no marked candidate on disk")
		}
		if rec, ok := h.record(key.id()); !ok || rec.State != tuningActPendingWrite {
			t.Fatalf("record after crash = %+v", rec)
		}
	}

	t.Run("after the config write, then restart", func(t *testing.T) {
		h := newActivationHarness(t, activationTargetStrategy(nil), nil)
		key := h.seedRun("20261130T000000000000000Z-intrafter1", tuningDimensionExit, exitPayload(1.25, 2.5), nil)
		crashAfterWrite(t, h, key)
		if err := h.reload(nil); err == nil || !strings.Contains(err.Error(), "not acknowledged") {
			t.Fatalf("ordinary reload with a marker = %v", err)
		}
		cand := h.configBytes()
		r := h.restart()
		if sc := r.runningTarget(); *sc.StopLossATRMult != 2.0 || !sc.Paused {
			t.Fatalf("restart started the unacknowledged candidate: stop=%v", *sc.StopLossATRMult)
		}
		r.server.tuning = nil
		if err := os.RemoveAll(filepath.Join(r.mgr.rootDir, key.RunID)); err != nil {
			t.Fatal(err)
		}
		r.boundary()
		rec, _ := r.record(key.id())
		if rec.State != tuningActApplied {
			t.Fatalf("recovery state = %s %s", rec.State, rec.Detail)
		}
		if sc := r.runningTarget(); *sc.StopLossATRMult != 2.5 {
			t.Fatal("recovery did not activate the verified candidate")
		}
		gen, _ := tuningConfigDigest(r.configBytes())
		cg, _ := tuningConfigDigest(cand)
		if gen != cg || gen != rec.Generation {
			t.Fatal("recovery wrote a second patch instead of activating the candidate on disk")
		}
		req := httptest.NewRequest(http.MethodGet, "/api/tuning/runs/"+key.RunID, nil)
		w := httptest.NewRecorder()
		r.server.tuning = r.mgr
		r.server.handleAPITuningRun(w, req)
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"state":"applied"`) {
			t.Fatalf("operation-only detail = %d %s", w.Code, w.Body.String())
		}
	})

	t.Run("after effective activation, before the acknowledgement", func(t *testing.T) {
		h := newActivationHarness(t, activationTargetStrategy(nil), nil)
		key := h.seedRun("20261130T000000000000000Z-intrack001", tuningDimensionExit, exitPayload(1.25, 2.5), nil)
		calls := 0
		withWriteHook(t, func(stage string) error {
			if stage == "record" {
				calls++
				if calls == 3 {
					return errors.New("injected crash before the acknowledgement")
				}
			}
			return nil
		})
		_ = h.post(key)
		h.boundary()
		tuningActivationWriteHook = nil
		if *h.runningTarget().StopLossATRMult != 2.5 {
			t.Fatal("the candidate was not effective before the injected crash")
		}
		rec, _ := h.record(key.id())
		if rec.State != tuningActWritten {
			t.Fatalf("record = %s", rec.State)
		}
		if msg := tuningActivationEntryHold(h.configPath)(actTarget); msg == "" {
			t.Fatal("the entry hold is not active while the acknowledgement is pending")
		}
		snapshot := h.configBytes()
		recordSnapshot, _ := os.ReadFile(h.act.recordPath)
		h.boundary()
		if rec, _ := h.record(key.id()); rec.State != tuningActApplied || *h.runningTarget().StopLossATRMult != 2.5 {
			t.Fatalf("same-process recovery = %s %s", rec.State, rec.Detail)
		}
		if err := os.WriteFile(h.configPath, snapshot, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(h.act.recordPath, recordSnapshot, 0o600); err != nil {
			t.Fatal(err)
		}
		r := h.restart()
		if *r.runningTarget().StopLossATRMult != 2.0 {
			t.Fatal("an unacknowledged activation started effective after restart")
		}
		r.boundary()
		rec, _ = r.record(key.id())
		if rec.State != tuningActApplied || *r.runningTarget().StopLossATRMult != 2.5 {
			t.Fatalf("recovery = %s", rec.State)
		}
		if msg := tuningActivationEntryHold(r.configPath)(actTarget); msg != "" {
			t.Fatalf("hold kept after acknowledgement: %s", msg)
		}
	})

	t.Run("recovery restores the running incumbent when the strategy is no longer flat", func(t *testing.T) {
		h := newActivationHarness(t, activationTargetStrategy(nil), nil)
		key := h.seedRun("20261130T000000000000000Z-intrnotflat", tuningDimensionExit, exitPayload(1.25, 2.5), nil)
		before := h.configBytes()
		crashAfterWrite(t, h, key)
		r := h.restart()
		if err := r.store.InsertPendingManualAction(PendingManualAction{StrategyID: actTarget, Action: "open", Symbol: "BTC", Side: "long", Quantity: 0.01, FillPrice: 100}); err != nil {
			t.Fatal(err)
		}
		r.boundary()
		requireRestoredWithoutFlatProof(t, r, key, before)
	})

	t.Run("reload refusal restores the incumbent", func(t *testing.T) {
		h := newActivationHarness(t, activationTargetStrategy(nil), nil)
		key := h.seedRun("20261130T000000000000000Z-reloadrefu", tuningDimensionExit, exitPayload(1.25, 2.5), nil)
		before := h.configBytes()
		h.reloadHook = func(allow *tuningActivationMarker) error {
			if allow != nil {
				return errors.New("injected reload refusal")
			}
			return nil
		}
		_ = h.post(key)
		h.boundary()
		rec, _ := h.record(key.id())
		if rec.State != tuningActRefused {
			t.Fatalf("record = %s %s", rec.State, rec.Detail)
		}
		a, _ := tuningConfigDigest(before)
		b, _ := tuningConfigDigest(h.configBytes())
		if a != b || strings.Contains(string(h.configBytes()), tuningActivationMarkerKey) {
			t.Fatal("the incumbent was not restored")
		}
		if *h.runningTarget().StopLossATRMult != 2.0 {
			t.Fatal("the running settings are not the incumbent")
		}
	})

	t.Run("config drift while pending needs operator review", func(t *testing.T) {
		h := newActivationHarness(t, activationTargetStrategy(nil), nil)
		key := h.seedRun("20261130T000000000000000Z-intrdrift1", tuningDimensionExit, exitPayload(1.25, 2.5), nil)
		crashAfterWrite(t, h, key)
		root, _ := parseConfigRootStrict(h.configBytes())
		list, _ := configStrategies(root)
		var target map[string]any
		_ = json.Unmarshal(list[0], &target)
		target["paused"] = false
		list[0], _ = json.Marshal(target)
		_ = setConfigStrategies(root, list)
		out, _ := encodeConfigRoot(root)
		if err := os.WriteFile(h.configPath, out, 0o600); err != nil {
			t.Fatal(err)
		}
		r := h.restart()
		if sc := r.runningTarget(); !sc.Paused {
			t.Fatal("an unprovable activation did not start held and paused")
		}
		r.boundary()
		rec, _ := r.record(key.id())
		if rec.State != tuningActManualReview {
			t.Fatalf("record = %s", rec.State)
		}
		if err := r.reload(nil); err == nil {
			t.Fatal("an ordinary reload ran with an unprovable marker on disk")
		}
		if msg := tuningActivationEntryHold(r.configPath)(actTarget); msg == "" {
			t.Fatal("entry is not held during operator review")
		}
		var stdout, stderr strings.Builder
		if code := runTuningActivationTo([]string{"--config", r.configPath, "--resolve", key.id(), "--confirm-reviewed"}, &stdout, &stderr); code == 0 {
			t.Fatal("resolve ran while the marker is still on disk")
		}
		root2, _ := parseConfigRootStrict(r.configBytes())
		delete(root2, tuningActivationMarkerKey)
		_ = setStrategyFieldStates(root2, actTarget, rec.Before)
		out2, _ := encodeConfigRoot(root2)
		if err := os.WriteFile(r.configPath, out2, 0o600); err != nil {
			t.Fatal(err)
		}
		stdout.Reset()
		stderr.Reset()
		if code := runTuningActivationTo([]string{"--config", r.configPath, "--resolve", key.id(), "--confirm-reviewed"}, &stdout, &stderr); code != 0 {
			t.Fatalf("resolve = %d %s", code, stderr.String())
		}
		if msg := tuningActivationEntryHold(r.configPath)(actTarget); msg != "" {
			t.Fatalf("the hold stayed after the operator resolved it: %s", msg)
		}
	})

	t.Run("missing record restores the incumbent from the marker", func(t *testing.T) {
		h := newActivationHarness(t, activationTargetStrategy(nil), nil)
		key := h.seedRun("20261130T000000000000000Z-intrnorec1", tuningDimensionExit, exitPayload(1.25, 2.5), nil)
		before := h.configBytes()
		crashAfterWrite(t, h, key)
		if err := os.Remove(h.act.recordPath); err != nil {
			t.Fatal(err)
		}
		r := h.restart()
		r.boundary()
		a, _ := tuningConfigDigest(before)
		b, _ := tuningConfigDigest(r.configBytes())
		if a != b || *r.runningTarget().StopLossATRMult != 2.0 {
			t.Fatal("a marker alone activated the candidate")
		}
		rec, ok := r.record(key.id())
		if !ok || rec.State != tuningActRefused {
			t.Fatalf("record = %+v", rec)
		}
	})

	t.Run("unreadable record blocks writes and reloads", func(t *testing.T) {
		h := newActivationHarness(t, activationTargetStrategy(nil), nil)
		key := h.seedRun("20261130T000000000000000Z-intrbadrec", tuningDimensionExit, exitPayload(1.25, 2.5), nil)
		before := h.configBytes()
		crashAfterWrite(t, h, key)
		if err := os.WriteFile(h.act.recordPath, []byte("{not json"), 0o600); err != nil {
			t.Fatal(err)
		}
		if msg := tuningActivationEntryHold(h.configPath)(actTarget); msg == "" {
			t.Fatal("an unreadable record did not hold entry")
		}
		if err := h.reload(nil); err == nil {
			t.Fatal("a reload ran with an unreadable record")
		}
		r := h.restart()
		if *r.runningTarget().StopLossATRMult != 2.0 {
			t.Fatal("an unreadable record let the candidate start")
		}
		r.boundary()
		a, _ := tuningConfigDigest(before)
		b, _ := tuningConfigDigest(r.configBytes())
		if a != b {
			t.Fatal("recovery did not restore the incumbent from the marker")
		}
	})
}

func TestTuningActivationHoldBlocksUnpauseAndConfigWrites(t *testing.T) {
	withHandlerWait(t, 50*time.Millisecond)
	h := newActivationHarness(t, activationTargetStrategy(nil), nil)
	key := h.seedRun("20261130T000000000000000Z-holdwrites", tuningDimensionExit, exitPayload(1.25, 2.5), nil)
	calls := 0
	withWriteHook(t, func(stage string) error {
		if stage == "record" {
			calls++
			if calls == 2 {
				return errors.New("injected crash after the config write")
			}
		}
		return nil
	})
	_ = h.post(key)
	h.boundary()
	tuningActivationWriteHook = nil

	pause := httptest.NewRequest(http.MethodPost, "/api/strategies/"+actTarget+"/pause", strings.NewReader(`{"paused":false}`))
	pause.Host = "localhost"
	pause.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.server.handleAPIStrategyPause(w, pause, actTarget)
	if w.Code != http.StatusConflict {
		t.Fatalf("dashboard unpause during a pending activation = %d %s", w.Code, w.Body.String())
	}
	err := h.server.mutateConfigRoot(func(root map[string]json.RawMessage) error {
		root["interval_seconds"] = json.RawMessage("120")
		return nil
	})
	if err == nil {
		t.Fatal("a Discord or dashboard config mutation ran during a pending activation")
	}
	h.boundary()
	if rec, _ := h.record(key.id()); rec.State != tuningActApplied {
		t.Fatalf("record = %s", rec.State)
	}
	w = httptest.NewRecorder()
	h.server.reloadConfig = func() error { return h.reload(nil) }
	pause = httptest.NewRequest(http.MethodPost, "/api/strategies/"+actTarget+"/pause", strings.NewReader(`{"paused":false}`))
	pause.Host = "localhost"
	pause.Header.Set("Content-Type", "application/json")
	h.server.handleAPIStrategyPause(w, pause, actTarget)
	if w.Code != http.StatusOK {
		t.Fatalf("unpause after the acknowledgement = %d %s", w.Code, w.Body.String())
	}
}

func TestTuningActivationManualReviewStartsHeldAndPaused(t *testing.T) {
	dir := t.TempDir()
	path := writeActivationConfig(t, dir, activationTargetStrategy(map[string]any{"paused": false}), nil)
	recordPath, err := tuningActivationRecordPath(path)
	if err != nil {
		t.Fatal(err)
	}
	key := tuningOperationKey{RunID: "20261130T000000000000000Z-manualrev1", StrategyID: actTarget, SuggestionKey: "x0"}
	now := time.Now().UTC()
	if err := upsertTuningActivationRecord(recordPath, tuningActivationRecord{OperationID: key.id(), Operation: key, Dimension: tuningDimensionExit,
		State: tuningActManualReview, Reason: tuningReasonManualReview, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	cfg, holds, _, err := loadStartupConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := holds[actTarget]; !ok {
		t.Fatal("no startup hold")
	}
	for _, sc := range cfg.Strategies {
		if sc.ID == actTarget && !sc.Paused {
			t.Fatal("a held strategy started unpaused")
		}
	}
	if !pausedBlocksSignal(1, 0, 0, "", true, true) || pausedBlocksSignal(-1, 1, 1, "long", true, false) {
		t.Fatal("the pause hold must block entries and pass closes")
	}
}

func requireRestoredWithoutFlatProof(t *testing.T, r *activationHarness, key tuningOperationKey, before []byte) {
	t.Helper()
	rec, _ := r.record(key.id())
	if rec.State != tuningActRefused || rec.ActivatedAt != nil {
		t.Fatalf("record = %s %s", rec.State, rec.Detail)
	}
	if !strings.Contains(rec.Detail, "could not prove the strategy paused and flat") {
		t.Fatalf("record detail = %s", rec.Detail)
	}
	a, _ := tuningConfigDigest(before)
	b, _ := tuningConfigDigest(r.configBytes())
	if a != b || strings.Contains(string(r.configBytes()), tuningActivationMarkerKey) {
		t.Fatal("the incumbent is not on disk after a recovery without a flat proof")
	}
	if sc := r.runningTarget(); *sc.StopLossATRMult != 2.0 || !sc.Paused {
		t.Fatalf("running target after recovery: stop=%v paused=%v", *sc.StopLossATRMult, sc.Paused)
	}
	if paused, found := strategyPausedInRoot(mustRoot(t, r.configBytes()), actTarget); !found || !paused {
		t.Fatal("the target is not paused on disk")
	}
	if r.alertCount(key.id()) != 1 {
		t.Fatalf("operator alerts = %v", r.alerts)
	}
	if code := r.setPaused(actPeer, true); code != http.StatusOK {
		t.Fatalf("pause of a different strategy after recovery = %d", code)
	}
	if paused, _ := strategyPausedInRoot(mustRoot(t, r.configBytes()), actPeer); !paused {
		t.Fatal("the peer pause did not reach the config")
	}
	if msg := tuningActivationEntryHold(r.configPath)(actTarget); msg != "" {
		t.Fatalf("the refused activation still holds entry: %s", msg)
	}
	r.boundary()
	if r.alertCount(key.id()) != 1 {
		t.Fatal("a later boundary repeated the alert")
	}
}

func mustRoot(t *testing.T, raw []byte) map[string]json.RawMessage {
	t.Helper()
	root, err := parseConfigRootStrict(raw)
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func TestTuningActivationLiveRecoveryWithoutFlatProof(t *testing.T) {
	withHandlerWait(t, 50*time.Millisecond)
	t.Setenv("HYPERLIQUID_ACCOUNT_ADDRESS", "0x"+strings.Repeat("ab", 20))
	t.Setenv("HYPERLIQUID_SECRET_KEY", "0x"+strings.Repeat("cd", 32))
	live := activationTargetStrategy(map[string]any{"args": []any{"sma_crossover", "BTC", "1h", "--mode=live"}, "allow_no_edge": true})
	crashAt := func(t *testing.T, h *activationHarness, key tuningOperationKey, call int, want string) {
		t.Helper()
		calls := 0
		withWriteHook(t, func(stage string) error {
			if stage == "record" {
				calls++
				if calls == call {
					return errors.New("injected crash")
				}
			}
			return nil
		})
		_ = h.post(key)
		h.boundary()
		tuningActivationWriteHook = nil
		if !strings.Contains(string(h.configBytes()), tuningActivationMarkerKey) {
			t.Fatal("the crash left no marked candidate on disk")
		}
		if rec, ok := h.record(key.id()); !ok || rec.State != want {
			t.Fatalf("record after crash = %+v", rec)
		}
	}

	t.Run("restart with a written record and an unreadable venue", func(t *testing.T) {
		h := newActivationHarness(t, live, nil)
		h.venue = (&fakeVenue{}).read
		key := h.seedRun("20261130T000000000000000Z-livercvr01", tuningDimensionExit, exitPayload(1.25, 2.5), nil)
		before := h.configBytes()
		crashAt(t, h, key, 3, tuningActWritten)
		r := h.restart()
		r.venue = (&fakeVenue{err: errors.New("http 500")}).read
		if *r.runningTarget().StopLossATRMult != 2.0 {
			t.Fatal("restart started the unacknowledged candidate")
		}
		r.boundary()
		requireRestoredWithoutFlatProof(t, r, key, before)
	})

	t.Run("restart with a pending record and a peer position on the coin", func(t *testing.T) {
		h := newActivationHarness(t, live, nil)
		h.venue = (&fakeVenue{}).read
		key := h.seedRun("20261130T000000000000000Z-livercvr02", tuningDimensionExit, exitPayload(1.25, 2.5), nil)
		before := h.configBytes()
		crashAt(t, h, key, 2, tuningActPendingWrite)
		r := h.restart()
		r.venue = (&fakeVenue{positions: []HLPosition{{Coin: "BTC", Size: 0.3}}}).read
		r.boundary()
		requireRestoredWithoutFlatProof(t, r, key, before)
	})

	t.Run("in process, the acknowledgement fails and then the venue fails", func(t *testing.T) {
		h := newActivationHarness(t, live, nil)
		h.venue = (&fakeVenue{}).read
		key := h.seedRun("20261130T000000000000000Z-livercvr03", tuningDimensionExit, exitPayload(1.25, 2.5), nil)
		calls := 0
		withWriteHook(t, func(stage string) error {
			if stage == "record" {
				calls++
				if calls == 3 || calls == 4 {
					return errors.New("injected acknowledgement failure")
				}
			}
			return nil
		})
		reloads := 0
		h.reloadHook = func(allow *tuningActivationMarker) error {
			reloads++
			return nil
		}
		_ = h.post(key)
		h.boundary()
		if *h.runningTarget().StopLossATRMult != 2.5 || reloads != 1 {
			t.Fatalf("the candidate was not effective after the first boundary (reloads=%d)", reloads)
		}
		h.venue = (&fakeVenue{err: errors.New("http 500")}).read
		h.boundary()
		rec, _ := h.record(key.id())
		if rec.State != tuningActWritten || *h.runningTarget().StopLossATRMult != 2.5 || !h.runningTarget().Paused {
			t.Fatalf("a failed acknowledgement retry changed the effective settings: %s", rec.State)
		}
		if reloads != 1 {
			t.Fatalf("recovery reloaded without a flat proof (reloads=%d)", reloads)
		}
		if msg := tuningActivationEntryHold(h.configPath)(actTarget); msg == "" {
			t.Fatal("the target is not held while the acknowledgement is pending")
		}
		if h.alertCount(key.id()) != 1 {
			t.Fatalf("operator alerts = %v", h.alerts)
		}
		h.boundary()
		rec, _ = h.record(key.id())
		if rec.State != tuningActApplied || *h.runningTarget().StopLossATRMult != 2.5 || !h.runningTarget().Paused {
			t.Fatalf("acknowledgement retry = %s %s", rec.State, rec.Detail)
		}
		if reloads != 1 {
			t.Fatalf("the acknowledgement retry reloaded the config (reloads=%d)", reloads)
		}
		if strings.Contains(string(h.configBytes()), tuningActivationMarkerKey) {
			t.Fatal("the marker stayed after the acknowledgement")
		}
	})
}

func TestTuningActivationRecordsBelongToTheirConfig(t *testing.T) {
	withHandlerWait(t, 50*time.Millisecond)
	dir := t.TempDir()
	pathA := writeActivationConfigAt(t, filepath.Join(dir, "a.json"), activationTargetStrategy(nil), map[string]any{"db_file": filepath.Join(dir, "a.db")})
	pathB := writeActivationConfigAt(t, filepath.Join(dir, "b.json"), activationTargetStrategy(nil), map[string]any{"db_file": filepath.Join(dir, "b.db")})
	recA, _ := tuningActivationRecordPath(pathA)
	recB, _ := tuningActivationRecordPath(pathB)
	if recA == recB {
		t.Fatalf("two configs in one directory share the record %s", recA)
	}
	cfgA, err := LoadConfig(pathA)
	if err != nil {
		t.Fatal(err)
	}
	a := newActivationHarnessAt(t, pathA, cfgA)
	key := a.seedRun("20261130T000000000000000Z-twoconfigs", tuningDimensionExit, exitPayload(1.25, 2.5), nil)
	calls := 0
	withWriteHook(t, func(stage string) error {
		if stage == "record" {
			calls++
			if calls == 2 {
				return errors.New("injected crash after the config write")
			}
		}
		return nil
	})
	_ = a.post(key)
	a.boundary()
	tuningActivationWriteHook = nil
	if rec, ok := a.record(key.id()); !ok || rec.State != tuningActPendingWrite {
		t.Fatalf("A record = %+v", rec)
	}
	recordSnapshot, err := os.ReadFile(recA)
	if err != nil {
		t.Fatal(err)
	}
	configSnapshot := a.configBytes()

	cfgB, holdsB, _, err := loadStartupConfig(pathB)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := holdsB[actTarget]; ok {
		t.Fatal("B started with a hold from A's record")
	}
	b := newActivationHarnessAt(t, pathB, cfgB)
	b.boundary()
	if got, _ := os.ReadFile(recA); string(got) != string(recordSnapshot) {
		t.Fatal("B's boundary rewrote A's record")
	}
	if string(a.configBytes()) != string(configSnapshot) {
		t.Fatal("B's boundary changed A's config")
	}
	if msg := tuningActivationEntryHold(pathB)(actTarget); msg != "" {
		t.Fatalf("B holds entry on A's record: %s", msg)
	}
	if code := b.setPaused(actPeer, true); code != http.StatusOK {
		t.Fatalf("B config write while A's activation is in flight = %d", code)
	}

	r := a.restart()
	if msg := tuningActivationEntryHold(r.configPath)(actTarget); msg == "" {
		t.Fatal("A's record no longer holds A after the restart")
	}
	r.boundary()
	if rec, _ := r.record(key.id()); rec.State != tuningActApplied {
		t.Fatalf("A recovery = %s %s", rec.State, rec.Detail)
	}
}

func TestTuningActivationBoundaryLeavesProcessStdoutAlone(t *testing.T) {
	withHandlerWait(t, 10*time.Second)
	saved := os.Stdout
	stop := make(chan struct{})
	var swapped, prints int
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			if os.Stdout != saved {
				swapped++
			}
			fmt.Printf("%s", "")
			prints++
		}
	}()

	h := newActivationHarness(t, activationTargetStrategy(nil), nil)
	key := h.seedRun("20261130T000000000000000Z-stdoutappl", tuningDimensionExit, exitPayload(1.25, 2.5), nil)
	if rr := h.postWithBoundary(key); rr.Code != http.StatusOK {
		t.Fatalf("apply = %d %s", rr.Code, rr.Body.String())
	}
	if rec, _ := h.record(key.id()); rec.State != tuningActApplied {
		t.Fatalf("record = %s", rec.State)
	}
	if os.Stdout != saved {
		t.Fatal("an applied activation left os.Stdout replaced")
	}

	r := newActivationHarness(t, activationTargetStrategy(nil), nil)
	rkey := r.seedRun("20261130T000000000000000Z-stdoutrefu", tuningDimensionExit, exitPayload(1.25, 2.5), nil)
	r.reloadHook = func(allow *tuningActivationMarker) error {
		if allow != nil {
			return errors.New("injected reload refusal")
		}
		return nil
	}
	_ = r.postWithBoundary(rkey)
	if rec, _ := r.record(rkey.id()); rec.State != tuningActRefused || rec.WrittenAt == nil {
		t.Fatalf("record = %s written=%v", rec.State, rec.WrittenAt)
	}
	if os.Stdout != saved {
		t.Fatal("an activation refused after the write left os.Stdout replaced")
	}

	close(stop)
	wg.Wait()
	if prints == 0 {
		t.Fatal("the concurrent printer never ran")
	}
	if swapped != 0 {
		t.Fatalf("the concurrent printer saw a replaced os.Stdout %d times", swapped)
	}
}
