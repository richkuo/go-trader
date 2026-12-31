//go:build pyintegration

package main

import (
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

type rsBook struct {
	t       *testing.T
	v       *rsVenue
	name    string
	sc      StrategyConfig
	env     *entryTestEnv
	yahoo   *yahooClient
	session *rhSession
	alerts  *optionSettlementAlertThrottle
}

type rsCycle struct {
	at      time.Time
	scene   *rsScene
	marks   bool
	live    *StrategyConfig
	during  func(plan *stockOptionPlan)
	ok      bool
	result  *OptionsResult
	log     string
	report  string
	refresh optionLegApplyResult
	paged   int
	harvest bool
	blind   bool
	closed  int
}

func (v *rsVenue) book(t *testing.T, sc StrategyConfig, quoted bool, legs ...*OptionPosition) *rsBook {
	t.Helper()
	if quoted {
		sc.CapitalPct = 0.5
	}
	b := &rsBook{t: t, v: v, name: sc.ID, sc: sc, env: ocEnv(t, sc), yahoo: newYahooClient(v.srv.URL + "/" + sc.ID), session: v.session(sc.ID, quoted), alerts: newOptionSettlementAlertThrottle()}
	s := b.env.strat(sc.ID)
	s.Cash = 100000
	for _, leg := range legs {
		if quoted && leg.MarkSource == "" {
			leg.MarkSource = robinhoodMarkSourceQuote
		}
		s.OptionPositions[leg.ID] = leg
	}
	b.env.saveAll()
	b.env = b.env.restart()
	return b
}

func (b *rsBook) state() *StrategyState { return b.env.strat(b.sc.ID) }

func (b *rsBook) run(c *rsCycle) *rsCycle {
	b.t.Helper()
	b.v.scene(b.name, c.scene)
	useEntryTradeRecorder(b.t, b.env.store)
	previousYahoo, previousSession := yahooVenue, robinhoodSession
	defer func() { yahooVenue, robinhoodSession = previousYahoo, previousSession }()
	b.yahoo.budget.now = func() time.Time { return c.at }
	yahooVenue, robinhoodSession = b.yahoo, b.session
	if err := bindTradingClock(b.name, func() time.Time { return c.at }); err != nil {
		b.t.Fatal(err)
	}
	defer unbindTradingClock(b.name)
	feed := &marketFeedContext{}
	if c.live != nil {
		feed.robinhood = startRHQuotes(b.session, []StrategyConfig{*c.live})
	}
	feed.startStockOptionReads([]StrategyConfig{b.sc}, b.env.cfg, b.env.state, &b.env.mu)
	if c.during != nil {
		c.during(feed.stocks)
	}
	feed.finishSpotCandles()
	c.report = feed.stocks.report()
	s := b.state()
	if !c.marks {
		positions, err := EncodeAllPositionsJSON(s.Platform, s.OptionPositions, s.Positions)
		if err != nil {
			b.t.Fatal(err)
		}
		logger, buf := ocLogger(b.sc.ID)
		c.result, _, c.ok = runOptionsDecision(b.sc, positions, nil, logger, feed)
		if c.ok {
			if _, err := ExecuteOptionsSignal(s, c.result, logger); err != nil {
				b.t.Fatal(err)
			}
		}
		c.log = buf.String()
	}
	notifier, sent := lcNotifier(b.env.cfg)
	refreshAt := feed.optionRefreshAt(b.sc.ID)
	if c.blind {
		feed = &marketFeedContext{}
	}
	c.refresh = lcRefresh(b.env, b.sc, optionPricerFor(b.sc, optionPricers{}, feed), notifier, b.alerts, refreshAt)
	_, c.paged = lcSettlementAlerts(sent)
	if c.harvest {
		logger, buf := ocLogger(b.sc.ID)
		clock := optionHarvestClock{Now: c.at, MaxMarkAge: time.Hour}
		c.closed, _ = CheckThetaHarvest(s, b.sc.ThetaHarvest, clock, logger)
		c.log += buf.String()
	}
	b.env.saveAll()
	b.env = b.env.restart()
	return c
}

func (b *rsBook) legText(id string) string {
	leg := b.state().OptionPositions[id]
	if leg == nil {
		return "closed"
	}
	return fmt.Sprintf("value=%v marked=%s source=%s greeks=%v", leg.CurrentValueUSD, leg.MarkUpdatedAt.UTC().Format(time.RFC3339), leg.MarkSource, leg.Greeks)
}

func (b *rsBook) unchanged(what, id, before string, cash float64) {
	b.t.Helper()
	s := b.state()
	_, closed, legs := lcRows(b.t, b.env, b.sc.ID)
	if now := b.legText(id); now != before || s.Cash != cash || len(s.Positions) != 0 || closed != 0 || legs != len(s.OptionPositions) || len(esTrades(b.t, b.env, b.sc.ID)) != 0 {
		b.t.Errorf("%s: %s changed the saved book: before %s, now %s, cash %v, %d closed", b.name, what, before, now, s.Cash, closed)
	}
}

type rsFault func(hit rsHit, w http.ResponseWriter, r *http.Request) bool

func rsReply(kind, detail string, status int, body string) rsFault {
	return func(hit rsHit, w http.ResponseWriter, _ *http.Request) bool {
		if hit.Kind != kind || !strings.Contains(hit.Detail, detail) {
			return false
		}
		w.WriteHeader(status)
		io.WriteString(w, body)
		return true
	}
}

func rsOptionsReadFaults(t *testing.T) {
	resetFailureTrackers(t)
	rsCredentials(t)
	v := newRSVenue(t)
	at := time.Date(2026, 11, 4, 16, 40, 0, 0, time.UTC)
	const expiry, spot = "2026-12-18", 450.0
	closes := rsWalk(11, 90, spot)
	good := func(at time.Time) *rsScene {
		return &rsScene{now: at, series: map[yahooSeries]*rsSeries{{"SPY", "1d"}: rsDaily(t, at, closes...), {"SPY", "4h"}: rsHours(t, at, slices.Repeat([]float64{449, 450, 451}, 20)...)},
			price: map[string]float64{"SPY": spot}, expiries: append(rsFridays(at, 14), "2030-01-18"), strikes: rsStrikes(spot), quote: rsQuote(at, spot)}
	}
	const quotes, contracts, markets = "quotes", "options/contract", "marketdata/options"
	edited := func(edit func(row map[string]any)) func(*rsScene) {
		return func(s *rsScene) {
			quote := s.quote
			s.quote = func(c rsContract) map[string]any {
				row := quote(c)
				edit(row)
				return row
			}
		}
	}
	fault := func(f rsFault) func(*rsScene) { return func(s *rsScene) { s.fault = f } }
	other := rsContract{"SPY", "put", expiry, 300}
	const (
		model = false
		quote = true
		fails = false
		runs  = true
	)
	for _, tc := range []struct {
		name   string
		quoted bool
		edit   func(*rsScene)
		check  bool
		log    string
		mark   string
		report string
	}{
		{"yahoo_down", model, fault(rsReply("chart", "", 503, "down")), fails, "Could not fetch spot price (upstream status 503)", "spot unavailable: SPY spot price is not positive (upstream status 503)", "status 503"},
		{"yahoo_malformed", model, fault(rsReply("chart", " 1d ", 200, `{"chart":`)), fails, "Could not fetch spot price", "spot unavailable", "1d candles"},
		{"yahoo_no_result", model, fault(rsReply("chart", " 1d ", 200, `{"chart":{"error":null,"result":[]}}`)), fails, "Could not fetch spot price", "spot unavailable", "1d candles"},
		{"yahoo_other_zone", model, func(s *rsScene) { s.series[yahooSeries{"SPY", "1d"}].zone = "Europe/London" }, fails, "Could not fetch spot price", "spot unavailable", `rows follow the time zone "Europe/London"`},
		{"yahoo_old_rows", model, func(s *rsScene) {
			s.series[yahooSeries{"SPY", "1d"}].rows = s.series[yahooSeries{"SPY", "1d"}].rows[:85]
		}, fails, "Could not fetch spot price: stale candles", "spot unavailable: SPY spot price is not positive: stale candles", ""},
		{"yahoo_event_with_no_row", model, func(s *rsScene) {
			day := s.series[yahooSeries{"SPY", "1d"}]
			day.events, day.rows = []rsEvent{{day.rows[len(day.rows)-1].at, 0}}, day.rows[:len(day.rows)-1]
		}, fails, "volatility unavailable: model pricing needs measured volatility", "volatility unavailable: model pricing needs measured volatility", ""},
		{"yahoo_newest_row_blank", model, func(s *rsScene) { s.series[yahooSeries{"SPY", "1d"}].rows[89].missing = true }, fails, "volatility unavailable: model pricing needs measured volatility", "volatility unavailable: model pricing needs measured volatility", ""},
		{"yahoo_down_with_a_session", quote, fault(rsReply("chart", "", 503, "down")), runs, "IV rank=unavailable (volatility unavailable: daily history read failed (upstream status 503)", "split check unavailable: daily history read failed (upstream status 503)", "status 503"},
		{"venue_down", quote, fault(func(h rsHit, w http.ResponseWriter, _ *http.Request) bool {
			if h.Kind != "chart" {
				w.WriteHeader(http.StatusBadGateway)
			}
			return h.Kind != "chart"
		}), fails, "option quote unavailable: robinhood option read failed (upstream status 502)", "option quote unavailable: robinhood option read failed (upstream status 502)", "HTTP status 502"},
		{"price_down", quote, fault(rsReply(quotes, "", 500, "")), runs, "", "", "SPY stock quote: stock quote: HTTP status 500"},
		{"expiries_down", quote, fault(rsReply("options/chains/chain-SPY", "", 500, "")), runs, "", "", "SPY option expiries: option chain: HTTP status 500"},
		{"strikes_down", quote, fault(rsReply("options/instruments", "", 500, "")), runs, "", "", "strikes: option contracts page 1: HTTP status 500"},
		{"quote_missing", quote, fault(rsReply(markets, "", 200, `{"results":[]}`)), fails, "option quote unavailable: robinhood option market data missing", "option quote unavailable: robinhood option market data missing", "quote: robinhood option market data missing"},
		{"quote_null", quote, fault(rsReply(markets, "", 200, `{"results":[null]}`)), fails, "option quote unavailable: robinhood option market data missing", "option quote unavailable: robinhood option market data missing", ""},
		{"quote_partial", quote, edited(func(row map[string]any) { delete(row, "adjusted_mark_price") }), fails, "option quote unavailable: robinhood mark is not positive", "option quote unavailable: robinhood mark field missing", ""},
		{"quote_malformed", quote, edited(func(row map[string]any) { row["adjusted_mark_price"] = "NaN" }), fails, "option quote unavailable: robinhood option market data malformed", "option quote unavailable: robinhood option market data malformed", ""},
		{"quote_negative", quote, edited(func(row map[string]any) { row["adjusted_mark_price"] = "-1.5" }), fails, "option quote unavailable: robinhood mark is not positive", "option quote unavailable: robinhood mark is not a finite non-negative price", ""},
		{"quote_of_another_contract", quote, fault(func(h rsHit, w http.ResponseWriter, _ *http.Request) bool {
			if h.Kind != markets {
				return false
			}
			fmt.Fprintf(w, `{"results":[{"instrument":"https://%s/options/instruments/%s/","adjusted_mark_price":"9.5"}]}`, robinhoodAPIHost, other.id())
			return true
		}), fails, "option quote unavailable: robinhood option market data names another contract", "option quote unavailable: robinhood option market data names another contract", ""},
		{"contract_missing", quote, fault(rsReply(contracts, "", 200, `{"next":null,"results":[]}`)), fails, "option quote unavailable: no tradable robinhood option matches", "option quote unavailable: no tradable robinhood option matches", ""},
		{"contract_link_to_another_host", quote, fault(func(h rsHit, w http.ResponseWriter, r *http.Request) bool {
			if h.Kind != contracts {
				return false
			}
			q := r.URL.Query()
			fmt.Fprintf(w, `{"next":null,"results":[{"url":"https://elsewhere.example/options/instruments/x/","chain_symbol":"SPY","type":%q,"expiration_date":%q,"strike_price":%q}]}`, q.Get("type"), q.Get("expiration_dates"), q.Get("strike_price"))
			return true
		}), fails, "option quote unavailable: robinhood option market data malformed", "option quote unavailable: robinhood option market data malformed", "the contract link is not https on"},
	} {
		sc := rsStrategy("fault-"+tc.name, "wheel", "SPY")
		b := v.book(t, sc, tc.quoted, rsLeg("SPY", "put", "sell", expiry, 425))
		id := "SPY-put-sell-425-" + expiry
		source := map[bool]string{model: robinhoodMarkSourceModel, quote: robinhoodMarkSourceQuote}[tc.quoted]
		first := b.run(&rsCycle{at: at, scene: good(at), marks: true})
		before := b.legText(id)
		if first.refresh.Marked != 1 || !strings.Contains(before, "source="+source) {
			t.Errorf("%s: the first mark: %+v %s", tc.name, first.refresh, before)
			continue
		}
		later := at.Add(time.Hour)
		scene := good(later)
		tc.edit(scene)
		probe := b.run(&rsCycle{at: later, scene: scene, marks: true})
		marked := tc.mark == ""
		if !marked {
			b.unchanged("a failed mark", id, before, 100000)
			if leg := b.state().OptionPositions[id]; leg == nil || !strings.HasPrefix(leg.MarkError, tc.mark) || len(probe.refresh.Failures) != 1 {
				t.Errorf("%s: mark error %+v, want %q", tc.name, leg, tc.mark)
			}
		} else if leg := b.state().OptionPositions[id]; leg.MarkError != "" || leg.MarkSource != source || !leg.MarkUpdatedAt.Equal(later) {
			t.Errorf("%s: want a mark: %+v\n%s", tc.name, leg, probe.report)
		}
		b.state().OptionPositions = map[string]*OptionPosition{}
		check := b.run(&rsCycle{at: later.Add(time.Minute), scene: scene})
		s := b.state()
		opened := len(s.OptionPositions)
		if check.ok != tc.check || !strings.Contains(check.log, tc.log) || !strings.Contains(check.report, tc.report) || (opened == 1) != tc.check {
			t.Errorf("%s: check ok=%v with %d legs, want ok=%v with %q and %q\n%s\n%s", tc.name, check.ok, opened, tc.check, tc.log, tc.report, check.log, check.report)
		}
		if !tc.check && (s.Cash != 100000 || len(esTrades(t, b.env, sc.ID)) != 0) {
			t.Errorf("%s: a failed check booked something: cash %v", tc.name, s.Cash)
		}
		again := b.run(&rsCycle{at: later.Add(time.Hour), scene: good(later.Add(time.Hour))})
		if !again.ok || len(b.state().OptionPositions) == 0 {
			t.Errorf("%s: the next cycle does not work: %s", tc.name, again.log)
		}
	}
	if logins := v.seen(func(h rsHit) bool { return h.Login }); len(logins) != 0 {
		t.Errorf("an options read sent a login: %v", logins)
	}
	t.Run("pause_session_and_wait", func(t *testing.T) { rsPauseSessionAndWait(t, v, good, at) })
	t.Run("split_since_the_entry", func(t *testing.T) { rsSplitSinceTheEntry(t, v, good) })
	t.Run("a_configured_session_that_is_lost", func(t *testing.T) { rsConfiguredSession(t, v, good, at) })
	t.Run("a_leg_keeps_its_price_source", func(t *testing.T) { rsLegPriceSource(t, v, good, at) })
	t.Run("settlement", func(t *testing.T) { rsSettlementFaults(t, v, good) })
}

func rsPauseSessionAndWait(t *testing.T, v *rsVenue, good func(time.Time) *rsScene, at time.Time) {
	const expiry, id = "2026-12-18", "SPY-put-sell-425-2026-12-18"
	leg := func() *OptionPosition { return rsLeg("SPY", "put", "sell", expiry, 425) }

	b := v.book(t, rsStrategy("pause", "wheel", "SPY"), false, leg())
	b.run(&rsCycle{at: at, scene: good(at), marks: true})
	before := b.legText(id)
	limited := good(at)
	limited.fault = func(h rsHit, w http.ResponseWriter, _ *http.Request) bool {
		w.Header().Set("Retry-After", "600")
		w.WriteHeader(http.StatusTooManyRequests)
		return true
	}
	b.run(&rsCycle{at: at.Add(time.Hour), scene: limited, marks: true})
	b.unchanged("a limit reply", id, before, 100000)
	sent := len(v.seen(func(h rsHit) bool { return h.Case == b.name }))
	inside := b.run(&rsCycle{at: at.Add(time.Hour + 5*time.Minute), scene: good(at)})
	b.unchanged("a cycle in the pause", id, before, 100000)
	if now := len(v.seen(func(h rsHit) bool { return h.Case == b.name })); now != sent || inside.ok || !strings.Contains(inside.log, "rate limited") {
		t.Errorf("a cycle in the pause sent %d requests: %s", now-sent, inside.log)
	}
	after := at.Add(2 * time.Hour)
	if c := b.run(&rsCycle{at: after, scene: good(after)}); !c.ok || c.refresh.Marked != 1 {
		t.Errorf("the cycle after the pause: %+v\n%s", c.refresh, c.log)
	}

	b = v.book(t, rsStrategy("session", "wheel", "SPY"), true, leg())
	b.run(&rsCycle{at: at.Add(time.Hour), scene: good(at), marks: true})
	quoted := b.legText(id)
	if !strings.Contains(quoted, "source="+robinhoodMarkSourceQuote) {
		t.Errorf("a session of the config: %s", quoted)
	}
	refused := good(at)
	refused.fault = rsReply("marketdata/options", "", 401, `{"detail":"expired"}`)
	c := b.run(&rsCycle{at: at.Add(2 * time.Hour), scene: refused, marks: true})
	b.unchanged("a refused session", id, quoted, 100000)
	if b.session.current() != nil || !strings.Contains(b.state().OptionPositions[id].MarkError, "option quote unavailable") || !strings.Contains(c.report, "basis=quote") {
		t.Errorf("a refused session: %+v\n%s", b.state().OptionPositions[id], c.report)
	}
	c = b.run(&rsCycle{at: at.Add(3 * time.Hour), scene: good(at), marks: true})
	b.unchanged("the cycle after a refused session", id, quoted, 100000)
	if !strings.Contains(c.report, "basis=quote") {
		t.Errorf("the cycle after a refused session: %s", c.report)
	}

	b = v.book(t, rsStrategy("custom-live", "wheel", "SPY"), false, leg())
	b.env.cfg.Strategies = append(b.env.cfg.Strategies, StrategyConfig{ID: "custom-coin", Type: "spot", Platform: "robinhood", Script: "shared_scripts/check_price.py", Args: []string{"momentum", "BTC", "1h", "--mode=live"}})
	b.session.adopt(&rhToken{Type: "Bearer", Access: rsToken, Device: "stock-option-device"})
	for cycle, refuse := range []bool{false, true} {
		if refuse {
			b.session.refuse(*b.session.current())
		}
		when := at.Add(time.Duration(cycle+1) * time.Hour)
		c = b.run(&rsCycle{at: when, scene: good(at), marks: true})
		if leg := b.state().OptionPositions[id]; leg.MarkSource != robinhoodMarkSourceModel || !leg.MarkUpdatedAt.Equal(when) || !strings.Contains(c.report, "basis=model") {
			t.Errorf("a session that the config does not name, refused=%v: %+v\n%s", refuse, leg, c.report)
		}
	}

	b = v.book(t, rsStrategy("wait", "wheel", "SPY"), true, leg())
	b.run(&rsCycle{at: at, scene: good(at), marks: true})
	before = b.legText(id)
	slow, release := good(at), make(chan struct{})
	slow.fault = func(h rsHit, w http.ResponseWriter, r *http.Request) bool {
		select {
		case <-release:
		case <-r.Context().Done():
		}
		return false
	}
	c = b.run(&rsCycle{at: at.Add(time.Hour), scene: slow, during: func(p *stockOptionPlan) { p.stop(errOptionWaitEnded) }})
	close(release)
	b.unchanged("a wait that ended", id, before, 100000)
	if c.ok || !strings.Contains(c.report, errOptionWaitEnded.Error()) || !strings.Contains(b.state().OptionPositions[id].MarkError, errOptionWaitEnded.Error()) {
		t.Errorf("a wait that ended: ok=%v %+v\n%s\n%s", c.ok, b.state().OptionPositions[id], c.log, c.report)
	}

	b = v.book(t, rsStrategy("panic", "wheel", "SPY"), true, leg())
	b.run(&rsCycle{at: at, scene: good(at), marks: true})
	before = b.legText(id)
	b.run(&rsCycle{at: at.Add(time.Hour), scene: good(at), during: func(p *stockOptionPlan) { p.stop(errOptionWaitEnded); p.readers = nil }, marks: true})
	b.unchanged("a refresh with no plan entry", id, before, 100000)

	stored := time.Date(2030, 1, 18, 21, 0, 0, 0, time.UTC)
	old, fresh := rsLeg("SPY", "put", "sell", "2030-01-18", 425), rsLeg("SPY", "put", "buy", "2030-01-18", 400)
	old.ExpiryCutoffAt, old.SettlementReadyAt, old.MarkSource = stored, stored.Add(time.Hour), robinhoodMarkSourceModel
	b = v.book(t, rsStrategy("outside", "wheel", "SPY"), true, old, fresh)
	b.run(&rsCycle{at: at, scene: good(at), marks: true})
	s := b.state()
	if o, f := s.OptionPositions[old.ID], s.OptionPositions[fresh.ID]; o.MarkSource != robinhoodMarkSourceModel || o.MarkError != "" || !strings.Contains(f.MarkError, "session unresolved: expiry 2030-01-18 is outside the XNYS calendar bounds") || f.CurrentValueUSD != 500 {
		t.Errorf("legs after the table: %+v\n%+v", o, f)
	}
	c = b.run(&rsCycle{at: stored.Add(48 * time.Hour), scene: good(at), marks: true})
	if s = b.state(); len(s.OptionPositions) != 2 || s.Cash != 100000 || c.refresh.Settled != 0 || c.paged == 0 {
		t.Errorf("an expired leg after the table: %+v cash=%v paged=%d", c.refresh, s.Cash, c.paged)
	}
}

func rsSettlementFaults(t *testing.T, v *rsVenue, good func(time.Time) *rsScene) {
	const expiry, id = "2026-10-30", "SPY-put-sell-460-2026-10-30"
	at := time.Date(2026, 11, 4, 16, 40, 0, 0, time.UTC)
	sessions, _ := robinhoodOptionSessions()
	opening := rsOpening(sessions, time.Date(2026, 10, 30, 0, 0, 0, 0, time.UTC))
	days := func(edit func(*rsSeries)) *rsScene {
		scene := good(at)
		edit(scene.series[yahooSeries{"SPY", "1d"}])
		return scene
	}
	row := func(s *rsSeries) *rsRow {
		i := slices.IndexFunc(s.rows, func(r rsRow) bool { return r.at == opening.Unix() })
		return &s.rows[i]
	}
	raw := row(good(at).series[yahooSeries{"SPY", "1d"}]).close
	const pending, failed = "settlement pending: ", "settlement pending: settlement close unavailable: daily history read failed"
	for _, tc := range []struct {
		name  string
		scene *rsScene
		want  string
	}{
		{"row_missing", days(func(s *rsSeries) {
			s.rows = slices.DeleteFunc(s.rows, func(r rsRow) bool { return r.at == opening.Unix() })
		}), pending + "no daily bar for SPY on expected session 2026-10-30"},
		{"row_blank", days(func(s *rsSeries) { row(s).missing = true }), pending},
		{"close_zero", days(func(s *rsSeries) { row(s).close = 0 }), pending},
		{"close_negative", days(func(s *rsSeries) { row(s).close = -455 }), pending},
		{"read_down", func() *rsScene {
			s := good(at)
			s.fault = rsReply("chart", "SPY 1d", 503, "")
			return s
		}(), failed + " (upstream status 503)"},
		{"read_malformed", func() *rsScene {
			s := good(at)
			s.fault = rsReply("chart", "SPY 1d", 200, `{"chart":{"result":[{}]}}`)
			return s
		}(), failed},
		{"read_limited", func() *rsScene {
			s := good(at)
			s.fault = rsReply("chart", "SPY 1d", 429, "")
			return s
		}(), failed + " (upstream status 429)"},
		{"other_zone", days(func(s *rsSeries) { s.zone = "Asia/Tokyo" }), failed},
		{"split_after_the_expiry", days(func(s *rsSeries) {
			s.events = []rsEvent{{rsOpening(sessions, time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)).Unix(), 4}}
		}), pending + "split after expiry: SPY split 4 on 2026-11-02"},
		{"split_with_no_value", days(func(s *rsSeries) {
			s.events = []rsEvent{{rsOpening(sessions, time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)).Unix(), -1}}
		}), pending},
	} {
		for _, quoted := range []bool{false, true} {
			name := fmt.Sprintf("settle-%s-%v", tc.name, quoted)
			b := v.book(t, rsStrategy(name, "wheel", "SPY"), quoted, rsLeg("SPY", "put", "sell", expiry, 460))
			before := b.legText(id)
			c := b.run(&rsCycle{at: at, scene: tc.scene, marks: true})
			b.unchanged("a settlement that must wait", id, before, 100000)
			leg := b.state().OptionPositions[id]
			if leg == nil || !strings.HasPrefix(leg.MarkError, tc.want) || c.refresh.Settled != 0 || c.paged != 1 {
				t.Errorf("%s: %+v, want %q; %d owner alerts\n%s", name, leg, tc.want, c.paged, c.report)
				continue
			}
			next := at.Add(2 * time.Hour)
			c = b.run(&rsCycle{at: next, scene: good(next), marks: true})
			s := b.state()
			trades := esTrades(t, b.env, b.sc.ID)
			held := s.Positions["SPY"]
			if c.refresh.Settled != 1 || len(s.OptionPositions) != 0 || held == nil || held.Quantity != 100 || !ocNear(held.AvgCost, raw) || s.Cash != 100000-46000 || len(trades) == 0 ||
				!slices.ContainsFunc(trades, func(tr esTrade) bool { return strings.Contains(tr.details, fmt.Sprintf("%.2f", raw)) }) {
				t.Errorf("%s: the good settlement at %v: %+v cash=%v stock=%+v\n%+v", name, raw, c.refresh, s.Cash, held, trades)
			}
		}
	}

	for _, quoted := range []bool{false, true} {
		b := v.book(t, rsStrategy(fmt.Sprintf("boundary-%v", quoted), "wheel", "SPY"), quoted, rsLeg("SPY", "put", "sell", "2026-11-04", 460))
		for _, st := range []struct {
			at   time.Time
			want string
		}{
			{time.Date(2026, 11, 4, 20, 59, 59, 0, time.UTC), "marked=2026-11-04T20:59:59Z"},
			{time.Date(2026, 11, 4, 21, 0, 0, 0, time.UTC), "marked=2026-11-04T20:59:59Z"},
			{time.Date(2026, 11, 4, 21, 59, 59, 0, time.UTC), "marked=2026-11-04T20:59:59Z"},
			{time.Date(2026, 11, 4, 22, 0, 0, 0, time.UTC), "closed"},
		} {
			scene := good(st.at)
			scene.expiries = append(scene.expiries, "2026-11-04")
			b.run(&rsCycle{at: st.at, scene: scene, marks: true})
			if got := b.legText("SPY-put-sell-460-2026-11-04"); !strings.Contains(got, st.want) {
				t.Errorf("%s at %s: %s, want %s", b.name, st.at, got, st.want)
			}
		}
	}
}

func rsSplitSinceTheEntry(t *testing.T, v *rsVenue, good func(time.Time) *rsScene) {
	sessions, err := robinhoodOptionSessions()
	if err != nil {
		t.Fatal(err)
	}
	day := func(text string) time.Time {
		d, err := time.Parse(time.DateOnly, text)
		if err != nil {
			t.Fatal(err)
		}
		return rsOpening(sessions, d)
	}
	const expiry, id = "2026-12-04", "SPY-put-sell-460-2026-12-04"
	settleAt := time.Date(2026, 12, 7, 16, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, event string
		ratio       float64
		opened      time.Time
		want        string
	}{
		{"three_sessions_before_the_expiry", "2026-12-01", 2, day("2026-11-02"), "split since entry: SPY split 2 on 2026-12-01"},
		{"twenty_days_before_the_expiry", "2026-11-16", 2, day("2026-11-02"), "split since entry: SPY split 2 on 2026-11-16"},
		{"entry_before_the_daily_rows", "2026-06-02", 2, day("2026-06-01"), "split since entry: SPY split 2 on 2026-06-02"},
		{"split_before_the_entry", "2026-11-02", 2, day("2026-11-02").Add(time.Hour), ""},
		{"dividend_only", "2026-11-16", 0, day("2026-11-02"), ""},
	} {
		for _, quoted := range []bool{false, true} {
			name := fmt.Sprintf("since-%s-%v", tc.name, quoted)
			leg := rsLeg("SPY", "put", "sell", expiry, 460)
			leg.OpenedAt = tc.opened
			b := v.book(t, rsStrategy(name, "wheel", "SPY"), quoted, leg)
			scene := func(at time.Time) *rsScene {
				s := good(at)
				s.series[yahooSeries{"SPY", "1d"}].events = []rsEvent{{day(tc.event).Unix(), tc.ratio}}
				return s
			}
			before := b.legText(id)
			markAt := day("2026-12-02").Add(time.Hour)
			c := b.run(&rsCycle{at: markAt, scene: scene(markAt), marks: true})
			held := b.state().OptionPositions[id]
			if tc.want == "" {
				if held == nil || held.MarkError != "" || c.refresh.Marked != 1 {
					t.Errorf("%s: want a mark: %+v\n%s", name, held, c.report)
				}
			} else {
				b.unchanged("a mark after a split", id, before, 100000)
				if held == nil || !strings.HasPrefix(held.MarkError, tc.want) || c.refresh.Marked != 0 {
					t.Errorf("%s: mark %+v, want %q\n%s", name, held, tc.want, c.report)
				}
			}
			before = b.legText(id)
			last := scene(settleAt)
			c = b.run(&rsCycle{at: settleAt, scene: last, marks: true})
			if tc.want != "" {
				b.unchanged("a settlement after a split", id, before, 100000)
				if leg := b.state().OptionPositions[id]; leg == nil || !strings.HasPrefix(leg.MarkError, "settlement pending: "+tc.want) || c.refresh.Settled != 0 || c.paged != 1 {
					t.Errorf("%s: %+v %+v, %d owner alerts\n%s", name, leg, c.refresh, c.paged, c.report)
				}
				continue
			}
			rows := last.series[yahooSeries{"SPY", "1d"}].rows
			raw := rows[slices.IndexFunc(rows, func(r rsRow) bool { return r.at == day(expiry).Unix() })].close
			if s := b.state(); c.refresh.Settled != 1 || len(s.OptionPositions) != 0 || !slices.ContainsFunc(esTrades(t, b.env, b.sc.ID), func(tr esTrade) bool { return strings.Contains(tr.details, fmt.Sprintf("%.2f", raw)) }) {
				t.Errorf("%s: want a settlement at %v: %+v %+v\n%s", name, raw, c.refresh, esTrades(t, b.env, b.sc.ID), c.report)
			}
		}
	}
}

func rsConfiguredSession(t *testing.T, v *rsVenue, good func(time.Time) *rsScene, at time.Time) {
	const id = "SPY-put-sell-425-2026-12-18"
	folder, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(robinhoodSessionDirEnv, filepath.Join(folder, robinhoodSessionDirName))
	live := StrategyConfig{ID: "live-coin", Type: "spot", Platform: "robinhood", Script: robinhoodCheckScript, Args: []string{"momentum", "BTC", "1h", "--mode=live"}}
	for _, source := range []string{"capital_pct", "live"} {
		sc := rsStrategy("configured-"+source, "wheel", "SPY")
		if source == "capital_pct" {
			sc.CapitalPct = 0.5
		}
		held := rsLeg("SPY", "put", "sell", "2026-12-18", 425)
		held.MarkSource = robinhoodMarkSourceQuote
		b := v.book(t, sc, false, held)
		b.session.adopt(&rhToken{Type: "Bearer", Access: rsToken, Device: "stock-option-device"})
		if source == "live" {
			b.env.cfg.Strategies = append(b.env.cfg.Strategies, live)
		}
		b.run(&rsCycle{at: at, scene: good(at), marks: true})
		before := b.legText(id)
		if !strings.Contains(before, "source="+robinhoodMarkSourceQuote) {
			t.Errorf("%s: the first mark: %s", source, before)
		}
		b.session.refuse(*b.session.current())
		c := b.run(&rsCycle{at: at.Add(time.Hour), scene: good(at), marks: true})
		b.unchanged("a cycle with no session", id, before, 100000)
		empty := sc
		empty.ID += "-entry"
		entry := v.book(t, empty, false)
		entry.env.cfg.Strategies = append(entry.env.cfg.Strategies, b.env.cfg.Strategies[1:]...)
		if e := entry.run(&rsCycle{at: at.Add(time.Hour), scene: good(at)}); e.ok || len(entry.state().OptionPositions) != 0 || !strings.Contains(e.log, errStockSessionMissing.Error()) {
			t.Errorf("%s: an entry with no session: ok=%v %+v\n%s", source, e.ok, entry.state().OptionPositions, e.log)
		}
		if !strings.Contains(c.report, "basis=quote") || !strings.Contains(c.report, errStockSessionMissing.Error()) || !strings.Contains(b.state().OptionPositions[id].MarkError, "option quote unavailable") {
			t.Errorf("%s: a cycle with no session: %+v\n%s", source, b.state().OptionPositions[id], c.report)
		}
		if source == "live" {
			scene := good(at)
			scene.logins = true
			c = b.run(&rsCycle{at: at.Add(2 * time.Hour), scene: scene, live: &live, marks: true})
		} else {
			b.session.adopt(&rhToken{Type: "Bearer", Access: rsToken, Device: "stock-option-device"})
			c = b.run(&rsCycle{at: at.Add(2 * time.Hour), scene: good(at), marks: true})
		}
		if leg := b.state().OptionPositions[id]; leg.MarkError != "" || leg.MarkSource != robinhoodMarkSourceQuote || !leg.MarkUpdatedAt.Equal(at.Add(2*time.Hour)) {
			t.Errorf("%s: the cycle with a new session: %+v\n%s", source, leg, c.report)
		}
		if logins := len(v.seen(func(h rsHit) bool { return h.Case == b.name && h.Login })); logins != map[string]int{"capital_pct": 0, "live": 1}[source] {
			t.Errorf("%s: %d logins", source, logins)
		}
	}

	t.Setenv("ROBINHOOD_PASSWORD", "")
	sc := rsStrategy("configured-no-credentials", "wheel", "SPY")
	sc.CapitalPct = 0.5
	b := v.book(t, sc, false, rsLeg("SPY", "put", "sell", "2026-12-18", 425))
	if c := b.run(&rsCycle{at: at, scene: good(at)}); !c.ok || !strings.Contains(b.legText(id), "source="+robinhoodMarkSourceModel) {
		t.Errorf("no credentials: ok=%v %s\n%s", c.ok, b.legText(id), c.report)
	}
}

func rsLegPriceSource(t *testing.T, v *rsVenue, good func(time.Time) *rsScene, at time.Time) {
	custom := func(id string) StrategyConfig {
		sc := rsStrategy(id, "wheel", "SPY")
		sc.Script = "shared_scripts/check_price.py"
		return sc
	}
	contractReads := func(name string) int {
		return len(v.seen(func(h rsHit) bool {
			return h.Case == name && (h.Kind == "options/contract" || h.Kind == "marketdata/options")
		}))
	}
	harvest := func(sc StrategyConfig) StrategyConfig {
		sc.ThetaHarvest = &ThetaHarvestConfig{Enabled: true, MinDTEClose: 90}
		return sc
	}
	for _, tc := range []struct {
		name, expiry, stored string
		sc                   StrategyConfig
	}{
		{"model_leg_of_a_go_strategy", "2027-01-16", robinhoodMarkSourceModel, harvest(rsStrategy("source-saturday", "wheel", "SPY"))},
		{"leg_with_no_source_of_a_go_strategy", "2027-01-16", "", harvest(rsStrategy("source-empty", "wheel", "SPY"))},
		{"new_leg_of_a_custom_script", at.AddDate(0, 0, 37).Format(time.DateOnly), "", harvest(custom("source-custom"))},
	} {
		leg := rsLeg("SPY", "put", "sell", tc.expiry, 425)
		leg.MarkSource = tc.stored
		if tc.stored == "" {
			leg.OpenedAt = at
		}
		b := v.book(t, tc.sc, true, leg)
		if tc.stored == "" {
			b.state().OptionPositions[leg.ID].MarkSource = ""
			b.env.saveAll()
			b.env = b.env.restart()
		}
		first := b.run(&rsCycle{at: at, scene: good(at), marks: true})
		if held := b.state().OptionPositions[leg.ID]; held.MarkError != "" || held.MarkSource != robinhoodMarkSourceModel || !held.MarkUpdatedAt.Equal(at) || !strings.Contains(first.report, "basis=quote") {
			t.Errorf("%s: %+v\n%s", tc.name, held, first.report)
		}
		second := at.Add(time.Hour)
		c := b.run(&rsCycle{at: second, scene: good(second), marks: true, harvest: true})
		if c.refresh.Marked != 1 || c.closed != 1 || b.state().OptionPositions[leg.ID] != nil {
			t.Errorf("%s: want a mark and a DTE exit: %+v, %d closed\n%s\n%s", tc.name, c.refresh, c.closed, c.log, c.report)
		}
		if reads := contractReads(b.name); reads != 0 {
			t.Errorf("%s: %d Robinhood contract reads", tc.name, reads)
		}
	}

	b := v.book(t, rsStrategy("source-quote", "wheel", "SPY"), true)
	if c := b.run(&rsCycle{at: at, scene: good(at)}); !c.ok || len(b.state().OptionPositions) != 1 {
		t.Fatalf("a quote entry: %s", c.log)
	}
	id := sortedOptionLegKeys(b.state().OptionPositions)[0]
	before, cash := b.legText(id), b.state().Cash
	later := at.Add(time.Hour)
	down := good(later)
	down.fault = rsReply("marketdata/options", "", 502, "")
	kept := func(what string, want string) {
		t.Helper()
		leg := b.state().OptionPositions[id]
		if now := b.legText(id); now != before || b.state().Cash != cash || !strings.Contains(before, "source="+robinhoodMarkSourceQuote) || !strings.Contains(leg.MarkError, want) {
			t.Errorf("%s: before %s, now %s, %q", what, before, now, leg.MarkError)
		}
	}
	b.run(&rsCycle{at: later, scene: down, marks: true})
	kept("a failed quote", "option quote unavailable")
	b.sc.CapitalPct = 0
	b.env.cfg.Strategies[0].CapitalPct = 0
	b.run(&rsCycle{at: later.Add(time.Hour), scene: good(later.Add(time.Hour)), marks: true})
	kept("a config with no quote basis", errOptionQuoteBasisGone.Error())

	next := at.Add(time.Hour)
	for _, tc := range []struct {
		name, source, want string
		quoted             bool
		first              func(*rsCycle)
	}{
		{"source-entry-quote", robinhoodMarkSourceQuote, errOptionQuoteBasisGone.Error(), true, func(c *rsCycle) { c.scene.fault = rsReply("chart", " 1d ", 502, "") }},
		{"source-entry-model", robinhoodMarkSourceModel, "", false, func(c *rsCycle) { c.blind = true }},
	} {
		b := v.book(t, rsStrategy(tc.name, "wheel", "SPY"), tc.quoted)
		c := &rsCycle{at: at, scene: good(at)}
		tc.first(c)
		b.run(c)
		legs := sortedOptionLegKeys(b.state().OptionPositions)
		if !c.ok || len(legs) != 1 {
			t.Errorf("%s: want one entry: %v\n%s", tc.name, legs, c.log)
			continue
		}
		id := legs[0]
		leg, before, reads := b.state().OptionPositions[id], b.legText(id), contractReads(tc.name)
		if leg.MarkError == "" || leg.MarkSource != tc.source || !leg.MarkUpdatedAt.IsZero() || leg.Action != "sell" {
			t.Errorf("%s: the entry with a failed mark: %+v", tc.name, leg)
		}
		b.sc.CapitalPct = 0.5
		if tc.quoted {
			b.sc.CapitalPct = 0
		} else {
			b.session = v.session(tc.name, true)
		}
		b.env.cfg.Strategies[0].CapitalPct = b.sc.CapitalPct
		c = b.run(&rsCycle{at: next, scene: good(next), marks: true})
		leg = b.state().OptionPositions[id]
		if !strings.Contains(leg.MarkError, tc.want) || leg.MarkSource != tc.source || contractReads(tc.name) != reads {
			t.Errorf("%s: the other basis: %+v\n%s", tc.name, leg, c.report)
		}
		if tc.quoted && b.legText(id) != before {
			t.Errorf("%s: before %s, now %s", tc.name, before, b.legText(id))
		}
		if !tc.quoted && (leg.MarkError != "" || !leg.MarkUpdatedAt.Equal(next) || !strings.Contains(c.report, "basis=quote")) {
			t.Errorf("%s: want a model mark on a quote config: %+v\n%s", tc.name, leg, c.report)
		}
	}
}
