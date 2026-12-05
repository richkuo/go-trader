package main

import (
	"database/sql"
	"errors"
	"reflect"
	"strings"
	"testing"
)

func diMomReachTestDraft(bar int64, direction string) *diMomentumReachSnapshot {
	d, n, share := 1.2, int64(9), 9*100.0/34
	return &diMomentumReachSnapshot{
		SnapshotVersion: diMomentumReachSnapshotVersion, ArtifactSHA256: strings.Repeat("a", 64), ArtifactExpiresAtMs: 4102444800000,
		MeasurementVersion: diMomentumReachMeasurementVersion, MeasurementSHA256: strings.Repeat("b", 64),
		BarOpenMs: bar, BarCloseMs: bar + 300000, AnchorClose: 1500, ATR: 10, Direction: direction,
		Identity: candleIdentity{Venue: "hyperliquid", Network: "mainnet", InstrumentClass: "perps", Symbol: "ETH", Timeframe: "5m"},
		Selected: 40, Determinate: 34, SupportedMaxATR: 3,
		Levels: []diMomentumReachLevel{{RatePct: 50, DistanceATR: 0.6, Price: 1494, Count: 17, SharePct: 50}},
		Stop:   diMomentumReachStop{Kind: "exchange_confirmed", Label: "stop recorded at the warning", TriggerPx: 1488, CopiedAtMs: 1796432100500, DistanceATR: &d, Count: &n, SharePct: &share},
	}
}

func diMomReachSnapshotRows(t *testing.T, db *sql.DB) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM di_momentum_reach_snapshots`).Scan(&n); err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return 0
		}
		t.Fatal(err)
	}
	return n
}

func TestDIMomentumReachStoreSnapshotMigrationAndRestart(t *testing.T) {
	cfg := diMomentumTestConfig(t)
	st := openSplitStore(t, cfg)
	admitted := diMomentumAllRoles(st)
	dest := []diMomentumDestination{{Backend: "discord", Dest: "111"}, {Backend: "telegram", Dest: "222"}}
	bar := int64(1_796_432_100_000)
	live := diMomentumRawFile(t, cfg.DBFile)
	paper := diMomentumRawFile(t, cfg.PaperDBFile)
	src := diMomentumRawFile(t, cfg.PaperSources[0].DBFile)

	s := newDIMomentumStore(st)
	old := diMomentumTestRequest(cfg, "hl-live", "old-pos", bar, diMomentumStateAgainst, dest, admitted)
	res, err := s.commit(old)
	if err != nil || res.Event == nil || res.Event.Reach != nil {
		t.Fatalf("a base event without a draft: %+v %v", res, err)
	}
	if n := diMomReachSnapshotRows(t, live); n != 0 {
		t.Fatalf("a base-only event wrote %d snapshots", n)
	}
	resume := diMomentumTestRequest(cfg, "hl-live", "old-pos", bar, diMomentumStateAgainst, dest, admitted)
	resume.TryResume = true
	res, err = newDIMomentumStore(st).commit(resume)
	if err != nil || !res.Resumed || res.Restored != nil || res.RestoreReason == "" {
		t.Fatalf("an older event with no snapshot stays a valid base event on restart: %+v %v", res, err)
	}

	commits := map[string]*diMomentumReachSnapshot{}
	for _, c := range []struct{ id, dir string }{{"hl-live", "down"}, {"hl-paper", "up"}, {"hl-src", "down"}} {
		req := diMomentumTestRequest(cfg, c.id, "pos-"+c.id, bar, diMomentumStateAgainst, dest, admitted)
		req.Reach = diMomReachTestDraft(bar, c.dir)
		res, err := s.commit(req)
		if err != nil || res.Event == nil || res.Event.Reach == nil || len(res.Event.Attempts) != 2 {
			t.Fatalf("%s: want an adverse event with a committed snapshot and two attempts, got %+v %v", c.id, res, err)
		}
		if res.Event.Message != diMomentumEnrichedMessage("adverse message", res.Event.Reach) || res.Event.BaseMessage != "adverse message" {
			t.Fatalf("%s: the reserved text must be the base text plus the reach rows, got %q", c.id, res.Event.Message)
		}
		commits[c.id] = res.Event.Reach
	}
	schemaBefore := diMomentumSchemaText(t, live)
	for _, c := range []struct {
		name          string
		db            *sql.DB
		scope, source string
		sid, dir      string
	}{{"live", live, "live", "", "hl-live", "down"}, {"paper", paper, "paper", "", "hl-paper", "up"}, {"source", src, "paper", "src", "hl-src-stored", "down"}} {
		if n := diMomReachSnapshotRows(t, c.db); n != 1 {
			t.Fatalf("%s file holds %d snapshots, want only its own", c.name, n)
		}
		if n := diMomentumCount(t, c.db, `SELECT COUNT(*) FROM di_momentum_reach_snapshots WHERE scope = ? AND source = ? AND strategy_id = ? AND direction = ?`, c.scope, c.source, c.sid, c.dir); n != 1 {
			t.Fatalf("%s file: the snapshot is not bound to (%s, %q, %s)", c.name, c.scope, c.source, c.sid)
		}
		var msg string
		if err := c.db.QueryRow(`SELECT message FROM di_momentum_events WHERE kind = 'adverse' AND activation_id IN (SELECT activation_id FROM di_momentum_reach_snapshots)`).Scan(&msg); err != nil || !strings.Contains(msg, "Past reach") {
			t.Fatalf("%s file: the stored event text must carry the rows: %q %v", c.name, msg, err)
		}
		var base, reachVersion string
		if err := c.db.QueryRow(`SELECT (SELECT value FROM di_momentum_meta WHERE key = 'schema_version'), (SELECT value FROM di_momentum_meta WHERE key = 'reach_schema_version')`).Scan(&base, &reachVersion); err != nil || base != diMomentumSchemaVersion || reachVersion != diMomentumReachSchemaVersion {
			t.Fatalf("%s file: the base schema version must stay %q beside its own reach version, got %q/%q (%v)", c.name, diMomentumSchemaVersion, base, reachVersion, err)
		}
	}

	again := diMomentumTestRequest(cfg, "hl-live", "pos-second", bar, diMomentumStateAgainst, dest, admitted)
	again.Reach = diMomReachTestDraft(bar, "down")
	if res, err := s.commit(again); err != nil || res.Event == nil || res.Event.Reach == nil {
		t.Fatalf("a second snapshot write: %+v %v", res, err)
	}
	if got := diMomentumSchemaText(t, live); got != schemaBefore {
		t.Fatalf("running the reach schema again changed the schema:\n%s\n---\n%s", schemaBefore, got)
	}

	for _, id := range []string{"hl-live", "hl-paper", "hl-src"} {
		req := diMomentumTestRequest(cfg, id, "pos-"+id, bar, diMomentumStateAgainst, dest, admitted)
		if id == "hl-live" {
			req.PositionID = "pos-second"
		}
		req.TryResume = true
		res, err := newDIMomentumStore(st).commit(req)
		if err != nil || !res.Resumed || !res.NoOp || res.Event != nil || res.Restored == nil {
			t.Fatalf("%s restart: want a resumed no-op that restores the snapshot and resends nothing, got %+v %v", id, res, err)
		}
		if id != "hl-live" && !reflect.DeepEqual(res.Restored, commits[id]) {
			t.Fatalf("%s: restored %+v, committed %+v", id, res.Restored, commits[id])
		}
	}
	if n := diMomentumCount(t, live, `SELECT COUNT(*) FROM di_momentum_attempts WHERE outcome = 'reserved'`); n != 0 {
		t.Fatalf("restart left %d attempts reserved; earlier reservations must read as unknown", n)
	}

	if _, err := live.Exec(`UPDATE di_momentum_reach_snapshots SET payload_json = replace(payload_json, '"anchor_close":1500', '"anchor_close":1501') WHERE strategy_id = 'hl-live'`); err != nil {
		t.Fatal(err)
	}
	tampered := diMomentumTestRequest(cfg, "hl-live", "pos-second", bar, diMomentumStateAgainst, dest, admitted)
	tampered.TryResume = true
	if res, err := newDIMomentumStore(st).commit(tampered); err != nil || res.Restored != nil || !strings.Contains(res.RestoreReason, "verify") {
		t.Fatalf("a changed payload must not restore: %+v %v", res, err)
	}
	wrongPos := diMomentumTestRequest(cfg, "hl-paper", "another-pos", bar, diMomentumStateAgainst, dest, admitted)
	wrongPos.TryResume = true
	if res, err := newDIMomentumStore(st).commit(wrongPos); err != nil || res.Restored != nil {
		t.Fatalf("another position must not restore the snapshot: %+v %v", res, err)
	}

	f := newDIMomentumStore(st)
	f.fault = func(stage string) error {
		if stage == "reach_insert" {
			return errors.New("injected snapshot failure")
		}
		return nil
	}
	req := diMomentumTestRequest(cfg, "hl-paper", "pos-fault", bar, diMomentumStateAgainst, dest, admitted)
	req.Reach = diMomReachTestDraft(bar, "up")
	res, err = f.commit(req)
	if err != nil || res.Event == nil || res.Event.Reach != nil || res.Event.Message != "adverse message" || len(res.Event.Attempts) != 2 || !strings.Contains(res.Event.ReachReason, "injected") {
		t.Fatalf("a failed snapshot write must commit the base event with two attempts: %+v %v", res, err)
	}
	if n := diMomentumCount(t, paper, `SELECT COUNT(*) FROM di_momentum_reach_snapshots WHERE position_id = 'pos-fault'`); n != 0 {
		t.Fatalf("a failed snapshot write left %d rows", n)
	}
	if n := diMomentumCount(t, paper, `SELECT COUNT(*) FROM di_momentum_events e JOIN di_momentum_activations a ON a.activation_id = e.activation_id WHERE a.position_id = 'pos-fault' AND e.message = 'adverse message'`); n != 1 {
		t.Fatal("the base event must keep the base text")
	}

	sf := newDIMomentumStore(st)
	sf.fault = func(stage string) error {
		if stage == "reach_schema" {
			return errors.New("injected reach schema failure")
		}
		return nil
	}
	req = diMomentumTestRequest(cfg, "hl-src", "pos-schema", bar, diMomentumStateAgainst, dest, admitted)
	req.Reach = diMomReachTestDraft(bar, "down")
	if res, err := sf.commit(req); err != nil || res.Event == nil || res.Event.Reach != nil {
		t.Fatalf("a reach schema failure must still commit the base event: %+v %v", res, err)
	}
	sf.fault = nil
	req = diMomentumTestRequest(cfg, "hl-src", "pos-schema-2", bar, diMomentumStateAgainst, dest, admitted)
	req.Reach = diMomReachTestDraft(bar, "down")
	if res, err := sf.commit(req); err != nil || res.Event == nil || res.Event.Reach != nil || !strings.Contains(res.Event.ReachReason, "off for this state file") {
		t.Fatalf("after a reach schema failure the file stays base-only until restart, base writes still work: %+v %v", res, err)
	}
	if res, err := sf.commit(diMomentumTestRequest(cfg, "hl-live", "pos-other-file", bar, diMomentumStateAgainst, dest, admitted)); err != nil || res.Event == nil {
		t.Fatalf("another file is unaffected: %+v %v", res, err)
	}

	cf := newDIMomentumStore(st)
	cf.fault = func(stage string) error {
		if stage == "commit" {
			return errors.New("injected base commit failure")
		}
		return nil
	}
	req = diMomentumTestRequest(cfg, "hl-live", "pos-uncertain", bar, diMomentumStateAgainst, dest, admitted)
	req.Reach = diMomReachTestDraft(bar, "down")
	if _, err := cf.commit(req); err == nil {
		t.Fatal("an uncertain base commit must return an error, so the worker sends nothing")
	}
	if n := diMomentumCount(t, live, `SELECT COUNT(*) FROM di_momentum_events e JOIN di_momentum_activations a ON a.activation_id = e.activation_id WHERE a.position_id = 'pos-uncertain'`); n != 0 {
		t.Fatalf("a failed base commit left %d events", n)
	}
	if n := diMomentumCount(t, live, `SELECT COUNT(*) FROM di_momentum_reach_snapshots WHERE position_id = 'pos-uncertain'`); n != 0 {
		t.Fatal("a failed base commit left a snapshot")
	}
	cf.fault = nil
	req.TryResume = true
	if res, err := cf.commit(req); err != nil || res.Event == nil || res.Event.Reach == nil {
		t.Fatalf("the next observation after a failed commit reserves once: %+v %v", res, err)
	}
	if n := diMomentumCount(t, live, `SELECT COUNT(*) FROM di_momentum_events e JOIN di_momentum_activations a ON a.activation_id = e.activation_id WHERE a.position_id = 'pos-uncertain'`); n != 1 {
		t.Fatalf("want exactly one event for the retried observation, got %d", n)
	}

	var inspected *diMomentumInspection
	db, err := st.dbForStrategy("hl-live")
	if err != nil {
		t.Fatal(err)
	}
	if inspected, err = inspectDIMomentumRows(db); err != nil || inspected.ReachSnapshots == nil || *inspected.ReachSnapshots != 3 {
		t.Fatalf("storage inspect counts the live file's snapshots: %+v %v", inspected, err)
	}
	if line := formatDIMomentumInspection(inspected)[0]; !strings.Contains(line, "reach snapshots 3") {
		t.Fatalf("inspect line: %q", line)
	}
}
