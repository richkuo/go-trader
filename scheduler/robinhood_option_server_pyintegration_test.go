//go:build pyintegration

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"trading-scheduler/optionengine"
)

const (
	rsToken    = "stock-option-access"
	rsPageRows = 20
)

type rsRow struct {
	at          int64
	close, adj  float64
	missing     bool
	volume      float64
	openingMove float64
}

type rsEvent struct {
	at    int64
	ratio float64
}

type rsSeries struct {
	raw     []byte
	rows    []rsRow
	periods []yahooSpan
	events  []rsEvent
	zone    string
	quoted  time.Time
	current *yahooSpan
}

type rsContract struct {
	Ticker, Type, Expiry string
	Strike               float64
}

func (c rsContract) id() string {
	return fmt.Sprintf("%s_%s_%s_%g", c.Ticker, c.Expiry, c.Type, c.Strike)
}

type rsHit struct {
	Case, Kind, Detail string
	Go                 bool
	Login              bool
}

type rsScene struct {
	now      time.Time
	series   map[yahooSeries]*rsSeries
	price    map[string]float64
	expiries []string
	strikes  []float64
	quote    func(c rsContract) map[string]any
	logins   bool
	fault    func(hit rsHit, w http.ResponseWriter, r *http.Request) bool
}

type rsVenue struct {
	t      *testing.T
	srv    *httptest.Server
	mu     sync.Mutex
	scenes map[string]*rsScene
	hits   []rsHit
}

func newRSVenue(t *testing.T) *rsVenue {
	t.Helper()
	v := &rsVenue{t: t, scenes: map[string]*rsScene{}}
	v.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, inGo := strings.CutPrefix(r.URL.Path, "/go/")
		name, rest, _ := strings.Cut(strings.TrimPrefix(path, "/"), "/")
		v.serve(w, r, name, "/"+rest, v.srv.URL+"/go/"+name+"/"+robinhoodAPIHost, inGo || r.UserAgent() == yahooUserAgent)
	}))
	t.Cleanup(v.srv.Close)
	return v
}

func (v *rsVenue) scene(name string, scene *rsScene) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.scenes[name] = scene
}

func (v *rsVenue) seen(want func(rsHit) bool) []rsHit {
	v.mu.Lock()
	defer v.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(v.hits), func(h rsHit) bool { return !want(h) })
}

func (v *rsVenue) session(name string, quoted bool) *rhSession {
	s := newRHSession(newRHTestClient(v.srv.URL + "/go/" + name))
	if quoted {
		s.adopt(&rhToken{Type: "Bearer", Access: rsToken, Device: "stock-option-device"})
	}
	return s
}

func rsWrite(w http.ResponseWriter, value any) {
	encoder := json.NewEncoder(w)
	encoder.SetEscapeHTML(false)
	encoder.Encode(value)
}

func (v *rsVenue) serve(w http.ResponseWriter, r *http.Request, name, path, base string, inGo bool) {
	q := r.URL.Query()
	hit := rsHit{Case: name, Go: inGo}
	ticker, chart := strings.CutPrefix(path, yahooChartPath)
	api, venue := strings.CutPrefix(path, "/"+robinhoodAPIHost)
	switch {
	case chart:
		hit.Kind, hit.Detail = "chart", strings.TrimSpace(ticker+" "+q.Get("interval")+" "+q.Get("range"))
	case venue:
		hit.Kind, hit.Detail, hit.Login = strings.Trim(api, "/"), q.Encode(), api == "/oauth2/token/"
		if strings.HasPrefix(api, "/options/instruments/") && q.Get("strike_price") != "" {
			hit.Kind = "options/contract"
		}
	default:
		fmt.Fprint(w, "crumb")
		return
	}
	v.mu.Lock()
	v.hits = append(v.hits, hit)
	scene := v.scenes[name]
	v.mu.Unlock()
	switch {
	case scene == nil:
		v.t.Errorf("a request names the unknown case %q", name)
		w.WriteHeader(http.StatusTeapot)
	case scene.fault != nil && scene.fault(hit, w, r):
	case chart:
		scene.chart(w, ticker, q.Get("interval"), q.Get("range"), rsInt(q.Get("period1")), rsInt(q.Get("period2")))
	default:
		if r.Method != http.MethodGet && !hit.Login {
			v.t.Errorf("%s: an options read sent %s %s", name, r.Method, path)
		}
		if hit.Login && inGo && !scene.logins {
			v.t.Errorf("%s: an options read started a login", name)
		}
		if !inGo {
			base = "https://" + robinhoodAPIHost
		}
		if inGo && !hit.Login && r.Header.Get("Authorization") != "Bearer "+rsToken {
			v.t.Errorf("%s: %s has no session header", name, path)
		}
		scene.venue(w, api, r, base)
	}
}

func rsInt(text string) int64 {
	n, _ := strconv.ParseInt(text, 10, 64)
	return n
}

func (s *rsScene) chart(w http.ResponseWriter, ticker, interval, span string, from, to int64) {
	series := s.series[yahooSeries{ticker, interval}]
	if series == nil {
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `{"chart":{"result":null,"error":{"code":"Not Found","description":"No data found, symbol may be delisted"}}}`)
		return
	}
	if series.raw != nil && span != "" && span != yahooRanges[0].name {
		w.Write(series.raw)
		return
	}
	rows, events := series.rows, series.events
	switch {
	case to > 0:
		rows = slices.DeleteFunc(slices.Clone(rows), func(r rsRow) bool { return r.at < from || r.at >= to })
		events = slices.DeleteFunc(slices.Clone(events), func(e rsEvent) bool { return e.at < from || e.at >= to })
	case span == yahooRanges[0].name:
		rows, events = rows[max(0, len(rows)-1):], nil
	}
	columns := map[string][]any{"open": {}, "high": {}, "low": {}, "close": {}, "volume": {}}
	stamps, adjusted := []any{}, []any{}
	for _, row := range rows {
		cell := func(x float64) any {
			if row.missing {
				return nil
			}
			return x
		}
		stamps = append(stamps, row.at)
		adjusted = append(adjusted, cell(row.adj))
		for name, x := range map[string]float64{"open": row.close * (1 - row.openingMove), "high": row.close * 1.01, "low": row.close * 0.98, "close": row.close, "volume": row.volume} {
			columns[name] = append(columns[name], cell(x))
		}
	}
	zone := series.zone
	if zone == "" {
		zone = robinhoodStockZone
	}
	meta := map[string]any{"symbol": ticker, "currency": "USD", "instrumentType": "EQUITY", "exchangeTimezoneName": zone, "dataGranularity": interval,
		"validRanges": []string{"1d", "5d", "1mo", "3mo", "6mo", "1y", "2y", "5y", "10y", "ytd", "max"}}
	if n := len(series.rows); n > 0 {
		at, opens := series.quoted, series.rows[n-1].at
		sessions, _ := robinhoodOptionSessions()
		last := sessions.closing(civilDate(time.Unix(opens, 0).In(sessions.zone)))
		if at.IsZero() {
			at = s.now
			if last.Before(at) {
				at = last
			}
		}
		current := yahooSpan{opens, last.Unix()}
		if series.current != nil {
			current = *series.current
		}
		meta["currentTradingPeriod"] = map[string]any{"regular": map[string]any{"start": current.Start, "end": current.End, "timezone": "EST", "gmtoffset": -18000}}
		meta["regularMarketPrice"], meta["regularMarketTime"] = series.rows[n-1].close, at.Unix()
	}
	quote := map[string]any{"quote": []any{columns}}
	if interval == yahooIntervalDay {
		quote["adjclose"] = []any{map[string]any{"adjclose": adjusted}}
	} else {
		periods := []any{}
		for _, p := range series.periods {
			periods = append(periods, []any{map[string]any{"start": p.Start, "end": p.End, "timezone": "EST", "gmtoffset": -18000}})
		}
		meta["tradingPeriods"] = periods
	}
	result := map[string]any{"meta": meta, "timestamp": stamps, "indicators": quote}
	groups := map[string]map[string]any{}
	for _, e := range events {
		name, value := "splits", map[string]any{"date": e.at, "numerator": e.ratio, "denominator": 1.0, "splitRatio": fmt.Sprintf("%g:1", e.ratio)}
		if e.ratio == 0 {
			name, value = "dividends", map[string]any{"date": e.at, "amount": 1.25}
		}
		if groups[name] == nil {
			groups[name] = map[string]any{}
		}
		groups[name][fmt.Sprint(e.at)] = value
	}
	if len(groups) > 0 {
		result["events"] = groups
	}
	rsWrite(w, map[string]any{"chart": map[string]any{"error": nil, "result": []any{result}}})
}

func (s *rsScene) contracts(ticker string) []rsContract {
	var out []rsContract
	for _, expiry := range s.expiries {
		for _, optionType := range []string{"call", "put"} {
			for _, strike := range s.strikes {
				out = append(out, rsContract{ticker, optionType, expiry, strike})
			}
		}
	}
	return out
}

func rsRound(v float64, digits int) string { return strconv.FormatFloat(v, 'f', digits, 64) }

func rsQuote(now time.Time, spot float64) func(rsContract) map[string]any {
	return func(c rsContract) map[string]any {
		day, _ := time.Parse(time.DateOnly, c.Expiry)
		days := max(day.Sub(now).Hours()/24, 0.5)
		greeks := optionengine.PriceGreeks(spot, c.Strike, days, 0.31, c.Type)
		return map[string]any{"adjusted_mark_price": rsRound(math.Max(optionengine.Price(spot, c.Strike, days, 0.31, c.Type), 0.02), 6), "delta": rsRound(greeks.Delta, 6),
			"gamma": rsRound(greeks.Gamma, 6), "theta": rsRound(greeks.Theta, 6), "vega": rsRound(greeks.Vega, 6)}
	}
}

func (s *rsScene) venue(w http.ResponseWriter, path string, r *http.Request, base string) {
	q := r.URL.Query()
	link := func(c rsContract) string { return base + "/options/instruments/" + c.id() + "/" }
	row := func(c rsContract) map[string]any {
		return map[string]any{"id": c.id(), "url": link(c), "chain_id": "chain-" + c.Ticker, "chain_symbol": c.Ticker, "type": c.Type, "expiration_date": c.Expiry,
			"strike_price": rsRound(c.Strike, 4), "state": "active", "tradability": "tradable"}
	}
	list := func(rows ...any) {
		if rows == nil {
			rows = []any{}
		}
		rsWrite(w, map[string]any{"next": nil, "previous": nil, "results": rows})
	}
	var all []rsContract
	for ticker := range s.price {
		all = append(all, s.contracts(ticker)...)
	}
	named := func(id string) *rsContract {
		if i := slices.IndexFunc(all, func(c rsContract) bool { return c.id() == strings.Trim(id, "/") }); i >= 0 {
			return &all[i]
		}
		return nil
	}
	chain, chains := strings.CutPrefix(path, "/options/chains/")
	contract, one := strings.CutPrefix(path, "/options/instruments/")
	switch {
	case path == "/oauth2/token/":
		rsWrite(w, map[string]any{"access_token": rsToken, "token_type": "Bearer", "refresh_token": "stock-option-refresh", "expires_in": 86400, "scope": "internal"})
	case path == "/positions/":
		list()
	case path == "/accounts/":
		list(map[string]any{"crypto_buying_power": "200000", "url": base + "/accounts/a-1/", "account_number": "a-1"})
	case path == "/quotes/":
		ticker := q.Get("symbols")
		if price, ok := s.price[ticker]; ok {
			list(map[string]any{"symbol": ticker, "last_trade_price": rsRound(price-0.4, 4), "last_extended_hours_trade_price": rsRound(price, 4)})
			return
		}
		list(nil)
	case path == "/instruments/":
		ticker := q.Get("symbol")
		if _, ok := s.price[ticker]; ok {
			list(map[string]any{"symbol": ticker, "tradable_chain_id": "chain-" + ticker, "id": "stock-" + ticker})
			return
		}
		list()
	case chains && strings.HasPrefix(chain, "chain-"):
		rsWrite(w, map[string]any{"id": strings.Trim(chain, "/"), "symbol": strings.TrimPrefix(strings.Trim(chain, "/"), "chain-"), "expiration_dates": s.expiries})
	case path == "/options/instruments/":
		var found []any
		for _, c := range all {
			strike, _ := strconv.ParseFloat(q.Get("strike_price"), 64)
			if c.Ticker == q.Get("chain_symbol") && c.Expiry == q.Get("expiration_dates") && c.Type == q.Get("type") && (q.Get("strike_price") == "" || strike == c.Strike) {
				found = append(found, row(c))
			}
		}
		from := int(rsInt(q.Get("cursor")))
		to := min(from+rsPageRows, len(found))
		page := map[string]any{"next": nil, "previous": nil, "results": append([]any{}, found[min(from, to):to]...)}
		if to < len(found) {
			next := maps.Clone(q)
			next.Set("cursor", strconv.Itoa(to))
			page["next"] = base + path + "?" + next.Encode()
		}
		rsWrite(w, page)
	case one && named(contract) != nil:
		rsWrite(w, row(*named(contract)))
	case path == "/marketdata/options/":
		_, id, _ := strings.Cut(q.Get("instruments"), "/options/instruments/")
		c := named(id)
		if c == nil {
			list()
			return
		}
		reply := s.quote(*c)
		reply["instrument"], reply["instrument_id"] = link(*c), c.id()
		list(reply)
	default:
		w.WriteHeader(http.StatusNotImplemented)
	}
}

func rsZone(t *testing.T) *time.Location {
	t.Helper()
	zone, err := time.LoadLocation(robinhoodStockZone)
	if err != nil {
		t.Fatal(err)
	}
	return zone
}

func rsSessionsUntil(t *testing.T, now time.Time, count int) []time.Time {
	t.Helper()
	sessions, err := robinhoodOptionSessions()
	if err != nil {
		t.Fatal(err)
	}
	var out []time.Time
	for day := civilDate(now.In(sessions.zone)); len(out) < count; day = day.AddDate(0, 0, -1) {
		if sessions.open(day) && !rsOpening(sessions, day).After(now) {
			out = append(out, day)
		}
	}
	slices.Reverse(out)
	return out
}

func rsOpening(s *optionSessions, day time.Time) time.Time {
	return time.Date(day.Year(), day.Month(), day.Day(), 9, 30, 0, 0, s.zone)
}

func rsDaily(t *testing.T, now time.Time, closes ...float64) *rsSeries {
	t.Helper()
	sessions, _ := robinhoodOptionSessions()
	out := &rsSeries{}
	days := rsSessionsUntil(t, now, len(closes))
	for i, day := range days {
		adj := closes[i]
		if i < len(days)-2 {
			adj *= 0.995
		}
		out.rows = append(out.rows, rsRow{at: rsOpening(sessions, day).Unix(), close: closes[i], adj: adj, volume: 1000, openingMove: 0.002})
	}
	return out
}

func rsHours(t *testing.T, now time.Time, closes ...float64) *rsSeries {
	t.Helper()
	sessions, _ := robinhoodOptionSessions()
	out := &rsSeries{}
	var stamps []int64
	for _, day := range rsSessionsUntil(t, now, len(closes)) {
		open, end := rsOpening(sessions, day), sessions.closing(day)
		out.periods = append(out.periods, yahooSpan{open.Unix(), end.Unix()})
		for at := open; at.Before(end) && !at.After(now); at = at.Add(4 * time.Hour) {
			stamps = append(stamps, at.Unix())
		}
	}
	for i, at := range stamps[max(0, len(stamps)-len(closes)):] {
		out.rows = append(out.rows, rsRow{at: at, close: closes[i], adj: closes[i], volume: 500, openingMove: 0.001})
	}
	return out
}

func rsWalk(seed int64, count int, last float64) []float64 {
	rng := rand.New(rand.NewSource(seed))
	out := make([]float64, count)
	for i, price := count-1, last; i >= 0; i-- {
		out[i] = math.Round(price*100) / 100
		price *= math.Exp(rng.NormFloat64() * (0.012 + 0.009*math.Sin(float64(i)/9)))
	}
	return out
}

func rsRanked(t *testing.T, now time.Time, last float64, want func(rank float64) bool) *rsSeries {
	t.Helper()
	for seed := range int64(5000) {
		series := rsDaily(t, now, rsWalk(seed, 90, last)...)
		closes := make([]float64, len(series.rows))
		for i, row := range series.rows {
			closes[i] = row.adj
		}
		if vol := optionengine.MeasuredVolatility(closes, robinhoodVolatilityPeriods); vol.HasRank && want(vol.Rank) {
			return series
		}
	}
	t.Fatal("no daily series has the wanted rank")
	return nil
}

func rsRecorded(t *testing.T, file string) *rsSeries {
	t.Helper()
	index, err := rhYahooRecordings()
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range index.Recordings {
		if r.File != file+".json.gz" {
			continue
		}
		chart, err := parseYahooChart(r.body)
		if err != nil || chart.EventsErr != nil {
			t.Fatalf("%s: %v %v", file, err, chart)
		}
		out := &rsSeries{raw: r.body, periods: chart.Periods}
		for _, row := range chart.Rows {
			out.rows = append(out.rows, rsRow{at: row.At, close: row.Close, adj: row.Adjust, volume: row.Volume, openingMove: 1 - row.Open/row.Close})
		}
		for _, e := range chart.Events {
			ratio := e.Ratio
			if !e.Split {
				ratio = 0
			}
			out.events = append(out.events, rsEvent{e.At, ratio})
		}
		return out
	}
	t.Fatalf("no recording %s", file)
	return nil
}

func rsFridays(now time.Time, count int) []string {
	day, end := civilDate(now), now.AddDate(1, 0, 0)
	var out []string
	for ; len(out) < count && day.Before(end); day = day.AddDate(0, 0, 1) {
		if day.Weekday() == time.Friday && day.After(now) {
			if session, err := resolveRobinhoodSession(day.Format(time.DateOnly)); err == nil {
				out = append(out, session.Day.Format(time.DateOnly))
			}
		}
	}
	return out
}

func rsStrikes(spot float64) []float64 {
	var out []float64
	for strike := math.Floor(spot*0.6/2.5) * 2.5; strike < spot*1.4; strike += 2.5 {
		if strike > 0 {
			out = append(out, strike)
		}
	}
	return out
}
