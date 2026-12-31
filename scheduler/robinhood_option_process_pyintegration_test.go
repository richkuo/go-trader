//go:build pyintegration

package main

import (
	"context"
	"crypto/tls"
	"errors"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"trading-scheduler/internal/egresspolicy"
)

func rsOptionsUseTheProxy(t *testing.T) {
	rsCredentials(t)
	previousYahoo, previousSession := yahooVenue, robinhoodSession
	t.Cleanup(func() { yahooVenue, robinhoodSession = previousYahoo, previousSession })
	at := time.Date(2026, 11, 4, 16, 40, 0, 0, time.UTC)
	const day, spot = "2026-10-30", 450.0
	v := newRSVenue(t)
	v.scene("proxy", &rsScene{now: at, series: map[yahooSeries]*rsSeries{{"SPY", "1d"}: rsDaily(t, at, rsWalk(11, 90, spot)...)}, price: map[string]float64{"SPY": spot},
		expiries: rsFridays(at, 14), strikes: rsStrikes(spot), quote: rsQuote(at, spot)})
	ca := newEgressTestCA(t)
	site := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if r.Host == robinhoodAPIHost {
			path = "/" + robinhoodAPIHost + path
		}
		v.serve(w, r, "proxy", path, "https://"+robinhoodAPIHost, true)
	}))
	site.TLS = &tls.Config{Certificates: []tls.Certificate{ca.leaf(t, "query1.finance.yahoo.com", robinhoodAPIHost)}}
	site.StartTLS()
	t.Cleanup(site.Close)
	sentinel := egressSentinel(t)
	refresh := func(name string) (*rsBook, *rsCycle) {
		sc := rsStrategy(name, "wheel", "SPY")
		b := v.book(t, sc, true, rsLeg("SPY", "put", "sell", "2026-12-18", 425), rsLeg("SPY", "put", "sell", day, 420))
		b.yahoo, b.session = newYahooClient(yahooAPIURL), newRHSession(newRHClient("https://"+robinhoodAPIHost, "https://"+robinhoodNummusHost))
		b.session.adopt(&rhToken{Type: "Bearer", Access: rsToken})
		return b, b.run(&rsCycle{at: at, scene: v.scenes["proxy"]})
	}
	proxy := startEgressTestProxy(t, "http", egressTestUser, sentinel, site.Listener.Addr().String(), nil)
	installTestEgress(t, proxy.url("localhost"), ca.pool, ca.pool)
	b, c := refresh("proxied")
	if !c.ok || c.refresh.Settled != 1 || c.refresh.Marked < 1 || b.state().OptionPositions["SPY-put-sell-425-2026-12-18"].MarkSource != robinhoodMarkSourceQuote {
		t.Errorf("options through the proxy: ok=%v %+v\n%s\n%s", c.ok, c.refresh, c.log, c.report)
	}
	targets := map[string]int{}
	for _, r := range proxy.records() {
		if !r.AuthOK || !r.Domain {
			t.Errorf("a tunnel with no host name or no credentials: %+v", r)
		}
		targets[r.Target]++
	}
	if len(targets) != 2 || targets["query1.finance.yahoo.com:443"] == 0 || targets["api.robinhood.com:443"] == 0 {
		t.Errorf("tunnels: %v", targets)
	}
	sent := len(v.seen(func(rsHit) bool { return true }))
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(closed.Addr().String())
	closed.Close()
	installTestEgress(t, "http://"+egressTestUser+":"+sentinel+"@localhost:"+port, ca.pool, ca.pool)
	b, c = refresh("failing-proxy")
	if now := len(v.seen(func(rsHit) bool { return true })); now != sent || c.ok || c.refresh.Marked+c.refresh.Settled != 0 || len(b.state().OptionPositions) != 2 || b.state().Cash != 100000 {
		t.Errorf("a failing proxy: %d requests, ok=%v %+v", now-sent, c.ok, c.refresh)
	}
	if text := c.log + c.report; strings.Contains(text, sentinel) || !strings.Contains(text, "connect") {
		t.Errorf("the failure text: %s", text)
	}
	if _, err := processEgress.dialer.DialContext(context.Background(), "tcp", "api.robinhood.com:443"); err == nil || !errors.Is(err, egresspolicy.ErrProxyTransport) {
		t.Errorf("the failing proxy still connects: %v", err)
	}
}

func rsOptionsProcessTrace(t *testing.T) {
	now := time.Now().UTC()
	const spot = 450.0
	held := rsFridays(now.AddDate(0, 0, 20), 1)[0]
	past := rsSessionsUntil(t, now, 8)[0]
	scene := func(v *rsVenue) *rsScene {
		s := &rsScene{now: now, series: map[yahooSeries]*rsSeries{{"SPY", "1d"}: rsDaily(t, now, rsWalk(11, 90, spot)...), {"SPY", "4h"}: rsHours(t, now, slices.Repeat([]float64{449, 450, 451}, 40)...)},
			price: map[string]float64{"SPY": spot}, expiries: rsFridays(now, 14), strikes: rsStrikes(spot), quote: rsQuote(now, spot)}
		v.scene("live", s)
		return s
	}
	entry := func(id, name string, extra map[string]any) map[string]any {
		sc := map[string]any{"id": id, "type": "options", "platform": "robinhood", "script": optionsCheckScript, "args": []any{name, "SPY", "--platform=robinhood", "--mode=paper"}, "capital": 100000, "max_drawdown_pct": 90}
		for key, value := range extra {
			sc[key] = value
		}
		return sc
	}
	start := func(t *testing.T) (*bnDaemonFixture, *rsVenue) {
		f, v := newBNDaemonFixture(t), newRSVenue(t)
		folder, err := filepath.EvalSymlinks(f.dir)
		if err != nil {
			t.Fatal(err)
		}
		f.env = append(f.env, yahooTestURLEnv+"="+v.srv.URL+"/live", robinhoodTestURLEnv+"="+v.srv.URL+"/go/live", "ROBINHOOD_USERNAME=fixture-user", "ROBINHOOD_PASSWORD=fixture-pass",
			"ROBINHOOD_TOTP_SECRET=JBSWY3DPEHPK3PXP", robinhoodSessionDirEnv+"="+filepath.Join(folder, robinhoodSessionDirName))
		return f, v
	}
	legs := func(source string) []*OptionPosition {
		live, expired := rsLeg("SPY", "put", "sell", held, 425), rsLeg("SPY", "put", "sell", past.Format(time.DateOnly), 300)
		live.ID, expired.ID = "live", "expired"
		live.MarkSource, live.MarkUpdatedAt = source, now.Add(-24*time.Hour).Truncate(time.Second)
		return []*OptionPosition{live, expired}
	}
	booked := func(t *testing.T, f *bnDaemonFixture, cfg *Config, id, source string) {
		f.optionBook(cfg, id, func(s *StrategyState, trades []esTrade) {
			live := s.OptionPositions["live"]
			if live == nil || live.MarkError != "" || live.MarkSource != source || live.CurrentValueUSD == -500 || live.ExpiryCutoffAt.IsZero() || s.OptionPositions["expired"] != nil || math.Abs(s.Cash-100000) > 1e-6 || len(trades) != 1 {
				t.Errorf("%s: %+v\ncash=%v trades=%+v", id, live, s.Cash, trades)
			}
		})
	}

	probed := func(startup []string, script string) bool {
		return slices.ContainsFunc(startup, func(line string) bool {
			return strings.Contains(line, script) && strings.Contains(line, "robinhood")
		})
	}

	t.Run("paper_options_start_no_python_child_and_no_login", func(t *testing.T) {
		f, v := start(t)
		scene(v)
		f.writeChecks("go", nil, entry("rh-open", "wheel", nil), entry("rh-held", "covered_calls", nil))
		f.peerPartition("rh-open")
		cfg := f.seedLegs(map[string][]*OptionPosition{"rh-held": legs(robinhoodMarkSourceModel)})
		out, code := f.once()
		startup, others := rhYahooChildren(t, f)
		if code != 0 || len(startup) == 0 || len(others) != 0 || probed(startup, "fetch_option_marks.py") || probed(startup, "check_regime.py") {
			t.Errorf("exit %d, startup %v, other Python children %v", code, startup, others)
		}
		booked(t, f, cfg, "rh-held", robinhoodMarkSourceModel)
		f.optionBook(cfg, "rh-open", func(s *StrategyState, trades []esTrade) {
			if len(s.OptionPositions) != 1 || len(trades) != 1 {
				t.Errorf("rh-open: %v %+v", ocBookSnapshot(s), trades)
			}
			for _, leg := range s.OptionPositions {
				if leg.MarkSource != robinhoodMarkSourceModel || leg.MarkError != "" || leg.ExpiryCutoffAt.IsZero() {
					t.Errorf("the new leg was not marked in its own cycle: %+v", leg)
				}
			}
		})
		hits := map[string]int{}
		for _, h := range v.seen(func(rsHit) bool { return true }) {
			hits[strings.TrimSpace(h.Kind+" "+h.Detail)]++
		}
		if len(hits) != 3 || hits["chart SPY 1d 90d"] != 1 || hits["chart SPY 4h 1y"] != 1 || hits["chart SPY 1d"] != 1 {
			t.Errorf("requests: %v", hits)
		}
		for _, line := range []string{"[robinhood-options] basis=model legs=2 reads=3 failed=0 seconds=", "robinhood: go"} {
			if !strings.Contains(out, line) {
				t.Errorf("the log lacks %q", line)
			}
		}
		if n := strings.Count(out, "Strategy engine: go"); n != 2 {
			t.Errorf("%d checks name the Go engine, want 2", n)
		}
		if t.Failed() {
			t.Logf("%s", out)
		}
	})

	t.Run("a_custom_script_keeps_its_check_child_and_no_marks_child", func(t *testing.T) {
		f, v := start(t)
		scene(v)
		f.writeChecks("go", nil, entry("rh-custom", "wheel", map[string]any{"script": "shared_scripts/check_price.py"}))
		cfg := f.seedLegs(map[string][]*OptionPosition{"rh-custom": legs(robinhoodMarkSourceModel)})
		out, code := f.once()
		startup, others := rhYahooChildren(t, f)
		checks := slices.DeleteFunc(slices.Clone(others), func(line string) bool { return !strings.Contains(line, "check_price.py") })
		rest := slices.DeleteFunc(slices.Clone(others), func(line string) bool {
			return strings.Contains(line, "check_price.py") || strings.Contains(line, "check_regime.py")
		})
		if code != 0 || len(checks) != 1 || len(rest) != 0 || len(others) > 2 || probed(startup, "fetch_option_marks.py") || !probed(startup, "check_regime.py") {
			t.Errorf("exit %d, children %v", code, others)
		}
		booked(t, f, cfg, "rh-custom", robinhoodMarkSourceModel)
		if t.Failed() {
			t.Logf("%s", out)
		}
	})

	t.Run("a_balance_read_gives_the_options_its_session", func(t *testing.T) {
		f, v := start(t)
		scene(v).logins = true
		f.writeChecks("go", nil, entry("rh-pct", "covered_calls", map[string]any{"capital_pct": 0.5}))
		cfg := f.seedLegs(map[string][]*OptionPosition{"rh-pct": legs(robinhoodMarkSourceQuote)})
		out, code := f.once()
		_, others := rhYahooChildren(t, f)
		logins := v.seen(func(h rsHit) bool { return h.Login })
		if code != 0 || len(others) != 0 || len(logins) != 1 || !strings.Contains(out, "[robinhood-options] basis=quote") {
			t.Errorf("exit %d, children %v, %d logins", code, others, len(logins))
		}
		booked(t, f, cfg, "rh-pct", robinhoodMarkSourceQuote)
		if t.Failed() {
			t.Logf("%s", out)
		}
	})
}
