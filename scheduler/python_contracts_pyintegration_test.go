//go:build pyintegration

package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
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
		t.Run("warned_start", pcCaseWarnedStart)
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
		{"absent_with_optional_tools_only", "absent", "", goOnly, ExitProbeFailure, []string{"required=0 ", "is not installed, but these Python checks need it", "simulate_strategy.py preview", "tune_live.py tuning"}},
		{"absent_with_a_required_check", "absent", "", python, ExitProbeFailure, []string{"is not installed, but these Python checks need it", "check_hyperliquid.py check", "saved state"}},
		{"absent_with_no_strategy", "absent", "", nil, 0, []string{"is not installed; this command cannot see", "\nprobe: OK (0 unique check scripts"}},
		{"dangling_link_with_a_required_check", "dangling", "", python, ExitProbeFailure, []string{"is present but is not a usable executable", "check_hyperliquid.py check"}},
		{"does_not_run_with_no_strategy", "failing", "", nil, ExitProbeFailure, []string{"is present but does not run"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newBNDaemonFixture(t)
			f.root = pcStage(t)
			f.env = append(f.env, pythonContractOmitTestEnv+"=")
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
		{"optional", pythonPreviewScript, "preview", nil},
		{"optional_once", pythonPreviewScript, "preview", []string{"--once"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f, tg, venue := newBNDaemonFixture(t), newPCTelegram(t), newHLReadsVenue(t)
			f.root = pcStage(t)
			pcReplace(t, f.root, c.script, "raise SystemExit('"+pcBrokenOnPurpose+"')\n")
			f.env = append(f.env, manualRegimeTestHLInfoEnv+"="+venue.srv.URL, pythonContractOmitTestEnv+"=")
			f.writeChecks("go", nil, pcHyperliquid("hl-a", "paper", map[string]any{"strategy_engine": "python"}))
			tg.attach(f)
			out, code := f.command(append([]string{"--config", f.cfgPath, "--status-port", fmt.Sprint(htfITFreePort(t))}, c.args...)...)
			if code != ExitProbeFailure || !strings.Contains(out, "compatibility probe failed: "+c.script+" "+c.operation+":") {
				t.Errorf("exit %d\n%s", code, out)
			}
			if sent := tg.matching("**Startup probe failed**"); len(sent) != 1 || !strings.Contains(sent[0], "refusing to start (exit 78") || !strings.Contains(sent[0], pcBrokenOnPurpose) {
				t.Errorf("owner messages %q", sent)
			}
			if c.script == pythonPreviewScript {
				return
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

func pcCaseWarnedStart(t *testing.T) {
	t.Parallel()
	const warning, title = "[python-contracts] WARN: an optional tool failed its check; trading continues: ", "**Optional Python tool check failed**"
	setup := func(t *testing.T, broken ...string) (*bnDaemonFixture, *pcTelegram) {
		f, tg := newBNDaemonFixture(t), newPCTelegram(t)
		f.root = pcStage(t)
		for _, script := range broken {
			pcReplace(t, f.root, script, "raise SystemExit('"+pcBrokenOnPurpose+"')\n")
		}
		f.env = append(f.env, pythonContractOmitTestEnv+"=", "HYPERLIQUID_ACCOUNT_ADDRESS=", manualRegimeTestHLInfoEnv+"="+newHLReadsVenue(t).srv.URL, manualRegimeTestHLWSEnv+"=ws://127.0.0.1:1")
		return f, tg
	}
	t.Run("once", func(t *testing.T) {
		t.Parallel()
		f, tg := setup(t, pythonDriftScript, improvementScript)
		f.writeChecks("go", nil, bnStrategy("bn-a", "hold", "A/USDT", nil))
		tg.attach(f)
		out, code := f.once()
		if code != 0 || !strings.Contains(out, "exiting after single cycle") || strings.Count(out, warning) != 2 {
			t.Errorf("exit %d\n%s", code, out)
		}
		sent := tg.matching(title)
		if len(sent) != 1 {
			t.Fatalf("owner messages %q", sent)
		}
		for _, key := range []string{pythonDriftScript + " drift:", improvementScript + " improvement_analysis:"} {
			if !strings.Contains(out, warning+key) || !strings.Contains(sent[0], key) {
				t.Errorf("%s is not reported in %q\n%s", key, sent[0], out)
			}
		}
	})
	t.Run("daemon_and_reload", func(t *testing.T) {
		t.Parallel()
		f, tg := setup(t, pythonDriftScript, diMomentumScript)
		f.writeChecks("go", nil, pcHyperliquid("hl-a", "paper", map[string]any{"strategy_engine": "python", "stop_loss_atr_mult": 1,
			"di_momentum_alert": map[string]any{"enabled": true, "profiles": []DIMomentumProfile{diMomProfile5m}}}))
		tg.attach(f)
		engine := func(name string) {
			f.editConfig(func(doc map[string]any) {
				doc["market_feed"], doc["support_jobs"] = "websocket", map[string]any{"di_momentum": name}
			})
		}
		engine(supportJobEngineGo)
		d := f.start()
		d.waitCycles(1)
		d.waitLog("the drift warning", 60*time.Second, func(out string) bool { return strings.Contains(out, warning+pythonDriftScript+" drift:") })
		if out := d.output(); strings.Count(out, warning) != 1 {
			t.Errorf("more than the drift tool is reported\n%s", out)
		}
		engine(supportJobEnginePython)
		if err := d.cmd.Process.Signal(syscall.SIGHUP); err != nil {
			t.Fatal(err)
		}
		d.waitLog("the accepted reload and its warning", 60*time.Second, func(out string) bool {
			return strings.Contains(out, "support_jobs.di_momentum: go (config) -> python (config)") && strings.Contains(out, warning+diMomentumScript+" momentum:")
		})
		d.waitFreshCycle()
		d.stop()
		if out, sent := d.output(), tg.matching(title); strings.Count(out, warning) != 2 || strings.Contains(out, "[reload] ERROR") || len(sent) != 2 || !strings.Contains(sent[1], diMomentumScript) {
			t.Errorf("owner messages %q\n%s", sent, out)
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
