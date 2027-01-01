package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"testing"
	"time"
)

type diMomOutcomeFakeChild struct {
	mu    sync.Mutex
	jobs  []diMomentumOutcomeEnvelopeJob
	calls int
	reply func(j diMomentumOutcomeEnvelopeJob, fresh int) diMomentumOutcomeChildResult
}

func (f *diMomOutcomeFakeChild) run(_ context.Context, stdin []byte) ([]byte, error) {
	var env struct {
		OutcomeJobs []diMomentumOutcomeEnvelopeJob `json:"outcome_jobs"`
		Frames      map[string]struct {
			Timing struct {
				Bars [][3]any `json:"bars"`
			} `json:"timing"`
		} `json:"frames"`
	}
	if err := json.Unmarshal(stdin, &env); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	var out []diMomentumOutcomeChildResult
	for _, j := range env.OutcomeJobs {
		f.jobs = append(f.jobs, j)
		fresh := 0
		for _, b := range env.Frames[j.Frame].Timing.Bars {
			if int64(b[0].(float64)) > j.Cursor.LastOpenMs {
				fresh++
			}
		}
		out = append(out, f.reply(j, fresh))
	}
	return json.Marshal(map[string]any{"version": 1, "calc_version": diMomentumCalcVersion, "results": []any{}, "outcome_results": out})
}

func diMomOutcomeStepReply(j diMomentumOutcomeEnvelopeJob, fresh int) diMomentumOutcomeChildResult {
	c := j.Cursor
	step := fresh
	if c.BarsDone+step > j.HorizonBars {
		step = j.HorizonBars - c.BarsDone
	}
	c.BarsDone += step
	c.LastOpenMs = j.AnchorOpenMs + int64(c.BarsDone)*j.IntervalMs
	c.Running += 0.1 * float64(step)
	c.LastBarSHA256, c.EvidenceSHA = strings.Repeat("a", 64), strings.Repeat("b", 64)
	res := diMomentumOutcomeChildResult{ID: j.ID, OK: true, RuleVersion: j.RuleVersion, Cursor: c, Advanced: step, Hold: "no verified closed bar"}
	if c.BarsDone >= j.HorizonBars {
		m := c.Running
		res.Hold = ""
		res.Terminal = &diMomentumOutcomeTerminal{Status: diMomentumOutcomeExpired, MoveATR: &m, Bars: c.BarsDone, Reason: "horizon reached", StopResult: diMomentumStopNotReached}
	}
	return res
}

func diMomOutcomeFeedBars(ev *diMomentumOutcomeEvidence, sk diMomentumSeriesKey, anchorOpen, interval int64, n int, cutoff int64) {
	bars := make([]diMomentumEvidenceBar, 0, n)
	for k := 1; k <= n; k++ {
		o := anchorOpen + int64(k)*interval
		bars = append(bars, diMomentumEvidenceBar{OpenMs: o, CloseMs: o + interval - 1, Open: 1500, High: 1501, Low: 1499, Close: 1500})
	}
	ev.mu.Lock()
	ev.mergeLocked(sk, interval, bars, cutoff, "test")
	ev.mu.Unlock()
}

func diMomOutcomeStatus(t *testing.T, path, eventID string) (string, int, int64) {
	t.Helper()
	var status string
	var bars int
	var rev int64
	if err := diMomentumRawFile(t, path).QueryRow(`SELECT status, bars_done, revision FROM di_momentum_outcomes WHERE event_id = ?`, eventID).Scan(&status, &bars, &rev); err != nil {
		t.Fatal(err)
	}
	return status, bars, rev
}

func TestDIMomentumOutcomeReloadFenceAndWriterIsolation(t *testing.T) {
	t.Run("a failed calculation writes nothing", diMomOutcomeEngineFailures)
	cfg := diMomentumTestConfig(t)
	st := openSplitStore(t, cfg)
	admitted := diMomentumAllRoles(st)
	bar := int64(1_796_432_100_000)
	s := newDIMomentumStore(st)
	res, err := s.commit(diMomOutcomeRequest(cfg, "hl-live", "pos-1", bar, admitted, diMomOutcomeTestDraft(bar)))
	if err != nil || res.Event == nil {
		t.Fatal(err)
	}
	ev1 := res.Event.ID

	gate := newDIMomentumOutcomeGate(cfg)
	evd := newDIMomentumOutcomeEvidence(func(string, ...any) {})
	var logs []string
	lane := newDIMomentumOutcomeLane(s, evd, gate, *diMomOutcomePolicy, func(f string, a ...any) { logs = append(logs, f) })
	child := &diMomOutcomeFakeChild{reply: diMomOutcomeStepReply}
	lane.childRun = child.run
	now := time.UnixMilli(bar + 600_000)
	lane.now = func() time.Time { return now }
	sk := diMomentumSeriesKey{feedKeyFor("ETH", "5m"), diMomentumSourceEmbedded}

	if st := lane.pass(context.Background()); st.Scanned != 1 || st.Jobs != 0 || st.Advanced != 0 {
		t.Fatalf("no evidence yet: the row is scanned and held without a child call or write, got %+v", st)
	}
	if child.calls != 0 {
		t.Fatal("a row without evidence must not call the child")
	}
	if w := evd.watched(); len(w) != 1 || w[0] != sk {
		t.Fatalf("the watch set must name the frozen series, got %+v", w)
	}
	diMomOutcomeFeedBars(evd, sk, bar, 300000, 1, bar+600_000)

	disabled := *cfg
	disabled.Strategies = append([]StrategyConfig(nil), cfg.Strategies...)
	disabled.Strategies[0].DIMomentumAlert = &DIMomentumAlertConfig{Enabled: false, Profiles: cfg.Strategies[0].DIMomentumAlert.Profiles}
	lane.hook = func(stage string) {
		if stage == "before_commit" {
			gate.rebuild(&disabled)
		}
	}
	st1 := lane.pass(context.Background())
	if st1.Jobs != 1 || st1.Fenced != 1 || st1.Advanced != 0 {
		t.Fatalf("disable after the child call: the queued write must be fenced, got %+v", st1)
	}
	if status, bars, rev := diMomOutcomeStatus(t, cfg.DBFile, ev1); status != "pending" || bars != 0 || rev != 0 {
		t.Fatalf("a fenced write must not commit: %s %d %d", status, bars, rev)
	}
	lane.hook = nil
	calls := child.calls
	if st2 := lane.pass(context.Background()); st2.Scanned != 0 || child.calls != calls {
		t.Fatalf("a disabled strategy gets no scan, child call or write, got %+v", st2)
	}

	changed := *cfg
	changed.Strategies = append([]StrategyConfig(nil), cfg.Strategies...)
	other := 33.0
	changed.Strategies[0].DIMomentumAlert = &DIMomentumAlertConfig{Enabled: true, Profiles: []DIMomentumProfile{{Name: "5m_24", Timeframe: "15m", Period: 9, ADXThreshold: &other}}}
	gate.rebuild(&changed)
	now = time.UnixMilli(bar + 300000 + 13*300000)
	diMomOutcomeFeedBars(evd, sk, bar, 300000, 12, now.UnixMilli())
	for i := 0; i < 20; i++ {
		lane.pass(context.Background())
		if status, _, _ := diMomOutcomeStatus(t, cfg.DBFile, ev1); status != "pending" {
			break
		}
	}
	status, bars, _ := diMomOutcomeStatus(t, cfg.DBFile, ev1)
	if status != diMomentumOutcomeExpired || bars != 12 {
		t.Fatalf("after re-enable past the horizon the row resumes on its frozen inputs: %s %d", status, bars)
	}
	for _, j := range child.jobs {
		if j.HorizonBars != 12 || j.PullbackATR != 1 || j.StopATR == nil || *j.StopATR != 1.2 || j.Timeframe != "5m" || j.IntervalMs != 300000 ||
			j.AnchorOpenMs != bar || j.AnchorClose != 1500 || j.ATR != 10 || j.Direction != "down" {
			t.Fatalf("a job must carry the frozen inputs whatever the current profile is: %+v", j)
		}
	}

	res2, err := s.commit(diMomOutcomeRequest(cfg, "hl-live", "pos-2", bar+900000, admitted, diMomOutcomeTestDraft(bar+900000)))
	if err != nil || res2.Event == nil || !res2.Event.OutcomeRecorded {
		t.Fatal(err)
	}
	diMomOutcomeFeedBars(evd, sk, bar+900000, 300000, 3, now.UnixMilli())
	liveDB, _ := st.dbForStrategy("hl-live")
	held, err := liveDB.db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	st3 := lane.pass(context.Background())
	waited := time.Since(started)
	held.Close()
	if st3.Advanced != 0 || st3.Deferred == 0 || waited > 2*time.Second {
		t.Fatalf("a held writer: the pass must yield without waiting, got %+v after %s", st3, waited)
	}
	state := NewAppState()
	for _, sc := range cfg.Strategies {
		state.Strategies[sc.ID] = &StrategyState{ID: sc.ID, Type: sc.Type, Platform: sc.Platform, Cash: 100, InitialCapital: 100,
			Positions: map[string]*Position{}, OptionPositions: map[string]*OptionPosition{}}
	}
	for part, err := range st.SaveAllCycle(state, nil) {
		if err != nil {
			t.Fatalf("trading save for %s failed beside the outcome lane: %v", part, err)
		}
	}
	for _, part := range activePartitions(cfg.Strategies) {
		if n := st.saveFailures(part); n != 0 {
			t.Fatalf("save health for %s changed: %d failures", part, n)
		}
	}
	if st4 := lane.pass(context.Background()); st4.Advanced == 0 {
		t.Fatalf("after the writer is free the row advances, got %+v", st4)
	}

	s.fault = func(stage string) error {
		if stage == "outcome_update" {
			return errors.New("injected outcome write failure")
		}
		return nil
	}
	_, beforeBars, beforeRev := diMomOutcomeStatus(t, cfg.DBFile, res2.Event.ID)
	diMomOutcomeFeedBars(evd, sk, bar+900000, 300000, 11, now.UnixMilli())
	if st5 := lane.pass(context.Background()); len(st5.Errors) == 0 || st5.Advanced != 0 {
		t.Fatalf("an injected write failure is reported and nothing commits, got %+v", st5)
	}
	if _, b, r := diMomOutcomeStatus(t, cfg.DBFile, res2.Event.ID); b != beforeBars || r != beforeRev {
		t.Fatal("a failed outcome write must roll back")
	}
	if r, err := s.commit(diMomentumTestRequest(cfg, "hl-paper", "pos-p", bar, diMomentumStateAgainst, nil, admitted)); err != nil || r.Event == nil {
		t.Fatalf("the base warning continues after an outcome write failure: %v", err)
	}

	fresh := newDIMomentumStore(st)
	fresh.fault = func(stage string) error {
		if stage == "outcome_schema" {
			return errors.New("injected outcome init failure")
		}
		return nil
	}
	lane2 := newDIMomentumOutcomeLane(fresh, evd, gate, *diMomOutcomePolicy, func(string, ...any) {})
	lane2.childRun = child.run
	lane2.now = lane.now
	if st6 := lane2.pass(context.Background()); st6.Advanced != 0 {
		t.Fatalf("an init failure must stop outcome writes, got %+v", st6)
	}
	if !fresh.fileState(storageRolePrimary).outcomeOff || fresh.fileState(storageRolePrimary).latched {
		t.Fatal("an outcome init failure sets only the outcome latch")
	}
	fresh.fault = nil
	if r, err := fresh.commit(diMomentumTestRequest(cfg, "hl-live", "pos-3", bar+3_000_000, diMomentumStateAgainst, nil, admitted)); err != nil || r.Event == nil {
		t.Fatalf("the base warning continues after an outcome init failure: %v", err)
	}
	if fs := fresh.fileState(storageRolePrimary); fs.latched || fs.reachOff {
		t.Fatal("the outcome latch never reaches the base or reach latch")
	}
}

type diMomOutcomeBoundRig struct {
	t      *testing.T
	cfg    *Config
	s      *diMomentumStore
	evd    *diMomentumOutcomeEvidence
	lane   *diMomentumOutcomeLane
	child  *diMomOutcomeFakeChild
	logs   []string
	bar    int64
	events map[string]diMomentumSeriesKey
	edit   func(d *diMomentumOutcomeDraft)
	n      int
}

func newDIMomOutcomeBoundRig(t *testing.T) *diMomOutcomeBoundRig {
	cfg := diMomentumTestConfig(t)
	st := openSplitStore(t, cfg)
	r := &diMomOutcomeBoundRig{t: t, cfg: cfg, s: newDIMomentumStore(st), evd: newDIMomentumOutcomeEvidence(func(string, ...any) {}),
		bar: int64(1_796_432_100_000), events: map[string]diMomentumSeriesKey{}}
	r.lane = newDIMomentumOutcomeLane(r.s, r.evd, newDIMomentumOutcomeGate(cfg), *diMomOutcomePolicy, func(f string, a ...any) {
		r.logs = append(r.logs, fmt.Sprintf(f, a...))
	})
	r.child = &diMomOutcomeFakeChild{reply: diMomOutcomeStepReply}
	r.lane.childRun = r.child.run
	r.at(r.bar + 300000)
	return r
}

func (r *diMomOutcomeBoundRig) at(ms int64) {
	now := time.UnixMilli(ms)
	r.lane.now = func() time.Time { return now }
}

func (r *diMomOutcomeBoundRig) horizonEnd() int64 { return r.bar + 13*300000 }

func (r *diMomOutcomeBoundRig) reserve(sk diMomentumSeriesKey) string {
	r.t.Helper()
	d := diMomOutcomeTestDraft(r.bar)
	d.FeedKey, d.SourceClass = sk.Key, sk.Class
	if r.edit != nil {
		r.edit(d)
	}
	r.n++
	res, err := r.s.commit(diMomOutcomeRequest(r.cfg, "hl-live", fmt.Sprintf("pos-%03d", r.n), r.bar, diMomentumAllRoles(r.s.st), d))
	if err != nil || res.Event == nil || !res.Event.OutcomeRecorded {
		r.t.Fatalf("reserve %+v: %+v %v", sk, res.Event, err)
	}
	r.events[res.Event.ID] = sk
	return res.Event.ID
}

func (r *diMomOutcomeBoundRig) row(eventID string) (string, string) {
	r.t.Helper()
	var status, reason string
	if err := diMomentumRawFile(r.t, r.cfg.DBFile).QueryRow(`SELECT status, terminal_reason FROM di_momentum_outcomes WHERE event_id = ?`, eventID).Scan(&status, &reason); err != nil {
		r.t.Fatal(err)
	}
	return status, reason
}

func diMomOutcomeEvidenceSnap(cutoffMs int64, keys []marketFeedKey, anchor int64, n int, skipOpen int64) *marketSnapshot {
	const interval = int64(300000)
	snap := &marketSnapshot{SealedAt: time.UnixMilli(cutoffMs).UTC(), keys: make(map[marketFeedKey]*marketSnapshotKey, len(keys))}
	for _, k := range keys {
		var bars []feedBar
		for i := 1; i <= n; i++ {
			o := anchor + int64(i)*interval
			if o == skipOpen || o+interval > cutoffMs {
				continue
			}
			bars = append(bars, feedBar{OpenMs: o, CloseMs: o + interval - 1, HasClose: true, Open: 1500, High: 1501, Low: 1499, Close: 1500})
		}
		snap.keys[k] = &marketSnapshotKey{Key: k, IntervalMs: interval, Bars: bars, Readiness: feedKeyReadiness{Key: k, Ready: true}}
	}
	return snap
}

func diMomOutcomeSeriesKeys(prefix string, n int) []diMomentumSeriesKey {
	out := make([]diMomentumSeriesKey, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, diMomentumSeriesKey{feedKeyFor(fmt.Sprintf("%s%03d", prefix, i), "5m"), diMomentumSourceEmbedded})
	}
	return out
}

func diMomOutcomeFeedKeys(sks []diMomentumSeriesKey) []marketFeedKey {
	out := make([]marketFeedKey, 0, len(sks))
	for _, sk := range sks {
		out = append(out, sk.Key)
	}
	return out
}

func (r *diMomOutcomeBoundRig) storedRow(eventID string) string {
	r.t.Helper()
	rows, err := diMomentumRawFile(r.t, r.cfg.DBFile).Query(`SELECT bars_done, running_atr, stop_reached, last_open_ms, last_bar_sha256, evidence_sha256, hold_reason, status, move_atr,
 stop_result, stop_reason, terminal_reason, terminal_bars, revision FROM di_momentum_outcomes WHERE event_id = ?`, eventID)
	if err != nil {
		r.t.Fatal(err)
	}
	defer rows.Close()
	cells := make([]any, 14)
	for i := range cells {
		cells[i] = new(any)
	}
	if !rows.Next() {
		r.t.Fatalf("no outcome row %s", eventID)
	}
	if err := rows.Scan(cells...); err != nil {
		r.t.Fatal(err)
	}
	out := make([]string, len(cells))
	for i, c := range cells {
		out[i] = fmt.Sprintf("%v", *c.(*any))
		if f, ok := (*c.(*any)).(float64); ok {
			out[i] = fmt.Sprintf("%016x", math.Float64bits(f))
		}
	}
	return strings.Join(out, "|")
}

func (r *diMomOutcomeBoundRig) deferrals(text string) int {
	n := 0
	for _, l := range r.logs {
		if strings.Contains(l, "the row stays pending") && strings.Contains(l, text) {
			n++
		}
	}
	return n
}

func diMomOutcomeEngineFailures(t *testing.T) {
	const fresh = "0|0000000000000000|0|0||||pending|<nil>|||" + "|0|0"
	goEngine := func() diMomentumEngineSelection { return diMomentumEngineSelection{Mode: supportJobEngineGo} }
	keys := []diMomentumSeriesKey{{feedKeyFor("ETH", "5m"), diMomentumSourceEmbedded}, {feedKeyFor("SOL", "5m"), diMomentumSourceEmbedded}}
	atHorizon := func(t *testing.T, edit func(d *diMomentumOutcomeDraft)) (*diMomOutcomeBoundRig, []string) {
		r := newDIMomOutcomeBoundRig(t)
		r.lane.engine = goEngine
		r.lane.childRun = func(context.Context, []byte) ([]byte, error) {
			t.Error("the Go engine started a child")
			return nil, errors.New("no child")
		}
		ids := []string{r.reserve(keys[0])}
		r.edit = edit
		ids = append(ids, r.reserve(keys[1]))
		r.at(r.horizonEnd())
		r.lane.pass(context.Background())
		r.evd.observe(diMomentumPublication{Snapshot: diMomOutcomeEvidenceSnap(r.horizonEnd(), diMomOutcomeFeedKeys(keys), r.bar, 12, 0)})
		return r, ids
	}
	unchanged := func(t *testing.T, r *diMomOutcomeBoundRig, ids []string, what string) {
		t.Helper()
		for _, id := range ids {
			if got := r.storedRow(id); got != fresh {
				t.Errorf("%s changed the row: %s", what, got)
			}
		}
	}
	finishes := func(t *testing.T, r *diMomOutcomeBoundRig, ids []string) {
		t.Helper()
		r.lane.hook = nil
		r.lane.pass(context.Background())
		for _, id := range ids {
			if status, _, rev := diMomOutcomeStatus(t, r.cfg.DBFile, id); status != diMomentumOutcomeExpired || rev != 1 {
				t.Errorf("the next pass must finish the row in one write: %s revision %d", status, rev)
			}
		}
		if r.lane.childCalls.Load() != 0 || r.lane.off.Load() {
			t.Errorf("child calls %d, lane off %v", r.lane.childCalls.Load(), r.lane.off.Load())
		}
	}

	t.Run("a panic in one row at its horizon", func(t *testing.T) {
		r, ids := atHorizon(t, nil)
		for round := range 2 {
			calls := 0
			r.lane.hook = func(stage string) {
				if stage == "calculation" {
					if calls++; calls == 1 {
						panic("injected")
					}
				}
			}
			st := r.lane.safePass(context.Background())
			if st.Deferred != 1 || st.Finalized != 1-round || r.lane.off.Load() {
				t.Fatalf("round %d: one row defers and the other one is written: %+v, lane off %v", round, st, r.lane.off.Load())
			}
		}
		if n := r.deferrals("calculation failed: panic: injected"); n != 1 {
			t.Errorf("the deferral is logged %d times, want once: %v", n, r.logs)
		}
		pending := ids[:0:0]
		for _, id := range ids {
			if r.storedRow(id) == fresh {
				pending = append(pending, id)
			}
		}
		if len(pending) != 1 {
			t.Fatalf("one row must stay unchanged, got %d", len(pending))
		}
		finishes(t, r, pending)
	})
	t.Run("a pass that is stopped or out of time", func(t *testing.T) {
		r, ids := atHorizon(t, nil)
		ctx, cancel := context.WithCancel(context.Background())
		calls := 0
		r.lane.hook = func(stage string) {
			if stage == "calculation" {
				if calls++; calls == 2 {
					cancel()
				}
			}
		}
		if st := r.lane.pass(ctx); calls != 2 || st.Deferred != 2 || len(st.Errors) != 1 || !strings.Contains(st.Errors[0], "calculation stopped: context canceled") {
			t.Errorf("a stop after the last calculation discards every result: %d calls, %+v", calls, st)
		}
		r.lane.hook, r.lane.passBudget = nil, 0
		if st := r.lane.pass(context.Background()); st.Deferred != 2 || len(st.Errors) != 1 || !strings.Contains(st.Errors[0], "calculation stopped: context deadline exceeded") {
			t.Errorf("an empty budget defers the pass: %+v", st)
		}
		unchanged(t, r, ids, "a stopped pass")
		r.lane.passBudget = diMomentumOutcomePassBudget
		finishes(t, r, ids)
	})
	t.Run("a result that is not finite defers its own row", func(t *testing.T) {
		r, ids := atHorizon(t, func(d *diMomentumOutcomeDraft) { d.ClosePx, d.ATR = 1600, 1e-310 })
		if st := r.lane.pass(context.Background()); st.Deferred != 1 || st.Finalized != 1 {
			t.Errorf("only the other row is written: %+v", st)
		}
		r.lane.pass(context.Background())
		if n := r.deferrals("invalid outcome result: running excursion is not finite"); n != 1 {
			t.Errorf("the deferral is logged %d times, want once: %v", n, r.logs)
		}
		unchanged(t, r, ids[1:], "an invalid result")
	})
	t.Run("a child failure at the horizon", func(t *testing.T) {
		r, ids := atHorizon(t, nil)
		r.lane.engine = func() diMomentumEngineSelection { return diMomentumEngineSelection{} }
		r.lane.hook = func(stage string) {
			if stage == "calculation" {
				t.Error("the Python engine calculated in Go")
			}
		}
		r.lane.childRun = func(context.Context, []byte) ([]byte, error) { return nil, errors.New("injected child failure") }
		if st := r.lane.pass(context.Background()); st.Deferred != 2 || len(st.Errors) != 1 {
			t.Errorf("the pass defers: %+v", st)
		}
		r.lane.childRun = func(context.Context, []byte) ([]byte, error) {
			return []byte(`{"version":1,"calc_version":"di_momentum.v1","outcome_results":[]}`), nil
		}
		for range 2 {
			r.lane.pass(context.Background())
		}
		if n := r.deferrals("the advisory child returned no outcome result"); n != 2 {
			t.Errorf("each row logs its deferral once, got %d: %v", n, r.logs)
		}
		unchanged(t, r, ids, "a child failure")
		r.lane.childCalls.Store(0)
		r.lane.engine = goEngine
		finishes(t, r, ids)
	})
	t.Run("a disable during the calculation", func(t *testing.T) {
		r, ids := atHorizon(t, nil)
		off := *r.cfg
		off.Strategies = append([]StrategyConfig(nil), r.cfg.Strategies...)
		off.Strategies[0].DIMomentumAlert = nil
		r.lane.hook = func(stage string) {
			if stage == "calculation" {
				r.lane.gate.rebuild(&off)
			}
		}
		if st := r.lane.pass(context.Background()); st.Fenced != 2 || st.Finalized != 0 {
			t.Errorf("a disable fences the writes: %+v", st)
		}
		unchanged(t, r, ids, "a fenced write")
		r.lane.gate.rebuild(r.cfg)
		finishes(t, r, ids)
	})
	t.Run("input limits", func(t *testing.T) {
		r, _ := atHorizon(t, nil)
		r.lane.hook = func(stage string) { t.Error("an input above a limit was calculated") }
		jobs := make([]diMomentumOutcomeEnvelopeJob, diMomentumEngineMaxJobs+1)
		_, _, err := r.lane.calculate(context.Background(), goEngine(), jobs, nil, time.Now().Add(time.Minute))
		if err == nil || !strings.Contains(err.Error(), "input has 257 outcome jobs, above 256") {
			t.Errorf("257 jobs: %v", err)
		}
		frames := map[string]diMomentumEnvelopeFrame{"f": {Rows: make([][6]float64, diMomentumEngineMaxBytes/13)}}
		_, _, err = r.lane.calculate(context.Background(), goEngine(), jobs[:1], frames, time.Now().Add(time.Minute))
		if err == nil || !strings.Contains(err.Error(), "input is larger than the limit") {
			t.Errorf("a large envelope: %v", err)
		}
	})
}

func TestDIMomentumOutcomeEvidenceBoundRotationAndModeChange(t *testing.T) {
	t.Run("64 finalized series free their slots for a 65th", func(t *testing.T) {
		r := newDIMomOutcomeBoundRig(t)
		first := diMomOutcomeSeriesKeys("A", diMomentumEvidenceMaxKeys)
		for _, sk := range first {
			r.reserve(sk)
		}
		r.at(r.horizonEnd())
		pub := diMomentumPublication{Snapshot: diMomOutcomeEvidenceSnap(r.horizonEnd(), diMomOutcomeFeedKeys(first), r.bar, 12, 0)}
		for i := 0; i < 6; i++ {
			r.lane.pass(context.Background())
			r.evd.observe(pub)
		}
		for id := range r.events {
			if status, reason := r.row(id); status != diMomentumOutcomeExpired {
				t.Fatalf("the first 64 series must resolve from their bars: %s %q", status, reason)
			}
		}
		r.lane.pass(context.Background())
		if n := len(r.evd.series); n != 0 || r.evd.slots != 0 {
			t.Fatalf("finalized series must leave the cache, %d entries and %d slots remain", n, r.evd.slots)
		}
		next := diMomentumSeriesKey{feedKeyFor("B000", "5m"), diMomentumSourceEmbedded}
		id := r.reserve(next)
		pub65 := diMomentumPublication{Snapshot: diMomOutcomeEvidenceSnap(r.horizonEnd(), []marketFeedKey{next.Key}, r.bar, 12, 0)}
		for i := 0; i < 3; i++ {
			r.lane.pass(context.Background())
			r.evd.observe(pub65)
		}
		if status, reason := r.row(id); status != diMomentumOutcomeExpired {
			t.Fatalf("a 65th series after 64 finalized ones must resolve from its bars: %s %q", status, reason)
		}
	})

	t.Run("70 pending series are each inspected within two publications and all finalize", func(t *testing.T) {
		r := newDIMomOutcomeBoundRig(t)
		all := diMomOutcomeSeriesKeys("C", 70)
		for _, sk := range all {
			r.reserve(sk)
		}
		r.at(r.horizonEnd())
		pub := diMomentumPublication{Snapshot: diMomOutcomeEvidenceSnap(r.horizonEnd(), diMomOutcomeFeedKeys(all), r.bar, 12, 0)}
		r.lane.pass(context.Background())
		inspected := func() int {
			n := 0
			for _, sk := range all {
				if r.evd.view(sk, 0, 0, r.horizonEnd(), 0).InspectedCutoffMs >= r.horizonEnd() {
					n++
				}
			}
			return n
		}
		r.evd.observe(pub)
		if n := inspected(); n != diMomentumEvidenceMaxKeys {
			t.Fatalf("one publication inspects %d series, want %d", n, diMomentumEvidenceMaxKeys)
		}
		r.evd.observe(pub)
		if n := inspected(); n != len(all) {
			t.Fatalf("two publications must inspect every one of the 70 series, got %d", n)
		}
		const bound = 8
		for i := 0; i < bound; i++ {
			r.lane.pass(context.Background())
			r.evd.observe(pub)
		}
		counts := map[string]int{}
		for id := range r.events {
			status, reason := r.row(id)
			counts[status]++
			if status == diMomentumOutcomePending {
				t.Fatalf("a row is still pending %d passes after its horizon end", bound)
			}
			if status == diMomentumOutcomeIncomplete && reason == "" {
				t.Fatal("an incomplete row must carry a reason")
			}
		}
		if counts[diMomentumOutcomeExpired] < diMomentumEvidenceMaxKeys {
			t.Fatalf("at least the 64 series with a cache slot resolve from their bars, got %v", counts)
		}
		t.Logf("70 series: %v", counts)
	})

	t.Run("a row from the other feed mode ends incomplete at its horizon and a full failover records nothing", func(t *testing.T) {
		r := newDIMomOutcomeBoundRig(t)
		eth := feedKeyFor("ETH", "5m")
		sharedRow := r.reserve(diMomentumSeriesKey{eth, diMomentumSourceSharedPrimary})
		embeddedRow := r.reserve(diMomentumSeriesKey{feedKeyFor("SOL", "5m"), diMomentumSourceEmbedded})
		keys := []marketFeedKey{eth, feedKeyFor("SOL", "5m")}

		early := r.horizonEnd() - 300000
		r.at(early)
		r.lane.pass(context.Background())
		r.evd.observe(diMomentumPublication{Snapshot: diMomOutcomeEvidenceSnap(early, keys, r.bar, 12, 0)})
		r.lane.pass(context.Background())
		if status, _ := r.row(sharedRow); status != diMomentumOutcomePending {
			t.Fatalf("before its horizon end the row stays pending, got %s", status)
		}

		r.at(r.horizonEnd())
		embeddedPub := diMomentumPublication{Snapshot: diMomOutcomeEvidenceSnap(r.horizonEnd(), keys, r.bar, 12, 0)}
		r.evd.observe(embeddedPub)
		r.lane.pass(context.Background())
		status, reason := r.row(sharedRow)
		if status != diMomentumOutcomeIncomplete || !strings.Contains(reason, "shared primary feed and an embedded feed publication can never serve it") {
			t.Fatalf("a shared_primary row after a restart in embedded mode must end incomplete with a reason: %s %q", status, reason)
		}
		if status, _ := r.row(embeddedRow); status != diMomentumOutcomeExpired {
			t.Fatalf("the embedded row resolves from its bars: %s", status)
		}

		fr := newDIMomOutcomeBoundRig(t)
		btc := feedKeyFor("BTC", "5m")
		failoverRow := fr.reserve(diMomentumSeriesKey{btc, diMomentumSourceSharedPrimary})
		fr.at(fr.horizonEnd())
		failover := diMomentumPublication{Snapshot: diMomOutcomeEvidenceSnap(fr.horizonEnd(), []marketFeedKey{btc}, fr.bar, 12, 0), Shared: true, SharedStatus: feedFetchSealed,
			SharedEndpoint: "backup", SharedPrimary: "primary"}
		for i := 0; i < 3; i++ {
			fr.lane.pass(context.Background())
			fr.evd.observe(failover)
		}
		fr.lane.pass(context.Background())
		if status, _ := fr.row(failoverRow); status != diMomentumOutcomePending {
			t.Fatalf("a full failover must record no inspection, so the row stays pending: %s", status)
		}
		fr.evd.observe(diMomentumPublication{Snapshot: failover.Snapshot, Shared: true, SharedStatus: feedFetchSealed, SharedEndpoint: "primary", SharedPrimary: "primary"})
		fr.lane.pass(context.Background())
		if status, _ := fr.row(failoverRow); status != diMomentumOutcomeExpired {
			t.Fatalf("a later primary seal resolves the row: %s", status)
		}

		other := newDIMomOutcomeBoundRig(t)
		embeddedInShared := other.reserve(diMomentumSeriesKey{eth, diMomentumSourceEmbedded})
		other.at(other.horizonEnd())
		other.lane.pass(context.Background())
		other.evd.observe(diMomentumPublication{Snapshot: diMomOutcomeEvidenceSnap(other.horizonEnd(), []marketFeedKey{eth}, other.bar, 12, 0), Shared: true,
			SharedStatus: feedFetchSealed, SharedEndpoint: "primary", SharedPrimary: "primary"})
		other.lane.pass(context.Background())
		if status, reason := other.row(embeddedInShared); status != diMomentumOutcomeIncomplete || !strings.Contains(reason, "embedded feed and a shared feed publication can never serve it") {
			t.Fatalf("an embedded row after a restart in shared mode must end incomplete with a reason: %s %q", status, reason)
		}
	})

	t.Run("a missing next bar starts no child until the horizon ends the row", func(t *testing.T) {
		r := newDIMomOutcomeBoundRig(t)
		eth := feedKeyFor("ETH", "5m")
		id := r.reserve(diMomentumSeriesKey{eth, diMomentumSourceEmbedded})
		gap := r.bar + 300000
		for k := int64(3); k <= 12; k++ {
			cut := r.bar + (k+1)*300000
			r.at(cut)
			r.lane.pass(context.Background())
			r.evd.observe(diMomentumPublication{Snapshot: diMomOutcomeEvidenceSnap(cut, []marketFeedKey{eth}, r.bar, 12, gap)})
		}
		r.lane.pass(context.Background())
		if r.child.calls != 0 {
			t.Fatalf("a row whose next bar is missing must not start the child, got %d calls", r.child.calls)
		}
		status, reason := r.row(id)
		if status != diMomentumOutcomeIncomplete || !strings.Contains(reason, fmt.Sprintf("no verified closed bar opening at %d", gap)) {
			t.Fatalf("the row must end incomplete at its horizon naming the missing bar: %s %q", status, reason)
		}
		held := false
		for _, l := range r.logs {
			if strings.Contains(l, fmt.Sprintf("no verified closed bar opening at %d", gap)) {
				held = true
			}
		}
		if !held {
			t.Fatal("the hold must be logged")
		}
	})
}

func TestDIMomentumOutcomeAbsentSeriesEndsAfterGrace(t *testing.T) {
	eth, sol := feedKeyFor("ETH", "5m"), feedKeyFor("SOL", "5m")
	const absentReason = "no publication carried the series after the horizon"
	sharedPubGen := func(snap *marketSnapshot, endpoint string, gen uint64) diMomentumPublication {
		return diMomentumPublication{Snapshot: snap, Shared: true, SharedStatus: feedFetchSealed, SharedEndpoint: endpoint, SharedPrimary: "primary", SharedGen: gen}
	}
	sharedPub := func(snap *marketSnapshot, endpoint string) diMomentumPublication {
		return sharedPubGen(snap, endpoint, 1)
	}
	embeddedPub := func(r *diMomOutcomeBoundRig, keys []marketFeedKey, snapGen, ownerGen uint64) func(cut int64) diMomentumPublication {
		return func(cut int64) diMomentumPublication {
			snap := diMomOutcomeEvidenceSnap(cut, keys, r.bar, 12, 0)
			snap.ConfigGeneration = snapGen
			return diMomentumPublication{Snapshot: snap, Owner: &marketFeedOwner{gen: ownerGen}}
		}
	}
	publish := func(r *diMomOutcomeBoundRig, n int, pub func(cut int64) diMomentumPublication, cut int64) {
		for i := 0; i < n; i++ {
			r.evd.observe(pub(cut + int64(i)*300000))
		}
		r.lane.pass(context.Background())
	}

	t.Run("embedded owner at a published generation without the key ends the row after the bound", func(t *testing.T) {
		r := newDIMomOutcomeBoundRig(t)
		id := r.reserve(diMomentumSeriesKey{eth, diMomentumSourceEmbedded})
		grace := diMomentumOutcomeAbsentGraceMs(300000)
		untracked := embeddedPub(r, []marketFeedKey{sol}, 1, 1)
		r.lane.pass(context.Background())
		r.at(r.horizonEnd() + 1)
		publish(r, 6, untracked, r.horizonEnd())
		if status, _ := r.row(id); status != diMomentumOutcomePending {
			t.Fatalf("before the grace period ends the row stays pending, got %s", status)
		}
		if got := r.evd.view(diMomentumSeriesKey{eth, diMomentumSourceEmbedded}, 0, 0, r.horizonEnd(), 0); got.Absent != 6 || got.InspectedCutoffMs != 0 {
			t.Fatalf("an untracked key must count as absent and record no inspection: %+v", got)
		}
		r.at(r.horizonEnd() + grace)
		r.evd = newDIMomentumOutcomeEvidence(func(string, ...any) {})
		r.lane.ev = r.evd
		r.lane.pass(context.Background())
		publish(r, diMomentumOutcomeAbsentPublications-1, untracked, r.horizonEnd()+grace)
		if status, _ := r.row(id); status != diMomentumOutcomePending {
			t.Fatalf("after a restart the row needs %d absent publications in this process, got %s", diMomentumOutcomeAbsentPublications, status)
		}
		publish(r, 1, untracked, r.horizonEnd()+grace+300000)
		if status, reason := r.row(id); status != diMomentumOutcomeIncomplete || !strings.Contains(reason, absentReason) {
			t.Fatalf("the row must end incomplete within the bound: %s %q", status, reason)
		}
	})

	t.Run("an embedded owner before its first generation never counts as omitting the key", func(t *testing.T) {
		r := newDIMomOutcomeBoundRig(t)
		sk := diMomentumSeriesKey{eth, diMomentumSourceEmbedded}
		id := r.reserve(sk)
		grace := diMomentumOutcomeAbsentGraceMs(300000)
		r.lane.pass(context.Background())
		r.at(r.horizonEnd() + grace)
		publish(r, 5, embeddedPub(r, nil, 0, 0), r.horizonEnd()+grace)
		if status, _ := r.row(id); status != diMomentumOutcomePending {
			t.Fatalf("an unpublished owner generation must not end the row, got %s", status)
		}
		if got := r.evd.view(sk, 0, 0, r.horizonEnd(), 0); got.Absent != 0 {
			t.Fatalf("an unpublished owner generation must not count as an omission: %+v", got)
		}
		publish(r, 1, embeddedPub(r, []marketFeedKey{eth}, 1, 1), r.horizonEnd())
		r.lane.pass(context.Background())
		if status, reason := r.row(id); status != diMomentumOutcomeExpired {
			t.Fatalf("once the generation publishes the key the row resolves from its bars: %s %q", status, reason)
		}
	})

	t.Run("a snapshot of a superseded generation never counts as omitting the key", func(t *testing.T) {
		r := newDIMomOutcomeBoundRig(t)
		sk := diMomentumSeriesKey{eth, diMomentumSourceEmbedded}
		id := r.reserve(sk)
		grace := diMomentumOutcomeAbsentGraceMs(300000)
		r.lane.pass(context.Background())
		r.at(r.horizonEnd() + grace)
		publish(r, 5, embeddedPub(r, []marketFeedKey{sol}, 1, 2), r.horizonEnd()+grace)
		if status, _ := r.row(id); status != diMomentumOutcomePending {
			t.Fatalf("a generation_changed answer must not end the row, got %s", status)
		}
		if got := r.evd.view(sk, 0, 0, r.horizonEnd(), 0); got.Absent != 0 {
			t.Fatalf("a generation_changed answer must not count as an omission: %+v", got)
		}
	})

	t.Run("shared primary snapshots omit the key until past the bound", func(t *testing.T) {
		r := newDIMomOutcomeBoundRig(t)
		id := r.reserve(diMomentumSeriesKey{eth, diMomentumSourceSharedPrimary})
		grace := diMomentumOutcomeAbsentGraceMs(300000)
		r.lane.pass(context.Background())
		r.at(r.horizonEnd() + grace)
		publish(r, 5, func(cut int64) diMomentumPublication {
			return sharedPub(diMomOutcomeEvidenceSnap(cut, []marketFeedKey{sol}, r.bar, 12, 0), "backup")
		}, r.horizonEnd()+grace)
		if status, _ := r.row(id); status != diMomentumOutcomePending {
			t.Fatalf("a full failover never counts as an omission, got %s", status)
		}
		publish(r, diMomentumOutcomeAbsentPublications, func(cut int64) diMomentumPublication {
			return sharedPub(diMomOutcomeEvidenceSnap(cut, []marketFeedKey{sol}, r.bar, 12, 0), "primary")
		}, r.horizonEnd()+grace)
		if status, reason := r.row(id); status != diMomentumOutcomeIncomplete || !strings.Contains(reason, absentReason) {
			t.Fatalf("the row must end incomplete within the bound: %s %q", status, reason)
		}
	})

	t.Run("a shared feed server before its first generation never counts as omitting the key", func(t *testing.T) {
		r := newDIMomOutcomeBoundRig(t)
		sk := diMomentumSeriesKey{eth, diMomentumSourceSharedPrimary}
		id := r.reserve(sk)
		grace := diMomentumOutcomeAbsentGraceMs(300000)
		r.lane.pass(context.Background())
		r.at(r.horizonEnd() + grace)
		publish(r, 5, func(cut int64) diMomentumPublication {
			return sharedPubGen(diMomOutcomeEvidenceSnap(cut, nil, r.bar, 12, 0), "primary", 0)
		}, r.horizonEnd()+grace)
		if status, _ := r.row(id); status != diMomentumOutcomePending {
			t.Fatalf("a generation-0 seal must not end the row, got %s", status)
		}
		if got := r.evd.view(sk, 0, 0, r.horizonEnd(), 0); got.Absent != 0 {
			t.Fatalf("a generation-0 seal must not count as an omission: %+v", got)
		}
		publish(r, 1, func(cut int64) diMomentumPublication {
			return sharedPub(diMomOutcomeEvidenceSnap(cut, []marketFeedKey{eth}, r.bar, 12, 0), "primary")
		}, r.horizonEnd())
		r.lane.pass(context.Background())
		if status, reason := r.row(id); status != diMomentumOutcomeExpired {
			t.Fatalf("once the server publishes a generation with the key the row resolves from its bars: %s %q", status, reason)
		}
	})

	t.Run("shared key present only on due cycles resolves from its bars", func(t *testing.T) {
		r := newDIMomOutcomeBoundRig(t)
		id := r.reserve(diMomentumSeriesKey{eth, diMomentumSourceSharedPrimary})
		r.lane.pass(context.Background())
		r.at(r.horizonEnd() + 60_000)
		publish(r, 2*diMomentumOutcomeAbsentPublications, func(cut int64) diMomentumPublication {
			return sharedPub(diMomOutcomeEvidenceSnap(cut, []marketFeedKey{sol}, r.bar, 12, 0), "primary")
		}, r.horizonEnd())
		if status, _ := r.row(id); status != diMomentumOutcomePending {
			t.Fatalf("non-due publications after the horizon must not end the row, got %s", status)
		}
		r.evd.observe(sharedPub(diMomOutcomeEvidenceSnap(r.horizonEnd(), []marketFeedKey{eth, sol}, r.bar, 12, 0), "primary"))
		for i := 0; i < 2; i++ {
			r.lane.pass(context.Background())
		}
		if status, reason := r.row(id); status != diMomentumOutcomeExpired {
			t.Fatalf("the due publication that carries the last bar must resolve the row from its bars: %s %q", status, reason)
		}
	})
}
