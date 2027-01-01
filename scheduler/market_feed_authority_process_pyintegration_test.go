//go:build pyintegration

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

type fpArrival struct {
	at     time.Time
	weight int
	typ    string
	owner  string
}

type fpPark struct {
	owner    string
	taken    bool
	entered  chan struct{}
	release  chan struct{}
	recorded chan int
}

type fpVenue struct {
	t     *testing.T
	srv   *httptest.Server
	clock string

	mu       sync.Mutex
	arrivals []fpArrival
	hold     chan struct{}
	entered  chan struct{}
	status   map[string]int
	park     *fpPark
}

func newFPVenue(t *testing.T, clock string) *fpVenue {
	v := &fpVenue{t: t, clock: clock, status: map[string]int{}}
	v.srv = httptest.NewServer(http.HandlerFunc(v.handle))
	t.Cleanup(v.srv.Close)
	return v
}

func (v *fpVenue) handle(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var body struct {
		Type string `json:"type"`
		Req  struct {
			Coin      string `json:"coin"`
			Interval  string `json:"interval"`
			StartTime int64  `json:"startTime"`
			EndTime   int64  `json:"endTime"`
		} `json:"req"`
	}
	json.Unmarshal(raw, &body)
	now := feedFileBootClock{path: v.clock}.Wall()
	var payload []byte
	rows := 0
	switch body.Type {
	case "candleSnapshot":
		step, ok := hlCandleIntervalMs(body.Req.Interval)
		if !ok || step <= 0 {
			step = 60_000
		}
		out := []map[string]any{}
		first := (body.Req.StartTime + step - 1) / step * step
		for open := first; open <= body.Req.EndTime && len(out) < hlCandleRowCap; open += step {
			out = append(out, map[string]any{"t": open, "T": open + step - 1, "o": "100", "h": "102", "l": "99", "c": "101", "v": "5", "s": body.Req.Coin, "i": body.Req.Interval, "n": 1})
		}
		rows = len(out)
		payload, _ = json.Marshal(out)
	case "allMids":
		payload = []byte(`{"BTC":"101.5"}`)
	case "metaAndAssetCtxs":
		payload = []byte(`[{"universe":[{"name":"BTC"}]},[{"funding":"0.0001"}]]`)
	case "meta":
		payload = []byte(hlMetaBody(`{"name":"BTC","szDecimals":5}`))
	default:
		payload = []byte(`[]`)
	}
	weight, err := hlInfoWeight(body.Type, rows)
	if err != nil {
		weight = 20
	}
	owner := r.Header.Get(feedWeightTestOwnerHdr)
	v.mu.Lock()
	park := v.park
	if park != nil && (park.taken || park.owner != owner || body.Type != "candleSnapshot") {
		park = nil
	}
	if park != nil {
		park.taken = true
	}
	v.mu.Unlock()
	if park != nil {
		close(park.entered)
		<-park.release
	}
	v.mu.Lock()
	v.arrivals = append(v.arrivals, fpArrival{at: now, weight: weight, typ: body.Type, owner: owner})
	index := len(v.arrivals) - 1
	hold, entered := v.hold, v.entered
	st := v.status[body.Type]
	v.mu.Unlock()
	if park != nil {
		park.recorded <- index
	}
	if hold != nil && body.Type == "candleSnapshot" {
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-hold:
		case <-r.Context().Done():
			return
		}
	}
	if st != 0 {
		w.Header().Set("Retry-After", "5")
		w.WriteHeader(st)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(payload)
}

func (v *fpVenue) snapshot() []fpArrival {
	v.mu.Lock()
	defer v.mu.Unlock()
	return append([]fpArrival(nil), v.arrivals...)
}

func (v *fpVenue) sentBy(owner string) int {
	v.t.Helper()
	n := 0
	for i, a := range v.snapshot() {
		if a.owner == "" {
			v.t.Fatalf("venue arrival %d (%s) carries no owner tag, so it cannot be attributed to a process", i, a.typ)
		}
		if a.owner == owner {
			n++
		}
	}
	return n
}

func (v *fpVenue) maxWindow() int {
	arr := v.snapshot()
	sort.Slice(arr, func(i, j int) bool { return arr[i].at.Before(arr[j].at) })
	best := 0
	for i := range arr {
		sum := 0
		for j := i; j < len(arr) && arr[j].at.Sub(arr[i].at) < feedBudgetWindow; j++ {
			sum += arr[j].weight
		}
		best = max(best, sum)
	}
	return best
}

type fpEnv struct {
	t     *testing.T
	bin   string
	root  string
	dir   string
	auth  string
	clock string
	venue *fpVenue
}

func newFPEnv(t *testing.T) *fpEnv {
	t.Helper()
	_, thisFile, _, _ := runtime.Caller(0)
	dir, err := os.MkdirTemp("", "fpw")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	clock := filepath.Join(dir, "clock.json")
	e := &fpEnv{t: t, bin: pyintegrationBinary(t), root: filepath.Dir(filepath.Dir(thisFile)), dir: dir,
		auth: filepath.Join(dir, "feed-weight"), clock: clock, venue: newFPVenue(t, clock)}
	e.setOffset(0)
	return e
}

func (e *fpEnv) setOffset(d time.Duration) {
	e.t.Helper()
	blob, _ := json.Marshal(map[string]any{"offset_ns": int64(d)})
	tmp := e.clock + ".tmp"
	if err := os.WriteFile(tmp, blob, 0o600); err != nil {
		e.t.Fatal(err)
	}
	if err := os.Rename(tmp, e.clock); err != nil {
		e.t.Fatal(err)
	}
}

func (e *fpEnv) feedConfig(name string, coins int, weightPerMinute, weightStartup, reserve int) string {
	e.t.Helper()
	sock := filepath.Join(e.dir, name+".sock")
	strategies := []any{}
	for i := 0; i < coins; i++ {
		coin := fmt.Sprintf("%s%02d", strings.ToUpper(name), i)
		strategies = append(strategies, map[string]any{"id": "hl-" + strings.ToLower(coin), "type": "perps", "platform": "hyperliquid",
			"script": "shared_scripts/check_hyperliquid.py", "args": []any{"sma_crossover", coin, "1h", "--mode=paper"}, "capital": 1000, "max_drawdown_pct": 50})
	}
	consumer := filepath.Join(e.dir, name+"-consumer.json")
	blob, _ := json.Marshal(map[string]any{"config_version": CurrentConfigVersion, "market_feed": "shared",
		"db_file": filepath.Join(e.dir, name+"-state.db"), "log_dir": filepath.Join(e.dir, "logs"),
		"shared_market_feed": map[string]any{"primary_socket": sock}, "strategies": strategies})
	if err := os.WriteFile(consumer, blob, 0o600); err != nil {
		e.t.Fatal(err)
	}
	cfg := filepath.Join(e.dir, name+"-feed.json")
	blob, _ = json.Marshal(map[string]any{"config_version": CurrentConfigVersion, "role": "feed", "status_port": htfITFreePort(e.t),
		"feed": map[string]any{"source": "rest", "socket_path": sock, "consumer_configs": []string{consumer},
			"request_budget": map[string]any{"per_minute": 1000, "startup": 1000, "weight_per_minute": weightPerMinute, "weight_startup": weightStartup, "weight_reserve": reserve}}})
	if err := os.WriteFile(cfg, blob, 0o600); err != nil {
		e.t.Fatal(err)
	}
	return cfg
}

func (e *fpEnv) env(extra ...string) []string {
	env := append(os.Environ(),
		manualRegimeTestHLInfoEnv+"="+e.venue.srv.URL,
		feedWeightTestDirEnv+"="+e.auth,
		feedWeightTestClockEnv+"="+e.clock,
	)
	return append(env, extra...)
}

func (e *fpEnv) processEnv(name string, extra ...string) []string {
	env := []string{}
	for _, kv := range e.env(extra...) {
		if !strings.HasPrefix(kv, feedWeightTestOwnerEnv+"=") {
			env = append(env, kv)
		}
	}
	return append(env, feedWeightTestOwnerEnv+"="+name)
}

type fpProc struct {
	t      *testing.T
	name   string
	cmd    *exec.Cmd
	mu     sync.Mutex
	out    bytes.Buffer
	exited chan struct{}
	code   int
}

func (p *fpProc) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.out.Write(b)
}

func (p *fpProc) output() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.out.String()
}

func (p *fpProc) waitFor(what string, timeout time.Duration) {
	p.t.Helper()
	deadline := time.Now().Add(timeout)
	for !strings.Contains(p.output(), what) {
		select {
		case <-p.exited:
			if !strings.Contains(p.output(), what) {
				p.t.Fatalf("%s exited (code %d) before %q:\n%s", p.name, p.code, what, p.output())
			}
		default:
		}
		if time.Now().After(deadline) {
			p.t.Fatalf("%s: timed out waiting for %q:\n%s", p.name, what, p.output())
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (p *fpProc) waitExit(timeout time.Duration) int {
	p.t.Helper()
	select {
	case <-p.exited:
		return p.code
	case <-time.After(timeout):
		p.t.Fatalf("%s did not exit:\n%s", p.name, p.output())
	}
	return 0
}

func (p *fpProc) stop() {
	select {
	case <-p.exited:
		return
	default:
	}
	p.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-p.exited:
	case <-time.After(20 * time.Second):
		p.cmd.Process.Kill()
		<-p.exited
	}
}

func (p *fpProc) kill() {
	p.cmd.Process.Kill()
	<-p.exited
}

func fpStopStates(pid int) ([]string, bool, error) {
	switch runtime.GOOS {
	case "linux":
		taskDir := fmt.Sprintf("/proc/%d/task", pid)
		tasks, err := os.ReadDir(taskDir)
		if err != nil {
			return nil, false, err
		}
		if len(tasks) == 0 {
			return nil, false, fmt.Errorf("%s lists no thread", taskDir)
		}
		states := make([]string, 0, len(tasks))
		stopped := true
		for _, task := range tasks {
			raw, rerr := os.ReadFile(filepath.Join(taskDir, task.Name(), "stat"))
			if rerr != nil {
				if os.IsNotExist(rerr) {
					states = append(states, task.Name()+":gone")
					stopped = false
					continue
				}
				return nil, false, rerr
			}
			stat := string(raw)
			i := strings.LastIndex(stat, ")")
			if i < 0 || i+2 >= len(stat) {
				return nil, false, fmt.Errorf("thread %s stat cannot be parsed: %q", task.Name(), stat)
			}
			fields := strings.Fields(stat[i+1:])
			if len(fields) == 0 {
				return nil, false, fmt.Errorf("thread %s stat has no state: %q", task.Name(), stat)
			}
			states = append(states, task.Name()+":"+fields[0])
			if fields[0] != "T" {
				stopped = false
			}
		}
		sort.Strings(states)
		return states, stopped, nil
	case "darwin":
		out, err := exec.Command("ps", "-o", "state=", "-p", strconv.Itoa(pid)).Output()
		if err != nil {
			return nil, false, fmt.Errorf("ps -o state= -p %d: %v", pid, err)
		}
		state := strings.TrimSpace(string(out))
		if state == "" || strings.ContainsAny(state, " \n") {
			return nil, false, fmt.Errorf("ps -o state= -p %d printed %q", pid, out)
		}
		return []string{"process:" + state}, strings.HasPrefix(state, "T"), nil
	default:
		return nil, false, fmt.Errorf("no stop check for GOOS %s", runtime.GOOS)
	}
}

func (p *fpProc) waitStopped(timeout time.Duration) []string {
	p.t.Helper()
	deadline := time.Now().Add(timeout)
	var prev string
	var states []string
	for {
		select {
		case <-p.exited:
			p.t.Fatalf("%s exited (code %d) while the test waited for it to stop:\n%s", p.name, p.code, p.output())
		default:
		}
		cur, stopped, err := fpStopStates(p.cmd.Process.Pid)
		if err != nil {
			p.t.Fatalf("%s: the stop state cannot be read: %v", p.name, err)
		}
		states = cur
		sig := strings.Join(cur, " ")
		if stopped && sig == prev {
			return states
		}
		if stopped {
			prev = sig
		} else {
			prev = ""
		}
		if time.Now().After(deadline) {
			p.t.Fatalf("%s is not confirmed stopped %s after SIGSTOP; states %v:\n%s", p.name, timeout, states, fpTail(p.output()))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (p *fpProc) requireStopped(when string) {
	p.t.Helper()
	states, stopped, err := fpStopStates(p.cmd.Process.Pid)
	if err != nil {
		p.t.Fatalf("%s: the stop state %s cannot be read: %v", p.name, when, err)
	}
	if !stopped {
		p.t.Fatalf("%s was no longer stopped %s, so the snapshot does not prove that no other process wrote; states %v:\n%s", p.name, when, states, fpTail(p.output()))
	}
}

func (p *fpProc) freeze(authDir string) func() {
	p.t.Helper()
	pid := p.cmd.Process.Pid
	states, stopped, err := fpStopStates(pid)
	if err != nil {
		p.t.Fatalf("%s: the stop state before SIGSTOP cannot be read: %v", p.name, err)
	}
	if stopped {
		p.t.Fatalf("%s reads stopped before SIGSTOP, so the stop check proves nothing; states %v", p.name, states)
	}
	var once sync.Once
	resume := func() {
		once.Do(func() {
			select {
			case <-p.exited:
				return
			default:
			}
			if err := p.cmd.Process.Signal(syscall.SIGCONT); err != nil {
				p.t.Errorf("%s: SIGCONT: %v", p.name, err)
			}
		})
	}
	p.t.Cleanup(resume)
	lockPath := filepath.Join(authDir, feedAuthorityLockName)
	deadline := time.Now().Add(30 * time.Second)
	for attempt := 1; ; attempt++ {
		if err := p.cmd.Process.Signal(syscall.SIGSTOP); err != nil {
			p.t.Fatalf("%s: SIGSTOP: %v", p.name, err)
		}
		states = p.waitStopped(10 * time.Second)
		f, err := os.Open(lockPath)
		if err != nil {
			p.t.Fatalf("%s: the authority lock cannot be opened to prove that no transaction is in flight: %v", p.name, err)
		}
		ferr := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if ferr == nil {
			syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
			f.Close()
			return resume
		}
		f.Close()
		if !errors.Is(ferr, syscall.EWOULDBLOCK) {
			p.t.Fatalf("%s: the authority lock idle check failed: %v", p.name, ferr)
		}
		if time.Now().After(deadline) {
			p.t.Fatalf("%s stopped inside a shared weight transaction on each of %d attempts in 30s; states %v:\n%s", p.name, attempt, states, fpTail(p.output()))
		}
		if err := p.cmd.Process.Signal(syscall.SIGCONT); err != nil {
			p.t.Fatalf("%s: SIGCONT: %v", p.name, err)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func fpTail(s string) string {
	const keep = 4000
	if len(s) <= keep {
		return s
	}
	return "..." + s[len(s)-keep:]
}

func (e *fpEnv) start(name, cfg string, extra ...string) *fpProc {
	e.t.Helper()
	return e.launch(name, cfg, e.processEnv(name, extra...))
}

func (e *fpEnv) launch(name, cfg string, env []string) *fpProc {
	e.t.Helper()
	p := &fpProc{t: e.t, name: name, exited: make(chan struct{})}
	p.cmd = exec.Command(e.bin, "--config", cfg)
	p.cmd.Dir = e.root
	p.cmd.Env = env
	p.cmd.Stdout = p
	p.cmd.Stderr = p
	if err := p.cmd.Start(); err != nil {
		e.t.Fatal(err)
	}
	go func() {
		err := p.cmd.Wait()
		if ee, ok := err.(*exec.ExitError); ok {
			p.code = ee.ExitCode()
			if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
				p.code = 128 + int(ws.Signal())
			}
		}
		close(p.exited)
	}()
	e.t.Cleanup(p.stop)
	return p
}

func (e *fpEnv) record() *feedAuthRecord {
	e.t.Helper()
	rec, state, detail, r := loadFeedAuthRecord(filepath.Join(e.auth, feedAuthorityRecordName), true)
	if r != nil || state != feedAuthLoadOK {
		e.t.Fatalf("record: state %d %s %v", state, detail, r)
	}
	return rec
}

func (e *fpEnv) ownerKey(cfg string) string { return feedAuthorityOwnerKey(feedAuthorityRoleFeed, cfg) }

func (e *fpEnv) install(t *testing.T, cfg string) {
	t.Helper()
	p := e.start("install", cfg)
	p.waitFor("[feed-weight-shared] registered owner=", 60*time.Second)
	e.setOffset(feedBudgetWindow + time.Second)
	p.waitFor("reason=initial_install ended", 30*time.Second)
	p.stop()
}

func (e *fpEnv) installLeavingALateArrival(t *testing.T, cfg string) func() int {
	t.Helper()
	park := &fpPark{owner: "install", entered: make(chan struct{}), release: make(chan struct{}), recorded: make(chan int, 1)}
	var once sync.Once
	release := func() { once.Do(func() { close(park.release) }) }
	t.Cleanup(release)
	p := e.start("install", cfg)
	p.waitFor("[feed-weight-shared] registered owner=", 60*time.Second)
	e.venue.mu.Lock()
	e.venue.park = park
	e.venue.mu.Unlock()
	e.setOffset(feedBudgetWindow + time.Second)
	p.waitFor("reason=initial_install ended", 30*time.Second)
	select {
	case <-park.entered:
	case <-time.After(60 * time.Second):
		t.Fatalf("the install process sent no candle request to hold in the venue handler:\n%s", p.output())
	}
	p.stop()
	return func() int {
		release()
		select {
		case i := <-park.recorded:
			return i
		case <-time.After(30 * time.Second):
			t.Fatalf("the held install request was never recorded")
		}
		return -1
	}
}

func (e *fpEnv) release(key string, extra ...string) (int, string) {
	e.t.Helper()
	cmd := exec.Command(e.bin, "feed-weight-release", "--owner", key)
	cmd.Dir, cmd.Env = e.root, e.env(extra...)
	out, err := cmd.CombinedOutput()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			code = 128 + int(ws.Signal())
		}
	} else if err != nil {
		e.t.Fatal(err)
	}
	return code, string(out)
}

func (e *fpEnv) probe(args ...string) (int, string) {
	e.t.Helper()
	cmd := exec.Command(e.bin, append([]string{"probe"}, args...)...)
	cmd.Dir, cmd.Env = e.root, e.env()
	out, err := cmd.CombinedOutput()
	if ee, ok := err.(*exec.ExitError); ok {
		return ee.ExitCode(), string(out)
	} else if err != nil {
		e.t.Fatal(err)
	}
	return 0, string(out)
}

func (e *fpEnv) heldReserve(key string) int {
	e.t.Helper()
	o := e.record().Owners[key]
	if o == nil {
		return 0
	}
	return o.Policy.Reserve
}

func (e *fpEnv) embeddedConfig(name string, weightPerMinute, weightStartup, reserve int) string {
	e.t.Helper()
	cfg := filepath.Join(e.dir, name+"-embedded.json")
	blob, _ := json.Marshal(map[string]any{"config_version": CurrentConfigVersion, "market_feed": "websocket",
		"db_file": filepath.Join(e.dir, name+"-state.db"), "log_dir": filepath.Join(e.dir, "logs"),
		"market_feed_weight_budget": map[string]any{"weight_per_minute": weightPerMinute, "weight_startup": weightStartup, "weight_reserve": reserve},
		"strategies": []any{map[string]any{"id": "hl-emb", "type": "perps", "platform": "hyperliquid", "script": "shared_scripts/check_hyperliquid.py",
			"args": []any{"sma_crossover", "BTC", "1h", "--mode=paper"}, "capital": 1000, "max_drawdown_pct": 50}}})
	if err := os.WriteFile(cfg, blob, 0o600); err != nil {
		e.t.Fatal(err)
	}
	return cfg
}

func TestFeedWeightSharedProcesses(t *testing.T) {
	t.Parallel()
	t.Run("TwoOwnersAndADeadOwnersDebtStayWithinTheSharedCapacity", func(t *testing.T) {
		t.Parallel()
		e := newFPEnv(t)
		cCfg := e.feedConfig("c", 40, 800, 200, 200)
		e.install(t, cCfg)
		c := e.start("c", cCfg)
		c.waitFor("[feed] serving:", 120*time.Second)
		c.kill()
		aCfg := e.feedConfig("a", 30, 500, 100, 200)
		bCfg := e.feedConfig("b", 30, 300, 100, 100)
		a := e.start("a", aCfg)
		b := e.start("b", bCfg)
		a.waitFor("[feed-weight-shared] registered owner=", 60*time.Second)
		rec := e.record()
		dead := rec.Owners[e.ownerKey(cCfg)]
		if dead == nil || dead.Active || len(dead.Charges) == 0 {
			t.Fatalf("the killed owner is still active or its debt vanished: %+v", dead)
		}
		if rec.usedOnHost(feedHostOf(e.venue.srv.URL)) == 0 {
			t.Fatalf("the killed owner's debt does not count against the shared host capacity")
		}
		a.waitFor("[feed] serving:", 120*time.Second)
		b.waitFor("[feed] serving:", 120*time.Second)
		if got := e.venue.maxWindow(); got > hlRESTWeightCeiling-200 {
			t.Fatalf("the largest rolling 60s venue window is %d, above the shared capacity %d", got, hlRESTWeightCeiling-200)
		}
		t.Logf("venue arrivals %d, largest window %d", len(e.venue.snapshot()), e.venue.maxWindow())
	})

	t.Run("ADeadOwnersReserveHoldsWhileALowerReservePeerRegistersFirst", func(t *testing.T) {
		t.Parallel()
		e := newFPEnv(t)
		cCfg := e.feedConfig("c", 10, 800, 200, 200)
		e.install(t, cCfg)
		c := e.start("c", cCfg)
		c.waitFor("[feed] serving:", 120*time.Second)
		c.kill()
		bCfg := e.feedConfig("b", 30, 300, 100, 100)
		aCfg := e.feedConfig("a", 30, 500, 100, 200)
		b := e.start("b", bCfg)
		b.waitFor("[feed-weight-shared] registered owner=", 60*time.Second)
		deadline := time.Now().Add(90 * time.Second)
		for e.venue.sentBy("b") == 0 {
			if time.Now().After(deadline) {
				t.Fatalf("b sent nothing:\n%s", b.output())
			}
			time.Sleep(50 * time.Millisecond)
		}
		rec := e.record()
		dead := rec.Owners[e.ownerKey(cCfg)]
		if dead == nil || dead.Active || len(dead.Charges) == 0 || dead.Policy.Reserve != 200 {
			t.Fatalf("the killed owner's charges or reserve are gone before b sent: %+v", dead)
		}
		var active []string
		for _, k := range rec.sortedOwnerKeys() {
			if rec.Owners[k].Active {
				active = append(active, k)
			}
		}
		if len(active) != 1 || active[0] != e.ownerKey(bCfg) || rec.capacity() != hlRESTWeightCeiling-200 {
			t.Fatalf("with only b active the capacity is %d (active %v), want %d", rec.capacity(), active, hlRESTWeightCeiling-200)
		}
		a := e.start("a", aCfg)
		a.waitFor("[feed] serving:", 120*time.Second)
		b.waitFor("[feed] serving:", 120*time.Second)
		if got := e.venue.maxWindow(); got > hlRESTWeightCeiling-200 {
			t.Fatalf("the largest rolling 60s venue window is %d, above the shared capacity %d", got, hlRESTWeightCeiling-200)
		}
		t.Logf("venue arrivals %d (b %d), largest window %d", len(e.venue.snapshot()), e.venue.sentBy("b"), e.venue.maxWindow())
	})

	t.Run("AHeldReserveRefusesStartupAndBothProbesAndStagedProbesKeepTheDeploymentKey", func(t *testing.T) {
		t.Parallel()
		e := newFPEnv(t)
		cCfg := e.feedConfig("c", 2, 300, 0, 200)
		e.install(t, cCfg)
		bCfg := e.feedConfig("b", 2, 400, 100, 100)
		b := e.start("b", bCfg)
		b.waitFor("[feed-weight-shared] registered owner=", 60*time.Second)
		if e.heldReserve(e.ownerKey(cCfg)) != 200 {
			t.Fatalf("the stopped owner's reserve is not held: %+v", e.record().Owners[e.ownerKey(cCfg)])
		}
		resume := b.freeze(e.auth)
		before := faTree(t, e.auth)
		dCfg := e.feedConfig("d", 2, 500, 50, 100)
		if code, out := e.probe("--config", dCfg); code != ExitProbeFailure {
			t.Fatalf("a feed probe of combined 1050 under a held reserve 200 exited %d:\n%s", code, out)
		}
		embCfg := e.embeddedConfig("emb", 500, 50, 100)
		if code, out := e.probe("--config", embCfg); code != ExitProbeFailure || !strings.Contains(out, "role="+feedAuthorityRoleEmbedded) {
			t.Fatalf("an embedded probe of combined 1050 under a held reserve 200 exited %d:\n%s", code, out)
		}
		staged := filepath.Join(e.dir, "c-staged.json")
		raw, _ := os.ReadFile(e.feedConfig("cnext", 2, 500, 100, 100))
		os.WriteFile(staged, raw, 0o600)
		code, out := e.probe("--config", staged, "--deployment-config", cCfg)
		if code != 0 || !strings.Contains(out, "owner="+e.ownerKey(cCfg)) || !strings.Contains(out, "common_reserve=100") {
			t.Fatalf("a staged probe of c that replaces its own held reserve exited %d:\n%s", code, out)
		}
		after := faTree(t, e.auth)
		b.requireStopped("after the probes")
		if after != before {
			t.Fatalf("a probe changed the state directory\n%s\nowner b output:\n%s", faTreeDiff(before, after), fpTail(b.output()))
		}
		resume()
		d := e.start("d", dCfg)
		if code := d.waitExit(60 * time.Second); code != ExitProbeFailure {
			t.Fatalf("feed startup under the held reserve exited %d, want %d:\n%s", code, ExitProbeFailure, d.output())
		}
	})

	t.Run("ReleaseThroughTheCommandLine", func(t *testing.T) {
		t.Parallel()
		e := newFPEnv(t)
		xCfg := e.feedConfig("x", 2, 300, 100, 200)
		yCfg := e.feedConfig("y", 2, 300, 100, 100)
		xKey, yKey := e.ownerKey(xCfg), e.ownerKey(yCfg)
		e.install(t, xCfg)
		x := e.start("x", xCfg)
		x.waitFor("[feed] serving:", 120*time.Second)
		if code, out := e.release(xKey); code != 1 || !strings.Contains(out, "is live") {
			t.Fatalf("release of a live owner exited %d:\n%s", code, out)
		}
		x.stop()
		y := e.start("y", yCfg)
		y.waitFor("[feed-weight-shared] registered owner=", 60*time.Second)
		y.stop()
		yLock := feedAuthorityOwnerLockPath(e.auth, yKey)
		if err := os.Remove(yLock); err != nil {
			t.Fatal(err)
		}
		if code, out := e.release(yKey); code != 1 || e.heldReserve(yKey) != 100 {
			t.Fatalf("release of an owner whose lifetime lock is missing exited %d (held %d):\n%s", code, e.heldReserve(yKey), out)
		}
		if err := os.WriteFile(yLock, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		charged := func() int {
			n := 0
			if o := e.record().Owners[xKey]; o != nil {
				for _, c := range o.Charges {
					n += c.Weight
				}
			}
			return n
		}
		chargedBefore := charged()
		if chargedBefore == 0 {
			t.Fatalf("fixture: the stopped owner has no unexpired charges")
		}
		code, out := e.release(xKey)
		if code != 0 || !strings.Contains(out, "released owner="+xKey) || e.heldReserve(xKey) != 0 {
			t.Fatalf("release of the stopped owner exited %d (held %d):\n%s", code, e.heldReserve(xKey), out)
		}
		if got := charged(); got != chargedBefore {
			t.Fatalf("release changed the unexpired charges %d -> %d", chargedBefore, got)
		}
		if strings.Count(out, "released owner=") != 1 {
			t.Fatalf("release did not log exactly one line:\n%s", out)
		}
		evBefore, _ := os.ReadFile(feedAuthorityPolicyPath(e.auth, xKey))
		txBefore := e.record().Owners[xKey].PolicyTx
		if code, out := e.release(xKey); code != 0 || strings.Contains(out, "released owner=") || e.heldReserve(xKey) != 0 || e.record().Owners[xKey].PolicyTx != txBefore {
			t.Fatalf("a repeated release exited %d or changed the owner:\n%s", code, out)
		}
		if evAfter, _ := os.ReadFile(feedAuthorityPolicyPath(e.auth, xKey)); !bytes.Equal(evBefore, evAfter) {
			t.Fatalf("a repeated release rewrote the policy evidence")
		}

		x2 := e.start("x2", xCfg)
		x2.waitFor("[feed-weight-shared] registered owner=", 60*time.Second)
		x2.stop()
		if code, out := e.release(xKey, feedWeightTestKillEnv+"=policy:staged"); code != 128+int(syscall.SIGKILL) {
			t.Fatalf("release killed after the stage exited %d:\n%s", code, out)
		}
		if e.heldReserve(xKey) != 200 {
			t.Fatalf("a release killed before the record write lowered the reserve")
		}
		if code, out := e.release(xKey, feedWeightTestKillEnv+"=policy:finalize"); code != 128+int(syscall.SIGKILL) || e.heldReserve(xKey) != 0 {
			t.Fatalf("release killed before the evidence finalize exited %d (held %d):\n%s", code, e.heldReserve(xKey), out)
		}
		os.Remove(filepath.Join(e.auth, feedAuthorityRecordName))
		if code, out := e.probe("--config", yCfg); code != 0 || !strings.Contains(out, "peer owner="+xKey+" state=stopped (reserve held) allocation=0 reserve=200") {
			t.Fatalf("a rebuild view after an interrupted release must keep the earlier reserve (exit %d):\n%s", code, out)
		}
		if code, out := e.release(xKey); code != 0 || !strings.Contains(out, "released owner="+xKey) {
			t.Fatalf("a rerun of the interrupted release exited %d:\n%s", code, out)
		}
		os.Remove(filepath.Join(e.auth, feedAuthorityRecordName))
		if code, out := e.probe("--config", yCfg); code != 0 || strings.Contains(out, "peer owner="+xKey) {
			t.Fatalf("a committed release reappeared in the rebuild view (exit %d):\n%s", code, out)
		}

		x4 := e.start("x4", xCfg)
		x4.waitFor("[feed-weight-shared] registered owner=", 60*time.Second)
		x4.stop()
		if e.heldReserve(xKey) != 200 {
			t.Fatalf("fixture: the restarted owner does not hold its reserve again")
		}
		x3 := e.start("x3", xCfg)
		code, out = e.release(xKey)
		x3.waitFor("[feed-weight-shared] registered owner=", 60*time.Second)
		if !(code == 0 && strings.Contains(out, "released owner="+xKey) || code == 1 && strings.Contains(out, "is live")) {
			t.Fatalf("a release racing a same-key registration exited %d:\n%s", code, out)
		}
		if o := e.record().Owners[xKey]; o == nil || !o.Active || o.Policy.Reserve != 200 {
			t.Fatalf("after the race the registered owner does not hold its declared reserve: %+v", o)
		}
		t.Logf("release racing registration: exit %d %q", code, strings.TrimSpace(out))
	})

	t.Run("CrashPointsKeepFullLiabilityAndNeverSendUnreserved", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			point     string
			wantState string
			sent      bool
		}{
			{"reserve:before", "", false},
			{"reserve:after_commit", feedPermitStatePending, false},
			{"send:after_commit", feedPermitStateSending, false},
			{"settle:before_commit", feedPermitStateSending, true},
			{"rename@2", "", false},
		} {
			t.Run(strings.ReplaceAll(tc.point, ":", "_"), func(t *testing.T) {
				t.Parallel()
				e := newFPEnv(t)
				cfg := e.feedConfig("x", 2, 600, 100, 100)
				recordLate := e.installLeavingALateArrival(t, cfg)
				before := len(e.venue.snapshot())
				recBefore := e.record()
				x := e.start("x", cfg, feedWeightTestKillEnv+"="+tc.point)
				if code := x.waitExit(120 * time.Second); code != 128+int(syscall.SIGKILL) {
					t.Fatalf("exit %d, want SIGKILL:\n%s", code, x.output())
				}
				late := recordLate()
				if late < before {
					t.Fatalf("the held install request was recorded at arrival %d, before the count of %d taken after the install exited", late, before)
				}
				rec := e.record()
				me := rec.Owners[e.ownerKey(cfg)]
				var states []string
				permitWeight := 0
				for _, p := range me.Permits {
					states = append(states, p.State)
					permitWeight += p.Cost
				}
				sent := e.venue.sentBy("x") > 0
				if sent != tc.sent {
					t.Fatalf("venue arrivals from the crashed incarnation: sent=%t, want %t", sent, tc.sent)
				}
				t.Logf("held install arrival recorded at index %d after the post-install count %d; arrivals after that count %d; arrivals from x %d", late, before, len(e.venue.snapshot())-before, e.venue.sentBy("x"))
				if tc.wantState == "" && len(me.Permits) != 0 {
					t.Fatalf("a crash before any commit left permits %v", states)
				}
				if tc.wantState != "" && !containsString(states, tc.wantState) {
					t.Fatalf("permits after a crash at %s = %v, want a %s permit", tc.point, states, tc.wantState)
				}
				for _, st := range states {
					if st != feedPermitStatePending && st != feedPermitStateSending {
						t.Fatalf("unexpected permit state %q", st)
					}
				}
				if tc.point == "rename@2" && rec.Seq != recBefore.Seq+1 {
					t.Fatalf("a crash before rename committed the reservation: seq %d -> %d", recBefore.Seq, rec.Seq)
				}
				charged := func(r *feedAuthRecord) int {
					n := 0
					for _, c := range r.Owners[e.ownerKey(cfg)].Charges {
						n += c.Weight
					}
					return n
				}
				chargedBefore := charged(rec)
				y := e.start("x-restart", cfg)
				y.waitFor("[feed-weight-shared] registered owner=", 60*time.Second)
				y.kill()
				rec = e.record()
				if got := charged(rec) - chargedBefore; got < permitWeight {
					t.Fatalf("restart converted %d of %d unresolved weight", got, permitWeight)
				}
				for _, p := range rec.Owners[e.ownerKey(cfg)].Permits {
					if p.Incarnation == me.Incarnation {
						t.Fatalf("an unresolved permit of the dead incarnation survived the restart: %+v", p)
					}
				}
			})
		}
	})

	t.Run("CrashDuringADelayedResponseKeepsTheSendingPermit", func(t *testing.T) {
		t.Parallel()
		e := newFPEnv(t)
		cfg := e.feedConfig("x", 2, 600, 100, 100)
		e.install(t, cfg)
		e.venue.mu.Lock()
		e.venue.hold, e.venue.entered = make(chan struct{}), make(chan struct{}, 1)
		entered := e.venue.entered
		e.venue.mu.Unlock()
		x := e.start("x", cfg)
		select {
		case <-entered:
		case <-time.After(60 * time.Second):
			t.Fatalf("no delayed request:\n%s", x.output())
		}
		x.kill()
		e.venue.mu.Lock()
		close(e.venue.hold)
		e.venue.hold = nil
		e.venue.mu.Unlock()
		me := e.record().Owners[e.ownerKey(cfg)]
		sending := 0
		for _, p := range me.Permits {
			if p.State == feedPermitStateSending {
				sending += p.Cost
			}
		}
		if sending == 0 {
			t.Fatalf("a crash during a delayed response left no sending liability: %+v", me.Permits)
		}
		y := e.start("x-restart", cfg)
		y.waitFor("[feed-weight-shared] registered owner=", 60*time.Second)
		y.kill()
		y2 := e.start("x-restart-2", cfg)
		y2.waitFor("[feed-weight-shared] registered owner=", 60*time.Second)
		y2.kill()
		total := 0
		for _, c := range e.record().Owners[e.ownerKey(cfg)].Charges {
			total += c.Weight
		}
		if total < sending {
			t.Fatalf("restarts kept %d of the %d unresolved weight", total, sending)
		}
	})

	t.Run("RestartKeepsAPauseAndTheProbeIsReadOnly", func(t *testing.T) {
		t.Parallel()
		e := newFPEnv(t)
		aCfg := e.feedConfig("a", 2, 600, 100, 100)
		bCfg := e.feedConfig("b", 2, 300, 100, 100)
		e.install(t, aCfg)
		e.venue.mu.Lock()
		e.venue.status["candleSnapshot"] = 429
		e.venue.mu.Unlock()
		a := e.start("a", aCfg)
		a.waitFor("[feed-ratelimit] host=", 60*time.Second)
		pausedAt := time.Now()
		e.venue.mu.Lock()
		e.venue.status["candleSnapshot"] = 0
		e.venue.mu.Unlock()
		a.kill()
		rec := e.record()
		if len(rec.Hosts) != 1 {
			t.Fatalf("the committed pause is missing: %+v", rec.Hosts)
		}
		b := e.start("b", bCfg)
		b.waitFor("[feed-weight-shared] registered owner=", 60*time.Second)
		time.Sleep(3 * time.Second)
		if n := e.venue.sentBy("b"); time.Since(pausedAt) < feedRateLimitPause && n != 0 {
			t.Fatalf("a peer started after the pause sent %d request(s) inside the pause", n)
		}
		if !strings.Contains(b.output(), "paused") {
			t.Fatalf("the peer shows no paused host:\n%s", b.output())
		}

		staged := filepath.Join(e.dir, "staged.json")
		raw, _ := os.ReadFile(aCfg)
		os.WriteFile(staged, raw, 0o600)
		resume := b.freeze(e.auth)
		before := faTree(t, e.auth)
		cmd := exec.Command(e.bin, "probe", "--config", staged, "--deployment-config", aCfg)
		cmd.Dir, cmd.Env = e.root, e.env()
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(out), "owner="+e.ownerKey(aCfg)) || !strings.Contains(string(out), "combined_allocation=1100") {
			t.Fatalf("staged probe: %v\n%s", err, out)
		}
		after := faTree(t, e.auth)
		b.requireStopped("after the probe")
		if after != before {
			t.Fatalf("the probe changed the state directory\n%s\nowner b output:\n%s", faTreeDiff(before, after), fpTail(b.output()))
		}
		resume()
		if !strings.Contains(string(out), "probe: weight table:") || !strings.Contains(string(out), hlWeightAssumptions[4]) {
			t.Fatalf("the staged probe does not print the revised A5 %q:\n%s", hlWeightAssumptions[4], out)
		}
		if !strings.Contains(b.output(), "[feed] weight table:") || !strings.Contains(b.output(), hlWeightAssumptions[4]) {
			t.Fatalf("the peer startup does not print the revised A5 %q:\n%s", hlWeightAssumptions[4], b.output())
		}
		big := e.feedConfig("big", 2, 900, 100, 100)
		cmd = exec.Command(e.bin, "probe", "--config", big)
		cmd.Dir, cmd.Env = e.root, e.env()
		out, err = cmd.CombinedOutput()
		if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != ExitProbeFailure {
			t.Fatalf("an unsafe candidate probe: %v\n%s", err, out)
		}
		dup := e.start("b-dup", bCfg)
		if code := dup.waitExit(60 * time.Second); code != ExitSingletonLock {
			t.Fatalf("a duplicate owner exited %d, want %d:\n%s", code, ExitSingletonLock, dup.output())
		}
	})

	t.Run("AHeldAuthorityLockNeverBlocksStatus", func(t *testing.T) {
		t.Parallel()
		e := newFPEnv(t)
		cfg := e.feedConfig("a", 2, 600, 100, 100)
		e.install(t, cfg)
		a := e.start("a", cfg)
		a.waitFor("[feed] serving:", 120*time.Second)
		var port int
		raw, _ := os.ReadFile(cfg)
		var doc struct {
			StatusPort int `json:"status_port"`
		}
		json.Unmarshal(raw, &doc)
		port = doc.StatusPort
		f, err := os.OpenFile(filepath.Join(e.auth, feedAuthorityLockName), os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		for _, path := range []string{"/health", "/status", "/health"} {
			if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
				t.Fatal(err)
			}
			released := make(chan struct{})
			started := time.Now()
			release := time.AfterFunc(1500*time.Millisecond, func() {
				syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
				close(released)
			})
			resp, err := http.Get("http://localhost:" + strconv.Itoa(port) + path)
			if err == nil {
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
			}
			d := time.Since(started)
			if release.Stop() {
				syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
			} else {
				<-released
			}
			if err != nil {
				t.Fatal(err)
			}
			if d > time.Second {
				t.Fatalf("%s took %s while the authority lock was held", path, d)
			}
		}
	})
}
