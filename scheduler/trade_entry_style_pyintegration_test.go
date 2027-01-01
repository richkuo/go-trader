//go:build pyintegration

package main

import (
	"database/sql"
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

	"trading-scheduler/optionengine"
	"trading-scheduler/strategyengine"
)

const catalogRegistryDriver = `
import json, sys
sys.path.insert(0, sys.argv[1] + "/backtest")
from registry_loader import load_registry
print(json.dumps({key: {name: {"description": entry.get("description", ""), "default_params": dict(entry.get("default_params") or {})}
                        for name, entry in load_registry(key).STRATEGY_REGISTRY.items()} for key in ("spot", "futures")}))
`

const catalogRefusedPython = `case "$*" in
  *--probe-only*|*--research-support*|*--improvement-allowlist*) ;;
  *strategy_catalog.py*|*options/strategies.py*|*strategy_tuner_schema.py*) echo "$*" >>'%s'; exit 97 ;;
esac
exec '%s' "$@"
`

const catalogRefuseAllPython = `echo "$*" >>'%s'; exit 97 # %s
`

func catalogStageRoot(t *testing.T, root, guard string) (string, string) {
	t.Helper()
	stage, _ := dcIsoStageRoot(t, root)
	refused := filepath.Join(t.TempDir(), "refused.log")
	shim := "#!/bin/sh\n" + fmt.Sprintf(guard, refused, filepath.Join(root, ".venv", "bin", "python3"))
	if err := os.WriteFile(filepath.Join(stage, ".venv", "bin", "python3"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	return stage, refused
}

func TestCloseProfileCatalogSharesEntryStyles(t *testing.T) {
	root := pyRepoRoot(t)
	t.Run("RegistriesMatchEveryReader", func(t *testing.T) {
		t.Parallel()
		catalogReadersMatchRegistries(t, root)
	})
	t.Run("SetupAndInspectionStartNoPython", func(t *testing.T) {
		t.Parallel()
		catalogSetupStartsNoPython(t, root)
	})
	t.Run("FirstOpeningRowsCarryTheCurrentStyle", func(t *testing.T) {
		t.Parallel()
		catalogStylesReachOpeningRows(t, root)
	})
	entryReviewDaemonCases(t)
}

func catalogReadersMatchRegistries(t *testing.T, root string) {
	python := func(args ...string) []byte {
		t.Helper()
		cmd := exec.Command(filepath.Join(root, ".venv", "bin", "python3"), args...)
		cmd.Dir = root
		var stderr strings.Builder
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%v: %v: %s", args, err, stderr.String())
		}
		return out
	}
	registry, err := decodeStrategyCatalog(python("shared_tools/strategy_catalog.py", "--list-json"))
	if err != nil {
		t.Fatal(err)
	}
	cat, err := fetchOpenStrategyCatalog()
	if err != nil {
		t.Fatalf("embedded open catalog: %v", err)
	}
	futures, err := fetchFuturesOpenStyles()
	if err != nil {
		t.Fatal(err)
	}
	styles := &entryStyleRegistry{fetch: fetchOpenStrategyCatalog}
	if !styles.commit(styles.prepare()) {
		t.Fatal("the first style generation was refused")
	}
	opens, spot := catalogEntriesOfKind(registry, strategyengine.KindOpen), 0
	if len(opens) == 0 || len(opens) != len(cat.entries) {
		t.Fatalf("the registry has %d open entries, the binary %d", len(opens), len(cat.entries))
	}
	for _, e := range opens {
		want := openCatalogEntry{Style: e.Style, Spot: e.registeredFor("spot"), Futures: e.registeredFor("futures")}
		if got := cat.entries[e.ID]; got != want || !openStrategyStyles[e.Style] {
			t.Fatalf("open entry %s = %+v, registry %+v", e.ID, got, want)
		}
		if style, ok := futures[e.ID]; ok != want.Futures || ok && style != e.Style {
			t.Fatalf("close-profile view of %s = %q %v, registry %+v", e.ID, style, ok, want)
		}
		if want.Spot {
			spot++
			sc := StrategyConfig{ID: "spot-" + e.ID, Type: "spot", Args: []string{e.ID, "BTC/USDT", "1h", "--mode=paper"}}
			if got := styles.styleFor(sc); got != e.Style {
				t.Fatalf("snapshot style for %s = %q, want %q", e.ID, got, e.Style)
			}
		}
	}
	if spot == 0 || len(futures) == 0 {
		t.Fatalf("catalog carried %d spot and %d futures entries", spot, len(futures))
	}

	closes, err := fetchCloseRegistryCatalog()
	if err != nil {
		t.Fatal(err)
	}
	wantCloses := catalogCloseEntries(registry)
	if len(wantCloses) == 0 || !reflect.DeepEqual(closes, wantCloses) {
		t.Fatalf("close list = %+v, registry %+v", closes, wantCloses)
	}
	if got, want := formatClosingStrategiesResponse(&Config{}, closes), formatClosingStrategiesResponse(&Config{}, wantCloses); !reflect.DeepEqual(got, want) {
		t.Fatalf("Discord pages = %q, registry %q", got, want)
	}

	var wantOptions []optionengine.SetupStrategy
	if err := json.Unmarshal(python("shared_strategies/options/strategies.py", "--list-json"), &wantOptions); err != nil {
		t.Fatal(err)
	}
	if got, err := optionengine.SetupStrategies(); err != nil || !reflect.DeepEqual(got, wantOptions) {
		t.Fatalf("options setup list = %+v (%v), registry %+v", got, err, wantOptions)
	}

	var tuner map[string]map[string]struct {
		Description   string                 `json:"description"`
		DefaultParams map[string]interface{} `json:"default_params"`
	}
	if err := json.Unmarshal(python("-c", catalogRegistryDriver, root), &tuner); err != nil {
		t.Fatal(err)
	}
	for typ, platform := range map[string]string{"spot": "spot", "perps": "futures", "futures": "futures", "manual": "futures"} {
		if len(tuner[platform]) == 0 {
			t.Fatalf("no %s registry entries", platform)
		}
		for _, e := range opens {
			defaults, description, err := fetchStrategyDefaultParams(StrategyConfig{Type: typ, Args: []string{e.ID, "BTC", "1h"}})
			want, registered := tuner[platform][e.ID]
			if !registered {
				if err == nil || err.Error() != fmt.Sprintf("unknown strategy '%s' in %s registry", e.ID, platform) {
					t.Fatalf("%s %s: error %v, want an unknown strategy", typ, e.ID, err)
				}
				continue
			}
			if err != nil || description != want.Description || !reflect.DeepEqual(defaults, want.DefaultParams) {
				t.Fatalf("%s %s = %v %q (%v), registry %+v", typ, e.ID, defaults, description, err, want)
			}
		}
	}
}

func catalogSetupStartsNoPython(t *testing.T, root string) {
	stage, refused := catalogStageRoot(t, root, catalogRefuseAllPython)
	dir := t.TempDir()
	run := func(stdin string, args ...string) string {
		t.Helper()
		cmd := exec.Command(pyintegrationBinary(t), args...)
		cmd.Dir, cmd.Stdin = stage, strings.NewReader(stdin)
		cmd.Env = append(os.Environ(), "HOME="+dir, "DISCORD_BOT_TOKEN=", "TELEGRAM_BOT_TOKEN=")
		var stderr strings.Builder
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%v: %v: %s", args, err, stderr.String())
		}
		return string(out)
	}

	var inspected []struct {
		ID           string `json:"id"`
		CloseProfile struct {
			Profile string `json:"profile"`
			Style   string `json:"style"`
			Fields  map[string]struct {
				Source string `json:"source"`
			} `json:"fields"`
		} `json:"close_profile"`
	}
	path := writeCloseProfileTestConfig(t, dir, "profiles.json", closeProfileTestConfig(closeProfileTestProfiles(), nil))
	if err := json.Unmarshal([]byte(run("", "inspect", "--config", path, "--all", "--json")), &inspected); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, sc := range inspected {
		got[sc.ID] = sc.CloseProfile.Profile + "/" + sc.CloseProfile.Style + "/" + sc.CloseProfile.Fields[closeProfileFieldTPTiers].Source
	}
	want := map[string]string{"hl-trend-1h": "trend-1h/trend/close_profile", "hl-trend-30m": "trend-any/trend/close_profile", "hl-mr-15m": "mr-short/mean_reversion/close_profile",
		"hl-legacy-4h": "legacy-trend/trend/close_profile", "hl-ratchet-1h": "ratchet-mr/mean_reversion/close_profile"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("inspected profiles = %v, want %v", got, want)
	}

	jsonOut, askedOut := filepath.Join(dir, "json.json"), filepath.Join(dir, "asked.json")
	run("", "init", "--output", jsonOut, "--json", `{"assets":["BTC"],"enablePerps":true,"perpsCapital":500,"perpsDrawdown":10}`)
	asked := run("\n1,2\n1,2,3,4\n"+strings.Repeat("\n", 5)+"all\n"+strings.Repeat("\n", 60), "init", "--output", askedOut)
	for _, file := range []string{jsonOut, askedOut} {
		if blob, err := os.ReadFile(file); err != nil || !json.Valid(blob) {
			t.Fatalf("setup file %s: %v", file, err)
		}
	}
	options, err := optionengine.SetupStrategies()
	if err != nil {
		t.Fatal(err)
	}
	for i, s := range options {
		if !strings.Contains(asked, fmt.Sprintf("  %d) %s\n", i+1, s.ID)) {
			t.Fatalf("setup does not offer option %d %s:\n%s", i+1, s.ID, asked)
		}
	}
	for _, choice := range []string{") pairs_spread\n", ") order_book_imbalance [no_edge, research-only, live refused]\n"} {
		if !strings.Contains(asked, choice) {
			t.Fatalf("setup does not offer %q:\n%s", choice, asked)
		}
	}
	if lines := dcIsoShimLines(t, refused); len(lines) != 0 {
		t.Fatalf("setup and inspection started Python: %v", lines)
	}
}

func catalogStylesReachOpeningRows(t *testing.T, root string) {
	f := newBNDaemonFixture(t)
	stage, refused := catalogStageRoot(t, root, catalogRefusedPython)
	f.root = stage
	f.buyMarket("A")
	f.v.market("C", "USDT", "TRADING", `"100"`)
	f.env = append(f.env, manualRegimeTestHLInfoEnv+"="+newMRPVenue(t, 200).server.URL, manualRegimeTestHLWSEnv+"="+newMRPSocket(t).url(), "HYPERLIQUID_TESTNET=")
	perps := map[string]any{"id": "hl-held", "type": "perps", "platform": "hyperliquid", "script": hyperliquidCheckScript, "args": []any{"hold", "BTC", "1m", "--mode=paper"},
		"capital": 1000, "leverage": 2, "max_drawdown_pct": 90, "close_strategy": map[string]any{"name": "tiered_tp_atr", "params": map[string]any{"use_defaults": true}}}
	f.writeChecks("go", nil, bnStrategy("bn-first", "sma_crossover", "A/USDT", nil), bnStrategy("bn-late", "hold", "A/USDT", map[string]any{"paused": true}),
		bnStrategy("bn-kept", "sma_crossover", "C/USDT", nil), perps)
	strategy := func(doc map[string]any, id string) map[string]any {
		for _, raw := range doc["strategies"].([]any) {
			if sc := raw.(map[string]any); sc["id"] == id {
				return sc
			}
		}
		t.Fatalf("no strategy %s", id)
		return nil
	}
	rows := func() map[string]string {
		t.Helper()
		db, err := sql.Open("sqlite", "file:"+filepath.Join(f.dir, "state.db")+"?mode=ro&_pragma=busy_timeout(5000)")
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		found, err := db.Query(`SELECT strategy_id, open_strategy, entry_style FROM trades WHERE is_close = 0 ORDER BY rowid`)
		if err != nil {
			t.Fatal(err)
		}
		defer found.Close()
		out := map[string]string{}
		for found.Next() {
			var id, open, style string
			if err := found.Scan(&id, &open, &style); err != nil {
				t.Fatal(err)
			}
			if out[id] == "" {
				out[id] = open + "/" + style
			}
		}
		if err := found.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	d := f.start()
	waitRows := func(what string, want map[string]string) {
		t.Helper()
		for deadline := time.Now().Add(120 * time.Second); ; time.Sleep(200 * time.Millisecond) {
			got := rows()
			if reflect.DeepEqual(got, want) {
				return
			}
			if len(got) >= len(want) || time.Now().After(deadline) {
				t.Fatalf("%s: opening rows %v, want %v\n%s", what, got, want, d.output())
			}
		}
	}
	reload := func(line string) {
		t.Helper()
		seen := strings.Count(d.output(), line)
		if err := d.cmd.Process.Signal(syscall.SIGHUP); err != nil {
			t.Fatal(err)
		}
		d.waitLog(line, 90*time.Second, func(out string) bool { return strings.Count(out, line) > seen })
	}
	d.waitLog("the first cycle", 180*time.Second, func(out string) bool { return strings.Contains(out, "=== Cycle 1") })
	want := map[string]string{"bn-first": "sma_crossover/trend"}
	waitRows("after the start", want)

	f.editConfig(func(doc map[string]any) {
		late := strategy(doc, "bn-late")
		delete(late, "paused")
		late["open_strategy"] = map[string]any{"name": "rsi"}
		doc["user_defaults"] = map[string]any{"close_profiles": []any{map[string]any{"name": "held", "close_name": "tiered_tp_atr", "match": map[string]any{"styles": []any{"other"}},
			"tp_tiers": []any{map[string]any{"atr_multiple": 2, "close_fraction": 0.5}, map[string]any{"atr_multiple": 4, "close_fraction": 1}}}}}
	})
	reload("[reload] Config reload applied (")
	want["bn-late"] = "rsi/mean_reversion"
	waitRows("after the accepted reload", want)
	if out := d.output(); !strings.Contains(out, `[INFO] hl-held: close profile "held" (open=hold style=other timeframe=1m) supplied tp_tiers`) {
		t.Fatalf("the accepted reload did not resolve the profile:\n%s", out)
	}

	f.editConfig(func(doc map[string]any) {
		strategy(doc, "bn-kept")["open_strategy"] = map[string]any{"name": "rsi"}
		doc["strategies"] = append(doc["strategies"].([]any), bnStrategy("bn-added", "hold", "C/USDT", nil))
	})
	reload("[reload] ERROR: reload rejected; keeping previous config:")
	f.buyMarket("C")
	want["bn-kept"] = "sma_crossover/trend"
	waitRows("after the rejected reload", want)

	get := func(path string, into any) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d%s", d.port, path), nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer fixture-status-token")
		resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s: %d %v %s", path, resp.StatusCode, err, body)
		}
		if err := json.Unmarshal(body, into); err != nil {
			t.Fatalf("GET %s: %v %s", path, err, body)
		}
	}
	registered, err := fetchCloseRegistryCatalog()
	if err != nil {
		t.Fatal(err)
	}
	wantCloses := make([]uiCloseEvaluator, len(registered))
	for i, e := range registered {
		wantCloses[i] = uiCloseEvaluator{Name: e.Name, Description: e.Description, Platforms: e.Platforms, DefaultParams: e.DefaultParams}
	}
	for range 2 {
		var closes struct {
			Evaluators []uiCloseEvaluator `json:"evaluators"`
		}
		get("/api/closing-strategies", &closes)
		if !reflect.DeepEqual(closes.Evaluators, wantCloses) {
			t.Fatalf("dashboard close list = %+v, want %+v", closes.Evaluators, wantCloses)
		}
		for _, id := range []string{"bn-late", "hl-held"} {
			var view UIStrategyConfigResponse
			get("/api/strategies/"+id+"/config", &view)
			sc := StrategyConfig{Type: "spot", Args: []string{"rsi"}}
			if id == "hl-held" {
				sc = StrategyConfig{Type: "perps", Args: []string{"hold"}}
			}
			defaults, _, err := fetchStrategyDefaultParams(sc)
			if err != nil || view.OpenStrategy.Name != sc.Args[0] || !reflect.DeepEqual(view.DefaultParams, defaults) {
				t.Fatalf("%s settings = %+v, want %v (%v)", id, view, defaults, err)
			}
		}
	}
	d.stop()
	if got := rows(); !reflect.DeepEqual(got, want) {
		t.Fatalf("opening rows after the stop = %v, want %v", got, want)
	}
	if lines := dcIsoShimLines(t, refused); len(lines) != 0 {
		t.Fatalf("the scheduler started migrated Python reads: %v", lines)
	}
}
