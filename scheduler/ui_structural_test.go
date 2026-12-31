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
	"sync/atomic"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
)

func newTestGetRequest(url string) *http.Request {
	return httptest.NewRequest(http.MethodGet, url, nil)
}

func newTestRecorder() *httptest.ResponseRecorder {
	return httptest.NewRecorder()
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return b
}

func waitForRestarts(t *testing.T, restarts *atomic.Int32, want int32) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if restarts.Load() >= want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("restarts = %d, want %d", restarts.Load(), want)
}

func newStructuralTestServer(t *testing.T) (*StatusServer, string, *atomic.Int32) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(minimalConfigJSON), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	strategies := []StrategyConfig{
		{ID: "sma-btc", Type: "spot", Platform: "binanceus", Args: []string{"sma_crossover", "BTC/USDT", "1h"}},
		{ID: "hl-momentum-eth", Type: "perps", Platform: "hyperliquid", Args: []string{"momentum", "ETH", "1h", "--mode=paper"}},
	}
	ss := NewStatusServer(NewAppState(), &sync.RWMutex{}, "", strategies, nil)
	ss.SetConfigContext(path, &Config{IntervalSeconds: 300})
	restarts := &atomic.Int32{}
	ss.restartFn = func() error {
		restarts.Add(1)
		return nil
	}
	return ss, path, restarts
}

func pauseRoster(t *testing.T, ss *StatusServer) {
	t.Helper()
	ss.strategiesMu.Lock()
	for i := range ss.strategies {
		ss.strategies[i].Paused = true
	}
	roster := append([]StrategyConfig(nil), ss.strategies...)
	ss.strategiesMu.Unlock()
	ss.stateDB = openEntryTestEnv(t, newEntryTestConfig(t, roster...)).store
}

func structuralConfirm(t *testing.T, ss *StatusServer, action, strategyID, params string) uiConfirmResponse {
	t.Helper()
	body := fmt.Sprintf(`{"action":%q,"strategy_id":%q,"params":%s}`, action, strategyID, params)
	w := mutationPost(ss, ss.handleAPIConfirm, "/api/confirm", body, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("confirm %s status = %d, body %s", action, w.Code, w.Body.String())
	}
	var resp uiConfirmResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("parse confirm response: %v", err)
	}
	return resp
}

func configStrategyIDs(t *testing.T, path string) []string {
	t.Helper()
	root := readConfigRoot(t, path)
	list, err := configStrategies(root)
	if err != nil {
		t.Fatalf("configStrategies: %v", err)
	}
	ids := make([]string, 0, len(list))
	for _, raw := range list {
		ids = append(ids, strategyRawID(raw))
	}
	return ids
}

func TestUIStructuralRequestGuards(t *testing.T) {
	t.Run("UIStructuralEndpointsRejectCrossOriginAndNonPOST", func(t *testing.T) {
		ss, _, _ := newStructuralTestServer(t)
		endpoints := map[string]func(http.ResponseWriter, *http.Request){
			"/api/config/add-strategy": ss.handleAPIAddStrategy,
			"/api/strategies/hl-momentum-eth/remove-strategy": func(w http.ResponseWriter, r *http.Request) {
				ss.handleAPIStrategyStructural(w, r, "hl-momentum-eth", "remove-strategy")
			},
			"/api/strategies/hl-momentum-eth/paper-to-live": func(w http.ResponseWriter, r *http.Request) {
				ss.handleAPIStrategyStructural(w, r, "hl-momentum-eth", "paper-to-live")
			},
			"/api/strategies/hl-momentum-eth/apply-regime-gate": func(w http.ResponseWriter, r *http.Request) {
				ss.handleAPIStrategyStructural(w, r, "hl-momentum-eth", "apply-regime-gate")
			},
		}
		for url, h := range endpoints {
			w := mutationPost(ss, h, url, `{"nonce":"x","params":{}}`, map[string]string{"Origin": "http://evil.example"})
			if w.Code != http.StatusForbidden {
				t.Errorf("%s cross-origin status = %d, want 403", url, w.Code)
			}
			req := newTestGetRequest(url)
			rec := newTestRecorder()
			h(rec, req)
			if rec.Code != http.StatusMethodNotAllowed {
				t.Errorf("%s GET status = %d, want 405", url, rec.Code)
			}
			w = mutationPost(ss, h, url, `{"params":{}}`, nil)
			if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "nonce is required") {
				t.Errorf("%s no-nonce status = %d body %s, want 400 nonce-required", url, w.Code, w.Body.String())
			}
			w = mutationPost(ss, h, url, `{"nonce":"deadbeef","params":{}}`, nil)
			if w.Code != http.StatusForbidden {
				t.Errorf("%s bogus-nonce status = %d, want 403", url, w.Code)
			}
		}
	})
	t.Run("UIStructuralNonceBindingCoversParams", func(t *testing.T) {
		ss, path, _ := newStructuralTestServer(t)
		confirm := structuralConfirm(t, ss, "add-strategy", "", `{"name":"momentum","platform":"hyperliquid","asset":"SOL"}`)
		body := fmt.Sprintf(`{"nonce":%q,"params":{"name":"momentum","platform":"hyperliquid","asset":"DOGE"}}`, confirm.Nonce)
		w := mutationPost(ss, ss.handleAPIAddStrategy, "/api/config/add-strategy", body, nil)
		if w.Code != http.StatusForbidden {
			t.Fatalf("param-mismatch status = %d, want 403; body %s", w.Code, w.Body.String())
		}
		if got := configStrategyIDs(t, path); len(got) != 2 {
			t.Fatalf("mismatched execute must not mutate config; strategies = %v", got)
		}
	})
}

func TestUIAddStrategy(t *testing.T) {
	t.Run("UIAddStrategyEndToEnd", func(t *testing.T) {
		ss, path, restarts := newStructuralTestServer(t)
		params := `{"name":"momentum","platform":"hyperliquid","asset":"SOL"}`
		confirm := structuralConfirm(t, ss, "add-strategy", "", params)
		if confirm.ConfirmPhrase == "" || !strings.HasPrefix(confirm.ConfirmPhrase, "hl-") {
			t.Fatalf("confirm phrase should be the generated hl- id, got %q", confirm.ConfirmPhrase)
		}
		if !strings.Contains(confirm.Description, "PAPER mode") {
			t.Errorf("description should state paper mode: %s", confirm.Description)
		}
		if !strings.Contains(confirm.Description, "restart-required") {
			t.Errorf("description should state the restart requirement: %s", confirm.Description)
		}

		body := fmt.Sprintf(`{"nonce":%q,"params":%s}`, confirm.Nonce, params)
		w := mutationPost(ss, ss.handleAPIAddStrategy, "/api/config/add-strategy", body, nil)
		if w.Code != http.StatusOK {
			t.Fatalf("add-strategy status = %d, body %s", w.Code, w.Body.String())
		}
		ids := configStrategyIDs(t, path)
		if len(ids) != 3 || ids[2] != confirm.ConfirmPhrase {
			t.Fatalf("config strategies after add = %v, want 3rd = %s", ids, confirm.ConfirmPhrase)
		}
		if !strings.Contains(string(mustReadFile(t, path)), "--mode=paper") {
			t.Error("new strategy must be created in paper mode")
		}
		if restarts.Load() != 0 {
			t.Fatalf("restarts = %d, want 0 (restart not requested)", restarts.Load())
		}
		if _, err := LoadConfigForProbe(path); err != nil {
			t.Fatalf("config after add-strategy fails validation: %v", err)
		}

		w = mutationPost(ss, ss.handleAPIAddStrategy, "/api/config/add-strategy", body, nil)
		if w.Code != http.StatusForbidden {
			t.Fatalf("nonce replay status = %d, want 403", w.Code)
		}
		if got := configStrategyIDs(t, path); len(got) != 3 {
			t.Fatalf("replay must not mutate config; strategies = %v", got)
		}
	})
	t.Run("UIAddStrategyCreatesPaperMoneyFlowIndexReversal", func(t *testing.T) {
		ss, path, _ := newStructuralTestServer(t)
		params := `{"name":"money_flow_index_reversal","platform":"hyperliquid","asset":"BTC"}`
		confirm := structuralConfirm(t, ss, "add-strategy", "", params)
		if confirm.ConfirmPhrase != "hl-mfi-btc" {
			t.Fatalf("confirm phrase = %q, want hl-mfi-btc", confirm.ConfirmPhrase)
		}
		body := fmt.Sprintf(`{"nonce":%q,"params":%s}`, confirm.Nonce, params)
		w := mutationPost(ss, ss.handleAPIAddStrategy, "/api/config/add-strategy", body, nil)
		if w.Code != http.StatusOK {
			t.Fatalf("add-strategy status = %d, body %s", w.Code, w.Body.String())
		}
		list, err := configStrategies(readConfigRoot(t, path))
		if err != nil {
			t.Fatal(err)
		}
		var added map[string]interface{}
		for _, raw := range list {
			if strategyRawID(raw) == "hl-mfi-btc" {
				if err := json.Unmarshal(raw, &added); err != nil {
					t.Fatal(err)
				}
			}
		}
		if added == nil {
			t.Fatalf("hl-mfi-btc missing from config: %s", mustReadFile(t, path))
		}
		args := added["args"].([]interface{})
		if added["direction"] != DirectionBoth || args[0] != "money_flow_index_reversal" || args[len(args)-1] != "--mode=paper" {
			t.Fatalf("added entry = %v, want direction both and explicit paper", added)
		}
		if _, has := added["allow_no_edge"]; has {
			t.Fatal("status-page add must not write an acknowledgement")
		}
		if _, err := LoadConfigForProbe(path); err != nil {
			t.Fatalf("config after add-strategy fails validation: %v", err)
		}
	})
	t.Run("UIAddNoEdgeResearchStrategyIsBothSidedPaperWithoutAcknowledgement", func(t *testing.T) {
		ss, path, _ := newStructuralTestServer(t)
		params := `{"name":"ultimate_oscillator","platform":"hyperliquid","asset":"SOL"}`
		confirm := structuralConfirm(t, ss, "add-strategy", "", params)
		if confirm.ConfirmPhrase != "hl-uo-sol" {
			t.Fatalf("confirm phrase = %q, want hl-uo-sol", confirm.ConfirmPhrase)
		}
		body := fmt.Sprintf(`{"nonce":%q,"params":%s}`, confirm.Nonce, params)
		w := mutationPost(ss, ss.handleAPIAddStrategy, "/api/config/add-strategy", body, nil)
		if w.Code != http.StatusOK {
			t.Fatalf("add-strategy status = %d, body %s", w.Code, w.Body.String())
		}
		raw := rawStrategiesByID(t, path)["hl-uo-sol"]
		if raw == nil {
			t.Fatalf("hl-uo-sol missing from config: %v", configStrategyIDs(t, path))
		}
		args, _ := raw["args"].([]interface{})
		if len(args) != 4 || args[0] != "ultimate_oscillator" || args[3] != "--mode=paper" {
			t.Fatalf("args = %v, want ultimate_oscillator in explicit paper mode", raw["args"])
		}
		if raw["direction"] != DirectionBoth {
			t.Fatalf("direction = %v, want %s for a short-entry strategy", raw["direction"], DirectionBoth)
		}
		if _, has := raw["allow_no_edge"]; has {
			t.Fatal("status-page add must never grant a live acknowledgement")
		}
		cfg, err := LoadConfigForProbe(path)
		if err != nil {
			t.Fatalf("config after add-strategy fails validation: %v", err)
		}
		for _, sc := range cfg.Strategies {
			if sc.ID == "hl-uo-sol" && (portfolioScopeFor(sc) != ScopePaper || sc.AllowNoEdgeAcknowledged()) {
				t.Fatalf("hl-uo-sol must load as unacknowledged paper: scope=%s ack=%v", portfolioScopeFor(sc), sc.AllowNoEdgeAcknowledged())
			}
		}
	})
	t.Run("UIAddStrategyRestartParamFiresRestart", func(t *testing.T) {
		ss, _, restarts := newStructuralTestServer(t)
		params := `{"name":"momentum","platform":"hyperliquid","asset":"SOL","restart":true}`
		confirm := structuralConfirm(t, ss, "add-strategy", "", params)
		body := fmt.Sprintf(`{"nonce":%q,"params":%s}`, confirm.Nonce, params)
		w := mutationPost(ss, ss.handleAPIAddStrategy, "/api/config/add-strategy", body, nil)
		if w.Code != http.StatusOK {
			t.Fatalf("add-strategy status = %d, body %s", w.Code, w.Body.String())
		}
		waitForRestarts(t, restarts, 1)
	})
}

func TestUIRemoveStrategy(t *testing.T) {
	t.Run("UIRemoveStrategyEndToEnd", func(t *testing.T) {
		ss, path, restarts := newStructuralTestServer(t)
		pauseRoster(t, ss)
		confirm := structuralConfirm(t, ss, "remove-strategy", "sma-btc", `{}`)
		if confirm.ConfirmPhrase != "sma-btc" {
			t.Fatalf("confirm phrase = %q, want sma-btc", confirm.ConfirmPhrase)
		}
		h := func(w http.ResponseWriter, r *http.Request) {
			ss.handleAPIStrategyStructural(w, r, "sma-btc", "remove-strategy")
		}
		body := fmt.Sprintf(`{"nonce":%q,"params":{}}`, confirm.Nonce)
		w := mutationPost(ss, h, "/api/strategies/sma-btc/remove-strategy", body, nil)
		if w.Code != http.StatusOK {
			t.Fatalf("remove-strategy status = %d, body %s", w.Code, w.Body.String())
		}
		if ids := configStrategyIDs(t, path); len(ids) != 1 || ids[0] != "hl-momentum-eth" {
			t.Fatalf("strategies after remove = %v, want [hl-momentum-eth]", ids)
		}
		waitForRestarts(t, restarts, 1)
		if _, err := LoadConfigForProbe(path); err != nil {
			t.Fatalf("config after remove fails validation: %v", err)
		}

		ss.UpdateStrategies([]StrategyConfig{{ID: "hl-momentum-eth", Type: "perps", Platform: "hyperliquid", Args: []string{"momentum", "ETH", "1h", "--mode=paper"}}})
		cbody := `{"action":"remove-strategy","strategy_id":"hl-momentum-eth","params":{}}`
		w = mutationPost(ss, ss.handleAPIConfirm, "/api/confirm", cbody, nil)
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "only strategy") {
			t.Fatalf("only-strategy confirm status = %d body %s, want 400 refusal", w.Code, w.Body.String())
		}
		if ids := configStrategyIDs(t, path); len(ids) != 1 {
			t.Fatalf("refused confirm must not mutate config; strategies = %v", ids)
		}
	})
	t.Run("UIRemoveStrategyExecuteRefusesOnlyStrategyAfterConcurrentPrune", func(t *testing.T) {
		ss, path, _ := newStructuralTestServer(t)
		pauseRoster(t, ss)
		confirm := structuralConfirm(t, ss, "remove-strategy", "hl-momentum-eth", `{}`)
		if err := ss.mutateConfigRoot(func(root map[string]json.RawMessage) error {
			return removeStrategyFromRoot(root, "sma-btc")
		}); err != nil {
			t.Fatalf("concurrent prune: %v", err)
		}
		h := func(w http.ResponseWriter, r *http.Request) {
			ss.handleAPIStrategyStructural(w, r, "hl-momentum-eth", "remove-strategy")
		}
		body := fmt.Sprintf(`{"nonce":%q,"params":{}}`, confirm.Nonce)
		w := mutationPost(ss, h, "/api/strategies/hl-momentum-eth/remove-strategy", body, nil)
		if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "only strategy") {
			t.Fatalf("execute-after-prune status = %d body %s, want 409 only-strategy", w.Code, w.Body.String())
		}
		if ids := configStrategyIDs(t, path); len(ids) != 1 {
			t.Fatalf("refused execute must not mutate config; strategies = %v", ids)
		}
	})
}

func TestUIRemoveStrategyConfirmRefusesOnOpenPosition(t *testing.T) {
	ss, path, _ := newStructuralTestServer(t)
	ss.state.Strategies["sma-btc"] = &StrategyState{
		Positions: map[string]*Position{"BTC/USDT": {Quantity: 0.5, AvgCost: 50000}},
	}
	before := configStrategyIDs(t, path)
	w := mutationPost(ss, ss.handleAPIConfirm, "/api/confirm", `{"action":"remove-strategy","strategy_id":"sma-btc","params":{}}`, nil)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "BTC/USDT") || !strings.Contains(w.Body.String(), "paper-close") {
		t.Fatalf("confirm remove-strategy status = %d body %s, want 400 refusal naming BTC/USDT and paper-close", w.Code, w.Body.String())
	}
	if after := configStrategyIDs(t, path); !slices.Equal(after, before) {
		t.Fatalf("refused confirm must not mutate config; before %v after %v", before, after)
	}
}

func TestUIPaperToLive(t *testing.T) {
	t.Run("UIPaperToLiveEndToEnd", func(t *testing.T) {
		ss, path, _ := newStructuralTestServer(t)
		confirm := structuralConfirm(t, ss, "paper-to-live", "hl-momentum-eth", `{}`)
		if !strings.Contains(confirm.Description, "REAL ORDERS WITH REAL FUNDS") {
			t.Fatalf("confirm description must carry the live-funds warning: %s", confirm.Description)
		}
		h := func(w http.ResponseWriter, r *http.Request) {
			ss.handleAPIStrategyStructural(w, r, "hl-momentum-eth", "paper-to-live")
		}
		body := fmt.Sprintf(`{"nonce":%q,"params":{}}`, confirm.Nonce)
		w := mutationPost(ss, h, "/api/strategies/hl-momentum-eth/paper-to-live", body, nil)
		if w.Code != http.StatusOK {
			t.Fatalf("paper-to-live status = %d, body %s", w.Code, w.Body.String())
		}
		raw := string(mustReadFile(t, path))
		if strings.Contains(raw, "--mode=paper") || !strings.Contains(raw, "--mode=live") {
			t.Fatalf("args not flipped to live:\n%s", raw)
		}
		if _, err := LoadConfigForProbe(path); err != nil {
			t.Fatalf("config after paper-to-live fails validation: %v", err)
		}

		ss.UpdateStrategies([]StrategyConfig{
			{ID: "sma-btc", Type: "spot", Platform: "binanceus", Args: []string{"sma_crossover", "BTC/USDT", "1h"}},
			{ID: "hl-momentum-eth", Type: "perps", Platform: "hyperliquid", Args: []string{"momentum", "ETH", "1h", "--mode=live"}},
		})
		body = `{"action":"paper-to-live","strategy_id":"hl-momentum-eth","params":{}}`
		rec := mutationPost(ss, ss.handleAPIConfirm, "/api/confirm", body, nil)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "already live") {
			t.Fatalf("already-live confirm status = %d body %s, want 400 already-live", rec.Code, rec.Body.String())
		}
	})
	t.Run("PaperToLiveNamesTheEnginesThatWillRun", func(t *testing.T) {
		okx := map[string]interface{}{"id": "hl-momentum-eth", "type": "perps", "platform": "okx", "script": "shared_scripts/check_okx.py",
			"args": []string{"momentum", "ETH", "1h", "--mode=paper"}, "capital": 100, "max_drawdown_pct": 10, "leverage": 1, "direction": "long"}
		custom := paperResearchMomentum()
		custom["script"] = "shared_scripts/my_check.py"
		cases := []struct {
			name           string
			root, own      string
			client         string
			account, feed  string
			sc             map[string]interface{}
			checks, orders string
			also           string
			engine         string
		}{
			{name: "default", checks: "Go", orders: "Go", engine: strategyEngineGo},
			{name: "own python", own: "python", checks: `Python (its own strategy_engine value "python" is kept)`, orders: "Go", engine: strategyEnginePython},
			{name: "own go", own: "go", checks: "Go", orders: "Go", also: `The strategy_engine value "go" of the paper strategy is removed.`, engine: strategyEngineGo},
			{name: "root python", root: "python", checks: `Python (the root strategy_engine is "python")`, orders: "Go", engine: strategyEnginePython},
			{name: "root python and own go", root: "python", own: "go", checks: `Python (the root strategy_engine is "python")`, orders: "Go", also: `The strategy_engine value "go" of the paper strategy is removed.`, engine: strategyEnginePython},
			{name: "orders python", client: "python", checks: "Go", orders: `Python (hyperliquid_client selects "python")`, engine: strategyEngineGo},
			{name: "no account", account: "none", checks: "Go", orders: "Python (Go cannot run them: HYPERLIQUID_ACCOUNT_ADDRESS is not set)", engine: strategyEngineGo},
			{name: "no sealed candles", feed: "rest", checks: "Python (Go cannot run them: the check has no sealed candles", orders: "Go", engine: strategyEnginePython},
			{name: "custom script", sc: custom, checks: "Python (Go cannot run them: ", orders: "Python (Go cannot run them: script shared_scripts/my_check.py is not the built-in check)", engine: strategyEnginePython},
			{name: "no go engine", sc: okx, checks: "Python (this platform has no Go checks)", orders: "Python (this platform has no Go orders)", engine: strategyEnginePython},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv("HYPERLIQUID_ACCOUNT_ADDRESS", hlReadsAccount)
				if tc.account != "" {
					t.Setenv("HYPERLIQUID_ACCOUNT_ADDRESS", "")
				}
				sc := tc.sc
				if sc == nil {
					sc = paperResearchMomentum()
				}
				sc["allow_no_edge"] = true
				if tc.own != "" {
					sc["strategy_engine"] = tc.own
				}
				root := map[string]interface{}{"market_feed": "websocket"}
				if tc.feed != "" {
					root["market_feed"] = tc.feed
				}
				if tc.root != "" {
					root["strategy_engine"] = tc.root
				}
				if tc.client != "" {
					root["hyperliquid_client"] = map[string]interface{}{"orders": tc.client}
				}
				ss, path := paperResearchServer(t, root, sc)
				d, fake := newPaperResearchDiscord(ss, "no")
				opts := []*discordgo.ApplicationCommandInteractionDataOption{stringOpt("strategy", "hl-momentum-eth")}
				i, _ := discordInteraction("paper-to-live", opts...)
				d.handlePaperToLive(fake, i, opts)
				confirm := structuralConfirm(t, ss, "paper-to-live", "hl-momentum-eth", `{}`)
				done, err := ss.executePaperToLive("hl-momentum-eth")
				if err != nil {
					t.Fatal(err)
				}
				for where, text := range map[string]string{"discord": strings.Join(fake.dms, "\n"), "dashboard": confirm.Description, "result": done} {
					if !strings.Contains(text, "Signal checks: "+tc.checks) || !strings.Contains(text, "Orders: "+tc.orders) || !strings.Contains(text, tc.also) {
						t.Errorf("%s says %q, want checks %q and orders %q", where, text, tc.checks, tc.orders)
					}
				}
				cfg, err := LoadConfigForProbe(path)
				if err != nil {
					t.Fatal(err)
				}
				if got := strategyEngineByConfig(cfg.Strategies[0], cfg).Engine; got != tc.engine {
					t.Errorf("the scheduler runs the checks on %s, the test states %s", got, tc.engine)
				}
				t.Log(done)
			})
		}
	})
	t.Run("PaperToLiveReadsBothModeForms", func(t *testing.T) {
		cases := []struct {
			name string
			args []string
			want []string
		}{
			{"equals paper", []string{"breakout", "ETH", "1h", "--mode=paper"}, []string{"breakout", "ETH", "1h", "--mode=live"}},
			{"split paper", []string{"breakout", "ETH", "1h", "--mode", "paper"}, []string{"breakout", "ETH", "1h", "--mode=live"}},
			{"split live", []string{"breakout", "ETH", "1h", "--mode", "live"}, nil},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				ss, path, _ := newStructuralTestServer(t)
				argsJSON, err := json.Marshal(tc.args)
				if err != nil {
					t.Fatal(err)
				}
				cfg := strings.Replace(minimalConfigJSON, `["momentum", "ETH", "1h", "--mode=paper"]`, string(argsJSON), 1)
				if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
					t.Fatal(err)
				}
				ss.UpdateStrategies([]StrategyConfig{
					{ID: "sma-btc", Type: "spot", Platform: "binanceus", Args: []string{"sma_crossover", "BTC/USDT", "1h"}},
					{ID: "hl-momentum-eth", Type: "perps", Platform: "hyperliquid", Args: tc.args},
				})
				if tc.want == nil {
					body := `{"action":"paper-to-live","strategy_id":"hl-momentum-eth","params":{}}`
					rec := mutationPost(ss, ss.handleAPIConfirm, "/api/confirm", body, nil)
					if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "already live") {
						t.Fatalf("UI confirm status = %d body %s, want 400 already-live", rec.Code, rec.Body.String())
					}
					if _, err := ss.executePaperToLive("hl-momentum-eth"); err == nil || !strings.Contains(err.Error(), "already live") {
						t.Fatalf("Discord execute error = %v, want already-live", err)
					}
					if got := string(mustReadFile(t, path)); got != cfg {
						t.Fatalf("refused flip must not rewrite the config:\n%s", got)
					}
					return
				}
				confirm := structuralConfirm(t, ss, "paper-to-live", "hl-momentum-eth", `{}`)
				h := func(w http.ResponseWriter, r *http.Request) {
					ss.handleAPIStrategyStructural(w, r, "hl-momentum-eth", "paper-to-live")
				}
				w := mutationPost(ss, h, "/api/strategies/hl-momentum-eth/paper-to-live", fmt.Sprintf(`{"nonce":%q,"params":{}}`, confirm.Nonce), nil)
				if w.Code != http.StatusOK {
					t.Fatalf("paper-to-live status = %d, body %s", w.Code, w.Body.String())
				}
				list, err := configStrategies(readConfigRoot(t, path))
				if err != nil {
					t.Fatal(err)
				}
				var item struct {
					ID   string   `json:"id"`
					Args []string `json:"args"`
				}
				if err := json.Unmarshal(list[1], &item); err != nil {
					t.Fatal(err)
				}
				if item.ID != "hl-momentum-eth" || !slices.Equal(item.Args, tc.want) || !isLiveArgs(item.Args) {
					t.Fatalf("flipped %s args = %q, want %q", item.ID, item.Args, tc.want)
				}
			})
		}
	})
}

func TestUIPaperToLiveFlatChecks(t *testing.T) {
	ss, path, _ := newStructuralTestServer(t)
	openPos := &StrategyState{Positions: map[string]*Position{"ETH": {Quantity: 1, AvgCost: 2000}}}

	ss.state.Strategies["hl-momentum-eth"] = openPos
	body := `{"action":"paper-to-live","strategy_id":"hl-momentum-eth","params":{}}`
	w := mutationPost(ss, ss.handleAPIConfirm, "/api/confirm", body, nil)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "OPEN position") {
		t.Fatalf("confirm-while-open status = %d body %s, want 400 open-position", w.Code, w.Body.String())
	}

	delete(ss.state.Strategies, "hl-momentum-eth")
	confirm := structuralConfirm(t, ss, "paper-to-live", "hl-momentum-eth", `{}`)
	ss.state.Strategies["hl-momentum-eth"] = openPos
	h := func(w http.ResponseWriter, r *http.Request) {
		ss.handleAPIStrategyStructural(w, r, "hl-momentum-eth", "paper-to-live")
	}
	execBody := fmt.Sprintf(`{"nonce":%q,"params":{}}`, confirm.Nonce)
	w = mutationPost(ss, h, "/api/strategies/hl-momentum-eth/paper-to-live", execBody, nil)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "opened a position") {
		t.Fatalf("execute-while-open status = %d body %s, want 409 opened-a-position", w.Code, w.Body.String())
	}
	if raw := string(mustReadFile(t, path)); !strings.Contains(raw, "--mode=paper") || strings.Contains(raw, "--mode=live") {
		t.Fatalf("refused execute must not flip args:\n%s", raw)
	}
}

func TestUIStructuralConfirmRejectsModelessPaperToLiveAndIneligibleRegimeGate(t *testing.T) {
	ss, _, _ := newStructuralTestServer(t)
	body := `{"action":"paper-to-live","strategy_id":"sma-btc","params":{}}`
	w := mutationPost(ss, ss.handleAPIConfirm, "/api/confirm", body, nil)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "no --mode=paper") {
		t.Errorf("paper-to-live modeless confirm status = %d body %s, want 400 no-mode", w.Code, w.Body.String())
	}
	body = `{"action":"apply-regime-gate","strategy_id":"sma-btc","params":{}}`
	w = mutationPost(ss, ss.handleAPIConfirm, "/api/confirm", body, nil)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "not eligible") {
		t.Errorf("apply-regime-gate ineligible confirm status = %d body %s, want 400 not-eligible", w.Code, w.Body.String())
	}
}

func TestUIApplyRegimeGate(t *testing.T) {
	t.Run("UIApplyRegimeGateEndToEnd", func(t *testing.T) {
		ss, path, _ := newStructuralTestServer(t)
		confirm := structuralConfirm(t, ss, "apply-regime-gate", "hl-momentum-eth", `{}`)
		if !strings.Contains(confirm.Description, defaultRegimeGatePresetName) {
			t.Fatalf("confirm description should name the preset: %s", confirm.Description)
		}
		h := func(w http.ResponseWriter, r *http.Request) {
			ss.handleAPIStrategyStructural(w, r, "hl-momentum-eth", "apply-regime-gate")
		}
		body := fmt.Sprintf(`{"nonce":%q,"params":{}}`, confirm.Nonce)
		w := mutationPost(ss, h, "/api/strategies/hl-momentum-eth/apply-regime-gate", body, nil)
		if w.Code != http.StatusOK {
			t.Fatalf("apply-regime-gate status = %d, body %s", w.Code, w.Body.String())
		}
		cfg, err := LoadConfigForProbe(path)
		if err != nil {
			t.Fatalf("config after apply-regime-gate fails validation: %v", err)
		}
		var target *StrategyConfig
		for i := range cfg.Strategies {
			if cfg.Strategies[i].ID == "hl-momentum-eth" {
				target = &cfg.Strategies[i]
			}
		}
		if target == nil || target.RegimeGateWindow != "comp_p21" || len(target.AllowedRegimes) == 0 {
			t.Fatalf("gate wiring missing on target: %+v", target)
		}
		if cfg.Regime == nil || !cfg.Regime.Enabled {
			t.Fatal("regime detection should be enabled after apply")
		}
	})
	t.Run("UIApplyRegimeGateBlastRadiusGrowthRefused", func(t *testing.T) {
		ss, path, _ := newStructuralTestServer(t)
		confirm := structuralConfirm(t, ss, "apply-regime-gate", "hl-momentum-eth", `{}`)

		root := readConfigRoot(t, path)
		list, err := configStrategies(root)
		if err != nil {
			t.Fatalf("configStrategies: %v", err)
		}
		for i, raw := range list {
			if strategyRawID(raw) != "sma-btc" {
				continue
			}
			var item map[string]json.RawMessage
			if err := json.Unmarshal(raw, &item); err != nil {
				t.Fatalf("parse sma-btc: %v", err)
			}
			item["allowed_regimes"] = json.RawMessage(`["ranging"]`)
			nb, err := json.Marshal(item)
			if err != nil {
				t.Fatalf("marshal sma-btc: %v", err)
			}
			list[i] = nb
		}
		if err := setConfigStrategies(root, list); err != nil {
			t.Fatalf("setConfigStrategies: %v", err)
		}
		if err := writeValidatedConfigRoot(path, root); err != nil {
			t.Fatalf("write concurrent edit: %v", err)
		}

		h := func(w http.ResponseWriter, r *http.Request) {
			ss.handleAPIStrategyStructural(w, r, "hl-momentum-eth", "apply-regime-gate")
		}
		body := fmt.Sprintf(`{"nonce":%q,"params":{}}`, confirm.Nonce)
		w := mutationPost(ss, h, "/api/strategies/hl-momentum-eth/apply-regime-gate", body, nil)
		if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "blast radius") {
			t.Fatalf("blast-radius-growth status = %d body %s, want 409 refusal", w.Code, w.Body.String())
		}
		cfg, err := LoadConfigForProbe(path)
		if err != nil {
			t.Fatalf("config invalid after refusal: %v", err)
		}
		if cfg.Regime != nil && cfg.Regime.Enabled {
			t.Fatal("refused apply must not enable regime detection")
		}
	})
}

func TestUIApplyRegimeGateFlatChecks(t *testing.T) {
	ss, _, _ := newStructuralTestServer(t)
	openPos := &StrategyState{Positions: map[string]*Position{"ETH": {Quantity: 1, AvgCost: 2000}}}

	ss.state.Strategies["hl-momentum-eth"] = openPos
	body := `{"action":"apply-regime-gate","strategy_id":"hl-momentum-eth","params":{}}`
	w := mutationPost(ss, ss.handleAPIConfirm, "/api/confirm", body, nil)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "open position") {
		t.Fatalf("confirm-while-open status = %d body %s, want 400 open-position", w.Code, w.Body.String())
	}

	delete(ss.state.Strategies, "hl-momentum-eth")
	confirm := structuralConfirm(t, ss, "apply-regime-gate", "hl-momentum-eth", `{}`)
	ss.state.Strategies["hl-momentum-eth"] = openPos
	h := func(w http.ResponseWriter, r *http.Request) {
		ss.handleAPIStrategyStructural(w, r, "hl-momentum-eth", "apply-regime-gate")
	}
	execBody := fmt.Sprintf(`{"nonce":%q,"params":{}}`, confirm.Nonce)
	w = mutationPost(ss, h, "/api/strategies/hl-momentum-eth/apply-regime-gate", execBody, nil)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "opened a position") {
		t.Fatalf("execute-while-open status = %d body %s, want 409 opened-a-position", w.Code, w.Body.String())
	}
}

func TestUIConfigInterleavedWrites(t *testing.T) {
	t.Run("UIStructuralInterleavedWrites", func(t *testing.T) {
		ss, path, _ := newStructuralTestServer(t)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			for i := 0; i < 10; i++ {
				_ = ss.mutateConfigRoot(func(root map[string]json.RawMessage) error {
					_, _, err := applyTopLevelConfigSet(root, "default_stop_loss_atr_mult", "1.5")
					return err
				})
			}
		}()
		go func() {
			defer wg.Done()
			for i := 0; i < 10; i++ {
				_ = ss.mutateConfigRoot(func(root map[string]json.RawMessage) error {
					_, _, err := applyTopLevelConfigSet(root, "interval_seconds", "120")
					return err
				})
			}
		}()
		wg.Wait()
		cfg, err := LoadConfigForProbe(path)
		if err != nil {
			t.Fatalf("config invalid after interleaved writes: %v", err)
		}
		if cfg.IntervalSeconds != 120 {
			t.Fatalf("interval_seconds = %d, want 120", cfg.IntervalSeconds)
		}
		if cfg.DefaultStopLossATRMult == nil || *cfg.DefaultStopLossATRMult != 1.5 {
			t.Fatalf("default_stop_loss_atr_mult = %v, want 1.5", cfg.DefaultStopLossATRMult)
		}
	})
	t.Run("UIMutationsInterleavedWrites", func(t *testing.T) {
		ss, path, _ := newMutationTestServer(t)
		pause := func(w http.ResponseWriter, r *http.Request) { ss.handleAPIStrategyPause(w, r, "spot-btc") }

		var wg sync.WaitGroup
		const rounds = 20
		wg.Add(2)
		go func() {
			defer wg.Done()
			for i := 0; i < rounds; i++ {
				w := mutationPost(ss, pause, "/pause", `{"paused":true}`, nil)
				if w.Code != http.StatusOK {
					t.Errorf("pause round %d status = %d", i, w.Code)
					return
				}
			}
		}()
		go func() {
			defer wg.Done()
			for i := 0; i < rounds; i++ {
				ss.configWriteMu.Lock()
				data, err := os.ReadFile(path)
				if err == nil {
					var root map[string]json.RawMessage
					if err = json.Unmarshal(data, &root); err == nil {
						root["notify_ratchet_triggers"], _ = json.Marshal(i%2 == 0)
						err = writeValidatedConfigRoot(path, root)
					}
				}
				ss.configWriteMu.Unlock()
				if err != nil {
					t.Errorf("root write round %d: %v", i, err)
					return
				}
			}
		}()
		wg.Wait()

		strat := readConfigStrategy(t, path)
		if strat["paused"] != true {
			t.Fatalf("paused = %v, want true after interleaved writes", strat["paused"])
		}
		root := readConfigRoot(t, path)
		if v := string(root["notify_ratchet_triggers"]); v != "true" && v != "false" {
			t.Fatalf("root notify_ratchet_triggers = %q, want a bool to survive", v)
		}
	})
}
