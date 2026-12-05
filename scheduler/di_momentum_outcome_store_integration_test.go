package main

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var diMomOutcomePolicy = &DIMomentumOutcomeConfig{HorizonBars: 12, PullbackATR: 1, RetentionDays: 30}

func diMomOutcomeTestDraft(bar int64) *diMomentumOutcomeDraft {
	d := 1.2
	return &diMomentumOutcomeDraft{
		SignalJSON: `{"calc_version":"di_momentum.v1"}`, SeriesJSON: `{"venue":"hyperliquid","symbol":"ETH","timeframe":"5m"}`,
		FeedKey: feedKeyFor("ETH", "5m"), IntervalMs: 300000, SourceClass: diMomentumSourceEmbedded, SourceDetail: "embedded snapshot generation=1",
		AnchorOpenMs: bar, AnchorClose: bar + 300000, ClosePx: 1500, ATR: 10, Direction: "down",
		Stop:        diMomentumOutcomeStop{Kind: "exchange_confirmed", TriggerPx: 1488, CopiedAtMs: bar + 300500, DistanceATR: &d},
		RuleVersion: diMomentumOutcomeRuleVersion, HorizonBars: 12, PullbackATR: 1,
		History: diMomentumOutcomeHistory{Reason: "no reach artifact was loaded at reservation"},
	}
}

func diMomOutcomeRequest(cfg *Config, id, posID string, bar int64, admitted map[storageRole]bool, draft *diMomentumOutcomeDraft) diMomentumCommitRequest {
	req := diMomentumTestRequest(cfg, id, posID, bar, diMomentumStateAgainst, []diMomentumDestination{{Backend: "discord", Dest: "111"}, {Backend: "telegram", Dest: "222"}}, admitted)
	req.Outcome = draft
	return req
}

func TestDIMomentumOutcomeStoreMigrationOwnershipAndRetention(t *testing.T) {
	cfg := diMomentumTestConfig(t)
	st := openSplitStore(t, cfg)
	admitted := diMomentumAllRoles(st)
	bar := int64(1_796_432_100_000)

	legacy := newDIMomentumStore(st)
	legacyReq := diMomentumTestRequest(cfg, "hl-live", "pos-legacy", bar-600000, diMomentumStateAgainst, nil, admitted)
	legacyReq.Reach = diMomReachTestDraft(bar-600000, "down")
	legacyRes, err := legacy.commit(legacyReq)
	if err != nil || legacyRes.Event == nil || legacyRes.Event.Reach == nil {
		t.Fatalf("legacy event with a reach snapshot: %+v %v", legacyRes, err)
	}

	s1 := newDIMomentumStore(st)
	events := map[string]string{}
	for _, id := range []string{"hl-live", "hl-paper", "hl-src"} {
		res, err := s1.commit(diMomOutcomeRequest(cfg, id, "pos-"+id, bar, admitted, diMomOutcomeTestDraft(bar)))
		if err != nil || res.Event == nil || !res.Event.OutcomeRecorded || res.Event.OutcomeReason != "" {
			t.Fatalf("%s: the adverse event must reserve a pending companion: %+v %v", id, res.Event, err)
		}
		events[id] = res.Event.ID
	}
	live := diMomentumRawFile(t, cfg.DBFile)
	for _, c := range []struct {
		name, path, scope, source, sid, id string
	}{{"live", cfg.DBFile, "live", "", "hl-live", "hl-live"}, {"paper", cfg.PaperDBFile, "paper", "", "hl-paper", "hl-paper"},
		{"source", cfg.PaperSources[0].DBFile, "paper", "src", "hl-src-stored", "hl-src"}} {
		db := diMomentumRawFile(t, c.path)
		if n := diMomentumCount(t, db, `SELECT COUNT(*) FROM di_momentum_outcomes`); n != 1 {
			t.Fatalf("%s file holds %d outcome rows, want 1", c.name, n)
		}
		if n := diMomentumCount(t, db, `SELECT COUNT(*) FROM di_momentum_outcomes WHERE scope = ? AND source = ? AND strategy_id = ? AND event_id = ? AND status = 'pending' AND revision = 0`,
			c.scope, c.source, c.sid, events[c.id]); n != 1 {
			t.Fatalf("%s file: the companion is not keyed by (%s, %q, %s, event)", c.name, c.scope, c.source, c.sid)
		}
		for key, want := range map[string]string{"schema_version": "1", "reach_schema_version": "1", "outcome_schema_version": "1"} {
			var got string
			if err := db.QueryRow(`SELECT value FROM di_momentum_meta WHERE key = ?`, key).Scan(&got); err != nil && key != "reach_schema_version" {
				t.Fatalf("%s %s: %v", c.name, key, err)
			} else if err == nil && got != want {
				t.Fatalf("%s %s = %q, want %q", c.name, key, got, want)
			}
		}
	}
	schemaBefore := diMomentumSchemaText(t, live)
	if n := diMomentumCount(t, live, `SELECT COUNT(*) FROM di_momentum_events WHERE event_id = ?`, legacyRes.Event.ID); n != 1 {
		t.Fatal("the legacy event must stay readable")
	}
	if n := diMomentumCount(t, live, `SELECT COUNT(*) FROM di_momentum_outcomes WHERE event_id = ?`, legacyRes.Event.ID); n != 0 {
		t.Fatal("a legacy event must never get a companion")
	}

	s2 := newDIMomentumStore(st)
	if _, err := s2.commit(diMomOutcomeRequest(cfg, "hl-live", "pos-hl-live-2", bar+300000, admitted, diMomOutcomeTestDraft(bar+300000))); err != nil {
		t.Fatal(err)
	}
	if got := diMomentumSchemaText(t, live); got != schemaBefore {
		t.Fatalf("applying the schema twice changed it:\n%s\n---\n%s", schemaBefore, got)
	}
	st.Close()
	st2 := openSplitStore(t, cfg)
	s3 := newDIMomentumStore(st2)
	gate := newDIMomentumOutcomeGate(cfg)
	db, role, err := s3.outcomeDB("hl-src", nil)
	if err != nil {
		t.Fatal(err)
	}
	scan, err := s3.scanPendingOutcomes(context.Background(), db, role, map[string]string{"hl-src-stored": "hl-src"}, "", 10)
	if err != nil || len(scan.Rows) != 1 || scan.Rows[0].ProcID != "hl-src" || scan.Rows[0].StoredID != "hl-src-stored" || scan.Rows[0].Source != "src" {
		t.Fatalf("after reopen the named paper source row must load through its storage alias: %+v %v", scan.Rows, err)
	}
	if n := diMomentumCount(t, diMomentumRawFile(t, cfg.DBFile), `SELECT COUNT(*) FROM di_momentum_reach_snapshots WHERE event_id = ?`, legacyRes.Event.ID); n != 1 {
		t.Fatal("the historical reach snapshot must stay readable")
	}

	shared := &Config{DBFile: filepath.Join(t.TempDir(), "shared.db"), Strategies: cfg.Strategies[:2]}
	sst := openSplitStore(t, shared)
	ss := newDIMomentumStore(sst)
	sharedAdmitted := diMomentumAllRoles(sst)
	for _, id := range []string{"hl-live", "hl-paper"} {
		if _, err := ss.commit(diMomOutcomeRequest(shared, id, "pos-"+id, bar, sharedAdmitted, diMomOutcomeTestDraft(bar))); err != nil {
			t.Fatal(err)
		}
	}
	sraw := diMomentumRawFile(t, shared.DBFile)
	if n := diMomentumCount(t, sraw, `SELECT COUNT(DISTINCT scope) FROM di_momentum_outcomes`); n != 2 {
		t.Fatalf("live and paper rows in one shared file must keep their scope, got %d scopes", n)
	}

	db, role, _ = s3.outcomeDB("hl-live", nil)
	scan, err = s3.scanPendingOutcomes(context.Background(), db, role, map[string]string{"hl-live": "hl-live"}, "", 10)
	if err != nil || len(scan.Rows) != 2 {
		t.Fatalf("live pending rows: %+v %v", scan.Rows, err)
	}
	row := scan.Rows[0]
	admit := func() error { return gate.admit("hl-live", gate.load()["hl-live"].Gen) }
	next := row.Cursor
	next.BarsDone, next.LastOpenMs, next.Running = 1, row.AnchorOpenMs+row.IntervalMs, 0.3
	if err := s3.applyOutcomeUpdate(db, diMomentumOutcomeUpdate{Row: row, Cursor: next}, admit); err != nil {
		t.Fatal(err)
	}
	if err := s3.applyOutcomeUpdate(db, diMomentumOutcomeUpdate{Row: row, Cursor: next}, admit); !errors.Is(err, errDIMomentumOutcomeStale) {
		t.Fatalf("a stale revision must not commit, got %v", err)
	}
	row.Revision++
	move := 0.3
	term := &diMomentumOutcomeTerminal{Status: diMomentumOutcomeResolved, MoveATR: &move, Bars: 1, Reason: "pullback inside the bar", StopResult: diMomentumStopNotReached}
	if err := s3.applyOutcomeUpdate(db, diMomentumOutcomeUpdate{Row: row, Cursor: next, Terminal: term}, admit); err != nil {
		t.Fatal(err)
	}
	livePath := cfg.DBFile
	lraw := diMomentumRawFile(t, livePath)
	old := time.Now().Add(-40 * 24 * time.Hour).UnixMilli()
	if _, err := lraw.Exec(`UPDATE di_momentum_outcomes SET finalized_at_ms = ? WHERE event_id = ?`, old, row.EventID); err != nil {
		t.Fatal(err)
	}
	if _, err := lraw.Exec(`UPDATE di_momentum_outcomes SET reserved_at_ms = ? WHERE status = 'pending'`, old); err != nil {
		t.Fatal(err)
	}
	before := time.Now().UnixMilli() - 30*diMomentumOutcomeDayMs
	n, err := s3.pruneOutcomes(db, role, []string{"hl-live"}, before, admit)
	if err != nil || n != 1 {
		t.Fatalf("prune removed %d rows (%v), want the one old terminal row", n, err)
	}
	if c := diMomentumCount(t, lraw, `SELECT COUNT(*) FROM di_momentum_outcomes WHERE status = 'pending'`); c != 1 {
		t.Fatalf("prune must keep pending rows (reserved long ago), got %d", c)
	}
	if c := diMomentumCount(t, lraw, `SELECT COUNT(*) FROM di_momentum_events WHERE event_id = ?`, row.EventID); c != 1 {
		t.Fatal("prune must keep the base warning event")
	}
	if c := diMomentumCount(t, lraw, `SELECT COUNT(*) FROM di_momentum_attempts WHERE event_id = ?`, row.EventID); c != 2 {
		t.Fatal("prune must keep delivery attempts")
	}
	if c := diMomentumCount(t, lraw, `SELECT COUNT(*) FROM di_momentum_reach_snapshots`); c != 1 {
		t.Fatal("prune must keep reach snapshots")
	}
	cfg.Strategies[0].DIMomentumAlert = &DIMomentumAlertConfig{Enabled: false, Profiles: cfg.Strategies[0].DIMomentumAlert.Profiles}
	gate.rebuild(cfg)
	if _, err := s3.pruneOutcomes(db, role, []string{"hl-live"}, time.Now().UnixMilli(), admit); !errors.Is(err, errDIMomentumOutcomeFenced) {
		t.Fatalf("prune admitted under an old enable generation must be fenced, got %v", err)
	}

	insp, err := inspectDIMomentumRows(db)
	if err != nil || insp.Outcomes[diMomentumOutcomePending] != 1 {
		t.Fatalf("storage-inspect counts by status: %+v %v", insp, err)
	}
	if line := strings.Join(formatDIMomentumInspection(insp), ""); !strings.Contains(line, "outcomes pending=1") {
		t.Fatalf("storage-inspect line: %s", line)
	}
}

func TestDIMomentumOutcomeReservationFaultsAndDrafts(t *testing.T) {
	cfg := diMomentumTestConfig(t)
	st := openSplitStore(t, cfg)
	admitted := diMomentumAllRoles(st)
	bar := int64(1_796_432_100_000)
	raw := diMomentumRawFile(t, cfg.DBFile)

	for i, stage := range []string{"outcome_insert", "outcome_savepoint", "outcome_schema"} {
		s := newDIMomentumStore(st)
		s.fault = func(got string) error {
			if got == stage {
				return errors.New("injected " + stage)
			}
			return nil
		}
		b := bar + int64(i)*300000
		res, err := s.commit(diMomOutcomeRequest(cfg, "hl-live", "pos-f"+stage, b, admitted, diMomOutcomeTestDraft(b)))
		if err != nil || res.Event == nil {
			t.Fatalf("%s: the base warning must commit, got %+v %v", stage, res, err)
		}
		if res.Event.OutcomeRecorded || !strings.Contains(res.Event.OutcomeReason, "injected "+stage) {
			t.Fatalf("%s: the companion must be skipped with its reason, got %+v", stage, res.Event)
		}
		if n := diMomentumCount(t, raw, `SELECT COUNT(*) FROM di_momentum_attempts WHERE event_id = ?`, res.Event.ID); n != 2 || len(res.Event.Attempts) != 2 {
			t.Fatalf("%s: both attempts must be reserved once before any send, got %d", stage, n)
		}
		if n := diMomentumCount(t, raw, `SELECT COUNT(*) FROM di_momentum_events WHERE activation_id = ?`, res.Activation.ID); n != 1 {
			t.Fatalf("%s: the base reservation must exist exactly once, got %d", stage, n)
		}
		if stage == "outcome_schema" {
			s.fault = nil
			b2 := b + 3_000_000
			res2, err := s.commit(diMomOutcomeRequest(cfg, "hl-live", "pos-g", b2, admitted, diMomOutcomeTestDraft(b2)))
			if err != nil || res2.Event == nil || res2.Event.OutcomeRecorded || !strings.Contains(res2.Event.OutcomeReason, "off for this state file") {
				t.Fatalf("a schema failure turns outcome records off for the file until restart: %+v %v", res2.Event, err)
			}
			if s.fileState(storageRolePrimary).latched || s.fileState(storageRolePrimary).reachOff {
				t.Fatal("an outcome schema failure must not set the base latch or the reach latch")
			}
		}
	}

	for _, side := range []string{"long", "short"} {
		dir := diMomentumReachDirection(side)
		table, calc, p := diMomReachSyntheticTable(dir)
		table.HorizonBars, table.PullbackATR = 12, 1
		calc.SourceClass = diMomentumSourceSharedPrimary
		now := time.UnixMilli(calc.Result.BoundaryMs + 1000)
		sign := 1.0
		if side == "short" {
			sign = -1
		}
		pos := diMomentumPositionCopy{PositionID: "p", Side: side, Quantity: 1, CopiedAt: now}
		stop := &diMomentumStopView{Kind: "exchange_confirmed", TriggerPx: 1500 - sign*7}
		d := buildDIMomentumOutcomeDraft(diMomOutcomePolicy, table, calc, p, pos, stop, now)
		if d.Unavailable != "" || d.Stop.DistanceATR == nil || *d.Stop.DistanceATR != 0.7 || d.History.ReachN == nil || *d.History.ReachN != 17 || *d.History.Determinate != 34 {
			t.Fatalf("%s: a full match freezes the binding at the stop distance: %+v %+v", side, d, d.History)
		}
		if d.History.ArtifactSHA256 != table.SHA256 || d.History.MeasurementSHA256 != table.MeasurementSHA256 || !strings.Contains(d.History.CellJSON, `"direction":"`+dir+`"`) {
			t.Fatalf("%s: binding identity %+v", side, d.History)
		}
		for name, mut := range map[string]func(c *diMomentumCalc, pol *DIMomentumOutcomeConfig, tb *diMomentumReachTable, s **diMomentumStopView, at *time.Time){
			"horizon": func(_ *diMomentumCalc, pol *DIMomentumOutcomeConfig, _ *diMomentumReachTable, _ **diMomentumStopView, _ *time.Time) {
				pol.HorizonBars = 13
			},
			"pullback": func(_ *diMomentumCalc, pol *DIMomentumOutcomeConfig, _ *diMomentumReachTable, _ **diMomentumStopView, _ *time.Time) {
				pol.PullbackATR = 1.5
			},
			"cell": func(c *diMomentumCalc, _ *DIMomentumOutcomeConfig, _ *diMomentumReachTable, _ **diMomentumStopView, _ *time.Time) {
				c.Result.ATRMethod = "wilder"
			},
			"expired": func(_ *diMomentumCalc, _ *DIMomentumOutcomeConfig, tb *diMomentumReachTable, _ **diMomentumStopView, at *time.Time) {
				*at = time.UnixMilli(tb.ExpiresAtMs)
			},
			"no stop": func(_ *diMomentumCalc, _ *DIMomentumOutcomeConfig, _ *diMomentumReachTable, s **diMomentumStopView, _ *time.Time) {
				*s = nil
			},
			"range": func(_ *diMomentumCalc, _ *DIMomentumOutcomeConfig, _ *diMomentumReachTable, s **diMomentumStopView, _ *time.Time) {
				*s = &diMomentumStopView{Kind: "exchange_confirmed", TriggerPx: 1500 - sign*40}
			},
		} {
			c, pol, at, sv := calc, *diMomOutcomePolicy, now, stop
			tb := *table
			mut(&c, &pol, &tb, &sv, &at)
			got := buildDIMomentumOutcomeDraft(&pol, &tb, c, p, pos, sv, at)
			if got.Unavailable != "" || got.History.ReachN != nil || got.History.Reason == "" {
				t.Fatalf("%s %s: an unmatched artifact leaves the outcome pending with no binding: %+v", side, name, got.History)
			}
		}
		backup := calc
		backup.SourceClass = diMomentumSourceSharedBackup
		if got := buildDIMomentumOutcomeDraft(diMomOutcomePolicy, table, backup, p, pos, stop, now); !strings.Contains(got.Unavailable, "full failover") {
			t.Fatalf("%s: a full-failover anchor must be unavailable, got %q", side, got.Unavailable)
		}
		unproved := calc
		unproved.ReachReason = "the close does not match the selected bar"
		if got := buildDIMomentumOutcomeDraft(diMomOutcomePolicy, table, unproved, p, pos, stop, now); !strings.Contains(got.Unavailable, "not proved") {
			t.Fatalf("%s: an unproved anchor must be unavailable, got %q", side, got.Unavailable)
		}
		wrong := &diMomentumStopView{Kind: "paper_trigger", TriggerPx: 1500 + sign*5}
		if got := buildDIMomentumOutcomeDraft(diMomOutcomePolicy, table, calc, p, pos, wrong, now); got.Stop.Omitted != diMomentumReachStopNotAdverse || got.Stop.DistanceATR != nil {
			t.Fatalf("%s: a stop on the favourable side is ineligible: %+v", side, got.Stop)
		}
		at := &diMomentumStopView{Kind: "paper_trigger", TriggerPx: 1500}
		if got := buildDIMomentumOutcomeDraft(diMomOutcomePolicy, table, calc, p, pos, at, now); got.Stop.Omitted != diMomentumReachStopZeroDistance {
			t.Fatalf("%s: a stop at the anchor close is ineligible: %+v", side, got.Stop)
		}
		if buildDIMomentumOutcomeDraft(nil, table, calc, p, pos, stop, now) != nil {
			t.Fatal("no policy, no companion")
		}
	}

	s := newDIMomentumStore(st)
	d := diMomOutcomeTestDraft(bar + 9_000_000)
	d.Unavailable = "the anchor came from the backup shared feed (full failover); outcome evidence needs the primary or embedded source"
	d.Stop = diMomentumOutcomeStop{Omitted: diMomentumReachStopNone}
	res, err := s.commit(diMomOutcomeRequest(cfg, "hl-live", "pos-u", bar+9_000_000, admitted, d))
	if err != nil || res.Event == nil || res.Event.OutcomeUnavailable == "" {
		t.Fatalf("an unavailable companion is still recorded: %+v %v", res.Event, err)
	}
	var status, stopResult, stopReason string
	var finalized int64
	if err := raw.QueryRow(`SELECT status, stop_result, stop_reason, finalized_at_ms FROM di_momentum_outcomes WHERE event_id = ?`, res.Event.ID).Scan(&status, &stopResult, &stopReason, &finalized); err != nil {
		t.Fatal(err)
	}
	if status != diMomentumOutcomeUnavailable || stopResult != diMomentumStopUnknown || stopReason != diMomentumReachStopNone || finalized == 0 {
		t.Fatalf("unavailable companion: %s %s %s %d", status, stopResult, stopReason, finalized)
	}
	recov := diMomOutcomeRequest(cfg, "hl-live", "pos-u", bar+9_300_000, admitted, diMomOutcomeTestDraft(bar+9_300_000))
	recov.Current = &res.Activation
	recov.Obs.State = diMomentumStateNeutral
	rres, err := s.commit(recov)
	if err != nil || rres.Event == nil || rres.Event.Kind != diMomentumEventRecovery || rres.Event.OutcomeRecorded {
		t.Fatalf("a recovery event gets no companion: %+v %v", rres.Event, err)
	}
}
