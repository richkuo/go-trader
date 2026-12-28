//go:build pyintegration

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestLedgerEngineReplayHistoryFromRealHyperliquidChecks(t *testing.T) {
	root := htfITRoot(t)
	useHLLotMetadataForTest(t, map[string]int{"BTC": 5})
	t.Setenv(hlBatchDisabledEnv, "")
	fixture := filepath.Join(t.TempDir(), "offline.json")
	if err := os.WriteFile(fixture, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	htfITUseFixture(t, root, fixture)
	sjSetSource(t, sjTestCommit)
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	write := func(engine string) func(string) {
		return func(path string) {
			extra := map[string]interface{}{"market_feed": "websocket", "portfolio_risk": map[string]interface{}{"max_drawdown_pct": 90}}
			if engine != "" {
				extra["strategy_engine"] = engine
			}
			strat := map[string]interface{}{"script": hyperliquidCheckScript, "args": []interface{}{"breakout", "BTC", "1h", "--mode=paper"}}
			sjWriteConfig(t, path, dir, extra, sjStrategy("hl-a", 1000, strat), sjStrategy("hl-b", 1000, strat))
		}
	}
	write("")(cfgPath)
	t.Chdir(root)
	h := sjStart(t, dir, cfgPath)
	defer h.stop()
	var logBuf bytes.Buffer
	mu := &sync.RWMutex{}
	sealed := func(ready bool) (*marketFeedContext, map[string]float64) {
		feedReq, err := deriveFeedRequirements(h.cfg)
		if err != nil {
			t.Fatal(err)
		}
		snap, _ := htfITHLSnapshot(60, true)
		hour := snap.keys[feedKeyFor("BTC", "1h")]
		last := &hour.Bars[len(hour.Bars)-1]
		last.High, last.Close = last.High-12, last.Close-12
		snap.mids["BTC"] = feedMid{Px: last.Close, RecvAt: snap.SealedAt, Source: "test"}
		if !ready {
			hour.Readiness.Ready, hour.Readiness.Status = false, feedStatusFailed
		}
		return &marketFeedContext{Enabled: true, Requirements: feedReq, Snapshot: snap, Interval: h.cfg.IntervalSeconds}, map[string]float64{"BTC": last.Close}
	}
	prevCheck, prevBatch := runHyperliquidCheckFn, runHyperliquidBatchCheckFn
	t.Cleanup(func() { runHyperliquidCheckFn, runHyperliquidBatchCheckFn = prevCheck, prevBatch })
	runHyperliquidCheckFn = func(prio pythonChildPriority, script string, args []string) (*HyperliquidResult, string, error) {
		if script != hyperliquidCheckScript {
			return prevCheck(prio, script, args)
		}
		feed, _ := sealed(true)
		payload, err := feed.singleCheckMarket(h.cfg.Strategies[0], false)
		if err != nil {
			t.Fatal(err)
		}
		stdin, err := marketStdinJSON(payload)
		if err != nil {
			t.Fatal(err)
		}
		return runHyperliquidCheckWithStdinFn(prio, script, append(args, marketStdinFlag), stdin)
	}
	batchCalls := 0
	runHyperliquidBatchCheckFn = func(prio pythonChildPriority, script string, args []string, stdin []byte) (*HyperliquidBatchResult, string, error) {
		batchCalls++
		var req hlBatchRequest
		if err := json.Unmarshal(stdin, &req); err != nil {
			t.Fatal(err)
		}
		if req.Market == nil {
			feed, _ := sealed(true)
			market, err := feed.batchPayload(partitionHyperliquidBatchGroups(h.cfg.Strategies, h.cfg)[0].Key, h.cfg.Strategies)
			if err != nil {
				t.Fatal(err)
			}
			req.Market, req.Version = market, hlBatchProtocolVersionMarket
			if stdin, err = json.Marshal(req); err != nil {
				t.Fatal(err)
			}
			args = append(args, marketStdinFlag)
		}
		return prevBatch(prio, script, args, stdin)
	}

	type stepSpec struct {
		name    string
		feed    bool
		ready   bool
		batch   bool
		script  string
		log     string
		notes   int64
		engine  string
		changes int64
	}
	step := func(s stepSpec) {
		t.Helper()
		logBuf.Reset()
		feed, prices := sealed(s.ready)
		if !s.feed {
			feed = nil
		}
		h.cycle++
		due := append([]StrategyConfig(nil), h.cfg.Strategies...)
		var batch *hlBatchCycleResults
		if s.batch {
			before := batchCalls
			batch = runHyperliquidBatchPrePass(due, h.state, mu, h.cfg, prices, NewMultiNotifier(), func(f string, a ...any) { fmt.Fprintf(&logBuf, f+"\n", a...) }, feed)
			if _, ok := batch.lookup("hl-a"); !ok || batchCalls != before+1 {
				t.Fatalf("%s: the batch must answer in one call, log:\n%s", s.name, logBuf.String())
			}
		}
		for i, sc := range due {
			if s.script != "" {
				sc.Script = s.script
			}
			st := h.state.Strategies[sc.ID]
			stratDB, err := h.store.dbForStrategy(sc.ID)
			if err != nil {
				t.Fatal(err)
			}
			part := partitionFor(sc)
			runHyperliquidPerpsStep(&hlPerpsStep{journal: h.j, sc: sc, mu: mu, logger: &StrategyLogger{stratID: sc.ID, writer: &logBuf}, stratState: st,
				notifier: NewMultiNotifier(), cfg: h.cfg, stratDB: stratDB, store: h.store, state: h.state,
				sr:     &scopeCycleRisk{Partition: part, Config: partitionRiskConfig(h.cfg, part), EquityAvailable: true, EquityTrusted: true},
				prices: prices, feedCtx: feed, hlBatchResults: batch, intervals: map[string]int{sc.ID: 3600}, stratScope: part.Scope, hlScaleInCash: st.Cash})
			if len(st.Positions) != 0 {
				t.Fatalf("%s: strategy %d must hold, log:\n%s", s.name, i, logBuf.String())
			}
		}
		if !strings.Contains(logBuf.String(), s.log) {
			t.Fatalf("%s: the log lacks %q:\n%s", s.name, s.log, logBuf.String())
		}
		plan := h.j.prepareCycle(h.cfg, due, h.state, h.cycle)
		plan.finish(h.store.SaveAllCycle(h.state, plan.probe))
		h.settle()
		for _, id := range []string{"hl-a", "hl-b"} {
			var notes, changes int64
			var engine string
			if err := sjOpenJournal(t, filepath.Join(dir, "state.db")).QueryRow(`SELECT evaluations, engine_to, change_count FROM settings_journal_engine_spans
				WHERE owner_key LIKE '%|' || ? || '|%' ORDER BY id DESC LIMIT 1`, id).Scan(&notes, &engine, &changes); err != nil {
				t.Fatal(err)
			}
			if notes != s.notes || engine != s.engine || changes != s.changes {
				t.Fatalf("%s: %s sealed evaluations=%d engine=%q changes=%d, want %d %q %d, log:\n%s", s.name, id, notes, engine, changes, s.notes, s.engine, s.changes, logBuf.String())
			}
		}
	}
	reload := func(engine string) {
		t.Helper()
		if err := h.reload(write(engine)); err != nil {
			t.Fatal(err)
		}
	}
	const goEngine, pyEngine = strategyEngineGo, strategyEnginePython
	step(stepSpec{name: "failed first check", script: "shared_scripts/does_not_exist.py", feed: true, ready: true, engine: ""})
	step(stepSpec{name: "default Go hold", feed: true, ready: true, notes: 1, engine: goEngine, changes: 1})
	step(stepSpec{name: "degraded feed", feed: true, log: "this evaluation is degraded", engine: goEngine})
	step(stepSpec{name: "failed Python fallback", script: "shared_scripts/does_not_exist.py", feed: true, ready: true, engine: goEngine})
	step(stepSpec{name: "single Python fallback", ready: true, log: "the check has no sealed candles", notes: 1, engine: pyEngine, changes: 1})
	step(stepSpec{name: "Go again", feed: true, ready: true, notes: 1, engine: goEngine, changes: 1})
	step(stepSpec{name: "batched Python fallback", batch: true, ready: true, notes: 1, engine: pyEngine, changes: 1})
	step(stepSpec{name: "Go before the reload", feed: true, ready: true, notes: 1, engine: goEngine, changes: 1})
	reload(pyEngine)
	step(stepSpec{name: "explicit Python", feed: true, ready: true, notes: 1, engine: pyEngine, changes: 1})
	step(stepSpec{name: "explicit batched Python", feed: true, ready: true, batch: true, notes: 1, engine: pyEngine})
	reload("")
	step(stepSpec{name: "Go after the second reload", feed: true, ready: true, notes: 1, engine: goEngine, changes: 1})
	for _, id := range []string{"hl-a", "hl-b"} {
		ev, _ := engExports(t, h, cfgPath, id)
		if got := engSequence(t, ev); got != "go>python>go>python>go>python>go" || len(ev.Chains) != 1 || !ev.Chains[0].Valid {
			t.Fatalf("%s: the exports carry %s over %+v", id, got, ev.Chains)
		}
	}
}

func TestLedgerEngineReplayInTheDriftRunAndTheCommand(t *testing.T) {
	bin := pyintegrationBinary(t)
	for scenario, want := range map[string]string{"clean": strategyEnginePython, "engine_go": strategyEngineGo} {
		t.Run("drift_"+scenario, func(t *testing.T) {
			driftRealChildFixture(t, driftScenario(t, scenario), func(t *testing.T, mgr *driftRunManager, part RiskPartition, runAndWait driftRunFn) {
				for _, mode := range []string{"strict", "approximate"} {
					det := runAndWait(t, mode)
					sr := det.Summary.Strategies[0]
					if containsString(sr.ReasonCodes, "strategy_engine_mismatch") || containsString(sr.ReasonCodes, "strategy_engine_unproven") || containsString(sr.ReasonCodes, "strategy_engine_unavailable") {
						t.Fatalf("%s %s: the drift run must replay on the recorded engine, got %v", scenario, mode, sr.Reasons)
					}
					raw, _, err := mgr.readReport(det.Run.ID, 0)
					if err != nil {
						t.Fatal(err)
					}
					var rep struct {
						Engine struct {
							Engine string `json:"engine"`
							SHA    string `json:"binary_sha256"`
						} `json:"strategy_engine"`
						Decisions struct {
							Replay   string `json:"replay"`
							Match    bool   `json:"match"`
							Recorded struct {
								Status  string   `json:"status"`
								Engines []string `json:"engines"`
							} `json:"recorded"`
						} `json:"decision_engines"`
					}
					if err := json.Unmarshal(raw, &rep); err != nil {
						t.Fatal(err)
					}
					d := rep.Decisions
					if rep.Engine.Engine != want || d.Replay != want || !d.Match || d.Recorded.Status != "verified" || len(d.Recorded.Engines) != 1 || d.Recorded.Engines[0] != want || (rep.Engine.SHA != "") != (want == strategyEngineGo) {
						t.Fatalf("%s %s: want recorded and replayed %s, got %+v", scenario, mode, want, rep)
					}
					if mode == "approximate" && (sr.Summary == nil || sr.Summary.NetDriftBpsOfNotional == nil) {
						t.Fatalf("%s: the replay must simulate, got %+v", scenario, sr)
					}
				}
			})
		})
	}
	t.Run("drift_engine_switch", func(t *testing.T) {
		driftRealChildFixture(t, driftScenario(t, "engine_switch"), func(t *testing.T, mgr *driftRunManager, part RiskPartition, runAndWait driftRunFn) {
			for _, mode := range []string{"strict", "approximate"} {
				sr := runAndWait(t, mode, func(spec *driftRunSpec, _ *driftWorkerDeps) {
					spec.Interval = driftIntervalSpec{Kind: "explicit", Start: "2026-01-05T00:00:00Z", End: "2026-01-06T20:00:00Z"}
				}).Summary.Strategies[0]
				if sr.Verdict != "refused" || !containsString(sr.ReasonCodes, "strategy_engine_mismatch") {
					t.Fatalf("%s: a window on two engines must be refused, got %q %v", mode, sr.Verdict, sr.ReasonCodes)
				}
			}
		})
	})
	t.Run("drift_auto_start_after_the_switch", func(t *testing.T) {
		switched := lvScenario{name: "engine_switch_back", run: func(t *testing.T, h *sjHarness, clk *lvClock, db string) {
			h.engine = strategyEngineGo
			lvBaseline(h, clk, nil, false)
			h.engine = strategyEnginePython
			lvCycle(h, clk, "2026-01-05T02:00:00Z")
			h.engine = strategyEngineGo
			lvCycle(h, clk, "2026-01-05T04:00:00Z")
			lvFinish(h, clk, false)
		}}
		for start, sc := range map[string]lvScenario{"2026-01-05T05:00:00Z": switched, "2026-01-05T11:00:00Z": driftScenario(t, "engine_switch")} {
			t.Run(start, func(t *testing.T) {
				driftRealChildFixture(t, sc, func(t *testing.T, mgr *driftRunManager, part RiskPartition, runAndWait driftRunFn) {
					det := runAndWait(t, "approximate")
					sr := det.Summary.Strategies[0]
					raw, _, err := mgr.readReport(det.Run.ID, 0)
					if err != nil {
						t.Fatal(err)
					}
					var rep struct {
						Decisions struct {
							Replay   string `json:"replay"`
							Match    bool   `json:"match"`
							Recorded struct {
								Status  string   `json:"status"`
								Engines []string `json:"engines"`
							} `json:"recorded"`
						} `json:"decision_engines"`
					}
					if err := json.Unmarshal(raw, &rep); err != nil {
						t.Fatal(err)
					}
					d := rep.Decisions
					if sr.Verdict == "refused" || sr.Interval == nil || sr.Interval.Start != start || sr.Interval.End != "2026-01-06T21:00:00Z" || d.Replay != strategyEngineGo || !d.Match || d.Recorded.Status != "verified" || len(d.Recorded.Engines) != 1 {
						t.Fatalf("an automatic run must select the flat start after the switch, got %q %v interval=%+v %+v", sr.Verdict, sr.ReasonCodes, sr.Interval, d)
					}
				})
			})
		}
	})
	t.Run("command", func(t *testing.T) { ledgerEngineCommandReplay(t, bin) })
}

func ledgerEngineCommandReplay(t *testing.T, bin string) {
	replayed := map[string]string{}
	root := htfITRoot(t)
	sjSetSource(t, sjTestCommit)
	clk := lvUseClock(t, "2026-01-04T00:00:00Z")
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	sjWriteConfig(t, cfgPath, dir, nil, sjStrategy("hl-ev", 1000, nil))
	h := sjStart(t, dir, cfgPath)
	defer h.stop()
	h.observe, h.engine = true, strategyEngineGo
	lvBaseline(h, clk, nil, false)
	lvFinish(h, clk, false)
	work := t.TempDir()
	if out, err := exec.Command("cp", "-R", filepath.Join(root, "backtest", "testdata", "ledger_export", "market"), work).CombinedOutput(); err != nil {
		t.Fatalf("copy market fixture: %v %s", err, out)
	}
	export := filepath.Join(work, "capture.json")
	if rc := engCapture(t, h, cfgPath, "paper", "hl-ev", export, nil); rc != 0 {
		t.Fatalf("the capture export exited %d", rc)
	}
	input := filepath.Join(work, "input.json")
	lvPython(t, root, "backtest/ledger_evidence.py", "--export", export, "--market-manifest", filepath.Join(work, "market", "manifest.json"),
		"--dataset", "BTC 1h", "--window", "comparison", "--output", input)
	for name, c := range map[string]struct {
		args    []string
		refused bool
	}{
		"default": {nil, true}, "go": {[]string{"--engine", "go"}, false}, "override": {[]string{"--allow-mixed-engines"}, false},
	} {
		report := filepath.Join(work, name+".json")
		cmd := exec.Command(filepath.Join(root, ".venv", "bin", "python3"), append([]string{"backtest/ledger_compare.py", "--export", export,
			"--comparison-input", input, "--mode", "approximate", "--output", report}, c.args...)...)
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "GO_TRADER_SCHEDULER_BIN="+bin, "GO_TRADER_STRATEGY_ENGINE=")
		out, _ := cmd.CombinedOutput()
		data, err := os.ReadFile(report)
		if err != nil {
			t.Fatalf("%s: %v\n%s", name, err, out)
		}
		var rep struct {
			Outcome   string          `json:"outcome"`
			Strict    bool            `json:"strict_success"`
			Totals    json.RawMessage `json:"strategy_totals"`
			Checks    map[string]bool `json:"strict_checks"`
			Decisions struct {
				Mixed bool `json:"mixed_allowed"`
			} `json:"decision_engines"`
		}
		if err := json.Unmarshal(data, &rep); err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(string(out), "--engine go"); got != c.refused || (rep.Outcome == "refused") != c.refused || rep.Strict || rep.Checks["simulation_ran"] == c.refused || rep.Decisions.Mixed != (name == "override") {
			t.Fatalf("%s: outcome=%s strict=%t checks=%v mixed=%t\n%s", name, rep.Outcome, rep.Strict, rep.Checks, rep.Decisions.Mixed, out)
		}
		replayed[name] = string(rep.Totals)
	}
	fixture := filepath.Join(root, "backtest", "testdata", "ledger_export")
	for name, c := range map[string]struct {
		args    []string
		outcome string
	}{
		"legacy_python": {nil, "strict_success"}, "legacy_go": {[]string{"--engine", "go"}, "refused"},
		"legacy_override": {[]string{"--engine", "go", "--allow-mixed-engines"}, "incomplete"},
	} {
		report := filepath.Join(work, name+".json")
		cmd := exec.Command(filepath.Join(root, ".venv", "bin", "python3"), append([]string{"backtest/ledger_compare.py", "--export", filepath.Join(fixture, "export_paper.json"),
			"--comparison-input", filepath.Join(fixture, "comparison_input_paper.json"), "--output", report}, c.args...)...)
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "GO_TRADER_SCHEDULER_BIN="+bin, "GO_TRADER_STRATEGY_ENGINE=")
		out, _ := cmd.CombinedOutput()
		data, err := os.ReadFile(report)
		if err != nil {
			t.Fatalf("%s: %v\n%s", name, err, out)
		}
		var rep struct {
			Outcome string          `json:"outcome"`
			Checks  map[string]bool `json:"strict_checks"`
		}
		if err := json.Unmarshal(data, &rep); err != nil {
			t.Fatal(err)
		}
		if rep.Outcome != c.outcome || rep.Checks["strategy_engines_match"] != (name == "legacy_python") || rep.Checks["matched_within_tolerance"] != true {
			t.Fatalf("%s: outcome=%s checks=%v\n%s", name, rep.Outcome, rep.Checks, out)
		}
	}
	if replayed["go"] != replayed["override"] || replayed["go"] == "" {
		t.Fatalf("both engines must replay this strategy with the same totals:\ngo     %s\npython %s", replayed["go"], replayed["override"])
	}
}
