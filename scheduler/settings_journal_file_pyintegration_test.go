//go:build pyintegration

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const sjTestVolumeEnv = "SETTINGS_JOURNAL_TEST_VOLUME"

func sjEvidenceOf(t *testing.T, export, run string) (ledgerAdoptedEvidence, string) {
	t.Helper()
	ev := lvReadDoc(t, export).AdoptedEvidence
	if ev.Status != ledgerStatusAvailable {
		t.Fatalf("the export must carry evidence, got %s %s", ev.Status, ledgerText(ev.Reason))
	}
	raw, err := json.Marshal(map[string]any{"revisions": ev.Revisions, "segments": ev.Segments, "cash": ev.CashEvents, "cuts": ev.CutChecks, "gaps": ev.Gaps})
	if err != nil {
		t.Fatal(err)
	}
	var lists map[string][]map[string]any
	if err := json.Unmarshal(raw, &lists); err != nil {
		t.Fatal(err)
	}
	for name, rows := range lists {
		lists[name] = slices.DeleteFunc(rows, func(r map[string]any) bool { return r["run_id"] != nil && r["run_id"] != run })
	}
	if len(lists["segments"]) == 0 || len(lists["cuts"]) == 0 || len(lists["cash"]) < 2 {
		t.Fatalf("the export must carry the history of run %s, got %s", run, raw)
	}
	raw, _ = json.Marshal(map[string]any{"owner": ev.Owner, "history": lists})
	return ev, string(raw)
}

func TestSettingsJournalRealSchedulerSplitKeepsComparatorVerdicts(t *testing.T) {
	root := htfITRoot(t)
	sjCoalesce(t, time.Hour)
	r := sjWindowStart(t, "2026-01-04T18:00:00Z")
	db := filepath.Join(r.dir, "state.db")
	late, reloaded := false, false
	r.cycles("2026-01-04T18:10:00Z", "2026-01-06T21:07:00Z", 7*time.Minute, func(at time.Time) {
		prs := r.h.state.partitionRisk(partitionFor(r.h.cfg.Strategies[0]))
		prs.KillSwitchActive = at.After(lvAt("2026-01-05T09:30:00Z")) && at.Before(lvAt("2026-01-05T12:30:00Z"))
		prs.KillSwitchAt = lvAt("2026-01-05T09:30:00Z")
		if !late && at.After(lvAt("2026-01-05T02:00:00Z")) {
			late = true
			lvBook(r.h, "hl-ev", Trade{Timestamp: lvAt("2026-01-05T01:00:41Z"), PositionID: "late", Side: "buy", Quantity: 0.01, Price: 60000, Value: 600, ExchangeFee: 0.45})
			lvBook(r.h, "hl-ev", Trade{Timestamp: lvAt("2026-01-05T01:30:41Z"), PositionID: "late", Side: "sell", Quantity: 0.01, Price: 60500, Value: 605, ExchangeFee: 0.45, IsClose: true, RealizedPnL: 5})
		}
		if !reloaded && at.After(lvAt("2026-01-04T20:00:00Z")) {
			reloaded = true
			if err := r.h.reload(func(p string) { sjWriteConfig(t, p, r.dir, nil, sjStrategy("hl-ev", 1200, nil)) }); err != nil {
				t.Fatal(err)
			}
		}
	})
	r.h.settle()
	if _, err := sjOpenRaw(t, db).Exec(`UPDATE trades SET realized_pnl = realized_pnl + 1 WHERE position_id = 'late' AND is_close = 1`); err != nil {
		t.Fatal(err)
	}
	export := func(captured bool) string {
		req := lvRequest(r.h, "hl-ev", filepath.Join(t.TempDir(), "export.json"))
		req.Clock = func() time.Time { return lvAt("2026-01-07T00:00:00Z") }
		if !captured {
			if _, err := exportLedgerInProcess(t.Context(), req); err != nil {
				t.Fatal(err)
			}
			return req.OutputPath
		}
		manifest := ctlCaptureSnapshot(t, r.h, r.cfgPath, nil)
		if rc := runLedgerExport([]string{"--manifest", manifest, "--partition", req.Partition.String(), "--strategy", "hl-ev", "--output", req.OutputPath}); rc != 0 {
			t.Fatalf("capture export exited %d", rc)
		}
		return req.OutputPath
	}
	r.h.stop()
	run := r.h.j.runID
	sjEmbedJournal(t, db)
	r.clk.set("2026-01-07T01:00:00Z")

	settingsJournalFault = func(point string, _ storageRole) error {
		if point == "fence_before" {
			return errors.New("the migration waits")
		}
		return nil
	}
	r.start(t)
	r.h.requireReason(storageRolePrimary, journalReasonUnavailable)
	before := export(true)
	r.h.stop()
	settingsJournalFault = func(string, storageRole) error { return nil }
	ev, want := sjEvidenceOf(t, before, run)
	verdict := sjExportVerdict(t, root, before)
	if ev.Pair.Basis != journalBasisEmbedded || !strings.Contains(verdict, `"coverage": ["covered"`) || !strings.Contains(verdict, "book_cash_replay_mismatch") {
		t.Fatalf("the embedded history must cover the window and show the corrected trade, basis %s verdict %s", ev.Pair.Basis, verdict)
	}

	r.start(t)
	defer r.h.stop()
	r.h.awaitJournals()
	r.h.cycleOK()
	for _, captured := range []bool{true, false} {
		after := export(captured)
		ev, got := sjEvidenceOf(t, after, run)
		if ev.Pair.Basis != journalBasisCompanion || got != want {
			t.Fatalf("captured=%t: the moved history must give the same evidence\nbefore %s\nafter  %s", captured, want, got)
		}
		if v := sjExportVerdict(t, root, after); v != verdict {
			t.Fatalf("captured=%t: the moved history must give the same verdict\nbefore %s\nafter  %s", captured, verdict, v)
		}
	}
	t.Logf("verdict %s", verdict)
}

func sjFill(t *testing.T, dir string, leave uint64) {
	t.Helper()
	space, err := readStateDiskSpace(dir)
	if err != nil {
		t.Fatal(err)
	}
	if space.Available <= leave {
		t.Fatalf("the volume holds %d free bytes, the test needs more than %d", space.Available, leave)
	}
	f, err := os.OpenFile(filepath.Join(dir, fmt.Sprintf("filler-%d", leave)), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	block := make([]byte, 4<<20)
	for left := int64(space.Available - leave); left > 0; {
		n, err := f.Write(block[:min(left, int64(len(block)))])
		if err != nil {
			t.Fatal(err)
		}
		left -= int64(n)
	}
	if err := f.Sync(); err != nil {
		t.Fatal(err)
	}
}

func TestSettingsJournalRealSchedulerSplitFullVolume(t *testing.T) {
	volume := os.Getenv(sjTestVolumeEnv)
	if volume == "" {
		if os.Getenv("CI") != "" {
			t.Fatalf("%s must name a mounted 1 GiB volume in CI", sjTestVolumeEnv)
		}
		t.Skipf("%s names no small volume on this computer", sjTestVolumeEnv)
	}
	root, bin := htfITRoot(t), sjStampedBinary(t)
	dir, err := os.MkdirTemp(volume, "full-disk-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	const id, token = "hl-sj-full", "sj-status-token"
	venue := &tszVenue{mark: 100}
	info := tszLocalServer(t, http.HandlerFunc(venue.serveInfo))
	stopSocket := make(chan struct{})
	socket := tszLocalServer(t, venue.serveSocket(stopSocket))
	t.Cleanup(func() {
		close(stopSocket)
		socket.Close()
		info.Close()
	})
	work := t.TempDir()
	cfgPath, db := filepath.Join(work, "config.json"), filepath.Join(dir, "state.db")
	writeConfig := func(capital float64) {
		sjWriteDaemonConfig(t, cfgPath, dir, map[string]any{
			"id": id, "type": "perps", "platform": "hyperliquid", "script": hyperliquidCheckScript,
			"args": []any{"hold", "BTC", "1m", "--mode=paper"}, "capital": capital, "leverage": 1,
			"max_drawdown_pct": 90, "stop_loss_pct": 3, "interval_seconds": 10,
		})
	}
	writeConfig(1000)
	if err := os.WriteFile(filepath.Join(work, "offline.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	port := htfITFreePort(t)
	d := &mrpDaemon{t: t, exited: make(chan struct{}), port: port}
	d.cmd = exec.Command(bin, "--config", cfgPath, "--status-port", strconv.Itoa(port))
	d.cmd.Dir = root
	d.cmd.Env = append(os.Environ(),
		"PYTHONPATH="+filepath.Join(root, "shared_scripts", "testdata", "htf_offline"),
		"HTF_OFFLINE_FIXTURE="+filepath.Join(work, "offline.json"),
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
	waitStatus := func(what string, limit time.Duration, ok func(settingsJournalFileStatus, *settingsJournalStrategyView) bool) {
		t.Helper()
		var last string
		for deadline := time.Now().Add(limit); time.Now().Before(deadline); time.Sleep(500 * time.Millisecond) {
			req, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/status", port), nil)
			req.Header.Set("Authorization", "Bearer "+token)
			if resp, err := http.DefaultClient.Do(req); err == nil {
				var st sjStatusView
				err = json.NewDecoder(resp.Body).Decode(&st)
				resp.Body.Close()
				if err == nil && len(st.SettingsJournal.Files) == 1 {
					view := st.Strategies[id].SettingsJournal
					last = fmt.Sprintf("%+v", st.SettingsJournal.Files[0])
					if view != nil && ok(st.SettingsJournal.Files[0], view) {
						return
					}
				}
			}
			select {
			case <-d.exited:
				t.Fatalf("the scheduler stopped while waiting for %s:\n%s", what, d.output())
			default:
			}
		}
		t.Fatalf("timed out waiting for %s, last %s:\n%s", what, last, d.output())
	}
	savedCycles := func() (n int) {
		t.Helper()
		if err := sjOpenRaw(t, db).QueryRow(`SELECT cycle_count FROM app_state WHERE id = 1`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	requireSaves := func(why string) {
		t.Helper()
		first := savedCycles()
		for deadline := time.Now().Add(90 * time.Second); savedCycles() < first+2; time.Sleep(500 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%s: the scheduler must keep saving, the state file stays at cycle %d:\n%s", why, first, d.output())
			}
		}
	}
	reload := func(capital float64) {
		t.Helper()
		writeConfig(capital)
		if err := d.cmd.Process.Signal(syscall.SIGHUP); err != nil {
			t.Fatal(err)
		}
	}
	waitStatus("a running journal", 180*time.Second, func(f settingsJournalFileStatus, v *settingsJournalStrategyView) bool {
		return f.Available && v.OpenSegment != nil
	})
	sjFill(t, dir, 400<<20)
	reload(1500)
	waitStatus("the reserve stop", 120*time.Second, func(f settingsJournalFileStatus, _ *settingsJournalStrategyView) bool {
		return !f.Available && strings.HasPrefix(f.Reason, journalReasonStateReserve)
	})
	requireSaves("the journal stopped at the reserve")
	sjFill(t, dir, 48<<20)
	requireSaves("the volume is almost full")
	var cash float64
	if err := sjOpenRaw(t, db).QueryRow(`SELECT cash FROM strategies WHERE id = ?`, id).Scan(&cash); err != nil || cash != 1500 {
		t.Fatalf("the reload must be saved while the journal is stopped, cash %v (%v)", cash, err)
	}
	for _, leave := range []int{400 << 20, 48 << 20} {
		if err := os.Remove(filepath.Join(dir, fmt.Sprintf("filler-%d", leave))); err != nil {
			t.Fatal(err)
		}
	}
	waitStatus("the recovered journal", 180*time.Second, func(f settingsJournalFileStatus, v *settingsJournalStrategyView) bool {
		return f.Available && v.RevisionSeq == 2 && v.OpenSegment != nil && v.OpenSegment.Anchor == settingsJournalAnchorProven
	})
	d.stop()
}
