//go:build pyintegration

package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const sjRootHelperEnv = "GO_TRADER_TEST_JOURNAL_ROOT_HELPER"

func init() {
	switch os.Getenv(sjRootHelperEnv) {
	case "":
		return
	case "lock":
		lock, err := acquireStateDBLockAs(os.Args[1], "")
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		lock.Release()
		os.Exit(0)
	case "stop":
		settingsJournalFault = func(point string, _ storageRole) error {
			if point == "drop:settings_journal_gaps" {
				os.Exit(7)
			}
			return nil
		}
		os.Exit(runSettingsJournalCommand(os.Args[1:]))
	}
}

type sjOwned struct {
	t              *testing.T
	bin, dir       string
	cfg, db, lab   string
	journals, lock []string
}

func sjOwnedFiles(t *testing.T, bin, template string) *sjOwned {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "sj-owner-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	o := &sjOwned{t: t, bin: bin, dir: dir, cfg: filepath.Join(dir, "config.json"), db: filepath.Join(dir, "state.db"), lab: filepath.Join(dir, "lab.db")}
	for _, p := range []string{o.db, o.lab} {
		o.journals = append(o.journals, settingsJournalPath(p))
		o.lock = append(o.lock, stateDBLockPath(p), stateDBLockPath(settingsJournalPath(p)))
	}
	if template != "" {
		entries, err := os.ReadDir(template)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if !e.Type().IsRegular() {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(template, e.Name()))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, e.Name()), raw, 0o666); err != nil {
				t.Fatal(err)
			}
		}
	}
	strategy := func(id string, extra map[string]any) map[string]any {
		out := map[string]any{
			"id": id, "type": "spot", "platform": "binanceus", "script": "shared_scripts/check_strategy.py", "args": []any{"chart_pattern", "BTC/USDT", "1h"},
			"capital": 1000, "max_drawdown_pct": 90, "interval_seconds": 60, "open_strategy": map[string]any{"name": "chart_pattern", "params": map[string]any{}},
		}
		maps.Copy(out, extra)
		return out
	}
	var candles [][]float64
	hour := time.Now().Truncate(time.Hour)
	for i := 199; i >= 0; i-- {
		candles = append(candles, []float64{float64(hour.Add(-time.Duration(i) * time.Hour).UnixMilli()), 100, 100.2, 99.8, 100, 100})
	}
	for name, doc := range map[string]map[string]any{
		o.cfg: {
			"config_version": CurrentConfigVersion, "interval_seconds": 60, "db_file": o.db, "log_dir": filepath.Join(dir, "logs"), "auto_update": "off",
			"paper_sources": []any{map[string]any{"id": "lab", "db_file": o.lab}},
			"strategies":    []any{strategy("bus-ev", nil), strategy("bus-lab", map[string]any{"paper_source": "lab"})},
		},
		filepath.Join(dir, "offline.json"): {"ccxt": map[string]any{"BTC/USDT|1h": candles}, "tickers": map[string]any{"BTC/USDT": 100}},
	} {
		raw, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return o
}

func (o *sjOwned) scheduler() string {
	o.t.Helper()
	root := htfITRoot(o.t)
	cmd := exec.Command(o.bin, "--config", o.cfg, "--once", "--status-port", fmt.Sprint(htfITFreePort(o.t)))
	cmd.Dir = root
	cmd.Env = append(os.Environ(),
		"PYTHONPATH="+filepath.Join(root, "shared_scripts", "testdata", "htf_offline"), "HTF_OFFLINE_FIXTURE="+filepath.Join(o.dir, "offline.json"),
		"DISCORD_BOT_TOKEN=", "TELEGRAM_BOT_TOKEN=", "HTTP_PROXY=http://127.0.0.1:9", "HTTPS_PROXY=http://127.0.0.1:9", "NO_PROXY=127.0.0.1,localhost")
	out, err := cmd.CombinedOutput()
	if err != nil {
		o.t.Fatalf("the scheduler account must run one cycle: %v\n%s", err, out)
	}
	return string(out)
}

func (o *sjOwned) sudo(args ...string) (int, string) {
	o.t.Helper()
	cmd := exec.Command("sudo", append([]string{"-n"}, args...)...)
	cmd.Dir = "/"
	out, err := cmd.CombinedOutput()
	if cmd.ProcessState == nil {
		o.t.Fatal(err)
	}
	return cmd.ProcessState.ExitCode(), string(out)
}

func (o *sjOwned) root(action string, args ...string) {
	o.t.Helper()
	if rc, out := o.sudo(append([]string{o.bin, "settings-journal", action, "--config", o.cfg}, args...)...); rc != 0 {
		o.t.Fatalf("the root run of %s %v exited %d: %s", action, args, rc, out)
	}
	o.requireUsable("after the root run of " + action)
}

func (o *sjOwned) requireUsable(when string) {
	o.t.Helper()
	info, err := os.Lstat(o.cfg)
	if err != nil {
		o.t.Fatal(err)
	}
	want, err := settingsJournalAccountOf(info)
	if err != nil || want.uid != os.Getuid() {
		o.t.Fatalf("the config must belong to the scheduler account, got %s (%v)", want, err)
	}
	for name, line := range o.files() {
		if !strings.HasPrefix(line, fmt.Sprintf("%d:%d ", want.uid, want.gid)) {
			o.t.Fatalf("%s %s must belong to %d:%d, got %s", when, name, want.uid, want.gid, line)
		}
	}
}

func (o *sjOwned) files() map[string]string {
	o.t.Helper()
	entries, err := os.ReadDir(o.dir)
	if err != nil {
		o.t.Fatal(err)
	}
	out := map[string]string{}
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			o.t.Fatal(err)
		}
		if !info.IsDir() {
			a, err := settingsJournalAccountOf(info)
			if err != nil {
				o.t.Fatal(err)
			}
			stamp, err := ledgerStampOf(info)
			if err != nil {
				o.t.Fatal(err)
			}
			out[e.Name()] = fmt.Sprintf("%d:%d %s %d bytes inode %d at %d", a.uid, a.gid, info.Mode(), stamp.Size, stamp.Ino, stamp.Mtime)
		}
	}
	return out
}

func (o *sjOwned) removeLocks() {
	o.t.Helper()
	for _, p := range o.lock {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			o.t.Fatal(err)
		}
	}
}

func (o *sjOwned) boundaries(state string) (n int) {
	o.t.Helper()
	if _, err := os.Stat(settingsJournalPath(state)); os.IsNotExist(err) {
		return 0
	}
	db := sjOpenJournal(o.t, state)
	defer db.Close()
	if err := db.QueryRow(`SELECT COUNT(*) FROM settings_journal_boundaries`).Scan(&n); err != nil {
		o.t.Fatal(err)
	}
	return n
}

func (o *sjOwned) requireRecording(states ...string) {
	o.t.Helper()
	before := map[string]int{}
	for _, s := range states {
		before[s] = o.boundaries(s)
	}
	out := o.scheduler()
	for _, s := range states {
		if n := o.boundaries(s); n <= before[s] {
			o.t.Fatalf("the journal of %s must accept a normal record, %d boundaries became %d:\n%s", s, before[s], n, out)
		}
	}
	o.requireUsable("after the scheduler run")
	o.t.Logf("PROOF scheduler uid %d recorded: %v before", os.Getuid(), before)
}

func (o *sjOwned) requireRefusal(want string, args ...string) {
	o.t.Helper()
	before := o.files()
	rc, out := o.sudo(args...)
	if rc != 1 || !strings.Contains(out, want) {
		o.t.Fatalf("the command must refuse with %q, exit %d: %s", want, rc, out)
	}
	if after := o.files(); !maps.Equal(before, after) {
		o.t.Fatalf("a refusal must change no file, %v became %v", before, after)
	}
	o.t.Logf("PROOF refused: %s", strings.TrimSpace(out))
}

func TestSettingsJournalRealSchedulerSplitKeepsTheSchedulerAccount(t *testing.T) {
	if out, err := exec.Command("sudo", "-n", "true").CombinedOutput(); err != nil || os.Getuid() == 0 {
		if os.Getenv("CI") != "" {
			t.Fatalf("CI must run this test as a normal account that can use sudo, uid %d: %v %s", os.Getuid(), err, out)
		}
		t.Skipf("this test needs a normal account with sudo and no password (%v)", err)
	}
	raw, err := os.ReadFile(sjStampedBinary(t))
	if err != nil {
		t.Fatal(err)
	}
	binDir, err := os.MkdirTemp("/tmp", "sj-owner-bin-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(binDir) })
	bin := filepath.Join(binDir, "go-trader")
	if err := os.WriteFile(bin, raw, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	split := sjOwnedFiles(t, bin, "")
	split.scheduler()
	split.requireRecording(split.db, split.lab)
	helper := func(mode string, args ...string) []string {
		return append([]string{"env", sjRootHelperEnv + "=" + mode, os.Args[0]}, args...)
	}

	t.Run("a root lock file stops recording", func(t *testing.T) {
		o := sjOwnedFiles(t, bin, split.dir)
		if err := os.Remove(stateDBLockPath(o.journals[0])); err != nil {
			t.Fatal(err)
		}
		if rc, out := o.sudo(helper("lock", o.journals[0])...); rc != 0 {
			t.Fatalf("exit %d: %s", rc, out)
		}
		before := o.boundaries(o.db)
		out := o.scheduler()
		if !strings.Contains(out, "primary journal unavailable ("+journalReasonUnavailable) || !strings.Contains(out, "permission denied") || o.boundaries(o.db) != before {
			t.Fatalf("a lock file of root must stop the journal, %d boundaries became %d:\n%s", before, o.boundaries(o.db), out)
		}
		t.Logf("PROOF reproduced: %s", o.files()[filepath.Base(stateDBLockPath(o.journals[0]))])
		o.requireRefusal("run chown", o.bin, "settings-journal", "reset", "--config", o.cfg, "--role", "primary", "--apply")
	})

	t.Run("reset leave-source without lock files", func(t *testing.T) {
		o := sjOwnedFiles(t, bin, split.dir)
		sjEmbedJournal(t, o.db)
		o.removeLocks()
		o.root("reset", "--role", "primary", "--leave-source", "--apply")
		o.requireRecording(o.db, o.lab)
		o.removeLocks()
		if rc, out := o.sudo(helper("stop", "drop-source", "--config", o.cfg, "--role", "primary", "--discard-history", "--apply")...); rc != 7 {
			t.Fatalf("the helper must stop inside the removal, exit %d: %s", rc, out)
		}
		left := o.files()
		if left["state.db-wal"] == "" || left["state.db-shm"] == "" {
			t.Fatalf("a stopped removal must leave the log of the state file, got %v", left)
		}
		o.requireUsable("after a stopped root run")
		t.Logf("PROOF stopped root run left -wal %s and -shm %s", left["state.db-wal"], left["state.db-shm"])
		o.requireRecording(o.db, o.lab)
		o.root("drop-source", "--role", "primary", "--discard-history", "--apply")
		o.requireRecording(o.db, o.lab)
	})

	t.Run("a second state file without its journal lock", func(t *testing.T) {
		o := sjOwnedFiles(t, bin, split.dir)
		sjEmbedJournal(t, o.db)
		if err := os.Remove(stateDBLockPath(o.journals[1])); err != nil {
			t.Fatal(err)
		}
		o.root("reset", "--role", "primary", "--leave-source", "--apply")
		if line := o.files()[filepath.Base(stateDBLockPath(o.journals[1]))]; line == "" {
			t.Fatal("the command must take the journal lock of the second state file")
		}
		o.requireRecording(o.lab, o.db)
	})

	t.Run("existing lock files", func(t *testing.T) {
		o := sjOwnedFiles(t, bin, split.dir)
		identity := func() (out []ledgerFileStamp) {
			for _, p := range o.lock {
				info, err := os.Lstat(p)
				if err != nil {
					t.Fatal(err)
				}
				stamp, err := ledgerStampOf(info)
				if err != nil {
					t.Fatal(err)
				}
				stamp.Size, stamp.Mtime = 0, 0
				out = append(out, stamp)
			}
			return out
		}
		before := identity()
		o.root("reset", "--role", "primary", "--apply")
		if after := identity(); fmt.Sprint(after) != fmt.Sprint(before) {
			t.Fatalf("an existing lock file must stay the same file, %v became %v", before, after)
		}
		o.requireRecording(o.db, o.lab)
	})

	t.Run("refusals before any change", func(t *testing.T) {
		o := sjOwnedFiles(t, bin, split.dir)
		o.removeLocks()
		reset := []string{o.bin, "settings-journal", "reset", "--config", o.cfg, "--role", "primary", "--apply"}
		o.requireRefusal("operation not permitted", append([]string{"setpriv", "--bounding-set=-chown"}, reset...)...)
		for name := range o.files() {
			if strings.HasSuffix(name, ".db") {
				if err := os.Chmod(filepath.Join(o.dir, name), 0o666); err != nil {
					t.Fatal(err)
				}
			}
		}
		o.requireRefusal(settingsJournalAccountRule, append([]string{"-u", "nobody"}, reset...)...)
		if err := os.WriteFile(o.db+"-wal", nil, 0o666); err != nil {
			t.Fatal(err)
		}
		o.requireRefusal(settingsJournalAccountRule, append([]string{"-u", "nobody"}, reset[:len(reset)-1]...)...)
		if err := os.Remove(o.db + "-wal"); err != nil {
			t.Fatal(err)
		}
		victim := filepath.Join(o.dir, "victim")
		if err := os.WriteFile(victim, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(victim, stateDBLockPath(o.journals[1])); err != nil {
			t.Fatal(err)
		}
		o.requireRefusal("not a regular file", reset...)
		if err := os.Remove(stateDBLockPath(o.journals[1])); err != nil {
			t.Fatal(err)
		}
		o.requireRecording(o.db, o.lab)
	})
}
