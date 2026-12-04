package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func roITStrategy(id string, allowed bool) map[string]any {
	return map[string]any{
		"id": id, "type": "perps", "platform": "hyperliquid", "script": "shared_scripts/check_hyperliquid.py",
		"args": []any{"breakout", "BTC", "1h", "--mode=paper"}, "capital": 1000, "leverage": 1, "max_drawdown_pct": 90,
		"allowed_regimes":         []any{"trending_up"},
		"close_strategy":          map[string]any{"name": "tiered_tp_pct"},
		"regime_override_allowed": allowed,
	}
}

func roITLoad(t *testing.T, dir string, strategies ...map[string]any) *Config {
	t.Helper()
	list := make([]any, 0, len(strategies))
	for _, s := range strategies {
		list = append(list, s)
	}
	blob, err := json.Marshal(map[string]any{
		"config_version": CurrentConfigVersion, "interval_seconds": 3600,
		"db_file": filepath.Join(dir, "state.db"), "log_dir": filepath.Join(dir, "logs"),
		"regime":     map[string]any{"enabled": true},
		"strategies": list,
	})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, blob, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfigReadOnly(path)
	if err != nil {
		t.Fatalf("LoadConfigReadOnly: %v", err)
	}
	return cfg
}

type roITHarness struct {
	t     *testing.T
	cfg   *Config
	store *StateStore
	op    *regimeOverrideOperator
	now   time.Time
	sent  []string
	reply func() (bool, bool, error)
}

func newROITHarness(t *testing.T, cfg *Config, store *StateStore) *roITHarness {
	t.Helper()
	h := &roITHarness{t: t, cfg: cfg, store: store, op: newRegimeOverrideOperator(), now: time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)}
	h.reply = func() (bool, bool, error) { return true, true, nil }
	prev := regimeOverrideAlertSenderFor
	regimeOverrideAlertSenderFor = func(*MultiNotifier) regimeOverrideAlertSender {
		return func(msg string) (bool, bool, error) {
			h.sent = append(h.sent, msg)
			return h.reply()
		}
	}
	t.Cleanup(func() {
		regimeOverrideAlertSenderFor = prev
		globalRegimeOverrides.publish(map[string]regimeOverrideView{}, time.Now())
	})
	return h
}

func (h *roITHarness) boundary() {
	h.op.RunBoundary(regimeOverrideBoundaryDeps{Cfg: h.cfg, Store: h.store, Now: func() time.Time { return h.now }})
}

func (h *roITHarness) request(id, action, label string, ttl int64, expected *int64) regimeOverrideResult {
	h.t.Helper()
	req := regimeOverrideRequest{RequestID: newRegimeOverrideRequestID(), StrategyID: id, Action: action, Label: label,
		Reason: "operator review", Actor: "it-operator", TTLSeconds: ttl, ExpectedRevision: expected}
	return h.send(req)
}

func (h *roITHarness) send(req regimeOverrideRequest) regimeOverrideResult {
	h.t.Helper()
	job, err := h.op.submit(req)
	if err != nil {
		return regimeOverrideResult{State: "submit_error", Detail: err.Error()}
	}
	h.boundary()
	return h.op.wait(job, time.Second)
}

func (h *roITHarness) counts(id string) (events, alerts int) {
	h.t.Helper()
	db, err := h.store.dbForStrategy(id)
	if err != nil {
		h.t.Fatal(err)
	}
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM regime_override_events`).Scan(&events); err != nil {
		h.t.Fatal(err)
	}
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM regime_override_alerts`).Scan(&alerts); err != nil {
		h.t.Fatal(err)
	}
	return events, alerts
}

func int64p(v int64) *int64 { return &v }

func TestRegimeOverrideLifecycleIntegration(t *testing.T) {
	t.Run("MigrationIsIdempotentAndEventsAreAppendOnly", func(t *testing.T) {
		cfg := roITLoad(t, t.TempDir(), roITStrategy("ro-a", true))
		store := openSourceStore(t, cfg)
		db, err := store.dbForStrategy("ro-a")
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 2; i++ {
			if err := db.migrateRegimeOverrideSchema(); err != nil {
				t.Fatalf("migration pass %d: %v", i+1, err)
			}
		}
		h := newROITHarness(t, cfg, store)
		if res := h.request("ro-a", regimeOverrideActionSet, "trending_up", 0, nil); res.State != regimeOverrideResultCommit {
			t.Fatalf("set: %+v", res)
		}
		if _, err := db.db.Exec(`UPDATE regime_override_events SET label = 'ranging'`); err == nil || !strings.Contains(err.Error(), "append-only") {
			t.Fatalf("an event update must abort, got %v", err)
		}
		if _, err := db.db.Exec(`DELETE FROM regime_override_events`); err == nil || !strings.Contains(err.Error(), "append-only") {
			t.Fatalf("an event delete must abort, got %v", err)
		}
		if _, err := db.db.Exec(`DELETE FROM regime_override_alerts`); err == nil {
			t.Fatal("an alert delete must abort")
		}
	})

	t.Run("SetPublishesClearRetainsRevisionAndEveryChangeHasOneEventAndAlert", func(t *testing.T) {
		cfg := roITLoad(t, t.TempDir(), roITStrategy("ro-a", true), roITStrategy("ro-b", true))
		store := openSourceStore(t, cfg)
		h := newROITHarness(t, cfg, store)
		h.boundary()
		set := h.request("ro-a", regimeOverrideActionSet, "trending_up", 0, int64p(0))
		if set.State != regimeOverrideResultCommit || set.Revision != 1 {
			t.Fatalf("set: %+v", set)
		}
		v, ok := globalRegimeOverrides.view("ro-a")
		if !ok || v.Status != regimeOverrideViewActive || v.Label != "trending_up" || v.Revision != 1 {
			t.Fatalf("published view after set: %+v ok=%v", v, ok)
		}
		if _, ok := globalRegimeOverrides.view("ro-b"); ok {
			t.Fatal("a strategy with no row must have no view")
		}
		clear := h.request("ro-a", regimeOverrideActionClear, "", 0, int64p(1))
		if clear.State != regimeOverrideResultCommit || clear.Revision != 2 {
			t.Fatalf("clear: %+v", clear)
		}
		if _, ok := globalRegimeOverrides.view("ro-a"); ok {
			t.Fatal("a cleared override must leave no view")
		}
		again := h.request("ro-a", regimeOverrideActionSet, "ranging", 0, int64p(2))
		if again.State != regimeOverrideResultCommit || again.Revision != 3 {
			t.Fatalf("a set after a clear must continue the revision: %+v", again)
		}
		events, alerts := h.counts("ro-a")
		if events != 3 || alerts != 3 {
			t.Fatalf("want 3 events and 3 alerts, got %d and %d", events, alerts)
		}
		if len(h.sent) != 3 {
			t.Fatalf("want 3 delivered alerts, got %d: %q", len(h.sent), h.sent)
		}
		db, _ := store.dbForStrategy("ro-a")
		delivered, err := db.regimeOverrideAlertsInState(regimeOverrideAlertDelivered)
		if err != nil || len(delivered) != 3 {
			t.Fatalf("want 3 delivered alert records, got %d (%v)", len(delivered), err)
		}
	})

	t.Run("InvalidStaleAndUnauthorizedRequestsWriteNothing", func(t *testing.T) {
		cfg := roITLoad(t, t.TempDir(), roITStrategy("ro-a", true), roITStrategy("ro-off", false))
		store := openSourceStore(t, cfg)
		h := newROITHarness(t, cfg, store)
		h.boundary()
		for name, res := range map[string]regimeOverrideResult{
			"unknown label":        h.request("ro-a", regimeOverrideActionSet, "trending_up_clean", 0, nil),
			"not opted in":         h.request("ro-off", regimeOverrideActionSet, "trending_up", 0, nil),
			"unknown strategy":     h.request("ro-missing", regimeOverrideActionSet, "trending_up", 0, nil),
			"clear with no row":    h.request("ro-a", regimeOverrideActionClear, "", 0, nil),
			"stale revision":       h.request("ro-a", regimeOverrideActionSet, "trending_up", 0, int64p(4)),
			"changed config":       h.send(regimeOverrideRequest{RequestID: newRegimeOverrideRequestID(), StrategyID: "ro-a", Action: regimeOverrideActionSet, Label: "ranging", Reason: "r", Actor: "a", ConfigDigest: "stale"}),
			"malformed request id": h.send(regimeOverrideRequest{RequestID: "short", StrategyID: "ro-a", Action: regimeOverrideActionSet, Label: "ranging", Reason: "r", Actor: "a"}),
		} {
			if res.State == regimeOverrideResultCommit || res.State == regimeOverrideResultReplayed {
				t.Fatalf("%s must be refused, got %+v", name, res)
			}
		}
		if events, alerts := h.counts("ro-a"); events != 0 || alerts != 0 {
			t.Fatalf("refused requests must write nothing, got %d events and %d alerts", events, alerts)
		}
		if len(h.sent) != 0 {
			t.Fatalf("refused requests must send no alert, got %q", h.sent)
		}
	})

	t.Run("RetryOfACommittedRequestReplaysWithoutASecondEvent", func(t *testing.T) {
		cfg := roITLoad(t, t.TempDir(), roITStrategy("ro-a", true))
		store := openSourceStore(t, cfg)
		h := newROITHarness(t, cfg, store)
		h.boundary()
		req := regimeOverrideRequest{RequestID: newRegimeOverrideRequestID(), StrategyID: "ro-a", Action: regimeOverrideActionSet, Label: "trending_up",
			Reason: "operator review", Actor: "it-operator", ExpectedRevision: int64p(0)}
		first := h.send(req)
		if first.State != regimeOverrideResultCommit {
			t.Fatalf("first: %+v", first)
		}
		fresh := newRegimeOverrideOperator()
		h.op = fresh
		retry := h.send(req)
		if retry.State != regimeOverrideResultReplayed || retry.Revision != 1 || retry.EventID != first.EventID {
			t.Fatalf("a retry after a restart must replay event %d, got %+v", first.EventID, retry)
		}
		changed := req
		changed.Label = "ranging"
		if res := h.send(changed); res.State == regimeOverrideResultCommit || res.State == regimeOverrideResultReplayed {
			t.Fatalf("a reused request id with a different change must be refused, got %+v", res)
		}
		h.op = newRegimeOverrideOperator()
		if res := h.send(changed); res.State != regimeOverrideResultRefused {
			t.Fatalf("after a restart a reused request id with a different change must be refused by the durable record, got %+v", res)
		}
		if events, _ := h.counts("ro-a"); events != 1 {
			t.Fatalf("want exactly 1 event, got %d", events)
		}
	})

	t.Run("ConcurrentWriterLosesTheRevisionRace", func(t *testing.T) {
		cfg := roITLoad(t, t.TempDir(), roITStrategy("ro-a", true))
		store := openSourceStore(t, cfg)
		db, _ := store.dbForStrategy("ro-a")
		sc, _ := findStrategyConfig(cfg, "ro-a")
		at := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
		base := regimeOverrideChange{Partition: partitionFor(sc), StrategyID: "ro-a", Fingerprint: regimeOverrideFingerprint(sc), Action: regimeOverrideActionSet,
			Label: "trending_up", Actor: "a", Reason: "r", At: at, ExpectedRevision: 0}
		if _, err := db.commitRegimeOverrideChange(base); err != nil {
			t.Fatal(err)
		}
		_, err := db.commitRegimeOverrideChange(base)
		if !errors.Is(err, errRegimeOverrideRevisionMoved) {
			t.Fatalf("a second writer at the same expected revision must lose, got %v", err)
		}
		storeCommitHook = func(storageRole) error { return errors.New("injected commit failure") }
		next := base
		next.ExpectedRevision, next.Label = 1, "ranging"
		_, err = db.commitRegimeOverrideChange(next)
		storeCommitHook = nil
		if err == nil || !strings.Contains(err.Error(), "injected") {
			t.Fatalf("want the injected failure, got %v", err)
		}
		row, err := db.loadRegimeOverrideRow("ro-a", partitionFor(sc))
		if err != nil || row == nil || row.Revision != 1 || row.Label != "trending_up" {
			t.Fatalf("a failed commit must leave revision 1 in force, got %+v (%v)", row, err)
		}
		var events int
		if err := db.db.QueryRow(`SELECT COUNT(*) FROM regime_override_events`).Scan(&events); err != nil || events != 1 {
			t.Fatalf("a failed commit must write no event, got %d (%v)", events, err)
		}
	})

	t.Run("ExpiryCommitsAtTheBoundaryAndRestartReloadsTheRow", func(t *testing.T) {
		dir := t.TempDir()
		cfg := roITLoad(t, dir, roITStrategy("ro-a", true), roITStrategy("ro-b", true))
		store := openSourceStore(t, cfg)
		h := newROITHarness(t, cfg, store)
		h.boundary()
		if res := h.request("ro-a", regimeOverrideActionSet, "trending_up", 600, nil); res.State != regimeOverrideResultCommit {
			t.Fatalf("set a: %+v", res)
		}
		if res := h.request("ro-b", regimeOverrideActionSet, "ranging", 0, nil); res.State != regimeOverrideResultCommit {
			t.Fatalf("set b: %+v", res)
		}
		h.op = newRegimeOverrideOperator()
		h.boundary()
		if v, ok := globalRegimeOverrides.view("ro-b"); !ok || v.Status != regimeOverrideViewActive || v.Label != "ranging" {
			t.Fatalf("a restart must reload the active row, got %+v ok=%v", v, ok)
		}
		h.now = h.now.Add(11 * time.Minute)
		h.boundary()
		if _, ok := globalRegimeOverrides.view("ro-a"); ok {
			t.Fatal("an expired override must leave no view")
		}
		db, _ := store.dbForStrategy("ro-a")
		sc, _ := findStrategyConfig(cfg, "ro-a")
		row, err := db.loadRegimeOverrideRow("ro-a", partitionFor(sc))
		if err != nil || row == nil || row.State != regimeOverrideStateExpired || row.Revision != 2 {
			t.Fatalf("want an expired row at revision 2, got %+v (%v)", row, err)
		}
		if v, ok := globalRegimeOverrides.view("ro-b"); !ok || v.Status != regimeOverrideViewActive {
			t.Fatalf("an override with no expiry must stay active, got %+v", v)
		}
	})

	t.Run("RowOfAReplacedStrategyIdentityIsRetiredAndNotInherited", func(t *testing.T) {
		dir := t.TempDir()
		cfg := roITLoad(t, dir, roITStrategy("ro-a", true))
		store := openSourceStore(t, cfg)
		h := newROITHarness(t, cfg, store)
		h.boundary()
		if res := h.request("ro-a", regimeOverrideActionSet, "trending_up", 0, nil); res.State != regimeOverrideResultCommit {
			t.Fatalf("set: %+v", res)
		}
		store.Close()
		replaced := roITStrategy("ro-a", true)
		replaced["args"] = []any{"breakout", "ETH", "1h", "--mode=paper"}
		cfg2 := roITLoad(t, dir, replaced)
		store2 := openSourceStore(t, cfg2)
		h2 := newROITHarness(t, cfg2, store2)
		h2.boundary()
		if v, ok := globalRegimeOverrides.view("ro-a"); ok && v.Status == regimeOverrideViewActive {
			t.Fatalf("a new strategy identity must not inherit the old override, got %+v", v)
		}
		db, _ := store2.dbForStrategy("ro-a")
		sc, _ := findStrategyConfig(cfg2, "ro-a")
		row, err := db.loadRegimeOverrideRow("ro-a", partitionFor(sc))
		if err != nil || row == nil || row.State == regimeOverrideStateActive {
			t.Fatalf("the old row must be retired, got %+v (%v)", row, err)
		}
	})

	t.Run("AlertOutcomesFailedRetriesUncertainDoesNot", func(t *testing.T) {
		cfg := roITLoad(t, t.TempDir(), roITStrategy("ro-a", true))
		store := openSourceStore(t, cfg)
		h := newROITHarness(t, cfg, store)
		h.boundary()
		h.reply = func() (bool, bool, error) { return false, false, errors.New("no owner destination") }
		if res := h.request("ro-a", regimeOverrideActionSet, "trending_up", 0, nil); res.State != regimeOverrideResultCommit {
			t.Fatalf("set: %+v", res)
		}
		db, _ := store.dbForStrategy("ro-a")
		if failed, _ := db.regimeOverrideAlertsInState(regimeOverrideAlertFailed); len(failed) != 1 {
			t.Fatalf("a send with no destination must be recorded failed, got %d", len(failed))
		}
		h.reply = func() (bool, bool, error) { return false, true, errors.New("timeout") }
		h.boundary()
		if uncertain, _ := db.regimeOverrideAlertsInState(regimeOverrideAlertUncertain); len(uncertain) != 1 {
			t.Fatalf("a retried failed alert with an unconfirmed send must be uncertain, got %d", len(uncertain))
		}
		before := len(h.sent)
		h.boundary()
		if len(h.sent) != before {
			t.Fatal("an uncertain alert must not be resent")
		}
		if events, alerts := h.counts("ro-a"); events != 1 || alerts != 1 {
			t.Fatalf("retries must add no event or alert record, got %d and %d", events, alerts)
		}
		var attempts int
		if err := db.db.QueryRow(`SELECT attempts FROM regime_override_alerts`).Scan(&attempts); err != nil || attempts != 2 {
			t.Fatalf("want 2 recorded attempts, got %d (%v)", attempts, err)
		}
	})

	t.Run("SendingAtStartupBecomesUncertain", func(t *testing.T) {
		cfg := roITLoad(t, t.TempDir(), roITStrategy("ro-a", true))
		store := openSourceStore(t, cfg)
		h := newROITHarness(t, cfg, store)
		h.boundary()
		h.reply = func() (bool, bool, error) { return false, false, errors.New("down") }
		if res := h.request("ro-a", regimeOverrideActionSet, "trending_up", 0, nil); res.State != regimeOverrideResultCommit {
			t.Fatalf("set: %+v", res)
		}
		db, _ := store.dbForStrategy("ro-a")
		if _, err := db.db.Exec(`UPDATE regime_override_alerts SET state = 'sending'`); err != nil {
			t.Fatal(err)
		}
		h.op = newRegimeOverrideOperator()
		h.reply = func() (bool, bool, error) { return true, true, nil }
		before := len(h.sent)
		h.boundary()
		if len(h.sent) != before {
			t.Fatal("an alert left at sending must not be resent after a restart")
		}
		if uncertain, _ := db.regimeOverrideAlertsInState(regimeOverrideAlertUncertain); len(uncertain) != 1 {
			t.Fatalf("want 1 uncertain alert, got %d", len(uncertain))
		}
	})

	t.Run("ActiveOverrideBlocksRemovalReloadAndTuningAndHoldsUnverifiedExposure", func(t *testing.T) {
		dir := t.TempDir()
		cfg := roITLoad(t, dir, roITStrategy("ro-a", true))
		store := openSourceStore(t, cfg)
		h := newROITHarness(t, cfg, store)
		h.boundary()
		if res := h.request("ro-a", regimeOverrideActionSet, "trending_up", 0, nil); res.State != regimeOverrideResultCommit {
			t.Fatalf("set: %+v", res)
		}
		db, _ := store.dbForStrategy("ro-a")
		if why := regimeOverrideTuningRefusal(db, cfg, "ro-a"); why == "" {
			t.Fatal("tuning activation must be refused while an override is active")
		}
		srv := NewStatusServer(NewAppState(), &sync.RWMutex{}, "", cfg.Strategies, store)
		if why := srv.removeStrategyOverrideRowRefusal("ro-a"); why == "" {
			t.Fatal("removal must be refused while an override is active")
		}
		off := roITStrategy("ro-a", false)
		next := roITLoad(t, t.TempDir(), off)
		next.DBFile = cfg.DBFile
		if errs := regimeOverrideReloadErrors(cfg, next); len(errs) == 0 {
			t.Fatal("a reload that turns the opt-in off under an active override must be refused")
		}
		sc, _ := findStrategyConfig(cfg, "ro-a")
		if _, err := db.db.Exec(`UPDATE regime_overrides SET fingerprint = 'other'`); err != nil {
			t.Fatal(err)
		}
		_, active, hold := manualRegimeOverrideGate(store, cfg, sc, h.now)
		if active || hold == "" {
			t.Fatalf("a manual entry must hold on an unverified row, got active=%v hold=%q", active, hold)
		}
		h.boundary()
		if why := regimeOverrideHold(sc); why == "" {
			t.Fatal("the cycle must hold new exposure on an unverified override")
		}
	})
}
