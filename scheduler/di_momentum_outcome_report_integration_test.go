package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestDIMomentumOutcomeReportAuthPartitionAndDenominators(t *testing.T) {
	base := diMomentumTestConfig(t)
	dir := t.TempDir()
	cfg := &Config{DBFile: filepath.Join(dir, "shared.db"), PaperSources: []PaperSourceConfig{{ID: "src", DBFile: filepath.Join(dir, "src.db")}},
		Strategies: base.Strategies, DIMomentumOutcome: &DIMomentumOutcomeConfig{HorizonBars: 12, PullbackATR: 1, RetentionDays: 30}}
	st := openSplitStore(t, cfg)
	admitted := diMomentumAllRoles(st)
	s := newDIMomentumStore(st)
	bar := int64(1_796_432_100_000)
	dests := []diMomentumDestination{{Backend: "discord", Dest: "111"}, {Backend: "telegram", Dest: "222"}}

	type ev struct {
		id, status, stop, stopReason, unavailable string
		move                                      *float64
		histN                                     int64
		delivered                                 int
	}
	f := func(v float64) *float64 { return &v }
	plan := []ev{
		{status: "pending"},
		{status: "resolved", move: f(0.5), stop: "reached", histN: 17, delivered: 2},
		{status: "expired", move: f(1.0), stop: "not_reached", histN: 9, delivered: 1},
		{status: "resolved", move: f(2.0), stop: "reached"},
		{status: "expired", move: f(0.2), stop: "unknown", stopReason: "no_recorded_stop"},
		{status: "ambiguous", stop: "unknown", stopReason: "order_ambiguous"},
		{status: "incomplete", stop: "unknown", stopReason: "path_incomplete"},
		{status: "unavailable", stop: "unknown", stopReason: "no_recorded_stop", unavailable: "the anchor came from the backup shared feed (full failover)"},
		{status: "legacy"},
	}
	raw := diMomentumRawFile(t, cfg.DBFile)
	for i, e := range plan {
		b := bar + int64(i)*300000
		var draft *diMomentumOutcomeDraft
		if e.status != "legacy" {
			draft = diMomOutcomeTestDraft(b)
			if e.histN > 0 {
				n, det := e.histN, int64(34)
				draft.History = diMomentumOutcomeHistory{ArtifactSHA256: strings.Repeat("d", 64), MeasurementSHA256: strings.Repeat("c", 64), ReachN: &n, Determinate: &det}
			}
			if e.unavailable != "" {
				draft.Unavailable = e.unavailable
				draft.Stop = diMomentumOutcomeStop{Omitted: e.stopReason}
			}
		}
		req := diMomentumTestRequest(cfg, "hl-live", "pos-"+string(rune('a'+i)), b, diMomentumStateAgainst, dests, admitted)
		req.Outcome = draft
		res, err := s.commit(req)
		if err != nil || res.Event == nil {
			t.Fatalf("event %d: %v", i, err)
		}
		for k := 0; k < e.delivered; k++ {
			if err := s.recordAttempt("hl-live", admitted, res.Event.Attempts[k].ID, diMomentumOutcomeDelivered, ""); err != nil {
				t.Fatal(err)
			}
		}
		if e.status != "pending" && e.status != "legacy" && e.status != "unavailable" {
			if _, err := raw.Exec(`UPDATE di_momentum_outcomes SET status = ?, move_atr = ?, stop_result = ?, stop_reason = ?, finalized_at_ms = 1 WHERE event_id = ?`,
				e.status, diMomentumNullFloat(e.move), e.stop, e.stopReason, res.Event.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	reused := diMomentumTestRequest(cfg, "hl-live", "pos-z", bar+30*300000, diMomentumStateAgainst, nil, admitted)
	changedThreshold := 25.0
	reused.Profile.ADXThreshold = &changedThreshold
	reused.Digest = reused.Profile.digest()
	reused.Outcome = diMomOutcomeTestDraft(bar + 30*300000)
	if _, err := s.commit(reused); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"hl-paper", "hl-src"} {
		if _, err := s.commit(diMomOutcomeRequest(cfg, id, "pos-"+id, bar, admitted, diMomOutcomeTestDraft(bar))); err != nil {
			t.Fatal(err)
		}
	}

	var mu sync.RWMutex
	newServer := func(token string, c *Config) *StatusServer {
		ss := NewStatusServer(NewAppState(), &mu, token, c.Strategies, st)
		ss.SetConfigContext("", c)
		return ss
	}
	call := func(ss *StatusServer, method, query, header string, ctx context.Context) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, diMomentumOutcomeRoute+query, nil)
		if ctx != nil {
			req = req.WithContext(ctx)
		}
		if header != "" {
			req.Header.Set("Authorization", header)
		}
		rec := httptest.NewRecorder()
		ss.handleAPIDIMomentumOutcomes(rec, req)
		return rec
	}
	ss := newServer("tok", cfg)
	auth := "Bearer tok"
	if rec := call(newServer("", cfg), "GET", "?partition=live", "", nil); rec.Code != http.StatusForbidden {
		t.Fatalf("no configured token: want 403, got %d", rec.Code)
	}
	for _, hdr := range []string{"", "Bearer wrong"} {
		if rec := call(ss, "GET", "?partition=live", hdr, nil); rec.Code != http.StatusUnauthorized {
			t.Fatalf("header %q: want 401, got %d", hdr, rec.Code)
		}
	}
	if rec := call(ss, "POST", "?partition=live", auth, nil); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST: want 405, got %d", rec.Code)
	}
	shutdownDraining.Store(true)
	rec := call(ss, "GET", "?partition=live", auth, nil)
	shutdownDraining.Store(false)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("draining: want 503, got %d", rec.Code)
	}
	off := *cfg
	off.DIMomentumOutcome = nil
	if rec := call(newServer("tok", &off), "GET", "?partition=live", auth, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("not configured: want 404, got %d", rec.Code)
	}
	for q, want := range map[string]int{
		"": 400, "?partition=": 400, "?partition=live&partition=paper": 400, "?partition=bogus%3Ax%3Ay": 400,
		"?partition=paper%3Anope": 404, "?partition=live&window_days=0": 400, "?partition=live&window_days=31": 400, "?partition=live&window_days=x": 400,
	} {
		if rec := call(ss, "GET", q, auth, nil); rec.Code != want {
			t.Fatalf("query %q: want %d, got %d %s", q, want, rec.Code, rec.Body.String())
		}
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if rec := call(ss, "GET", "?partition=live", auth, cancelled); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("cancelled request: want 503, got %d", rec.Code)
	}
	ss.diMomentumOutcomeMaxRows = 3
	if rec := call(ss, "GET", "?partition=live", auth, nil); rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "row budget") {
		t.Fatalf("row budget: want 503, got %d %s", rec.Code, rec.Body.String())
	}
	ss.diMomentumOutcomeMaxRows = 0

	decode := func(rec *httptest.ResponseRecorder) diMomentumOutcomeReport {
		t.Helper()
		if rec.Code != http.StatusOK {
			t.Fatalf("want 200, got %d %s", rec.Code, rec.Body.String())
		}
		var out diMomentumOutcomeReport
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	liveRep := decode(call(ss, "GET", "?partition=live", auth, nil))
	var main, legacy, other *diMomentumOutcomeGroup
	for _, g := range liveRep.Groups {
		switch {
		case g.Policy == nil:
			legacy = g
		case g.DefinitionDigest == reused.Digest:
			other = g
		default:
			main = g
		}
	}
	if len(liveRep.Groups) != 3 || main == nil || legacy == nil || other == nil {
		t.Fatalf("want a group per frozen definition and policy (and one for events without a companion), got %d", len(liveRep.Groups))
	}
	if main.Profile != other.Profile || main.DefinitionDigest == other.DefinitionDigest {
		t.Fatal("a reused profile name with another definition must not mix")
	}
	if main.Events != 8 || main.Delivered != 2 {
		t.Fatalf("events %d delivered %d; one delivery per event across attempts", main.Events, main.Delivered)
	}
	want := map[string]int{"pending": 1, "resolved": 2, "expired": 2, "ambiguous": 1, "incomplete": 1, "unavailable": 1}
	for k, v := range want {
		if main.Outcomes[k] != v {
			t.Fatalf("outcome %s = %d, want %d (%+v)", k, main.Outcomes[k], v, main.Outcomes)
		}
	}
	if main.StopUnknown != 4 || main.StopUnknownReasons["order_ambiguous"] != 1 || main.StopUnknownReasons["path_incomplete"] != 1 || main.StopUnknownReasons["no_recorded_stop"] != 2 {
		t.Fatalf("unknown stop results: %d %+v", main.StopUnknown, main.StopUnknownReasons)
	}
	if main.MedianMove.N != 4 || main.MedianMove.Value == nil || *main.MedianMove.Value != 0.5 {
		t.Fatalf("median over resolved and expired (0.2, 0.5, 1.0, 2.0) by nearest rank is 0.5, got %+v", main.MedianMove)
	}
	if main.StopReach.N != 3 || main.StopReach.Reached != 2 {
		t.Fatalf("stop reach over resolved or expired with a known stop: %+v", main.StopReach)
	}
	if len(main.Historical) != 1 {
		t.Fatalf("historical comparison: %+v", main.Historical)
	}
	h := main.Historical[0]
	if h.Matched != 2 || h.ObservedReached != 1 || h.ObservedShare != 0.5 || h.MeanHistoricalRate != (17.0/34+9.0/34)/2 {
		t.Fatalf("the comparison must use the same determinate events on both sides: %+v", h)
	}
	if other.HistoricalStatus == "available" || len(other.Historical) != 0 || other.Outcomes["pending"] != 1 {
		t.Fatalf("no binding leaves the comparison unavailable and the outcomes shown: %+v", other)
	}
	if legacy.Events != 1 || legacy.UnavailableReasons["no_companion"] != 1 || legacy.Outcomes["unavailable"] != 1 {
		t.Fatalf("legacy events are visible as unavailable: %+v", legacy)
	}
	for _, g := range liveRep.Groups {
		if len(g.Strategies) != 1 || g.Strategies[0] != "hl-live" {
			t.Fatalf("the live report must hold only live strategies of the shared file: %+v", g.Strategies)
		}
	}
	paperRep := decode(call(ss, "GET", "?partition=paper", auth, nil))
	if len(paperRep.Groups) != 1 || paperRep.Groups[0].Events != 1 || paperRep.Groups[0].Strategies[0] != "hl-paper" {
		t.Fatalf("paper rows in the shared file stay apart from live: %+v", paperRep.Groups)
	}
	srcRep := decode(call(ss, "GET", "?partition=paper%3Asrc", auth, nil))
	if len(srcRep.Groups) != 1 || srcRep.Groups[0].Strategies[0] != "hl-src" {
		t.Fatalf("the named paper source reads through its storage alias: %+v", srcRep.Groups)
	}
	if one := decode(call(ss, "GET", "?partition=live&window_days=1", auth, nil)); len(one.Groups) != 3 {
		t.Fatalf("a one-day window keeps today's events, got %d groups", len(one.Groups))
	}
}
