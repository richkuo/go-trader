//go:build pyintegration

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"trading-scheduler/optionengine"
)

var rsCapturedAt = time.Date(2026, 12, 31, 16, 21, 55, 0, time.UTC)

type rsRun struct {
	id      string
	quoted  bool
	at      time.Time
	cfg     *Config
	state   *AppState
	feed    *marketFeedContext
	bundles []regimeBundleRequest
	session *rhSession
}

func (v *rsVenue) run(t *testing.T, name string, quoted bool, at time.Time, state *AppState, strategies ...StrategyConfig) *rsRun {
	t.Helper()
	if quoted {
		strategies = slices.Clone(strategies)
		for i := range strategies {
			strategies[i].CapitalPct = 0.5
		}
	}
	r := &rsRun{id: name, quoted: quoted, at: at, cfg: &Config{Strategies: strategies}, state: state, session: v.session(name, quoted)}
	return r.start(t, newYahooClient(v.srv.URL+"/"+name))
}

func (r *rsRun) start(t *testing.T, client *yahooClient) *rsRun {
	t.Helper()
	previousYahoo, previousSession := yahooVenue, robinhoodSession
	defer func() { yahooVenue, robinhoodSession = previousYahoo, previousSession }()
	client.budget.now = func() time.Time { return r.at }
	yahooVenue, robinhoodSession = client, r.session
	if err := bindTradingClock(t.Name(), func() time.Time { return r.at }); err != nil {
		t.Fatal(err)
	}
	defer unbindTradingClock(t.Name())
	var mu sync.RWMutex
	r.feed = &marketFeedContext{}
	r.bundles = collectRegimeBundleRequests(r.cfg.Strategies, nil)
	r.feed.startStockOptionReads(r.cfg.Strategies, r.cfg, r.state, &mu)
	r.feed.finishSpotCandles()
	return r
}

func (r *rsRun) regimes() (bundles []*RegimeBundle, errs []error) {
	runnable := map[regimeBundleKey]bool{}
	for i := range r.bundles {
		r.bundles[i].ClosedHistory, runnable[r.bundles[i].Key] = true, true
	}
	gen := globalRegimeStore.beginPopulation(r.at, nil, r.bundles, runnable)
	for _, req := range r.bundles {
		bundle, err := runRegimeBundleEngine(req, r.feed.bundleCycle(req.Key), r.at)
		bundles, errs = append(bundles, bundle), append(errs, err)
		if err != nil {
			bundle = &RegimeBundle{Key: req.Key, Err: err.Error(), At: r.at}
		}
		globalRegimeStore.set(bundle, gen)
	}
	globalRegimeStore.finish(gen)
	return bundles, errs
}

func rsState(strategies ...StrategyConfig) *AppState {
	state := &AppState{Strategies: map[string]*StrategyState{}}
	for _, sc := range strategies {
		state.Strategies[sc.ID] = NewStrategyState(sc)
		state.Strategies[sc.ID].Cash = 1e6
	}
	return state
}

func rsStrategy(id, name, ticker string) StrategyConfig {
	sc := ocSC(id, "robinhood", ticker)
	sc.Args[0] = name
	return sc
}

func rsLeg(ticker, optionType, action, expiry string, strike float64) *OptionPosition {
	id := fmt.Sprintf("%s-%s-%s-%g-%s", ticker, optionType, action, strike, expiry)
	leg := &OptionPosition{ID: id, TradePositionID: "tp-" + id, Underlying: ticker, OptionType: optionType, Strike: strike, Expiry: expiry, Action: action, Quantity: 1,
		ContractMultiplier: 100, EntryPremiumUSD: 500, CurrentValueUSD: 500, Greeks: OptGreeks{Delta: 0.3}, OpenedAt: time.Date(2026, 11, 2, 15, 0, 0, 0, time.UTC)}
	if action == "sell" {
		leg.CurrentValueUSD, leg.Greeks.Delta = -500, -0.2
	}
	return leg
}

func rsCredentials(t *testing.T) {
	t.Helper()
	for key, value := range map[string]string{"ROBINHOOD_USERNAME": "fixture-user", "ROBINHOOD_PASSWORD": "fixture-pass", "ROBINHOOD_TOTP_SECRET": "JBSWY3DPEHPK3PXP"} {
		t.Setenv(key, value)
	}
}

type rsReplay struct {
	rhYahooReplay
	Stdin string `json:"stdin"`
}

func (v *rsVenue) python(t *testing.T, quoted bool, cases []rsReplay) map[string]spotReplayResult {
	t.Helper()
	root := htfITRoot(t)
	request, err := json.Marshal(map[string]any{"server": v.srv.URL, "robinhood": v.srv.URL, "cases": cases})
	if err != nil {
		t.Fatal(err)
	}
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(filepath.Join(root, ".venv", "bin", "python3"), filepath.Join("shared_scripts", "testdata", "robinhood_yahoo", "reference.py"))
	cmd.Dir, cmd.Stdin = root, bytes.NewReader(request)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "YF_DISABLE_CURL_CFFI=1", "PYTHONDONTWRITEBYTECODE=1"}
	if quoted {
		folder := filepath.Join(home, robinhoodSessionDirName)
		if err := os.Mkdir(folder, 0o700); err != nil {
			t.Fatal(err)
		}
		cmd.Env = append(cmd.Env, "ROBINHOOD_USERNAME=fixture-user", "ROBINHOOD_PASSWORD=fixture-pass", "ROBINHOOD_TOTP_SECRET=JBSWY3DPEHPK3PXP", robinhoodSessionDirEnv+"="+folder)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	raw, err := cmd.Output()
	if err != nil {
		t.Fatalf("reference program: %v\n%s", err, stderr.String())
	}
	var got struct {
		Results []spotReplayResult `json:"results"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("reference output: %v", err)
	}
	out := map[string]spotReplayResult{}
	for _, r := range got.Results {
		out[r.ID] = r
	}
	return out
}

type rsPending struct {
	id     string
	quoted bool
	engine []byte
	bundle *RegimeBundle
	err    error
	req    regimeBundleRequest
	at     time.Time
	checks bool
	stated string
}

func rsFailures(raw []byte) (map[string]any, []string) {
	var doc map[string]any
	json.Unmarshal(raw, &doc)
	var out []string
	take := func(m map[string]any, key string) {
		if text, _ := m[key].(string); text != "" {
			out = append(out, text)
			delete(m, key)
		}
	}
	take(doc, "error")
	take(doc, "vol_metrics_error")
	legs, _ := doc["legs"].([]any)
	for _, leg := range legs {
		leg := leg.(map[string]any)
		take(leg, "reason")
		if leg["session_date"] == nil {
			delete(leg, "non_session_mapped")
		}
	}
	return doc, out
}

func rsDocumentDifferences(python, engine []byte) string {
	p, pythonTexts := rsFailures(python)
	g, engineTexts := rsFailures(engine)
	a, _ := json.Marshal(p)
	b, _ := json.Marshal(g)
	differences, _, err := optionDocumentDifferences(a, b)
	spot, _ := p["spot_price"].(float64)
	differences = slices.DeleteFunc(differences, func(d engineFieldDifference) bool {
		x, xerr := strconv.ParseFloat(d.Python, 64)
		y, yerr := strconv.ParseFloat(d.Go, 64)
		return strings.HasSuffix(d.Field, ".premium_usd") && xerr == nil && yerr == nil && math.Abs(x-y) <= optionCompareSpread*spot
	})
	if err != nil || len(differences) > 0 {
		return fmt.Sprint(differences, err)
	}
	if len(pythonTexts) != len(engineTexts) {
		return fmt.Sprintf("failures: Python %q, Go %q", pythonTexts, engineTexts)
	}
	for i, text := range pythonTexts {
		text, _, _ = strings.Cut(text, " calendar bounds ")
		if !strings.HasPrefix(engineTexts[i], text) {
			return fmt.Sprintf("failure %d: Python %q, Go %q", i, text, engineTexts[i])
		}
	}
	return ""
}

func rsOptionsMatchPython(t *testing.T) {
	rsCredentials(t)
	htfITRoot(t)
	previousStore := globalRegimeStore
	globalRegimeStore = &RegimeStore{}
	t.Cleanup(func() { globalRegimeStore = previousStore })
	v := newRSVenue(t)
	open := time.Date(2026, 11, 4, 16, 40, 0, 0, time.UTC)
	daily := func(at time.Time, last float64) *rsSeries { return rsDaily(t, at, rsWalk(11, 90, last)...) }
	cross := func(at time.Time, direction float64) *rsSeries {
		closes := make([]float64, 130)
		for i := range closes {
			closes[i] = 450 - direction*0.3*float64(i%7)
		}
		closes[len(closes)-1] = 450 * (1 + direction*0.09)
		return rsHours(t, at, closes...)
	}
	recorded := map[yahooSeries]*rsSeries{{"SPY", "1d"}: rsRecorded(t, "SPY_1d_90d"), {"SPY", "4h"}: rsRecorded(t, "SPY_4h_1y"),
		{"LTC", "1d"}: rsRecorded(t, "LTC_1d_90d"), {"LTC", "4h"}: rsRecorded(t, "LTC_4h_1y")}
	pair := func(day, hours *rsSeries) map[yahooSeries]*rsSeries {
		return map[yahooSeries]*rsSeries{{"SPY", "1d"}: day, {"SPY", "4h"}: hours}
	}
	between := func(low, high float64) func(float64) bool {
		return func(rank float64) bool { return rank > low && rank < high }
	}
	split := daily(rsCapturedAt, 700)
	sessions, _ := robinhoodOptionSessions()
	split.events = []rsEvent{{rsOpening(sessions, time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)).Unix(), 0}, {rsOpening(sessions, time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)).Unix(), 4}}
	unpaired := daily(open, 450)
	unpaired.rows = unpaired.rows[:len(unpaired.rows)-1]
	unpaired.events = []rsEvent{{rsOpening(sessions, civilDate(open)).Unix(), 0}}
	gaps := daily(open, 450)
	gaps.rows[30].missing, gaps.rows[31].missing = true, true
	short := daily(open, 450)
	short.rows = short.rows[len(short.rows)-12:]
	flat := rsDaily(t, open, slices.Repeat([]float64{450}, 40)...)
	fewHours := rsHours(t, open, rsWalk(3, 20, 450)...)
	scenes := []struct {
		name    string
		at      time.Time
		tickers []string
		series  map[yahooSeries]*rsSeries
	}{
		{"recorded", rsCapturedAt, []string{"SPY", "LTC", "ZZZZZX"}, recorded},
		{"rank_high", open, []string{"SPY"}, pair(rsRanked(t, open, 450, between(76, 101)), cross(open, 1))},
		{"rank_low", open, []string{"SPY"}, pair(rsRanked(t, open, 97.4, between(-1, 24)), cross(open, -1))},
		{"rank_middle", open, []string{"SPY"}, pair(rsRanked(t, open, 512, between(35, 65)), cross(open, 0))},
		{"short_history", open, []string{"SPY"}, pair(short, fewHours)},
		{"flat_history", open, []string{"SPY"}, pair(flat, cross(open, 1))},
		{"event_without_a_row", open, []string{"SPY"}, pair(unpaired, cross(open, 1))},
		{"blank_rows", open, []string{"SPY"}, pair(gaps, cross(open, -1))},
		{"split", rsCapturedAt, []string{"SPY"}, pair(split, cross(rsCapturedAt, 1))},
	}
	pending := []rsPending{}
	replays := map[bool][]rsReplay{}
	add := func(p rsPending, name, script string, args []string, stdin string) {
		pending = append(pending, p)
		replays[p.quoted] = append(replays[p.quoted], rsReplay{rhYahooReplay{p.id, name, script, args, p.at.UnixMilli()}, stdin})
	}
	seen := map[string]int{}
	for _, scene := range scenes {
		for _, quoted := range []bool{false, true} {
			basis := map[bool]string{false: "model", true: "quote"}[quoted]
			name := scene.name + "-" + basis
			prices := map[string]float64{}
			spot := 0.0
			for _, ticker := range scene.tickers {
				if s := scene.series[yahooSeries{ticker, "1d"}]; s != nil {
					prices[ticker] = s.rows[len(s.rows)-1].close + 0.37
					spot = max(spot, prices[ticker])
				}
			}
			v.scene(name, &rsScene{now: scene.at, series: scene.series, price: prices, expiries: append(rsFridays(scene.at, 14), "2026-11-20"), strikes: rsStrikes(spot), quote: rsQuote(scene.at, spot)})
			var strategies []StrategyConfig
			state := &AppState{Strategies: map[string]*StrategyState{}}
			for _, ticker := range scene.tickers {
				for _, strategy := range optionengine.Strategies() {
					for _, book := range []string{"empty", "stock", "one", "sold_call", "full"} {
						if ticker != "SPY" && book != "empty" && strategy != "wheel" || scene.name != "recorded" && book != "empty" && (strategy != "wheel" || book == "full") {
							continue
						}
						sc := rsStrategy(strings.Join([]string{name, ticker, strategy, book}, ":"), strategy, ticker)
						s := NewStrategyState(sc)
						near, far := "2027-01-15", "2027-02-19"
						step := 5.0
						if spot < 100 {
							step = 2.5
						}
						at := func(share float64) float64 { return float64(int(spot*share/step)) * step }
						switch book {
						case "stock", "sold_call":
							s.Positions[ticker] = &Position{Symbol: ticker, Side: "long", Quantity: 100, InitialQuantity: 100, AvgCost: spot, TradePositionID: "held"}
							if book == "sold_call" {
								s.OptionPositions["c"] = rsLeg(ticker, "call", "sell", near, at(1.1))
							}
						case "one":
							s.OptionPositions["p"] = rsLeg(ticker, "put", "sell", near, at(0.9))
						case "full":
							for i, share := range []float64{0.8, 0.9, 1.1, 1.2} {
								s.OptionPositions[fmt.Sprint(i)] = rsLeg(ticker, []string{"put", "call"}[i/2], []string{"buy", "sell"}[i%2], []string{near, far}[i%2], at(share))
							}
						}
						if scene.name == "split" {
							for _, leg := range s.OptionPositions {
								leg.OpenedAt = rsOpening(sessions, time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC))
							}
						}
						if scene.name == "split" && strategy == "wheel" && book == "one" {
							s.OptionPositions["split"] = rsLeg(ticker, "put", "sell", "2026-12-24", at(1))
						}
						state.Strategies[sc.ID] = s
						strategies = append(strategies, sc)
					}
				}
			}
			run := v.run(t, name, quoted, scene.at, state, strategies...)
			bundles, errs := run.regimes()
			for i, req := range run.bundles {
				if got := regimeBundleEngine(req, strategies, nil, nil); got != strategyEngineGo {
					t.Fatalf("%s: the bundle %s runs on %s", name, req.Key, got)
				}
				add(rsPending{id: name + " regime " + req.Key.Symbol, quoted: quoted, bundle: bundles[i], err: errs[i], req: req, at: scene.at}, name, "check_regime", regimeBundleCheckArgs(req), "")
			}
			for _, sc := range strategies {
				s := state.Strategies[sc.ID]
				positions, err := EncodeAllPositionsJSON(s.Platform, s.OptionPositions, s.Positions)
				if err != nil {
					t.Fatal(err)
				}
				raw, _, err := runRobinhoodOptionsEngineCheck(sc, positions, run.feed.stocks)
				if err != nil {
					t.Fatalf("%s: %v", sc.ID, err)
				}
				args, err := optionsCheckScriptArgs(sc, scene.at)
				if err != nil {
					t.Fatal(err)
				}
				add(rsPending{id: sc.ID, quoted: quoted, engine: raw, at: scene.at, checks: true, stated: strings.Split(sc.ID, ":")[2]}, name, "check_options", args, positions)
				if reqs := collectOptionLegRequests(s, sc.Platform, scene.at); len(reqs) > 0 {
					stdin, err := optionMarksRequest(sc.Platform, reqs, scene.at, false)
					if err != nil {
						t.Fatal(err)
					}
					add(rsPending{id: sc.ID + " marks", quoted: quoted, engine: rsMarks(t, run.feed.stocks, sc.ID, reqs, scene.at), at: scene.at}, name, "fetch_option_marks", []string{"--platform=robinhood"}, string(stdin))
				}
			}
		}
	}

	nflx := rsRecorded(t, "NFLX_1d_2025-11-07_2025-11-22")
	window := rsRecorded(t, "SPY_1d_2026-12-14_2026-12-29")
	recordedDays := rsRecorded(t, "SPY_1d_90d")
	recordedDays.raw = nil
	for _, m := range []struct {
		name string
		at   time.Time
		legs []*OptionPosition
		day  *rsSeries
		want string
	}{
		{"before_the_early_close", time.Date(2026, 12, 24, 17, 59, 30, 0, time.UTC), []*OptionPosition{rsLeg("SPY", "call", "sell", "2026-12-24", 690), rsLeg("SPY", "call", "buy", "2026-12-25", 690), rsLeg("SPY", "call", "buy", "2026-12-26", 690)}, recordedDays, "mark mark mark"},
		{"after_the_early_close", time.Date(2026, 12, 24, 18, 0, 0, 0, time.UTC), []*OptionPosition{rsLeg("SPY", "put", "sell", "2026-12-24", 690), rsLeg("SPY", "call", "buy", "2026-12-25", 690)}, recordedDays, "pending pending"},
		{"at_the_read_boundary", time.Date(2026, 12, 24, 19, 0, 0, 0, time.UTC), []*OptionPosition{rsLeg("SPY", "put", "sell", "2026-12-24", 690)}, recordedDays, "settled"},
		{"holiday_saturday_and_far_expiry", rsCapturedAt, []*OptionPosition{rsLeg("SPY", "put", "sell", "2026-12-25", 690), rsLeg("SPY", "put", "sell", "2026-12-24", 690), rsLeg("SPY", "put", "sell", "2026-12-26", 690),
			rsLeg("SPY", "put", "sell", "2099-01-16", 690)}, recordedDays, "settled settled settled error"},
		{"recorded_window", time.Date(2026, 12, 28, 23, 0, 0, 0, time.UTC), []*OptionPosition{rsLeg("SPY", "put", "sell", "2026-12-17", 690), rsLeg("SPY", "put", "sell", "2026-12-18", 690), rsLeg("SPY", "call", "sell", "2026-12-28", 690)}, window, "settled settled settled"},
		{"split_after_the_expiry", time.Date(2025, 11, 20, 22, 0, 0, 0, time.UTC), []*OptionPosition{rsLeg("NFLX", "put", "sell", "2025-11-14", 1100)}, nflx, "pending"},
		{"expiry_on_the_split_day", time.Date(2025, 11, 20, 22, 0, 0, 0, time.UTC), []*OptionPosition{rsLeg("NFLX", "put", "sell", "2025-11-17", 110)}, nflx, "settled"},
	} {
		for _, quoted := range []bool{false, true} {
			name := m.name + map[bool]string{false: "-model", true: "-quote"}[quoted]
			ticker := m.legs[0].Underlying
			series := map[yahooSeries]*rsSeries{{ticker, "1d"}: m.day}
			if !strings.Contains(m.want, "mark") {
				series[yahooSeries{ticker, "4h"}] = nil
			} else {
				trimmed := *m.day
				trimmed.rows = slices.DeleteFunc(slices.Clone(m.day.rows), func(r rsRow) bool { return r.at >= m.at.Unix() })
				series[yahooSeries{ticker, "1d"}] = &trimmed
			}
			v.scene(name, &rsScene{now: m.at, series: series, price: map[string]float64{ticker: 691}, expiries: []string{"2026-12-24", "2026-12-25", "2026-12-26"}, strikes: []float64{690}, quote: rsQuote(m.at, 691)})
			sc := rsStrategy(name, "wheel", ticker)
			sc.Script = "shared_scripts/custom_options_check.py"
			state := rsState(sc)
			for _, leg := range m.legs {
				leg.MarkSource = map[bool]string{false: robinhoodMarkSourceModel, true: robinhoodMarkSourceQuote}[quoted]
				state.Strategies[sc.ID].OptionPositions[leg.ID] = leg
			}
			run := v.run(t, name, quoted, m.at, state, sc)
			reqs := collectOptionLegRequests(state.Strategies[sc.ID], sc.Platform, m.at)
			stdin, err := optionMarksRequest(sc.Platform, reqs, m.at, false)
			if err != nil {
				t.Fatal(err)
			}
			raw := rsMarks(t, run.feed.stocks, sc.ID, reqs, m.at)
			var doc rhMarksDocument
			if err := json.Unmarshal(raw, &doc); err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, leg := range doc.Legs {
				got = append(got, leg.Status)
			}
			if strings.Join(got, " ") != m.want {
				t.Errorf("%s: %v, want %s\n%s", name, got, m.want, raw)
			}
			add(rsPending{id: name, quoted: quoted, engine: raw, at: m.at}, name, "fetch_option_marks", []string{"--platform=robinhood"}, string(stdin))
		}
	}

	var python [2]map[string]spotReplayResult
	var work sync.WaitGroup
	for i, quoted := range []bool{false, true} {
		work.Go(func() { python[i] = v.python(t, quoted, replays[quoted]) })
	}
	work.Wait()
	for _, p := range pending {
		reply := python[map[bool]int{false: 0, true: 1}[p.quoted]][p.id]
		switch {
		case p.engine == nil && p.err != nil:
			if reply.failure() == "" {
				t.Errorf("%s: only Go refuses the bundle: %v", p.id, p.err)
			}
			seen["refused bundle"]++
		case p.engine == nil:
			if got := compareSpotBundle(p.req, p.bundle, nil, reply, p.at); got.verdict != compareVerdictEqual {
				t.Errorf("%s: %+v\n%s", p.id, got, reply.Stderr)
			}
			if p.bundle.History == nil || !strings.Contains(fmt.Sprintf("%+v", *p.bundle.History), robinhoodStockClosedGap) {
				t.Errorf("%s: the closed history has no session gap: %+v", p.id, p.bundle.History)
			}
			seen["bundle"]++
		default:
			if why := rsDocumentDifferences([]byte(reply.Stdout), p.engine); why != "" {
				t.Errorf("%s: %s\nGo     %s\nPython %s\n%s", p.id, why, p.engine, reply.Stdout, reply.Stderr)
			}
			var result OptionsResult
			if !p.checks {
				seen["marks"]++
			} else if json.Unmarshal(p.engine, &result); result.Error != "" {
				seen["refused check: "+strings.SplitN(result.Error, ":", 2)[0]]++
			} else {
				seen["check"]++
				if len(result.Actions) > 0 {
					seen[strings.TrimSpace("entry "+p.stated+map[bool]string{true: " quoted"}[p.quoted])]++
				}
			}
		}
	}
	for _, name := range optionengine.Strategies() {
		if seen["entry "+name] == 0 || seen["entry "+name+" quoted"] == 0 {
			t.Errorf("%s has no entry on one basis: %v", name, seen)
		}
	}
	for _, hit := range v.seen(func(h rsHit) bool { return h.Go && strings.HasSuffix(h.Case, "-model") }) {
		if hit.Kind != "chart" {
			t.Errorf("%s: a process with no session sent %+v", hit.Case, hit)
		}
	}
	counts := map[string]int{}
	for _, hit := range v.seen(func(h rsHit) bool { return h.Go }) {
		if key := fmt.Sprintf("%s %s %s", hit.Case, hit.Kind, hit.Detail); hit.Kind == "chart" && !strings.HasSuffix(hit.Detail, " 1d") || hit.Kind != "chart" {
			if counts[key]++; counts[key] == 2 {
				t.Errorf("Go sent a request twice: %s", key)
			}
		}
	}
	t.Logf("compared: %v", seen)
}

func rsMarks(t *testing.T, plan *stockOptionPlan, id string, reqs []optionLegRequest, at time.Time) []byte {
	t.Helper()
	doc := rhMarksDocument{Contract: optionMarksContract, Platform: "robinhood", PremiumUnit: optionPremiumUnitUnderlying, Legs: []rhMarkLeg{}}
	for _, req := range reqs {
		doc.Legs = append(doc.Legs, plan.reader(id).legView(stockOptionView{plan: plan}, req).markLeg(req, at))
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	replies, decoded := robinhoodEnginePricer{plan, id}.Refresh(reqs, at), []optionLegReply(nil)
	if decoded, err = decodeRobinhoodOptionMarks(raw, reqs); err != nil || fmt.Sprint(rsReplies(replies)) != fmt.Sprint(rsReplies(decoded)) {
		t.Errorf("%s: the pricer returned %v, and its document holds %v: %v", id, rsReplies(replies), rsReplies(decoded), err)
	}
	return raw
}

func rsReplies(replies []optionLegReply) []string {
	var out []string
	for _, r := range replies {
		out = append(out, ibReplyText(r, r))
	}
	return out
}
