//go:build pyintegration

package main

import (
	"encoding/json"
	"errors"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const sjVerdictScript = `
import json, os, subprocess, sys
sys.path.insert(0, "backtest")
import ledger_evidence as le
export, manifest, work = sys.argv[1:4]
tol = {k: v[0] for k, v in le.DEFAULT_TOLERANCES.items()}
doc = json.load(open(export))
inp = os.path.join(work, "input.json")
report = os.path.join(work, "report.json")
built = le.build_input(export, manifest, "BTC 1h", "comparison", inp, tol)
json.dump(built, open(inp, "w"))
run = subprocess.run([sys.executable, "backtest/ledger_compare.py", "--export", export, "--comparison-input", inp, "--output", report], capture_output=True, text=True)
if run.returncode not in (0, 1):
    sys.exit(run.stdout + run.stderr)
rep = json.load(open(report))
start, end = le.parse_instant(built["interval"]["start"], "s"), le.parse_instant(built["interval"]["end"], "e")
cov = le.derive_coverage(doc, start, end, 3600.0)
controls = built["capability_evidence"]["portfolio_controls"]
engines = le.derive_decision_engines(doc, start, end, 3600.0)
state = built["starting_state"]
print(json.dumps({
    "outcome": rep["outcome"],
    "refusals": sorted({r["reason"] for r in rep["eligibility"]["refusals"]}),
    "coverage": [cov["status"], sorted(cov["reasons"])],
    "cash": [state["cash_usd"]["status"], state["cash_usd"]["rule"], state["cash_usd"]["value"], state["cash_usd"]["reasons"]],
    "inventory": state["inventory"]["status"],
    "controls": [controls["status"], sorted((n, c["status"], c["reason_code"]) for n, c in controls["controls"].items())],
    "engines": [engines["status"], engines["engines"], engines["timeline"], engines["reasons"]],
}, sort_keys=True))
`

func sjVerdict(t *testing.T, root string, h *sjHarness, id string) string {
	t.Helper()
	export := filepath.Join(t.TempDir(), "export.json")
	req := lvRequest(h, id, export)
	req.Clock = func() time.Time { return lvAt("2026-01-07T00:00:00Z") }
	if _, err := exportLedgerInProcess(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	return sjExportVerdict(t, root, export)
}

func sjExportVerdict(t *testing.T, root, export string) string {
	t.Helper()
	work := t.TempDir()
	if out, err := exec.Command("cp", "-R", filepath.Join(root, "backtest", "testdata", "ledger_export", "market"), work).CombinedOutput(); err != nil {
		t.Fatalf("copy market fixture: %v %s", err, out)
	}
	return strings.TrimSpace(string(lvPython(t, root, "-c", sjVerdictScript, export, filepath.Join(work, "market", "manifest.json"), work)))
}

type sjWindowRun struct {
	dir, cfgPath string
	clk          *lvClock
	h            *sjHarness
}

func (r *sjWindowRun) start(t *testing.T) {
	r.h = sjStart(t, r.dir, r.cfgPath)
	r.h.observe = true
}

func (r *sjWindowRun) cycles(from, to string, step time.Duration, each func(at time.Time)) {
	for at := lvAt(from); !at.After(lvAt(to)); at = at.Add(step) {
		r.clk.ns.Store(at.UnixNano())
		if each != nil {
			each(at)
		}
		r.h.runCycle()
	}
}

func sjWindowStart(t *testing.T, at string) *sjWindowRun {
	t.Helper()
	sjSetSource(t, sjTestCommit)
	r := &sjWindowRun{dir: t.TempDir(), clk: lvUseClock(t, at)}
	r.cfgPath = filepath.Join(r.dir, "config.json")
	sjWriteConfig(t, r.cfgPath, r.dir, nil, sjStrategy("hl-ev", 1000, nil))
	r.start(t)
	return r
}

func TestSettingsJournalCoalescedEvidenceGivesTheSameVerdict(t *testing.T) {
	root := htfITRoot(t)
	run := func(t *testing.T, interval time.Duration, latch bool) (string, int) {
		sjCoalesce(t, interval)
		r := sjWindowStart(t, "2026-01-04T18:00:00Z")
		defer r.h.stop()
		r.cycles("2026-01-04T18:10:00Z", "2026-01-06T21:07:00Z", 7*time.Minute, func(at time.Time) {
			prs := r.h.state.partitionRisk(partitionFor(r.h.cfg.Strategies[0]))
			prs.KillSwitchActive = latch && at.After(lvAt("2026-01-05T09:30:00Z")) && at.Before(lvAt("2026-01-05T12:30:00Z"))
			prs.KillSwitchAt = lvAt("2026-01-05T09:30:00Z")
		})
		verdict := sjVerdict(t, root, r.h, "hl-ev")
		return verdict, sjCount(t, filepath.Join(r.dir, "state.db"), "settings_journal_boundaries", "hl-ev")
	}
	for name, latch := range map[string]bool{"clean": false, "latched": true} {
		t.Run(name, func(t *testing.T) {
			off, offRows := run(t, 0, latch)
			on, onRows := run(t, time.Hour, latch)
			if off != on {
				t.Fatalf("a coalesced journal must give the same verdict:\noff %s\non  %s", off, on)
			}
			if onRows*4 > offRows {
				t.Fatalf("the coalesced run must write far fewer rows, got %d against %d", onRows, offRows)
			}
			var got struct {
				Coverage []json.RawMessage `json:"coverage"`
				Controls []json.RawMessage `json:"controls"`
				Engines  []json.RawMessage `json:"engines"`
			}
			if err := json.Unmarshal([]byte(on), &got); err != nil {
				t.Fatal(err)
			}
			wantControls := `"verified"`
			if latch {
				wantControls = `"unverified"`
			}
			if string(got.Coverage[0]) != `"covered"` || string(got.Controls[0]) != wantControls || string(got.Engines[0]) != `"verified"` {
				t.Fatalf("the %s window must be covered with controls %s, got %s", name, wantControls, on)
			}
			t.Logf("rows off=%d on=%d verdict %s", offRows, onRows, on)
		})
	}
}

func TestSettingsJournalRetentionKeepsComparatorVerdicts(t *testing.T) {
	root := htfITRoot(t)
	sjPruneLimits(t, nil)
	r := sjWindowStart(t, "2025-11-20T00:00:00Z")
	r.cycles("2025-11-20T00:07:00Z", "2025-11-20T06:00:00Z", 7*time.Minute, nil)
	r.h.crash()

	r.clk.set("2026-01-04T18:00:00Z")
	r.start(t)
	r.cycles("2026-01-04T18:10:00Z", "2026-01-06T21:07:00Z", 7*time.Minute, nil)
	seed := func(when string) string {
		out := filepath.Join(t.TempDir(), "export.json")
		if _, err := exportLedgerInProcess(t.Context(), lvRequest(r.h, "hl-ev", out)); err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(lvPython(t, root, "-c", `
import json, sys
sys.path.insert(0, "backtest")
import ledger_evidence as le
doc = json.load(open(sys.argv[1]))
at = le.parse_instant(sys.argv[2], "start")
print(le._cash_path_seed(le.contract.adopted_evidence(doc), le._events(doc), {}, at, 0.01)["reasons"])
`, out, when)))
	}
	before, seedBefore := sjVerdict(t, root, r.h, "hl-ev"), seed("2026-01-05T00:00:00Z")
	if got := sjPrune(t, r.h, 30)[storageRolePrimary]; got.Error != "" || got.OwnerRuns != 1 {
		t.Fatalf("the killed run must be removed, got %+v", got)
	}
	after := sjVerdict(t, root, r.h, "hl-ev")
	if before != after || !strings.Contains(before, `"coverage": ["covered"`) {
		t.Fatalf("a window in a retained run must keep its verdict:\nbefore %s\nafter  %s", before, after)
	}
	if got := seed("2026-01-05T00:00:00Z"); got != "['incomplete_prefix']" || got != seedBefore {
		t.Fatalf("a removed run that was killed must still refuse the seed cash rule, got %s, before %s", got, seedBefore)
	}
	r.h.stop()

	r.clk.set("2026-03-01T00:00:00Z")
	r.start(t)
	defer r.h.stop()
	r.h.runCycle()
	if got := sjPrune(t, r.h, 30)[storageRolePrimary]; got.Error != "" || got.OwnerRuns != 1 {
		t.Fatalf("the finished run must be removed once it is old, got %+v", got)
	}
	gone := sjVerdict(t, root, r.h, "hl-ev")
	if strings.Contains(gone, `"covered"`) || !strings.Contains(gone, "no_covering_segment") || !strings.Contains(gone, "no_covering_engine_history") || !strings.Contains(gone, `"outcome": "refused"`) {
		t.Fatalf("a window inside a removed run must be refused as uncovered, got %s", gone)
	}
	t.Logf("removed window verdict %s", gone)
}

func TestSettingsJournalRetentionKeepsVerdictsOfAnActiveRun(t *testing.T) {
	root := htfITRoot(t)
	const days = 2
	sjPruneLimits(t, func(l *settingsJournalPruneLimits) { l.every = 20 * time.Millisecond })
	r := sjWindowStart(t, "2025-12-29T00:00:00Z")
	defer func() { r.h.stop() }()
	began, uptime := lvAt("2025-12-29T00:00:00Z"), settingsJournalUptime
	settingsJournalUptime = func(time.Time) time.Duration { return settingsJournalNow().Sub(began) }
	t.Cleanup(func() { settingsJournalUptime = uptime })
	r.h.engine = strategyEngineGo
	r.cycles("2025-12-29T00:30:00Z", "2025-12-30T12:00:00Z", 30*time.Minute, nil)
	if err := r.h.reload(func(path string) {
		sjWriteConfig(t, path, r.dir, nil, sjStrategy("hl-ev", 1000, map[string]interface{}{"max_drawdown_pct": 40.0}))
	}); err != nil {
		t.Fatal(err)
	}
	r.cycles("2025-12-30T12:30:00Z", "2026-01-04T18:00:00Z", 30*time.Minute, func(at time.Time) {
		if at.After(lvAt("2026-01-01T12:00:00Z")) {
			r.h.engine = strategyEnginePython
		}
	})
	r.cycles("2026-01-04T18:07:00Z", "2026-01-06T21:07:00Z", 7*time.Minute, nil)

	db := sjOpenJournal(t, filepath.Join(r.dir, "state.db"))
	kept := func(table string) (seqs []int64) {
		rows, err := db.Query(`SELECT boundary_seq FROM ` + table + ` ORDER BY boundary_seq`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var seq int64
			if err := rows.Scan(&seq); err != nil {
				t.Fatal(err)
			}
			seqs = append(seqs, seq)
		}
		return seqs
	}
	pass := func(failed bool) settingsJournalPruneStatus {
		t.Helper()
		cutoff := formatTime(settingsJournalNow().AddDate(0, 0, -days))
		r.h.j.startRetention(days)
		for deadline := time.Now().Add(60 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
			if s := r.h.j.lastPrune(storageRolePrimary); s != nil && !s.Running && s.Cutoff == cutoff && (s.Error != "") == failed {
				r.h.j.startRetention(0)
				return *s
			}
		}
		t.Fatalf("the retention pass did not finish, got %+v", r.h.j.lastPrune(storageRolePrimary))
		return settingsJournalPruneStatus{}
	}

	before := sjVerdict(t, root, r.h, "hl-ev")
	for _, want := range []string{`"coverage": ["covered"`, `"cash": ["verified", "journal_anchor_replay"`, `"engines": ["verified", ["python"]`, `"controls": ["verified"`} {
		if !strings.Contains(before, want) {
			t.Fatalf("the window must hold %s before a removal, got %s", want, before)
		}
	}
	all := sjBoundaries(t, filepath.Join(r.dir, "state.db"), "hl-ev")
	second, last := all[len(all)-1].Start, all[len(all)-1].Seq
	var cut int64
	if err := db.QueryRow(`SELECT MAX(boundary_seq) FROM settings_journal_boundaries WHERE julianday(boundary_at) < julianday(?)`, formatTime(settingsJournalNow().AddDate(0, 0, -days))).Scan(&cut); err != nil {
		t.Fatal(err)
	}

	var inSegment atomic.Int32
	sjFault(t, func(point string, role storageRole) error {
		if s := r.h.j.lastPrune(role); point == "prune_batch" && s != nil && s.TrimmedRanges == 1 && inSegment.Add(1) == 3 {
			r.h.j.startRetention(0)
			return errors.New("injected retention failure")
		}
		return nil
	})
	if got := pass(true); got.TrimmedRanges != 1 || got.OwnerRuns != 0 {
		t.Fatalf("the pass must stop inside the second range, got %+v", got)
	}
	open := kept("settings_journal_boundaries")
	if n := int64(len(open)); open[0] != second || n <= last-cut+2 || n >= last-second+1 {
		t.Fatalf("a part of the range %d to %d must be gone, got %v", second+1, cut-1, open)
	}
	if got := sjVerdict(t, root, r.h, "hl-ev"); got != before {
		t.Fatalf("a half removed range must not change the verdict:\nbefore %s\nnow    %s", before, got)
	}

	pass(false)
	want := []int64{second}
	for seq := cut; seq <= last; seq++ {
		want = append(want, seq)
	}
	for _, table := range sjGrowthTables {
		if got := kept(table); !slices.Equal(got, want) {
			t.Fatalf("%s must keep the anchor boundary %d and all rows from %d to %d, got %v", table, second, cut, last, got)
		}
	}
	if got := sjVerdict(t, root, r.h, "hl-ev"); got != before {
		t.Fatalf("a removal must not change the verdict of a retained window:\nbefore %s\nafter  %s", before, got)
	}

	r.cycles("2026-01-06T21:37:00Z", "2026-01-10T00:07:00Z", 30*time.Minute, nil)
	pass(false)
	var ranges, runs int
	if err := db.QueryRow(`SELECT COUNT(*), (SELECT COUNT(DISTINCT run_id) FROM settings_journal_boundaries) FROM settings_journal_trims`).Scan(&ranges, &runs); err != nil || ranges != 3 || runs != 1 {
		t.Fatalf("one run must hold three removed ranges, got %d in %d runs (%v)", ranges, runs, err)
	}
	gone := sjVerdict(t, root, r.h, "hl-ev")
	for _, want := range []string{`"outcome": "refused"`, "retention_pruned", "no_covering_segment", "no_covering_engine_history"} {
		if !strings.Contains(gone, want) {
			t.Fatalf("a window that needs removed rows must be refused with %s, got %s", want, gone)
		}
	}
	t.Logf("kept %d of %d boundaries, removed window verdict %s", len(want), len(all), gone)
}
