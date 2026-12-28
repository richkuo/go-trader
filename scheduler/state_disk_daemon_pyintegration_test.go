//go:build pyintegration && linux

package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

const (
	stateDiskTestDirsEnv = "GO_TRADER_STATE_DISK_TEST_DIRS"
	sddMiB               = int64(1) << 20
	sddCritical          = 100 * sddMiB
	sddWarning           = 600 * sddMiB
	sddMargin            = 1150 * sddMiB
	sddFree              = 2000 * sddMiB
)

type sddVolume struct {
	t       *testing.T
	dir     string
	ballast *os.File
	size    int64
}

func newSDDVolume(t *testing.T, mount string) *sddVolume {
	t.Helper()
	dir, err := os.MkdirTemp(mount, "sd")
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(filepath.Join(dir, "ballast"))
	if err != nil {
		t.Fatal(err)
	}
	v := &sddVolume{t: t, dir: dir, ballast: f}
	t.Cleanup(func() {
		f.Close()
		os.RemoveAll(dir)
	})
	if avail, _ := v.space(); avail < sddFree {
		t.Fatalf("%s has %d bytes available, want at least %d", mount, avail, sddFree)
	}
	return v
}

func (v *sddVolume) space() (available, free int64) {
	v.t.Helper()
	var st unix.Statfs_t
	if err := unix.Statfs(v.dir, &st); err != nil {
		v.t.Fatal(err)
	}
	return int64(st.Bavail) * st.Frsize, int64(st.Bfree) * st.Frsize
}

func (v *sddVolume) setAvailable(target int64) {
	v.t.Helper()
	for range 8 {
		available, _ := v.space()
		next := v.size + available - target
		if d := next - v.size; d < sddMiB && d > -sddMiB {
			return
		}
		if next < v.size {
			if err := v.ballast.Truncate(next); err != nil {
				v.t.Fatal(err)
			}
		} else if err := unix.Fallocate(int(v.ballast.Fd()), 0, v.size, next-v.size); err != nil {
			v.t.Fatal(err)
		}
		v.size = next
	}
	available, _ := v.space()
	v.t.Fatalf("available space is %d, want %d", available, target)
}

func (v *sddVolume) fill() {
	v.t.Helper()
	for chunk := 64 * sddMiB; chunk >= 4096; {
		err := unix.Fallocate(int(v.ballast.Fd()), 0, v.size, chunk)
		switch {
		case err == nil:
			v.size += chunk
		case errors.Is(err, unix.ENOSPC):
			var st unix.Stat_t
			if err := unix.Fstat(int(v.ballast.Fd()), &st); err != nil {
				v.t.Fatal(err)
			}
			v.size = max(v.size, st.Size)
			chunk /= 2
		case errors.Is(err, unix.EINTR):
		default:
			v.t.Fatal(err)
		}
	}
}

type sddFixture struct {
	*pmdFixture
	t *testing.T
}

func newSDDFixture(t *testing.T) *sddFixture {
	return &sddFixture{pmdFixture: newPMDFixture(t), t: t}
}

func (f *sddFixture) config(name string, mutate func(map[string]any)) string {
	f.t.Helper()
	return f.e.writeConfig(name, func(doc map[string]any) {
		doc["interval_seconds"] = 5
		f.owners(doc)
		mutate(doc)
	})
}

func (f *sddFixture) owners(doc map[string]any) {
	doc["discord"] = map[string]any{"enabled": true, "owner_id": slashTestOwner, "channels": map[string]string{"hyperliquid-paper": "6001"}}
	doc["telegram"] = map[string]any{"enabled": true, "owner_chat_id": pmdTelegramOwner, "channels": map[string]string{"hyperliquid-paper": "-1006001"}}
}

func (f *sddFixture) start(cfg string) *mrpDaemon {
	f.t.Helper()
	port := htfITFreePort(f.t)
	d := f.e.startDaemon(cfg, port, f.env...)
	f.until(d, "the status server", func() bool { return f.get(d, "/status", nil) == nil })
	return d
}

func (f *sddFixture) get(d *mrpDaemon, path string, out any) error {
	req, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d%s", d.port, path), nil)
	req.Header.Set("Authorization", "Bearer "+f.e.token)
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s returned %d", path, resp.StatusCode)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func (f *sddFixture) until(d *mrpDaemon, what string, cond func() bool) {
	f.t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for !cond() {
		select {
		case <-d.exited:
			f.t.Fatalf("the daemon exited while waiting for %s:\n%s", what, d.output())
		default:
		}
		if time.Now().After(deadline) {
			f.t.Fatalf("timed out waiting for %s; discord %v telegram %v status %+v\n%s", what, f.notices("discord"), f.notices("telegram"), f.rows(d), d.output())
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func (f *sddFixture) rows(d *mrpDaemon) map[string]stateDiskFileSystemView {
	var doc struct {
		StateDiskSpace *stateDiskView `json:"state_disk_space"`
	}
	out := map[string]stateDiskFileSystemView{}
	if err := f.get(d, "/status", &doc); err != nil || doc.StateDiskSpace == nil {
		return out
	}
	for _, v := range doc.StateDiskSpace.FileSystems {
		out[strings.Join(v.Roles, "+")] = v
	}
	return out
}

func (f *sddFixture) level(d *mrpDaemon, row, level, announced string) stateDiskFileSystemView {
	f.t.Helper()
	var got stateDiskFileSystemView
	f.until(d, row+" at level "+level, func() bool {
		got = f.rows(d)[row]
		return got.Level == level && got.AnnouncedLevel == announced
	})
	return got
}

func (f *sddFixture) notices(service string) []string {
	needles := map[string]string{"discord": `"content":"`, "telegram": `"text":"`}
	f.services.mu.Lock()
	defer f.services.mu.Unlock()
	out := []string{}
	for key, bodies := range f.services.bodies {
		if !strings.HasPrefix(key, service+".") {
			continue
		}
		for _, body := range bodies {
			_, text, ok := strings.Cut(body, needles[service]+"**STATE DISK SPACE ")
			if !ok {
				continue
			}
			kind, rest, _ := strings.Cut(text, "**")
			_, roles, _ := strings.Cut(rest, "file system: ")
			roles, _, _ = strings.Cut(roles, ".")
			if strings.HasSuffix(key, "_hung") {
				kind = "HUNG " + kind
			}
			out = append(out, roles+" "+kind)
		}
	}
	return out
}

func (f *sddFixture) want(d *mrpDaemon, service string, notices ...string) {
	f.t.Helper()
	tally := func(list []string) map[string]int {
		out := map[string]int{}
		for _, n := range list {
			out[n]++
		}
		return out
	}
	f.until(d, fmt.Sprintf("%s notices %v", service, notices), func() bool { return len(f.notices(service)) >= len(notices) })
	if got := f.notices(service); !reflect.DeepEqual(tally(got), tally(notices)) {
		f.t.Fatalf("%s notices %q, want %q\n%s", service, got, notices, d.output())
	}
}

func (f *sddFixture) progress(d *mrpDaemon) {
	f.t.Helper()
	read := func() (int, string) {
		var status struct {
			CycleCount int `json:"cycle_count"`
		}
		var health struct {
			RunEvidence struct {
				LastStateSave string `json:"last_state_save"`
			} `json:"run_evidence"`
		}
		if f.get(d, "/status", &status) != nil || f.get(d, "/health", &health) != nil {
			return 0, ""
		}
		return status.CycleCount, health.RunEvidence.LastStateSave
	}
	var cycle int
	var saved string
	f.until(d, "the first save", func() bool {
		cycle, saved = read()
		return cycle > 0 && saved != ""
	})
	f.until(d, "later cycles and saves", func() bool {
		c, s := read()
		return c >= cycle+2 && s != "" && s != saved
	})
}

func (f *sddFixture) terminate(d *mrpDaemon, limit time.Duration) {
	f.t.Helper()
	if err := d.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		f.t.Fatal(err)
	}
	select {
	case <-d.exited:
	case <-time.After(limit):
		f.t.Fatalf("the daemon did not exit within %s of SIGTERM:\n%s", limit, d.output())
	}
}

func TestStateDiskDaemon(t *testing.T) {
	dirs := strings.Split(os.Getenv(stateDiskTestDirsEnv), ":")
	if len(dirs) != 3 {
		t.Skipf("%s must name three mounted directories", stateDiskTestDirsEnv)
	}
	t.Run("episode", func(t *testing.T) {
		t.Parallel()
		stateDiskDaemonEpisode(t, newSDDVolume(t, dirs[0]), newSDDVolume(t, dirs[1]))
	})
	t.Run("one file system", func(t *testing.T) {
		t.Parallel()
		v := newSDDVolume(t, dirs[2])
		stateDiskDaemonCriticalStart(t, v)
		stateDiskSilentModes(t, v)
		stateDiskDaemonFailedCommit(t, v)
	})
}

func stateDiskDaemonEpisode(t *testing.T, a, b *sddVolume) {
	f := newSDDFixture(t)
	sourceDir := filepath.Join(b.dir, "source")
	for _, dir := range []string{filepath.Join(a.dir, "live"), filepath.Join(a.dir, "paper"), sourceDir} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	source := mrpPaperManualStrategy("sd-source", "short")
	source["paper_source"] = "alt"
	cfg := f.config("episode.json", func(doc map[string]any) {
		doc["db_file"] = filepath.Join(a.dir, "live", "state.db")
		doc["paper_db_file"] = filepath.Join(a.dir, "paper", "state.db")
		doc["paper_sources"] = []any{map[string]any{"id": "alt", "db_file": filepath.Join(sourceDir, "state.db")}}
		doc["strategies"] = []any{mrpPaperManualStrategy("sd-paper", "short"), source}
	})
	const shared, other = "primary+paper+primary journal+paper journal", "paper:alt+paper:alt journal"
	d := f.start(cfg)
	f.level(d, shared, stateDiskLevelOK, "")
	f.level(d, other, stateDiskLevelOK, "")

	f.services.setTelegramHang(pmdTelegramOwner)
	b.setAvailable(sddWarning)
	f.want(d, "discord", "paper:alt, paper:alt journal WARNING")
	f.want(d, "telegram", "paper:alt, paper:alt journal HUNG WARNING")
	f.progress(d)

	if err := os.Chmod(sourceDir, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(sourceDir, 0o700) })
	if v := f.level(d, other, stateDiskLevelUnknown, stateDiskLevelWarning); v.Reason != stateDiskReasonReadFailed || v.AvailableBytes != nil {
		t.Fatalf("a failed reading must show unknown with no values: %+v", v)
	}
	f.progress(d)
	if err := os.Chmod(sourceDir, 0o700); err != nil {
		t.Fatal(err)
	}
	f.services.setTelegramHang("")
	b.setAvailable(sddFree)
	a.setAvailable(sddWarning)
	f.level(d, other, stateDiskLevelOK, "")
	view := f.level(d, shared, stateDiskLevelWarning, stateDiskLevelWarning)
	available, free := a.space()
	if diff := int64(*view.AvailableBytes) - available; diff > 4*sddMiB || diff < -4*sddMiB || free-available < 64*sddMiB {
		t.Fatalf("available_bytes %d must be the unprivileged value %d (with the root reserve %d)", *view.AvailableBytes, available, free)
	}
	discord := []string{"paper:alt, paper:alt journal WARNING", "paper:alt, paper:alt journal RECOVERED", "primary, paper, primary journal, paper journal WARNING"}
	telegram := []string{"paper:alt, paper:alt journal HUNG WARNING", "primary, paper, primary journal, paper journal WARNING"}
	f.want(d, "discord", discord...)
	f.want(d, "telegram", telegram...)

	a.setAvailable(sddCritical)
	f.level(d, shared, stateDiskLevelCritical, stateDiskLevelCritical)
	discord = append(discord, "primary, paper, primary journal, paper journal CRITICAL")
	telegram = append(telegram, "primary, paper, primary journal, paper journal CRITICAL")
	time.Sleep(2 * stateDiskInterval)
	a.setAvailable(sddWarning)
	f.level(d, shared, stateDiskLevelWarning, stateDiskLevelCritical)
	a.setAvailable(sddMargin)
	f.level(d, shared, stateDiskLevelOK, stateDiskLevelCritical)
	f.want(d, "discord", discord...)
	f.want(d, "telegram", telegram...)

	a.setAvailable(sddFree)
	f.level(d, shared, stateDiskLevelOK, "")
	a.setAvailable(sddWarning)
	f.level(d, shared, stateDiskLevelWarning, stateDiskLevelWarning)
	f.want(d, "discord", append(discord, "primary, paper, primary journal, paper journal RECOVERED", "primary, paper, primary journal, paper journal WARNING")...)
	f.want(d, "telegram", append(telegram, "primary, paper, primary journal, paper journal RECOVERED", "primary, paper, primary journal, paper journal WARNING")...)
	f.progress(d)
	d.stop()
}

func stateDiskDaemonCriticalStart(t *testing.T, v *sddVolume) {
	f := newSDDFixture(t)
	cfg := f.config("critical.json", func(doc map[string]any) {
		doc["db_file"] = filepath.Join(v.dir, "critical.db")
		doc["strategies"] = []any{mrpPaperManualStrategy("sd-critical", "short")}
	})
	v.setAvailable(sddCritical)
	d := f.start(cfg)
	f.want(d, "discord", "primary CRITICAL")
	f.want(d, "telegram", "primary CRITICAL")
	f.progress(d)
	if err := d.cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	d.waitLog("the reload", 60*time.Second, func(s string) bool { return strings.Contains(s, "[reload] Config reload applied") })
	time.Sleep(2 * stateDiskInterval)
	f.level(d, "primary", stateDiskLevelCritical, stateDiskLevelCritical)
	f.want(d, "discord", "primary CRITICAL")
	f.want(d, "telegram", "primary CRITICAL")
	d.stop()

	f.services.setTelegramHang(pmdTelegramOwner)
	d = f.start(cfg)
	f.want(d, "discord", "primary CRITICAL", "primary CRITICAL")
	f.want(d, "telegram", "primary CRITICAL", "primary HUNG CRITICAL")
	f.terminate(d, 20*time.Second)
}

func stateDiskSilentModes(t *testing.T, v *sddVolume) {
	f := newSDDFixture(t)
	v.setAvailable(sddCritical)
	sock := filepath.Join(v.dir, "feed.sock")
	base := map[string]any{"db_file": filepath.Join(v.dir, "silent.db"), "strategies": []any{mrpPaperManualStrategy("sd-silent", "short")}}
	own := f.config("silent.json", func(doc map[string]any) {
		for k, val := range base {
			doc[k] = val
		}
	})
	consumer := f.config("consumer.json", func(doc map[string]any) {
		for k, val := range base {
			doc[k] = val
		}
		doc["market_feed"] = "shared"
		doc["shared_market_feed"] = map[string]any{"primary_socket": sock}
	})
	port := htfITFreePort(t)
	feedDoc := map[string]any{"config_version": CurrentConfigVersion, "role": configRoleFeed, "status_port": port,
		"feed": map[string]any{"source": "websocket", "socket_path": sock, "consumer_configs": []string{consumer}}}
	f.owners(feedDoc)
	blob, err := json.Marshal(feedDoc)
	if err != nil {
		t.Fatal(err)
	}
	feedCfg := filepath.Join(v.dir, "feed.json")
	if err := os.WriteFile(feedCfg, blob, 0o600); err != nil {
		t.Fatal(err)
	}
	feed := f.e.startDaemon(feedCfg, port, f.env...)
	feed.waitLog("the feed socket", 60*time.Second, func(string) bool { _, err := os.Stat(sock); return err == nil })
	started := time.Now()

	once := f.once(t, own)
	summary := f.run(t, own, "--summary=hyperliquid-paper")
	if summary.code != 0 {
		t.Fatalf("the summary run failed:\n%s", summary)
	}
	time.Sleep(time.Until(started.Add(2 * stateDiskInterval)))
	feed.stop()
	for name, out := range map[string]string{"--once": once.stdout + once.stderr, "--summary": summary.stdout + summary.stderr, "feed": feed.output()} {
		if strings.Contains(out, "[state-disk]") {
			t.Fatalf("%s ran the state disk monitor:\n%s", name, out)
		}
	}
	if d, tg := f.notices("discord"), f.notices("telegram"); len(d)+len(tg) != 0 {
		t.Fatalf("a silent mode sent disk notices: discord %v telegram %v", d, tg)
	}
}

func stateDiskDaemonFailedCommit(t *testing.T, v *sddVolume) {
	f := newSDDFixture(t)
	dbPath := filepath.Join(v.dir, "commit.db")
	cfg := f.config("commit.json", func(doc map[string]any) {
		doc["db_file"] = dbPath
		doc["strategies"] = []any{mrpPaperManualStrategy("sd-commit", "short")}
	})
	v.setAvailable(sddFree)
	d := f.start(cfg)
	f.progress(d)
	f.level(d, "primary+primary journal", stateDiskLevelOK, "")

	db, err := sql.Open("sqlite", "file:"+dbPath+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var rows int
	if _, err := conn.ExecContext(context.Background(), "BEGIN"); err != nil {
		t.Fatal(err)
	}
	if err := conn.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM strategies").Scan(&rows); err != nil {
		t.Fatal(err)
	}
	v.fill()
	d.waitLog("three failed saves", 120*time.Second, func(s string) bool {
		return strings.Contains(s, "[CRITICAL] Save state failed for the") && strings.Contains(s, "(3/3)") && strings.Contains(s, "full")
	})
	f.until(d, "the partition hold", func() bool {
		var health struct {
			RunEvidence struct {
				Held map[string]map[string]string `json:"held"`
			} `json:"run_evidence"`
		}
		return f.get(d, "/health", &health) == nil && health.RunEvidence.Held["sd-commit"]["reason"] == runEvidenceHeldSaveBlocked
	})
	f.want(d, "discord", "primary, primary journal CRITICAL")
	t.Logf("the hold is active with %s bytes available", strconv.FormatUint(*f.level(d, "primary+primary journal", stateDiskLevelCritical, stateDiskLevelCritical).AvailableBytes, 10))
	conn.Close()
	v.setAvailable(sddFree)
	f.want(d, "discord", "primary, primary journal CRITICAL", "primary, primary journal RECOVERED")
	f.progress(d)
	d.stop()
}
