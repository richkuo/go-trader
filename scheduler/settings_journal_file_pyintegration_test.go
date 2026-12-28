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
	"sync/atomic"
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

func sjCauseLines(t *testing.T, log string, role storageRole) []string {
	t.Helper()
	var out []string
	for _, line := range strings.Split(log, "\n") {
		for _, head := range []string{" journal unavailable (", " journal stopped writing ("} {
			if _, rest, ok := strings.Cut(line, "WARN: "+string(role)+head); ok {
				out = append(out, rest[:strings.IndexAny(rest, ":)")])
			}
		}
	}
	return out
}

func TestSettingsJournalRealSchedulerSplitWarnsOncePerCause(t *testing.T) {
	const tries = 4
	counted := func(t *testing.T, at func(point string) error) *atomic.Int64 {
		var opens atomic.Int64
		sjFault(t, func(point string, role storageRole) error {
			if role != storageRolePrimary {
				return nil
			}
			if point == "init" || point == "open" {
				opens.Add(1)
			}
			return at(point)
		})
		return &opens
	}
	awaitTries := func(t *testing.T, h *sjHarness, opens *atomic.Int64, code string) {
		t.Helper()
		h.requireReason(storageRolePrimary, code)
		for from, deadline := opens.Load(), time.Now().Add(20*time.Second); opens.Load() < from+tries; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("the worker must try again, got %d tries", opens.Load()-from)
			}
		}
		h.requireReason(storageRolePrimary, code)
	}
	require := func(t *testing.T, log string, want ...string) {
		t.Helper()
		if got := sjCauseLines(t, log, storageRolePrimary); !slices.Equal(got, want) {
			t.Fatalf("each cause needs one warning, got %v, want %v in\n%s", got, want, log)
		}
	}
	src := sjEmbeddedSource(t)

	t.Run("a move that waits", func(t *testing.T) {
		sjCapacity(t, nil)
		dir, cfgPath, db := src.clone(t)
		free := sjFreeSpace(t)
		var unreadable, full atomic.Bool
		read := settingsJournalReadSpace
		settingsJournalReadSpace = func(p string) (stateDiskSpace, error) {
			if unreadable.Load() {
				return stateDiskSpace{}, errors.New("statfs failed")
			}
			return read(p)
		}
		opens := counted(t, func(point string) error {
			if point == "create_after" {
				free.Store(1 << 20)
			}
			if full.Load() && strings.HasPrefix(point, "copy_before:") {
				return journalUnavailable(journalReasonCapacityLimit, "the volume is full")
			}
			return nil
		})
		log := sjStderr(t, func() {
			h := sjStart(t, dir, cfgPath)
			defer h.stop()
			awaitTries(t, h, opens, journalReasonStateReserve)
			unreadable.Store(true)
			awaitTries(t, h, opens, journalReasonCapacityUnknown)
			full.Store(true)
			free.Store(1 << 40)
			unreadable.Store(false)
			awaitTries(t, h, opens, journalReasonCapacityLimit)
			full.Store(false)
			h.awaitJournals()
			h.cycleOK()
		})
		require(t, log, journalReasonMigrationPending, journalReasonStateReserve, journalReasonCapacityUnknown, journalReasonCapacityLimit, journalReasonMigrationPending)
		src.requireOnce(t, db)
	})

	t.Run("a move that does not start", func(t *testing.T) {
		sjCapacity(t, nil)
		dir, cfgPath, _ := src.clone(t)
		free := sjFreeSpace(t)
		free.Store(1 << 20)
		opens := counted(t, func(string) error { return nil })
		log := sjStderr(t, func() {
			h := sjStart(t, dir, cfgPath)
			defer h.stop()
			h.requireReason(storageRolePrimary, journalReasonMigrationSpace)
			time.Sleep(10 * settingsJournalCapacity.retry)
			h.cycleOK()
			h.requireReason(storageRolePrimary, journalReasonMigrationSpace)
		})
		if opens.Load() != 1 {
			t.Fatalf("the size is tested again at the next start only, got %d tries", opens.Load())
		}
		require(t, log, journalReasonMigrationSpace)
	})

	t.Run("a start that recovers", func(t *testing.T) {
		busy := sjBusyError(t)
		sjCapacity(t, nil)
		dir, cfgPath, db := src.clone(t)
		var phase atomic.Value
		phase.Store("init")
		opens := counted(t, func(point string) error {
			if point != phase.Load() {
				return nil
			}
			switch point {
			case "init":
				return errors.New("the state file cannot be read")
			}
			return busy
		})
		log := sjStderr(t, func() {
			h := sjStart(t, dir, cfgPath)
			defer h.stop()
			awaitTries(t, h, opens, journalReasonUnavailable)
			phase.Store("pair_schema")
			awaitTries(t, h, opens, journalReasonBusy)
			phase.Store("")
			h.awaitJournals()
			h.cycleOK()
		})
		require(t, log, journalReasonUnavailable, journalReasonMigrationPending, journalReasonBusy)
		src.requireOnce(t, db)
	})

	t.Run("retention without room", func(t *testing.T) {
		sjCapacity(t, nil)
		sjPruneLimits(t, func(l *settingsJournalPruneLimits) { l.every = time.Millisecond })
		a := sjAgedFile(t, 60)
		free := sjFreeSpace(t)
		var passes atomic.Int64
		log := sjStderr(t, func() {
			h := a.start(t)
			defer h.stop()
			free.Store(1 << 20)
			h.j.startRetention(30)
			last := ""
			for deadline := time.Now().Add(20 * time.Second); passes.Load() < tries; time.Sleep(time.Millisecond) {
				a.clk.ns.Add(int64(time.Second))
				if st := h.j.lastPrune(storageRolePrimary); st != nil && strings.Contains(st.Error, journalReasonStateReserve) && st.At != last {
					last = st.At
					passes.Add(1)
				}
				if time.Now().After(deadline) {
					t.Fatalf("retention must try again, got %d passes", passes.Load())
				}
			}
			h.requireReason(storageRolePrimary, journalReasonStateReserve)
		})
		require(t, log, journalReasonStateReserve)
		if strings.Contains(log, "retention pass stopped") {
			t.Fatalf("a pass that meets the reported cause must add no warning, got\n%s", log)
		}
	})

	t.Run("a start without room for its first gap", func(t *testing.T) {
		sjCapacity(t, nil)
		p := sjTwoFiles(t)
		p.cycleOK()
		p.stop()
		free := sjFreeSpace(t)
		var unreadable atomic.Bool
		read := settingsJournalReadSpace
		settingsJournalReadSpace = func(p string) (stateDiskSpace, error) {
			if unreadable.Load() {
				return stateDiskSpace{}, errors.New("statfs failed")
			}
			return read(p)
		}
		opens := counted(t, func(string) error { return nil })
		log := sjStderr(t, func() {
			p.again(t)
			p.awaitFile(storageRolePrimary)
			free.Store(1 << 20)
			p.trade("hl-ev")
			p.cycleOK()
			p.requireReason(storageRolePrimary, journalReasonStateReserve)
			time.Sleep(20 * settingsJournalCapacity.retry)
			unreadable.Store(true)
			p.requireReason(storageRolePrimary, journalReasonCapacityUnknown)
			time.Sleep(20 * settingsJournalCapacity.retry)
			p.stop()
			unreadable.Store(false)
		})
		require(t, log, journalReasonStateReserve, journalReasonCapacityUnknown)
		log = sjStderr(t, func() {
			p.again(t)
			awaitTries(t, p.sjHarness, opens, journalReasonStateReserve)
			free.Store(1 << 40)
			p.awaitFile(storageRolePrimary)
			p.cycleOK()
			free.Store(1 << 20)
			p.cycleOK()
			p.requireReason(storageRolePrimary, journalReasonStateReserve)
			p.stop()
		})
		require(t, log, journalReasonStateReserve, journalReasonStateReserve)
	})
}
