//go:build pyintegration

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

const swPythonSite = hlReadsPythonSite + `
import urllib.request
_open = urllib.request.OpenerDirector.open
def _open_stub(self, fullurl, *args, **kwargs):
    url = fullurl if isinstance(fullurl, str) else fullurl.full_url
    if url.startswith("https://api.hyperliquid.xyz"):
        url = _target + url[len("https://api.hyperliquid.xyz"):]
        fullurl = url if isinstance(fullurl, str) else urllib.request.Request(url, data=fullurl.data, headers=dict(fullurl.headers))
    return _open(self, fullurl, *args, **kwargs)

class _ChannelStub:
    def find_spec(self, name, path, target=None):
        if name != "hl_request_channel":
            return None
        spec = importlib.machinery.PathFinder.find_spec(name, path)
        if spec is None or spec.loader is None:
            return None
        run = spec.loader.exec_module
        def exec_module(module):
            global _open
            run(module)
            module.shared_dir = os.environ["SW_SHARED_DIR"]
            module.helper_binary = os.environ["SW_HELPER"]
            module.OFFICIAL_HOSTS = (_target,)
            install = module.install
            def install_then_stub():
                global _open
                install()
                if urllib.request.OpenerDirector.open is not _open_stub:
                    _open = urllib.request.OpenerDirector.open
                    urllib.request.OpenerDirector.open = _open_stub
            module.install = install_then_stub
        spec.loader.exec_module = exec_module
        return spec

sys.meta_path.insert(0, _ChannelStub())
`

type swEnv struct {
	t     *testing.T
	fp    *fpEnv
	v     *hlOrdersVenue
	front *httptest.Server
	site  string
	cfg   string

	mu     sync.Mutex
	weight int
	count  int
}

func newSWEnv(t *testing.T) *swEnv {
	t.Helper()
	dir := t.TempDir()
	e := &swEnv{t: t, v: newHLOrdersVenue(t, true), site: t.TempDir(), cfg: filepath.Join(dir, "config.json")}
	e.fp = &fpEnv{t: t, bin: pyintegrationBinary(t), root: entryOperatorRepoRoot(t), dir: dir, auth: filepath.Join(dir, "feed-weight"), clock: filepath.Join(dir, "clock.json")}
	e.fp.setOffset(0)
	e.front = httptest.NewServer(http.HandlerFunc(e.serve))
	t.Cleanup(e.front.Close)
	if err := os.WriteFile(filepath.Join(e.site, "sitecustomize.py"), []byte(swPythonSite), 0o600); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *swEnv) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var req struct {
		Type string `json:"type"`
	}
	_ = json.Unmarshal(body, &req)
	r.Body = io.NopCloser(bytes.NewReader(body))
	rec := httptest.NewRecorder()
	e.v.ServeHTTP(rec, r)
	kind, rows := req.Type, 0
	if r.URL.Path == "/exchange" {
		kind = hlExchangeWeightType
	} else if hlInfoRowCap(kind) > 0 {
		var list []json.RawMessage
		if json.Unmarshal(rec.Body.Bytes(), &list) == nil {
			rows = len(list)
		}
	}
	cost, err := hlInfoWeight(kind, rows)
	e.mu.Lock()
	e.count++
	if err == nil {
		e.weight += cost
	} else {
		e.t.Errorf("the venue got the unpriced request %s", kind)
	}
	e.mu.Unlock()
	for k, vs := range rec.Header() {
		w.Header()[k] = vs
	}
	w.WriteHeader(rec.Code)
	_, _ = w.Write(rec.Body.Bytes())
}

func (e *swEnv) seen() (weight, count int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.weight, e.count
}

func (e *swEnv) reset() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.weight, e.count = 0, 0
}

func (e *swEnv) environ(extra ...string) []string {
	return append(append(os.Environ(), "PYTHONPATH="+e.site, "HL_READS_TEST_URL="+e.front.URL, "SW_SHARED_DIR="+e.fp.auth, "SW_HELPER="+e.fp.bin,
		manualRegimeTestHLInfoEnv+"="+e.front.URL, feedWeightTestDirEnv+"="+e.fp.auth, feedWeightTestClockEnv+"="+e.fp.clock, "HYPERLIQUID_TESTNET=", "DISCORD_BOT_TOKEN=", "TELEGRAM_BOT_TOKEN=",
		"HTTP_PROXY=http://127.0.0.1:9", "HTTPS_PROXY=http://127.0.0.1:9", "NO_PROXY=127.0.0.1,localhost"), extra...)
}

func (e *swEnv) run(want int, env []string, name string, args ...string) string {
	e.t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir, cmd.Env = e.fp.root, e.environ(env...)
	out, _ := cmd.CombinedOutput()
	if code := cmd.ProcessState.ExitCode(); code != want {
		weight, count := e.seen()
		e.t.Fatalf("%s %v: exit %d, want %d, after %d weight in %d requests\n%s", name, args, code, want, weight, count, out)
	}
	return string(out)
}

func (e *swEnv) python() string { return filepath.Join(e.fp.root, ".venv", "bin", "python3") }

func (e *swEnv) writeConfig(engine string) {
	e.t.Helper()
	blob, err := json.Marshal(map[string]any{"config_version": CurrentConfigVersion, "interval_seconds": 5, "db_file": filepath.Join(e.fp.dir, "state.db"), "log_dir": filepath.Join(e.fp.dir, "logs"),
		"auto_update": "off", "strategy_engine": engine, "hyperliquid_client": map[string]any{"reads": engine},
		"strategies": []any{map[string]any{"id": "sw-eth", "type": "perps", "platform": "hyperliquid", "script": hyperliquidCheckScript, "allow_no_edge": true, "args": []any{"hold", "ETH", "1h", "--mode=live"},
			"capital": 1000, "leverage": 1, "max_drawdown_pct": 90, "stop_loss_pct": 5}}})
	if err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(e.cfg, blob, 0o600); err != nil {
		e.t.Fatal(err)
	}
}

func (e *swEnv) scheduler(engine string) string {
	e.t.Helper()
	e.writeConfig(engine)
	return e.run(0, nil, e.fp.bin, "--config", e.cfg, "--once", "--status-port", strconv.Itoa(htfITFreePort(e.t)))
}

func (e *swEnv) nextWindow() {
	e.t.Helper()
	raw, _ := os.ReadFile(e.fp.clock)
	var st feedFileClockState
	_ = json.Unmarshal(raw, &st)
	e.fp.setOffset(time.Duration(st.OffsetNs) + feedBudgetWindow + 5*time.Second)
	e.reset()
}

func (e *swEnv) status() *feedSharedStatus {
	e.t.Helper()
	var report feedWeightStatusReport
	out := e.run(0, nil, e.fp.bin, feedWeightStatusCommand)
	if err := json.Unmarshal([]byte(out), &report); err != nil || report.State != "shared" {
		e.t.Fatalf("shared weight status (%v): %s", err, out)
	}
	return report.Shared
}

func (e *swEnv) used() int64 {
	e.t.Helper()
	for _, h := range e.status().Hosts {
		if h.Host == feedHostOf(e.front.URL) {
			return h.Used
		}
	}
	return 0
}

func (e *swEnv) agrees(what string, kinds ...string) {
	e.t.Helper()
	weight, count := e.seen()
	st := e.status()
	if used := e.used(); count == 0 || used != int64(weight) {
		e.t.Errorf("%s: the record holds %d weight, the venue got %d in %d requests: %+v", what, used, weight, count, st.Members)
	}
	for _, kind := range kinds {
		if !slices.ContainsFunc(st.Members, func(m feedSharedMemberStatus) bool { return m.Kind == kind }) {
			e.t.Errorf("%s: no member of kind %q in %+v", what, kind, st.Members)
		}
	}
}

func (e *swEnv) inProcess() {
	e.t.Helper()
	t := e.t
	t.Chdir(e.fp.root)
	for _, kv := range e.environ() {
		if k, v, ok := strings.Cut(kv, "="); ok && !strings.HasPrefix(k, "HTTP") && os.Getenv(k) != v {
			t.Setenv(k, v)
		}
	}
	useHLOrders(t, hlReadsPython, e.v)
	useHLInfoURLs(t, e.front.URL, "http://127.0.0.1:1")
	prevWeight, prevDir, prevClock := hlWeight, feedAuthorityDirOverride, newFeedBootClock
	hlWeight, feedAuthorityDirOverride = &hlWeightParticipation{}, e.fp.auth
	newFeedBootClock = func() feedBootClock { return feedFileBootClock{path: e.fp.clock} }
	hlWeight.configure(feedAuthorityRoleEmbedded, feedMemberKindScheduler, e.cfg, true, nil)
	t.Cleanup(func() {
		hlWeight.stop()
		hlWeight, feedAuthorityDirOverride, newFeedBootClock = prevWeight, prevDir, prevClock
	})
}

func (e *swEnv) fill(weight int) {
	e.t.Helper()
	a := newFeedWeightReleaser(nil)
	if err := a.tx(context.Background(), "fixture", func(t *feedAuthTx) error {
		id := feedRandomID(8)
		t.rec.Members[feedMemberSlotName(false, 120)] = &feedAuthOwner{Role: "fixture", Incarnation: id, Bounds: map[string]*feedAuthBound{}, Permits: []*feedAuthPermit{},
			EpochID: t.rec.EpochID, StoppedNs: t.now.Ns, Charges: []*feedAuthCharge{{ID: id, Host: feedHostOf(e.front.URL), Weight: weight, AtNs: t.now.Ns, AtWall: feedWallString(t.now.Wall)}}}
		t.dirty = true
		return nil
	}); err != nil {
		e.t.Fatal(err)
	}
}

func (e *swEnv) sentTypes() string {
	e.v.mu.Lock()
	defer e.v.mu.Unlock()
	var out []string
	for _, a := range e.v.sent {
		out = append(out, a.Type)
	}
	e.v.sent = nil
	return strings.Join(out, " ")
}

func hlCaseSharedWeight(t *testing.T) {
	t.Run("every_program_is_counted_once", swCaseCounts)
	t.Run("python_orders_in_process", swCasePythonOrders)
	t.Run("lost_parent", swCaseLostParent)
	t.Run("demand_of_waiting_schedulers", swCaseWaitingDemand)
}

func (e *swEnv) daemon(name, mode string, interval int) *fpProc {
	e.t.Helper()
	cfg := filepath.Join(e.fp.dir, name+".json")
	blob, err := json.Marshal(map[string]any{"config_version": CurrentConfigVersion, "interval_seconds": interval, "db_file": filepath.Join(e.fp.dir, name+".db"), "log_dir": filepath.Join(e.fp.dir, name+"-logs"),
		"auto_update": "off", "status_port": htfITFreePort(e.t), "strategy_engine": hlReadsGo, "hyperliquid_client": map[string]any{"reads": hlReadsGo},
		"strategies": []any{map[string]any{"id": "sw-" + name, "type": "perps", "platform": "hyperliquid", "script": hyperliquidCheckScript, "allow_no_edge": true, "args": []any{"hold", "ETH", "1h", "--mode=" + mode},
			"capital": 1000, "leverage": 1, "max_drawdown_pct": 90, "stop_loss_pct": 5}}})
	if err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(cfg, blob, 0o600); err != nil {
		e.t.Fatal(err)
	}
	return e.fp.launch(name, cfg, e.environ())
}

func swCaseWaitingDemand(t *testing.T) {
	t.Setenv("HYPERLIQUID_ACCOUNT_ADDRESS", hlReadsAccount)
	t.Setenv("HYPERLIQUID_SECRET_KEY", hlOrdersTestKey)
	e := newSWEnv(t)
	e.run(0, nil, e.fp.bin, feedWeightInitCommand)
	candles := []string{"shared_scripts/fetch_candles.py", "--platform=hyperliquid", "--type=perps", "--symbol=ETH", "--timeframe=1h", "--limit=50"}

	paper := e.daemon("paper", "paper", 300)
	paper.waitFor("Tick interval", 60*time.Second)
	for _, age := range []time.Duration{61 * time.Second, 299 * time.Second} {
		e.fp.setOffset(age)
		e.run(0, nil, e.python(), candles...)
		if st := e.status(); len(st.StaleDemand) > 0 || !slices.ContainsFunc(st.Members, func(m feedSharedMemberStatus) bool { return m.Active && m.Kind == feedMemberKindScheduler }) {
			t.Errorf("%s after the start of a paper scheduler: stale %v, members %+v", age, st.StaleDemand, st.Members)
		}
	}
	paper.stop()

	live := e.daemon("live", "live", 300)
	live.waitFor("Tick interval", 60*time.Second)
	e.run(0, nil, e.python(), candles...)
	resume := live.freeze(e.fp.auth)
	e.nextWindow()
	if out := e.run(1, nil, e.python(), candles...); !strings.Contains(out, feedWeightCauseSharedHold) {
		t.Errorf("an ordinary read beside a live scheduler that stopped refreshing its demand: %s", out)
	}
	if st := e.status(); len(st.StaleDemand) != 1 {
		t.Errorf("a stopped live refresher: stale %v", st.StaleDemand)
	}
	resume()
}

func swCaseCounts(t *testing.T) {
	t.Setenv("HYPERLIQUID_ACCOUNT_ADDRESS", hlReadsAccount)
	t.Setenv("HYPERLIQUID_SECRET_KEY", hlOrdersTestKey)
	e := newSWEnv(t)
	tool := func(want int, env []string, args ...string) string { return e.run(want, env, e.python(), args...) }
	manifest := []string{"-c", "import sys; sys.path.insert(0, 'backtest'); import offline_manifest as m; print(len(m._fetch_hl_candles('ETH', '1h', 1700000000000, 1700360000000)))"}
	candles := []string{"shared_scripts/fetch_candles.py", "--platform=hyperliquid", "--type=perps", "--symbol=ETH", "--timeframe=1h", "--limit=50"}

	e.scheduler(hlReadsPython)
	tool(0, nil, manifest...)
	tool(0, nil, candles...)
	_, plain := e.seen()
	if _, err := os.Lstat(e.fp.auth); !os.IsNotExist(err) || plain == 0 {
		t.Fatalf("a host without shared evidence sent %d requests and has the directory: %v", plain, err)
	}
	refused := e.run(0, []string{hlSharedWeightEnv + "=required"}, e.python(), "-c", "import sys; sys.path.insert(0, 'backtest'); import offline_manifest as m\ntry:\n    m._post_info({'type': 'allMids'}, retries=1)\nexcept m.ManifestError as exc:\n    print(exc)")
	if _, after := e.seen(); after != plain || !strings.Contains(refused, feedWeightInitCommand) {
		t.Fatalf("with %s=required and no record the tool sent %d requests: %s", hlSharedWeightEnv, after-plain, refused)
	}
	e.reset()

	e.run(0, nil, e.fp.bin, feedWeightInitCommand)
	e.nextWindow()
	e.scheduler(hlReadsGo)
	e.agrees("the Go scheduler", feedMemberKindScheduler)
	e.nextWindow()
	e.scheduler(hlReadsPython)
	e.agrees("the Python scheduler", feedMemberKindScheduler)
	e.nextWindow()
	e.run(0, nil, e.fp.bin, "hl-read-compare", "--config", e.cfg, "--symbol", "ETH", "--since-ms", strconv.FormatInt(time.Now().Add(-3*time.Hour).UnixMilli(), 10))
	e.agrees("the compare command", "command:hl-read-compare")
	e.nextWindow()
	tool(0, nil, manifest...)
	tool(0, nil, candles...)
	tool(0, nil, "shared_scripts/fetch_hl_user_fills.py", "--since-ms=1700000000000")
	e.agrees("the standalone tools", "tool:fetch_hl_user_fills.py", "tool:fetch_candles.py")

	e.nextWindow()
	for i := range 2 {
		blocked, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		e.v.set(func() {
			e.v.fault = func(r hlReadsRequest, _ int, _ http.ResponseWriter) bool {
				once.Do(func() { close(blocked); <-release })
				return false
			}
		})
		cmd := exec.Command(e.fp.bin, "hl-read-compare", "--config", e.cfg, "--symbol", "ETH", "--since-ms", "1")
		cmd.Dir, cmd.Env = e.fp.root, e.environ()
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		<-blocked
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		close(release)
		e.v.set(func() { e.v.fault = nil })
		if out := tool(1, nil, candles...); !strings.Contains(out, feedWeightCauseSharedHold) {
			t.Errorf("killed command %d: an ordinary read while its child can still send: %s", i, out)
		}
		st := e.status()
		if weight, _ := e.seen(); e.used() < int64(weight) || slices.ContainsFunc(st.Members, func(m feedSharedMemberStatus) bool { return m.Active || m.Pending+m.InFlight > 0 }) {
			t.Errorf("killed command %d: the record holds %d, the venue got %d: %+v", i, e.used(), weight, st.Members)
		}
		e.nextWindow()
	}

	if out := tool(0, []string{"SW_HELPER=/nonexistent/go-trader"}, "-c", "import sys; sys.path.insert(0, 'backtest'); import offline_manifest as m\ntry:\n    m._post_info({'type': 'allMids'}, retries=1)\nexcept m.ManifestError as exc:\n    print(exc)"); !strings.Contains(out, "not sent") {
		t.Errorf("a tool with no helper binary: %s", out)
	}
	if _, n := e.seen(); n != 0 {
		t.Errorf("a tool with no helper binary sent %d requests", n)
	}
	before, err := os.ReadFile(filepath.Join(e.fp.auth, feedAuthorityRecordName))
	if err != nil {
		t.Fatal(err)
	}
	e.status()
	if after, _ := os.ReadFile(filepath.Join(e.fp.auth, feedAuthorityRecordName)); !bytes.Equal(before, after) {
		t.Error("the status command changed the record")
	}
}

func swCasePythonOrders(t *testing.T) {
	e := newSWEnv(t)
	e.writeConfig(hlReadsPython)
	e.inProcess()
	if code := runFeedWeightInit(nil); code != 0 {
		t.Fatalf("init exit %d", code)
	}
	e.nextWindow()
	sc := StrategyConfig{ID: "sw-eth", Type: "perps", Platform: "hyperliquid", Script: hyperliquidCheckScript, Args: []string{"hold", "ETH", "1h", "--mode=live"}}
	open := func() *HyperliquidExecuteResult {
		t.Helper()
		res, stderr, err := RunHyperliquidExecute(hlStrategyWriteAuth(sc, "ETH", hlWriteExecute), sc.Script, "ETH", "buy", 0.5, 2, 0, 0, "cross", 5, hlCloseModeNone, hlExecuteSnapshot{})
		if res == nil {
			t.Fatalf("entry: %v\n%s", err, stderr)
		}
		return res
	}
	closeIt := func() *HyperliquidExecuteResult {
		t.Helper()
		e.v.stop(41, "ETH", "A", "0.5", "1900")
		e.v.set(func() { e.v.position = hlReadsPosition("ETH", "0.5") })
		res, stderr, err := RunHyperliquidExecute(hlStrategyWriteAuth(sc, "ETH", hlWriteExecute), sc.Script, "ETH", "sell", 0.5, 0, 41, 0, "", 0, hlCloseModeReduceOnly, hlExecuteSnapshot{})
		if res == nil {
			t.Fatalf("close: %v\n%s", err, stderr)
		}
		return res
	}

	if res := open(); res.OrderOutcome != "filled" || e.sentTypes() != "updateLeverage order order" {
		t.Fatalf("an entry with free capacity: %+v", res)
	}
	e.agrees("a Python entry")

	e.nextWindow()
	e.fill(hlRESTWeightCeiling)
	if res := open(); res.OrderOutcome != hlOrderOutcomeNotSent || !strings.Contains(res.Error, feedWeightCauseSharedExhausted) {
		t.Errorf("an entry with no free capacity: %+v", res)
	}
	if got := e.sentTypes(); got != "" {
		t.Errorf("a refused entry sent %s", got)
	}
	if res := closeIt(); res.OrderOutcome != "filled" {
		t.Errorf("a close with no free capacity: %+v", res)
	}
	if got := e.sentTypes(); got != "cancel order" {
		t.Errorf("a close with no free capacity sent %s", got)
	}
	if weight, _ := e.seen(); e.used() != int64(hlRESTWeightCeiling+weight) {
		t.Errorf("the record holds %d after a close of weight %d above the ceiling", e.used(), weight)
	}

	e.nextWindow()
	e.v.set(func() {
		e.v.script = func(a hlSentAction, _ int, w http.ResponseWriter) bool {
			if a.Type != "updateLeverage" {
				return false
			}
			w.WriteHeader(http.StatusTooManyRequests)
			return true
		}
	})
	if res := open(); res.OrderOutcome != hlOrderOutcomeNotSent || e.sentTypes() != "updateLeverage" {
		t.Errorf("an entry whose first action gets HTTP 429: %+v", res)
	}
	if res := closeIt(); res.OrderOutcome != hlOrderOutcomeNotSent || !strings.Contains(res.Error, "host_paused") {
		t.Errorf("a close in the HTTP 429 pause: %+v", res)
	}
	if got := e.sentTypes(); got != "" {
		t.Errorf("a close in the HTTP 429 pause sent %s", got)
	}
	e.v.set(func() { e.v.script = nil })
	e.nextWindow()
	if res := closeIt(); res.OrderOutcome != "filled" || e.sentTypes() != "cancel order" {
		t.Errorf("a close after the pause: %+v", res)
	}

	e.nextWindow()
	lock, err := os.OpenFile(filepath.Join(e.fp.auth, feedAuthorityLockName), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	if res := open(); res.OrderOutcome != hlOrderOutcomeNotSent || e.sentTypes() != "" {
		t.Errorf("an entry while another program holds the record lock: %+v", res)
	}
	if res := closeIt(); res.OrderOutcome != "filled" || e.sentTypes() != "cancel order" {
		t.Errorf("a close while another program holds the record lock: %+v", res)
	}
	lock.Close()
	weight, _ := e.seen()
	if err := hlWeight.sharing().tx(context.Background(), "heartbeat", nil); err != nil {
		t.Fatal(err)
	}
	if used := e.used(); used < int64(weight) {
		t.Errorf("the record holds %d after the lock is free, the venue got %d without it", used, weight)
	}
	if left, err := os.ReadDir(feedAuthorityDebtDir(e.fp.auth)); err != nil || len(left) != 0 {
		t.Errorf("%d debt files stay after a transaction: %v", len(left), err)
	}

	e.nextWindow()
	record := filepath.Join(e.fp.auth, feedAuthorityRecordName)
	if err := os.Rename(e.fp.auth, e.fp.auth+".away"); err != nil {
		t.Fatal(err)
	}
	if res := open(); res.OrderOutcome != hlOrderOutcomeNotSent || e.sentTypes() != "" {
		t.Errorf("an entry with the shared directory gone: %+v", res)
	}
	if res := closeIt(); res.OrderOutcome != "filled" || e.sentTypes() != "cancel order" {
		t.Errorf("a close with the shared directory gone: %+v", res)
	}
	if _, err := os.Lstat(record); !os.IsNotExist(err) {
		t.Errorf("a program made a new record after the directory was lost: %v", err)
	}
	if err := os.Rename(e.fp.auth+".away", e.fp.auth); err != nil {
		t.Fatal(err)
	}
}

func swCaseLostParent(t *testing.T) {
	t.Setenv("HYPERLIQUID_ACCOUNT_ADDRESS", hlReadsAccount)
	t.Setenv("HYPERLIQUID_SECRET_KEY", hlOrdersTestKey)
	e := newSWEnv(t)
	e.writeConfig(hlReadsPython)
	e.inProcess()
	if code := runFeedWeightInit(nil); code != 0 {
		t.Fatalf("init exit %d", code)
	}
	e.nextWindow()
	child := func(breakOn string, args ...string) (string, *hlChildChannel) {
		t.Helper()
		ctx := withHLChildClass(context.Background(), hlChildSideEffectClass(hyperliquidCheckScript, args))
		channel, end, err := openHLChildChannel(ctx)
		if err != nil {
			t.Fatal(err)
		}
		e.v.set(func() {
			e.v.script = func(a hlSentAction, nth int, w http.ResponseWriter) bool {
				if a.Type == breakOn && nth == 1 {
					channel.conn.Close()
				}
				return false
			}
		})
		cmd := exec.Command(e.python(), append([]string{egressBootstrapScript, hyperliquidCheckScript}, args...)...)
		cmd.Dir, cmd.Env, cmd.ExtraFiles = e.fp.root, e.environ(fmt.Sprintf("%s=3", hlChannelFDEnv)), []*os.File{end}
		var out, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &stderr
		go channel.serve()
		_ = cmd.Run()
		end.Close()
		channel.finish()
		e.v.set(func() { e.v.script = nil })
		if out.Len() == 0 {
			t.Fatalf("no reply: %s", stderr.String())
		}
		return out.String(), channel
	}
	out, _ := child("updateLeverage", "--execute", "--symbol=ETH", "--side=buy", "--size=0.5", "--mode=live", "--margin-mode=cross", "--leverage=5", "--stop-loss-pct=2")
	if got := e.sentTypes(); got != "updateLeverage" || !strings.Contains(out, `"order_outcome": "not_sent"`) {
		t.Errorf("an entry that loses its channel before the order sent %q: %s", got, out)
	}
	e.nextWindow()
	out, _ = child("order", "--execute", "--symbol=ETH", "--side=buy", "--size=0.5", "--mode=live", "--stop-loss-pct=2")
	if got := e.sentTypes(); got != "order order" || !strings.Contains(out, `"stop_loss_oid"`) {
		t.Errorf("an entry that loses its channel after the order sent %q, want the order and its stop: %s", got, out)
	}
	e.nextWindow()
	e.v.stop(41, "ETH", "A", "0.5", "1900")
	e.v.set(func() { e.v.position = hlReadsPosition("ETH", "0.5") })
	out, channel := child("cancel", "--execute", "--symbol=ETH", "--side=sell", "--size=0.5", "--mode=live", "--close-mode=reduce_only", "--cancel-stop-loss-oid=41")
	if got := e.sentTypes(); got != "cancel order" || !strings.Contains(out, `"order_outcome": "filled"`) {
		t.Errorf("a close that loses its channel sent %q: %s", got, out)
	}
	if st := e.status(); st.UncertainUntil == "" || e.used() < int64(channel.class.bound) {
		t.Errorf("a broken close channel holds ordinary work until %q with %d weight used, want the %d bound", st.UncertainUntil, e.used(), channel.class.bound)
	}
	e.reset()
	if out := e.run(0, nil, e.python(), "-c", "import sys; sys.path.insert(0, 'backtest'); import offline_manifest as m\ntry:\n    m._post_info({'type': 'allMids'}, retries=1)\nexcept m.ManifestError as exc:\n    print(exc)"); !strings.Contains(out, feedWeightCauseSharedHold) {
		t.Errorf("an ordinary read in the uncertain hold: %s", out)
	}
	if _, n := e.seen(); n != 0 {
		t.Errorf("%d ordinary requests left in the uncertain hold", n)
	}
}
