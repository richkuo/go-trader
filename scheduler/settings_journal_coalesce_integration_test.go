package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

var sjGrowthTables = []string{"settings_journal_boundaries", "settings_journal_control_spans", "settings_journal_engine_spans"}

func sjCloseAndFinish(h *sjHarness) {
	h.j.close()
	<-h.j.stopped
}

func sjRequireValidEvidence(t *testing.T, h *sjHarness, cfgPath string, ids ...string) {
	t.Helper()
	for _, id := range ids {
		inProcess, _ := engExports(t, h, cfgPath, id)
		if inProcess.Status != ledgerStatusAvailable || inProcess.RowDigests != ledgerJournalRowDigestsOK {
			t.Fatalf("%s: engine evidence must verify, got %+v", id, inProcess)
		}
		for _, c := range inProcess.Chains {
			if !c.Valid {
				t.Fatalf("%s: an engine chain is invalid: %s", id, *c.InvalidReason)
			}
		}
		out := filepath.Join(t.TempDir(), "doc.json")
		if _, err := exportLedgerInProcess(t.Context(), lvRequest(h, id, out)); err != nil {
			t.Fatal(err)
		}
		doc := lvReadDoc(t, out)
		if doc.AdoptedEvidence.Status != ledgerStatusAvailable || doc.AdoptedEvidence.RowDigests != ledgerJournalRowDigestsOK {
			t.Fatalf("%s: adopted evidence must verify, got %s", id, doc.AdoptedEvidence.Status)
		}
		for _, s := range doc.AdoptedEvidence.Segments {
			if !s.Valid {
				t.Fatalf("%s: segment %s/%d is invalid: %s", id, s.RunID, s.SegmentStartSeq, *s.InvalidReason)
			}
		}
	}
}

func TestSettingsJournalCoalescesUnchangedCycles(t *testing.T) {
	sjSetSource(t, sjTestCommit)
	clk := lvUseClock(t, "2026-01-04T00:00:00Z")
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	sjWriteConfig(t, cfgPath, dir, map[string]interface{}{
		"paper_sources": []map[string]interface{}{{"id": "alt", "db_file": filepath.Join(dir, "alt.db")}},
	}, sjStrategy("hl-ev", 1000, nil), sjStrategy("hl-latched", 1000, map[string]interface{}{"paper_source": "alt"}),
		map[string]interface{}{"id": "hl-man", "type": "manual", "platform": "hyperliquid", "symbol": "BTC", "timeframe": "1h", "capital": 1000, "leverage": 1.0, "args": []interface{}{"hold", "BTC", "1h", "--mode=paper"}, "max_drawdown_pct": 50.0})
	h := sjStart(t, dir, cfgPath)
	stopped := false
	defer func() {
		if !stopped {
			h.stop()
		}
	}()
	h.observe = true
	var latched StrategyConfig
	for _, sc := range h.cfg.Strategies {
		if sc.ID == "hl-latched" {
			latched = sc
		}
	}
	prs := h.state.partitionRisk(partitionFor(latched))
	prs.KillSwitchActive = true
	prs.KillSwitchAt = settingsJournalNow()

	start := settingsJournalNow()
	const minutes = 200
	for i := 0; i < minutes; i++ {
		clk.ns.Store(start.Add(time.Duration(i) * time.Minute).UnixNano())
		for part, err := range h.runCycle() {
			if err != nil {
				t.Fatalf("save %s: %v", partitionLabel(part), err)
			}
		}
	}
	primary, alt := filepath.Join(dir, "state.db"), filepath.Join(dir, "alt.db")
	for id, path := range map[string]string{"hl-ev": primary, "hl-man": primary, "hl-latched": alt} {
		for _, table := range sjGrowthTables {
			if n := sjCount(t, path, table, id); n != 4 {
				t.Fatalf("%s: %d unchanged one-minute cycles must write the segment start and one row per hour to %s, got %d", id, minutes, table, n)
			}
		}
		view := h.j.strategyView(id)
		if view.PendingTail == nil || view.PendingTail.Boundaries != 19 || view.PendingTail.CoveredFrom != view.LastSealed.BoundaryAt {
			t.Fatalf("%s: the unwritten minutes must show as a pending tail after the last seal, got %+v seal %+v", id, view.PendingTail, view.LastSealed)
		}
		if err := h.j.VerifySealedBoundary(id, *view.LastSealed); err != nil {
			t.Fatalf("%s: the published seal must name a written row: %v", id, err)
		}
	}
	spans := ctlSpans(t, primary, "hl-ev")
	for i, s := range spans[1:] {
		ctlRequireClean(t, "merged span", s)
		if s.Passes != 60 || s.SpanSeq != spans[i].SpanSeq+1 || s.CoveredFrom != spans[i].CoveredTo || s.PrevDigest != spans[i].Boundary {
			t.Fatalf("a merged span must cover 60 passes and chain with no hole, got %+v after %+v", s, spans[i])
		}
	}
	if acts := ctlLast(t, alt, "hl-latched").Controls[controlKillSwitch].Actions; len(acts) != 60 {
		t.Fatalf("a merged span must keep each action, got %d", len(acts))
	}

	last := formatTime(settingsJournalNow())
	sjRequireValidEvidence(t, h, cfgPath, "hl-ev", "hl-latched", "hl-man")
	view := h.j.strategyView("hl-ev")
	if view.PendingTail != nil || view.LastSealed.BoundaryAt != last {
		t.Fatalf("an in-process export must first write the pending boundary, got tail %+v seal %+v", view.PendingTail, view.LastSealed)
	}

	clk.ns.Store(start.Add(minutes * time.Minute).UnixNano())
	h.runCycle()
	held := h.j.strategyView("hl-ev")
	if held.PendingTail == nil {
		t.Fatal("the next unchanged cycle must be held again")
	}
	stopped = true
	h.stop()
	if got := ctlLast(t, primary, "hl-ev"); got.CoveredTo != held.PendingTail.CoveredTo {
		t.Fatalf("a clean stop must write the held boundary, got %s want %s", got.CoveredTo, held.PendingTail.CoveredTo)
	}
	if got := sjGapReasons(t, primary, "hl-ev"); got[len(got)-1] != settingsJournalCauseShutdown {
		t.Fatalf("a clean stop must record its gap after the held boundary, got %v", got)
	}
}

type sjTimeline struct {
	Gaps    []string
	Actions []string
	Engines []string
	Covered map[string]time.Duration
	Cash    []string
	Last    string
}

func sjReadTimeline(t *testing.T, path, id string) sjTimeline {
	t.Helper()
	out := sjTimeline{Covered: map[string]time.Duration{}}
	list := func(q string) []string {
		db := sjOpenJournal(t, path)
		rows, err := db.Query(q, id)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var got []string
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatal(err)
			}
			got = append(got, s)
		}
		return got
	}
	const owned = ` x JOIN settings_journal_owners o ON o.owner_key = x.owner_key WHERE o.storage_strategy_id = ? ORDER BY x.id`
	out.Gaps = list(`SELECT x.reason || ' ' || x.at FROM settings_journal_gaps` + owned)
	out.Cash = list(`SELECT x.reason || ' ' || x.at || ' ' || x.proven FROM settings_journal_cash_events` + owned)
	for _, raw := range list(`SELECT x.changes FROM settings_journal_engine_spans` + owned) {
		var cs []engineChange
		if err := json.Unmarshal([]byte(raw), &cs); err != nil {
			t.Fatal(err)
		}
		for _, c := range cs {
			out.Engines = append(out.Engines, c.At+" "+c.Engine)
		}
	}
	for _, s := range ctlSpans(t, path, id) {
		from, err := time.Parse(time.RFC3339Nano, s.CoveredFrom)
		if err != nil {
			t.Fatal(err)
		}
		to, err := time.Parse(time.RFC3339Nano, s.CoveredTo)
		if err != nil {
			t.Fatal(err)
		}
		out.Covered[strings.Join(s.Breaks, ",")] += to.Sub(from)
		for _, name := range settingsJournalControls {
			for _, a := range s.Controls[name].Actions {
				out.Actions = append(out.Actions, fmt.Sprintf("%s %s..%s %s", name, a.From, a.To, a.Detail))
			}
		}
		out.Last = s.CoveredTo
	}
	slices.Sort(out.Actions)
	return out
}

func TestSettingsJournalCoalescingKeepsEveryEvent(t *testing.T) {
	sjSetSource(t, sjTestCommit)
	run := func(t *testing.T, interval time.Duration, appendFault bool) (sjTimeline, map[string]int) {
		sjCoalesce(t, interval)
		clk := lvUseClock(t, "2026-01-04T00:00:00Z")
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "config.json")
		write := func(capital float64, ids ...string) {
			var scs []map[string]interface{}
			for _, id := range ids {
				scs = append(scs, sjStrategy(id, capital, nil))
			}
			sjWriteConfig(t, cfgPath, dir, nil, scs...)
		}
		write(1000, "hl-ev", "hl-keep")
		h := sjStart(t, dir, cfgPath)
		defer h.stop()
		h.observe = true
		at := settingsJournalNow()
		cycles := func(n int) {
			for i := 0; i < n; i++ {
				at = at.Add(time.Minute)
				clk.ns.Store(at.UnixNano())
				h.runCycle()
			}
		}
		id := "hl-ev"
		prs := h.state.partitionRisk(partitionFor(h.cfg.Strategies[0]))
		cycles(5)
		prs.KillSwitchActive = true
		prs.KillSwitchAt = settingsJournalNow()
		cycles(2)
		prs.KillSwitchActive = false
		cycles(4)
		if err := h.reload(func(string) {}); err != nil {
			t.Fatal(err)
		}
		cycles(1)
		if err := h.reload(func(string) {}); err != nil {
			t.Fatal(err)
		}
		cycles(4)
		h.engine = strategyEngineGo
		cycles(3)
		if err := h.reload(func(string) { write(1500, "hl-ev", "hl-keep") }); err != nil {
			t.Fatal(err)
		}
		cycles(4)
		storeCommitHook = func(storageRole) error { return errors.New("injected commit failure") }
		cycles(1)
		storeCommitHook = nil
		cycles(4)
		h.j.cmu.Lock()
		h.j.nextSeqLocked(id)
		h.j.cmu.Unlock()
		cycles(4)
		h.j.controls.freeze(h.cfg.Strategies[0], settingsJournalNow(), h.j.generation)
		cycles(4)
		before := h.state.Strategies[id].Cash
		h.state.Strategies[id].Cash += 7
		h.j.noteCash(h.cfg.Strategies[0], "startup_other_adjustment", &before, before+7)
		cycles(4)
		if appendFault {
			prev := settingsJournalFault
			settingsJournalFault = func(point string, role storageRole) error {
				if point == "append_row:settings_journal_control_spans" {
					return errors.New("injected append failure")
				}
				return nil
			}
			prs.KillSwitchActive = true
			cycles(1)
			prs.KillSwitchActive = false
			settingsJournalFault = prev
			cycles(4)
		}
		h.j.retire(h.cfg.Strategies[0], "removed")
		h.settle()
		path := filepath.Join(dir, "state.db")
		sjRequireValidEvidence(t, h, cfgPath, "hl-keep")
		totals := map[string]int{}
		for _, table := range sjGrowthTables {
			totals[table] = sjCount(t, path, table, id)
		}
		if lost := h.j.strategyView(id).ControlProof.LostSpans; appendFault && interval > 0 && lost < 4 {
			t.Errorf("a failed write must report each span it held, got %d lost", lost)
		}
		return sjReadTimeline(t, path, id), totals
	}

	off, offRows := run(t, 0, false)
	on, onRows := run(t, time.Hour, false)
	if !reflect.DeepEqual(off, on) {
		t.Fatalf("coalescing must keep every gap, action, engine change, cash event and covered range:\noff %+v\non  %+v", off, on)
	}
	for _, want := range []string{settingsGapSettingsChanged, settingsGapSaveFailed, settingsGapDroppedInput, settingsGapCashChange, settingsGapOwnerRetired} {
		if !slices.ContainsFunc(on.Gaps, func(g string) bool { return strings.HasPrefix(g, want+" ") }) {
			t.Fatalf("the sequence must exercise %s, got %v", want, on.Gaps)
		}
	}
	if len(on.Actions) != 2 || len(on.Engines) != 2 {
		t.Fatalf("the sequence must record two latched cycles and two engines, got %v %v", on.Actions, on.Engines)
	}
	for _, table := range sjGrowthTables {
		if onRows[table] >= offRows[table] {
			t.Fatalf("coalescing must write fewer rows to %s, got %d against %d", table, onRows[table], offRows[table])
		}
	}

	failed, _ := run(t, time.Hour, true)
	if !slices.ContainsFunc(failed.Gaps, func(g string) bool { return strings.HasPrefix(g, settingsGapAppendFailed+" ") }) {
		t.Fatalf("a failed write of the held boundary must leave a visible gap, got %v", failed.Gaps)
	}
	if failed.Last <= on.Last {
		t.Fatalf("the journal must recover after the failed write, last %s against %s", failed.Last, on.Last)
	}
}

func TestSettingsJournalLostHeldBoundaryKeepsTheEventReason(t *testing.T) {
	sjSetSource(t, sjTestCommit)
	const id = "hl-ev"
	events := map[string]func(t *testing.T, h *sjHarness, write func(float64), cycle func()){
		settingsGapSaveFailed: func(t *testing.T, h *sjHarness, write func(float64), cycle func()) {
			storeCommitHook = func(storageRole) error { return errors.New("injected commit failure") }
			defer func() { storeCommitHook = nil }()
			cycle()
		},
		settingsGapSettingsChanged: func(t *testing.T, h *sjHarness, write func(float64), cycle func()) {
			if err := h.reload(func(string) { write(1500) }); err != nil {
				t.Fatal(err)
			}
		},
		settingsGapCashChange: func(t *testing.T, h *sjHarness, write func(float64), cycle func()) {
			before := h.state.Strategies[id].Cash
			h.state.Strategies[id].Cash += 7
			h.j.noteCash(h.cfg.Strategies[0], "startup_other_adjustment", &before, before+7)
		},
		settingsGapOwnerRetired: func(t *testing.T, h *sjHarness, write func(float64), cycle func()) {
			h.j.retire(h.cfg.Strategies[0], "removed")
		},
	}
	for reason, event := range events {
		t.Run(reason, func(t *testing.T) {
			clk := lvUseClock(t, "2026-01-04T00:00:00Z")
			dir := t.TempDir()
			cfgPath := filepath.Join(dir, "config.json")
			write := func(capital float64) {
				sjWriteConfig(t, cfgPath, dir, nil, sjStrategy(id, capital, nil), sjStrategy("hl-keep", capital, nil))
			}
			write(1000)
			h := sjStart(t, dir, cfgPath)
			defer h.stop()
			h.observe = true
			at := settingsJournalNow()
			cycle := func() {
				at = at.Add(time.Minute)
				clk.ns.Store(at.UnixNano())
				h.runCycle()
			}
			for i := 0; i < 4; i++ {
				cycle()
			}
			h.settle()
			if h.j.strategyView(id).PendingTail == nil {
				t.Fatal("the fixture must hold an unwritten boundary")
			}
			prev := settingsJournalFault
			settingsJournalFault = func(point string, role storageRole) error {
				if point == "append_row:settings_journal_boundaries" {
					return errors.New("injected append failure")
				}
				return nil
			}
			defer func() { settingsJournalFault = prev }()
			event(t, h, write, cycle)
			h.settle()
			settingsJournalFault = prev
			lost := h.j.strategyView(id).ControlProof.LostSpans
			if reason != settingsGapOwnerRetired {
				cycle()
				h.settle()
			}
			path := filepath.Join(dir, "state.db")
			var got, detail string
			var last, gaps int
			if err := sjOpenJournal(t, path).QueryRow(`SELECT g.reason, g.detail, g.last_boundary_seq, COUNT(*) OVER () FROM settings_journal_gaps g JOIN settings_journal_owners o ON o.owner_key = g.owner_key WHERE o.storage_strategy_id = ?`, id).Scan(&got, &detail, &last, &gaps); err != nil {
				t.Fatal(err)
			}
			if got != reason || gaps != 1 || last != 1 || !strings.Contains(detail, "pending boundary: ") || !strings.Contains(detail, "injected append failure") {
				t.Fatalf("the gap must keep the reason of its event and report the lost boundary, got %d gaps, %q after boundary %d: %q", gaps, got, last, detail)
			}
			if lost < 3 {
				t.Fatalf("each span of the lost boundary must be reported, got %d", lost)
			}
			if reason != settingsGapOwnerRetired {
				if seal := h.j.strategyView(id).LastSealed; seal == nil || seal.BoundaryAt != formatTime(at) {
					t.Fatalf("the next cycle must start a new segment, got %+v", seal)
				}
			}
		})
	}
}

func TestSettingsJournalCleanStopWritesEveryHeldBoundary(t *testing.T) {
	sjSetSource(t, sjTestCommit)
	clk := lvUseClock(t, "2026-01-04T00:00:00Z")
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	const owners = 100
	var scs []map[string]interface{}
	for i := 0; i < owners; i++ {
		scs = append(scs, sjStrategy(fmt.Sprintf("hl-%03d", i), 1000, nil))
	}
	sjWriteConfig(t, cfgPath, dir, nil, scs...)
	h := sjStart(t, dir, cfgPath)
	h.observe = true
	for _, at := range []string{"2026-01-04T00:01:00Z", "2026-01-04T00:02:00Z", "2026-01-04T00:03:00Z"} {
		lvCycle(h, clk, at)
	}
	h.stop()
	db := sjOpenJournal(t, filepath.Join(dir, "state.db"))
	var sealed, gaps int
	if err := db.QueryRow(`SELECT COUNT(*) FROM settings_journal_boundaries WHERE boundary_at = '2026-01-04T00:03:00Z' AND boundary_seq = 2`).Scan(&sealed); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM settings_journal_gaps WHERE reason = 'shutdown' AND last_boundary_seq = 2`).Scan(&gaps); err != nil {
		t.Fatal(err)
	}
	if sealed != owners || gaps != owners {
		t.Fatalf("a clean stop must write %d held boundaries and their shutdown gaps, got %d and %d", owners, sealed, gaps)
	}
	again := sjStart(t, dir, cfgPath)
	defer again.stop()
	for _, sc := range again.cfg.Strategies {
		if g := again.j.strategyView(sc.ID).LastGap; g == nil || g.Cause != settingsJournalCauseShutdown {
			t.Fatalf("%s: the next start must report the clean stop, got %+v", sc.ID, g)
		}
	}
}

func TestSettingsJournalExportSurvivesAFullQueue(t *testing.T) {
	clkAt := "2026-01-04T00:00:00Z"
	clk := lvUseClock(t, clkAt)
	h, _ := lvStart(t, sjStrategy("hl-ev", 1000, nil))
	h.observe = true
	for _, at := range []string{"2026-01-04T00:01:00Z", "2026-01-04T00:02:00Z"} {
		lvCycle(h, clk, at)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	prev := settingsJournalFault
	first := true
	settingsJournalFault = func(point string, role storageRole) error {
		if point == "append" && first {
			first = false
			close(entered)
			<-release
		}
		return nil
	}
	defer func() { settingsJournalFault = prev }()
	h.j.queue <- settingsJournalInput{kind: settingsInputSync, sync: "hl-ev", done: make(chan struct{})}
	<-entered
	for len(h.j.queue) < cap(h.j.queue) {
		h.j.queue <- settingsJournalInput{kind: settingsInputSync, sync: "none", done: make(chan struct{})}
	}
	out := filepath.Join(t.TempDir(), "full.json")
	if _, err := exportLedgerInProcess(t.Context(), lvRequest(h, "hl-ev", out)); err != nil {
		t.Fatalf("an export must succeed while the queue is full: %v", err)
	}
	segs := lvReadDoc(t, out).AdoptedEvidence.Segments
	if len(segs) != 1 || segs[0].Last["boundary_at"] != "2026-01-04T00:01:00Z" {
		t.Fatalf("the export must carry the older written coverage, got %+v", segs)
	}
	close(release)
	h.settle()
}
