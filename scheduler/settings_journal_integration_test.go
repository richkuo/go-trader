package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const sjTestCommit = "0123456789abcdef0123456789abcdef01234567"

type sjHarness struct {
	t        *testing.T
	dir      string
	cfgPath  string
	cfg      *Config
	store    *StateStore
	state    *AppState
	j        *settingsJournal
	cycle    int64
	observe  bool
	prices   map[string]float64
	skipRisk map[string]bool
	engine   string
}

func sjStrategy(id string, capital float64, extra map[string]interface{}) map[string]interface{} {
	sc := map[string]interface{}{
		"id": id, "type": "perps", "platform": "hyperliquid", "script": hyperliquidCheckScript,
		"args": []interface{}{"momentum", "BTC", "1h", "--mode=paper"}, "capital": capital,
		"max_drawdown_pct": 50.0, "leverage": 1.0, "stop_loss_pct": 3.0,
	}
	for k, v := range extra {
		sc[k] = v
	}
	return sc
}

func sjWriteConfig(t *testing.T, path, dir string, root map[string]interface{}, strategies ...map[string]interface{}) {
	t.Helper()
	cfg := map[string]interface{}{
		"config_version":   CurrentConfigVersion,
		"interval_seconds": 3600,
		"db_file":          filepath.Join(dir, "state.db"),
		"log_dir":          filepath.Join(dir, "logs"),
		"auto_update":      "off",
		"strategies":       strategies,
	}
	for k, v := range root {
		cfg[k] = v
	}
	blob, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, blob, 0o600); err != nil {
		t.Fatal(err)
	}
}

func sjSetSource(t *testing.T, commit string) {
	t.Helper()
	prev := SourceCommit
	SourceCommit = commit
	t.Cleanup(func() { SourceCommit = prev })
}

func sjCoalesce(t *testing.T, interval time.Duration) {
	t.Helper()
	prev := settingsJournalCoalesceInterval
	settingsJournalCoalesceInterval = interval
	t.Cleanup(func() { settingsJournalCoalesceInterval = prev })
}

func sjLoad(t *testing.T, path string) *Config {
	t.Helper()
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	return cfg
}

func sjStart(t *testing.T, dir, cfgPath string) *sjHarness {
	t.Helper()
	cfg := sjLoad(t, cfgPath)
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
	state, _, _, _, err := prepareStartupStateReport(cfg, store, true)
	if err != nil {
		t.Fatal(err)
	}
	stages := []settingsStartupCashStage{{cash: snapshotStrategyCash(state)}}
	ValidateState(state, cfg.Strategies)
	stages = append(stages, settingsStartupCashStage{reason: "startup_cash_clamp", cash: snapshotStrategyCash(state)})
	persisted := map[string]bool{}
	for id := range state.Strategies {
		persisted[id] = true
	}
	for i := range cfg.Strategies {
		sc := cfg.Strategies[i]
		if _, ok := state.Strategies[sc.ID]; !ok {
			state.Strategies[sc.ID] = NewStrategyState(sc)
		}
	}
	configIDs := map[string]bool{}
	for _, sc := range cfg.Strategies {
		configIDs[sc.ID] = true
	}
	for id := range state.Strategies {
		if !configIDs[id] {
			delete(state.Strategies, id)
		}
	}
	stages = append(stages, settingsStartupCashStage{reason: "startup_shared_wallet_reset_or_reseed", cash: snapshotStrategyCash(state)})
	j := startSettingsJournal(store, newSettingsJournalRunID())
	j.adoptStartup(cfg, persisted)
	recordStartupCashEvents(j, cfg, stages)
	h := &sjHarness{t: t, dir: dir, cfgPath: cfgPath, cfg: cfg, store: store, state: state, j: j}
	h.settle()
	return h
}

func (h *sjHarness) settle() {
	h.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if len(h.j.queue) == 0 {
			h.j.cmu.Lock()
			h.j.vmu.Lock()
			done := true
			for id, sent := range h.j.seq {
				if v, ok := h.j.view[id]; !ok || v.ProcessedSeq < sent {
					done = false
				}
			}
			h.j.vmu.Unlock()
			h.j.cmu.Unlock()
			if done {
				return
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	h.t.Fatal("journal worker did not settle")
}

func (h *sjHarness) observePartitions() {
	if !h.observe {
		return
	}
	for _, part := range activePartitions(h.cfg.Strategies) {
		now := tradingNow().UTC()
		sr := measureScopeCycleRisk(part, partitionRiskConfig(h.cfg, part), h.cfg.Strategies, h.state, samePrices(h.prices), nil, nil, true, false, now)
		measureScopeRebaselineValuation(sr, h.state.partitionRiskIfPresent(part), h.cfg.Strategies, h.state, samePrices(h.prices), nil, nil, h.cfg.IntervalSeconds, now, now)
		applyScopeCycleRiskCommitted(sr, h.state.partitionRisk(part), func(p RiskPartition) error { return h.store.SavePartition(h.state, p) })
		h.j.noteControlPartition(sr)
	}
}

func (h *sjHarness) observeDue(due []StrategyConfig) {
	if !h.observe {
		return
	}
	for i := range due {
		sc := due[i]
		s := h.state.Strategies[sc.ID]
		if s == nil || h.skipRisk[sc.ID] {
			continue
		}
		allowed, reason := CheckRisk(&sc, s, PortfolioValue(s, h.prices), h.prices, nil, nil)
		h.j.noteControlRisk(sc.ID, allowed, reason)
		if allowed || circuitBreakerPermitsManagement(reason, sc.Platform, sc.Type, 0) {
			h.j.noteControlEvaluated(sc.ID)
			engine := h.engine
			if engine == "" {
				engine = strategyEnginePython
			}
			h.j.noteEngineDecision(sc.ID, &HyperliquidResult{StrategyEngine: engine})
		}
	}
}

func (h *sjHarness) runCycle(due ...string) map[RiskPartition]error {
	h.t.Helper()
	h.cycle++
	if h.observe {
		h.j.beginControlPass(h.cfg, h.state)
	}
	h.j.captureRuntime(h.cfg, "runtime_capital_resolution")
	var dueCfgs []StrategyConfig
	for _, sc := range h.cfg.Strategies {
		if len(due) == 0 || sjContains(due, sc.ID) {
			dueCfgs = append(dueCfgs, sc)
		}
	}
	if h.observe {
		h.j.noteControlDue(int(h.cycle), dueCfgs)
		h.observePartitions()
		h.observeDue(dueCfgs)
	}
	plan := h.j.prepareCycle(h.cfg, dueCfgs, h.state, h.cycle)
	out := h.store.SaveAllCycle(h.state, plan.probe)
	plan.finish(out)
	h.j.captureRuntime(h.cfg, "runtime_change")
	h.settle()
	return out
}

func (h *sjHarness) reload(mutate func(path string)) error {
	h.t.Helper()
	mutate(h.cfgPath)
	next, err := LoadConfig(h.cfgPath)
	if err != nil {
		return err
	}
	h.j.beginAdoption()
	before := snapshotStrategyCash(h.state)
	_, applyErr := applyHotReloadConfig(h.cfg, next, h.state, nil, nil)
	after := snapshotStrategyCash(h.state)
	h.j.finishAdoption(h.cfg, applyErr == nil)
	reason := "fixed_capital_reload"
	if applyErr != nil {
		reason = "reload_rejected_partial_apply"
	}
	recordCashChanges(h.j, h.cfg, before, after, reason)
	h.settle()
	return applyErr
}

func (h *sjHarness) awaitJournals() {
	h.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for _, role := range h.j.order {
		for !h.j.files[role].isAvailable() {
			if time.Now().After(deadline) {
				h.t.Fatalf("the %s journal did not become available: %s", role, h.j.files[role].unavailableReason())
			}
			time.Sleep(2 * time.Millisecond)
		}
	}
}

func (h *sjHarness) crash() {
	h.t.Helper()
	h.settle()
	h.j.halt()
	idle := make(chan struct{})
	h.j.queue <- settingsJournalInput{kind: settingsInputSync, done: idle}
	<-idle
	for _, role := range h.j.order {
		h.j.files[role].open.Store(&settingsJournalOpenState{reason: "crashed"})
	}
	h.j.queue <- settingsJournalInput{kind: settingsInputFlush}
	<-h.j.stopped
	for _, role := range h.j.order {
		h.j.files[role].close()
	}
	h.store.Close()
}

func (h *sjHarness) stop() {
	h.t.Helper()
	h.j.close()
	h.store.Close()
}

func sjContains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func sjOpenRaw(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec("PRAGMA busy_timeout=5000"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func sjOpenJournal(t *testing.T, statePath string) *sql.DB {
	t.Helper()
	path := settingsJournalPath(statePath)
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("the journal file of %s: %v", statePath, err)
	}
	return sjOpenRaw(t, path)
}

func sjEmbedJournal(t *testing.T, statePath string) {
	t.Helper()
	path := settingsJournalPath(statePath)
	db := sjOpenRaw(t, statePath)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec("ATTACH DATABASE ? AS journal", path)
	for _, q := range []string{"state_identity", "state_commit_head", "state_commit_runs", "state_commits", "state_journal_pair"} {
		exec("DROP TABLE main." + q)
	}
	for _, spec := range settingsJournalAllTables() {
		exec("DROP TABLE IF EXISTS main." + spec.name)
		exec(spec.ddl)
		cols := "rowid, " + strings.Join(spec.columns, ", ")
		exec("INSERT INTO main." + spec.name + " (" + cols + ") SELECT " + cols + " FROM journal." + spec.name + " ORDER BY rowid")
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if err := ensureSettingsJournalGuards(t.Context(), tx, spec); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	exec("DELETE FROM main.sqlite_sequence WHERE name LIKE 'settings_journal_%'")
	exec("INSERT INTO main.sqlite_sequence (name, seq) SELECT name, seq FROM journal.sqlite_sequence WHERE name LIKE 'settings_journal_%'")
	exec("DETACH DATABASE journal")
	db.Close()
	for _, suffix := range sqliteFileSuffixes {
		if err := os.Remove(path + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}
}

func sjHoldJournal(t *testing.T, statePath string) *sql.Tx {
	t.Helper()
	tx, err := sjOpenJournal(t, statePath).Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec("UPDATE journal_pair SET status = status"); err != nil {
		t.Fatal(err)
	}
	return tx
}

func sjCount(t *testing.T, path, table, storageID string) int {
	t.Helper()
	db := sjOpenJournal(t, path)
	var n int
	q := fmt.Sprintf("SELECT COUNT(*) FROM %s WHERE owner_key IN (SELECT owner_key FROM settings_journal_owners WHERE storage_strategy_id = ?)", table)
	if table == "settings_journal_owners" {
		q = "SELECT COUNT(*) FROM settings_journal_owners WHERE storage_strategy_id = ?"
	}
	if err := db.QueryRow(q, storageID).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

func sjTotals(t *testing.T, path string) map[string]int {
	t.Helper()
	out := map[string]int{}
	if _, err := os.Stat(settingsJournalPath(path)); errors.Is(err, os.ErrNotExist) {
		for _, tb := range settingsJournalTables {
			out[tb.name] = -1
		}
		return out
	}
	db := sjOpenJournal(t, path)
	for _, tb := range settingsJournalTables {
		var n int
		if err := db.QueryRow("SELECT COUNT(*) FROM " + tb.name).Scan(&n); err != nil {
			if strings.Contains(err.Error(), "no such table") {
				out[tb.name] = -1
				continue
			}
			t.Fatalf("count %s: %v", tb.name, err)
		}
		out[tb.name] = n
	}
	return out
}

type sjBoundary struct {
	Seq      int64
	Extends  bool
	Start    int64
	Revision int64
	Anchor   settingsJournalCashAnchor
	Receipt  settingsJournalSaveReceipt
	RunID    string
	Cash     float64
}

func sjBoundaries(t *testing.T, path, storageID string) []sjBoundary {
	t.Helper()
	db := sjOpenJournal(t, path)
	rows, err := db.Query(`SELECT b.boundary_seq, b.extends_previous, b.segment_start_seq, b.revision_seq, b.cash_anchor, b.save_receipt, b.run_id, b.book_cash
		FROM settings_journal_boundaries b JOIN settings_journal_owners o ON o.owner_key = b.owner_key
		WHERE o.storage_strategy_id = ? ORDER BY b.id`, storageID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []sjBoundary
	for rows.Next() {
		var b sjBoundary
		var ext int
		var anchor, receipt string
		if err := rows.Scan(&b.Seq, &ext, &b.Start, &b.Revision, &anchor, &receipt, &b.RunID, &b.Cash); err != nil {
			t.Fatal(err)
		}
		b.Extends = ext == 1
		if anchor != "" {
			if err := json.Unmarshal([]byte(anchor), &b.Anchor); err != nil {
				t.Fatal(err)
			}
		}
		if err := json.Unmarshal([]byte(receipt), &b.Receipt); err != nil {
			t.Fatal(err)
		}
		out = append(out, b)
	}
	return out
}

func sjGapReasons(t *testing.T, path, storageID string) []string {
	t.Helper()
	db := sjOpenJournal(t, path)
	rows, err := db.Query(`SELECT g.reason FROM settings_journal_gaps g JOIN settings_journal_owners o ON o.owner_key = g.owner_key WHERE o.storage_strategy_id = ? ORDER BY g.id`, storageID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var r string
		if err := rows.Scan(&r); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

func sjCauses(t *testing.T, path, storageID string) []string {
	t.Helper()
	db := sjOpenJournal(t, path)
	rows, err := db.Query(`SELECT r.cause FROM settings_journal_revisions r JOIN settings_journal_owners o ON o.owner_key = r.owner_key WHERE o.storage_strategy_id = ? ORDER BY r.id`, storageID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var r string
		if err := rows.Scan(&r); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

func sjLatestProjection(t *testing.T, path, storageID string) settingsProjection {
	t.Helper()
	db := sjOpenJournal(t, path)
	var raw string
	if err := db.QueryRow(`SELECT r.projection_json FROM settings_journal_revisions r JOIN settings_journal_owners o ON o.owner_key = r.owner_key WHERE o.storage_strategy_id = ? ORDER BY r.id DESC LIMIT 1`, storageID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var p settingsProjection
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestSettingsJournalAdoptionAcrossStartupRestartAndReload(t *testing.T) {
	sjSetSource(t, sjTestCommit)
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	db := filepath.Join(dir, "state.db")
	sjWriteConfig(t, cfgPath, dir, nil, sjStrategy("hl-a", 1000, nil), sjStrategy("hl-b", 500, map[string]interface{}{"stop_loss_pct": nil}))

	h := sjStart(t, dir, cfgPath)
	if got := sjCauses(t, db, "hl-a"); len(got) != 1 || got[0] != "startup" {
		t.Fatalf("writable startup must adopt one revision, got %v", got)
	}
	h.runCycle()
	h.runCycle()
	b := sjBoundaries(t, db, "hl-a")
	if len(b) != 2 || b[0].Extends || !b[1].Extends || b[1].Start != b[0].Seq {
		t.Fatalf("two proven cycle boundaries must form one segment, got %+v", b)
	}
	if b[0].Anchor.Status != settingsJournalAnchorProven || b[0].Anchor.Cash == nil || *b[0].Anchor.Cash != 1000 {
		t.Fatalf("the first boundary must carry a proven cash anchor of the seeded book, got %+v", b[0].Anchor)
	}
	h.stop()

	h = sjStart(t, dir, cfgPath)
	if got := sjCauses(t, db, "hl-a"); len(got) != 1 {
		t.Fatalf("an unchanged restart must append no revision, got %v", got)
	}
	v := h.j.strategyView("hl-a")
	if v.LastGap == nil || v.LastGap.Reason != settingsJournalGapRestart || v.LastGap.Cause != settingsJournalCauseShutdown {
		t.Fatalf("a restart after a clean shutdown must report the restart and its saved cause, got %+v", v.LastGap)
	}
	h.runCycle()
	b = sjBoundaries(t, db, "hl-a")
	if len(b) != 3 || b[2].Extends || b[2].RunID == b[1].RunID {
		t.Fatalf("each restart must start a fresh segment, got %+v", b)
	}

	if err := h.reload(func(p string) {
		sjWriteConfig(t, p, dir, nil, sjStrategy("hl-a", 1000, map[string]interface{}{"script": "shared_scripts/check_strategy.py"}), sjStrategy("hl-b", 500, map[string]interface{}{"stop_loss_pct": nil}))
	}); err == nil {
		t.Fatal("a script change must be refused by hot reload")
	}
	if got := sjCauses(t, db, "hl-a"); len(got) != 1 {
		t.Fatalf("a rejected reload must append no revision, got %v", got)
	}
	if st := h.j.status(); st.AdoptionPending {
		t.Fatal("a rejected reload must restore the published generation")
	}

	genBefore := h.j.status().Generation
	if err := h.reload(func(p string) {
		sjWriteConfig(t, p, dir, nil, sjStrategy("hl-a", 1500, nil), sjStrategy("hl-b", 500, map[string]interface{}{"stop_loss_pct": nil}))
	}); err != nil {
		t.Fatalf("capital reload: %v", err)
	}
	if err := h.reload(func(p string) {
		sjWriteConfig(t, p, dir, nil, sjStrategy("hl-a", 1000, nil), sjStrategy("hl-b", 500, map[string]interface{}{"stop_loss_pct": nil}))
	}); err != nil {
		t.Fatalf("capital reload back: %v", err)
	}
	if got := sjCauses(t, db, "hl-a"); len(got) != 3 || got[1] != "reload" || got[2] != "reload" {
		t.Fatalf("A to B to A must append both adopted transitions, got %v", got)
	}
	if h.j.status().Generation <= genBefore {
		t.Fatal("an accepted reload must advance the generation")
	}
	if got := sjCauses(t, db, "hl-b"); len(got) != 1 {
		t.Fatalf("a reload that does not touch hl-b must not add its revision, got %v", got)
	}

	if err := h.reload(func(p string) {
		sjWriteConfig(t, p, dir, map[string]interface{}{"default_stop_loss_atr_mult": 2.5}, sjStrategy("hl-a", 1000, nil), sjStrategy("hl-b", 500, map[string]interface{}{"stop_loss_pct": nil}))
	}); err != nil {
		t.Fatalf("root default reload: %v", err)
	}
	pa := sjLatestProjection(t, db, "hl-a")
	if pa.Stops.RootDefaultStopLossATRMult == nil || *pa.Stops.RootDefaultStopLossATRMult != 2.5 || pa.Stops.StopLossPct == nil || *pa.Stops.StopLossPct != 3 || pa.Provenance["stops.stop_loss_atr_mult"] != settingsProvenanceAbsent || !pa.Stops.ExplicitStopOwner {
		t.Fatalf("an accepted root default must be recorded beside the retained explicit strategy stop, got %+v %v", pa.Stops, pa.Provenance)
	}
	pb := sjLatestProjection(t, db, "hl-b")
	if pb.Stops.StopLossATRMult == nil || pb.Provenance["stops.stop_loss_atr_mult"] == settingsProvenanceConfigured {
		t.Fatalf("a defaulted stop must keep default provenance, got %+v %v", pb.Stops, pb.Provenance)
	}
	h.stop()
}

func TestSettingsJournalDeferredAndRuntimeSettings(t *testing.T) {
	sjSetSource(t, sjTestCommit)
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	db := filepath.Join(dir, "state.db")
	sjWriteConfig(t, cfgPath, dir, nil, sjStrategy("hl-a", 1000, nil))
	cfg := sjLoad(t, cfgPath)
	deferSharedWalletPoolTransition(&cfg.Strategies[0], errors.New("open position blocks the pool transition"))
	p := buildSettingsProjection(cfg, cfg.Strategies[0])
	if !p.Sizing.SharedWalletDeferred || !p.Risk.Paused || p.Provenance["risk.paused"] != settingsProvenanceRetained {
		t.Fatalf("a deferred shared-wallet transition must be recorded as a retained manage-only mode, got %+v %v", p.Sizing, p.Provenance)
	}

	h := sjStart(t, dir, cfgPath)
	h.runCycle()
	h.cfg.Strategies[0].Capital = 1234
	h.runCycle()
	if got := sjCauses(t, db, "hl-a"); len(got) != 2 || got[1] != "runtime_capital_resolution" {
		t.Fatalf("a runtime change before dispatch must be captured as a revision, got %v", got)
	}
	b := sjBoundaries(t, db, "hl-a")
	if len(b) != 2 || b[1].Extends || b[1].Revision != 2 {
		t.Fatalf("the captured change must start a new segment under the new revision, got %+v", b)
	}

	h.cycle++
	plan := h.j.prepareCycle(h.cfg, h.cfg.Strategies, h.state, h.cycle)
	h.cfg.Strategies[0].Capital = 4321
	plan2 := h.j.prepareCycle(h.cfg, h.cfg.Strategies, h.state, h.cycle)
	plan.releaseUnused()
	out := h.store.SaveAllCycle(h.state, plan2.probe)
	plan2.finish(out)
	h.j.captureRuntime(h.cfg, "runtime_change")
	h.settle()
	if got := sjGapReasons(t, db, "hl-a"); !sjContains(got, settingsGapMidCycleChange) {
		t.Fatalf("a change after adoption and before the save must leave the interval unverified, got %v", got)
	}
	if got := sjBoundaries(t, db, "hl-a"); len(got) != 2 {
		t.Fatalf("an unverified interval must append no boundary, got %d", len(got))
	}
	if got := sjCauses(t, db, "hl-a"); got[len(got)-1] != "runtime_change" {
		t.Fatalf("the change must then be adopted as a revision, got %v", got)
	}
	h.stop()
}

func TestSettingsJournalSealsPerFileAndRefusesUnprovenCoverage(t *testing.T) {
	sjSetSource(t, sjTestCommit)
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	primary := filepath.Join(dir, "state.db")
	lab := filepath.Join(dir, "lab.db")
	root := map[string]interface{}{"paper_sources": []map[string]interface{}{{"id": "lab", "db_file": lab}}}
	sjWriteConfig(t, cfgPath, dir, root, sjStrategy("hl-a", 1000, nil), sjStrategy("hl-lab", 800, map[string]interface{}{"paper_source": "lab"}))

	h := sjStart(t, dir, cfgPath)
	h.runCycle()
	failRole := storageRole("")
	for _, spec := range h.store.layout.Files {
		if spec.Canonical == lab || spec.Path == lab {
			failRole = spec.Role
		}
	}
	if failRole == "" {
		t.Fatalf("no role for the lab file in %+v", h.store.layout.Files)
	}
	storeCommitHook = func(role storageRole) error {
		if role == failRole {
			return errors.New("injected commit failure")
		}
		return nil
	}
	out := h.runCycle()
	storeCommitHook = nil
	failed := 0
	for _, err := range out {
		if err != nil {
			failed++
		}
	}
	if failed == 0 {
		t.Fatal("the injected commit failure did not fail the lab save")
	}
	if a := sjBoundaries(t, primary, "hl-a"); len(a) != 2 || !a[1].Extends {
		t.Fatalf("the healthy file must keep sealing while another file fails, got %+v", a)
	}
	if lb := sjBoundaries(t, lab, "hl-lab"); len(lb) != 1 {
		t.Fatalf("the failed save must not seal a boundary, got %+v", lb)
	}
	if got := sjGapReasons(t, lab, "hl-lab"); !sjContains(got, settingsGapSaveFailed) {
		t.Fatalf("the failed save must record its gap, got %v", got)
	}
	if v := h.j.strategyView("hl-lab"); v.OpenSegment != nil || v.LastGap == nil || v.LastGap.Reason != settingsGapSaveFailed || v.LastSealed == nil || v.LastSealed.BoundarySeq != 1 {
		t.Fatalf("status must show the last proven boundary and the gap reason, got %+v", v)
	}

	h.runCycle()
	lb := sjBoundaries(t, lab, "hl-lab")
	if len(lb) != 2 || lb[1].Extends || lb[1].Anchor.Status == "" {
		t.Fatalf("after a failed save a new segment must start with its own anchor, got %+v", lb)
	}

	settingsJournalFault = func(point string, role storageRole) error {
		if point == "append" && role == failRole {
			return errors.New("injected append failure")
		}
		return nil
	}
	out = h.runCycle()
	settingsJournalFault = func(string, storageRole) error { return nil }
	for p, err := range out {
		if err != nil {
			t.Fatalf("a journal append failure must leave the save outcome alone, %s: %v", partitionLabel(p), err)
		}
	}
	if v := h.j.strategyView("hl-lab"); v.OpenSegment != nil || v.LastGap == nil || v.LastGap.Reason != settingsGapAppendFailed {
		t.Fatalf("a failed append must close evidence at the last proven boundary, got %+v", v)
	}
	h.runCycle()
	lb = sjBoundaries(t, lab, "hl-lab")
	if last := lb[len(lb)-1]; last.Extends {
		t.Fatalf("a later append cannot extend through the failed append, got %+v", lb)
	}
	if got := sjGapReasons(t, lab, "hl-lab"); !sjContains(got, settingsGapAppendFailed) {
		t.Fatalf("the append failure gap must persist once appends recover, got %v", got)
	}

	h.j.cmu.Lock()
	h.j.seq["hl-a"]++
	h.j.cmu.Unlock()
	h.runCycle()
	a := sjBoundaries(t, primary, "hl-a")
	if a[len(a)-1].Extends {
		t.Fatalf("a dropped input must break continuity, got %+v", a)
	}
	if got := sjGapReasons(t, primary, "hl-a"); !sjContains(got, settingsGapDroppedInput) {
		t.Fatalf("the dropped input must be named, got %v", got)
	}

	h.cycle++
	plan := h.j.prepareCycle(h.cfg, h.cfg.Strategies, h.state, h.cycle)
	h.store.SaveAllCycle(h.state, plan.probe)
	plan.releaseUnused()
	before := len(sjBoundaries(t, primary, "hl-a"))
	h.j.closed.Store(true)
	h.crash()

	h = sjStart(t, dir, cfgPath)
	if got := len(sjBoundaries(t, primary, "hl-a")); got != before {
		t.Fatalf("a crash between save and seal must not seal that save, got %d boundaries, want %d", got, before)
	}
	v := h.j.strategyView("hl-a")
	if v.LastGap == nil || v.LastGap.Reason != settingsJournalGapRestart || v.LastGap.Cause != settingsJournalCauseUnknown {
		t.Fatalf("a crash must surface as a restart with an unknown cause, got %+v", v.LastGap)
	}
	h.runCycle()
	if a := sjBoundaries(t, primary, "hl-a"); a[len(a)-1].Extends {
		t.Fatal("the first boundary after a crash must start a fresh segment")
	}
	hist, code, reason := h.j.history("hl-a", 100)
	if hist == nil {
		t.Fatalf("history read failed: %d %s", code, reason)
	}
	sawUnknown := false
	for _, g := range hist.Gaps {
		if g.Reason == settingsJournalGapRestart && g.Cause == settingsJournalCauseUnknown {
			sawUnknown = true
		}
	}
	if !sawUnknown {
		t.Fatalf("the derived history must report the crash restart cause as unknown, got %+v", hist.Gaps)
	}

	h.j.beginAdoption()
	if plan := h.j.prepareCycle(h.cfg, h.cfg.Strategies, h.state, h.cycle+1); plan != nil {
		t.Fatal("a cycle save during unresolved adoption must not certify a boundary")
	}
	if snap := h.j.Snapshot(); snap.Coherent || snap.Reason != settingsGapAdoptionPending {
		t.Fatalf("a snapshot during adoption must not be coherent, got %+v", snap)
	}
	sealed := h.j.Snapshot().Strategies["hl-a"].LastSealed
	if sealed == nil {
		t.Fatal("a previously sealed boundary must stay readable during adoption")
	}
	if err := h.j.VerifySealedBoundary("hl-a", *sealed); err != nil {
		t.Fatalf("the sealed boundary must verify against the state file: %v", err)
	}
	forged := *sealed
	forged.RecordDigest = strings.Repeat("0", 64)
	if err := h.j.VerifySealedBoundary("hl-a", forged); err == nil {
		t.Fatal("a stale or forged binding must be refused")
	}
	h.j.finishAdoption(h.cfg, false)
	h.stop()

	sjSetSource(t, "")
	h = sjStart(t, dir, cfgPath)
	before = len(sjBoundaries(t, primary, "hl-a"))
	h.runCycle()
	h.runCycle()
	if got := len(sjBoundaries(t, primary, "hl-a")); got != before {
		t.Fatalf("an unknown source must not seal coverage, got %d boundaries, want %d", got, before)
	}
	if got := sjGapReasons(t, primary, "hl-a"); !sjContains(got, settingsGapUnknownSource) {
		t.Fatalf("the unknown source must be the gap reason, got %v", got)
	}
	h.stop()
}

func TestSettingsJournalAppendOnlyOwnershipAndInspection(t *testing.T) {
	sjSetSource(t, sjTestCommit)
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	db := filepath.Join(dir, "state.db")
	lab := filepath.Join(dir, "lab.db")
	root := map[string]interface{}{"paper_sources": []map[string]interface{}{{"id": "lab", "db_file": lab}}}
	sjWriteConfig(t, cfgPath, dir, root, sjStrategy("hl-a", 1000, nil), sjStrategy("hl-b", 700, nil))
	h := sjStart(t, dir, cfgPath)
	h.runCycle()
	h.stop()

	raw := sjOpenJournal(t, db)
	for _, stmt := range []string{
		"UPDATE settings_journal_revisions SET cause = 'forged'",
		"DELETE FROM settings_journal_boundaries",
		"DELETE FROM settings_journal_owners",
		"UPDATE settings_journal_meta SET value = 'x' WHERE key = 'file_id'",
		"INSERT OR REPLACE INTO settings_journal_revisions (owner_key, revision_seq, run_id, generation, adopted_at, cause, projection_version, source_commit, projection_digest, projection_json, record_digest) SELECT owner_key, revision_seq, run_id, generation, adopted_at, 'forged', projection_version, source_commit, projection_digest, projection_json, record_digest FROM settings_journal_revisions LIMIT 1",
	} {
		if _, err := raw.Exec(stmt); err == nil || !strings.Contains(err.Error(), "append-only") {
			t.Fatalf("%q must fail as append-only, got %v", stmt, err)
		}
	}
	raw.Close()

	sjWriteConfig(t, cfgPath, dir, root, sjStrategy("hl-a", 1000, nil))
	h = sjStart(t, dir, cfgPath)
	h.runCycle()
	if n := sjCount(t, db, "settings_journal_boundaries", "hl-b"); n != 1 {
		t.Fatalf("orphan pruning must retain the removed strategy's rows, got %d", n)
	}
	h.j.retire(h.cfg.Strategies[0], "removed")
	h.settle()
	h.stop()
	if n := sjCount(t, db, "settings_journal_revisions", "hl-a"); n != 1 {
		t.Fatalf("supported removal must retain history, got %d", n)
	}

	sjWriteConfig(t, cfgPath, dir, root, sjStrategy("hl-a", 1000, nil), sjStrategy("hl-b", 700, nil))
	h = sjStart(t, dir, cfgPath)
	h.runCycle()
	if n := sjCount(t, db, "settings_journal_owners", "hl-a"); n != 2 {
		t.Fatalf("a removed and re-added identity must start a new incarnation, got %d owners", n)
	}
	if n := sjCount(t, db, "settings_journal_owners", "hl-b"); n != 2 {
		t.Fatalf("an identity absent at startup and reused later must start a new incarnation, got %d owners", n)
	}
	vb := h.j.strategyView("hl-b")
	if vb.OwnerBinding == "continued" || vb.LastSealed != nil && vb.LastSealed.RunID != h.j.runID {
		t.Fatalf("a reused identity must not claim the prior owner's history, got %+v", vb)
	}
	h.stop()

	sjWriteConfig(t, cfgPath, dir, root, sjStrategy("hl-a", 1000, nil), sjStrategy("hl-b", 700, map[string]interface{}{"paper_source": "lab"}))
	h = sjStart(t, dir, cfgPath)
	h.runCycle()
	if n := sjCount(t, lab, "settings_journal_boundaries", "hl-b"); n != 1 {
		t.Fatalf("a reassigned strategy must write only to its new owning file, got %d", n)
	}
	vb = h.j.strategyView("hl-b")
	if vb.Role == string(storageRolePrimary) || vb.OwnerBinding == "continued" {
		t.Fatalf("a reassignment must bind a new physical owner, got %+v", vb)
	}
	h.stop()

	cfg := sjLoad(t, cfgPath)
	si, err := inspectStorageLayoutForConfig(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	addSettingsJournalInspection(&si, cfg, openStateDBInspect)
	found := false
	for _, fi := range si.Files {
		if fi.SettingsJournal == nil || !fi.SettingsJournal.Present {
			t.Fatalf("inspection must report the journal of %s, got %+v", fi.Role, fi.SettingsJournal)
		}
		for _, o := range fi.SettingsJournal.Owners {
			if o.StorageID == "hl-b" && filepath.Base(fi.Canonical) == filepath.Base(lab) && o.ProcessID == "hl-b" && o.Boundaries == 1 {
				found = true
			}
		}
		if fi.SettingsJournal.RowTotals["settings_journal_boundaries"] == 0 {
			t.Fatalf("inspection must report row totals, got %+v", fi.SettingsJournal.RowTotals)
		}
	}
	if !found {
		t.Fatalf("inspection must name the physical owner of hl-b in the lab file: %+v", si.Files)
	}
	if !strings.Contains(formatStorageInspection(si), "settings journal: file") {
		t.Fatal("the text report must show the journal")
	}
}

func TestSettingsJournalReadOnlyPathsAppendNothing(t *testing.T) {
	sjSetSource(t, sjTestCommit)
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	db := filepath.Join(dir, "state.db")
	sjWriteConfig(t, cfgPath, dir, nil, sjStrategy("hl-a", 1000, nil))

	cfg := sjLoad(t, cfgPath)
	layout, _ := resolveStorageLayout(cfg)
	ident, _ := buildStorageIdentityMap(cfg, layout)
	store, err := OpenStateStore(layout, ident)
	if err != nil {
		t.Fatal(err)
	}
	state := NewAppState()
	state.Strategies["hl-a"] = NewStrategyState(cfg.Strategies[0])
	store.SaveAll(state)
	store.Close()
	if got := sjTotals(t, db); got["settings_journal_meta"] != -1 {
		t.Fatalf("a file the journal never opened must have no journal tables, got %v", got)
	}
	si, err := inspectStorageLayoutForConfig(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	addSettingsJournalInspection(&si, cfg, openStateDBInspect)
	if sj := si.Files[0].SettingsJournal; sj == nil || sj.Present || sj.Error != "" || !si.OK() {
		t.Fatalf("a file without journal tables is valid and reports an absent journal, got %+v %v", sj, si.Rejections)
	}

	h := sjStart(t, dir, cfgPath)
	h.runCycle()
	h.stop()
	before := sjTotals(t, db)

	ro, err := openToolStateStoreReadOnly(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, err := prepareStartupStateReport(cfg, ro, false); err != nil {
		t.Fatal(err)
	}
	if j := startSettingsJournal(ro, "read-only-run"); j.files[storageRolePrimary].isAvailable() {
		t.Fatal("a read-only store must never open a writable journal")
	} else {
		j.adoptStartup(cfg, map[string]bool{"hl-a": true})
		j.close()
	}
	ro.Close()

	tool, err := openToolStateStoreReadOnly(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadStateWithStore(cfg, tool); err != nil {
		t.Fatal(err)
	}
	tool.Close()

	si, err = inspectStorageLayoutForConfig(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	addSettingsJournalInspection(&si, cfg, openStateDBInspect)
	if after := sjTotals(t, db); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Fatalf("read-only startup, reports and inspection must append no journal rows: before %v after %v", before, after)
	}
}

func TestSettingsJournalFailuresLeaveTradingOperational(t *testing.T) {
	sjSetSource(t, sjTestCommit)
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	db := filepath.Join(dir, "state.db")
	sjWriteConfig(t, cfgPath, dir, nil, sjStrategy("hl-a", 1000, nil))

	settingsJournalFault = func(point string, role storageRole) error {
		if point == "init" || point == "inspect" {
			return errors.New("injected journal failure")
		}
		return nil
	}
	h := sjStart(t, dir, cfgPath)
	if h.j.files[storageRolePrimary].isAvailable() {
		t.Fatal("the injected initialization failure must leave the journal unavailable")
	}
	if v := h.j.strategyView("hl-a"); v.Available || v.Unavailable == "" {
		t.Fatalf("status must name the unavailable journal, got %+v", v)
	}
	for p, err := range h.runCycle() {
		if err != nil {
			t.Fatalf("the cycle save must keep its normal outcome, %s: %v", partitionLabel(p), err)
		}
	}
	if h.store.persistenceHoldsPartition(defaultPaperPartition) {
		t.Fatal("a journal failure must not raise a persistence hold")
	}
	if err := h.reload(func(p string) { sjWriteConfig(t, p, dir, nil, sjStrategy("hl-a", 1200, nil)) }); err != nil {
		t.Fatalf("an accepted reload must complete with the journal down: %v", err)
	}
	if h.state.Strategies["hl-a"].Cash != 1200 {
		t.Fatalf("the reload must apply its normal cash change, got %v", h.state.Strategies["hl-a"].Cash)
	}
	h.runCycle()
	cfg := sjLoad(t, cfgPath)
	si, err := inspectStorageLayoutForConfig(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	addSettingsJournalInspection(&si, cfg, openStateDBInspect)
	if !si.OK() || si.Files[0].SettingsJournal == nil || si.Files[0].SettingsJournal.Error == "" {
		t.Fatalf("an inspection failure must report unavailable and keep the ownership verdict, got %+v %v", si.Files[0].SettingsJournal, si.Rejections)
	}
	settingsJournalFault = func(string, storageRole) error { return nil }
	h.stop()
	if got := sjTotals(t, db); got["settings_journal_meta"] != -1 {
		t.Fatalf("a failed initialization must write nothing, got %v", got)
	}

	h = sjStart(t, dir, cfgPath)
	h.runCycle()
	var wg sync.WaitGroup
	stopReads := make(chan struct{})
	var incoherentDuringAdoption, reads int
	var rmu sync.Mutex
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stopReads:
				return
			default:
			}
			snap := h.j.Snapshot()
			v := h.j.strategyView("hl-a")
			rmu.Lock()
			reads++
			if snap.Reason == settingsGapAdoptionPending {
				incoherentDuringAdoption++
				if snap.Coherent || snap.Strategies["hl-a"].OpenSegment != nil {
					panic(fmt.Sprintf("adoption snapshot exposed mixed data: %+v", snap))
				}
			}
			if v.RevisionStatus != "current" && v.OpenSegment != nil {
				panic(fmt.Sprintf("a pending view exposed an open segment: %+v", v))
			}
			rmu.Unlock()
		}
	}()
	h.j.beginAdoption()
	if v := h.j.strategyView("hl-a"); v.RevisionStatus != settingsGapAdoptionPending || v.OpenSegment != nil {
		t.Fatalf("status during adoption must withhold the open segment, got %+v", v)
	}
	time.Sleep(20 * time.Millisecond)
	h.reload(func(p string) { sjWriteConfig(t, p, dir, nil, sjStrategy("hl-a", 900, nil)) })
	time.Sleep(10 * time.Millisecond)
	close(stopReads)
	wg.Wait()
	if reads == 0 || incoherentDuringAdoption == 0 {
		t.Fatalf("the concurrent reader must have observed the adoption window, reads=%d during=%d", reads, incoherentDuringAdoption)
	}

	h.runCycle()
	if v := h.j.strategyView("hl-a"); v.OpenSegment == nil {
		t.Fatalf("a proven cycle after the reload must reopen coverage, got %+v", v)
	}
	h.cycle++
	h.j.captureRuntime(h.cfg, "runtime_capital_resolution")
	plan := h.j.prepareCycle(h.cfg, h.cfg.Strategies, h.state, h.cycle)
	out := h.store.SaveAllCycle(h.state, plan.probe)
	tx := sjHoldJournal(t, db)
	start := time.Now()
	plan.finish(out)
	h.settle()
	elapsed := time.Since(start)
	tx.Rollback()
	if elapsed > settingsJournalAppendTimeout+2*time.Second {
		t.Fatalf("a journal write under contention must stay bounded, took %v", elapsed)
	}
	if v := h.j.strategyView("hl-a"); v.LastGap == nil || v.LastGap.Reason != settingsGapAppendFailed {
		t.Fatalf("a journal timeout under contention must leave a gap, got %+v", v.LastGap)
	}
	for p, err := range out {
		if err != nil {
			t.Fatalf("contention on the journal must leave the save alone, %s: %v", partitionLabel(p), err)
		}
	}

	h.runCycle()
	sdb := h.store.file(storageRolePrimary)
	jf := h.j.files[storageRolePrimary]
	probeRow := func(seq int64) settingsJournalRow {
		return newSettingsJournalRow("settings_journal_gaps", map[string]interface{}{
			"owner_key": "contention-probe", "run_id": h.j.runID, "gap_seq": seq, "at": formatTime(time.Now().UTC()),
			"reason": "probe", "last_boundary_seq": int64(0), "detail": "",
		})
	}
	trade, err := sdb.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	var cycles int64
	if err := trade.QueryRow("SELECT COUNT(*) FROM app_state").Scan(&cycles); err != nil {
		t.Fatal(err)
	}
	appendDone := make(chan error, 1)
	go func() { appendDone <- jf.append([]settingsJournalRow{probeRow(1)}) }()
	select {
	case err := <-appendDone:
		if err != nil {
			t.Fatalf("a journal append must commit beside an open trading transaction: %v", err)
		}
	case <-time.After(settingsJournalAppendTimeout + time.Second):
		t.Fatal("a journal append must not wait for the open trading transaction")
	}
	if _, err := trade.Exec("INSERT INTO app_state (id, cycle_count, last_cycle, last_leaderboard_post_date, last_leaderboard_summaries, last_summary_post) VALUES (1, 0, '', '', '', '') ON CONFLICT(id) DO UPDATE SET cycle_count = cycle_count"); err != nil {
		t.Fatalf("a read-then-write trading transaction must not fail because of a journal append: %v", err)
	}
	if err := trade.Commit(); err != nil {
		t.Fatalf("a read-then-write trading transaction must commit beside a journal append: %v", err)
	}

	h.cycle++
	h.j.captureRuntime(h.cfg, "runtime_capital_resolution")
	plan1 := h.j.prepareCycle(h.cfg, h.cfg.Strategies, h.state, h.cycle)
	out1 := h.store.SaveAllCycle(h.state, plan1.probe)
	entered := make(chan struct{})
	storeCommitHook = func(role storageRole) error {
		storeCommitHook = nil
		close(entered)
		time.Sleep(settingsJournalAppendTimeout + 500*time.Millisecond)
		return nil
	}
	h.cycle++
	plan2 := h.j.prepareCycle(h.cfg, h.cfg.Strategies, h.state, h.cycle)
	saveDone := make(chan map[RiskPartition]error, 1)
	go func() { saveDone <- h.store.SaveAllCycle(h.state, plan2.probe) }()
	<-entered
	start = time.Now()
	plan1.finish(out1)
	h.settle()
	elapsed = time.Since(start)
	if elapsed > settingsJournalAppendTimeout {
		t.Fatalf("a held save connection must not delay a journal append, took %v", elapsed)
	}
	if v := h.j.strategyView("hl-a"); v.OpenSegment == nil {
		t.Fatalf("a held save connection must not break the segment, got %+v", v.LastGap)
	}
	out2 := <-saveDone
	for p, err := range out2 {
		if err != nil {
			t.Fatalf("a journal append waiting on the save must leave the save outcome alone, %s: %v", partitionLabel(p), err)
		}
	}
	plan2.finish(out2)
	h.settle()

	cash := h.state.Strategies["hl-a"].Cash
	h.j.noteCash(h.cfg.Strategies[0], "fixed_capital_reload", &cash, cash)
	h.settle()
	var lateAppendErr error
	lateBlocked := false
	lateDone := make(chan struct{})
	storeCommitHook = func(role storageRole) error {
		storeCommitHook = nil
		go func() {
			lateAppendErr = jf.append([]settingsJournalRow{probeRow(2)})
			close(lateDone)
		}()
		select {
		case <-lateDone:
		case <-time.After(settingsJournalAppendTimeout):
			lateBlocked = true
		}
		return nil
	}
	h.cycle++
	h.j.captureRuntime(h.cfg, "runtime_capital_resolution")
	plan3 := h.j.prepareCycle(h.cfg, h.cfg.Strategies, h.state, h.cycle)
	out3 := h.store.SaveAllCycle(h.state, plan3.probe)
	for p, err := range out3 {
		if err != nil {
			t.Fatalf("an append pending at the save commit must leave the save alone, %s: %v", partitionLabel(p), err)
		}
	}
	<-lateDone
	if lateAppendErr != nil {
		t.Fatalf("the append pending at the save commit must commit after the pin: %v", lateAppendErr)
	}
	if lateBlocked {
		t.Fatal("a journal append started inside the cycle save must not wait for the save")
	}
	if plan3.input.Views[storageRolePrimary] == nil {
		t.Fatalf("an append pending at the save commit must not stop the pin, got reason %q", plan3.input.ViewReason[storageRolePrimary])
	}
	plan3.finish(out3)
	h.settle()
	if v := h.j.strategyView("hl-a"); v.OpenSegment == nil || v.OpenSegment.Anchor != settingsJournalAnchorProven {
		t.Fatalf("the segment that starts at a save with a pending append must carry a proven anchor, got %+v", v.OpenSegment)
	}
	h.stop()
}

func TestSettingsJournalCashAnchorsAndLedgerLineage(t *testing.T) {
	sjSetSource(t, sjTestCommit)
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	db := filepath.Join(dir, "state.db")
	sjWriteConfig(t, cfgPath, dir, nil, sjStrategy("hl-a", 1000, nil))

	h := sjStart(t, dir, cfgPath)
	RecordTrade(h.state.Strategies["hl-a"], Trade{Timestamp: time.Now().UTC().Add(-time.Hour), StrategyID: "hl-a", Symbol: "BTC", Side: "buy", Quantity: 0.01, Price: 100000, Value: 1000, TradeType: "perps"})
	h.state.Strategies["hl-a"].Cash -= 10
	h.runCycle()
	b := sjBoundaries(t, db, "hl-a")
	if len(b) != 1 || b[0].Anchor.Status != settingsJournalAnchorProven || b[0].Anchor.Ledger == nil || b[0].Anchor.Ledger.Rows != 1 || *b[0].Anchor.Cash != 990 {
		t.Fatalf("the first segment must anchor the saved cash with its ledger cut, got %+v", b)
	}
	cut := *b[0].Anchor.Ledger
	raw, journal := sjOpenRaw(t, db), sjOpenJournal(t, db)
	var events, proven int
	if err := journal.QueryRow(`SELECT COUNT(*), COALESCE(SUM(proven), 0) FROM settings_journal_cash_events WHERE reason = 'new_book_seed'`).Scan(&events, &proven); err != nil {
		t.Fatal(err)
	}
	if events != 1 || proven != 1 {
		t.Fatalf("the startup cash change must bind to the first proven anchor, got events=%d proven=%d", events, proven)
	}

	if err := h.reload(func(p string) { sjWriteConfig(t, p, dir, nil, sjStrategy("hl-a", 1500, nil)) }); err != nil {
		t.Fatal(err)
	}
	h.runCycle()
	var before, after float64
	var bound int64
	if err := journal.QueryRow(`SELECT before_cash, after_cash, bound_boundary_seq, proven FROM settings_journal_cash_events WHERE reason = 'fixed_capital_reload'`).Scan(&before, &after, &bound, &proven); err != nil {
		t.Fatalf("the fixed-capital reload must record a cash event: %v", err)
	}
	b = sjBoundaries(t, db, "hl-a")
	last := b[len(b)-1]
	if before != 990 || after != 1490 || proven != 1 || bound != last.Seq || last.Extends || *last.Anchor.Cash != 1490 {
		t.Fatalf("the reload cash change must bind to the anchor of the new segment, got before=%v after=%v bound=%d proven=%d last=%+v", before, after, bound, proven, last)
	}

	view := func() *settingsJournalPinnedView {
		conn, err := h.j.files[storageRolePrimary].pins.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		tx, err := conn.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		return &settingsJournalPinnedView{conn: conn, tx: tx, pinnedAt: time.Now()}
	}
	v := view()
	_, now, why := anchorFromView(t.Context(), v, "hl-a", cut.EffectiveCutoff)
	v.release()
	if why != "" || now.Digest != last.Anchor.Ledger.Digest {
		t.Fatalf("an unchanged ledger must reproduce the anchor digest, got %v %+v", why, now)
	}
	if _, err := raw.Exec(`UPDATE trades SET realized_pnl = 7 WHERE strategy_id = 'hl-a'`); err != nil {
		t.Fatal(err)
	}
	v = view()
	_, corrected, _ := anchorFromView(t.Context(), v, "hl-a", cut.EffectiveCutoff)
	v.release()
	if corrected.Digest == last.Anchor.Ledger.Digest {
		t.Fatal("an existing-row correction must change the ledger digest, so stale cash evidence cannot verify")
	}
	backdated := time.Now().UTC().Add(-48 * time.Hour)
	if _, err := raw.Exec(`INSERT INTO trades (strategy_id, timestamp, symbol, side, quantity, price, value, trade_type) VALUES ('hl-a', ?, 'BTC', 'funding', 0, 0, -3, 'funding')`, formatTime(backdated)); err != nil {
		t.Fatal(err)
	}
	var late int
	if err := raw.QueryRow(`SELECT COUNT(*) FROM trades WHERE strategy_id = 'hl-a' AND rowid > ? AND timestamp < ?`, last.Anchor.Ledger.MaxRowID, last.Anchor.Ledger.EffectiveCutoff).Scan(&late); err != nil {
		t.Fatal(err)
	}
	if late != 1 {
		t.Fatalf("a late backdated posting must be detectable against the anchor's cut, got %d", late)
	}
	var inCut int
	if err := raw.QueryRow(`SELECT COUNT(*) FROM trades WHERE strategy_id = 'hl-a' AND rowid <= ?`, last.Anchor.Ledger.MaxRowID).Scan(&inCut); err != nil {
		t.Fatal(err)
	}
	if inCut != int(last.Anchor.Ledger.Rows) {
		t.Fatalf("every ledger row already in the anchor cash must sit inside the cut so replay never counts it twice, got %d of %d", inCut, last.Anchor.Ledger.Rows)
	}

	jf := h.j.files[storageRolePrimary]
	w, err := h.store.primary().db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	wtx, err := w.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wtx.Exec(`UPDATE app_state SET cycle_count = cycle_count + 1 WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	var dv0 int64
	if err := wtx.QueryRow("PRAGMA data_version").Scan(&dv0); err != nil {
		t.Fatal(err)
	}
	if err := wtx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`UPDATE app_state SET cycle_count = cycle_count + 1 WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	if pinned, reason := jf.pinAfterCommit(w, dv0, nil); pinned != nil || reason != "intervening_commit" {
		pinned.release()
		t.Fatalf("a write on another connection between the save and the pin must defeat the proof, got %q", reason)
	}
	w.Close()

	storeCommitHook = func(storageRole) error { return errors.New("injected commit failure") }
	h.state.Strategies["hl-a"].Cash += 5
	h.j.noteCash(h.cfg.Strategies[0], "startup_cash_clamp", nil, h.state.Strategies["hl-a"].Cash)
	h.runCycle()
	storeCommitHook = nil
	if err := journal.QueryRow(`SELECT proven FROM settings_journal_cash_events WHERE reason = 'startup_cash_clamp'`).Scan(&proven); err != nil || proven != 0 {
		t.Fatalf("a cash event affected by a failed save must stay unproven, got proven=%d err=%v", proven, err)
	}
	h.stop()
}

func TestSettingsJournalKeepsCredentialsOutOfEvidence(t *testing.T) {
	sjSetSource(t, sjTestCommit)
	const sentinel = "SENTINEL-CREDENTIAL-9f1c"
	const tokenSentinel = "SENTINEL-TOKEN-77ab"
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	db := filepath.Join(dir, "state.db")
	sjWriteConfig(t, cfgPath, dir, nil, sjStrategy("hl-a", 1000, nil))
	t.Setenv("HYPERLIQUID_SECRET_KEY", sentinel)

	h := sjStart(t, dir, cfgPath)
	h.cfg.StatusToken = tokenSentinel
	sc := &h.cfg.Strategies[0]
	sc.OpenStrategy.Params = map[string]interface{}{"api_key": sentinel, "lookback": 20.0, "note": "contains " + sentinel + " in free text", "nested": map[string]interface{}{"secret": sentinel}}
	sc.Args = append(sc.Args, "--token="+tokenSentinel, "--label="+sentinel+"/with spaces")
	h.runCycle()
	h.runCycle()

	var mu sync.RWMutex
	server := NewStatusServer(h.state, &mu, tokenSentinel, h.cfg.Strategies, h.store)
	mids := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "{}") }))
	defer mids.Close()
	savedURL := hlMainnetURL
	hlMainnetURL = mids.URL
	defer func() { hlMainnetURL = savedURL }()
	server.settingsJournal = h.j
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/status", nil)
	req.Header.Set("Authorization", "Bearer "+tokenSentinel)
	server.handleStatus(rec, req)
	body := rec.Body.String()
	if !strings.Contains(body, `"settings_journal"`) {
		t.Fatalf("status must carry the journal metadata, got %s", body)
	}
	hist := httptest.NewRecorder()
	hreq := httptest.NewRequest(http.MethodGet, "/status/settings-journal?strategy=hl-a&limit=5", nil)
	hreq.Header.Set("Authorization", "Bearer "+tokenSentinel)
	server.handleSettingsJournal(hist, hreq)
	if hist.Code != http.StatusOK || !strings.Contains(hist.Body.String(), `"segments"`) {
		t.Fatalf("the bounded history read must succeed, got %d %s", hist.Code, hist.Body.String())
	}
	unauth := httptest.NewRecorder()
	server.handleSettingsJournal(unauth, httptest.NewRequest(http.MethodGet, "/status/settings-journal?strategy=hl-a", nil))
	if unauth.Code != http.StatusUnauthorized {
		t.Fatalf("the history read must require the status token, got %d", unauth.Code)
	}
	h.stop()

	raw := sjOpenJournal(t, db)
	var dump strings.Builder
	for _, tb := range settingsJournalTables {
		rows, err := raw.Query("SELECT * FROM " + tb.name)
		if err != nil {
			t.Fatal(err)
		}
		cols, _ := rows.Columns()
		for rows.Next() {
			vals := make([]interface{}, len(cols))
			ptrs := make([]interface{}, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			for _, v := range vals {
				fmt.Fprintf(&dump, "%v|", v)
			}
		}
		rows.Close()
	}
	for _, s := range []string{sentinel, tokenSentinel} {
		if strings.Contains(dump.String(), s) {
			t.Fatalf("journal rows must never hold the credential sentinel %q", s)
		}
		if strings.Contains(body, s) || strings.Contains(hist.Body.String(), s) {
			t.Fatalf("status must never hold the credential sentinel %q", s)
		}
	}
	if !strings.Contains(dump.String(), "lookback") {
		t.Fatal("the typed projection must still record safe parameters")
	}
}

func TestSettingsJournalDeadlinesKeepTheStateFileConnectionSettings(t *testing.T) {
	sjSetSource(t, sjTestCommit)
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	db := filepath.Join(dir, "state.db")
	sjWriteConfig(t, cfgPath, dir, nil, sjStrategy("hl-a", 1000, nil))
	t.Cleanup(func() { settingsJournalFault = func(string, storageRole) error { return nil } })
	settings := func(sdb *StateDB) (int, int) {
		t.Helper()
		var fk, busy int
		if err := sdb.db.QueryRow("PRAGMA foreign_keys").Scan(&fk); err != nil {
			t.Fatal(err)
		}
		if err := sdb.db.QueryRow("PRAGMA busy_timeout").Scan(&busy); err != nil {
			t.Fatal(err)
		}
		return fk, busy
	}
	positionRows := func(sdb *StateDB, symbol string) int {
		t.Helper()
		var n int
		if err := sdb.db.QueryRow("SELECT COUNT(*) FROM positions WHERE symbol = ?", symbol).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	settingsJournalFault = func(point string, role storageRole) error {
		if point == "init_tx" {
			time.Sleep(settingsJournalInitTimeout + 300*time.Millisecond)
		}
		return nil
	}
	h := sjStart(t, dir, cfgPath)
	if h.j.files[storageRolePrimary].isAvailable() {
		t.Fatal("a schema creation whose deadline ends inside its transaction must leave the journal unavailable")
	}
	sdb := h.store.file(storageRolePrimary)
	if fk, busy := settings(sdb); fk != 1 || busy != stateDBBusyTimeoutMillis {
		t.Fatalf("a schema creation deadline must keep the state file connection settings, got foreign_keys=%d busy_timeout=%d", fk, busy)
	}
	settingsJournalFault = func(string, storageRole) error { return nil }
	h.stop()

	h = sjStart(t, dir, cfgPath)
	h.runCycle()
	sdb = h.store.file(storageRolePrimary)
	jf := h.j.files[storageRolePrimary]
	row := func(seq int64) []settingsJournalRow {
		return []settingsJournalRow{newSettingsJournalRow("settings_journal_gaps", map[string]interface{}{
			"owner_key": "deadline-probe", "run_id": h.j.runID, "gap_seq": seq, "at": formatTime(time.Now().UTC()),
			"reason": "probe", "last_boundary_seq": int64(0), "detail": "",
		})}
	}
	settingsJournalFault = func(point string, role storageRole) error {
		if point == "append_tx" {
			time.Sleep(settingsJournalAppendTimeout + 300*time.Millisecond)
		}
		return nil
	}
	if err := jf.append(row(1)); err == nil {
		t.Fatal("an append whose deadline ends inside its transaction must fail")
	}
	settingsJournalFault = func(string, storageRole) error { return nil }
	if fk, busy := settings(sdb); fk != 1 || busy != stateDBBusyTimeoutMillis {
		t.Fatalf("an append deadline must keep the state file connection settings, got foreign_keys=%d busy_timeout=%d", fk, busy)
	}

	ltx := sjHoldJournal(t, db)
	start := time.Now()
	err := jf.append(row(2))
	waited := time.Since(start)
	ltx.Rollback()
	if err == nil || waited > time.Second {
		t.Fatalf("an append against a write lock held elsewhere must fail within the journal busy limit, got %v after %v", err, waited)
	}
	if fk, busy := settings(sdb); fk != 1 || busy != stateDBBusyTimeoutMillis {
		t.Fatalf("a bounded journal busy wait must restore the state file busy timeout, got foreign_keys=%d busy_timeout=%d", fk, busy)
	}

	conn, err := sdb.db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	discardSettingsJournalWriter(conn)
	if fk, busy := settings(sdb); fk != 1 || busy != stateDBBusyTimeoutMillis {
		t.Fatalf("a replacement state file connection must carry the connection settings, got foreign_keys=%d busy_timeout=%d", fk, busy)
	}

	s := h.state.Strategies["hl-a"]
	s.Positions["BTC"] = &Position{Symbol: "BTC", Quantity: 0.5, InitialQuantity: 0.5, AvgCost: 100, Side: "long", Leverage: 1, OwnerStrategyID: "hl-a", OpenedAt: time.Now().UTC()}
	for i := 0; i < 2; i++ {
		for p, err := range h.runCycle() {
			if err != nil {
				t.Fatalf("a cycle save with an open position must succeed after a journal deadline, %s: %v", partitionLabel(p), err)
			}
		}
		if n := positionRows(sdb, "BTC"); n != 1 {
			t.Fatalf("a cycle save with an open position must leave one positions row, got %d", n)
		}
	}
	delete(s.Positions, "BTC")
	for p, err := range h.runCycle() {
		if err != nil {
			t.Fatalf("a cycle save after the position closed must succeed, %s: %v", partitionLabel(p), err)
		}
	}
	if n := positionRows(sdb, "BTC"); n != 0 {
		t.Fatalf("a cycle save after the position closed must leave no positions row for it, got %d", n)
	}
	h.stop()
}
