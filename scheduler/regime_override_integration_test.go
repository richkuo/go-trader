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

	t.Run("RetryOfARefusedRequestRepliesWithItsOwnState", func(t *testing.T) {
		cfg := roITLoad(t, t.TempDir(), roITStrategy("ro-a", true))
		store := openSourceStore(t, cfg)
		h := newROITHarness(t, cfg, store)
		h.boundary()
		db, _ := store.dbForStrategy("ro-a")
		req := regimeOverrideRequest{RequestID: newRegimeOverrideRequestID(), StrategyID: "ro-a", Action: regimeOverrideActionSet, Label: "ranging",
			Reason: "operator review", Actor: "it-operator", ExpectedRevision: int64p(0)}
		release, err := acquireManualActionFileLockWithWait(db.path, 0)
		if err != nil {
			t.Fatal(err)
		}
		first := h.send(req)
		release()
		if first.State != regimeOverrideResultRefused || !strings.Contains(first.Detail, "lock is busy") {
			t.Fatalf("a set while the manual-action lock is held must be refused as busy, got %+v", first)
		}
		job, err := h.op.submit(req)
		if err != nil {
			t.Fatalf("a retry of a refused id with the same change must be accepted: %v", err)
		}
		if res := h.op.wait(job, 50*time.Millisecond); res.State != regimeOverrideResultQueued {
			t.Fatalf("a retry waiting for a blocked boundary must reply queued, got %+v", res)
		}
		again, err := h.op.submit(req)
		if err != nil {
			t.Fatal(err)
		}
		if res := h.op.wait(again, 50*time.Millisecond); res.State != regimeOverrideResultQueued {
			t.Fatalf("a third send while the job is queued must reply queued, got %+v", res)
		}
		changed := req
		changed.Label = "trending_up"
		if _, err := h.op.submit(changed); err == nil || !strings.Contains(err.Error(), "different change") {
			t.Fatalf("the same id with a different change while queued must be refused for the new request, got %v", err)
		}
		h.boundary()
		committed := h.op.wait(job, time.Second)
		if committed.State != regimeOverrideResultCommit || committed.Revision != 1 || committed.Label != "ranging" {
			t.Fatalf("the queued retry must commit at the boundary, got %+v", committed)
		}
		if res := h.send(req); res.State != regimeOverrideResultCommit || res.Revision != 1 || res.EventID != committed.EventID {
			t.Fatalf("a send after the commit must return the committed revision, got %+v", res)
		}
		if events, _ := h.counts("ro-a"); events != 1 {
			t.Fatalf("want 1 event, got %d", events)
		}
		t.Logf("case: busy refusal, then retry replied %s twice while blocked, then committed revision %d", regimeOverrideResultQueued, committed.Revision)

		other := regimeOverrideRequest{RequestID: newRegimeOverrideRequestID(), StrategyID: "ro-a", Action: regimeOverrideActionClear,
			Reason: "operator review", Actor: "it-operator", ExpectedRevision: int64p(5)}
		if res := h.send(other); res.State != regimeOverrideResultRefused {
			t.Fatalf("a clear at a stale revision must be refused, got %+v", res)
		}
		reused := other
		reused.Action, reused.Label = regimeOverrideActionSet, "trending_up"
		if _, err := h.op.submit(reused); err == nil || !strings.Contains(err.Error(), "already used for a different override change") {
			t.Fatalf("a refused id resent for a different change must be refused for the new request, got %v", err)
		}
		if events, _ := h.counts("ro-a"); events != 1 {
			t.Fatalf("the refused requests must write nothing, got %d events", events)
		}
		t.Logf("case: a refused id resent with a different change is refused: request id reuse")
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

func roITCommitSet(t *testing.T, db *StateDB, sc StrategyConfig, label string, at time.Time, expires *time.Time) regimeOverrideCommit {
	t.Helper()
	commit, err := db.commitRegimeOverrideChange(regimeOverrideChange{Partition: partitionFor(sc), StrategyID: sc.ID, Fingerprint: regimeOverrideFingerprint(sc),
		Action: regimeOverrideActionSet, Label: label, Actor: "it-operator", Reason: "operator review", At: at, ExpiresAt: expires, ExpectedRevision: 0})
	if err != nil {
		t.Fatalf("commit override row: %v", err)
	}
	return commit
}

func roITUseOperator(t *testing.T, op *regimeOverrideOperator) {
	t.Helper()
	prev := globalRegimeOverrideOperator
	globalRegimeOverrideOperator = op
	t.Cleanup(func() { globalRegimeOverrideOperator = prev })
}

func roITLimitPeer() StrategyConfig {
	peer := limitHoldPeer("hl-manual-btc-ro", "BTC")
	peer.RegimeOverrideAllowed = true
	peer.AllowedRegimes = []string{"trending_up"}
	return peer
}

func roITLimitHarness(t *testing.T) (*limitProofHarness, StrategyConfig) {
	t.Helper()
	peer := roITLimitPeer()
	h := newLimitRecoveryHarness(t, 0.5, false, peer)
	h.cfg.Regime = &RegimeConfig{Enabled: true}
	if errs := regimeOverrideEligibilityErrors(peer, h.cfg.Regime); len(errs) > 0 {
		t.Fatalf("the fixture strategy must be eligible: %v", errs)
	}
	return h, peer
}

func TestRegimeOverrideProtectionAndManualEntryIntegration(t *testing.T) {
	t.Run("LimitOpenOnAnOptedInStrategyWithNoRowPlacesWithoutASecondLock", func(t *testing.T) {
		h, peer := roITLimitHarness(t)
		placed := 0
		start := time.Now()
		code, stderr := h.limitOpen(peer, &placed)
		elapsed := time.Since(start)
		if code != 0 || placed != 1 || strings.Contains(stderr, "another manual action is in progress") {
			t.Fatalf("a limit open on an opted-in strategy must reach placement: code %d, placed %d, stderr %s", code, placed, stderr)
		}
		if elapsed >= manualActionLockMaxWait {
			t.Fatalf("the limit open waited %s, which is the manual-action lock wait (%s): the lock was taken twice", elapsed, manualActionLockMaxWait)
		}
		t.Logf("case: opted-in limit open, no override row: code=0 placed=1 in %s", elapsed.Round(time.Millisecond))
	})

	t.Run("LimitOpenHoldsTheLockThroughSendAndStoresTheRevisionItRead", func(t *testing.T) {
		h, peer := roITLimitHarness(t)
		db, err := h.store.dbForStrategy(peer.ID)
		if err != nil {
			t.Fatal(err)
		}
		commit := roITCommitSet(t, db, peer, "trending_up", time.Now().UTC().Add(-time.Minute), nil)
		var daemonLockErr error
		daemonTried := false
		origOpen := runHyperliquidLimitOpenFn
		runHyperliquidLimitOpenFn = func(_ hlWriteAuth, script, symbol, side string, size, limitPx float64, tif, marginMode string, leverage float64, snapshot hlExecuteSnapshot) (*HyperliquidLimitOpenResult, string, error) {
			daemonTried = true
			locks, lerr := lockRegimeOverrideFile(db, peer.ID)
			if lerr == nil {
				locks.unlock()
			}
			daemonLockErr = lerr
			return &HyperliquidLimitOpenResult{Platform: "hyperliquid", Status: "resting", OrderOID: 9201, LimitPrice: limitPx, TIF: tif}, "", nil
		}
		code := runManualLimitOpen(h.cfg, peer, h.store, manualLimitOpenInputs{strategyID: peer.ID, side: "long", openSide: "buy", tif: "Alo", size: 0.1, limitPrice: 1900, atr: 50})
		runHyperliquidLimitOpenFn = origOpen
		if code != 0 || !daemonTried {
			t.Fatalf("the limit open must reach placement: code %d, placed %v", code, daemonTried)
		}
		if daemonLockErr == nil || !strings.Contains(daemonLockErr.Error(), "manual-action lock is busy") {
			t.Fatalf("a daemon override commit during the send must find the manual-action lock held, got %v", daemonLockErr)
		}
		var row *PendingLimitOrder
		for _, r := range h.rows() {
			if r.StrategyID == peer.ID {
				r := r
				row = &r
			}
		}
		if row == nil || row.RegimeOverride == nil || row.RegimeOverride.Revision != commit.Row.Revision || row.RegimeOverride.Label != "trending_up" {
			t.Fatalf("the queued limit row must store the revision read under the lock (%d trending_up), got %+v", commit.Row.Revision, row)
		}
		t.Logf("case: daemon commit during send refused (%v); row stores revision %d label %s", daemonLockErr, row.RegimeOverride.Revision, row.RegimeOverride.Label)
	})

	t.Run("TighterOnlyStopAppliesOnlyUnderOverrideInfluence", func(t *testing.T) {
		cfg := roITLoad(t, t.TempDir(), roITStrategy("ro-a", true))
		store := openSourceStore(t, cfg)
		h := newROITHarness(t, cfg, store)
		roITUseOperator(t, h.op)
		h.boundary()
		sc := dynamicCloseTestStrategy()
		sc.ID, sc.Type, sc.Platform, sc.Symbol = "ro-a", "perps", "hyperliquid", "ETH"
		sc.Args = []string{"sma", "ETH", "1h", "--mode=live"}
		sc.RegimeOverrideAllowed = true
		openedAt := h.now.Add(-time.Hour)
		pos := func(opened time.Time) *Position {
			return &Position{Symbol: "ETH", Side: "long", Quantity: 1, AvgCost: 2000, EntryATR: 40, RegimeAppliedLabel: "trending_up",
				StopLossOID: 7, StopLossTriggerPx: 1960, OpenedAt: opened}
		}
		measuredReplace := func(name string, p *Position) {
			t.Helper()
			plan, ok := buildHyperliquidProtectionPlan(sc, p, 0)
			if !ok {
				t.Fatalf("%s: plan did not build", name)
			}
			forceSL, _ := dynamicProtectionForceReplace(sc, p, plan, "trending_down", true)
			if plan.PreserveMovedStop || plan.StopLossTriggerPx != 0 || plan.StopLossATRMult != 1.5 || !forceSL {
				t.Fatalf("%s: the stop must be replaced at the measured 1.5 ATR row (trigger 1940), got preserve=%v trigger=%g mult=%g force=%v",
					name, plan.PreserveMovedStop, plan.StopLossTriggerPx, plan.StopLossATRMult, forceSL)
			}
			notOpted := sc
			notOpted.RegimeOverrideAllowed = false
			base, _ := buildHyperliquidProtectionPlan(notOpted, p, 0)
			if base.PreserveMovedStop != plan.PreserveMovedStop || base.StopLossTriggerPx != plan.StopLossTriggerPx || base.StopLossATRMult != plan.StopLossATRMult {
				t.Fatalf("%s: an opted-in strategy with no override influence must plan the same stop as one that is not opted in: %+v vs %+v", name, plan, base)
			}
			t.Logf("case: %s: stop replaced at the 1.5 ATR row, same as a strategy that is not opted in", name)
		}
		keepTighter := func(name string, p *Position) {
			t.Helper()
			plan, ok := buildHyperliquidProtectionPlan(sc, p, 0)
			if !ok {
				t.Fatalf("%s: plan did not build", name)
			}
			if !plan.PreserveMovedStop || plan.StopLossTriggerPx != 1960 {
				t.Fatalf("%s: the resting tighter stop at 1960 must stay, got preserve=%v trigger=%g", name, plan.PreserveMovedStop, plan.StopLossTriggerPx)
			}
			t.Logf("case: %s: the resting stop stays at 1960", name)
		}
		measuredReplace("no override row, measured label widens the stop", pos(openedAt))
		if res := h.request("ro-a", regimeOverrideActionSet, "ranging", 0, nil); res.State != regimeOverrideResultCommit {
			t.Fatalf("set: %+v", res)
		}
		keepTighter("override set after the open to a wider label", pos(openedAt))
		h.now = h.now.Add(time.Minute)
		if res := h.request("ro-a", regimeOverrideActionClear, "", 0, nil); res.State != regimeOverrideResultCommit {
			t.Fatalf("clear: %+v", res)
		}
		if _, ok := globalRegimeOverrides.view("ro-a"); ok {
			t.Fatal("a cleared override must leave no view")
		}
		keepTighter("override cleared while the position is open, measured stop wider", pos(openedAt))
		measuredReplace("a position opened after the clear", pos(h.now.Add(time.Minute)))
	})

	t.Run("FrozenTakeProfitLadderKeepsTheOpeningLabel", func(t *testing.T) {
		cfg := roITLoad(t, t.TempDir(), roITStrategy("ro-a", true))
		store := openSourceStore(t, cfg)
		h := newROITHarness(t, cfg, store)
		roITUseOperator(t, h.op)
		h.boundary()
		sc := StrategyConfig{ID: "ro-a", Type: "perps", Platform: "hyperliquid", Symbol: "ETH", Args: []string{"sma", "ETH", "1h", "--mode=live"},
			CloseStrategy: &StrategyRef{Name: "tiered_tp_atr_live_regime", Params: unifiedBlock()}, RegimeOverrideAllowed: true}
		type posCase struct {
			name  string
			pos   func() *Position
			tiers []float64
		}
		cases := []posCase{
			{"three tiers opened under measured trending_down", func() *Position {
				return &Position{Symbol: "ETH", Side: "long", Quantity: 1, AvgCost: 2000, EntryATR: 40, Regime: "trending_down", OpenedAt: h.now.Add(-time.Hour),
					StopLossOID: 7, StopLossTriggerPx: 1960, TPOIDs: []int64{11, 12, 13}, TPArmedTiers: []bool{true, true, true}}
			}, []float64{1.5, 2.5, 3.5}},
			{"two tiers opened under measured trending_up", func() *Position {
				return &Position{Symbol: "ETH", Side: "long", Quantity: 1, AvgCost: 2000, EntryATR: 40, Regime: "trending_up", OpenedAt: h.now.Add(-time.Hour),
					StopLossOID: 7, StopLossTriggerPx: 1940, TPOIDs: []int64{21, 22}, TPArmedTiers: []bool{true, true}}
			}, []float64{2.0, 4.0}},
			{"opened under override ranging with measured trending_down", func() *Position {
				return &Position{Symbol: "ETH", Side: "long", Quantity: 1, AvgCost: 2000, EntryATR: 40, Regime: "trending_down", OpenedAt: h.now.Add(-time.Hour),
					StopLossOID: 7, StopLossTriggerPx: 1968, TPOIDs: []int64{31, 32}, TPArmedTiers: []bool{true, true},
					RegimeOverrideAtOpen: &regimeOverrideApplied{Revision: 1, Label: "ranging", Status: regimeOverrideViewActive}}
			}, []float64{1.0, 2.0}},
		}
		check := func(phase string) {
			t.Helper()
			for _, c := range cases {
				p := c.pos()
				plan, ok := buildHyperliquidProtectionPlan(sc, p, 0)
				if !ok {
					t.Fatalf("%s / %s: plan did not build", phase, c.name)
				}
				if len(plan.Tiers) != len(c.tiers) || len(plan.TPOIDs) != len(p.TPOIDs) {
					t.Fatalf("%s / %s: the ladder must keep %d tiers and every tracked order %v, got tiers %+v oids %v", phase, c.name, len(c.tiers), p.TPOIDs, plan.Tiers, plan.TPOIDs)
				}
				for i, m := range c.tiers {
					if plan.Tiers[i].Multiple != m || plan.TPOIDs[i] != p.TPOIDs[i] {
						t.Fatalf("%s / %s: tier %d must stay %.1f ATR on order %d, got %.1f on %d", phase, c.name, i+1, m, p.TPOIDs[i], plan.Tiers[i].Multiple, plan.TPOIDs[i])
					}
				}
				if len(plan.CancelTPOIDs) != 0 || len(plan.ForceTPReplace) != 0 {
					t.Fatalf("%s / %s: no take-profit may be cancelled or replaced, got cancel %v force %v", phase, c.name, plan.CancelTPOIDs, plan.ForceTPReplace)
				}
				if ctx := positionCtxForCheck(sc, p, cfg.Regime); len(strategyTPTiersForRegime(sc, ctx.Regime)) != len(c.tiers) {
					t.Fatalf("%s / %s: the check script must read the same ladder, got regime %q", phase, c.name, ctx.Regime)
				}
			}
			t.Logf("case: %s: every open position keeps its opening ladder and tracked take-profit orders", phase)
		}
		check("before any override")
		if res := h.request("ro-a", regimeOverrideActionSet, "ranging", 0, nil); res.State != regimeOverrideResultCommit {
			t.Fatalf("set: %+v", res)
		}
		check("override ranging set")
		h.now = h.now.Add(time.Minute)
		if res := h.request("ro-a", regimeOverrideActionClear, "", 0, nil); res.State != regimeOverrideResultCommit {
			t.Fatalf("clear: %+v", res)
		}
		check("override cleared")
	})

	t.Run("FrozenRegimeTakeProfitStrategyKeepsItsOpeningStop", func(t *testing.T) {
		cfg := roITLoad(t, t.TempDir(), roITStrategy("ro-a", true))
		store := openSourceStore(t, cfg)
		h := newROITHarness(t, cfg, store)
		roITUseOperator(t, h.op)
		h.boundary()
		sc := StrategyConfig{ID: "ro-a", Type: "perps", Platform: "hyperliquid", Symbol: "ETH", Args: []string{"sma", "ETH", "1h", "--mode=live"},
			CloseStrategy:         &StrategyRef{Name: "tiered_tp_atr_live_regime", Params: map[string]interface{}{"use_defaults": true}},
			StopLossATRMultRegime: &RegimeATRBlock{TrendRegime: map[string]RegimeATREntry{"trending_up": {ATR: 2.0}, "ranging": {ATR: 1.5}, "trending_down": {ATR: 1.0}}},
			RegimeOverrideAllowed: true}
		if strategyUsesUnifiedRegimeClose(sc) || !sc.StopLossATRMultRegime.IsConfigured() {
			t.Fatal("the fixture must be a non-unified regime take-profit close with a regime stop")
		}
		measured := func() *Position {
			return &Position{Symbol: "ETH", Side: "long", Quantity: 1, AvgCost: 2000, EntryATR: 40, Regime: "trending_up", OpenedAt: h.now.Add(-time.Hour),
				StopLossOID: 7, StopLossTriggerPx: 1920}
		}
		underOverride := func() *Position {
			return &Position{Symbol: "ETH", Side: "long", Quantity: 1, AvgCost: 2000, EntryATR: 40, Regime: "trending_down", OpenedAt: h.now.Add(-time.Hour),
				StopLossOID: 8, StopLossTriggerPx: 1940, RegimeOverrideAtOpen: &regimeOverrideApplied{Revision: 1, Label: "ranging", Status: regimeOverrideViewActive}}
		}
		stop := func(name string, p *Position, wantMult, wantTrigger float64) {
			t.Helper()
			plan, ok := buildHyperliquidProtectionPlan(sc, p, 0)
			if !ok {
				t.Fatalf("%s: plan did not build", name)
			}
			if plan.StopLossATRMult != wantMult || plan.StopLossTriggerPx != wantTrigger || plan.ForceSLReplace {
				t.Fatalf("%s: want the opening stop row %.1f ATR at %g with no replace, got mult %g trigger %g force %v", name, wantMult, wantTrigger, plan.StopLossATRMult, plan.StopLossTriggerPx, plan.ForceSLReplace)
			}
			t.Logf("case: %s: stop stays on the opening row %.1f ATR at %g", name, wantMult, wantTrigger)
		}
		if res := h.request("ro-a", regimeOverrideActionSet, "ranging", 0, nil); res.State != regimeOverrideResultCommit {
			t.Fatalf("set: %+v", res)
		}
		stop("measured trending_up open, override ranging with a tighter stop", measured(), 2.0, 1920)
		h.now = h.now.Add(time.Minute)
		if res := h.request("ro-a", regimeOverrideActionClear, "", 0, nil); res.State != regimeOverrideResultCommit {
			t.Fatalf("clear: %+v", res)
		}
		stop("opened under override ranging, cleared, measured trending_down row tighter", underOverride(), 1.5, 1940)
	})

	manualAddFixture := func(t *testing.T, mutate func(*StrategyConfig)) (*Config, *StateStore, *StatusServer, StrategyConfig, *int) {
		t.Helper()
		cfg, _ := limitAdmissionConfig(t)
		cfg.Regime = &RegimeConfig{Enabled: true}
		live := cfg.Strategies[0]
		live.RegimeOverrideAllowed = true
		mutate(&live)
		cfg.Strategies[0] = live
		store, err := openToolStateStore(cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { store.Close() })
		state := NewAppState()
		for _, sc := range cfg.Strategies {
			state.Strategies[sc.ID] = NewStrategyState(sc)
		}
		state.Strategies[live.ID].Positions["ETH"] = &Position{Symbol: "ETH", Quantity: 0.01, InitialQuantity: 0.01, AvgCost: 2000, Side: "long", Multiplier: 1, Leverage: 10,
			OwnerStrategyID: live.ID, OpenedAt: time.Now().UTC().Add(-time.Hour), TradePositionID: "pos-ro-add"}
		if err := SaveStateWithStore(state, store); err != nil {
			t.Fatal(err)
		}
		sent := 0
		return cfg, store, &StatusServer{state: state, stateDB: store, mu: &sync.RWMutex{}}, live, &sent
	}
	addDeps := func(ss *StatusServer, cfg *Config, sent *int) manualCoreDeps {
		d := ss.daemonManualCoreDeps(cfg)
		d.fetchMids = func([]string) (map[string]float64, error) { return map[string]float64{"ETH": 2000}, nil }
		d.execute = func(hlWriteAuth, string, string, string, float64, float64, int64, float64, string, float64, hlCloseMode, hlExecuteSnapshot, ...int64) (*HyperliquidExecuteResult, string, error) {
			*sent++
			return nil, "", errors.New("must not send")
		}
		return d
	}

	t.Run("ManualAddHoldsOnAFingerprintMismatchWithNoRegimeStop", func(t *testing.T) {
		cfg, store, ss, live, sent := manualAddFixture(t, func(sc *StrategyConfig) {
			sc.CloseStrategy = &StrategyRef{Name: "tiered_tp_atr_regime", Params: map[string]interface{}{"use_defaults": true}}
		})
		if strategyRegimeStopDependent(live) || !regimeOverrideProtectionConsumer(live) {
			t.Fatalf("the fixture must be an override consumer with no regime stop")
		}
		db, err := store.dbForStrategy(live.ID)
		if err != nil {
			t.Fatal(err)
		}
		roITCommitSet(t, db, live, "trending_up", time.Now().UTC().Add(-time.Minute), nil)
		if _, err := db.db.Exec(`UPDATE regime_overrides SET fingerprint = 'other'`); err != nil {
			t.Fatal(err)
		}
		_, err = manualAddCore(addDeps(ss, cfg, sent), live, manualAddInputs{StrategyID: live.ID, Size: 0.01})
		if err == nil || !strings.Contains(err.Error(), "manual-add held") || !strings.Contains(err.Error(), "unverified") || *sent != 0 {
			t.Fatalf("manual-add must hold on an unverified row before any send, got err %v sends %d", err, *sent)
		}
		t.Logf("case: fingerprint mismatch, no regime stop: %v", err)
	})

	t.Run("ManualAddHoldsOnAnUncommittedExpiryWhenTheResolverFallsBack", func(t *testing.T) {
		cfg, store, ss, live, sent := manualAddFixture(t, func(sc *StrategyConfig) {
			sc.CloseStrategy = &StrategyRef{Name: trailingTPRatchetRegimeCloseName}
			sc.TrailingStopATRMultRegime = &RegimeATRBlock{TrendRegime: map[string]RegimeATREntry{"trending_up": {ATR: 2}, "trending_down": {ATR: 2}, "ranging": {ATR: 1.5}}}
		})
		if !strategyUsesTrailingTPRatchetClose(live) || !live.TrailingStopATRMultRegime.IsConfigured() {
			t.Fatal("the fixture must take the resolver fallback path")
		}
		db, err := store.dbForStrategy(live.ID)
		if err != nil {
			t.Fatal(err)
		}
		at := time.Now().UTC().Add(-2 * time.Hour)
		expires := at.Add(time.Hour)
		roITCommitSet(t, db, live, "trending_up", at, &expires)
		d := addDeps(ss, cfg, sent)
		d.resolveRegime = func(StrategyConfig) (RegimePayload, error) {
			return RegimePayload{}, errors.New("regime feed unavailable")
		}
		_, err = manualAddCore(d, live, manualAddInputs{StrategyID: live.ID, Size: 0.01})
		if err == nil || !strings.Contains(err.Error(), "manual-add held") || !strings.Contains(err.Error(), "unverified") || *sent != 0 {
			t.Fatalf("manual-add must hold on an uncommitted expiry before any send, got err %v sends %d", err, *sent)
		}
		t.Logf("case: resolver error and uncommitted expiry: %v", err)
	})
}
