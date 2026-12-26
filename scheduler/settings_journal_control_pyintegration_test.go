//go:build pyintegration

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestSettingsJournalControlHoldsFromTheRealHyperliquidStep(t *testing.T) {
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
	sjWriteConfig(t, cfgPath, dir, map[string]interface{}{
		"market_feed":    "websocket",
		"portfolio_risk": map[string]interface{}{"max_drawdown_pct": 90, "daily_max_loss_usd": 50, "max_notional_usd": 100000, "max_same_direction_notional_usd": 100000},
	}, sjStrategy("hl-hold", 1000, map[string]interface{}{
		"script": hyperliquidCheckScript, "args": []interface{}{"breakout", "BTC", "1h", "--mode=paper"}, "circuit_breaker": true,
	}))
	t.Chdir(root)
	h := sjStart(t, dir, cfgPath)
	defer h.stop()
	feedReq, err := deriveFeedRequirements(h.cfg)
	if err != nil {
		t.Fatal(err)
	}
	var logBuf bytes.Buffer
	mu := &sync.RWMutex{}
	s := h.state.Strategies["hl-hold"]
	startCash := s.Cash
	part := partitionFor(h.cfg.Strategies[0])
	stratDB, err := h.store.dbForStrategy("hl-hold")
	if err != nil {
		t.Fatal(err)
	}

	persistenceHold, calm := false, false
	step := func(name string, mutate func(sc *StrategyConfig, sr *scopeCycleRisk)) ctlSpanRow {
		t.Helper()
		snap, mark := htfITHLSnapshot(60, true)
		if calm {
			hour := snap.keys[feedKeyFor("BTC", "1h")]
			last := &hour.Bars[len(hour.Bars)-1]
			last.High, last.Close = last.High-12, last.Close-12
			mark = last.Close
			snap.mids["BTC"] = feedMid{Px: mark, RecvAt: snap.SealedAt, Source: "test"}
		}
		feed := &marketFeedContext{Enabled: true, Requirements: feedReq, Snapshot: snap, Interval: h.cfg.IntervalSeconds}
		prices := map[string]float64{"BTC": mark}
		sc := h.cfg.Strategies[0]
		sr := &scopeCycleRisk{Partition: part, Config: partitionRiskConfig(h.cfg, part), EquityAvailable: true, EquityTrusted: true}
		mutate(&sc, sr)
		logBuf.Reset()
		logger := &StrategyLogger{stratID: sc.ID, writer: &logBuf}
		h.cycle++
		h.j.beginControlPass(h.cfg, h.state)
		h.j.noteControlDue(int(h.cycle), []StrategyConfig{sc})
		h.j.noteControlPartition(sr)
		mu.Lock()
		allowed, reason := CheckRisk(&sc, s, PortfolioValue(s, prices), prices, logger, nil)
		mu.Unlock()
		h.j.noteControlRisk(sc.ID, allowed, reason)
		runHyperliquidPerpsStep(&hlPerpsStep{journal: h.j, sc: sc, mu: mu, logger: logger, stratState: s, notifier: NewMultiNotifier(), cfg: h.cfg,
			stratDB: stratDB, store: h.store, state: h.state, sr: sr, prices: prices, feedCtx: feed, intervals: map[string]int{sc.ID: 3600},
			stratScope: part.Scope, hlScaleInCash: s.Cash, persistenceHold: persistenceHold})
		mu.Lock()
		plan := h.j.prepareCycle(h.cfg, []StrategyConfig{h.cfg.Strategies[0]}, h.state, h.cycle)
		out := h.store.SaveAllCycle(h.state, plan.probe)
		mu.Unlock()
		plan.finish(out)
		h.settle()
		return ctlLast(t, filepath.Join(dir, "state.db"), "hl-hold")
	}
	flat := func() bool {
		mu.Lock()
		defer mu.Unlock()
		pos := s.Positions["BTC"]
		return pos == nil || pos.Quantity == 0
	}

	cases := []struct {
		control string
		log     string
		mutate  func(sc *StrategyConfig, sr *scopeCycleRisk)
	}{
		{controlPause, "Paused: BUY signal suppressed", func(sc *StrategyConfig, _ *scopeCycleRisk) { sc.Paused = true }},
		{controlDailyLoss, "Daily loss limit: BUY signal suppressed", func(_ *StrategyConfig, sr *scopeCycleRisk) { sr.DailyLossEntriesHeld = true }},
		{controlNotional, "Notional cap: BUY signal suppressed", func(_ *StrategyConfig, sr *scopeCycleRisk) { sr.NotionalBlocked = true }},
		{controlExposure, "Exposure cap: BUY signal suppressed", func(_ *StrategyConfig, sr *scopeCycleRisk) {
			sr.ExposureCapStatus = ExposureCapStatus{Configured: true, LongBlocked: true, CapUSD: 1, LongUSD: 2}
		}},
	}
	for _, c := range cases {
		span := step(c.control, c.mutate)
		if !strings.Contains(logBuf.String(), c.log) {
			t.Fatalf("%s: the real step must suppress the breakout entry, log:\n%s", c.control, logBuf.String())
		}
		if !flat() {
			t.Fatalf("%s: a held entry must not open a position", c.control)
		}
		acted := ctlActed(span)
		if len(acted) != 1 || acted[0] != c.control {
			t.Fatalf("%s: the span must record exactly the hold that changed the signal, got acted=%v", c.control, acted)
		}
		for _, other := range []string{controlPause, controlDailyLoss, controlNotional, controlExposure} {
			if other != c.control && span.Controls[other].Status != controlOutcomeClear && span.Controls[other].Status != controlOutcomeDisabled {
				t.Fatalf("%s: control %s evaluated without acting must be admissible, got %+v", c.control, other, span.Controls[other])
			}
		}
	}

	persistenceHold = true
	held := step("persistence hold", func(*StrategyConfig, *scopeCycleRisk) {})
	if !strings.Contains(logBuf.String(), "Persistence hold: BUY signal suppressed") {
		t.Fatalf("the real step must suppress the breakout entry under the persistence hold, log:\n%s", logBuf.String())
	}
	if !flat() {
		t.Fatal("an entry held by the persistence hold must not open a position")
	}
	if held.Status != controlSpanIncomplete || !sjContains(held.Breaks, controlBreakPersistenceHold) {
		t.Fatalf("a span whose entry the persistence hold suppressed must break on %s, got status=%s breaks=%v", controlBreakPersistenceHold, held.Status, held.Breaks)
	}
	calm = true
	heldCalm := step("persistence hold with no entry signal", func(*StrategyConfig, *scopeCycleRisk) {})
	persistenceHold, calm = false, false
	if strings.Contains(logBuf.String(), "signal suppressed") || !flat() {
		t.Fatalf("with no breakout the persistence hold must have nothing to suppress, log:\n%s", logBuf.String())
	}
	ctlRequireClean(t, "a persistence hold that changed no signal", heldCalm)

	clean := step("evaluated", func(*StrategyConfig, *scopeCycleRisk) {})
	if flat() {
		t.Fatalf("with no hold the real breakout signal must open a paper position, log:\n%s", logBuf.String())
	}
	ctlRequireClean(t, "an evaluated pass whose holds did not act", clean)
	for _, name := range []string{controlDailyLoss, controlNotional, controlExposure} {
		if clean.Controls[name].Status != controlOutcomeClear {
			t.Fatalf("a configured control that evaluated and did not act must be clear, got %s %+v", name, clean.Controls[name])
		}
	}

	failed := step("failed check", func(sc *StrategyConfig, _ *scopeCycleRisk) { sc.Script = "shared_scripts/does_not_exist.py" })
	if failed.Controls[controlDailyLoss].Status != controlOutcomeUnverified || !sjContains(failed.Controls[controlDailyLoss].Reasons, controlNotEvaluated) {
		t.Fatalf("a due owner whose check failed must leave its holds unverified, got %+v", failed.Controls[controlDailyLoss])
	}
	mu.Lock()
	delete(s.Positions, "BTC")
	s.Cash = startCash
	mu.Unlock()
}

func ctlDaemonConfig(t *testing.T, path, dir string) {
	t.Helper()
	strat := func(id string, interval int, extra map[string]any) map[string]any {
		sc := map[string]any{
			"id": id, "type": "perps", "platform": "hyperliquid", "script": hyperliquidCheckScript,
			"args": []any{"hold", "BTC", "1m", "--mode=paper"}, "capital": 1000, "leverage": 1,
			"max_drawdown_pct": 90, "stop_loss_pct": 3, "interval_seconds": interval, "circuit_breaker": true,
		}
		for k, v := range extra {
			sc[k] = v
		}
		return sc
	}
	blob, err := json.MarshalIndent(map[string]any{
		"config_version": CurrentConfigVersion, "interval_seconds": 10,
		"db_file": filepath.Join(dir, "state.db"), "log_dir": filepath.Join(dir, "logs"),
		"market_feed": "websocket", "auto_update": "off",
		"portfolio_risk": map[string]any{"max_drawdown_pct": 90},
		"paper_sources":  []any{map[string]any{"id": "alt", "db_file": filepath.Join(dir, "alt.db")}},
		"strategies": []any{
			strat("hl-a", 10, nil),
			strat("hl-b", 30, nil),
			strat("hl-c", 10, map[string]any{"paper_source": "alt"}),
		},
	}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, blob, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestSettingsJournalControlProofRealSchedulerCarriedState(t *testing.T) {
	root := htfITRoot(t)
	bin := sjStampedBinary(t)
	dir := t.TempDir()
	const token = "ctl-status-token"
	venue := &tszVenue{mark: 100}
	info := tszLocalServer(t, http.HandlerFunc(venue.serveInfo))
	stopSocket := make(chan struct{})
	socket := tszLocalServer(t, venue.serveSocket(stopSocket))
	t.Cleanup(func() {
		close(stopSocket)
		socket.Close()
		info.Close()
	})
	cfgPath := filepath.Join(dir, "config.json")
	ctlDaemonConfig(t, cfgPath, dir)
	if err := os.WriteFile(filepath.Join(dir, "offline.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	start := func() (*mrpDaemon, int) {
		port := htfITFreePort(t)
		d := &mrpDaemon{t: t, exited: make(chan struct{}), port: port}
		d.cmd = exec.Command(bin, "--config", cfgPath, "--status-port", strconv.Itoa(port))
		d.cmd.Dir = root
		d.cmd.Env = append(os.Environ(),
			"PYTHONPATH="+filepath.Join(root, "shared_scripts", "testdata", "htf_offline"),
			"HTF_OFFLINE_FIXTURE="+filepath.Join(dir, "offline.json"),
			"DISCORD_BOT_TOKEN=", "TELEGRAM_BOT_TOKEN=", "STATUS_AUTH_TOKEN="+token,
			"HTTP_PROXY=http://127.0.0.1:9", "HTTPS_PROXY=http://127.0.0.1:9", "NO_PROXY=127.0.0.1,localhost",
			manualRegimeTestHLInfoEnv+"="+info.URL,
			manualRegimeTestHLWSEnv+"=ws"+strings.TrimPrefix(socket.URL, "http")+"/ws",
		)
		d.cmd.Stdout, d.cmd.Stderr = d, d
		if err := d.cmd.Start(); err != nil {
			t.Fatal(err)
		}
		go func() {
			d.cmd.Wait()
			close(d.exited)
		}()
		t.Cleanup(func() {
			select {
			case <-d.exited:
			default:
				d.cmd.Process.Kill()
				<-d.exited
			}
		})
		return d, port
	}
	status := func(port int) sjStatusView {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/status", port), nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out sjStatusView
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	waitProof := func(d *mrpDaemon, port int, id, what string, ok func(*settingsJournalControlView) bool) *settingsJournalControlView {
		t.Helper()
		deadline := time.Now().Add(240 * time.Second)
		var last *settingsJournalControlView
		for time.Now().Before(deadline) {
			if v := status(port).Strategies[id].SettingsJournal; v != nil && v.ControlProof != nil {
				last = v.ControlProof
				if ok(last) {
					return last
				}
			}
			select {
			case <-d.exited:
				t.Fatalf("daemon exited while waiting for %s:\n%s", what, d.output())
			case <-time.After(500 * time.Millisecond):
			}
		}
		t.Fatalf("timed out waiting for %s of %s, last %+v:\n%s", what, id, last, d.output())
		return nil
	}

	d, port := start()
	d.waitCycles(1)
	for _, id := range []string{"hl-a", "hl-c"} {
		p := waitProof(d, port, id, "two clean sealed spans", func(v *settingsJournalControlView) bool { return v.SpanSeq >= 2 })
		if p.Status != controlSpanComplete || len(p.Acted) != 0 || len(p.Breaks) != 0 || p.LostSpans != 0 {
			t.Fatalf("%s: real cycles with no intervention must seal complete spans, got %+v", id, p)
		}
	}
	waitProof(d, port, "hl-b", "a sealed span of the slower owner", func(v *settingsJournalControlView) bool { return v.SpanSeq >= 2 })
	d.stop()
	for id, file := range map[string]string{"hl-a": "state.db", "hl-b": "state.db", "hl-c": "alt.db"} {
		var spans, evaluations, changes int64
		var engine string
		if err := sjOpenRaw(t, filepath.Join(dir, file)).QueryRow(`SELECT COUNT(*), SUM(evaluations), MAX(changes_total), MAX(engine_to) FROM settings_journal_engine_spans
			WHERE owner_key LIKE '%|' || ? || '|%'`, id).Scan(&spans, &evaluations, &changes, &engine); err != nil {
			t.Fatalf("%s: read the engine history of the real daemon: %v", id, err)
		}
		t.Logf("%s: %d engine spans, %d accepted holds, engine %s", id, spans, evaluations, engine)
		if spans < 2 || evaluations < 1 || changes != 1 || engine != strategyEngineGo {
			t.Fatalf("%s: the real daemon must record its default Go holds, got spans=%d evaluations=%d changes=%d engine=%q", id, spans, evaluations, changes, engine)
		}
	}

	cfg, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	layout, err := resolveStorageLayout(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ident, err := buildStorageIdentityMap(cfg, layout)
	if err != nil {
		t.Fatal(err)
	}
	store, err := OpenStateStore(layout, ident)
	if err != nil {
		t.Fatal(err)
	}
	state, _, err := LoadStateWithStore(cfg, store)
	if err != nil {
		t.Fatal(err)
	}
	a := state.Strategies["hl-a"]
	a.RiskState.CircuitBreaker = true
	a.RiskState.CircuitBreakerUntil = time.Now().UTC().Add(time.Hour)
	prs := state.partitionRisk(defaultPaperPartition)
	prs.KillSwitchActive = true
	prs.KillSwitchAt = time.Now().UTC()
	if err := SaveStateWithStore(state, store); err != nil {
		t.Fatal(err)
	}
	store.Close()

	d, port = start()
	d.waitCycles(1)
	for _, id := range []string{"hl-a", "hl-b", "hl-c"} {
		waitProof(d, port, id, "two spans after the restart", func(v *settingsJournalControlView) bool { return v.SpanSeq >= 2 })
	}
	d.stop()
	firstOfLatestRun := func(path, id string) (ctlSpanRow, []ctlSpanRow) {
		spans := ctlSpans(t, path, id)
		latest := spans[len(spans)-1].RunID
		var run []ctlSpanRow
		for _, s := range spans {
			if s.RunID == latest {
				run = append(run, s)
			}
		}
		if len(run) < 2 || run[0].SpanSeq != 1 {
			t.Fatalf("%s: the restarted run must start its own chain, got %+v", id, run)
		}
		return run[0], run
	}
	pa, _ := firstOfLatestRun(filepath.Join(dir, "state.db"), "hl-a")
	ctlRequireActed(t, "a carried latch and an active breaker", pa, controlKillSwitch, controlCBCooldown)
	pb, _ := firstOfLatestRun(filepath.Join(dir, "state.db"), "hl-b")
	ctlRequireActed(t, "the latch reaches every owner of the partition", pb, controlKillSwitch)
	if sjContains(ctlActed(pb), controlCBCooldown) {
		t.Fatalf("another owner's breaker must not reach hl-b, got %v", ctlActed(pb))
	}
	_, pc := firstOfLatestRun(filepath.Join(dir, "alt.db"), "hl-c")
	for _, s := range pc {
		ctlRequireClean(t, "an owner in a different partition", s)
	}

	out, err := exec.Command(bin, "storage-inspect", "--config", cfgPath, "--json").Output()
	if err != nil {
		t.Fatalf("storage-inspect: %v", err)
	}
	var si storageInspection
	if err := json.Unmarshal(out, &si); err != nil {
		t.Fatalf("storage-inspect json: %v\n%s", err, out)
	}
	for _, f := range si.Files {
		if f.SettingsJournal == nil || f.SettingsJournal.Controls != "present" {
			t.Fatalf("inspection must report the control span table of %s, got %+v", f.Role, f.SettingsJournal)
		}
		for _, o := range f.SettingsJournal.Owners {
			if o.ControlSpans < 2 {
				t.Fatalf("inspection must count the control spans of %s, got %+v", o.StorageID, o)
			}
		}
	}
}
