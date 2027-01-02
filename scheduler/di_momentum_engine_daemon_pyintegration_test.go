//go:build pyintegration

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

var (
	diMomTraceCapture = regexp.MustCompile(`\[di-momentum\] cycle=\d+ capture items=[1-9]\d* frames=[1-9]\d* provenance=snapshot=\d+ engine=(\w+)$`)
	diMomTracePass    = regexp.MustCompile(`\[di-momentum\] outcome pass scanned=\d+ jobs=[1-9].* engine=(\w+)`)
)

func diMomTraceBatches(log string) map[string]int {
	out := map[string]int{}
	for _, line := range strings.Split(log, "\n") {
		for _, batch := range []*regexp.Regexp{diMomTraceCapture, diMomTracePass} {
			if m := batch.FindStringSubmatch(line); m != nil {
				out[m[1]]++
			}
		}
	}
	return out
}

func diMomEngineDaemon(t *testing.T) {
	t.Parallel()
	const minute = mrpIntervalMs
	e := newMRPEnv(t, 120)
	root := e.root
	stage, shimLog := dcIsoStageRoot(t, root)
	e.root = stage
	if err := os.Remove(filepath.Join(stage, "shared_scripts")); err != nil {
		t.Fatal(err)
	}
	pcLink(t, filepath.Join(root, "shared_scripts"), filepath.Join(stage, "shared_scripts"))
	children := func() int {
		n := 0
		for _, line := range dcIsoShimLines(t, shimLog) {
			if strings.Contains(line, diMomentumScript) {
				n++
			}
		}
		return n
	}
	port, seconds := htfITFreePort(t), 60
	write := func(name, db string, supportJobs any) string {
		return e.writeConfig(name, func(doc map[string]any) {
			delete(doc, "regime")
			doc["interval_seconds"] = seconds
			doc["db_file"], doc["status_port"], doc["strategy_engine"] = filepath.Join(e.dir, db), port, "go"
			doc["di_momentum_outcome"] = map[string]any{"horizon_bars": 50, "pullback_atr": 1000, "retention_days": 30}
			if supportJobs != nil {
				doc["support_jobs"] = supportJobs
			}
			alert := map[string]any{"enabled": true, "profiles": []any{map[string]any{"name": "1m_5", "timeframe": "1m", "period": 5, "adx_threshold": 20}}}
			perps := map[string]any{"id": "mom-perps", "type": "perps", "platform": "hyperliquid", "script": hyperliquidCheckScript, "args": []any{"hold", "BTC", "1m", "--mode=paper"},
				"capital": 1000, "leverage": 1, "max_drawdown_pct": 90, "stop_loss_atr_mult": 1, "di_momentum_alert": alert}
			manual := mrpPaperManualStrategy("mom-manual", "")
			delete(manual, "regime_atr_window")
			manual["di_momentum_alert"], manual["stop_loss_atr_mult"] = alert, 1
			doc["strategies"] = []any{perps, manual}
		})
	}
	cfgPath := write("config.json", "trace.db", nil)
	position := func(id string) *Position {
		return &Position{Symbol: "BTC", TradePositionID: "pos-" + id, Quantity: 1, InitialQuantity: 1, AvgCost: 110, EntryATR: 50, Side: "long", Multiplier: 1, Leverage: 1,
			OwnerStrategyID: id, OpenedAt: time.Now().Add(-time.Hour), StopLossTriggerPx: 60, RiskAnchorPrice: 110, ATRMethodAtOpen: ATRMethodSimple}
	}
	e.seedPositions(cfgPath, map[string]*Position{"mom-perps": position("mom-perps"), "mom-manual": position("mom-manual")})

	cfg, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	store, err := openToolStateStore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	anchor := time.Now().UnixMilli()/minute*minute - 20*minute
	stop := 2.5
	feedKey := feedKeyFor("BTC", "1m")
	feedKey.Host = e.venue.server.URL
	draft := diMomentumOutcomeDraft{SignalJSON: "{}", SeriesJSON: "{}", FeedKey: feedKey, IntervalMs: minute, SourceClass: diMomentumSourceEmbedded,
		SourceDetail: "trace", AnchorOpenMs: anchor, AnchorClose: anchor + minute, ClosePx: mrpBarClose(anchor), ATR: 0.7, Direction: "up",
		Stop: diMomentumOutcomeStop{Kind: "paper_trigger", TriggerPx: 60, DistanceATR: &stop}, RuleVersion: diMomentumOutcomeRuleVersion, PullbackATR: 1000}
	rows := map[int]string{}
	for _, horizon := range []int{21, 500} {
		d := draft
		d.HorizonBars = horizon
		res, err := newDIMomentumStore(store).commit(diMomOutcomeRequest(cfg, "mom-perps", fmt.Sprintf("seed-%d", horizon), anchor, diMomentumAllRoles(store), &d))
		if err != nil || res.Event == nil || !res.Event.OutcomeRecorded {
			t.Fatalf("seed the outcome row: %+v %v", res.Event, err)
		}
		rows[horizon] = res.Event.ID
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reader := &diMomOutcomeBoundRig{t: t, cfg: cfg}
	barsDone := func() int {
		_, bars, _ := diMomOutcomeStatus(t, cfg.DBFile, rows[500])
		return bars
	}
	closedBars := func() int { return int((time.Now().UnixMilli()-anchor)/minute) - 1 }

	type status struct {
		Python      *pythonStatusView     `json:"python"`
		SupportJobs supportJobsStatusView `json:"support_jobs"`
		Strategies  map[string]struct {
			DIMomentum []diMomentumProfileView `json:"di_momentum"`
		} `json:"strategies"`
	}
	readStatus := func() status {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/status", port), nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+e.token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out status
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatalf("/status: %v", err)
		}
		return out
	}
	expectStatus := func(d *mrpDaemon, engine, source string, generation int64) {
		t.Helper()
		got := readStatus()
		if want := (supportJobView{Engine: engine, Source: source, Generation: generation}); got.SupportJobs.DIMomentum != want {
			t.Errorf("/status support_jobs.di_momentum is %+v, want %+v", got.SupportJobs.DIMomentum, want)
		}
		d.waitLog("a calculated warning state of both strategies on "+engine, 60*time.Second, func(string) bool {
			views := readStatus().Strategies
			for _, id := range []string{"mom-perps", "mom-manual"} {
				if v := views[id].DIMomentum; len(v) != 1 || v[0].ADX == nil || v[0].State == diMomentumStateUnavailable {
					return false
				}
			}
			return true
		})
	}
	waitFor := func(d *mrpDaemon, what string, cond func() bool) {
		t.Helper()
		d.waitLog(what, 150*time.Second, func(string) bool { return cond() })
	}
	counted := func(d *mrpDaemon, before, contractChecks int) func() bool {
		return func() bool {
			return diMomTraceBatches(d.output())[supportJobEnginePython] == children()-before-contractChecks
		}
	}
	reload := func(d *mrpDaemon, line string, supportJobs any) {
		t.Helper()
		write("config.json", "trace.db", supportJobs)
		seen := strings.Count(d.output(), line)
		if err := d.cmd.Process.Signal(syscall.SIGHUP); err != nil {
			t.Fatal(err)
		}
		d.waitLog(line, 60*time.Second, func(s string) bool { return strings.Count(s, line) > seen })
	}

	d := e.startDaemon(cfgPath, port)
	d.waitCycles(1)
	waitFor(d, "the default engine to advance the row", func() bool { return barsDone() >= 19 })
	waitFor(d, "one child for each eligible batch", counted(d, 0, 1))
	expectStatus(d, supportJobEnginePython, supportJobSourceDefault, 1)
	first := barsDone()
	reload(d, "[reload] ERROR:", map[string]any{"di_momentum": "Go"})
	expectStatus(d, supportJobEnginePython, supportJobSourceDefault, 1)
	reload(d, "support_jobs.di_momentum: python (default) -> go (config)", map[string]any{"di_momentum": "go"})
	waitFor(d, "the Go engine to advance the row", func() bool {
		return barsDone() > first && barsDone() == closedBars() && diMomTraceBatches(d.output())[supportJobEngineGo] >= 2
	})
	expectStatus(d, supportJobEngineGo, supportJobSourceConfig, 2)
	if n, batches := children(), diMomTraceBatches(d.output()); batches[supportJobEnginePython] != n-1 {
		t.Errorf("a Go batch started a child: %d children with one contract check, batches %v", n, batches)
	}
	second := barsDone()
	reload(d, "support_jobs.di_momentum: go (config) -> python (config)", map[string]any{"di_momentum": "python"})
	if got := readStatus().SupportJobs.DIMomentum; got.Engine != supportJobEnginePython || got.Generation != 3 {
		t.Errorf("/status after the second reload: %+v", got)
	}
	waitFor(d, "one child for each Python batch of the first run", counted(d, 0, 2))
	d.stop()
	firstRun, firstChildren := d.output(), children()
	diMomOtherCommands(t, e, children, write)
	for closedBars() <= second {
		time.Sleep(200 * time.Millisecond)
	}
	beforeRestart := children()
	tool := func(state string) func() bool {
		return func() bool { return readStatus().Python.Tools["momentum"].State == state }
	}
	pcReplace(t, stage, diMomentumScript, "raise SystemExit('"+pcBrokenOnPurpose+"')\n")
	seconds = 10
	write("config.json", "trace.db", map[string]any{"di_momentum": "python"})
	d = e.startDaemon(cfgPath, port)
	d.waitCycles(1)
	waitFor(d, "the failed momentum check", tool("disabled"))
	held := "momentum calculation is unavailable: its check failed: "
	d.waitLog("a held warning and a held outcome row", 60*time.Second, func(out string) bool {
		return strings.Contains(out, "engine=python held: "+held) && strings.Contains(out, "the row stays pending: "+held)
	})
	if barsDone() != second || children() != beforeRestart+1 {
		t.Errorf("a disabled momentum tool moved the row from %d to %d bars with %d children", second, barsDone(), children()-beforeRestart)
	}
	pcRepair(t, stage, diMomentumScript)
	reload(d, "[reload] Config reload applied", map[string]any{"di_momentum": "python"})
	waitFor(d, "the repaired momentum check", tool("available"))
	waitFor(d, "the restarted Python engine to advance the row", func() bool {
		status, _, _ := diMomOutcomeStatus(t, cfg.DBFile, rows[21])
		return barsDone() > second && status != diMomentumOutcomePending
	})
	waitFor(d, "one child for each eligible batch after the restart", counted(d, beforeRestart, 2))
	expectStatus(d, supportJobEnginePython, supportJobSourceConfig, 1)
	d.stop()

	lane := newDIMomentumOutcomeLane(nil, nil, nil, DIMomentumOutcomeConfig{}, t.Logf)
	lane.childRun = func(ctx context.Context, stdin []byte) ([]byte, error) {
		cmd := exec.CommandContext(ctx, filepath.Join(root, ".venv", "bin", "python3"), filepath.Join(root, diMomentumScript))
		cmd.Stdin = strings.NewReader(string(stdin))
		return cmd.Output()
	}
	for horizon, id := range rows {
		_, done, revision := diMomOutcomeStatus(t, cfg.DBFile, id)
		var bars []diMomentumEvidenceBar
		for k := 1; k <= done; k++ {
			c := mrpCandle("BTC", anchor+int64(k)*minute)
			b := diMomentumEvidenceBar{OpenMs: c["t"].(int64), CloseMs: c["T"].(int64)}
			for field, to := range map[string]*float64{"o": &b.Open, "h": &b.High, "l": &b.Low, "c": &b.Close} {
				if *to, err = strconv.ParseFloat(c[field].(string), 64); err != nil {
					t.Fatal(err)
				}
			}
			bars = append(bars, b)
		}
		job := diMomentumOutcomeEnvelopeJob{ID: "o", Frame: "o", Timeframe: "1m", CutoffMs: anchor + 1000*minute, IntervalMs: minute, Direction: draft.Direction,
			RuleVersion: draft.RuleVersion, HorizonBars: horizon, PullbackATR: draft.PullbackATR, StopATR: &stop, AnchorOpenMs: anchor, AnchorClose: draft.ClosePx, ATR: draft.ATR}
		results, _, err := lane.calculate(context.Background(), diMomPython, []diMomentumOutcomeEnvelopeJob{job}, map[string]diMomentumEnvelopeFrame{"o": diMomentumOutcomeFrame(bars, minute)}, time.Now().Add(time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		want := results["o"]
		cells := strings.Split(reader.storedRow(id), "|")
		if horizon == 21 && (want.Terminal == nil || cells[7] != diMomentumOutcomeExpired) || horizon == 500 && (want.Terminal != nil || done <= second) {
			t.Errorf("the row of horizon %d ended in an unexpected state after %d bars: %v", horizon, done, cells)
		}
		text := diMomBits(want.Cursor.Running)
		got := strings.Join(cells[:6], "|")
		reference := fmt.Sprintf("%d|%s|%d|%d|%s|%s", want.Cursor.BarsDone, text[:16], boolToInt(want.Cursor.StopReached), want.Cursor.LastOpenMs, want.Cursor.LastBarSHA256, want.Cursor.EvidenceSHA)
		if want.Terminal != nil {
			got += "|" + strings.Join(cells[7:13], "|")
			reference += fmt.Sprintf("|%s|%s|%s|%s|%s|%d", want.Terminal.Status, diMomBits(want.Terminal.MoveATR)[:16], want.Terminal.StopResult, want.Terminal.StopReason, want.Terminal.Reason, want.Terminal.Bars)
		}
		if got != reference {
			t.Errorf("horizon %d after the engine changes and the restart\ngot  %s\nwant %s", horizon, got, reference)
		}
		t.Logf("horizon %d: %d bars in %d writes, equal to one Python calculation: %s", horizon, done, revision, got)
	}
	t.Logf("batches of the first run %v, children %d; batches after the restart %v, children %d; bars %d on Python, %d after Go, %d at the end",
		diMomTraceBatches(firstRun), firstChildren, diMomTraceBatches(d.output()), children()-beforeRestart, first, second, barsDone())
}

func diMomOtherCommands(t *testing.T, e *mrpEnv, children func() int, write func(name, db string, supportJobs any) string) {
	t.Helper()
	before := children()
	run := func(args ...string) (string, int) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, e.bin, args...)
		cmd.Dir, cmd.Env = e.root, e.env()
		out, _ := cmd.CombinedOutput()
		return string(out), cmd.ProcessState.ExitCode()
	}
	for name, engine := range map[string]any{"other-go.json": "go", "other-python.json": "python"} {
		cfg := write(name, strings.TrimSuffix(name, ".json")+".db", map[string]any{"di_momentum": engine})
		for _, args := range [][]string{{"--config", cfg, "--once"}, {"--config", cfg, "--summary", "hyperliquid"}, {"--config", cfg, "--leaderboard"}, {"probe", "--config", cfg}} {
			out, _ := run(args...)
			if strings.Contains(out, "[di-momentum]") || slices.Contains(args, "--once") && !strings.Contains(out, "--once flag set, exiting after single cycle.") {
				t.Errorf("%v started a momentum worker or did not finish:\n%s", args, out)
			}
		}
		text, code := run("inspect", "--config", cfg, "mom-perps")
		if want := fmt.Sprintf("di_momentum_engine:  %s (config)", engine); code != 0 || !strings.Contains(text, want) {
			t.Errorf("inspect exit %d lacks %q:\n%s", code, want, text)
		}
		text, code = run("inspect", "--config", cfg, "--json", "mom-manual")
		if flat := strings.ReplaceAll(text, " ", ""); code != 0 || !strings.Contains(flat, fmt.Sprintf(`"di_momentum_engine":"%s"`, engine)) || !strings.Contains(flat, `"di_momentum_engine_source":"config"`) {
			t.Errorf("inspect --json exit %d:\n%s", code, text)
		}
	}
	for _, edge := range []struct{ block, want string }{
		{`"Support_Jobs": {"di_momentum": "go"}`, `unknown root key "Support_Jobs" (did you mean support_jobs?)`},
		{`"support_jobs": {"DI_Momentum": "go"}`, `support_jobs: unknown field "DI_Momentum" (allowed fields: di_momentum, model_calls)`},
		{`"support_jobs": {"Model_Calls": "go"}`, `support_jobs: unknown field "Model_Calls" (allowed fields: di_momentum, model_calls)`},
		{`"support_jobs": {"model_calls": ""}`, `support_jobs.model_calls must be "go" or "python", got ""`},
		{`"support_jobs": {"model_calls": null}`, `support_jobs.model_calls must be "go" or "python", got null`},
		{`"support_jobs": {"model_calls": "Go"}`, `support_jobs.model_calls must be "go" or "python", got "Go"`},
		{`"support_jobs": {"model_calls": true}`, `support_jobs.model_calls must be "go" or "python", got true`},
		{`"support_jobs": {"model_calls": "go", "model_calls": "go"}`, `support_jobs.model_calls appears more than once`},
		{`"support_jobs": {"model_calls": "go"}`, "di_momentum_engine:  python (default)"},
		{`"support_jobs": {"di_momentum": ""}`, `support_jobs.di_momentum must be "go" or "python", got ""`},
		{`"support_jobs": {"di_momentum": null}`, `support_jobs.di_momentum must be "go" or "python", got null`},
		{`"support_jobs": {"di_momentum": "Go"}`, `support_jobs.di_momentum must be "go" or "python", got "Go"`},
		{`"support_jobs": {"di_momentum": true}`, `support_jobs.di_momentum must be "go" or "python", got true`},
		{`"support_jobs": "go"`, `support_jobs must be an object with the fields di_momentum, model_calls`},
		{`"support_jobs": {"di_momentum": "go"}, "support_jobs": {}`, `support_jobs appears more than once`},
		{`"support_jobs": {"di_momentum": "go", "di_momentum": "go"}`, `support_jobs.di_momentum appears more than once`},
		{`"support_jobs": null`, "di_momentum_engine:  python (default)"},
		{`"support_jobs": {}`, "di_momentum_engine:  python (default)"},
	} {
		cfg := write("edge.json", "edge.db", nil)
		raw, err := os.ReadFile(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfg, []byte(strings.Replace(string(raw), "{", "{"+edge.block+",", 1)), 0o600); err != nil {
			t.Fatal(err)
		}
		out, code := run("inspect", "--config", cfg, "mom-perps")
		if !strings.Contains(out, edge.want) || (code == 0) != strings.HasPrefix(edge.want, "di_momentum_engine") {
			t.Errorf("%s: exit %d without %q:\n%s", edge.block, code, edge.want, out)
		}
	}

	sockDir, err := os.MkdirTemp("", "dmf")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "f.sock")
	consumer := write("consumer.json", "consumer.db", map[string]any{"di_momentum": "go"})
	shared, err := os.ReadFile(consumer)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(shared, &doc); err != nil {
		t.Fatal(err)
	}
	doc["market_feed"], doc["shared_market_feed"] = marketFeedShared, map[string]any{"primary_socket": sock}
	if shared, err = json.Marshal(doc); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(consumer, shared, 0o600); err != nil {
		t.Fatal(err)
	}
	feedPort := htfITFreePort(t)
	feed := &mrpEnv{t: t, root: e.root, dir: t.TempDir(), bin: e.bin, venue: e.venue, socket: e.socket, token: e.token, offline: e.offline, venueLog: e.venueLog}
	feedCfg := dcIsoFeedConfig(t, feed.dir, consumer, sock, feedPort)
	d := feed.startDaemon(feedCfg, 0)
	d.waitLog("the feed service", 60*time.Second, func(string) bool {
		resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/health", feedPort))
		if err != nil {
			return false
		}
		resp.Body.Close()
		return true
	})
	d.stop()
	if strings.Contains(d.output(), "di-momentum") {
		t.Errorf("the feed service started a momentum worker:\n%s", d.output())
	}
	raw, err := os.ReadFile(feedCfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(feedCfg, []byte(strings.Replace(string(raw), "{", `{"support_jobs":{"di_momentum":"go"},`, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, code := run("--config", feedCfg); code == 0 || !strings.Contains(out, "support_jobs") {
		t.Errorf("the feed service accepted support_jobs in its own file: exit %d\n%s", code, out)
	}
	if n := children() - before; n != 1 {
		t.Errorf("the other commands started %d momentum children, want one contract check of probe with the Python engine", n)
	}
}
