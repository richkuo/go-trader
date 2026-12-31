//go:build pyintegration

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestLiveEngineSwitchThroughTheScheduler(t *testing.T) {
	e := newMRPEnv(t, 120)
	e.bin = sjStampedBinary(t)
	venue := newLatrVenue(t, e.root, []map[string]any{latrStopOrder(501, "long", 0.5, 60), latrStopOrder(502, "long", 0.5, 60)})
	children := useEngineChildren(t, map[string]int{"BTC": 5})
	pyPath := "PYTHONPATH=" + children.dir
	port := htfITFreePort(t)
	write := func(feed string, engines map[string]string, extra ...map[string]any) string {
		return e.writeConfig("config.json", func(doc map[string]any) {
			doc["status_port"], doc["strategy_engine"], doc["market_feed"] = port, "python", feed
			var list []any
			for _, id := range []string{"sw-a", "sw-b"} {
				sc := mrpManualStrategy(id, "short")
				sc["close_strategy"] = map[string]any{"name": "tiered_tp_pct", "params": map[string]any{"tp_tiers": []any{map[string]any{"profit_pct": 5, "close_fraction": 0.5}, map[string]any{"profit_pct": 9, "close_fraction": 1.0}}}}
				sc["stop_loss_atr_mult"] = 2
				if engines[id] != "" {
					sc["strategy_engine"] = engines[id]
				}
				list = append(list, sc)
			}
			for _, sc := range extra {
				list = append(list, sc)
			}
			doc["strategies"] = list
		})
	}
	cfgPath := write("websocket", nil)
	positions := map[string]*Position{}
	for i, id := range []string{"sw-a", "sw-b"} {
		positions[id] = &Position{Symbol: "BTC", TradePositionID: "pos-" + id, Quantity: 0.5, InitialQuantity: 0.5, AvgCost: 100, EntryATR: 20, Side: "long", Multiplier: 1, Leverage: 1,
			OwnerStrategyID: id, OpenedAt: time.Now().Add(-time.Hour), StopLossOID: int64(501 + i), StopLossTriggerPx: 60, RiskAnchorPrice: 100, ATRMethodAtOpen: ATRMethodSimple}
	}
	e.seedPositions(cfgPath, positions)

	type engineStatus struct {
		Strategies map[string]struct {
			StrategyEngine *strategyEngineView `json:"strategy_engine"`
		} `json:"strategies"`
		StrategyEngine *strategyEngineSummary `json:"strategy_engine"`
	}
	status := func() engineStatus {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/status", port), nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+e.token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		var out engineStatus
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatalf("/status: %v\n%s", err, body)
		}
		return out
	}
	cli := func(args ...string) string {
		t.Helper()
		cmd := exec.Command(e.bin, args...)
		cmd.Dir, cmd.Env = e.root, e.env(pyPath)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	inspect := func(id string, want string, effective string) {
		t.Helper()
		text := cli("inspect", "--config", cfgPath, id)
		if !strings.Contains(text, want) {
			t.Errorf("%s: inspect does not say %q\n%s", id, want, text)
		}
		doc := cli("inspect", "--config", cfgPath, "--json", id)
		if !strings.Contains(strings.ReplaceAll(doc, " ", ""), `"strategy_engine_effective":"`+effective+`"`) {
			t.Errorf("%s: inspect --json does not give %s\n%s", id, effective, doc)
		}
		if got := cli("strategy-eval", "--engines", cfgPath); !strings.Contains(strings.ReplaceAll(got, " ", ""), `"`+id+`":"`+effective+`"`) {
			t.Errorf("%s: --engines does not give %s: %s", id, effective, got)
		}
	}
	counts := func(lines []string) (checks, bundles int) {
		for _, line := range lines {
			if strings.Contains(line, "check_regime.py") && !strings.Contains(line, "--probe-only") {
				bundles++
			}
		}
		return engineChecks(lines), bundles
	}

	daemon := e.startDaemon(cfgPath, 0, pyPath)
	daemon.waitCycles(1)
	book := latrITBook(t, cfgPath, mrpCycles(daemon.output()))
	seen := 0
	stage := func(name string, a, b, running string, checks, bundles int) {
		t.Helper()
		lines := children.started(t)[seen:]
		seen = len(children.started(t))
		gotChecks, gotBundles := counts(lines)
		if gotChecks != checks || gotBundles != bundles {
			t.Errorf("%s: %d signal checks and %d regime checks started in Python, want %d and %d\n%s", name, gotChecks, gotBundles, checks, bundles, strings.Join(lines, "\n"))
		}
		got := status().Strategies
		if v := got["sw-a"].StrategyEngine; v == nil || v.Configured != a || v.Running != running {
			t.Errorf("%s: /status of sw-a %+v, want %s on %s", name, v, a, running)
		}
		if v := got["sw-b"].StrategyEngine; v == nil || v.Configured != b {
			t.Errorf("%s: /status of sw-b %+v, want %s", name, v, b)
		}
		if now := latrITBook(t, cfgPath, mrpCycles(daemon.output())); !reflect.DeepEqual(now, book) {
			t.Errorf("%s: positions, stops or trades changed\nbefore %s\nafter  %s", name, book, now)
		}
		if v := venue.read(); len(v.Placed)+len(v.Cancelled)+len(v.Modified) != 0 || len(v.Orders) != 2 {
			t.Errorf("%s: the stops changed at the venue: %+v", name, v)
		}
	}
	reload := func(engines map[string]string) {
		t.Helper()
		write("websocket", engines)
		reloads := strings.Count(daemon.output(), "strategy[sw-a].strategy_engine:")
		if err := daemon.cmd.Process.Signal(syscall.SIGHUP); err != nil {
			t.Fatal(err)
		}
		daemon.waitLog("the reload", 90*time.Second, func(s string) bool { return strings.Count(s, "strategy[sw-a].strategy_engine:") > reloads })
		daemon.waitFreshCycle()
	}
	stage("start", "python", "python", "python", 2, 1)
	inspect("sw-a", "python (inherited from global)", "python")

	reload(map[string]string{"sw-a": "shadow", "sw-b": "go"})
	var shadow *strategyEngineView
	for limit := time.Now().Add(20 * time.Second); time.Now().Before(limit); time.Sleep(100 * time.Millisecond) {
		if shadow = status().Strategies["sw-a"].StrategyEngine; shadow != nil && shadow.Comparison != nil && shadow.Comparison.Matched+shadow.Comparison.Differing > 0 && shadow.Comparison.Regime.Pending == 0 {
			break
		}
	}
	stage("shadow", "shadow", "go", "python", 1, 1)
	if c := shadow.Comparison; c == nil || c.Status != engineSessionCollecting || c.Checks != 1 || c.Matched != 1 || !c.Complete || c.Regime.Matched != 1 || c.Coverage.Long != 1 || c.Coverage.KnownLot != 1 {
		t.Errorf("shadow: comparison %s\n%s", engineValueText(c), daemon.output())
	}
	if s := status().StrategyEngine; s == nil || s.Shadow == nil || s.Shadow.Strategies != 1 || s.Shadow.Compared != 2 || s.Shadow.Incomplete != 0 {
		t.Errorf("shadow: summary %+v", s)
	}
	inspect("sw-a", "shadow (per-strategy); the check runs Python; the Go comparison is on", "python")

	reload(map[string]string{"sw-a": "go", "sw-b": "go"})
	stage("go", "go", "go", "go", 0, 0)
	if v := status().Strategies["sw-a"].StrategyEngine; v.GoChecks != 1 || v.GoErrors != 0 || v.Comparison == nil || v.Comparison.Status != engineSessionEnded {
		t.Errorf("go: %s", engineValueText(v))
	}
	inspect("sw-a", "go (per-strategy)", "go")

	reload(map[string]string{"sw-a": "python", "sw-b": "go"})
	stage("back", "python", "go", "python", 1, 1)
	daemon.stop()
	log := daemon.output()
	for _, want := range []string{"[sw-a] [INFO] Strategy engine: shadow", "[sw-a] [INFO] Strategy engine: go", "[sw-a] [INFO] Strategy engine: python", "[engine-shadow] sw-a session=1 started", "[engine-shadow] sw-a session=1 ended"} {
		if !strings.Contains(log, want) {
			t.Errorf("the log lacks %q", want)
		}
	}
	for _, line := range strings.Split(log, "\n") {
		if strings.Contains(line, "engine-shadow") || strings.Contains(line, "Strategy engine:") || strings.Contains(line, "].strategy_engine:") {
			t.Log(line)
		}
	}
	db := sjOpenJournal(t, filepath.Join(e.dir, "state.db"))
	for id, want := range map[string]string{"sw-a": "python>go>python", "sw-b": "python>go"} {
		rows, err := db.Query(`SELECT engine_to FROM settings_journal_engine_spans WHERE owner_key LIKE '%|' || ? || '|%' ORDER BY id`, id)
		if err != nil {
			t.Fatal(err)
		}
		var chain []string
		for rows.Next() {
			var engine string
			if err := rows.Scan(&engine); err != nil {
				t.Fatal(err)
			}
			if engine != "" && (len(chain) == 0 || chain[len(chain)-1] != engine) {
				chain = append(chain, engine)
			}
		}
		rows.Close()
		if got := strings.Join(chain, ">"); got != want {
			t.Errorf("%s: the journal holds %q, want %q", id, got, want)
		}
	}

	write("websocket", map[string]string{"sw-a": "shadow", "sw-b": "go"})
	if out := cli("--config", cfgPath, "--once"); !strings.Contains(out, "[engine-shadow] sw-a session=1 summary: checks=1 compared=1 matched=1 differing=0 input_mismatch=0 not_compared=map[] complete=true; regime checks=1 compared=1 matched=1") {
		t.Errorf("--once gives no complete comparison summary\n%s", out)
	} else {
		t.Log(out[strings.Index(out, "[engine-shadow] sw-a session=1 summary"):][:220])
	}

	custom := mrpManualStrategy("sw-script", "short")
	custom["script"], custom["strategy_engine"] = "shared_scripts/check_strategy.py", "go"
	option := mrpManualStrategy("sw-option", "short")
	option["args"], option["strategy_engine"] = []any{"hold", "BTC", "1m", "--mode=live", "--python-only"}, "go"
	write("websocket", nil, custom, option)
	inspect("sw-script", "is not the built-in check", "python")
	inspect("sw-option", "an option that only the Python check reads", "python")

	write("rest", map[string]string{"sw-a": "go", "sw-b": "shadow"})
	const rest = `market_feed must be "websocket" or "shared"`
	inspect("sw-a", rest, "python")
	inspect("sw-b", "no comparison runs", "python")
	if err := os.Truncate(children.log, 0); err != nil {
		t.Fatal(err)
	}
	restarted := e.startDaemon(cfgPath, 0, pyPath)
	restarted.waitCycles(1)
	got := status().Strategies
	if v := got["sw-a"].StrategyEngine; v == nil || v.Configured != "go" || v.Running != "python" || !strings.Contains(v.FallbackReason, rest) || v.GoChecks != 0 || v.Comparison != nil {
		t.Errorf("rest: /status of sw-a %s", engineValueText(v))
	}
	if v := got["sw-b"].StrategyEngine; v == nil || v.Comparison == nil || v.Comparison.Status != engineSessionUnsupported || v.Comparison.Session != 1 || v.Comparison.Compared != 0 || v.Comparison.NotCompared[engineOutcomeUnsupported] != 1 {
		t.Errorf("rest: /status of sw-b %s", engineValueText(v))
	}
	if n, _ := counts(children.started(t)); n == 0 {
		t.Error("rest: no Python check started")
	}
	restarted.stop()
	if out := restarted.output(); !strings.Contains(out, "[sw-a] [WARN] Strategy engine: go is configured, but this check runs Python") {
		t.Errorf("rest: the log gives no reason\n%s", out)
	}
}

func latrITBook(t *testing.T, cfgPath string, cycles int) string {
	t.Helper()
	cfg, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	store, err := openToolStateStoreReadOnly(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var state *AppState
	for limit := time.Now().Add(20 * time.Second); state == nil || state.CycleCount < cycles; time.Sleep(100 * time.Millisecond) {
		if time.Now().After(limit) {
			t.Fatalf("cycle %d ended, but the state file holds cycle %d", cycles, state.CycleCount)
		}
		if state, _, err = LoadStateWithStore(cfg, store); err != nil {
			t.Fatal(err)
		}
	}
	book := map[string]any{}
	for id, s := range state.Strategies {
		book[id] = []any{s.Positions, s.TradeHistory, s.Cash}
	}
	raw, err := json.Marshal(book)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}
