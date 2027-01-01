//go:build pyintegration

package main

import (
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

func diMomOutcomeStudyBars(t *testing.T, root string) []feedBar {
	t.Helper()
	fh, err := os.Open(filepath.Join(root, "backtest", "testdata", "di_momentum_reach", "hl_eth_5m.csv.gz"))
	if err != nil {
		t.Fatal(err)
	}
	defer fh.Close()
	gz, err := gzip.NewReader(fh)
	if err != nil {
		t.Fatal(err)
	}
	recs, err := csv.NewReader(gz).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	var out []feedBar
	for _, r := range recs[1:] {
		v := make([]float64, 0, 7)
		for _, c := range r {
			f, err := strconv.ParseFloat(c, 64)
			if err != nil {
				t.Fatal(err)
			}
			v = append(v, f)
		}
		out = append(out, feedBar{OpenMs: int64(v[0]), CloseMs: int64(v[1]), HasClose: true, Open: v[2], High: v[3], Low: v[4], Close: v[5], Volume: v[6]})
	}
	return out
}

type diMomOutcomeRow struct {
	eventID, status, direction, stopResult string
	anchorOpen                             int64
	closePx, atr                           float64
	stopATR, move                          sql.NullFloat64
	bars, revision                         int64
	histN                                  sql.NullInt64
}

func diMomOutcomeRows(t *testing.T, path string) []diMomOutcomeRow {
	t.Helper()
	if diMomentumCount(t, diMomentumRawFile(t, path), `SELECT COUNT(*) FROM sqlite_master WHERE name = 'di_momentum_outcomes'`) == 0 {
		return nil
	}
	rows, err := diMomentumRawFile(t, path).Query(`SELECT event_id, status, direction, stop_result, anchor_open_ms, anchor_close, atr, stop_distance_atr, move_atr,
 CASE WHEN status = 'pending' THEN bars_done ELSE terminal_bars END, revision, hist_reach_n FROM di_momentum_outcomes ORDER BY event_id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []diMomOutcomeRow
	for rows.Next() {
		var r diMomOutcomeRow
		if err := rows.Scan(&r.eventID, &r.status, &r.direction, &r.stopResult, &r.anchorOpen, &r.closePx, &r.atr, &r.stopATR, &r.move, &r.bars, &r.revision, &r.histN); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

func TestDIMomentumOutcomeResolveRestartAndOfflineParity(t *testing.T) {
	t.Run("both engines give the same outcome values", diMomOutcomeEnginesAgree)
	study := diMomReachRunStudy(t)
	strategies := []StrategyConfig{
		diMomStrategy("hl-long", "live", "", diMomReachProfile),
		diMomStrategy("hl-short", "paper", "", diMomReachProfile),
	}
	r := newDIMomReachRig(t, strategies, study, nil)
	root, _ := os.Getwd()
	bars := diMomOutcomeStudyBars(t, root)
	r.bars = bars
	r.h.fx.bars = map[string][]feedBar{"5m": bars}
	policy := DIMomentumOutcomeConfig{HorizonBars: 12, PullbackATR: 1, RetentionDays: 30}
	r.h.worker.deps.Outcome = &policy
	r.h.cfg.DIMomentumOutcome = &policy

	child := diMomComparedChild(t)
	newLane := func(st *StateStore) *diMomentumOutcomeLane {
		ev := newDIMomentumOutcomeEvidence(func(string, ...any) {})
		l := newDIMomentumOutcomeLane(newDIMomentumStore(st), ev, newDIMomentumOutcomeGate(r.h.cfg), policy, func(f string, a ...any) { r.h.worker.deps.Logf(f, a...) })
		l.now = func() time.Time { return r.h.now }
		l.childRun = child
		return l
	}
	lane := newLane(r.h.store)
	var dropOpen int64
	dropEvent := ""
	withDrop := func(evidence *marketSnapshot) *marketSnapshot {
		if dropOpen == 0 {
			return evidence
		}
		k := evidence.keys[feedKeyFor("ETH", "5m")]
		cp := *k
		cp.Bars = nil
		for _, b := range k.Bars {
			if b.OpenMs != dropOpen {
				cp.Bars = append(cp.Bars, b)
			}
		}
		evidence.keys[feedKeyFor("ETH", "5m")] = &cp
		return evidence
	}
	cycle := func(i int, mutate func(*marketSnapshot)) {
		cut := diMomCutoff(bars, i)
		r.setStops(i)
		r.h.now = time.UnixMilli(cut + 1000).UTC()
		evaluated := map[string]bool{"hl-long": true, "hl-short": true}
		r.h.mu.Lock()
		items := captureDIMomentumItems(r.h.cfg, r.h.state, evaluated, map[string]float64{"ETH": bars[i].Close}, nil, r.h.registry)
		r.h.mu.Unlock()
		snap := r.h.fx.snapshot(cut, "ETH")
		evidence := r.h.fx.snapshot(cut, "ETH")
		if mutate != nil {
			mutate(evidence)
		}
		lane.ev.observe(diMomentumPublication{Snapshot: withDrop(evidence)})
		frames, c := buildDIMomentumFrames(items, diMomentumFrameSource{Snapshot: snap}, time.Now)
		r.h.worker.process(context.Background(), diMomentumJob{CutoffMs: c, Items: items, Frames: frames})
		r.h.waitSettled()
		lane.pass(context.Background())
	}

	r.h.now = time.UnixMilli(diMomCutoff(bars, 30) + 1000).UTC()
	r.open("hl-long", "long", 11, 31)
	r.open("hl-short", "short", 0, 31)
	pendingRows := func() int {
		n := 0
		for _, path := range []string{r.h.cfg.DBFile, r.h.cfg.PaperDBFile} {
			for _, row := range diMomOutcomeRows(t, path) {
				if row.status == diMomentumOutcomePending {
					n++
				}
			}
		}
		return n
	}
	longFlat, restarted, deferredChecked, repeatChecked, outOfOrderChecked := false, false, false, false, false
	var lateOpen int64
	lateEvent, latePath := "", ""
	restartPending, deferredPending, repeatPending := 0, 0, 0
	last := len(bars) - 1
	for i := 31; i < len(bars); i++ {
		switch {
		case i == 40 && !restarted:
			restartPending = pendingRows()
			st2 := openSplitStore(t, r.h.cfg)
			lane = newLane(st2)
			restarted = true
			if s := lane.pass(context.Background()); s.Finalized != 0 {
				t.Fatalf("an unchecked cache after restart must not finalize, got %+v", s)
			}
		case i == 60:
			repeatPending = pendingRows()
			snap := withDrop(r.h.fx.snapshot(diMomCutoff(bars, i-1), "ETH"))
			for _, path := range []string{r.h.cfg.DBFile, r.h.cfg.PaperDBFile} {
				before := diMomOutcomeRows(t, path)
				lane.ev.observe(diMomentumPublication{Snapshot: snap})
				lane.pass(context.Background())
				lane.ev.observe(diMomentumPublication{Snapshot: snap})
				lane.pass(context.Background())
				after := diMomOutcomeRows(t, path)
				for k := range before {
					if k >= len(after) || before[k].revision != after[k].revision {
						t.Fatalf("a repeated publication must be a no-op: %+v", before[k])
					}
				}
			}
			repeatChecked = true
		}
		if i == 42 {
			deferredPending = pendingRows()
			lane.passBudget = 0
			cut := diMomCutoff(bars, i)
			r.h.now = time.UnixMilli(cut + 1000).UTC()
			lane.ev.observe(diMomentumPublication{Snapshot: withDrop(r.h.fx.snapshot(cut, "ETH"))})
			before := diMomOutcomeRows(t, r.h.cfg.DBFile)
			s := lane.pass(context.Background())
			after := diMomOutcomeRows(t, r.h.cfg.DBFile)
			for k := range before {
				if before[k].revision != after[k].revision {
					t.Fatal("a budget-deferred pass must not write or finalize")
				}
			}
			deferredChecked = s.Deferred > 0
			lane.passBudget = diMomentumOutcomePassBudget
		}
		if i == 60 {
			for _, path := range []string{r.h.cfg.DBFile, r.h.cfg.PaperDBFile} {
				for _, row := range diMomOutcomeRows(t, path) {
					if lateEvent == "" && row.status == diMomentumOutcomePending && row.bars == 0 && row.eventID != dropEvent {
						lateEvent, lateOpen, latePath = row.eventID, row.anchorOpen+300000, path
					}
				}
			}
			if lateEvent == "" {
				t.Fatal("no pending row was available for the out-of-order case")
			}
		}
		var mutate func(*marketSnapshot)
		if i == 60 || i == 61 {
			mutate = func(s *marketSnapshot) {
				k := s.keys[feedKeyFor("ETH", "5m")]
				cp := *k
				cp.Bars = nil
				for _, b := range k.Bars {
					if b.OpenMs != lateOpen {
						cp.Bars = append(cp.Bars, b)
					}
				}
				s.keys[feedKeyFor("ETH", "5m")] = &cp
			}
		}
		cycle(i, mutate)
		if i == 61 {
			for _, row := range diMomOutcomeRows(t, latePath) {
				if row.eventID == lateEvent && (row.status != diMomentumOutcomePending || row.bars != 0) {
					t.Fatalf("a later bar published before the next one must not move the row: %+v", row)
				}
			}
			outOfOrderChecked = true
		}
		if dropEvent == "" {
			for _, row := range diMomOutcomeRows(t, r.h.cfg.PaperDBFile) {
				if row.status == diMomentumOutcomePending && row.bars == 0 {
					dropEvent, dropOpen = row.eventID, row.anchorOpen+300000
					break
				}
			}
		}
		if !longFlat && len(r.warnings("Momentum warning (LIVE): hl-long")) > 0 {
			r.h.setPosition("hl-long", nil)
			longFlat = true
		}
		if outOfOrderChecked && restarted && deferredChecked && repeatChecked && pendingRows() == 0 {
			last = i
			break
		}
	}
	if !longFlat || !restarted || !deferredChecked || !repeatChecked || !outOfOrderChecked {
		t.Fatalf("scenario incomplete: flat=%v restart=%v deferred=%v repeat=%v out-of-order=%v", longFlat, restarted, deferredChecked, repeatChecked, outOfOrderChecked)
	}
	if restartPending == 0 || deferredPending == 0 || repeatPending == 0 {
		t.Fatalf("the restart, budget and repeat checks must each run with a pending row: %d %d %d", restartPending, deferredPending, repeatPending)
	}

	lastCut := diMomCutoff(bars, last)
	seen := map[string]int{}
	dirs := map[string]bool{}
	compared := 0
	manifest := filepath.Join(root, "backtest", "testdata", "di_momentum_reach", "inputs_manifest.json")
	for _, path := range []string{r.h.cfg.DBFile, r.h.cfg.PaperDBFile} {
		for _, row := range diMomOutcomeRows(t, path) {
			seen[row.status]++
			dirs[row.direction] = true
			horizonEnd := row.anchorOpen + 300000 + 12*300000
			if row.status == diMomentumOutcomePending {
				if horizonEnd <= lastCut-300000 {
					t.Fatalf("event %s stayed pending past its horizon with evidence inspected: %+v", row.eventID[:12], row)
				}
				continue
			}
			if row.status == diMomentumOutcomeUnavailable {
				continue
			}
			if row.eventID == dropEvent {
				if row.status != diMomentumOutcomeIncomplete || row.bars != 0 || row.stopResult != diMomentumStopUnknown {
					t.Fatalf("a terminal gap in the evidence must finalize incomplete at the horizon: %+v", row)
				}
				continue
			}
			args := []string{filepath.Join(root, "backtest", "di_momentum_reach_study.py"), "outcome", "--manifest", manifest, "--dataset", "hl_eth_5m",
				"--period", "5", "--anchor-open-ms", strconv.FormatInt(row.anchorOpen, 10), "--direction", row.direction, "--horizon-bars", "12", "--pullback-atr", "1"}
			if row.stopATR.Valid {
				args = append(args, "--stop-atr", strconv.FormatFloat(row.stopATR.Float64, 'g', -1, 64))
			} else {
				args = append(args, "--stop-omitted", diMomentumReachStopNone)
			}
			cmd := exec.Command(filepath.Join(root, ".venv", "bin", "python3"), args...)
			cmd.Dir = root
			out, err := cmd.Output()
			if err != nil {
				t.Fatalf("study outcome for %s: %v %s", row.eventID[:12], err, out)
			}
			var doc struct {
				AnchorClose float64 `json:"anchor_close"`
				ATR         float64 `json:"atr"`
				Outcome     struct {
					Status     string   `json:"status"`
					MoveATR    *float64 `json:"move_atr"`
					Bars       int64    `json:"bars"`
					StopResult string   `json:"stop_result"`
				} `json:"outcome"`
			}
			if err := json.Unmarshal(out, &doc); err != nil {
				t.Fatal(err)
			}
			o := doc.Outcome
			if doc.AnchorClose != row.closePx || doc.ATR != row.atr {
				t.Fatalf("%s: anchor close/ATR %g/%g, offline %g/%g", row.eventID[:12], row.closePx, row.atr, doc.AnchorClose, doc.ATR)
			}
			moveEq := (o.MoveATR == nil && !row.move.Valid) || (o.MoveATR != nil && row.move.Valid && *o.MoveATR == row.move.Float64)
			if o.Status != row.status || !moveEq || o.Bars != row.bars || o.StopResult != row.stopResult {
				t.Fatalf("%s: scheduler %+v differs from the offline measurement %+v", row.eventID[:12], row, o)
			}
			compared++
		}
	}
	t.Logf("outcome statuses %v, directions %v, compared %d, replayed bars 31..%d", seen, dirs, compared, last)
	if dropEvent == "" {
		t.Fatal("no row was available for the terminal gap case")
	}
	lateFinal := false
	for _, row := range diMomOutcomeRows(t, latePath) {
		if row.eventID == lateEvent && row.status != diMomentumOutcomePending && row.status != diMomentumOutcomeIncomplete && row.status != diMomentumOutcomeUnavailable {
			lateFinal = true
		}
	}
	if !lateFinal {
		t.Fatal("the out-of-order row must finalize from its bars once the missing bar arrives")
	}
	if compared == 0 || !dirs["down"] || !dirs["up"] || seen[diMomentumOutcomeResolved]+seen[diMomentumOutcomeExpired] == 0 || seen[diMomentumOutcomeIncomplete] == 0 {
		t.Fatalf("the recorded candles must resolve outcomes in both directions and leave one terminal gap incomplete: %v %v", seen, dirs)
	}
}

func TestDIMomentumManualReachAndOutcomeAfterManualClose(t *testing.T) {
	diMomWithEachEngine(t, diMomManualOutcomes)
}

func diMomManualOutcomes(t *testing.T, engine diMomentumEngineSelection) {
	setNoEdgeLiveCredentials(t)
	paperEntry := diMomManualEntry("hl-man-paper", "paper", diMomReachProfile)
	paperEntry["direction"] = "both"
	cfg, err := diMomManualLoad(t, filepath.Join(t.TempDir(), "config.json"), diMomManualEntry("hl-man", "live", diMomReachProfile), paperEntry)
	if err != nil {
		t.Fatalf("manual advisory config: %v", err)
	}
	study := diMomReachRunStudy(t)
	r := newDIMomReachRig(t, cfg.Strategies, study, nil)
	r.h.engine = engine
	root, _ := os.Getwd()
	bars := diMomOutcomeStudyBars(t, root)
	r.bars = bars
	r.h.fx.bars = map[string][]feedBar{"5m": bars}
	policy := DIMomentumOutcomeConfig{HorizonBars: 12, PullbackATR: 1, RetentionDays: 30}
	r.h.worker.deps.Outcome = &policy
	r.h.cfg.DIMomentumOutcome = &policy
	ev := newDIMomentumOutcomeEvidence(func(string, ...any) {})
	lane := newDIMomentumOutcomeLane(newDIMomentumStore(r.h.store), ev, newDIMomentumOutcomeGate(r.h.cfg), policy, func(f string, a ...any) { r.h.worker.deps.Logf(f, a...) })
	lane.now = func() time.Time { return r.h.now }
	lane.engine, lane.childRun = func() diMomentumEngineSelection { return engine }, diMomComparedChild(t)
	cycle := func(i int) {
		cut := diMomCutoff(bars, i)
		r.setStops(i)
		r.h.now = time.UnixMilli(cut + 1000).UTC()
		r.h.mu.Lock()
		items := captureDIMomentumItems(r.h.cfg, r.h.state, map[string]bool{"hl-man": true, "hl-man-paper": true}, map[string]float64{"ETH": bars[i].Close}, nil, r.h.registry)
		r.h.mu.Unlock()
		lane.ev.observe(diMomentumPublication{Snapshot: r.h.fx.snapshot(cut, "ETH")})
		frames, c := buildDIMomentumFrames(items, diMomentumFrameSource{Snapshot: r.h.fx.snapshot(cut, "ETH")}, time.Now)
		r.h.worker.process(context.Background(), diMomentumJob{CutoffMs: c, Engine: engine, Items: items, Frames: frames})
		r.h.waitSettled()
		lane.pass(context.Background())
	}

	cycle(30)
	open := time.UnixMilli(diMomCutoff(bars, 31) - 60000).UTC()
	r.h.drainManual(
		PendingManualAction{StrategyID: "hl-man", Action: "open", Symbol: "ETH", Side: "long", Quantity: 1, FillPrice: bars[30].Close, ExchangeOrderID: "9001", StopLossOID: 11, StopLossTriggerPx: bars[30].Close * 0.997, EntryATR: 5, CreatedAt: open},
		PendingManualAction{StrategyID: "hl-man-paper", Action: "open", Symbol: "ETH", Side: "short", Quantity: 1, FillPrice: bars[30].Close, EntryATR: 5, CreatedAt: open},
	)
	cases := []struct {
		id, prefix, dir, kind, db string
	}{
		{"hl-man", "Momentum warning (LIVE): hl-man ", "down", "exchange_confirmed", r.h.cfg.DBFile},
		{"hl-man-paper", "Momentum warning (PAPER): hl-man-paper ", "up", "paper_trigger", r.h.cfg.PaperDBFile},
	}
	closed := map[string]bool{}
	events := map[string]string{}
	pending := func() int {
		n := 0
		for _, c := range cases {
			for _, row := range diMomOutcomeRows(t, c.db) {
				if row.status == diMomentumOutcomePending {
					n++
				}
			}
		}
		return n
	}
	for i := 31; i < len(bars); i++ {
		cycle(i)
		for _, c := range cases {
			if closed[c.id] || len(r.warnings(c.prefix)) == 0 {
				continue
			}
			sends := r.warnings(c.prefix)
			code, sv, code2, uv := r.statusViews(t, "tok", "Bearer tok", c.id)
			a, b := diMomReachOf(sv, "5m_5"), diMomReachOf(uv, "5m_5")
			if code != 200 || code2 != 200 || a == nil || b == nil || !reflect.DeepEqual(a, b) {
				t.Fatalf("%s: both authenticated views must carry the reach block: %d %d %+v %+v", c.id, code, code2, a, b)
			}
			if a.Direction != c.dir || a.ArtifactSHA256 != r.table.SHA256 || a.Identity.Symbol != "ETH" || a.Identity.Timeframe != "5m" || len(a.Levels) == 0 || a.Stop.Kind != c.kind {
				t.Fatalf("%s: the reach levels must match the feed asset, timeframe and profile: %+v", c.id, a)
			}
			if !strings.HasSuffix(sends[0].Content, "\n"+formatDIMomentumReachLines(a)) {
				t.Fatalf("%s: the warning must carry the frozen reach rows:\n%s", c.id, sends[0].Content)
			}
			events[c.id] = a.EventID
			r.h.mu.RLock()
			pos := *r.h.state.Strategies[c.id].Positions["ETH"]
			r.h.mu.RUnlock()
			r.h.drainManual(PendingManualAction{StrategyID: c.id, Action: "close", Symbol: "ETH", Side: pos.Side, Quantity: pos.Quantity, FillPrice: bars[i].Close,
				IsFullClose: true, ExchangeOrderID: "close-" + c.id, PositionID: pos.TradePositionID, CreatedAt: r.h.now})
			if p := r.h.state.Strategies[c.id].Positions["ETH"]; p != nil {
				t.Fatalf("%s: the manual close must flatten the book: %+v", c.id, p)
			}
			closed[c.id] = true
		}
		if len(closed) == len(cases) && pending() == 0 {
			break
		}
	}
	if len(closed) != len(cases) || pending() != 0 {
		t.Fatalf("scenario incomplete: closed=%v pending=%d", closed, pending())
	}
	if children := r.h.worker.children.Load() + lane.childCalls.Load(); (children == 0) != engine.useGo() {
		t.Fatalf("the %s engine started %d children", engine.Mode, children)
	}
	for _, c := range cases {
		if _, ok := r.h.registry.lookup(diMomentumProfileKey{StrategyID: c.id, Profile: "5m_5"}); !ok {
			t.Fatalf("%s: the advisory stays enabled after the close", c.id)
		}
		found := false
		for _, row := range diMomOutcomeRows(t, c.db) {
			if row.eventID != events[c.id] {
				continue
			}
			found = true
			if row.status != diMomentumOutcomeResolved && row.status != diMomentumOutcomeExpired {
				t.Fatalf("%s: the outcome of a warning on a closed manual position must finalize from later candles: %+v", c.id, row)
			}
			if row.direction != c.dir {
				t.Fatalf("%s: outcome direction %q", c.id, row.direction)
			}
		}
		if !found {
			t.Fatalf("%s: the adverse warning reserved no outcome row", c.id)
		}
	}

	ss := NewStatusServer(r.h.state, &r.h.mu, "tok", r.h.cfg.Strategies, r.h.store)
	ss.SetConfigContext("", r.h.cfg)
	ss.now = func() time.Time { return r.h.now }
	report := func(query, header string) (int, diMomentumOutcomeReport) {
		req := httptest.NewRequest("GET", diMomentumOutcomeRoute+query, nil)
		if header != "" {
			req.Header.Set("Authorization", header)
		}
		rec := httptest.NewRecorder()
		ss.handleAPIDIMomentumOutcomes(rec, req)
		var out diMomentumOutcomeReport
		if rec.Code == http.StatusOK {
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
				t.Fatal(err)
			}
		}
		return rec.Code, out
	}
	if code, _ := report("?partition=live", ""); code != http.StatusUnauthorized {
		t.Fatalf("the outcome report needs the bearer token, got %d", code)
	}
	for part, id := range map[string]string{"live": "hl-man", "paper": "hl-man-paper"} {
		code, rep := report("?partition="+part, "Bearer tok")
		terminal := 0
		for _, g := range rep.Groups {
			if len(g.Strategies) != 1 || g.Strategies[0] != id {
				t.Fatalf("partition %s must report only %s: %+v", part, id, g.Strategies)
			}
			terminal += g.Outcomes[diMomentumOutcomeResolved] + g.Outcomes[diMomentumOutcomeExpired]
		}
		if code != http.StatusOK || terminal == 0 {
			t.Fatalf("partition %s: want a finalized manual outcome, got %d %+v", part, code, rep.Groups)
		}
	}
}
