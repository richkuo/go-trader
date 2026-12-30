package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
)

const (
	sdmMiB     = uint64(1) << 20
	sdmGiB     = uint64(1) << 30
	sdmToken   = "state-disk-status-token"
	sdmShared  = uint64(11)
	sdmOther   = uint64(22)
	sdmJournal = uint64(33)
)

type sdmVolume struct {
	available uint64
	blocks    uint64
	err       error
	gate      chan struct{}
	reads     int
	active    int
	maxActive int
}

type sdmSystem struct {
	mu      sync.Mutex
	files   map[string]stateDiskFile
	volumes map[uint64]*sdmVolume
}

func (s *sdmSystem) file(path string) (stateDiskFile, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, ok := s.files[path]
	if !ok {
		return stateDiskFile{}, fmt.Errorf("%s: %w", path, fs.ErrNotExist)
	}
	return f, nil
}

func (s *sdmSystem) space(path string) (stateDiskSpace, error) {
	s.mu.Lock()
	v := s.volumes[s.files[path].Device]
	v.reads++
	v.active++
	v.maxActive = max(v.maxActive, v.active)
	gate, err := v.gate, v.err
	out := stateDiskSpace{Available: v.available, TotalBlocks: v.blocks}
	s.mu.Unlock()
	if gate != nil {
		<-gate
	}
	s.mu.Lock()
	v.active--
	s.mu.Unlock()
	return out, err
}

func (s *sdmSystem) set(device uint64, change func(v *sdmVolume)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	change(s.volumes[device])
}

func (s *sdmSystem) volume(device uint64) sdmVolume {
	s.mu.Lock()
	defer s.mu.Unlock()
	return *s.volumes[device]
}

type sdmHarness struct {
	t       *testing.T
	dir     string
	store   *StateStore
	state   *AppState
	system  *sdmSystem
	monitor *stateDiskMonitor
	url     string
	cancel  context.CancelFunc
	stopped chan struct{}

	delivery *alertDeliveryService
	log      alertLog

	mu      sync.Mutex
	notices []string
	replies map[string]string
	release chan struct{}
	held    chan struct{}
}

func newSDMHarness(t *testing.T, telegramOwners ...string) *sdmHarness {
	t.Helper()
	h := &sdmHarness{t: t, dir: t.TempDir(), replies: map[string]string{}, release: make(chan struct{}), held: make(chan struct{}), stopped: make(chan struct{})}
	cfg := &Config{
		DBFile:       filepath.Join(h.dir, "live", "state.db"),
		PaperDBFile:  filepath.Join(h.dir, "paper", "state.db"),
		PaperSources: []PaperSourceConfig{{ID: "alt", DBFile: filepath.Join(h.dir, "alt", "state.db")}},
	}
	layout, err := resolveStorageLayout(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ident, err := buildStorageIdentityMap(cfg, layout)
	if err != nil {
		t.Fatal(err)
	}
	if h.store, err = OpenStateStore(layout, ident); err != nil {
		t.Fatal(err)
	}
	h.state = NewAppState()
	h.system = &sdmSystem{files: map[string]stateDiskFile{}, volumes: map[uint64]*sdmVolume{
		sdmShared:  {available: 100 * sdmGiB, blocks: 1},
		sdmOther:   {available: 100 * sdmGiB, blocks: 1},
		sdmJournal: {available: 100 * sdmGiB, blocks: 1},
	}}
	for i, spec := range layout.Files {
		f := stateDiskFile{Device: sdmShared, Inode: uint64(i + 1), Size: sdmGiB}
		if spec.Role == paperSourceRole("alt") {
			f = stateDiskFile{Device: sdmOther, Inode: 1, Size: 10 * sdmMiB}
		}
		h.system.files[spec.Canonical] = f
	}

	services := httptest.NewServer(http.HandlerFunc(h.serveNotice))
	target, _ := url.Parse(services.URL)
	client := &http.Client{Transport: alertHostRewrite{target: target}}
	session, err := discordgo.New("Bot state-disk-token")
	if err != nil {
		t.Fatal(err)
	}
	session.Client = client
	backends := []notifierBackend{{notifier: &DiscordNotifier{transport: session}, ownerID: "123"}}
	for _, owner := range telegramOwners {
		backends = append(backends, notifierBackend{notifier: &TelegramNotifier{botToken: "tg-token", client: client, baseURL: services.URL + "/bot"}, ownerID: owner, plainText: true})
	}

	h.delivery = newAlertDeliveryService(h.log.logf)
	h.delivery.attemptLimit = 2 * time.Second
	h.monitor = newStateDiskMonitor(h.store.Layout(), NewMultiNotifier(backends...), h.delivery)
	h.monitor.interval, h.monitor.readDeadline, h.monitor.logf = 200*time.Millisecond, 150*time.Millisecond, h.log.logf
	h.monitor.readFile, h.monitor.readSpace = h.system.file, h.system.space
	var mu sync.RWMutex
	ss := NewStatusServer(h.state, &mu, sdmToken, nil, h.store)
	ss.stateDisk = h.monitor
	status := httptest.NewServer(http.HandlerFunc(ss.handleStatus))
	h.url = status.URL

	ctx, cancel := context.WithCancel(context.Background())
	h.cancel = cancel
	started := false
	t.Cleanup(func() {
		cancel()
		h.delivery.stop()
		if started {
			<-h.stopped
		}
		close(h.release)
		h.system.mu.Lock()
		for _, v := range h.system.volumes {
			if v.gate != nil {
				close(v.gate)
			}
		}
		h.system.mu.Unlock()
		status.Close()
		services.Close()
		h.store.Close()
	})
	first := h.views()
	if len(first) != 3 || first["alt"].Level != stateDiskLevelUnknown || first["alt"].Reason != stateDiskReasonNotSampled || first["alt"].AvailableBytes != nil {
		t.Fatalf("status before the first reading: %+v", first)
	}
	started = true
	go func() {
		defer close(h.stopped)
		h.monitor.run(ctx)
	}()
	return h
}

func (h *sdmHarness) serveNotice(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if strings.HasSuffix(r.URL.Path, "/users/@me/channels") {
		io.WriteString(w, `{"id":"777","type":1}`)
		return
	}
	var body struct {
		Content string `json:"content"`
		ChatID  string `json:"chat_id"`
		Text    string `json:"text"`
	}
	json.NewDecoder(r.Body).Decode(&body)
	dest, text := "discord", body.Content
	if body.ChatID != "" {
		dest, text = body.ChatID, body.Text
	}
	kind := "other"
	for _, k := range []string{"WARNING", "CRITICAL", "RECOVERED"} {
		if strings.HasPrefix(text, "**STATE DISK SPACE "+k+"**") {
			kind = k
		}
	}
	files := "shared"
	switch {
	case strings.HasSuffix(text, ": paper:alt."):
		files = "alt"
	case strings.HasSuffix(text, ": primary journal."):
		files = "journal"
	}
	h.mu.Lock()
	h.notices = append(h.notices, dest+" "+files+" "+kind)
	reply, held := h.replies[dest], h.held
	h.mu.Unlock()
	switch reply {
	case "fail":
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `{"ok":false,"description":"refused"}`)
	case "hang":
		<-h.release
	default:
		if reply == "hold" {
			select {
			case <-held:
			case <-h.release:
			}
		}
		io.WriteString(w, `{"id":"1","ok":true,"result":{"message_id":1}}`)
	}
}

func (h *sdmHarness) answer(dest, reply string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.replies[dest] = reply
}

func (h *sdmHarness) deliverHeld() {
	h.mu.Lock()
	defer h.mu.Unlock()
	close(h.held)
	h.held = make(chan struct{})
}

func (h *sdmHarness) sent(dest string) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := []string{}
	for _, n := range h.notices {
		if rest, ok := strings.CutPrefix(n, dest+" "); ok {
			out = append(out, rest)
		}
	}
	return out
}

func (h *sdmHarness) get(token string) (int, []byte) {
	h.t.Helper()
	req, _ := http.NewRequest(http.MethodGet, h.url, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, body
}

func (h *sdmHarness) views() map[string]stateDiskFileSystemView {
	h.t.Helper()
	code, body := h.get(sdmToken)
	var doc struct {
		StateDiskSpace *stateDiskView `json:"state_disk_space"`
	}
	if err := json.Unmarshal(body, &doc); err != nil || code != http.StatusOK || doc.StateDiskSpace == nil {
		h.t.Fatalf("status %d (%v): %s", code, err, body)
	}
	if strings.Contains(string(body), h.dir) {
		h.t.Fatalf("the status response shows a host path: %s", body)
	}
	out := map[string]stateDiskFileSystemView{}
	for _, v := range doc.StateDiskSpace.FileSystems {
		if v.Level == stateDiskLevelUnknown && (v.AvailableBytes != nil || v.WarningBytes != 0 || v.CriticalBytes != 0 || v.RecoveryBytes != 0) {
			h.t.Fatalf("an unknown row carries byte values: %+v", v)
		}
		key := strings.Join(v.Roles, "+")
		out[strings.TrimPrefix(key, "paper:")] = v
	}
	return out
}

func (h *sdmHarness) until(what string, cond func() bool) {
	h.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			h.t.Fatalf("timed out waiting for %s: status %+v, notices %v", what, h.views(), h.notices)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (h *sdmHarness) drop(device, available uint64) {
	h.system.set(device, func(v *sdmVolume) { v.available = available })
}

func (h *sdmHarness) sampled(row string, available uint64, level, announced string) {
	h.t.Helper()
	h.until(row+" at "+level, func() bool {
		v := h.views()[row]
		return v.Level == level && v.AvailableBytes != nil && *v.AvailableBytes == available && v.AnnouncedLevel == announced && v.SampledAt != ""
	})
}

func (h *sdmHarness) rounds(device uint64, n int) {
	h.t.Helper()
	start := h.system.volume(device).reads
	h.until("more readings", func() bool { return h.system.volume(device).reads >= start+n })
}

func (h *sdmHarness) want(dest string, notices ...string) {
	h.t.Helper()
	if notices == nil {
		notices = []string{}
	}
	h.until(dest+" notices", func() bool { return len(h.sent(dest)) >= len(notices) })
	if got := h.sent(dest); !reflect.DeepEqual(got, notices) {
		h.t.Fatalf("%s notices %q, want %q", dest, got, notices)
	}
}

func (h *sdmHarness) saves() {
	h.t.Helper()
	outcomes := h.store.SaveAllCycle(h.state, nil)
	if len(outcomes) != 3 {
		h.t.Fatalf("save outcomes %v, want three partitions", outcomes)
	}
	for part, err := range outcomes {
		if err != nil {
			h.t.Fatalf("save of %s: %v", part, err)
		}
	}
}

const sdmSharedRow = "primary+paper"

func TestStateDiskMonitorGrouping(t *testing.T) {
	h := newSDMHarness(t)
	h.sampled(sdmSharedRow, 100*sdmGiB, stateDiskLevelOK, "")
	h.sampled("alt", 100*sdmGiB, stateDiskLevelOK, "")
	views := h.views()
	if len(views) != 2 {
		t.Fatalf("two file systems must give two rows: %+v", views)
	}
	if v := views[sdmSharedRow]; v.WarningBytes != 4*sdmGiB || v.CriticalBytes != 2*sdmGiB || v.RecoveryBytes != 4*sdmGiB+256*sdmMiB {
		t.Fatalf("shared thresholds must use both files: %+v", v)
	}
	if v := views["alt"]; v.WarningBytes != sdmGiB || v.CriticalBytes != 256*sdmMiB || v.RecoveryBytes != sdmGiB+256*sdmMiB {
		t.Fatalf("a small file must use the fixed minimums: %+v", v)
	}
	if code, _ := h.get("wrong"); code != http.StatusUnauthorized {
		t.Fatalf("a request with a wrong token got %d", code)
	}

	h.rounds(sdmShared, 5)
	shared, other := h.system.volume(sdmShared), h.system.volume(sdmOther)
	if d := shared.reads - other.reads; d < -1 || d > 1 || shared.maxActive != 1 {
		t.Fatalf("two files on one file system must give one space reading for each interval: shared %+v other %+v", shared, other)
	}

	h.drop(sdmShared, 3*sdmGiB)
	h.sampled(sdmSharedRow, 3*sdmGiB, stateDiskLevelWarning, stateDiskLevelWarning)
	h.want("discord", "shared WARNING")
	h.sampled("alt", 100*sdmGiB, stateDiskLevelOK, "")
	h.drop(sdmOther, 0)
	h.sampled("alt", 0, stateDiskLevelCritical, stateDiskLevelCritical)
	h.want("discord", "shared WARNING", "alt CRITICAL")
	h.drop(sdmShared, 90*sdmGiB)
	h.sampled(sdmSharedRow, 90*sdmGiB, stateDiskLevelOK, "")
	h.want("discord", "shared WARNING", "alt CRITICAL", "shared RECOVERED")
	h.sampled("alt", 0, stateDiskLevelCritical, stateDiskLevelCritical)
	h.drop(sdmOther, 90*sdmGiB)
	h.want("discord", "shared WARNING", "alt CRITICAL", "shared RECOVERED", "alt RECOVERED")
}

func TestStateDiskMonitorEpisode(t *testing.T) {
	h := newSDMHarness(t, "555")
	h.sampled("alt", 100*sdmGiB, stateDiskLevelOK, "")
	both := func(notices ...string) {
		t.Helper()
		h.want("discord", notices...)
		h.want("555", notices...)
	}
	h.drop(sdmOther, sdmGiB)
	h.sampled("alt", sdmGiB, stateDiskLevelWarning, stateDiskLevelWarning)
	both("alt WARNING")
	h.drop(sdmOther, 256*sdmMiB)
	h.sampled("alt", 256*sdmMiB, stateDiskLevelCritical, stateDiskLevelCritical)
	both("alt WARNING", "alt CRITICAL")
	h.drop(sdmOther, 512*sdmMiB)
	h.sampled("alt", 512*sdmMiB, stateDiskLevelWarning, stateDiskLevelCritical)
	h.drop(sdmOther, sdmGiB+256*sdmMiB)
	h.sampled("alt", sdmGiB+256*sdmMiB, stateDiskLevelOK, stateDiskLevelCritical)
	h.drop(sdmOther, 512*sdmMiB)
	h.sampled("alt", 512*sdmMiB, stateDiskLevelWarning, stateDiskLevelCritical)
	h.drop(sdmOther, 100*sdmMiB)
	h.sampled("alt", 100*sdmMiB, stateDiskLevelCritical, stateDiskLevelCritical)
	h.rounds(sdmOther, 3)
	both("alt WARNING", "alt CRITICAL")
	h.drop(sdmOther, sdmGiB+256*sdmMiB+1)
	h.sampled("alt", sdmGiB+256*sdmMiB+1, stateDiskLevelOK, "")
	both("alt WARNING", "alt CRITICAL", "alt RECOVERED")
	h.drop(sdmOther, 512*sdmMiB)
	both("alt WARNING", "alt CRITICAL", "alt RECOVERED", "alt WARNING")
	h.rounds(sdmOther, 3)
	both("alt WARNING", "alt CRITICAL", "alt RECOVERED", "alt WARNING")
}

func TestStateDiskMonitorStalledRead(t *testing.T) {
	h := newSDMHarness(t)
	h.drop(sdmShared, sdmGiB)
	h.want("discord", "shared CRITICAL")

	gate := make(chan struct{})
	h.system.set(sdmShared, func(v *sdmVolume) { v.gate, v.available, v.maxActive = gate, 90*sdmGiB, 0 })
	unknown := func(reason string) {
		t.Helper()
		h.until(reason, func() bool {
			v := h.views()[sdmSharedRow]
			return v.Level == stateDiskLevelUnknown && v.Reason == reason && v.AnnouncedLevel == stateDiskLevelCritical
		})
	}
	unknown(stateDiskReasonReadTimeout)
	h.rounds(sdmOther, 4)
	if v := h.system.volume(sdmShared); v.active != 1 || v.maxActive != 1 {
		t.Fatalf("a stalled reading must stay the only one of its file system: %+v", v)
	}
	h.saves()
	h.drop(sdmOther, 512*sdmMiB)
	h.want("discord", "shared CRITICAL", "alt WARNING")

	h.system.set(sdmShared, func(v *sdmVolume) { v.gate, v.err = nil, errors.New("input/output error") })
	close(gate)
	unknown(stateDiskReasonReadFailed)
	h.rounds(sdmShared, 2)
	h.system.set(sdmShared, func(v *sdmVolume) { v.err, v.blocks = nil, 0 })
	h.rounds(sdmShared, 3)
	unknown(stateDiskReasonReadFailed)
	h.system.mu.Lock()
	for path, f := range h.system.files {
		if strings.Contains(path, filepath.Join("paper", "state.db")) {
			f.Device = sdmOther
			h.system.files[path] = f
		}
	}
	h.system.mu.Unlock()
	unknown(stateDiskReasonChanged)
	h.want("discord", "shared CRITICAL", "alt WARNING")

	h.system.mu.Lock()
	for path, f := range h.system.files {
		if strings.Contains(path, filepath.Join("paper", "state.db")) {
			f.Device = sdmShared
			h.system.files[path] = f
		}
	}
	h.system.volumes[sdmShared].blocks = 1
	h.system.mu.Unlock()
	h.sampled(sdmSharedRow, 90*sdmGiB, stateDiskLevelOK, "")
	h.want("discord", "shared CRITICAL", "alt WARNING", "shared RECOVERED")
}

func TestStateDiskMonitorDelivery(t *testing.T) {
	h := newSDMHarness(t, "refused", "hung")
	h.answer("refused", "fail")
	h.answer("hung", "hang")
	h.sampled("alt", 100*sdmGiB, stateDiskLevelOK, "")
	h.drop(sdmOther, 512*sdmMiB)
	h.want("discord", "alt WARNING")
	h.want("refused", "alt WARNING")
	h.want("hung", "alt WARNING")
	h.saves()
	h.sampled("alt", 512*sdmMiB, stateDiskLevelWarning, stateDiskLevelWarning)
	h.drop(sdmOther, 90*sdmGiB)
	h.want("discord", "alt WARNING", "alt RECOVERED")
	h.rounds(sdmOther, 5)
	h.want("refused", "alt WARNING")
	h.want("hung", "alt WARNING")

	h.drop(sdmOther, 100*sdmMiB)
	h.want("hung", "alt WARNING", "alt CRITICAL")
	h.want("discord", "alt WARNING", "alt RECOVERED", "alt CRITICAL")
	h.cancel()
	select {
	case <-h.stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("the monitor did not return while a send was outstanding")
	}
	h.saves()
	h.until("an overdue row", func() bool {
		v := h.views()["alt"]
		return v.Level == stateDiskLevelUnknown && v.Reason == stateDiskReasonOverdue && v.AnnouncedLevel == stateDiskLevelCritical
	})

	t.Run("replacement and deferred recovery", stateDiskDeferredRecovery)
}

func stateDiskDeferredRecovery(t *testing.T) {
	h := newSDMHarness(t, "555")
	h.delivery.attemptLimit = 60 * time.Second
	h.sampled("alt", 100*sdmGiB, stateDiskLevelOK, "")
	h.sampled(sdmSharedRow, 100*sdmGiB, stateDiskLevelOK, "")
	logged := func(line string) {
		t.Helper()
		h.until(line, func() bool { return len(h.log.containing(line)) == 1 })
	}

	h.answer("555", "hold")
	h.drop(sdmOther, 512*sdmMiB)
	want := []string{"alt WARNING"}
	h.want("555", want...)
	h.drop(sdmShared, 3*sdmGiB)
	h.want("discord", "alt WARNING", "shared WARNING")
	h.drop(sdmShared, sdmGiB)
	logged("primary, paper: the warning notice to the telegram owner was not sent; a newer critical notice replaced it")
	h.drop(sdmOther, 90*sdmGiB)
	h.want("discord", "alt WARNING", "shared WARNING", "shared CRITICAL", "alt RECOVERED")
	h.saves()
	h.want("555", want...)
	h.answer("555", "")
	h.deliverHeld()
	h.until("the held notices", func() bool { return len(h.sent("555")) == 3 })
	if got := h.sent("555"); !slices.Contains(got, "shared CRITICAL") || !slices.Contains(got, "alt RECOVERED") {
		t.Fatalf("after a late confirmation: %q", got)
	}
	want = h.sent("555")
	h.drop(sdmShared, 90*sdmGiB)
	want = append(want, "shared RECOVERED")
	h.want("555", want...)

	h.answer("555", "hold")
	h.drop(sdmOther, 512*sdmMiB)
	want = append(want, "alt WARNING")
	h.want("555", want...)
	h.drop(sdmOther, 90*sdmGiB)
	h.sampled("alt", 90*sdmGiB, stateDiskLevelOK, "")
	h.drop(sdmOther, 512*sdmMiB)
	h.sampled("alt", 512*sdmMiB, stateDiskLevelWarning, stateDiskLevelWarning)
	h.answer("555", "")
	h.deliverHeld()
	logged("paper:alt: the recovery notice to the telegram owner was not sent; a newer warning notice replaced it")
	want = append(want, "alt WARNING")
	h.want("555", want...)
	h.drop(sdmOther, 90*sdmGiB)
	want = append(want, "alt RECOVERED")
	h.want("555", want...)

	h.answer("555", "fail")
	h.drop(sdmOther, 512*sdmMiB)
	want = append(want, "alt WARNING")
	h.want("555", want...)
	logged("paper:alt: the warning notice to the telegram owner has outcome failed and is not sent again")
	h.answer("555", "hold")
	h.drop(sdmOther, 100*sdmMiB)
	want = append(want, "alt CRITICAL")
	h.want("555", want...)
	h.drop(sdmOther, 90*sdmGiB)
	h.sampled("alt", 90*sdmGiB, stateDiskLevelOK, "")
	h.answer("555", "")
	h.deliverHeld()
	want = append(want, "alt RECOVERED")
	h.want("555", want...)
	h.rounds(sdmOther, 3)
	h.want("555", want...)
}

func TestStateDiskMonitorWatchesTheSettingsJournalFiles(t *testing.T) {
	h := newSDMHarness(t)
	journal := h.store.JournalLayout()[0].Path
	place := func(f *stateDiskFile) {
		h.system.mu.Lock()
		defer h.system.mu.Unlock()
		if f == nil {
			delete(h.system.files, journal)
			return
		}
		h.system.files[journal] = *f
	}
	onlyStates := func(when string) {
		t.Helper()
		h.rounds(sdmShared, 3)
		h.sampled(sdmSharedRow, 100*sdmGiB, stateDiskLevelOK, "")
		h.sampled("alt", 100*sdmGiB, stateDiskLevelOK, "")
		if views := h.views(); len(views) != 2 {
			t.Fatalf("%s: a journal file that does not exist must give no row and no unknown level: %+v", when, views)
		}
	}
	onlyStates("before the first journal file")

	place(&stateDiskFile{Device: sdmJournal, Inode: 1, Size: 10 * sdmMiB})
	h.sampled("primary journal", 100*sdmGiB, stateDiskLevelOK, "")
	h.drop(sdmJournal, 512*sdmMiB)
	h.sampled("primary journal", 512*sdmMiB, stateDiskLevelWarning, stateDiskLevelWarning)
	h.want("discord", "journal WARNING")
	h.drop(sdmJournal, 90*sdmGiB)
	h.sampled("primary journal", 90*sdmGiB, stateDiskLevelOK, "")
	h.rounds(sdmJournal, 3)
	h.want("discord", "journal WARNING", "journal RECOVERED")

	place(nil)
	h.until("the removed journal row", func() bool { return len(h.views()) == 2 })
	onlyStates("after the journal file is gone")

	place(&stateDiskFile{Device: sdmShared, Inode: 9, Size: 3 * sdmGiB})
	h.sampled(sdmSharedRow+"+primary journal", 100*sdmGiB, stateDiskLevelOK, "")
	h.until("the journal size in the thresholds", func() bool {
		v := h.views()[sdmSharedRow+"+primary journal"]
		return v.CriticalBytes == 5*sdmGiB && v.WarningBytes == 10*sdmGiB
	})
	h.want("discord", "journal WARNING", "journal RECOVERED")
	h.saves()
}
