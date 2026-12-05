package main

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func diMomentumTestConfig(t *testing.T) *Config {
	t.Helper()
	dir := t.TempDir()
	threshold := 20.0
	block := &DIMomentumAlertConfig{Enabled: true, Profiles: []DIMomentumProfile{{Name: "5m_24", Timeframe: "5m", Period: 24, ADXThreshold: &threshold}}}
	return &Config{
		DBFile:       filepath.Join(dir, "live.db"),
		PaperDBFile:  filepath.Join(dir, "paper.db"),
		PaperSources: []PaperSourceConfig{{ID: "src", DBFile: filepath.Join(dir, "src.db")}},
		Strategies: []StrategyConfig{
			{ID: "hl-live", Type: "perps", Platform: "hyperliquid", Script: hyperliquidCheckScript, Symbol: "ETH", Args: []string{"sma", "ETH", "5m", "--mode=live"}, DIMomentumAlert: block},
			{ID: "hl-paper", Type: "perps", Platform: "hyperliquid", Script: hyperliquidCheckScript, Symbol: "ETH", Args: []string{"sma", "ETH", "5m", "--mode=paper"}, DIMomentumAlert: block},
			{ID: "hl-src", Type: "perps", Platform: "hyperliquid", Script: hyperliquidCheckScript, Symbol: "ETH", Args: []string{"sma", "ETH", "5m", "--mode=paper"}, PaperSource: "src", StorageStrategyID: "hl-src-stored", DIMomentumAlert: block},
		},
	}
}

func diMomentumAllRoles(st *StateStore) map[storageRole]bool {
	out := make(map[storageRole]bool)
	for _, role := range st.order {
		out[role] = true
	}
	return out
}

func diMomentumTestRequest(cfg *Config, id, posID string, bar int64, state string, dests []diMomentumDestination, admitted map[storageRole]bool) diMomentumCommitRequest {
	var sc StrategyConfig
	for _, s := range cfg.Strategies {
		if s.ID == id {
			sc = s
		}
	}
	p := sc.DIMomentumAlert.Profiles[0]
	return diMomentumCommitRequest{
		ProcID: id, Part: partitionFor(sc), PositionID: posID, Profile: p, Digest: p.digest(), NewMode: diMomentumModeFreshOpen,
		Obs:     diMomentumObservation{BarOpenMs: bar, BoundaryMs: bar + 300000, State: state, ADX: 30, PlusDI: 10, MinusDI: 20},
		Message: func(kind string) string { return kind + " message" }, Destinations: dests, Admitted: admitted,
	}
}

func diMomentumRawFile(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func diMomentumCount(t *testing.T, db *sql.DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

func diMomentumSchemaText(t *testing.T, db *sql.DB) string {
	t.Helper()
	rows, err := db.Query(`SELECT name || ':' || COALESCE(sql, '') FROM sqlite_master WHERE name LIKE '%di_momentum%' ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var parts []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, "\n")
}

func TestDIMomentumStoreOwnershipRestartAndMigration(t *testing.T) {
	cfg := diMomentumTestConfig(t)
	st := openSplitStore(t, cfg)
	admitted := diMomentumAllRoles(st)
	dest := []diMomentumDestination{{Backend: "discord", Dest: "111"}, {Backend: "telegram", Dest: "222"}}
	s1 := newDIMomentumStore(st)

	bar := int64(1_796_432_100_000)
	for _, id := range []string{"hl-live", "hl-paper", "hl-src"} {
		res, err := s1.commit(diMomentumTestRequest(cfg, id, "pos-"+id, bar, diMomentumStateAgainst, dest, admitted))
		if err != nil {
			t.Fatalf("%s commit: %v", id, err)
		}
		if !res.Created || res.Event == nil || res.Event.Kind != diMomentumEventAdverse || len(res.Event.Attempts) != 2 {
			t.Fatalf("%s: want a created fresh_open activation with one adverse event and two attempts, got %+v", id, res)
		}
	}

	live := diMomentumRawFile(t, cfg.DBFile)
	paper := diMomentumRawFile(t, cfg.PaperDBFile)
	src := diMomentumRawFile(t, cfg.PaperSources[0].DBFile)
	for _, c := range []struct {
		name   string
		db     *sql.DB
		scope  string
		source string
		sid    string
	}{{"live", live, "live", "", "hl-live"}, {"paper", paper, "paper", "", "hl-paper"}, {"source", src, "paper", "src", "hl-src-stored"}} {
		if n := diMomentumCount(t, c.db, `SELECT COUNT(*) FROM di_momentum_activations`); n != 1 {
			t.Fatalf("%s file holds %d activations, want 1", c.name, n)
		}
		if n := diMomentumCount(t, c.db, `SELECT COUNT(*) FROM di_momentum_activations WHERE scope = ? AND source = ? AND strategy_id = ?`, c.scope, c.source, c.sid); n != 1 {
			t.Fatalf("%s file: activation is not keyed (%s, %q, %s)", c.name, c.scope, c.source, c.sid)
		}
		if n := diMomentumCount(t, c.db, `SELECT COUNT(*) FROM di_momentum_attempts WHERE outcome = 'reserved'`); n != 2 {
			t.Fatalf("%s file holds %d reserved attempts, want 2", c.name, n)
		}
	}
	schemaBefore := diMomentumSchemaText(t, live)

	s2 := newDIMomentumStore(st)
	req := diMomentumTestRequest(cfg, "hl-live", "pos-hl-live", bar, diMomentumStateAgainst, dest, admitted)
	req.TryResume = true
	res, err := s2.commit(req)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Resumed || !res.NoOp || res.Event != nil {
		t.Fatalf("restart on the same bar: want a resumed no-op, got %+v", res)
	}
	if got := diMomentumSchemaText(t, live); got != schemaBefore {
		t.Fatalf("a second migration changed the schema:\n%s\n---\n%s", schemaBefore, got)
	}
	if n := diMomentumCount(t, live, `SELECT COUNT(*) FROM di_momentum_attempts WHERE outcome = 'unknown'`); n != 2 {
		t.Fatalf("restart: %d attempts read as unknown, want 2 (reserved before the restart)", n)
	}
	if n := diMomentumCount(t, live, `SELECT COUNT(*) FROM di_momentum_events`); n != 1 {
		t.Fatalf("restart repeated the adverse event: %d events", n)
	}

	act := res.Activation
	rec := diMomentumTestRequest(cfg, "hl-live", "pos-hl-live", bar+300000, diMomentumStateWith, dest, admitted)
	rec.Current = &act
	res, err = s2.commit(rec)
	if err != nil {
		t.Fatal(err)
	}
	if res.Event == nil || res.Event.Kind != diMomentumEventRecovery {
		t.Fatalf("want one recovery event after the announced adverse state, got %+v", res.Event)
	}
	if err := s2.recordAttempt("hl-live", admitted, res.Event.Attempts[0].ID, diMomentumOutcomeDelivered, ""); err != nil {
		t.Fatal(err)
	}
	if err := s2.recordAttempt("hl-live", admitted, res.Event.Attempts[1].ID, diMomentumOutcomeUnknown, "timeout"); err != nil {
		t.Fatal(err)
	}

	s3 := newDIMomentumStore(st)
	req = diMomentumTestRequest(cfg, "hl-live", "pos-hl-live", bar+300000, diMomentumStateWith, dest, admitted)
	req.TryResume = true
	res, err = s3.commit(req)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Resumed || !res.NoOp || res.Event != nil {
		t.Fatalf("restart after an uncertain recovery send: want a resumed no-op, got %+v", res)
	}
	if n := diMomentumCount(t, live, `SELECT COUNT(*) FROM di_momentum_events WHERE kind = 'recovery'`); n != 1 {
		t.Fatalf("recovery events = %d, want 1", n)
	}
	if n := diMomentumCount(t, live, `SELECT COUNT(*) FROM di_momentum_attempts WHERE outcome = 'delivered'`); n != 1 {
		t.Fatalf("delivered attempts = %d, want the one per-destination success kept", n)
	}

	req = diMomentumTestRequest(cfg, "hl-live", "pos-hl-live", bar+600000, diMomentumStateWith, dest, admitted)
	req.TryResume = false
	res, err = s3.commit(req)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Created || res.Event != nil {
		t.Fatalf("a new activation on an open position must seed with no event, got %+v", res)
	}
	if n := diMomentumCount(t, live, `SELECT COUNT(*) FROM di_momentum_activations WHERE active = 1`); n != 1 {
		t.Fatalf("active activations = %d, want the older one ended", n)
	}
}

func TestDIMomentumStoreContentionFailuresAndDisabled(t *testing.T) {
	cfg := diMomentumTestConfig(t)
	st := openSplitStore(t, cfg)
	admitted := diMomentumAllRoles(st)
	dest := []diMomentumDestination{{Backend: "discord", Dest: "111"}}
	bar := int64(1_796_432_100_000)

	off := newDIMomentumStore(st)
	if _, err := off.commit(diMomentumTestRequest(cfg, "hl-live", "p1", bar, diMomentumStateAgainst, dest, map[storageRole]bool{})); !errors.Is(err, errDIMomentumNotAdmitted) {
		t.Fatalf("no enabled profile: want not admitted, got %v", err)
	}
	live := diMomentumRawFile(t, cfg.DBFile)
	if n := diMomentumCount(t, live, `SELECT COUNT(*) FROM sqlite_master WHERE name LIKE 'di_momentum%'`); n != 0 {
		t.Fatalf("disabled run wrote %d advisory schema objects", n)
	}

	s := newDIMomentumStore(st)
	liveDB, err := st.dbForStrategy("hl-live")
	if err != nil {
		t.Fatal(err)
	}
	held, err := liveDB.db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	_, err = s.commit(diMomentumTestRequest(cfg, "hl-live", "p1", bar, diMomentumStateAgainst, dest, admitted))
	waited := time.Since(started)
	held.Close()
	if !errors.Is(err, errDIMomentumContention) {
		t.Fatalf("held writer: want skipped_contention, got %v", err)
	}
	if waited > time.Second {
		t.Fatalf("contention skip waited %s", waited)
	}
	state := NewAppState()
	for _, sc := range cfg.Strategies {
		state.Strategies[sc.ID] = &StrategyState{ID: sc.ID, Type: sc.Type, Platform: sc.Platform, Cash: 100, InitialCapital: 100,
			Positions: map[string]*Position{}, OptionPositions: map[string]*OptionPosition{}}
	}
	for part, err := range st.SaveAllCycle(state, nil) {
		if err != nil {
			t.Fatalf("trading save for %s failed after advisory contention: %v", part, err)
		}
	}
	for _, part := range activePartitions(cfg.Strategies) {
		if n := st.saveFailures(part); n != 0 {
			t.Fatalf("save health for %s changed: %d failures", part, n)
		}
	}

	s.fault = func(stage string) error {
		if stage == "commit" {
			return errors.New("injected reservation failure")
		}
		return nil
	}
	if _, err := s.commit(diMomentumTestRequest(cfg, "hl-live", "p1", bar, diMomentumStateAgainst, dest, admitted)); err == nil {
		t.Fatal("reservation failure: want an error")
	}
	if n := diMomentumCount(t, live, `SELECT COUNT(*) FROM di_momentum_events`); n != 0 {
		t.Fatalf("a failed reservation left %d events", n)
	}

	m := newDIMomentumStore(st)
	m.fault = func(stage string) error {
		if stage == "migrate" {
			return errors.New("injected migration failure")
		}
		return nil
	}
	if _, err := m.commit(diMomentumTestRequest(cfg, "hl-src", "p2", bar, diMomentumStateAgainst, dest, admitted)); !errors.Is(err, errDIMomentumLatched) {
		t.Fatalf("migration failure: want latched, got %v", err)
	}
	m.fault = nil
	if _, err := m.commit(diMomentumTestRequest(cfg, "hl-src", "p2", bar, diMomentumStateAgainst, dest, admitted)); !errors.Is(err, errDIMomentumLatched) {
		t.Fatalf("after a migration failure the file stays off for the process, got %v", err)
	}
	src := diMomentumRawFile(t, cfg.PaperSources[0].DBFile)
	if n := diMomentumCount(t, src, `SELECT COUNT(*) FROM sqlite_master WHERE name LIKE 'di_momentum%'`); n != 0 {
		t.Fatalf("a failed migration left %d schema objects", n)
	}
	if _, err := m.commit(diMomentumTestRequest(cfg, "hl-paper", "p3", bar, diMomentumStateAgainst, dest, admitted)); err != nil {
		t.Fatalf("another file stays writable after one file's migration failure: %v", err)
	}
}
