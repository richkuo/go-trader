package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

type ctlSpanRow struct {
	RunID       string
	BoundarySeq int64
	SpanSeq     int64
	Partition   string
	Status      string
	Passes      int64
	Breaks      []string
	Controls    map[string]controlAgg
	CoveredFrom string
	CoveredTo   string
	PrevSpan    int64
	PrevSeq     int64
	PrevDigest  string
	Boundary    string
}

func ctlSpans(t *testing.T, path, storageID string) []ctlSpanRow {
	t.Helper()
	db := sjOpenJournal(t, path)
	rows, err := db.Query(`SELECT c.run_id, c.boundary_seq, c.span_seq, c.partition, c.status, c.passes, c.breaks, c.controls,
		c.covered_from, c.covered_to, c.previous_span_seq, c.previous_boundary_seq, c.previous_boundary_digest, c.boundary_digest
		FROM settings_journal_control_spans c JOIN settings_journal_owners o ON o.owner_key = c.owner_key
		WHERE o.storage_strategy_id = ? ORDER BY c.id`, storageID)
	if err != nil {
		t.Fatalf("read control spans: %v", err)
	}
	defer rows.Close()
	var out []ctlSpanRow
	for rows.Next() {
		var r ctlSpanRow
		var breaks, controls string
		if err := rows.Scan(&r.RunID, &r.BoundarySeq, &r.SpanSeq, &r.Partition, &r.Status, &r.Passes, &breaks, &controls,
			&r.CoveredFrom, &r.CoveredTo, &r.PrevSpan, &r.PrevSeq, &r.PrevDigest, &r.Boundary); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(breaks), &r.Breaks); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(controls), &r.Controls); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

func ctlLast(t *testing.T, path, storageID string) ctlSpanRow {
	t.Helper()
	spans := ctlSpans(t, path, storageID)
	if len(spans) == 0 {
		t.Fatalf("%s has no control span", storageID)
	}
	return spans[len(spans)-1]
}

func ctlActed(r ctlSpanRow) []string {
	var out []string
	for _, name := range settingsJournalControls {
		if len(r.Controls[name].Actions) > 0 {
			out = append(out, name)
		}
	}
	return out
}

func ctlRequireClean(t *testing.T, label string, r ctlSpanRow) {
	t.Helper()
	if r.Status != controlSpanComplete || len(r.Breaks) != 0 || r.Passes == 0 || len(ctlActed(r)) != 0 {
		t.Fatalf("%s: want a complete span with no action, got status=%s breaks=%v passes=%d acted=%v", label, r.Status, r.Breaks, r.Passes, ctlActed(r))
	}
	for _, name := range settingsJournalControls {
		if st := r.Controls[name].Status; st != controlOutcomeClear && st != controlOutcomeDisabled && st != controlOutcomeNoOpportunity {
			t.Fatalf("%s: control %s has inadmissible status %q (%v)", label, name, st, r.Controls[name].Reasons)
		}
	}
}

func ctlRequireActed(t *testing.T, label string, r ctlSpanRow, want ...string) {
	t.Helper()
	acted := ctlActed(r)
	for _, w := range want {
		if !sjContains(acted, w) {
			t.Fatalf("%s: control %s must be recorded as acted, got acted=%v controls=%+v", label, w, acted, r.Controls)
		}
	}
}

func (h *sjHarness) noDuePass(mutate func()) {
	h.t.Helper()
	h.j.beginControlPass(h.cfg, h.state)
	h.j.noteControlDue(int(h.cycle))
	if mutate != nil {
		mutate()
	}
}

func ctlConfig(t *testing.T, dir string) string {
	t.Helper()
	cfgPath := filepath.Join(dir, "config.json")
	cb := map[string]interface{}{"circuit_breaker": true}
	alt := map[string]interface{}{"paper_source": "alt"}
	sjWriteConfig(t, cfgPath, dir, map[string]interface{}{
		"paper_sources":  []map[string]interface{}{{"id": "alt", "db_file": filepath.Join(dir, "alt.db")}},
		"portfolio_risk": map[string]interface{}{"max_drawdown_pct": 90},
	}, sjStrategy("hl-a", 1000, cb), sjStrategy("hl-b", 1000, cb), sjStrategy("hl-c", 1000, alt))
	return cfgPath
}

func TestSettingsJournalControlProofRecordsInterventionsAcrossOwnersAndPartitions(t *testing.T) {
	sjCoalesce(t, 0)
	sjSetSource(t, sjTestCommit)
	dir := t.TempDir()
	cfgPath := ctlConfig(t, dir)
	h := sjStart(t, dir, cfgPath)
	defer h.stop()
	h.observe = true
	primary := filepath.Join(dir, "state.db")
	alt := filepath.Join(dir, "alt.db")

	for i := 0; i < 3; i++ {
		h.runCycle()
	}
	for _, id := range []string{"hl-a", "hl-b"} {
		spans := ctlSpans(t, primary, id)
		if len(spans) != 3 || spans[0].SpanSeq != 1 || spans[2].SpanSeq != 3 {
			t.Fatalf("%s: three seals must write three control spans, got %+v", id, spans)
		}
		for i, s := range spans {
			ctlRequireClean(t, id, s)
			if i > 0 && (s.PrevSpan != spans[i-1].SpanSeq || s.PrevSeq != spans[i-1].BoundarySeq || s.PrevDigest != spans[i-1].Boundary || s.CoveredFrom != spans[i-1].CoveredTo) {
				t.Fatalf("%s: span %d does not chain to span %d: %+v", id, s.SpanSeq, spans[i-1].SpanSeq, s)
			}
		}
	}
	ctlRequireClean(t, "hl-c", ctlLast(t, alt, "hl-c"))

	a := h.state.Strategies["hl-a"]
	a.Positions["BTC"] = &Position{Symbol: "BTC", Quantity: 1, InitialQuantity: 1, AvgCost: 100, Multiplier: 1, Side: "long", Leverage: 1, OwnerStrategyID: "hl-a"}
	h.prices = map[string]float64{"BTC": 40}
	h.runCycle("hl-a")
	ctlRequireActed(t, "drawdown trip", ctlLast(t, primary, "hl-a"), controlCBDrawdown, controlCBCooldown)

	h.state.Strategies["hl-b"].RiskState.ConsecutiveLosses = 99
	h.runCycle("hl-b")
	bTrip := ctlLast(t, primary, "hl-b")
	ctlRequireActed(t, "loss streak trip", bTrip, controlCBLossStreak, controlCBCooldown)
	if bTrip.Controls[controlCBDrawdown].Counts[controlOutcomeNoOpportunity] == 0 {
		t.Fatalf("hl-b was not due in the drawdown pass, so its drawdown breaker had no opportunity: %+v", bTrip.Controls[controlCBDrawdown])
	}

	for _, id := range []string{"hl-a", "hl-b"} {
		s := h.state.Strategies[id]
		s.RiskState.CircuitBreaker = false
		s.RiskState.CircuitBreakerUntil = time.Time{}
		s.RiskState.ConsecutiveLosses = 0
		delete(s.Positions, "BTC")
	}
	h.prices = nil
	h.runCycle()
	ctlRequireActed(t, "an active cooldown in a pass where the owner was not due", ctlLast(t, primary, "hl-a"), controlCBCooldown)
	h.runCycle()
	ctlRequireClean(t, "hl-a after the breaker cleared", ctlLast(t, primary, "hl-a"))

	h.state.Strategies["hl-c"].RiskState.setPendingCircuitClose("hyperliquid", &PendingCircuitClose{Symbols: []PendingCircuitCloseSymbol{{Symbol: "BTC"}}})
	h.runCycle("hl-c")
	ctlRequireActed(t, "pending breaker close", ctlLast(t, alt, "hl-c"), controlCBPendingClose)
	h.state.Strategies["hl-c"].RiskState.clearPendingCircuitClose("hyperliquid")
	h.runCycle()
	h.runCycle()
	ctlRequireClean(t, "hl-c after the close cleared", ctlLast(t, alt, "hl-c"))

	prs := h.state.partitionRisk(defaultPaperPartition)
	prs.KillSwitchActive = true
	prs.KillSwitchAt = time.Now().UTC()
	addKillSwitchEvent(prs, "triggered", "equity", 95, 1000, 20000, "test latch")
	h.runCycle("hl-a", "hl-c")
	ctlRequireActed(t, "latched partition, due owner", ctlLast(t, primary, "hl-a"), controlKillSwitch)
	ctlRequireClean(t, "a different partition while the default paper partition is latched", ctlLast(t, alt, "hl-c"))

	h.noDuePass(func() {
		res := applyKillSwitchResetReply(h.state, killSwitchResetRequest{
			Code: "c0de", Reply: "reset c0de",
			Prompted: []killSwitchLatchInstance{{Partition: defaultPaperPartition, LatchedAt: prs.KillSwitchAt}},
		}, func(p RiskPartition) error { return h.store.SavePartition(h.state, p) })
		if res.Err != nil {
			t.Fatalf("reset on a no-due pass: %v", res.Err)
		}
	})
	h.runCycle("hl-b")
	bReset := ctlLast(t, primary, "hl-b")
	ctlRequireActed(t, "owner not due at the latch, reset on a no-due pass", bReset, controlKillSwitch, controlKillSwitchReset)
	if bReset.Passes < 3 {
		t.Fatalf("the span must include the latched pass, the no-due reset pass and its own pass, got %d passes", bReset.Passes)
	}
	h.runCycle("hl-c")
	ctlRequireClean(t, "hl-c across the other partition's reset", ctlLast(t, alt, "hl-c"))
	for i := 0; i < 3; i++ {
		h.runCycle()
	}
	if p := h.state.partitionRisk(defaultPaperPartition); p.PeakRebaselinePending || p.KillSwitchActive {
		t.Fatalf("the reset must rebaseline at the next eligible reading, got pending=%t latched=%t", p.PeakRebaselinePending, p.KillSwitchActive)
	}
	ctlRequireClean(t, "hl-a after the rebaseline", ctlLast(t, primary, "hl-a"))

	h.skipRisk = map[string]bool{"hl-a": true}
	h.runCycle("hl-a")
	h.skipRisk = nil
	missing := ctlLast(t, primary, "hl-a")
	for _, name := range []string{controlCBDrawdown, controlDailyLoss, controlPause} {
		if missing.Controls[name].Status != controlOutcomeMissing {
			t.Fatalf("a due owner whose risk check was never observed must report %s missing, got %+v", name, missing.Controls[name])
		}
	}

	if err := h.reload(func(string) {}); err != nil {
		t.Fatal(err)
	}
	h.runCycle()
	if r := ctlLast(t, primary, "hl-a"); !sjContains(r.Breaks, controlBreakReload) || r.Status != controlSpanIncomplete {
		t.Fatalf("a reload inside the span must break it even when the projection is unchanged, got %+v", r)
	}
	h.runCycle()
	ctlRequireClean(t, "hl-a after the reload span", ctlLast(t, primary, "hl-a"))

	for i := 0; i < controlSpanMaxPass+1; i++ {
		h.noDuePass(nil)
	}
	h.runCycle()
	if r := ctlLast(t, primary, "hl-a"); !sjContains(r.Breaks, controlBreakOverflow) {
		t.Fatalf("a span over %d passes must break on overflow, got breaks %v passes %d", controlSpanMaxPass, r.Breaks, r.Passes)
	}

	view := h.j.strategyView("hl-a")
	if view.ControlProof == nil || view.ControlProof.SpanSeq == 0 {
		t.Fatalf("journal health must publish the control proof, got %+v", view.ControlProof)
	}
	si := inspectSettingsJournalPair(h.store.file(storageRolePrimary), h.store.JournalLayout(), storageRolePrimary, nil)
	if si.Controls != "present" || si.RowTotals["settings_journal_control_spans"] == 0 {
		t.Fatalf("read-only inspection must report the control span table, got %+v", si)
	}
	for _, o := range si.Owners {
		if o.ControlSpans == 0 || o.LastControlStatus == "" {
			t.Fatalf("inspection must count each owner's control spans, got %+v", o)
		}
	}

	runID := h.j.runID
	h.stop()
	h2 := sjStart(t, dir, cfgPath)
	defer h2.stop()
	h2.observe = true
	h2.runCycle()
	first := ctlLast(t, primary, "hl-a")
	if first.RunID == runID || first.SpanSeq != 1 || first.PrevSpan != 0 {
		t.Fatalf("a restart must start a new control chain, got %+v", first)
	}
}

func ctlTradeRows(t *testing.T, path string) string {
	t.Helper()
	db := sjOpenRaw(t, path)
	rows, err := db.Query(`SELECT strategy_id, timestamp, side, quantity, price, realized_pnl, is_close FROM trades ORDER BY rowid`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var b strings.Builder
	for rows.Next() {
		var id, ts, side string
		var qty, px, pnl float64
		var closed int
		if err := rows.Scan(&id, &ts, &side, &qty, &px, &pnl, &closed); err != nil {
			t.Fatal(err)
		}
		b.WriteString(strings.Join([]string{id, ts, side}, "|"))
		b.WriteString("|" + jsonFloat(qty) + "|" + jsonFloat(px) + "|" + jsonFloat(pnl) + "|" + jsonFloat(float64(closed)) + "\n")
	}
	return b.String()
}

func jsonFloat(v float64) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

func TestSettingsJournalControlWriteFailureLeavesTradingUnchanged(t *testing.T) {
	sjCoalesce(t, 0)
	sjSetSource(t, sjTestCommit)
	type run struct {
		h   *sjHarness
		dir string
	}
	start := func() run {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "config.json")
		sjWriteConfig(t, cfgPath, dir, nil, sjStrategy("hl-ev", 1000, map[string]interface{}{"circuit_breaker": true}))
		h := sjStart(t, dir, cfgPath)
		h.observe = true
		return run{h: h, dir: dir}
	}
	clean, faulty := start(), start()
	defer clean.h.stop()
	defer faulty.h.stop()
	var inject bool
	prev := settingsJournalFault
	settingsJournalFault = func(point string, role storageRole) error {
		if inject && point == "append_row:settings_journal_control_spans" {
			return errors.New("injected control proof write failure")
		}
		return nil
	}
	t.Cleanup(func() { settingsJournalFault = prev })

	step := func(r run, fault bool, at time.Time, pnl float64) map[RiskPartition]error {
		lvBookAt(r.h, "hl-ev", at, pnl)
		inject = fault
		out := r.h.runCycle()
		inject = false
		return out
	}
	base := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	for i, pnl := range []float64{5, -2, -3, 4} {
		at := base.Add(time.Duration(i) * time.Hour)
		for _, err := range step(clean, false, at, pnl) {
			if err != nil {
				t.Fatalf("clean save: %v", err)
			}
		}
		for _, err := range step(faulty, i == 2, at, pnl) {
			if err != nil {
				t.Fatalf("a control proof write failure must never fail the state save: %v", err)
			}
		}
	}
	if err := faulty.h.reload(func(p string) {
		sjWriteConfig(t, p, faulty.dir, nil, sjStrategy("hl-ev", 1000, map[string]interface{}{"circuit_breaker": true}))
	}); err != nil {
		t.Fatalf("a reload after the failure must complete: %v", err)
	}

	cDB, fDB := filepath.Join(clean.dir, "state.db"), filepath.Join(faulty.dir, "state.db")
	if a, b := ctlTradeRows(t, cDB), ctlTradeRows(t, fDB); a != b || a == "" {
		t.Fatalf("the durable trade rows must match the run without the fault:\nclean:\n%s\nfaulty:\n%s", a, b)
	}
	cs, fs := clean.h.state.Strategies["hl-ev"], faulty.h.state.Strategies["hl-ev"]
	if cs.Cash != fs.Cash || !reflect.DeepEqual(cs.RiskState.ConsecutiveLosses, fs.RiskState.ConsecutiveLosses) || cs.RiskState.CircuitBreaker != fs.RiskState.CircuitBreaker {
		t.Fatalf("the trading decisions must match the run without the fault: clean %+v faulty %+v", cs.RiskState, fs.RiskState)
	}
	view := faulty.h.j.strategyView("hl-ev")
	if view.ControlProof == nil || view.ControlProof.LostSpans != 1 || view.ControlProof.LastLoss != settingsGapAppendFailed {
		t.Fatalf("journal health must report the lost control span, got %+v", view.ControlProof)
	}
	if !sjContains(sjGapReasons(t, fDB, "hl-ev"), settingsGapAppendFailed) {
		t.Fatalf("the failed append must leave a gap row, got %v", sjGapReasons(t, fDB, "hl-ev"))
	}
	spans := ctlSpans(t, fDB, "hl-ev")
	bounds := sjBoundaries(t, fDB, "hl-ev")
	if len(spans) != 3 || len(bounds) != 3 {
		t.Fatalf("the failed boundary must write neither its boundary nor its span, got %d spans and %d boundaries", len(spans), len(bounds))
	}
	if spans[2].SpanSeq != 4 || spans[2].PrevSpan != 2 {
		t.Fatalf("the span after the failure must show the hole in the chain, got %+v", spans[2])
	}
}

func lvBookAt(h *sjHarness, id string, at time.Time, pnl float64) {
	side := "buy"
	if pnl < 0 {
		side = "sell"
	}
	lvBook(h, id, Trade{Timestamp: at, PositionID: "p-" + at.Format("150405"), Side: side, Quantity: 0.01, Price: 60000, Value: 600, ExchangeFee: 0.1, IsClose: true, RealizedPnL: pnl})
	RecordTradeResult(&h.state.Strategies[id].RiskState, pnl)
}

func ctlCaptureSnapshot(t *testing.T, h *sjHarness, cfgPath string, mutate func(dst string)) string {
	t.Helper()
	out := filepath.Join(t.TempDir(), "snapshot")
	if err := os.MkdirAll(filepath.Join(out, "state"), 0o700); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	now := formatLedgerTimestamp(time.Now().UTC())
	var files []captureManifestFile
	for _, role := range h.store.order {
		sdb := h.store.file(role)
		rel := "state/" + strings.ReplaceAll(string(role), ":", "-") + ".db"
		dst := filepath.Join(out, filepath.FromSlash(rel))
		jplan := planCaptureJournal(h.store.Layout(), role, dst+settingsJournalCompanionSuffix)
		journal := captureManifestJournal{}
		if jplan.Dest != "" {
			if journal, err = captureJournalVacuumInto(string(role), jplan.Source, jplan.Dest); err != nil {
				journal = captureJournalUnavailableOutcome(err)
			}
		}
		if _, err := sjOpenRaw(t, sdb.path).Exec(`VACUUM INTO ?`, dst); err != nil {
			t.Fatalf("copy %s: %v", role, err)
		}
		cp := sjOpenRaw(t, dst)
		if _, err := cp.Exec(`PRAGMA journal_mode=DELETE`); err != nil {
			t.Fatal(err)
		}
		cp.Close()
		if journal, err = bindCaptureJournal(jplan, dst, journal); err != nil {
			t.Fatalf("bind the %s journal: %v", role, err)
		}
		if journal.Status != captureJournalCaptured {
			removeCaptureDestination(dst + settingsJournalCompanionSuffix)
		}
		if mutate != nil && role == storageRolePrimary {
			mutate(dst)
		}
		data, err := os.ReadFile(dst)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(data)
		if journal.Status == captureJournalCaptured {
			copied, err := os.ReadFile(jplan.Dest)
			if err != nil {
				t.Fatal(err)
			}
			journalSum := sha256.Sum256(copied)
			journal.RelativePath, journal.SHA256, journal.Size = rel+settingsJournalCompanionSuffix, hex.EncodeToString(journalSum[:]), int64(len(copied))
		}
		abs, _ := filepath.Abs(sdb.path)
		files = append(files, captureManifestFile{SourceRole: string(role), RelativePath: rel, SHA256: hex.EncodeToString(sum[:]), Size: int64(len(data)),
			SourcePath: abs, SourceCanonicalPath: abs, SourceJournalMode: "wal", CaptureStartedAt: now, CaptureCompletedAt: now,
			IntegrityCheck: "ok", JournalMode: "delete", Attempts: 1, Journal: &journal})
		switch {
		case role == storageRolePrimary:
			doc["db_file"] = rel
		default:
			for _, src := range doc["paper_sources"].([]any) {
				m := src.(map[string]any)
				if paperSourceRole(m["id"].(string)) == role {
					m["db_file"] = rel
				}
			}
		}
	}
	cfgCopy, _ := json.MarshalIndent(doc, "", "  ")
	if err := os.WriteFile(filepath.Join(out, "config.json"), cfgCopy, 0o600); err != nil {
		t.Fatal(err)
	}
	cfgSum := sha256.Sum256(cfgCopy)
	srcSum := sha256.Sum256(raw)
	absCfg, _ := filepath.Abs(cfgPath)
	m := captureManifest{Manifest: captureManifestKind, ManifestVersion: CaptureManifestVersion, StartedAt: now, CompletedAt: now,
		CaptureMethod: captureMethodVacuumInto, Consistency: ledgerCaptureConsistency, Driver: "test", SQLiteVersion: "test",
		SourceConfig: captureSourceConfig{Path: absCfg, SHA256: hex.EncodeToString(srcSum[:])},
		ConfigCopy:   captureFileRef{RelativePath: "config.json", SHA256: hex.EncodeToString(cfgSum[:])}, Files: files,
		JournalSync: &captureJournalSync{Status: journalSyncUnconfirmed, Reason: journalSyncNoEndpoint, RequestedAt: now, CompletedAt: now}}
	blob, _ := json.MarshalIndent(m, "", "  ")
	manifest := filepath.Join(out, ledgerManifestName)
	if err := os.WriteFile(manifest, blob, 0o600); err != nil {
		t.Fatal(err)
	}
	return manifest
}

func TestSettingsJournalControlProofBindsIdenticallyInBothExportPaths(t *testing.T) {
	sjSetSource(t, sjTestCommit)
	dir := t.TempDir()
	cfgPath := ctlConfig(t, dir)
	h := sjStart(t, dir, cfgPath)
	defer h.stop()
	h.observe = true
	for i := 0; i < 3; i++ {
		h.runCycle()
	}
	prs := h.state.partitionRisk(defaultPaperPartition)
	prs.KillSwitchActive = true
	prs.KillSwitchAt = time.Now().UTC()
	h.runCycle("hl-a")
	h.runCycle("hl-b")

	exportOf := func(t *testing.T, path string) (ledgerControlEvidence, ledgerAdoptedEvidence) {
		t.Helper()
		var doc struct {
			Version  int                   `json:"schema_version"`
			Controls ledgerControlEvidence `json:"control_evidence"`
			Adopted  ledgerAdoptedEvidence `json:"adopted_evidence"`
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, &doc); err != nil {
			t.Fatal(err)
		}
		if doc.Version != 6 {
			t.Fatalf("export version %d, want 6", doc.Version)
		}
		return doc.Controls, doc.Adopted
	}
	for _, id := range []string{"hl-a", "hl-b", "hl-c"} {
		sc := h.cfg.Strategies[0]
		for _, s := range h.cfg.Strategies {
			if s.ID == id {
				sc = s
			}
		}
		inproc := filepath.Join(t.TempDir(), id+"-inprocess.json")
		if _, err := exportLedgerInProcess(context.Background(), ledgerInProcessRequest{Store: h.store, Journal: h.j, Config: h.cfg, ConfigPath: cfgPath,
			Partition: partitionFor(sc), StrategyID: id, OutputPath: inproc}); err != nil {
			t.Fatalf("in-process export of %s: %v", id, err)
		}
		manifest := ctlCaptureSnapshot(t, h, cfgPath, nil)
		captured := filepath.Join(t.TempDir(), id+"-capture.json")
		if rc := runLedgerExport([]string{"--manifest", manifest, "--partition", partitionFor(sc).String(), "--strategy", id, "--output", captured}); rc != 0 {
			t.Fatalf("capture export of %s exited %d", id, rc)
		}
		a, _ := exportOf(t, inproc)
		b, _ := exportOf(t, captured)
		if a.Status != ledgerStatusAvailable || a.RowDigests != ledgerJournalRowDigestsOK || len(a.Records) == 0 {
			t.Fatalf("%s: the in-process export must carry digest-verified control records, got %+v", id, a)
		}
		ar, _ := json.Marshal(a.Records)
		br, _ := json.Marshal(b.Records)
		if string(ar) != string(br) || a.Status != b.Status || *a.OwnerKey != *b.OwnerKey {
			t.Fatalf("%s: both export paths must bind the same control records\nin-process: %s\ncapture:    %s", id, ar, br)
		}
		for _, r := range a.Records {
			if r.Binding != ledgerControlBound {
				t.Fatalf("%s: every record must bind its boundary, got %s", id, r.Binding)
			}
		}
	}

	manifest := ctlCaptureSnapshot(t, h, cfgPath, func(dst string) {
		if _, err := sjOpenJournal(t, dst).Exec(`DROP TABLE settings_journal_control_spans`); err != nil {
			t.Fatal(err)
		}
	})
	older := filepath.Join(t.TempDir(), "older.json")
	if rc := runLedgerExport([]string{"--manifest", manifest, "--partition", "paper", "--strategy", "hl-a", "--output", older}); rc != 0 {
		t.Fatalf("a capture made before the control table existed must still export, exit %d", rc)
	}
	ctl, adopted := exportOf(t, older)
	if adopted.Status != ledgerStatusAvailable || len(adopted.Segments) == 0 || len(adopted.CutChecks) == 0 {
		t.Fatalf("an older capture keeps its configuration and cash evidence, got %s segments=%d cut_checks=%d", adopted.Status, len(adopted.Segments), len(adopted.CutChecks))
	}
	if ctl.Status != ledgerStatusUnavailable || ctl.Reason == nil || *ctl.Reason != ledgerControlReasonTableAbsent || len(ctl.Records) != 0 {
		t.Fatalf("an older capture has no control proof, got %+v", ctl)
	}
}
