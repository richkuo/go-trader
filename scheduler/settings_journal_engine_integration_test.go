package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func engExports(t *testing.T, h *sjHarness, cfgPath, id string) (inProcess, captured ledgerEngineEvidence) {
	t.Helper()
	var sc StrategyConfig
	for _, s := range h.cfg.Strategies {
		if s.ID == id {
			sc = s
		}
	}
	read := func(path string) ledgerEngineEvidence {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Engines ledgerEngineEvidence `json:"engine_evidence"`
		}
		if err := json.Unmarshal(data, &doc); err != nil {
			t.Fatal(err)
		}
		return doc.Engines
	}
	dir := t.TempDir()
	out := filepath.Join(dir, "in_process.json")
	if _, err := exportLedgerInProcess(context.Background(), ledgerInProcessRequest{Store: h.store, Journal: h.j, Config: h.cfg, ConfigPath: cfgPath,
		Partition: partitionFor(sc), StrategyID: id, OutputPath: out}); err != nil {
		t.Fatalf("in-process export of %s: %v", id, err)
	}
	capture := filepath.Join(dir, "capture.json")
	if rc := engCapture(t, h, cfgPath, partitionFor(sc).String(), id, capture, nil); rc != 0 {
		t.Fatalf("capture export of %s exited %d", id, rc)
	}
	inProcess, captured = read(out), read(capture)
	a, _ := json.Marshal(inProcess)
	b, _ := json.Marshal(captured)
	if string(a) != string(b) {
		t.Fatalf("%s: both export paths must carry the same engine history\nin-process: %s\ncapture:    %s", id, a, b)
	}
	return inProcess, captured
}

func engCapture(t *testing.T, h *sjHarness, cfgPath, partition, id, out string, mutate func(dst string)) int {
	t.Helper()
	return runLedgerExport([]string{"--manifest", ctlCaptureSnapshot(t, h, cfgPath, mutate), "--partition", partition, "--strategy", id, "--output", out})
}

func engSequence(t *testing.T, ev ledgerEngineEvidence) string {
	t.Helper()
	var out []string
	for _, rec := range ev.Changes {
		var changes []engineChange
		if err := json.Unmarshal([]byte(rec.Row["changes"].(string)), &changes); err != nil {
			t.Fatal(err)
		}
		for _, c := range changes {
			out = append(out, c.Engine)
		}
	}
	return strings.Join(out, ">")
}

func TestLedgerEngineHistorySeparatesOwnersFilesAndRuns(t *testing.T) {
	sjSetSource(t, sjTestCommit)
	dir := t.TempDir()
	cfgPath := ctlConfig(t, dir)
	h := sjStart(t, dir, cfgPath)
	h.observe = true
	h.engine = strategyEngineGo
	h.runCycle()
	h.runCycle()
	h.engine = strategyEnginePython
	h.runCycle("hl-a")
	h.engine = strategyEngineGo
	h.runCycle()
	keys := map[string]bool{}
	for id, want := range map[string]string{"hl-a": "go>python>go", "hl-b": "go", "hl-c": "go"} {
		ev, _ := engExports(t, h, cfgPath, id)
		if got := engSequence(t, ev); ev.Status != ledgerStatusAvailable || got != want || len(ev.Chains) != 1 || !ev.Chains[0].Valid {
			t.Fatalf("%s: want one valid chain with %s, got %s %s %+v", id, want, ev.Status, got, ev.Chains)
		}
		if keys[*ev.OwnerKey] {
			t.Fatalf("%s shares the owner key %s", id, *ev.OwnerKey)
		}
		keys[*ev.OwnerKey] = true
	}
	alt := filepath.Join(dir, "alt.db")
	var primaryRows int
	if err := sjOpenJournal(t, alt).QueryRow(`SELECT COUNT(*) FROM settings_journal_engine_spans WHERE owner_key NOT LIKE '%|hl-c|%'`).Scan(&primaryRows); err != nil || primaryRows != 0 {
		t.Fatalf("the file of a paper source must hold only its own owner, got %d other rows (%v)", primaryRows, err)
	}

	h.stop()
	h = sjStart(t, dir, cfgPath)
	defer h.stop()
	h.runCycle()
	ev, _ := engExports(t, h, cfgPath, "hl-a")
	last := ev.Chains[len(ev.Chains)-1]
	if len(ev.Chains) != 2 || last.First.Row["engine_from"] != "" || last.Last.Row["engine_to"] != "" || last.Changes != 0 {
		t.Fatalf("a restart with no evaluation must start a chain with no known engine, got %+v", ev.Chains)
	}
}

func TestLedgerEngineHistoryRefusesDamageAndNeverStopsASave(t *testing.T) {
	sjCoalesce(t, 0)
	sjSetSource(t, sjTestCommit)
	dir := t.TempDir()
	cfgPath := ctlConfig(t, dir)
	h := sjStart(t, dir, cfgPath)
	defer h.stop()
	h.observe = true
	h.engine = strategyEngineGo
	h.runCycle()

	inject := ""
	prev := settingsJournalFault
	settingsJournalFault = func(point string, role storageRole) error {
		if inject != "" && point == inject {
			return errors.New("injected engine history failure")
		}
		return nil
	}
	t.Cleanup(func() { settingsJournalFault = prev })
	inject = "append_row:settings_journal_engine_spans"
	for part, err := range h.runCycle() {
		if err != nil {
			t.Fatalf("an engine history failure must not fail the state save of %s: %v", part, err)
		}
	}
	inject = ""
	h.runCycle()
	storeCommitHook = func(storageRole) error { return errors.New("injected commit failure") }
	h.runCycle()
	storeCommitHook = nil
	h.runCycle()
	ev, _ := engExports(t, h, cfgPath, "hl-a")
	if len(ev.Chains) != 3 {
		t.Fatalf("a failed journal append and a failed save must each start a new chain, got %d chains", len(ev.Chains))
	}
	for i, c := range ev.Chains {
		if !c.Valid || c.Last.Row["engine_to"] != strategyEngineGo {
			t.Fatalf("chain %d must be valid and carry the engine of the run, got %+v", i, c)
		}
	}

	spec, _ := settingsJournalTable("settings_journal_engine_spans")
	values := make(map[string]interface{}, len(spec.columns))
	for _, c := range spec.columns {
		if c == "record_digest" {
			continue
		}
		v := ev.Chains[0].First.Row[c]
		if n, ok := v.(float64); ok {
			v = int64(n)
		}
		values[c] = v
	}
	row := newSettingsJournalRow(spec.name, values)
	if row.values["record_digest"] != ev.Chains[0].First.Row["record_digest"] {
		t.Fatalf("the retry must rebuild the stored record")
	}
	count := func() (n int) {
		if err := sjOpenJournal(t, filepath.Join(dir, "state.db")).QueryRow(`SELECT COUNT(*) FROM settings_journal_engine_spans`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := count()
	if err := h.j.files[storageRolePrimary].append([]settingsJournalRow{row}); err != nil {
		t.Fatalf("a retry of a stored span must succeed: %v", err)
	}
	if after := count(); after != before {
		t.Fatalf("a retry stored a second record: %d rows became %d", before, after)
	}

	exec := func(statements ...string) func(string) {
		return func(dst string) {
			for _, s := range statements {
				if _, err := sjOpenJournal(t, dst).Exec(s); err != nil {
					t.Fatalf("%s: %v", s, err)
				}
			}
		}
	}
	ddl := ""
	if err := sjOpenJournal(t, filepath.Join(dir, "state.db")).QueryRow(`SELECT sql FROM sqlite_master WHERE type = 'trigger' AND tbl_name = 'settings_journal_engine_spans' AND sql LIKE '%BEFORE UPDATE%'`).Scan(&ddl); err != nil {
		t.Fatal(err)
	}
	name := strings.Fields(strings.SplitN(strings.TrimPrefix(ddl, "CREATE TRIGGER "), "IF NOT EXISTS ", 2)[0])[0]
	altered := filepath.Join(t.TempDir(), "altered.json")
	if rc := engCapture(t, h, cfgPath, "paper", "hl-a", altered, exec("DROP TRIGGER "+name,
		`UPDATE settings_journal_engine_spans SET changes = REPLACE(changes, '"go"', '"python"') WHERE change_count > 0`, ddl)); rc == 0 {
		t.Fatal("an altered engine span must fail the whole export")
	}
	if _, err := os.Lstat(altered); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a failed export must leave no file: %v", err)
	}
	for label, c := range map[string]struct {
		mutate func(string)
		reason string
	}{
		"absent table":  {exec(`DROP TABLE settings_journal_engine_spans`), ledgerEngineReasonTableAbsent},
		"missing guard": {exec("DROP TRIGGER " + name), ledgerEngineReasonIncomplete},
	} {
		out := filepath.Join(t.TempDir(), "older.json")
		if rc := engCapture(t, h, cfgPath, "paper", "hl-a", out, c.mutate); rc != 0 {
			t.Fatalf("%s: the export exited %d", label, rc)
		}
		var doc struct {
			Engines ledgerEngineEvidence `json:"engine_evidence"`
		}
		data, err := os.ReadFile(out)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, &doc); err != nil {
			t.Fatal(err)
		}
		if doc.Engines.Status != ledgerStatusUnavailable || doc.Engines.Reason == nil || *doc.Engines.Reason != c.reason {
			t.Fatalf("%s: want unavailable with %s, got %+v", label, c.reason, doc.Engines)
		}
	}
}
