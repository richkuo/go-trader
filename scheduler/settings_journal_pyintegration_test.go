//go:build pyintegration

package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

var (
	sjBinOnce sync.Once
	sjBinPath string
	sjBinErr  error
)

func sjStampedBinary(t *testing.T) string {
	t.Helper()
	sjBinOnce.Do(func() {
		_, thisFile, _, ok := runtime.Caller(0)
		if !ok {
			sjBinErr = fmt.Errorf("runtime.Caller failed")
			return
		}
		sjBinPath, sjBinErr = buildSharedTestBinary("settings-journal", func(out string) error {
			cmd := exec.Command("go", "build", "-tags", "pyintegration", "-ldflags", "-X main.SourceCommit="+sjTestCommit, "-o", out, ".")
			cmd.Dir = filepath.Dir(thisFile)
			if msg, err := cmd.CombinedOutput(); err != nil {
				return fmt.Errorf("go build: %v: %s", err, msg)
			}
			return nil
		})
	})
	if sjBinErr != nil {
		t.Fatal(sjBinErr)
	}
	return sjBinPath
}

type sjStatusView struct {
	SettingsJournal settingsJournalStatus `json:"settings_journal"`
	Strategies      map[string]struct {
		SettingsJournal *settingsJournalStrategyView `json:"settings_journal"`
	} `json:"strategies"`
}

func sjWriteDaemonConfig(t *testing.T, path, dir string, strategy map[string]any) {
	t.Helper()
	blob, err := json.MarshalIndent(map[string]any{
		"config_version": CurrentConfigVersion, "interval_seconds": 10,
		"db_file": filepath.Join(dir, "state.db"), "log_dir": filepath.Join(dir, "logs"),
		"market_feed": "websocket", "auto_update": "off",
		"strategies": []any{strategy},
	}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, blob, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestSettingsJournalRealSchedulerStartupReloadAndRestart(t *testing.T) {
	root := htfITRoot(t)
	bin := sjStampedBinary(t)
	dir := t.TempDir()
	const id = "hl-sj-btc"
	const token = "sj-status-token"

	venue := &tszVenue{mark: 100}
	info := tszLocalServer(t, http.HandlerFunc(venue.serveInfo))
	stopSocket := make(chan struct{})
	socket := tszLocalServer(t, venue.serveSocket(stopSocket))
	t.Cleanup(func() {
		close(stopSocket)
		socket.Close()
		info.Close()
	})
	strategy := func(capital float64, script string) map[string]any {
		return map[string]any{
			"id": id, "type": "perps", "platform": "hyperliquid", "script": script,
			"args": []any{"hold", "BTC", "1m", "--mode=paper"}, "capital": capital, "leverage": 1,
			"max_drawdown_pct": 90, "stop_loss_pct": 3, "interval_seconds": 10,
		}
	}
	cfgPath := filepath.Join(dir, "config.json")
	sjWriteDaemonConfig(t, cfgPath, dir, strategy(1000, hyperliquidCheckScript))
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
	waitView := func(d *mrpDaemon, port int, what string, ok func(*settingsJournalStrategyView, settingsJournalStatus) bool) *settingsJournalStrategyView {
		t.Helper()
		deadline := time.Now().Add(180 * time.Second)
		var last *settingsJournalStrategyView
		for time.Now().Before(deadline) {
			st := status(port)
			last = st.Strategies[id].SettingsJournal
			if last != nil && ok(last, st.SettingsJournal) {
				return last
			}
			select {
			case <-d.exited:
				t.Fatalf("daemon exited while waiting for %s:\n%s", what, d.output())
			case <-time.After(500 * time.Millisecond):
			}
		}
		t.Fatalf("timed out waiting for %s, last view %+v:\n%s", what, last, d.output())
		return nil
	}

	d, port := start()
	d.waitCycles(2)
	v := waitView(d, port, "the first sealed segment", func(v *settingsJournalStrategyView, st settingsJournalStatus) bool {
		return v.RevisionStatus == "current" && v.OpenSegment != nil && v.PendingTail != nil && st.SourceCommit == sjTestCommit
	})
	if v.RevisionSeq != 1 || v.RevisionCause != "startup" || v.OpenSegment.Anchor != settingsJournalAnchorProven {
		t.Fatalf("writable startup must adopt one revision and anchor its first segment, got %+v %+v", v, v.OpenSegment)
	}
	firstStart := v.OpenSegment.StartSeq

	sjWriteDaemonConfig(t, cfgPath, dir, strategy(1500, hyperliquidCheckScript))
	if err := d.cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	d.waitLog("the accepted capital reload", 60*time.Second, func(s string) bool { return strings.Contains(s, "strategy["+id+"].capital: $1000.00 -> $1500.00") })
	v = waitView(d, port, "the reloaded revision to seal", func(v *settingsJournalStrategyView, _ settingsJournalStatus) bool {
		return v.RevisionSeq == 2 && v.RevisionStatus == "current" && v.OpenSegment != nil && v.OpenSegment.StartSeq != firstStart
	})
	if v.RevisionCause != "reload" || v.OpenSegment.Anchor != settingsJournalAnchorProven {
		t.Fatalf("an accepted reload must adopt a new revision and start an anchored segment, got %+v %+v", v, v.OpenSegment)
	}
	gen := status(port).SettingsJournal.Generation

	sjWriteDaemonConfig(t, cfgPath, dir, strategy(1500, "shared_scripts/check_strategy.py"))
	if err := d.cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	d.waitLog("the rejected reload", 60*time.Second, func(s string) bool {
		return strings.Contains(s, "[reload] ERROR: reload rejected; keeping previous config")
	})
	d.waitFreshCycle()
	st := status(port)
	if got := st.Strategies[id].SettingsJournal; got == nil || got.RevisionSeq != 2 || st.SettingsJournal.Generation != gen || st.SettingsJournal.AdoptionPending {
		t.Fatalf("a rejected reload must append nothing and restore the generation, got %+v %+v", got, st.SettingsJournal)
	}
	sjWriteDaemonConfig(t, cfgPath, dir, strategy(1500, hyperliquidCheckScript))
	d.stop()
	if !strings.Contains(d.output(), "[shutdown] Complete.") {
		t.Fatalf("daemon did not shut down cleanly:\n%s", d.output())
	}

	d, port = start()
	d.waitCycles(1)
	v = waitView(d, port, "the restarted segment", func(v *settingsJournalStrategyView, _ settingsJournalStatus) bool {
		return v.RevisionStatus == "current" && v.OpenSegment != nil && v.LastGap != nil
	})
	if v.RevisionSeq != 2 || v.OwnerBinding != "continued" || v.LastGap.Reason != settingsJournalGapRestart || v.LastGap.Cause != settingsJournalCauseShutdown {
		t.Fatalf("an unchanged restart must continue the owner with no new revision and report the clean restart, got %+v %+v", v, v.LastGap)
	}
	v = waitView(d, port, "an unwritten boundary", func(v *settingsJournalStrategyView, _ settingsJournalStatus) bool {
		return v.PendingTail != nil && v.LastSealed != nil
	})
	d.cmd.Process.Kill()
	<-d.exited
	rows := sjBoundaries(t, filepath.Join(dir, "state.db"), id)
	if last := rows[len(rows)-1]; last.RunID != v.LastSealed.RunID || last.Seq != v.LastSealed.BoundarySeq {
		t.Fatalf("a killed daemon must leave coverage at the last written boundary, got %+v want %+v", last, v.LastSealed)
	}
	d, port = start()
	d.waitCycles(1)
	v = waitView(d, port, "the segment after the kill", func(v *settingsJournalStrategyView, _ settingsJournalStatus) bool {
		return v.RevisionStatus == "current" && v.OpenSegment != nil && v.LastGap != nil
	})
	if v.LastGap.Reason != settingsJournalGapRestart || v.LastGap.Cause != settingsJournalCauseUnknown || v.OpenSegment.StartSeq != 1 {
		t.Fatalf("a kill must start a new segment with an unknown cause, got %+v %+v", v.OpenSegment, v.LastGap)
	}
	d.stop()

	out, err := exec.Command(bin, "storage-inspect", "--config", cfgPath, "--json").Output()
	if err != nil {
		t.Fatalf("storage-inspect: %v", err)
	}
	var si storageInspection
	if err := json.Unmarshal(out, &si); err != nil {
		t.Fatalf("storage-inspect json: %v\n%s", err, out)
	}
	sj := si.Files[0].SettingsJournal
	if sj == nil || !sj.Present || len(sj.Owners) != 1 || sj.Owners[0].ProcessID != id || sj.Owners[0].Revisions != 2 || sj.Owners[0].Boundaries < 4 {
		t.Fatalf("inspection must report the physical owner and its row totals, got %+v", sj)
	}
	before := fmt.Sprint(sj.RowTotals)
	if _, err := exec.Command(bin, "storage-inspect", "--config", cfgPath).Output(); err != nil {
		t.Fatalf("storage-inspect text: %v", err)
	}
	out, _ = exec.Command(bin, "storage-inspect", "--config", cfgPath, "--json").Output()
	si = storageInspection{}
	if err := json.Unmarshal(out, &si); err != nil {
		t.Fatal(err)
	}
	if after := fmt.Sprint(si.Files[0].SettingsJournal.RowTotals); after != before {
		t.Fatalf("inspection must append no journal rows: before %s after %s", before, after)
	}
}
