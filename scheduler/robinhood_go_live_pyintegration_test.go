//go:build pyintegration

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

const rhGoRef = "11111111-1111-4111-8111-111111111111"

func (v *rhVenue) split(wantPython bool) (logins, reads []rhVenueHit) {
	for _, hit := range v.seen() {
		switch {
		case hit.Python != wantPython:
		case hit.URL == rhVenueTokenURL || hit.URL == rhTestSession:
			logins = append(logins, hit)
		default:
			reads = append(reads, hit)
		}
	}
	return logins, reads
}

func rhVenueLines(hits []rhVenueHit) string {
	var out []string
	for _, hit := range hits {
		out = append(out, hit.Method+" "+hit.URL)
	}
	return strings.Join(out, "\n")
}

func rhVenueTokens(hits []rhVenueHit) (out []rhVenueHit) {
	for _, hit := range hits {
		if hit.URL == rhVenueTokenURL {
			out = append(out, hit)
		}
	}
	return out
}

func rhPage(next any, rows ...any) rhRoute {
	if rows == nil {
		rows = []any{}
	}
	return rhRoute{"json": map[string]any{"next": next, "results": rows}}
}

func rhGoReadsMatchTheReference(t *testing.T) {
	root := robinhoodStdoutPyRoot(t)
	t.Chdir(root)
	robinhoodStdoutOfflineEnv(t, root, "login_ok")
	venue := newRHVenue(t)
	venue.reference(t)
	const profile = "https://api.robinhood.com/accounts/?default_to_all_accounts=true"
	good := rhRoutes{
		"GET " + rhTestSession:                {rhPage(nil)},
		"GET " + rhTestAccounts:               {rhAccountRoute(rhTestAccount)},
		"GET " + rhTestHoldings:               {rhPage(rhTestHoldings+"?cursor=2", rhHeld("BTC", "0.5"), map[string]any{"currency": map[string]any{"code": "eth"}, "quantity": "2", "cost_bases": []any{map[string]any{"direct_cost_basis": "3001"}}})},
		"GET " + rhTestHoldings + "?cursor=2": {rhPage(nil, rhHeld("LTC", "0"), rhHeld("DOGE", "12.5"))},
		"GET " + profile:                      {rhPage(nil, map[string]any{"crypto_buying_power": "12.34", "portfolio_cash": "99"})},
	}
	holdings := func(routes ...rhRoute) rhRoutes { return rhRoutes{"GET " + rhTestHoldings: routes} }
	for _, tc := range []struct {
		name  string
		fault rhRoutes
		loose bool
	}{
		{name: "two_pages"},
		{name: "second_page_fails", fault: rhRoutes{"GET " + rhTestHoldings + "?cursor=2": {{"status": 503, "json": map[string]any{}}}}},
		{name: "page_link_repeats", fault: holdings(rhPage(rhTestHoldings, rhHeld("BTC", "0.5")))},
		{name: "page_link_to_another_host", fault: holdings(rhPage("https://example.com/holdings/", rhHeld("BTC", "0.5")))},
		{name: "no_next_key", fault: holdings(rhRoute{"json": map[string]any{"results": []any{}}})},
		{name: "no_results", fault: holdings(rhRoute{"json": map[string]any{"next": nil}})},
		{name: "quantity_text", fault: holdings(rhPage(nil, rhHeld("BTC", "many")))},
		{name: "quantity_negative", fault: holdings(rhPage(nil, rhHeld("BTC", "-1")))},
		{name: "quantity_missing", fault: holdings(rhPage(nil, map[string]any{"currency": map[string]any{"code": "BTC"}}))},
		{name: "duplicate_coin", fault: holdings(rhPage(nil, rhHeld("BTC", "1"), rhHeld("btc", "1")))},
		{name: "malformed_body", fault: holdings(rhRoute{"text": "{"})},
		{name: "http_429", fault: holdings(rhRoute{"status": 429, "json": map[string]any{}})},
		{name: "http_401_renews_once", fault: holdings(rhRoute{"status": 401, "json": map[string]any{}}, good["GET "+rhTestHoldings][0]), loose: true},
		{name: "cut_body", fault: holdings(rhRoute{"raise": "cut_body", "json": map[string]any{"next": nil, "results": []any{}}}), loose: true},
		{name: "redirect", fault: holdings(rhRoute{"status": 302, "headers": map[string]string{"Location": venue.srv.URL + "/nummus.robinhood.com/elsewhere/"}, "json": map[string]any{}}), loose: true},
		{name: "account_down", fault: rhRoutes{"GET " + rhTestAccounts: {{"status": 500, "json": map[string]any{}}}, "GET " + profile: {{"status": 500, "json": map[string]any{}}}}, loose: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			routes := rhWith(good, tc.fault)
			venue.set(routes)
			robinhoodStdoutFreshHome(t)
			engine, engineErr := fetchRobinhoodPositions(robinhoodSession)
			logins, engineReads := venue.split(false)
			for _, hit := range engineReads {
				if hit.Header.Get("Authorization") != "Bearer "+rhVenueToken || !hit.Listed {
					t.Errorf("%s %s: authorization %q, listed %v", hit.Method, hit.URL, hit.Header.Get("Authorization"), hit.Listed)
				}
			}
			if tc.loose {
				renewed := tc.name == "http_401_renews_once"
				if (engineErr == nil) != renewed || !renewed && (engine.AccountID != "" || engine.Positions != nil) {
					t.Fatalf("positions %+v, %v", engine, engineErr)
				}
				if tokens := rhVenueTokens(logins); len(tokens) != map[bool]int{true: 2, false: 1}[renewed] {
					t.Errorf("%d token requests", len(tokens))
				}
				return
			}
			venue.set(routes)
			robinhoodStdoutFreshHome(t)
			python, stderr, pythonErr := RunRobinhoodFetchPositions(robinhoodReferencePositionsScript)
			_, pythonReads := venue.split(true)
			if (engineErr == nil) != (pythonErr == nil) || python == nil {
				t.Fatalf("Go %v, Python %v\n%s", engineErr, pythonErr, stderr)
			}
			if got, want := rhVenueLines(engineReads), rhVenueLines(pythonReads); got != want {
				t.Errorf("Go read\n%s\nPython read\n%s", got, want)
			}
			if engine.Error != python.Error || engine.AccountID != python.AccountID || !slices.Equal(engine.Positions, python.Positions) {
				t.Errorf("Go %+v\nPython %+v", engine, python)
			}
		})
	}
	for name, row := range map[string]any{
		"buying_power": map[string]any{"crypto_buying_power": "12.34", "portfolio_cash": "99"},
		"cash":         map[string]any{"crypto_buying_power": "0", "portfolio_cash": "99.5"},
	} {
		routes := rhWith(good, rhRoutes{"GET " + profile: {rhPage(nil, row)}})
		venue.set(routes)
		robinhoodStdoutFreshHome(t)
		engine, err := FetchPlatformBalance("robinhood", feedRestHLBalanceReport)
		venue.set(routes)
		robinhoodStdoutFreshHome(t)
		var python balanceResult
		stderr, pythonErr := runRobinhoodReferenceJSON(&python, "shared_scripts/check_balance.py", []string{"--platform=robinhood"}, nil)
		if err != nil || pythonErr != nil || engine != python.Balance || engine <= 0 {
			t.Errorf("balance %s: Go %v %v, Python %+v %v\n%s", name, engine, err, python, pythonErr, stderr)
		}
	}
	for name, fault := range map[string]rhRoute{"no_row": rhPage(nil), "text": rhPage(nil, map[string]any{"crypto_buying_power": "much"}), "down": {"status": 503, "json": map[string]any{}}} {
		venue.set(rhWith(good, rhRoutes{"GET " + profile: {fault}}))
		robinhoodStdoutFreshHome(t)
		if balance, err := FetchPlatformBalance("robinhood", feedRestHLBalanceReport); err == nil || balance != 0 {
			t.Errorf("balance %s: %v %v, want an error", name, balance, err)
		}
	}
}

func rhGoSessionFolder(t *testing.T) rhSessionFolder {
	t.Helper()
	folder, err := openRHSessionFolder("offline-user")
	if err != nil {
		t.Fatal(err)
	}
	return folder
}

func rhGoLoginMatchesTheReference(t *testing.T) {
	root := robinhoodStdoutPyRoot(t)
	t.Chdir(root)
	program := pyintegrationBinary(t)
	robinhoodStdoutOfflineEnv(t, root, "login_ok")
	t.Setenv("ROBINHOOD_PASSWORD", "offline pass+&=%~/é")
	venue := newRHVenue(t)
	venue.reference(t)
	ready := rhRoutes{"GET " + rhTestSession: {rhPage(nil)}, "GET " + rhTestAccounts: {rhAccountRoute(rhTestAccount)}, "GET " + rhTestHoldings: {rhPage(nil)}}
	token := func(status int, body map[string]any) rhRoutes {
		return rhWith(ready, rhRoutes{"POST " + rhVenueTokenURL: {{"status": status, "json": body}}})
	}
	read := func() error { _, err := fetchRobinhoodPositions(robinhoodSession); return err }
	restart := func() { robinhoodSession = newRHSession(robinhoodSession.client) }
	tokens := func() int { logins, _ := venue.split(false); return len(rhVenueTokens(logins)) }

	t.Run("the_token_request", func(t *testing.T) {
		requests := map[bool]rhVenueHit{}
		for _, python := range []bool{false, true} {
			venue.set(ready)
			robinhoodStdoutFreshHome(t)
			var err error
			if python {
				_, _, err = RunRobinhoodFetchPositions(robinhoodReferencePositionsScript)
			} else {
				err = read()
			}
			logins, _ := venue.split(python)
			sent := rhVenueTokens(logins)
			if err != nil || len(sent) != 1 {
				t.Fatalf("python=%v: %v after %d token requests", python, err, len(sent))
			}
			requests[python] = sent[0]
		}
		fields := func(hit rhVenueHit) (names []string, values url.Values) {
			values, err := url.ParseQuery(string(hit.Body))
			if err != nil {
				t.Fatal(err)
			}
			for _, pair := range strings.Split(string(hit.Body), "&") {
				name, _, _ := strings.Cut(pair, "=")
				names = append(names, name)
			}
			for _, changing := range []string{"device_token", "mfa_code"} {
				if values.Get(changing) == "" {
					t.Errorf("the token request has no %s", changing)
				}
				values.Del(changing)
			}
			return names, values
		}
		names, values := fields(requests[false])
		wantNames, wantValues := fields(requests[true])
		if !slices.Equal(names, wantNames) || values.Encode() != wantValues.Encode() {
			t.Errorf("Go fields %v\nPython fields %v, equal values %v", names, wantNames, values.Encode() == wantValues.Encode())
		}
		differences := map[string][2]string{}
		for _, name := range slices.Concat(slices.Collect(maps.Keys(requests[false].Header)), slices.Collect(maps.Keys(requests[true].Header))) {
			got, want := strings.Join(requests[false].Header.Values(name), "|"), strings.Join(requests[true].Header.Values(name), "|")
			if got != want {
				differences[name] = [2]string{got, want}
			}
		}
		listed := map[string][2]string{"Accept-Encoding": {"gzip", "gzip,deflate,br"}, "Connection": {"close", "keep-alive"}}
		if !maps.Equal(differences, listed) {
			t.Errorf("headers that differ, Go then Python: %q, want %q", differences, listed)
		}
	})

	t.Run("files_and_one_login_for_a_restart", func(t *testing.T) {
		venue.set(ready)
		robinhoodStdoutFreshHome(t)
		folder := rhGoSessionFolder(t)
		pickle := []byte("the session file of the previous release")
		if err := os.WriteFile(filepath.Join(folder.path, folder.name(".pickle")), pickle, 0o600); err != nil {
			t.Fatal(err)
		}
		var wait sync.WaitGroup
		for range 6 {
			wait.Go(func() {
				if err := read(); err != nil {
					t.Error(err)
				}
			})
		}
		wait.Wait()
		restart()
		if err := read(); err != nil || tokens() != 1 {
			t.Errorf("%v after %d token requests, want one for six callers and a restart", err, tokens())
		}
		entries, err := os.ReadDir(folder.path)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			info, err := entry.Info()
			if err != nil || info.Mode().Perm() != 0o600 {
				t.Errorf("%s: mode %v %v", entry.Name(), info.Mode(), err)
			}
		}
		info, err := os.Stat(folder.path)
		if err != nil || info.Mode().Perm() != 0o700 || len(entries) != 4 {
			t.Errorf("folder mode %v with %d entries, want 0700 with the session, the device, the lock and the old file: %v", info.Mode(), len(entries), err)
		}
		if got, err := os.ReadFile(filepath.Join(folder.path, folder.name(".pickle"))); err != nil || !bytes.Equal(got, pickle) {
			t.Errorf("the old session file changed: %v", err)
		}
		if _, err := os.Stat(filepath.Join(os.Getenv("HOME"), ".tokens")); !os.IsNotExist(err) {
			t.Errorf("a home token folder exists: %v", err)
		}
	})

	t.Run("a_verification_request_latches", func(t *testing.T) {
		flow := map[string]any{"verification_workflow": map[string]any{"id": "flow-1"}}
		venue.set(ready)
		robinhoodStdoutFreshHome(t)
		if _, stderr, err := RunRobinhoodFetchPositions(robinhoodReferencePositionsScript); err != nil {
			t.Fatalf("a login of the previous release: %v\n%s", err, stderr)
		}
		venue.set(token(403, flow))
		first := read()
		restart()
		second := read()
		if first == nil || second == nil || !strings.Contains(first.Error(), rhVerificationText) || !strings.Contains(second.Error(), "No login request was sent") || tokens() != 1 {
			t.Fatalf("%d token requests\n%v\n%v", tokens(), first, second)
		}
		venue.set(ready)
		_, _, err := RunRobinhoodFetchPositions(robinhoodReferencePositionsScript)
		if logins, _ := venue.split(true); err != nil || len(logins) != 1 || logins[0].URL != rhTestSession {
			t.Errorf("a latch of this release and the previous release: %v, login requests %s", err, rhVenueLines(logins))
		}
		folder := rhGoSessionFolder(t)
		if err := folder.remove(folder.name(".verification")); err != nil {
			t.Fatal(err)
		}
		if err := read(); err != nil {
			t.Errorf("a login after the latch: %v", err)
		}
	})

	t.Run("replies_that_store_nothing", func(t *testing.T) {
		usable := map[string]any{"access_token": rhVenueToken, "token_type": "Bearer", "refresh_token": "r"}
		without := func(key string) map[string]any {
			out := map[string]any{key: ""}
			for name, value := range usable {
				if name != key {
					out[name] = value
				}
			}
			return out
		}
		for name, routes := range map[string]rhRoutes{
			"refused": token(400, map[string]any{"detail": "no"}), "limited": token(429, map[string]any{}), "no_access": token(200, without("access_token")),
			"no_type": token(200, without("token_type")), "no_refresh": token(200, without("refresh_token")), "redirect": rhWith(ready, rhRoutes{"POST " + rhVenueTokenURL: {{"status": 307, "headers": map[string]string{"Location": venue.srv.URL + "/api.robinhood.com/other/"}, "json": usable}}}),
			"lost": rhWith(ready, rhRoutes{"POST " + rhVenueTokenURL: {{"raise": "connection"}}}),
		} {
			venue.set(routes)
			robinhoodStdoutFreshHome(t)
			err := read()
			folder := rhGoSessionFolder(t)
			_, statErr := os.Stat(folder.sessionPath())
			if err == nil || !strings.HasPrefix(err.Error(), "fetch positions failed: "+rhLoginErrorPrefix) || tokens() != 1 || !os.IsNotExist(statErr) || folder.readLatch() != nil {
				t.Errorf("%s: %v after %d token requests, session file %v", name, err, tokens(), statErr)
			}
		}
	})

	t.Run("refused_files_and_a_busy_lock_send_nothing", func(t *testing.T) {
		venue.set(ready)
		for name, prepare := range map[string]func(rhSessionFolder) error{
			"open_mode": func(f rhSessionFolder) error { return os.WriteFile(f.sessionPath(), []byte("{}"), 0o644) },
			"symlink": func(f rhSessionFolder) error {
				return os.Symlink(filepath.Join(f.path, "other"), f.sessionPath())
			},
			"not_a_record": func(f rhSessionFolder) error { return os.WriteFile(f.sessionPath(), []byte("{"), 0o600) },
			"device": func(f rhSessionFolder) error {
				return os.WriteFile(filepath.Join(f.path, f.name(".device")), []byte("x"), 0o600)
			},
		} {
			robinhoodStdoutFreshHome(t)
			if err := prepare(rhGoSessionFolder(t)); err != nil {
				t.Fatal(err)
			}
			if err := read(); err == nil || !strings.Contains(err.Error(), "is refused") {
				t.Errorf("%s: %v", name, err)
			}
		}
		robinhoodStdoutFreshHome(t)
		held, err := rhGoSessionFolder(t).lock(context.Background(), time.Now())
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), rhLockMargin+300*time.Millisecond)
		defer cancel()
		if _, err := robinhoodSession.login(ctx, "", nil); err == nil || !strings.Contains(err.Error(), "session lock busy") {
			t.Errorf("a held lock: %v", err)
		}
		held.Close()
		if hits := venue.seen(); len(hits) != 0 {
			t.Errorf("refused logins sent %s", rhVenueLines(hits))
		}
	})

	t.Run("the_bootstrap_command_verifies_the_device_once", func(t *testing.T) {
		flow := map[string]any{"verification_workflow": map[string]any{"id": "flow-1"}}
		const view = "https://api.robinhood.com/pathfinder/inquiries/machine-1/user_view/"
		sms := map[string]any{"context": map[string]any{"sheriff_challenge": map[string]any{"type": "sms", "status": "issued", "id": "challenge-1"}}}
		venue.set(rhWith(ready, rhRoutes{
			"POST " + rhVenueTokenURL:                                 {{"status": 403, "json": flow}, {"status": 403, "json": flow}, {"json": map[string]any{"access_token": rhVenueToken, "token_type": "Bearer", "refresh_token": "r"}}},
			"POST https://api.robinhood.com/pathfinder/user_machine/": {{"json": map[string]any{"id": "machine-1"}}},
			"GET " + view: {{"json": sms}},
			"POST https://api.robinhood.com/challenge/challenge-1/respond/": {{"json": map[string]any{"status": "validated"}}},
			"POST " + view: {{"json": map[string]any{"type_context": map[string]any{"result": rhWorkflowApproved}}}},
		}))
		robinhoodStdoutFreshHome(t)
		dir, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		config := filepath.Join(dir, "config.json")
		if err := os.WriteFile(config, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv(robinhoodSessionDirEnv, filepath.Join(dir, robinhoodSessionDirName))
		if err := read(); err == nil {
			t.Fatal("the scheduler answered a verification")
		}
		t.Setenv(robinhoodTestURLEnv, venue.srv.URL)
		const terminal = `import os, pty, sys
pid, fd = pty.fork()
if pid == 0:
    os.execv(sys.argv[1], sys.argv[1:])
text, answered = b"", False
while True:
    try:
        part = os.read(fd, 4096)
    except OSError:
        break
    if not part:
        break
    text += part
    if b"sent to your device: " in text and not answered:
        os.write(fd, b"246810\n")
        answered = True
sys.stdout.buffer.write(text)
sys.exit(os.waitstatus_to_exitcode(os.waitpid(pid, 0)[1]))
`
		out, stderr, err := spawnPythonProcessRaw(context.Background(), filepath.Join(root, ".venv", "bin", "python3"), []string{"-c", terminal, program, "robinhood-login", "--config", config}, nil, 60*time.Second, os.Environ())
		text := string(out)
		if err != nil || !strings.Contains(text, "Account and holdings read: ok") || strings.Contains(text, "246810") || strings.Contains(text, rhVenueToken) {
			t.Fatalf("robinhood-login: %v\n%s\n%s", err, text, stderr)
		}
		answered := false
		for _, hit := range venue.seen() {
			answered = answered || strings.HasSuffix(hit.URL, "/respond/") && string(hit.Body) == "response=246810"
		}
		sent := tokens()
		restart()
		if err := read(); err != nil || !answered || sent != 3 || tokens() != sent {
			t.Errorf("after the bootstrap: %v, code sent %v, %d then %d token requests", err, answered, sent, tokens())
		}
		_, stderr, err = spawnPythonProcessRaw(context.Background(), program, []string{"robinhood-login", "--config", config}, nil, 60*time.Second, os.Environ())
		if err == nil || !strings.Contains(string(stderr), "needs an interactive terminal") || tokens() != sent {
			t.Errorf("robinhood-login without a terminal: %v\n%s", err, stderr)
		}
	})
}

func rhGoOrder(t *testing.T, side string, amount, quantity float64, sell RobinhoodSellArgs, python bool) (*RobinhoodExecuteResult, error) {
	t.Helper()
	run := executeRobinhoodOrder
	if python {
		run = RunRobinhoodExecute
	}
	result, note, err := run(robinhoodCheckScript, "BTC", side, amount, quantity, rhGoRef, sell)
	if result == nil {
		t.Fatalf("python=%v: %v\n%s", python, err, note)
	}
	return result, err
}

func rhGoOrderFacts(t *testing.T, result *RobinhoodExecuteResult) string {
	t.Helper()
	facts := map[string]any{"outcome": result.OrderOutcome, "order": result.Order, "requested": result.RequestedQuantity, "sizing": result.Sizing,
		"buy": result.BuySizing, "price": result.SellPrice, "account": result.AccountID, "cancel": result.Cancel.Requested}
	if result.Execution != nil {
		facts["fill"] = result.Execution.Fill
	}
	return marshalRobinhoodJSON(facts)
}

func rhGoOrdersMatchTheReference(t *testing.T) {
	type order struct {
		name             string
		side             string
		amount, quantity float64
		closeKind        string
		sole             bool
		bid, ask, step   string
		lot, least, most string
		held, available  string
	}
	base := order{side: "buy", amount: 1000, bid: "99.00", ask: "100.00", step: "0.01", lot: "0.00000001", least: "0.000001", most: "20", held: "0.5", available: "0.5", closeKind: robinhoodCloseKindWhole}
	with := func(name string, change func(*order)) order {
		out := base
		out.name = name
		change(&out)
		return out
	}
	sell := func(name string, quantity float64, change func(*order)) order {
		return with(name, func(o *order) {
			o.side, o.amount, o.quantity = "sell", 0, quantity
			change(o)
		})
	}
	none := func(*order) {}
	for _, o := range []order{
		with("buy", none),
		with("buy_odd_budget", func(o *order) { o.amount, o.ask = 33.333333333333336, "63217.835" }),
		with("buy_tiny_price", func(o *order) { o.ask, o.step, o.lot, o.most = "0.00001234", "0.00000001", "1", "1000000000" }),
		with("buy_large_price", func(o *order) { o.amount, o.ask, o.step = 123456.78, "123456.78", "1" }),
		with("buy_above_the_largest_order", func(o *order) { o.most = "2" }),
		with("buy_below_the_smallest_order", func(o *order) { o.least = "50" }),
		sell("sell_whole", 0.5, none),
		sell("sell_float_tail", 0.30000000000000004, func(o *order) { o.closeKind = robinhoodCloseKindPartial }),
		sell("sell_capped", 0.5, func(o *order) { o.available = "0.123456789" }),
		sell("sell_dust_swept", 0.5, func(o *order) { o.held, o.available, o.sole = "0.5000004", "0.5000004", true }),
		sell("sell_tiny_price", 0.5, func(o *order) { o.bid, o.step = "0.0000004", "0.00000001" }),
		sell("sell_no_price_step", 0.5, func(o *order) { o.bid, o.step = "0.123456789", "" }),
		sell("sell_below_the_smallest_order", 0.0005, func(o *order) { o.least = "0.001" }),
		sell("sell_nothing_available", 0.5, func(o *order) { o.available = "0" }),
	} {
		t.Run(o.name, func(t *testing.T) {
			e := newRHLiveEnv(t, rhLiveSpot("rh-btc", "BTC", 1000))
			e.venue.reference(t)
			t.Setenv("PYTHONPATH", filepath.Join(e.root, "shared_scripts", "testdata", "robinhood_offline"))
			var step any
			if o.step != "" {
				step = o.step
			}
			routes := rhWith(rhPrepRoutes(), rhRoutes{
				"GET " + rhTestPairs: {rhPage(nil, map[string]any{"id": "pair-btc", "asset_currency": map[string]any{"code": "BTC"}, "quote_currency": map[string]any{"code": "USD"},
					"min_order_size": o.least, "min_order_quantity_increment": o.lot, "max_order_size": o.most, "min_order_price_increment": step})},
				"GET " + rhTestQuote:               {{"json": map[string]any{"ask_price": o.ask, "bid_price": o.bid}}},
				"GET " + rhTestHoldings:            {rhHoldings(rhAvailable("BTC", o.held, o.available))},
				"POST " + rhTestOrders:             {rhAccepted(o.side)},
				"GET " + rhOrderURL(rhTestOrderID): {rhOrder("filled", o.side, "0.0004", "98.7")},
			})
			var facts, bodies, reads [2]string
			for i, python := range []bool{false, true} {
				e.setRoutes(routes)
				result, _ := rhGoOrder(t, o.side, o.amount, o.quantity, RobinhoodSellArgs{CloseKind: o.closeKind, SoleOwner: o.sole, ExpectedAccountID: rhTestAccount}, python)
				facts[i] = rhGoOrderFacts(t, result)
				_, hits := e.venue.split(python)
				for _, hit := range hits {
					if hit.Method == "POST" {
						bodies[i] += hit.Header.Get("Content-Type") + " " + string(hit.Body) + "\n"
					}
				}
				reads[i] = rhVenueLines(hits)
			}
			if facts[0] != facts[1] {
				t.Errorf("Go     %s\nPython %s", facts[0], facts[1])
			}
			if bodies[0] != bodies[1] {
				t.Errorf("Go sent     %sPython sent %s", bodies[0], bodies[1])
			}
			if reads[0] != reads[1] {
				t.Errorf("Go requests\n%s\nPython requests\n%s", reads[0], reads[1])
			}
			if refused := strings.Contains(o.name, "below") || strings.Contains(o.name, "nothing"); refused != (bodies[0] == "") {
				t.Errorf("order sent: %q", bodies[0])
			}
		})
	}
}

func rhGoSendFaults(t *testing.T) {
	order := rhOrderBody(rhTestOrderID, "filled", "buy", "1", "100", "")
	for _, tc := range []struct {
		name   string
		reply  rhRoute
		posts  int
		status string
	}{
		{"connection_refused", rhRoute{"raise": rhVenueNoConnection}, 3, robinhoodAttemptNoFill},
		{"closed_before_a_byte_is_read", rhRoute{"raise": rhVenueCloseUnread}, 1, robinhoodAttemptUnknown},
		{"reset_after_the_request", rhRoute{"raise": "connection"}, 1, robinhoodAttemptUnknown},
		{"no_reply", rhRoute{"raise": "read_timeout"}, 1, robinhoodAttemptUnknown},
		{"http_401", rhRoute{"status": 401, "json": map[string]any{}}, 1, robinhoodAttemptUnknown},
		{"http_429", rhRoute{"status": 429, "json": map[string]any{}}, 1, robinhoodAttemptUnknown},
		{"http_503", rhRoute{"status": 503, "json": map[string]any{}}, 1, robinhoodAttemptUnknown},
		{"malformed_body", rhRoute{"status": 201, "text": "{"}, 1, robinhoodAttemptUnknown},
		{"cut_body", rhRoute{"status": 201, "raise": "cut_body", "json": order}, 1, robinhoodAttemptUnknown},
		{"slow_body", rhRoute{"status": 201, "raise": "slow_body", "json": order}, 1, robinhoodAttemptUnknown},
		{"redirect", rhRoute{"status": 307, "json": map[string]any{}, "headers": map[string]string{"Location": "/nummus.robinhood.com/orders/"}}, 1, robinhoodAttemptUnknown},
		{"another_account", rhRoute{"status": 201, "json": map[string]any{"id": rhTestOrderID, "state": "filled", "side": "buy", "account_id": "acct-other", "cumulative_quantity": "1", "average_price": "100"}}, 1, robinhoodAttemptUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newRHLiveEnv(t, rhLiveSpot("rh-btc", "BTC", 1000))
			if tc.name == "no_reply" || tc.name == "slow_body" {
				robinhoodOrderScriptTimeout = 3 * time.Second
			}
			routes := rhWith(rhPrepRoutes(), rhRoutes{"POST " + rhTestOrders: {tc.reply}})
			e.setRoutes(routes)
			trades, _ := e.signal("rh-btc", 1, 0, 100)
			row, posts := e.onlyAttempt(), e.orderPosts()
			if trades != 0 || row.Status != tc.status || row.ConfirmedQty != 0 || len(posts) != tc.posts {
				t.Fatalf("%d trades, attempt %+v, %d order requests, want %s after %d", trades, row, len(posts), tc.status, tc.posts)
			}
			for _, post := range posts {
				if tc.posts > 1 && len(post.Body) != 0 {
					t.Errorf("a refused connection carried an order: %s", post.Body)
				}
			}
			if s := e.state.Strategies["rh-btc"]; s.Cash != 1000 || len(s.Positions) != 0 || len(e.dbTrades("rh-btc")) != 0 {
				t.Errorf("the book changed: cash %v, positions %v", s.Cash, s.Positions)
			}
			if tc.status != robinhoodAttemptUnknown {
				return
			}
			e.reopen()
			e.venue.restart()
			e.setRoutes(routes)
			if trades, _ := e.signal("rh-btc", 1, 0, 100); trades != 0 || len(e.orderPosts()) != 0 {
				t.Errorf("a signal after a restart sent %d orders", len(e.orderPosts()))
			}
			e.setRoutes(rhWith(rhPrepRoutes(), rhRoutes{
				"GET " + rhOrderURL(rhTestOrderID): {{"json": tc.reply["json"]}},
				"GET " + rhTestOrders:              {rhPage(nil, map[string]any{"id": "ord-9", "ref_id": row.RefID, "created_at": time.Now().UTC().Format(time.RFC3339)})},
				"GET " + rhOrderURL("ord-9"):       {{"json": rhOrderBody("ord-9", "filled", "buy", "0.5", "101", row.RefID)}},
			}))
			for range 2 {
				recoverRobinhoodOrders(e.cfg, e.state, e.store, &e.mu, e.notifier, nil, time.Now())
			}
			if row.VenueOrderID != "" {
				if after := e.onlyAttempt(); after.Status != robinhoodAttemptUnknown || len(e.dbTrades("rh-btc")) != 0 || len(e.orderPosts()) != 0 {
					t.Errorf("recovery of an order of another account: %+v", after)
				}
				return
			}
			if after, dbt := e.onlyAttempt(), e.dbTrades("rh-btc"); after.Status != robinhoodAttemptSettled || len(dbt) != 1 || dbt[0].Quantity != 0.5 || dbt[0].Price != 101 || len(e.orderPosts()) != 0 {
				t.Errorf("recovery: %+v, trades %+v, %d orders", after, dbt, len(e.orderPosts()))
			}
		})
	}
}

func rhGoResolvesARowOfThePythonRelease(t *testing.T) {
	for _, side := range []string{"buy", "sell"} {
		t.Run(side, func(t *testing.T) {
			e := newRHLiveEnv(t, rhLiveSpot("rh-btc", "BTC", 1000))
			e.venue.reference(t)
			t.Setenv("PYTHONPATH", filepath.Join(e.root, "shared_scripts", "testdata", "robinhood_offline"))
			quantity, signal := 9.95024875, 1
			if side == "sell" {
				quantity, signal = 0.3, -1
				e.setPosition("rh-btc", "BTC", 0.5, 90)
			}
			e.setRoutes(rhWith(rhWith(rhPrepRoutes(), rhSellHolding("0.5", "0.3")), rhRoutes{"POST " + rhTestOrders: {{"raise": "read_timeout"}}}))
			previous := robinhoodExecuteFn
			robinhoodExecuteFn = RunRobinhoodExecute
			trades, _ := e.signal("rh-btc", signal, 0, 100)
			robinhoodExecuteFn = previous
			row, posts := e.onlyAttempt(), e.orderPosts()
			if trades != 0 || row.Status != robinhoodAttemptUnknown || len(posts) != 1 {
				t.Fatalf("%d trades, attempt %+v, %d orders", trades, row, len(posts))
			}
			e.reopen()
			e.venue.restart()
			body := rhOrderBody("ord-9", "filled", side, jsonNum(quantity), "99", row.RefID)
			body["quantity"], body["created_at"] = jsonNum(quantity), time.Now().UTC().Format(time.RFC3339)
			e.setRoutes(rhWith(rhPrepRoutes(), rhRoutes{"GET " + rhTestOrders: {rhPage(nil, body)}, "GET " + rhOrderURL("ord-9"): {{"json": body}}}))
			recoverRobinhoodOrders(e.cfg, e.state, e.store, &e.mu, e.notifier, nil, time.Now())
			if after, dbt := e.onlyAttempt(), e.dbTrades("rh-btc"); after.Status != robinhoodAttemptSettled || len(dbt) != 1 || math.Abs(dbt[0].Quantity-quantity) > 1e-12 || dbt[0].Price != 99 || len(e.orderPosts()) != 0 {
				t.Errorf("attempt %+v, trades %+v, %d orders", after, dbt, len(e.orderPosts()))
			}
			if _, hits := e.venue.split(true); len(hits) != 0 {
				t.Errorf("Python read %s", rhVenueLines(hits))
			}
		})
	}
	t.Run("a_history_above_the_page_limit_holds", func(t *testing.T) {
		e := newRHLiveEnv(t, rhLiveSpot("rh-btc", "BTC", 1000))
		row := e.seedHeldBuy()
		if _, err := e.store.primary().db.Exec(`UPDATE robinhood_order_attempts SET created_at_ms = ? WHERE attempt_id = ?`, time.Now().Add(-40*time.Minute).UnixMilli(), row.ID); err != nil {
			t.Fatal(err)
		}
		e.reopen()
		e.setRoutes(rhWith(rhPrepRoutes(), rhOrderPages(rhOrderPageCap+5)))
		recoverRobinhoodOrders(e.cfg, e.state, e.store, &e.mu, e.notifier, nil, time.Now())
		pages := 0
		for _, r := range e.requests() {
			if strings.HasPrefix(r.URL, rhTestOrders) {
				pages++
			}
		}
		if got := e.onlyAttempt(); got.Status != robinhoodAttemptUnknown || pages != rhOrderPageCap || len(e.dbTrades("rh-btc")) != 0 {
			t.Errorf("attempt %+v after %d pages", got, pages)
		}
	})
}

var rhGoHoldingsFaults = map[string]rhRoutes{
	"http_401":       {"GET " + rhTestHoldings: {{"status": 401, "json": map[string]any{}}}},
	"http_429":       {"GET " + rhTestHoldings: {{"status": 429, "json": map[string]any{}}}},
	"malformed_body": {"GET " + rhTestHoldings: {{"text": "[]"}}},
	"cut_body":       {"GET " + rhTestHoldings: {{"raise": "cut_body", "json": map[string]any{"next": nil, "results": []any{}}}}},
	"no_next_key":    {"GET " + rhTestHoldings: {{"json": map[string]any{"results": []any{}}}}},
	"partial_read":   {"GET " + rhTestHoldings: {rhPage(rhTestHoldings + "?cursor=2")}, "GET " + rhTestHoldings + "?cursor=2": {{"status": 503, "json": map[string]any{}}}},
	"other_account":  {"GET " + rhTestHoldings: {rhPage(nil)}, "GET " + rhTestAccounts: {rhAccountRoute("acct-other")}},
	"account_down":   {"GET " + rhTestHoldings: {rhPage(nil)}, "GET " + rhTestAccounts: {{"status": 503, "json": map[string]any{}}}},
}

func rhGoHoldingsFaultsKeepTheBook(t *testing.T, circuit bool) {
	for name, fault := range rhGoHoldingsFaults {
		t.Run(name, func(t *testing.T) {
			e := newRHLiveEnv(t, rhLiveSpot("rh-btc", "BTC", 1000))
			e.setPosition("rh-btc", "BTC", 0.5, 90)
			e.ageBook("rh-btc", "BTC")
			phase := rhWith(rhHoldingsPhase(), fault)
			if circuit {
				e.tripCB("rh-btc")
				e.runCBPhases(phase, phase, phase)
				if e.pendingRH("rh-btc") == nil {
					t.Error("the pending close was cleared")
				}
			} else {
				plan := planKillSwitchClose(e.killSwitchInputs(phase, phase))
				if plan.OnChainConfirmedFlat || len(plan.RHCloseReport.ClosedCoins) != 0 || len(plan.RHCloseReport.AlreadyFlat) != 0 {
					t.Errorf("plan %+v, want no flat proof", plan.RHCloseReport)
				}
				e.applyKillSwitch(plan, map[string]float64{"BTC": 50})
			}
			if got := e.bookQty("rh-btc", "BTC"); got != 0.5 || len(e.dbTrades("rh-btc")) != 0 || len(e.allPostQuantities()) != 0 {
				t.Errorf("book %v, trades %+v, orders %v", got, e.dbTrades("rh-btc"), e.allPostQuantities())
			}
		})
	}
}

const rhTraceSite = `import json, os, sys
with open(os.environ["BN_TEST_LOG"], "a") as fh:
    fh.write(json.dumps({"argv": sys.orig_argv[1:], "names": sorted(n for n in os.environ if n.startswith("ROBINHOOD_"))}) + "\n")
if os.environ.get("RH_OFFLINE_STUB_MODE"):
    _stub = os.environ["RH_TRACE_STUB"]
    exec(compile(open(_stub).read(), _stub, "exec"))
`

func (f *bnDaemonFixture) bindLongs(cfg *Config, ids ...string) {
	f.t.Helper()
	env := openEntryTestEnv(f.t, cfg)
	defer env.store.Close()
	for _, id := range ids {
		for _, pos := range env.strat(id).Positions {
			pos.AccountKey, pos.VenueAccountID, pos.AccountBindingSource = robinhoodAccountKeyFor("offline-user"), rhTestAccount, robinhoodBindingSourceBackfill
		}
	}
	env.saveAll()
}

func rhGoTraceVenue(t *testing.T) (*bnDaemonFixture, *rhVenue) {
	t.Helper()
	t.Setenv("ROBINHOOD_USERNAME", "offline-user")
	t.Setenv("ROBINHOOD_PASSWORD", "offline-pass")
	t.Setenv("ROBINHOOD_TOTP_SECRET", "JBSWY3DPEHPK3PXP")
	f, _ := rhYahooDaemon(t)
	venue := newRHVenue(t)
	site := t.TempDir()
	if err := os.WriteFile(filepath.Join(site, "sitecustomize.py"), []byte(rhTraceSite), 0o600); err != nil {
		t.Fatal(err)
	}
	f.env = append(f.env, "PYTHONPATH="+site, robinhoodTestURLEnv+"="+venue.srv.URL, "ROBINHOOD_USERNAME=offline-user", "ROBINHOOD_PASSWORD=offline-pass", "ROBINHOOD_TOTP_SECRET=JBSWY3DPEHPK3PXP",
		"RH_TRACE_STUB="+filepath.Join(f.root, "shared_scripts", "testdata", "robinhood_offline", "sitecustomize.py"))
	pair := func(id, coin string) map[string]any {
		return map[string]any{"id": id, "asset_currency": map[string]any{"code": coin}, "quote_currency": map[string]any{"code": "USD"}, "min_order_size": "0.000001",
			"min_order_quantity_increment": "0.00000001", "max_order_size": "20", "min_order_price_increment": "0.01"}
	}
	mark := []rhRoute{{"json": map[string]any{"ask_price": "120.00", "bid_price": "119.00", "mark_price": "119.50"}}}
	bought := map[string]any{"id": "ord-buy", "state": "filled", "side": "buy", "cumulative_quantity": "1", "average_price": "120"}
	sold := map[string]any{"id": "ord-sell", "state": "filled", "side": "sell", "cumulative_quantity": "0.5", "average_price": "119"}
	venue.set(rhRoutes{
		"GET " + rhTestSession:  {rhPage(nil)},
		"GET " + rhTestAccounts: {rhAccountRoute(rhTestAccount)},
		"GET " + rhTestPairs:    {rhPage(nil, pair("pair-btc", "BTC"), pair("pair-eth", "ETH"))},
		"GET " + rhTestHoldings: {rhPage(nil, rhAvailable("ETH", "1", "1"))},
		"GET " + rhTestQuote:    mark,
		"GET https://api.robinhood.com/marketdata/forex/quotes/pair-eth/": mark,
		"POST " + rhTestOrders:          {{"sides": map[string]rhRoute{"buy": {"status": 201, "json": bought}, "sell": {"status": 201, "json": sold}}}},
		"GET " + rhOrderURL("ord-buy"):  {{"json": bought}},
		"GET " + rhOrderURL("ord-sell"): {{"json": sold}},
	})
	return f, venue
}

func rhGoOrderSides(venue *rhVenue) (out []string) {
	for _, hit := range venue.seen() {
		if hit.Method == "POST" && hit.URL == rhTestOrders {
			var body struct{ Side string }
			json.Unmarshal(hit.Body, &body)
			out = append(out, body.Side)
		}
	}
	slices.Sort(out)
	return out
}

func rhGoProcessTrace(t *testing.T) {
	live := func(extra map[string]any, args ...any) map[string]any {
		out := map[string]any{"args": args, "allow_no_edge": true}
		for key, value := range extra {
			out[key] = value
		}
		return out
	}
	t.Run("live_and_paper_start_no_python_child", func(t *testing.T) {
		f, venue := rhGoTraceVenue(t)
		regime := map[string]any{"enabled": true, "timeframe": "4h", "period": 14, "adx_threshold": 20}
		f.writeChecks("go", regime, rhYahooEntry("rh-live-buy", "sma_crossover", "BTC", "1h", live(nil, "sma_crossover", "BTC", "1h", "--mode=live")),
			rhYahooEntry("rh-live-exit", "hold", "ETH", "1h", live(bnTakeProfit(nil), "hold", "ETH", "1h", "--mode=live")),
			rhYahooEntry("rh-paper", "sma_crossover", "SOL", "1h", nil), bnStrategy("bn-hold", "hold", "A/USDT", nil))
		cfg := f.seedLongs(map[string]string{"rh-live-exit": "ETH"})
		f.bindLongs(cfg, "rh-live-exit")
		f.env = append(f.env, pcUnprobed("tuner_metadata"))
		d := f.start()
		d.waitLog("the dashboard", 90*time.Second, func(out string) bool { return strings.Contains(out, "[server] Dashboard at") })
		pcWaitTools(t, d, 1, map[string]string{"tuner_metadata": "available"})
		d.waitLog("both orders and the paper buy", 120*time.Second, func(out string) bool {
			return strings.Contains(out, "settled: buy") && strings.Contains(out, "settled: sell") && strings.Contains(out, "BUY SOL")
		})
		status := rhGoStatus(t, d.port)
		d.cmd.Process.Signal(syscall.SIGTERM)
		<-d.exited
		out := d.output()
		startup, others := rhYahooChildren(t, f)
		if len(startup) == 0 || len(others) != 0 {
			t.Errorf("%d startup children, other Python children %v", len(startup), others)
		}
		for _, line := range startup {
			if strings.Contains(line, "ROBINHOOD_PASSWORD") || strings.Contains(line, "ROBINHOOD_TOTP_SECRET") || !strings.Contains(line, "ROBINHOOD_USERNAME") {
				t.Errorf("the variables of a startup child: %s", line)
			}
		}
		if q := f.quantities(cfg); q["rh-live-buy"] != 1 || q["rh-live-exit"] != 0.5 || q["rh-paper"] <= 0 {
			t.Errorf("the saved books: %v", q)
		}
		if sides := rhGoOrderSides(venue); !slices.Equal(sides, []string{"buy", "sell"}) {
			t.Errorf("orders %v", sides)
		}
		logins, reads := venue.split(false)
		if len(rhVenueTokens(logins)) != 1 || !strings.Contains(rhVenueLines(reads), rhTestHoldings) {
			t.Errorf("%d logins, reads\n%s", len(rhVenueTokens(logins)), rhVenueLines(reads))
		}
		secrets := []string{"offline-pass", "JBSWY3DPEHPK3PXP", rhVenueToken, "venue-refresh-token"}
		search := func(where string, text []byte) {
			for _, secret := range secrets {
				if bytes.Contains(text, []byte(secret)) {
					t.Errorf("%s holds the fixture secret %q", where, secret)
				}
			}
			if bytes.Contains(text, []byte("close_gate_input")) {
				t.Errorf("%s holds a Hyperliquid gate field", where)
			}
		}
		search("the log", []byte(out))
		search("/status", status)
		err := filepath.WalkDir(f.dir, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				if err == nil && entry.Name() == robinhoodSessionDirName {
					return filepath.SkipDir
				}
				return err
			}
			blob, err := os.ReadFile(path)
			search(path, blob)
			return err
		})
		if err != nil {
			t.Error(err)
		}
		if t.Failed() {
			t.Logf("%s", out)
		}
	})

	t.Run("a_check_that_go_cannot_run_gets_no_login", func(t *testing.T) {
		f, venue := rhGoTraceVenue(t)
		f.env = append(f.env, "RH_OFFLINE_STUB_MODE=forward", "RH_OFFLINE_STUB_FORWARD="+venue.srv.URL)
		f.writeChecks("go", nil, rhYahooEntry("rh-flag", "hold", "ETH", "1h", live(bnTakeProfit(nil), "hold", "ETH", "1h", "--mode=live", "--ohlcv-limit=250")), bnStrategy("bn-hold", "hold", "A/USDT", nil))
		cfg := f.seedLongs(map[string]string{"rh-flag": "ETH"})
		f.bindLongs(cfg, "rh-flag")
		out, code := f.once()
		_, children := rhYahooChildren(t, f)
		if code != 0 || len(children) != 1 || strings.Contains(children[0], "ROBINHOOD_PASSWORD") || strings.Contains(children[0], "ROBINHOOD_TOTP_SECRET") {
			t.Fatalf("exit %d, children %v\n%s", code, children, out)
		}
		if logins, reads := venue.split(true); len(logins)+len(reads) != 0 {
			t.Errorf("the child sent %s", rhVenueLines(append(logins, reads...)))
		}
		if q, sides := f.quantities(cfg)["rh-flag"], rhGoOrderSides(venue); q != 0.5 || !slices.Equal(sides, []string{"sell"}) {
			t.Errorf("book %v, orders %v\n%s", q, sides, out)
		}
		var record struct{ Argv []string }
		if err := json.Unmarshal([]byte(children[0]), &record); err != nil || len(record.Argv) < 2 {
			t.Fatalf("%v: %s", err, children[0])
		}
		root := robinhoodStdoutPyRoot(t)
		t.Chdir(root)
		robinhoodStdoutOfflineEnv(t, root, "login_ok")
		venue.reference(t)
		robinhoodStdoutFreshHome(t)
		args := slices.Clone(record.Argv[1:])
		position := slices.Index(args, "--mode=paper")
		if position < 0 {
			t.Fatalf("the child ran with %v", args)
		}
		var decided [2]RobinhoodResult
		for i, mode := range []string{"--mode=paper", "--mode=live"} {
			args[position] = mode
			if stderr, err := runRobinhoodReferenceJSON(&decided[i], robinhoodCheckScript, args, nil); err != nil || decided[i].Error != "" {
				t.Fatalf("%s: %v %q\n%s", mode, err, decided[i].Error, stderr)
			}
		}
		if decided[0].Signal != decided[1].Signal || decided[0].CloseFraction != decided[1].CloseFraction || decided[1].Signal != -1 || decided[1].CloseFraction != 0.5 {
			t.Errorf("the child decided %d for %v, the reference %d for %v", decided[0].Signal, decided[0].CloseFraction, decided[1].Signal, decided[1].CloseFraction)
		}
	})
}

func rhGoStatus(t *testing.T, port int) []byte {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/status", port), nil)
	req.Header.Set("Authorization", "Bearer fixture-status-token")
	resp, err := (&http.Client{Timeout: 60 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK || !bytes.Contains(body, []byte("rh-live-buy")) {
		t.Fatalf("status %d: %v", resp.StatusCode, err)
	}
	return body
}
