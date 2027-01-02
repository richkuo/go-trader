//go:build pyintegration

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

const pcBrokenOnPurpose = "broken on purpose"

func pcLink(t *testing.T, from, to string, skip ...string) {
	t.Helper()
	entries, err := os.ReadDir(from)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(to, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, en := range entries {
		if slices.Contains(skip, en.Name()) {
			continue
		}
		if err := os.Symlink(filepath.Join(from, en.Name()), filepath.Join(to, en.Name())); err != nil {
			t.Fatal(err)
		}
	}
}

func pcStage(t *testing.T) string {
	t.Helper()
	root, dir := entryOperatorRepoRoot(t), t.TempDir()
	pcLink(t, root, dir, ".git", "shared_scripts", "backtest")
	pcLink(t, filepath.Join(root, "shared_scripts"), filepath.Join(dir, "shared_scripts"))
	pcLink(t, filepath.Join(root, "backtest"), filepath.Join(dir, "backtest"))
	return dir
}

func pcReplace(t *testing.T, stage, script, text string) {
	t.Helper()
	path := filepath.Join(stage, script)
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func pcBreakOperation(t *testing.T, stage, script, flag string) {
	t.Helper()
	real := filepath.Join(entryOperatorRepoRoot(t), script)
	pcReplace(t, stage, script, fmt.Sprintf("import runpy, sys\nif %q in sys.argv:\n    sys.exit(%q)\nsys.path[0], sys.argv[0] = %q, %q\nrunpy.run_path(%q, run_name=\"__main__\")\n",
		flag, pcBrokenOnPurpose, filepath.Dir(real), real, real))
}

func pcRepair(t *testing.T, stage, script string) {
	t.Helper()
	path := filepath.Join(stage, script)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(entryOperatorRepoRoot(t), script), path); err != nil {
		t.Fatal(err)
	}
}

type pcTelegram struct {
	srv  *httptest.Server
	mu   sync.Mutex
	sent []string
}

func newPCTelegram(t *testing.T) *pcTelegram {
	t.Helper()
	tg := &pcTelegram{}
	tg.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Text string `json:"text"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if strings.HasSuffix(r.URL.Path, "/sendMessage") {
			tg.mu.Lock()
			tg.sent = append(tg.sent, body.Text)
			tg.mu.Unlock()
		}
		fmt.Fprint(w, `{"ok":true,"result":[]}`)
	}))
	t.Cleanup(tg.srv.Close)
	return tg
}

func (tg *pcTelegram) matching(text string) []string {
	tg.mu.Lock()
	defer tg.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(tg.sent), func(s string) bool { return !strings.Contains(s, text) })
}

func (tg *pcTelegram) attach(f *bnDaemonFixture) {
	f.env = append(f.env, telegramTestURLEnv+"="+tg.srv.URL+"/bot", "TELEGRAM_BOT_TOKEN=fixture-bot")
	f.editConfig(func(doc map[string]any) {
		doc["telegram"] = map[string]any{"enabled": true, "owner_chat_id": "77", "channels": map[string]any{"hyperliquid": "1", "hyperliquid-paper": "2"}}
	})
}

func pcHyperliquid(id, mode string, extra map[string]any) map[string]any {
	sc := map[string]any{"id": id, "type": "perps", "platform": "hyperliquid", "script": hyperliquidCheckScript, "args": []any{"hold", "ETH", "1h", "--mode=" + mode},
		"capital": 1000, "leverage": 1, "max_drawdown_pct": 90}
	for k, v := range extra {
		sc[k] = v
	}
	return sc
}

func pcRequired(out string) []string {
	var found []string
	for _, line := range strings.Split(out, "\n") {
		if rest, ok := strings.CutPrefix(line, "[python-contracts] required: "); ok {
			name, _, _ := strings.Cut(rest, " (")
			found = append(found, strings.TrimSuffix(strings.Replace(filepath.Base(name), ".py ", " ", 1), " "))
		}
	}
	return found
}

func pcCases(t *testing.T) {
	t.Run("missed_live_stop_is_placed_once", pcCaseMissedLiveStop)
	t.Run("parallel", func(t *testing.T) {
		t.Run("required_by_config", pcCaseRequiredByConfig)
		t.Run("interpreter", pcCaseInterpreter)
		t.Run("refused_start", pcCaseRefusedStart)
		t.Run("optional_tools", pcCaseOptionalTools)
		t.Run("once_without_checks", pcCaseOnceWithoutChecks)
	})
}

func pcCaseRequiredByConfig(t *testing.T) {
	t.Parallel()
	const account, prices = "HYPERLIQUID_ACCOUNT_ADDRESS=" + hlReadsAccount, "shared_scripts/check_price.py"
	check, closer := hyperliquidCheckScript, hyperliquidLiveCloseScript
	liveReads := []string{"check_hyperliquid limit_status", "check_hyperliquid list_open_orders", "check_hyperliquid recover_entry"}
	orders := []string{"check_hyperliquid cancel_order", "check_hyperliquid execute", "check_hyperliquid limit_open", "check_hyperliquid sync_protection", "check_hyperliquid update_stop_loss", "close_hyperliquid_position close_position"}
	both := append(append([]string{"fetch_hl_user_fills user_fills"}, liveReads...), orders...)
	goClient := map[string]any{"reads": "go", "orders": "go"}
	mixed := map[string]any{"strategy_engine": "go", "args": []any{"sma_crossover", "ETH", "1h", "--mode=paper"}, "stop_loss_atr_mult": 2,
		"open_strategy": map[string]any{"name": "sma_crossover", "params": map[string]any{"slow_period": 15}},
		"regime_profile_allocation": map[string]any{"window": "medium", "profiles": map[string]any{"trending_up": "first", "trending_down": "second", "ranging": "first"}, "confirm_bars": 12, "initial_profile": "first",
			"param_sets": map[string]any{"first": map[string]any{"fast_period": 5}, "second": map[string]any{"fast_period": 5.5}}}}
	for _, c := range []struct {
		name     string
		root     map[string]any
		scs      []map[string]any
		env      []string
		broken   string
		want     []string
		failed   string
		contains []string
	}{
		{name: "a_root_python_setting_that_each_strategy_overrides", root: map[string]any{"strategy_engine": "python", "market_feed": "websocket"},
			scs: []map[string]any{pcHyperliquid("hl-a", "paper", map[string]any{"strategy_engine": "go"})}, broken: check},
		{name: "rest_for_an_unrelated_venue", root: map[string]any{"market_feed": "rest"}, scs: []map[string]any{rhYahooEntry("rh-a", "hold", "BTC", "1h", nil)}, broken: check},
		{name: "python_engine", root: map[string]any{"market_feed": "websocket"}, scs: []map[string]any{pcHyperliquid("hl-a", "paper", map[string]any{"strategy_engine": "python"})},
			broken: check, want: []string{"check_hyperliquid check"}, failed: check + " check:"},
		{name: "mixed_profiles", root: map[string]any{"market_feed": "websocket", "regime": map[string]any{"enabled": true, "timeframe": "1h", "windows": map[string]any{"medium": map[string]any{"classifier": "adx", "period": 14}}}},
			scs: []map[string]any{pcHyperliquid("hl-a", "paper", mixed), pcHyperliquid("hl-b", "paper", map[string]any{"strategy_engine": "go"})}, broken: regimeCheckScript,
			want: []string{"check_hyperliquid check", "check_regime regime_bundle_hyperliquid"}, failed: regimeCheckScript + " regime_bundle_hyperliquid:", contains: []string{"[hl-b]"}},
		{name: "rest_feed_with_a_batch", root: map[string]any{"market_feed": "rest"}, scs: []map[string]any{pcHyperliquid("hl-a", "paper", nil), pcHyperliquid("hl-b", "paper", nil)},
			broken: "--batch-check", want: []string{"check_hyperliquid batch_check", "check_hyperliquid check"}, failed: check + " batch_check:"},
		{name: "live_shadow", root: map[string]any{"market_feed": "websocket"}, scs: []map[string]any{pcHyperliquid("hl-a", "live", map[string]any{"strategy_engine": "shadow"})},
			env: []string{account}, broken: check, want: []string{"check_hyperliquid check"}, failed: check + " check:"},
		{name: "python_orders", root: map[string]any{"market_feed": "websocket", "hyperliquid_client": map[string]any{"reads": "go", "orders": "python"}}, scs: []map[string]any{pcHyperliquid("hl-a", "live", nil)},
			env: []string{account}, broken: closer, want: append([]string{"fetch_hl_agent_status wallet_status"}, orders...), failed: closer + " close_position:"},
		{name: "account_not_set", root: map[string]any{"market_feed": "websocket"}, scs: []map[string]any{pcHyperliquid("hl-a", "live", nil)}, env: []string{"HYPERLIQUID_ACCOUNT_ADDRESS="},
			broken: "--update-stop-loss", want: both, failed: check + " update_stop_loss:", contains: []string{"HYPERLIQUID_ACCOUNT_ADDRESS is not set"}},
		{name: "account_not_valid", root: map[string]any{"market_feed": "websocket"}, scs: []map[string]any{pcHyperliquid("hl-a", "live", nil)}, env: []string{"HYPERLIQUID_ACCOUNT_ADDRESS=0x12"},
			broken: hlUserFillsScript, want: both, failed: hlUserFillsScript + " user_fills:", contains: []string{"HYPERLIQUID_ACCOUNT_ADDRESS is not a valid address"}},
		{name: "binance_us_reads_in_python", root: map[string]any{"binanceus_client": map[string]any{"reads": "python"}}, scs: []map[string]any{bnStrategy("bn-a", "hold", "A/USDT", map[string]any{"strategy_engine": "python"})},
			broken: prices, want: []string{"check_price prices", "check_strategy check", "fetch_candles candles"}, failed: prices + " prices:"},
		{name: "okx_paper_stop", scs: []map[string]any{{"id": "okx-a", "type": "perps", "platform": "okx", "script": "shared_scripts/check_okx.py", "args": []any{"hold", "BTC", "1h", "--mode=paper", "--inst-type=swap"},
			"capital": 1000, "leverage": 1, "max_drawdown_pct": 90, "stop_loss_pct": 5}}, broken: "--okx-stop",
			want: []string{"check_okx check", "check_okx stop", "fetch_candles candles"}, failed: "shared_scripts/check_okx.py stop:"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newBNDaemonFixture(t)
			f.root = pcStage(t)
			f.env = append(f.env, "HYPERLIQUID_ACCOUNT_ADDRESS=", "HYPERLIQUID_SECRET_KEY="+hlOrdersTestKey, "BN_TEST_LOG="+f.launches)
			f.env = append(f.env, c.env...)
			f.writeChecks("go", nil, c.scs...)
			f.editConfig(func(doc map[string]any) {
				if c.root["hyperliquid_client"] == nil {
					doc["hyperliquid_client"] = goClient
				}
				for k, v := range c.root {
					doc[k] = v
				}
			})
			if script, isFlag := check, strings.HasPrefix(c.broken, "--"); isFlag {
				if c.broken == "--okx-stop" {
					script = "shared_scripts/check_okx.py"
				}
				pcBreakOperation(t, f.root, script, c.broken)
			} else {
				pcReplace(t, f.root, c.broken, "raise SystemExit('"+pcBrokenOnPurpose+"')\n")
			}
			out, code := f.command("probe", "--config", f.cfgPath)
			got, want := pcRequired(out), slices.Clone(c.want)
			slices.Sort(got)
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Errorf("required %v, want %v\n%s", got, want, out)
			}
			if c.failed == "" {
				if code != 0 || !strings.Contains(out, "\nprobe: OK (") {
					t.Errorf("exit %d for a broken script that no route uses\n%s", code, out)
				}
				return
			}
			for _, text := range append(c.contains, "probe: "+c.failed, pcBrokenOnPurpose) {
				if code != ExitProbeFailure || !strings.Contains(out, text) {
					t.Errorf("exit %d, want %d and %q\n%s", code, ExitProbeFailure, text, out)
				}
			}
		})
	}
	t.Run("custom_script_gets_no_order_flag", func(t *testing.T) {
		t.Parallel()
		f := newBNDaemonFixture(t)
		f.root = pcStage(t)
		asked := filepath.Join(f.dir, "asked")
		pcReplace(t, f.root, "shared_scripts/own_check.py", fmt.Sprintf("import sys\nopen(%q, 'a').write(' '.join(sys.argv[1:]) + '\\n')\n", asked))
		f.env = append(f.env, account, "HYPERLIQUID_SECRET_KEY="+hlOrdersTestKey)
		f.writeChecks("go", nil, pcHyperliquid("hl-a", "live", map[string]any{"script": "shared_scripts/own_check.py"}))
		f.editConfig(func(doc map[string]any) { doc["hyperliquid_client"] = goClient })
		out, code := f.command("probe", "--config", f.cfgPath)
		blob, _ := os.ReadFile(asked)
		if lines := strings.Split(strings.TrimSpace(string(blob)), "\n"); code != 0 || len(lines) != 2 || !strings.HasPrefix(lines[0], "probe BTC 1h") || !strings.HasPrefix(lines[1], "probe BTC 1h") {
			t.Errorf("exit %d, the custom script got %q\n%s", code, lines, out)
		}
		for _, op := range []string{"execute", "update_stop_loss", "limit_status", "cancel_order"} {
			if !strings.Contains(out, "[python-contracts] unverified: shared_scripts/own_check.py "+op+" (") {
				t.Errorf("no unverified line for %s\n%s", op, out)
			}
		}
	})
}

func pcCaseInterpreter(t *testing.T) {
	t.Parallel()
	goOnly := []map[string]any{pcHyperliquid("hl-a", "paper", nil)}
	python := []map[string]any{pcHyperliquid("hl-a", "paper", map[string]any{"strategy_engine": "python"})}
	for _, c := range []struct {
		name   string
		venv   string
		broken string
		scs    []map[string]any
		code   int
		want   []string
	}{
		{"usable_with_a_broken_optional_tool", "usable", pythonPreviewScript, goOnly, ExitProbeFailure, []string{"probe: shared_scripts/simulate_strategy.py preview:", pcBrokenOnPurpose}},
		{"absent_with_optional_tools_only", "absent", "", goOnly, 0, []string{"required=0 ", "is not installed; this command cannot see", "\nprobe: disabled without .venv/bin/python3: preview (shared_scripts/simulate_strategy.py)", "\nprobe: disabled without .venv/bin/python3: tuning (backtest/tune_live.py)", "\nprobe: OK ("}},
		{"absent_with_a_required_check", "absent", "", python, ExitProbeFailure, []string{"is not installed, but these Python checks need it", "check_hyperliquid.py check", "saved state"}},
		{"absent_with_no_strategy", "absent", "", nil, 0, []string{"is not installed; this command cannot see", "\nprobe: OK (0 unique check scripts"}},
		{"dangling_link_with_a_required_check", "dangling", "", python, ExitProbeFailure, []string{"is present but is not a usable executable", "check_hyperliquid.py check"}},
		{"dangling_link_with_optional_tools_only", "dangling", "", goOnly, ExitProbeFailure, []string{"required=0 ", "is present but is not a usable executable"}},
		{"does_not_run_with_no_strategy", "failing", "", nil, ExitProbeFailure, []string{"is present but does not run"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newBNDaemonFixture(t)
			f.root = pcStage(t)
			f.env = append(f.env, pythonContractUnprobeTestEnv+"=")
			f.writeChecks("go", nil, c.scs...)
			f.editConfig(func(doc map[string]any) {
				doc["market_feed"], doc["hyperliquid_client"] = "websocket", map[string]any{"reads": "go", "orders": "go"}
			})
			if c.venv != "usable" {
				if err := os.Remove(filepath.Join(f.root, ".venv")); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Join(f.root, ".venv", "bin"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			python := filepath.Join(f.root, pythonInterpreterPath)
			var err error
			switch c.venv {
			case "dangling":
				err = os.Symlink(filepath.Join(f.dir, "gone"), python)
			case "failing":
				err = os.WriteFile(python, []byte("#!/bin/sh\nexit 3\n"), 0o755)
			}
			if err != nil {
				t.Fatal(err)
			}
			if c.broken != "" {
				pcReplace(t, f.root, c.broken, "raise SystemExit('"+pcBrokenOnPurpose+"')\n")
			}
			out, code := f.command("probe", "--config", f.cfgPath)
			for _, text := range c.want {
				if code != c.code || !strings.Contains(out, text) {
					t.Errorf("exit %d, want %d and %q\n%s", code, c.code, text, out)
				}
			}
		})
	}
}

func pcCaseRefusedStart(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, script, operation string
		args                    []string
	}{
		{"required", hyperliquidCheckScript, "check", nil},
		{"required_once", hyperliquidCheckScript, "check", []string{"--once"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f, tg, venue := newBNDaemonFixture(t), newPCTelegram(t), newHLReadsVenue(t)
			f.root = pcStage(t)
			pcReplace(t, f.root, c.script, "raise SystemExit('"+pcBrokenOnPurpose+"')\n")
			f.env = append(f.env, manualRegimeTestHLInfoEnv+"="+venue.srv.URL, pythonContractUnprobeTestEnv+"=")
			f.writeChecks("go", nil, pcHyperliquid("hl-a", "paper", map[string]any{"strategy_engine": "python"}))
			tg.attach(f)
			out, code := f.command(append([]string{"--config", f.cfgPath, "--status-port", fmt.Sprint(htfITFreePort(t))}, c.args...)...)
			if code != ExitProbeFailure || !strings.Contains(out, "compatibility probe failed: "+c.script+" "+c.operation+":") {
				t.Errorf("exit %d\n%s", code, out)
			}
			if sent := tg.matching("**Startup probe failed**"); len(sent) != 1 || !strings.Contains(sent[0], "refusing to start (exit 78") || !strings.Contains(sent[0], pcBrokenOnPurpose) {
				t.Errorf("owner messages %q", sent)
			}
			venue.mu.Lock()
			defer venue.mu.Unlock()
			if len(venue.requests) != 0 {
				t.Errorf("the refused start sent %d venue requests", len(venue.requests))
			}
			if _, err := os.Stat(filepath.Join(f.dir, "state.db")); !os.IsNotExist(err) {
				t.Errorf("the refused start opened the state file: %v", err)
			}
		})
	}
}

func pcUnprobed(probed ...string) string {
	return pythonContractUnprobeTestEnv + "=" + strings.Join(slices.DeleteFunc(slices.Clone(slowOptionalPythonContracts), func(key string) bool {
		_, operation, _ := strings.Cut(key, " ")
		return slices.Contains(probed, operation)
	}), ",")
}

func pcPythonStatus(t *testing.T, port int) pythonStatusView {
	t.Helper()
	var body struct {
		Python *pythonStatusView `json:"python"`
	}
	code, _, raw := bnRequestDaemon(t, port, http.MethodGet, "/status", "")
	if err := json.Unmarshal(raw, &body); err != nil || code != http.StatusOK || body.Python == nil {
		t.Fatalf("status %d %v: %s", code, err, raw)
	}
	return *body.Python
}

func bnRequestDaemon(t *testing.T, port int, method, path, body string) (int, http.Header, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, fmt.Sprintf("http://127.0.0.1:%d%s", port, path), strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer fixture-status-token")
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 60 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, resp.Header, raw
}

func pcWaitTools(t *testing.T, d *mrpDaemon, generation int64, want map[string]string) pythonStatusView {
	t.Helper()
	var got pythonStatusView
	for deadline := time.Now().Add(90 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		got = pcPythonStatus(t, d.port)
		ready := got.Generation == generation
		for tool, state := range want {
			ready = ready && got.Tools[tool].State == state
		}
		if ready {
			return got
		}
	}
	t.Fatalf("generation %d with %v did not come, the daemon shows %+v\n%s", generation, want, got, d.output())
	return got
}

func pcCaseOptionalTools(t *testing.T) {
	t.Parallel()
	const warning, title = "[python-contracts] WARN: ", "**Optional Python tool check failed**"
	const available, disabled, pending = "available", "disabled", "pending"
	f, tg := newBNDaemonFixture(t), newPCTelegram(t)
	f.root = pcStage(t)
	secrets := []string{"fixture-status-token", hlReadsAccount, hlOrdersTestKey, "fixture-provider-key"}
	broken := "raise SystemExit('" + pcBrokenOnPurpose + " " + strings.Join(secrets, " ") + "')\n"
	for _, script := range []string{pythonPreviewScript, pythonTuningScript, pythonDriftScript, diMomentumScript} {
		pcReplace(t, f.root, script, broken)
	}
	pcReplace(t, f.root, pythonDriftScript, "import time\ntime.sleep(60)\n")
	f.env = append(f.env, pcUnprobed("preview", "drift", "tuning"), "HYPERLIQUID_ACCOUNT_ADDRESS="+hlReadsAccount, "HYPERLIQUID_SECRET_KEY="+hlOrdersTestKey, llmEntryAnalysisAPIKeyEnv+"=fixture-provider-key",
		manualRegimeTestHLInfoEnv+"="+newHLReadsVenue(t).srv.URL, manualRegimeTestHLWSEnv+"=ws://127.0.0.1:1")
	archive, latest := t.TempDir(), time.Now().UTC().Truncate(time.Hour).Add(-time.Hour)
	writeTestCandleArchive(t, archive, testArchiveSpec{Series: []testArchiveSeries{{ID: hlTestIdentity("BTC", "1h"), Bars: testArchiveBars(latest.Add(-600*time.Hour), latest, time.Hour)}}})
	f.writeChecks("go", nil, pcHyperliquid("hl-a", "paper", map[string]any{"args": []any{"sma_crossover", "BTC", "1h", "--mode=paper"}, "stop_loss_atr_mult": 1,
		"di_momentum_alert": map[string]any{"enabled": true, "profiles": []DIMomentumProfile{diMomProfile5m}}}))
	tg.attach(f)
	momentum := func(engine string) {
		f.editConfig(func(doc map[string]any) {
			doc["market_feed"], doc["support_jobs"] = "websocket", map[string]any{"di_momentum": engine}
			doc["hyperliquid_client"] = map[string]any{"reads": "go", "orders": "go"}
			doc["dashboard_candles"] = map[string]any{"archive_dir": archive}
		})
	}
	momentum(supportJobEngineGo)
	d := f.start()
	reload := func() {
		if err := d.cmd.Process.Signal(syscall.SIGHUP); err != nil {
			t.Fatal(err)
		}
	}
	preview := func() (int, string) {
		code, _, raw := bnRequestDaemon(t, d.port, http.MethodPost, "/api/strategies/hl-a/simulate", `{"limit":200}`)
		return code, string(raw)
	}
	d.waitCycles(1)
	d.waitLog("the candle archive", 60*time.Second, func(out string) bool { return strings.Contains(out, "[candle-archive] admitted generation") })
	first := pcWaitTools(t, d, 1, map[string]string{"preview": disabled, "drift": disabled, "tuning": disabled, "backtest": available})
	if first.Interpreter != "present" || len(first.Required) != 0 || first.Tools["preview"].CheckedAt == nil {
		t.Errorf("the status shows %+v", first)
	}
	if code, text := preview(); code != http.StatusServiceUnavailable || !strings.Contains(text, "strategy preview is unavailable: its check failed: ") || !strings.Contains(text, pcBrokenOnPurpose) {
		t.Errorf("the broken preview gave %d %s", code, text)
	}
	if code, _, raw := bnRequestDaemon(t, d.port, http.MethodPost, "/api/drift/runs", `{"partition":"paper","strategy_ids":["hl-a"]}`); code != http.StatusServiceUnavailable || !strings.Contains(string(raw), "backtest drift is unavailable: ") || !strings.Contains(string(raw), "timed out after "+probeTimeout.String()) {
		t.Errorf("the drift tool with a check that does not end gave %d %s", code, raw)
	}
	pcReplace(t, f.root, pythonDriftScript, broken)
	tuning := func() (int, string) {
		code, _, raw := bnRequestDaemon(t, d.port, http.MethodPost, "/api/tuning/runs", `{"strategy_ids":["hl-a"]}`)
		return code, string(raw)
	}
	if code, text := tuning(); code != http.StatusServiceUnavailable || !strings.Contains(text, "tuning is unavailable: its check failed: ") || !strings.Contains(text, "no tuning run was started") {
		t.Errorf("the broken tuning gave %d %s", code, text)
	}
	reload()
	pcWaitTools(t, d, 2, map[string]string{"preview": disabled, "drift": disabled})
	d.waitFreshCycle()

	pcRepair(t, f.root, pythonPreviewScript)
	momentum(supportJobEnginePython)
	reload()
	pcWaitTools(t, d, 3, map[string]string{"preview": available, "drift": disabled, "momentum": disabled})
	if code, text := preview(); code != http.StatusOK || !strings.Contains(text, `"simulated_markers"`) {
		t.Errorf("the repaired preview gave %d %s", code, text)
	}

	pcReplace(t, f.root, hyperliquidCheckScript, broken)
	f.editConfig(func(doc map[string]any) { doc["strategy_engine"] = "python" })
	reload()
	d.waitLog("the rejected reload", 60*time.Second, func(out string) bool {
		return strings.Contains(out, "[reload] ERROR: reload rejected; keeping previous config: the required Python check failed: ")
	})
	if got := pcWaitTools(t, d, 3, map[string]string{"preview": available, "momentum": disabled}); len(got.Required) != 0 {
		t.Errorf("the rejected reload left %+v", got)
	}

	f.editConfig(func(doc map[string]any) { delete(doc, "strategy_engine") })
	started := filepath.Join(f.dir, "late")
	pcReplace(t, f.root, pythonPreviewScript, fmt.Sprintf("import time\nopen(%q, 'w').close()\ntime.sleep(8)\nraise SystemExit('a late result')\n", started))
	reload()
	for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if _, err := os.Stat(started); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the slow check did not start\n%s", d.output())
		}
	}
	pcWaitTools(t, d, 4, map[string]string{"preview": pending})
	if code, text := preview(); code != http.StatusServiceUnavailable || !strings.Contains(text, "strategy preview is unavailable: "+pythonToolReasonPending) {
		t.Errorf("the pending preview gave %d %s", code, text)
	}
	pcRepair(t, f.root, pythonPreviewScript)
	reload()
	pcWaitTools(t, d, 5, map[string]string{"preview": available, "momentum": disabled})
	time.Sleep(8 * time.Second)
	pcWaitTools(t, d, 5, map[string]string{"preview": available})
	_, _, status := bnRequestDaemon(t, d.port, http.MethodGet, "/status", "")
	d.stop()

	out, sent := d.output(), tg.matching(title)
	if strings.Count(out, warning) != 4 || strings.Count(out, "[python-contracts] optional tool works again: "+pythonPreviewScript+" preview") != 1 || strings.Contains(out, "a late result") {
		t.Errorf("the log does not hold one warning for each failure\n%s", out)
	}
	if len(sent) != 2 || !strings.Contains(sent[0], pythonPreviewScript+" preview: ") || !strings.Contains(sent[0], pythonDriftScript+" drift: ") || !strings.Contains(sent[0], pythonTuningScript+" tuning: ") || !strings.Contains(sent[1], diMomentumScript+" momentum: ") || strings.Contains(sent[1], pythonDriftScript) {
		t.Errorf("owner messages %q", sent)
	}
	launched, err := os.ReadFile(f.launches)
	if err != nil {
		t.Fatal(err)
	}
	inspected, code := f.command("inspect", "--config", f.cfgPath, "hl-a")
	asJSON, jsonCode := f.command("inspect", "--config", f.cfgPath, "--json", "hl-a")
	if code != 0 || jsonCode != 0 || !strings.Contains(inspected, "Python requirements (from this config and this environment)") || !strings.HasSuffix(inspected, "Runtime state: "+pythonInspectRuntimeState+"\n") ||
		!strings.Contains(asJSON, `"runtime_state": "`+pythonInspectRuntimeState+`"`) || !strings.Contains(asJSON, `"tool": "momentum"`) {
		t.Errorf("inspect %d %s\ninspect JSON %d %s", code, inspected, jsonCode, asJSON)
	}
	if after, _ := os.ReadFile(f.launches); string(after) != string(launched) {
		t.Errorf("inspect started Python: %s", strings.TrimPrefix(string(after), string(launched)))
	}
	for _, secret := range secrets {
		for where, text := range map[string]string{"log": out, "owner messages": strings.Join(tg.matching(""), "\n"), "status": string(status), "inspect": inspected, "inspect JSON": asJSON} {
			if strings.Contains(strings.ToLower(text), strings.ToLower(secret)) {
				t.Errorf("the %s holds the secret %s", where, secret)
			}
		}
	}
}

func pcCaseOnceWithoutChecks(t *testing.T) {
	t.Parallel()
	f, tg := newBNDaemonFixture(t), newPCTelegram(t)
	f.root = pcStage(t)
	for _, script := range []string{pythonPreviewScript, pythonDriftScript, improvementScript} {
		pcReplace(t, f.root, script, "raise SystemExit('"+pcBrokenOnPurpose+"')\n")
	}
	f.env = append(f.env, pythonContractUnprobeTestEnv+"=")
	f.writeChecks("go", nil, bnStrategy("bn-a", "hold", "A/USDT", nil))
	tg.attach(f)
	out, code := f.once()
	if code != 0 || !strings.Contains(out, "exiting after single cycle") || strings.Contains(out, pcBrokenOnPurpose) || len(tg.matching("Python")) != 0 || len(f.childRuns()) != 0 {
		t.Errorf("exit %d, children %v, owner messages %q\n%s", code, f.childRuns(), tg.matching(""), out)
	}
}

func pcWithoutInterpreter(t *testing.T, root string) {
	t.Helper()
	if err := os.Remove(filepath.Join(root, ".venv")); err != nil {
		t.Fatal(err)
	}
}

func pcGoRoutes(t *testing.T, liveClose map[string]any) (*bnDaemonFixture, *pcTelegram, *hlOrdersVenue, *Config) {
	t.Helper()
	f, yahoo := rhYahooDaemon(t)
	tg, v, socket := newPCTelegram(t), newHLOrdersVenue(t, true), newMRPSocket(t)
	yahoo.scene("live", rhYahooScene{fixture: rhYahooBuyRows})
	f.v.optionMarkets(time.Now())
	f.root = pcStage(t)
	pcWithoutInterpreter(t, f.root)
	mark := mrpMark()
	v.stop(4401, "BTC", "A", "0.5", "50")
	v.set(func() {
		v.mids["BTC"], v.position = strconv.FormatFloat(mark, 'f', 4, 64), hlReadsPosition("BTC", "0.5")
		v.fault = func(r hlReadsRequest, _ int, w http.ResponseWriter) bool {
			switch r.Type {
			case "userRole":
				_ = json.NewEncoder(w).Encode(map[string]any{"role": "agent", "data": map[string]any{"user": hlReadsAccount}})
			case "extraAgents":
				_ = json.NewEncoder(w).Encode([]any{map[string]any{"name": "fixture", "address": v.signer, "validUntil": time.Now().Add(100 * 24 * time.Hour).UnixMilli()}})
			case "candleSnapshot":
				rows, last := []any{}, time.Now().UnixMilli()/mrpIntervalMs*mrpIntervalMs
				for open := last - 200*mrpIntervalMs; open <= last; open += mrpIntervalMs {
					rows = append(rows, mrpCandle("BTC", open))
				}
				_ = json.NewEncoder(w).Encode(rows)
			case "fundingHistory":
				_, _ = w.Write([]byte("[]"))
			default:
				return false
			}
			return true
		}
	})
	takeProfit := map[string]any{"name": "tiered_tp_pct", "params": map[string]any{"tp_tiers": []any{map[string]any{"profit_pct": 0.03, "close_fraction": 1.0}}}}
	live := pcHyperliquid("hl-live", "live", map[string]any{"args": []any{"hold", "BTC", "1m", "--mode=live"}, "capital": 10000, "trailing_stop_pct": 3})
	maps.Copy(live, liveClose)
	f.writeChecks("go", nil, live, pcHyperliquid("hl-paper", "paper", map[string]any{"args": []any{"hold", "BTC", "1m", "--mode=paper"}, "stop_loss_atr_mult": 2, "close_strategy": takeProfit}),
		bnStrategy("bn-buy", "sma_crossover", "A/USDT", nil), rhYahooEntry("rh-buy", "sma_crossover", "BTC", "1h", nil), ibStrategy("ib-btc", "wheel", "BTC", nil))
	f.editConfig(func(doc map[string]any) {
		doc["market_feed"], doc["hyperliquid_client"] = "websocket", map[string]any{"reads": "go", "orders": "go"}
		doc["support_jobs"] = map[string]any{"di_momentum": "go", "model_calls": "go"}
	})
	f.env = append(f.env, "HYPERLIQUID_ACCOUNT_ADDRESS="+hlReadsAccount, "HYPERLIQUID_SECRET_KEY="+hlOrdersTestKey, "HYPERLIQUID_TESTNET=",
		manualRegimeTestHLInfoEnv+"="+v.srv.URL, manualRegimeTestHLWSEnv+"="+socket.url())
	tg.attach(f)
	cfg, err := LoadConfig(f.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	env := openEntryTestEnv(t, cfg)
	opened := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	for id, cost := range map[string]float64{"hl-live": mark * 0.96, "hl-paper": mark * 0.9} {
		env.strat(id).Positions["BTC"] = &Position{Symbol: "BTC", TradePositionID: "seed-" + id, Quantity: 0.5, InitialQuantity: 0.5, AvgCost: cost, EntryATR: 1, Side: "long", Multiplier: 1, Leverage: 1,
			OwnerStrategyID: id, OpenedAt: opened, RiskAnchorPrice: cost, ATRMethodAtOpen: ATRMethodSimple}
	}
	p := env.strat("hl-live").Positions["BTC"]
	p.StopLossOID, p.StopLossTriggerPx, p.StopLossHighWaterPx = 4401, 50, mark*0.96
	env.saveAll()
	env.store.Close()
	return f, tg, v, cfg
}

func pcGoRoutesResult(t *testing.T, f *bnDaemonFixture, v *hlOrdersVenue, cfg *Config, out string) {
	t.Helper()
	blob, err := os.ReadFile(f.launches)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if len(blob) != 0 || strings.Contains(out, "[python-contracts] CRITICAL") || !strings.Contains(out, "[python-contracts] required=0 ") || !strings.Contains(out, "paper go=4 python=0") || !strings.Contains(out, "live go=1 python=0") {
		t.Errorf("a route did not stay in Go, Python started as %q\n%s", blob, out)
	}
	if v.count("", "python") != 0 || v.count("", "Go-http-client") == 0 || len(v.sentTypes()) == 0 {
		t.Errorf("the venue got %v", v.sentTypes())
	}
	q := f.quantities(cfg)
	if q["hl-paper"] != 0 || q["bn-buy"] <= 0 || q["rh-buy"] <= 0 {
		t.Errorf("the saved books hold %v\n%s", q, out)
	}
	f.optionBook(cfg, "ib-btc", func(s *StrategyState, trades []esTrade) {
		if len(s.OptionPositions) == 0 || len(trades) == 0 {
			t.Errorf("the option book holds %v\n%s", ocBookSnapshot(s), out)
		}
	})
}

func pcCaseGoOnlyRuns(t *testing.T) {
	t.Setenv("HYPERLIQUID_SECRET_KEY", hlOrdersTestKey)
	absent := pythonInterpreterPath + " is not installed; these optional tools are disabled and trading continues: "
	t.Run("once", func(t *testing.T) {
		t.Parallel()
		f, tg, v, cfg := pcGoRoutes(t, map[string]any{"close_strategy": map[string]any{"name": "tiered_tp_pct", "params": map[string]any{"tp_tiers": []any{map[string]any{"profit_pct": 0.03, "close_fraction": 1.0}}}}})
		out, code := f.once()
		if code != 0 || strings.Count(out, "[python-contracts] WARN: "+absent) != 1 || len(tg.matching(absent)) != 0 {
			t.Errorf("exit %d, owner messages %q\n%s", code, tg.matching(""), out)
		}
		pcGoRoutesResult(t, f, v, cfg, out)
		if q := f.quantities(cfg); q["hl-live"] != 0 || v.size("BTC") != 0 {
			t.Errorf("the live close left %v in the book and %v at the venue\n%s", q["hl-live"], v.size("BTC"), out)
		}
	})
	t.Run("daemon", func(t *testing.T) {
		t.Parallel()
		f, tg, v, cfg := pcGoRoutes(t, nil)
		d := f.start()
		d.waitLog("the disabled tools", 90*time.Second, func(out string) bool { return strings.Contains(out, "[python-contracts] WARN: "+absent) })
		shim := filepath.Join(f.root, pythonInterpreterPath)
		if err := os.MkdirAll(filepath.Dir(shim), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(shim, []byte(fmt.Sprintf("#!/bin/sh\necho \"shim $*\" >>%q\nexit 1\n", f.launches)), 0o755); err != nil {
			t.Fatal(err)
		}
		d.waitCycles(3)
		status := pcPythonStatus(t, d.port)
		for name, tool := range status.Tools {
			if tool.State != "interpreter_absent" || tool.Reason != pythonToolReasonAbsent {
				t.Errorf("%s is %+v", name, tool)
			}
		}
		if status.Interpreter != "absent" || len(status.Required) != 0 || len(status.Tools) < 8 {
			t.Errorf("the status shows %+v", status)
		}
		code, _, raw := bnRequestDaemon(t, d.port, http.MethodPost, "/api/strategies/hl-paper/simulate", `{"limit":100}`)
		if code != http.StatusServiceUnavailable || !strings.Contains(string(raw), "strategy preview is unavailable: "+pythonToolReasonAbsent) {
			t.Errorf("the preview gave %d %s", code, raw)
		}
		d.stop()
		pcGoRoutesResult(t, f, v, cfg, d.output())
		if sent := tg.matching(absent); len(sent) != 1 || !strings.Contains(sent[0], "preview") || !strings.Contains(sent[0], "tuning") {
			t.Errorf("owner messages %q", sent)
		}
		env := openEntryTestEnv(t, cfg)
		defer env.store.Close()
		if p := env.strat("hl-live").Positions["BTC"]; p == nil || p.StopLossTriggerPx <= 50 || p.StopLossOID == 4401 || !slices.Contains(v.restingStops(), p.StopLossOID) {
			t.Errorf("the book holds %+v, the venue rests %v\n%s", p, v.restingStops(), d.output())
		}
	})
}

func pcCaseMissedLiveStop(t *testing.T) {
	f, tg := newBNDaemonFixture(t), newPCTelegram(t)
	stopSent := make(chan struct{})
	v, cfg := f.liveStop(stopSent, nil, nil)
	tg.attach(f)
	f.editConfig(func(doc map[string]any) {
		doc["hyperliquid_client"] = map[string]any{"reads": hlReadsGo, "orders": hlReadsPython}
	})
	missed := hyperliquidCheckScript + " update_stop_loss"
	f.env = append(f.env, pythonContractOmitTestEnv+"="+missed)
	out, code := f.once()
	select {
	case <-stopSent:
	case <-time.After(time.Second):
		t.Errorf("no stop update reached the venue, sent %v", v.sentTypes())
	}
	stops := 0
	v.set(func() {
		for _, a := range v.sent {
			if o := a.order(); o != nil && o["r"] == true {
				stops++
			}
		}
	})
	if code != 0 || stops != 1 || strings.Count(out, "[python-contracts] CRITICAL: ") != 1 || !strings.Contains(out, "[python-contracts] CRITICAL: "+missed+" was started") || slices.Contains(pcRequired(out), "check_hyperliquid update_stop_loss") {
		t.Errorf("exit %d, %d stops sent\n%s", code, stops, out)
	}
	if sent := tg.matching("**Python contract missed**"); len(sent) != 1 || !strings.Contains(sent[0], missed) {
		t.Errorf("owner messages %q", sent)
	}
	env := openEntryTestEnv(t, cfg)
	defer env.store.Close()
	if p := env.strat("hl-live").Positions["ETH"]; p == nil || p.StopLossTriggerPx != 1940 || !slices.Contains(v.restingStops(), p.StopLossOID) {
		t.Errorf("the book holds %+v, the venue rests %v", p, v.restingStops())
	}
}
