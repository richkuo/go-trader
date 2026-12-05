package main

import (
	"context"
	"encoding/json"
	"errors"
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
