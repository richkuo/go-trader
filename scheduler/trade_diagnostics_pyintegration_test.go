//go:build pyintegration

package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

type tdSaved struct {
	Status, Timeframe string
	Metrics           [5]sql.NullFloat64
}

func (s tdSaved) empty() bool {
	return !slices.ContainsFunc(s.Metrics[:], func(v sql.NullFloat64) bool { return v.Valid })
}

func tdRead(t *testing.T, db *sql.DB, where string, args ...any) tdSaved {
	t.Helper()
	var s tdSaved
	err := db.QueryRow(`SELECT metrics_status, timeframe, mfe_price, mae_price, favorable_pct, adverse_pct, capture_ratio FROM trade_diagnostics WHERE `+where, args...).
		Scan(&s.Status, &s.Timeframe, &s.Metrics[0], &s.Metrics[1], &s.Metrics[2], &s.Metrics[3], &s.Metrics[4])
	if err != nil && err != sql.ErrNoRows {
		t.Fatal(err)
	}
	return s
}

type tdBench struct {
	t           *testing.T
	store       *StateStore
	w           *tradeDiagnosticsWorker
	entry, exit float64
}

func newTDBench(t *testing.T) *tdBench {
	t.Helper()
	store := singleFileStore(openTestDB(t))
	return &tdBench{t: t, store: store, w: newTradeDiagnosticsWorker(FetchUICandles, store.UpdateTradeDiagnosticsMetrics), entry: 100, exit: 101}
}

func (b *tdBench) save(sc StrategyConfig, symbol string, opened, closed time.Time) tdSaved {
	b.t.Helper()
	b.w.UpdateStrategies([]StrategyConfig{sc})
	row := TradeDiagnosticsRow{StrategyID: sc.ID, PositionID: "p", Symbol: symbol, Side: "long", EntryPrice: b.entry, ExitPrice: b.exit, Quantity: 1,
		OpenedAt: opened, ClosedAt: closed, MetricsStatus: diagMetricsPending}
	if err := b.store.InsertTradeDiagnostics(&row); err != nil {
		b.t.Fatal(err)
	}
	b.w.process(row)
	saved := tdRead(b.t, b.store.primary().db, "rowid = ?", row.RowID)
	if (saved.Status == diagMetricsOK) == saved.empty() {
		b.t.Errorf("%s %s: status %s with metrics %v", sc.ID, symbol, saved.Status, saved.Metrics)
	}
	return saved
}

func tdSpot(platform, symbol, timeframe, mode string) StrategyConfig {
	return StrategyConfig{ID: "td-" + platform, Platform: platform, Type: "spot", Args: []string{"hold", symbol, timeframe, "--mode=" + mode}}
}

func tdUseYahoo(t *testing.T, client *yahooClient) {
	t.Helper()
	previous := yahooVenue
	yahooVenue = client
	t.Cleanup(func() { yahooVenue = previous })
}

func tdYahooRows(interval string, count int) [][]any {
	step := yahooIntervalMs[interval]
	last := time.Now().UnixMilli() / step * step
	rows := make([][]any, count)
	for i := range rows {
		px := 100 + math.Sin(float64(i)/7)
		rows[i] = []any{last - int64(count-1-i)*step, px, px + 0.5, px - 0.5, px + 0.1, 10.0}
	}
	return rows
}

func tdMetricsMatchPython(t *testing.T) {
	b := newTDBench(t)
	b.entry, b.exit = 49500, 49800
	server := newRHYahooServer(t)
	at := rhYahooCapturedAt
	type window struct {
		timeframe, mode string
		opened, closed  time.Time
	}
	windows := []window{
		{"1h", "live", at.Add(-60*time.Hour + 4*time.Minute), at.Add(-30 * time.Hour)},
		{"1h", "paper", at.Add(-9 * time.Hour), at.Truncate(time.Hour)},
		{"4h", "paper", at.Add(-90 * time.Hour), at.Add(-time.Hour)},
		{"30m", "paper", at.Add(-40 * time.Hour), at.Add(-3 * time.Hour)},
		{"90m", "paper", at.Add(-40 * time.Hour), at.Add(-3 * time.Hour)},
		{"1d", "paper", at.Add(-20 * 24 * time.Hour), at.Add(-26 * time.Hour)},
		{"1w", "paper", at.Add(-60 * 24 * time.Hour), at},
		{"1M", "paper", at.Add(-200 * 24 * time.Hour), at.Add(-40 * 24 * time.Hour)},
		{"1mo", "paper", at.Add(-200 * 24 * time.Hour), at},
	}
	var replays []rhYahooReplay
	saved := make([]tdSaved, len(windows))
	opens := make([]int64, len(windows))
	for i, c := range windows {
		id := fmt.Sprintf("td-%d", i)
		client := newYahooClient(server.scene(id, rhYahooScene{now: at, interval: yahooRequestInterval(robinhoodTimeframes[c.timeframe].Yahoo)}))
		client.budget.now = func() time.Time { return at }
		tdUseYahoo(t, client)
		saved[i] = b.save(tdSpot("robinhood", "BTC", c.timeframe, c.mode), "BTC", c.opened, c.closed)
		w, err := newDiagnosticsWindow("robinhood", c.timeframe, c.opened, at)
		if err != nil {
			t.Fatal(err)
		}
		opens[i] = w.opens[0]
		replays = append(replays, rhYahooReplay{id, id, "candles", []string{"BTC", c.timeframe, strconv.Itoa(len(w.opens))}, at.UnixMilli()})
	}
	python := rhYahooPython(t, server.srv.URL, replays)
	for i, c := range windows {
		var reply struct {
			Rows [][]float64 `json:"rows"`
		}
		if err := json.Unmarshal([]byte(python[replays[i].ID].Stdout), &reply); err != nil {
			t.Fatalf("%s: %v\n%s", c.timeframe, err, python[replays[i].ID].Stderr)
		}
		var candles []UICandle
		for _, r := range reply.Rows {
			if at := int64(r[0]); at >= opens[i] && at <= c.closed.UnixMilli() {
				candles = append(candles, UICandle{Time: at / 1000, Open: r[1], High: r[2], Low: r[3], Close: r[4], Volume: r[5]})
			}
		}
		m, ok := computeTradeQuality(candles, "long", b.entry, b.exit)
		got := saved[i].Metrics
		if want := [4]float64{m.MFEPrice, m.MAEPrice, m.FavorablePct, m.AdversePct}; !ok || saved[i].Status != diagMetricsOK || saved[i].Timeframe != c.timeframe ||
			want != [4]float64{got[0].Float64, got[1].Float64, got[2].Float64, got[3].Float64} || (m.CaptureRatio != nil) != got[4].Valid || m.CaptureRatio != nil && *m.CaptureRatio != got[4].Float64 {
			t.Errorf("Robinhood %s: Go saved %+v, Python gives %+v from %d candles\n%s", c.timeframe, saved[i], m, len(candles), python[replays[i].ID].Stderr)
		}
	}
	if n := server.seen(func(h rhYahooHit) bool { return h.Go }); n != len(windows) {
		t.Errorf("%d Go requests for %d Robinhood rows", n, len(windows))
	}

	b.entry, b.exit = 100, 101
	t.Chdir(htfITRoot(t))
	v := newBNVenue(t)
	v.market("A", "USDT", "TRADING", `"100"`)
	now := time.Now().UTC()
	hour := now.Truncate(time.Hour)
	v.series("AUSDT", "1h", bnSeries(7, "1h", now, 1500, 100))
	v.series("AUSDT", "4h", bnSeries(8, "4h", now, 300, 100))
	bnPythonEnv(t, v)
	for _, c := range []struct {
		timeframe      string
		opened, closed time.Time
	}{
		{"1h", hour.Add(-1300*time.Hour + 17*time.Minute), hour.Add(-20*time.Hour + 41*time.Minute)},
		{"1h", hour.Add(-9 * time.Hour), hour.Add(-2 * time.Hour)},
		{"1h", now.Add(-time.Minute), now},
		{"4h", hour.Add(-80 * time.Hour), hour.Add(-7 * time.Hour)},
	} {
		saved := map[string]tdSaved{}
		sent := map[string]int{}
		for _, mode := range []string{binanceUSReadsGo, binanceUSReadsPython} {
			useBinanceUSReads(t, mode, v.srv.URL).budget.setTradingDemand(0)
			before := len(bnCandleRequests(v))
			saved[mode] = b.save(tdSpot("binanceus", "A/USDT", c.timeframe, "paper"), "A/USDT", c.opened, c.closed)
			sent[mode] = len(bnCandleRequests(v)) - before
		}
		if got := saved[binanceUSReadsGo]; got.Status != diagMetricsOK || got != saved[binanceUSReadsPython] {
			t.Errorf("Binance US %s %s to %s: Go saved %+v, Python saved %+v", c.timeframe, c.opened, c.closed, got, saved[binanceUSReadsPython])
		}
		if c.closed.Sub(c.opened) > 1000*time.Hour && sent[binanceUSReadsGo] != 2 {
			t.Errorf("the long Binance US window used %d Go pages, want 2", sent[binanceUSReadsGo])
		}
	}
}

func tdWindowFaults(t *testing.T) {
	server := newRHYahooServer(t)
	t.Chdir(htfITRoot(t))
	now := time.Now().UTC()
	hour := now.Truncate(time.Hour)
	opened, closed := hour.Add(-8*time.Hour+9*time.Minute), hour.Add(-3*time.Hour+20*time.Minute)
	b := newTDBench(t)
	at := func(rows [][]any, h int) int { return len(rows) - 1 + h }
	drop := func(h int) func([][]any) [][]any {
		return func(rows [][]any) [][]any { return slices.Delete(rows, at(rows, h), at(rows, h)+1) }
	}
	set := func(h, column int, value any) func([][]any) [][]any {
		return func(rows [][]any) [][]any { rows[at(rows, h)][column] = value; return rows }
	}
	move := func(h int, ms int64) func([][]any) [][]any {
		return func(rows [][]any) [][]any {
			rows[at(rows, h)][0] = rows[at(rows, h)][0].(int64) + ms
			return rows
		}
	}
	repeat := func(h int) func([][]any) [][]any {
		return func(rows [][]any) [][]any { return slices.Insert(rows, at(rows, h), slices.Clone(rows[at(rows, h)])) }
	}
	keep := func(rows [][]any) [][]any { return rows }

	v := newBNVenue(t)
	v.market("A", "USDT", "TRADING", `"100"`)
	bnPythonEnv(t, v)
	sc := tdSpot("binanceus", "A/USDT", "1h", "paper")
	for _, c := range []struct {
		name, want string
		edit       func([][]any) [][]any
		python     string
	}{
		{"complete", diagMetricsOK, keep, diagMetricsOK},
		{"missing outside the window", diagMetricsOK, drop(-9), ""},
		{"first missing", diagMetricsWindowUncovered, drop(-8), diagMetricsWindowUncovered},
		{"interior missing", diagMetricsWindowUncovered, drop(-5), diagMetricsWindowUncovered},
		{"last missing", diagMetricsWindowUncovered, drop(-3), diagMetricsWindowUncovered},
		{"repeated", diagMetricsWindowUncovered, repeat(-5), diagMetricsWindowUncovered},
		{"off the grid", diagMetricsWindowUncovered, move(-5, 60_000), diagMetricsWindowUncovered},
		{"off the grid by milliseconds", diagMetricsWindowUncovered, move(-5, 250), diagMetricsWindowUncovered},
		{"zero low", diagMetricsWindowUncovered, set(-5, 3, "0"), diagMetricsWindowUncovered},
		{"high under close", diagMetricsWindowUncovered, set(-5, 2, "1"), ""},
		{"negative volume", diagMetricsWindowUncovered, set(-5, 5, "-1"), ""},
		{"unreadable price", diagMetricsWindowUncovered, set(-5, 2, "x"), ""},
		{"unreadable opening time", diagMetricsFetchFailed, set(-5, 0, "x"), ""},
		{"no rows", diagMetricsNoCandles, func([][]any) [][]any { return [][]any{} }, diagMetricsNoCandles},
		{"only newer rows", diagMetricsWindowUncovered, func(rows [][]any) [][]any { return rows[len(rows)-2:] }, diagMetricsNoCandles},
	} {
		v.series("AUSDT", "1h", c.edit(bnSeries(3, "1h", now, 60, 100)))
		useBinanceUSReads(t, binanceUSReadsGo, v.srv.URL).budget.setTradingDemand(0)
		if got := b.save(sc, "A/USDT", opened, closed); got.Status != c.want {
			t.Errorf("Binance US Go, %s: %+v, want %s", c.name, got, c.want)
		}
		if c.python != "" {
			useBinanceUSReads(t, binanceUSReadsPython, v.srv.URL)
			if got := b.save(sc, "A/USDT", opened, closed); got.Status != c.python {
				t.Errorf("Binance US Python, %s: %+v, want %s", c.name, got, c.python)
			}
		}
	}

	v.series("AUSDT", "1M", [][]any{})
	client := useBinanceUSReads(t, binanceUSReadsGo, v.srv.URL)
	client.budget.setTradingDemand(0)
	month := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	var months [][]any
	for i := -5; i <= 0; i++ {
		months = append(months, []any{month.AddDate(0, i, 0).UnixMilli(), "100", "103", "98", "101", "5"})
	}
	v.series("AUSDT", "1M", months)
	for _, c := range []struct {
		timeframe, symbol, want string
		opened, closed          time.Time
		requests                int
	}{
		{"1M", "A/USDT", diagMetricsOK, month.AddDate(0, -4, 9), month.AddDate(0, -1, 3), 1},
		{"1mo", "A/USDT", diagMetricsWindowUncovered, opened, closed, 0},
		{"3d", "A/USDT", diagMetricsWindowUncovered, opened, closed, 0},
		{"1H", "A/USDT", diagMetricsWindowUncovered, opened, closed, 0},
		{"1h", "A/USDT", diagMetricsWindowUncovered, closed.Add(-1498 * time.Hour), closed, 0},
		{"1h", "B/USDT", diagMetricsBadInputs, opened, closed, 0},
		{"1h", "A/USDT", diagMetricsBadInputs, opened, opened.Add(-2 * time.Hour), 0},
	} {
		before := len(bnCandleRequests(v))
		got := b.save(tdSpot("binanceus", "A/USDT", c.timeframe, "paper"), c.symbol, c.opened, c.closed)
		if sent := len(bnCandleRequests(v)) - before; got.Status != c.want || got.Timeframe != c.timeframe || sent != c.requests {
			t.Errorf("Binance US %s %s from %s: %+v after %d requests, want %s after %d", c.symbol, c.timeframe, c.opened, got, sent, c.want, c.requests)
		}
	}
	useBinanceUSReads(t, binanceUSReadsPython, v.srv.URL)
	if got := b.save(tdSpot("binanceus", "A/USDT", "1M", "paper"), "A/USDT", month.AddDate(0, -4, 9), month); got.Status != diagMetricsFetchFailed {
		t.Errorf("Binance US 1M through Python: %+v", got)
	}

	quarter := now.Truncate(15 * time.Minute)
	for i, c := range []struct {
		name, timeframe, want string
		edit                  func([][]any) [][]any
		opened, closed        time.Time
	}{
		{"complete", "1h", diagMetricsOK, keep, opened, closed},
		{"first missing", "1h", diagMetricsWindowUncovered, drop(-8), opened, closed},
		{"interior missing", "1h", diagMetricsWindowUncovered, drop(-5), opened, closed},
		{"last missing", "1h", diagMetricsWindowUncovered, drop(-3), opened, closed},
		{"repeated", "1h", diagMetricsWindowUncovered, repeat(-5), opened, closed},
		{"repeated outside the window", "1h", diagMetricsOK, repeat(-20), opened, closed},
		{"off the grid", "1h", diagMetricsFetchFailed, move(-5, 60_000), opened, closed},
		{"no price", "1h", diagMetricsWindowUncovered, set(-5, 4, "x"), opened, closed},
		{"high under close", "1h", diagMetricsWindowUncovered, set(-5, 2, 1.0), opened, closed},
		{"missing hour inside 4h", "4h", diagMetricsWindowUncovered, drop(-20), hour.Add(-40 * time.Hour), hour.Add(-10 * time.Hour)},
		{"complete 30m", "30m", diagMetricsOK, keep, quarter.Add(-9 * time.Hour), quarter.Add(-2 * time.Hour)},
		{"missing quarter inside 30m", "30m", diagMetricsWindowUncovered, drop(-20), quarter.Add(-9 * time.Hour), quarter.Add(-2 * time.Hour)},
		{"repeated quarter inside 30m", "30m", diagMetricsWindowUncovered, repeat(-20), quarter.Add(-9 * time.Hour), quarter.Add(-2 * time.Hour)},
		{"invalid quarter inside 30m", "30m", diagMetricsWindowUncovered, set(-20, 1, "x"), quarter.Add(-9 * time.Hour), quarter.Add(-2 * time.Hour)},
		{"older than the source", "1m", diagMetricsWindowUncovered, keep, now.Add(-9*24*time.Hour - time.Hour), now.Add(-9 * 24 * time.Hour)},
		{"no rows past the source limit", "1m", diagMetricsWindowUncovered, func([][]any) [][]any { return nil }, now.Add(-9*24*time.Hour - time.Hour), now.Add(-9 * 24 * time.Hour)},
		{"no rows", "1h", diagMetricsNoCandles, func([][]any) [][]any { return nil }, opened, closed},
	} {
		tdUseYahoo(t, newYahooClient(server.scene(fmt.Sprintf("fault-%d", i), rhYahooScene{fixture: func(_, interval string) [][]any { return c.edit(tdYahooRows(interval, 900)) }})))
		if got := b.save(tdSpot("robinhood", "BTC", c.timeframe, "paper"), "BTC", c.opened, c.closed); got.Status != c.want || got.Timeframe != c.timeframe {
			t.Errorf("Robinhood %s, %s: %+v, want %s", c.timeframe, c.name, got, c.want)
		}
	}
}

func tdRequestFaults(t *testing.T) {
	server := newRHYahooServer(t)
	t.Chdir(htfITRoot(t))
	now := time.Now().UTC()
	hour := now.Truncate(time.Hour)
	opened, closed := hour.Add(-30*time.Hour), hour.Add(-3*time.Hour)
	b := newTDBench(t)
	v := newBNVenue(t)
	v.market("A", "USDT", "TRADING", `"100"`)
	rows := bnSeries(5, "1h", now, 60, 100)
	v.series("AUSDT", "1h", rows)
	launches := bnPythonEnv(t, v)
	sc := tdSpot("binanceus", "A/USDT", "1h", "paper")
	klines := func(reply func(from int64, w http.ResponseWriter)) func(bnRequest, http.ResponseWriter) bool {
		return func(r bnRequest, w http.ResponseWriter) bool {
			if r.Path != "/api/v3/klines" {
				return false
			}
			q, _ := http.NewRequest(http.MethodGet, "/?"+r.Query, nil)
			from, _ := strconv.ParseInt(q.URL.Query().Get("startTime"), 10, 64)
			reply(from, w)
			return true
		}
	}
	one := func(from int64, w http.ResponseWriter) {
		for _, row := range rows {
			if row[0].(int64) >= from {
				_ = json.NewEncoder(w).Encode([][]any{row})
				return
			}
		}
		fmt.Fprint(w, "[]")
	}
	release := make(chan struct{})
	defer close(release)
	for _, c := range []struct {
		name     string
		fault    func(bnRequest, http.ResponseWriter) bool
		requests int
		paused   bool
	}{
		{"one row for each of 28 pages", klines(one), 1 + hlDiagnosticsMaxPages, false},
		{"a page that does not advance", klines(func(_ int64, w http.ResponseWriter) { _ = json.NewEncoder(w).Encode(rows[:3]) }), 2, false},
		{"status 500", klines(func(_ int64, w http.ResponseWriter) { w.WriteHeader(500) }), 2, false},
		{"no reply", klines(func(int64, http.ResponseWriter) { <-release }), 2, false},
		{"no market list", func(r bnRequest, w http.ResponseWriter) bool { w.WriteHeader(503); return true }, 1, false},
		{"status 429", klines(func(_ int64, w http.ResponseWriter) { w.Header().Set("Retry-After", "60"); w.WriteHeader(429) }), 2, true},
		{"status 418", klines(func(_ int64, w http.ResponseWriter) { w.WriteHeader(418) }), 2, true},
	} {
		client := useBinanceUSReads(t, binanceUSReadsGo, v.srv.URL)
		client.budget.setTradingDemand(0)
		client.requestTimeout = 400 * time.Millisecond
		v.set(func() { v.fault = c.fault })
		before := len(v.goRequests())
		if got := b.save(sc, "A/USDT", opened, closed); got.Status != diagMetricsFetchFailed {
			t.Errorf("%s: %+v", c.name, got)
		}
		if n := len(v.goRequests()) - before; n != c.requests {
			t.Errorf("%s: %d requests, want %d", c.name, n, c.requests)
		}
		v.set(func() { v.fault = nil })
		if !c.paused {
			continue
		}
		before = len(v.goRequests())
		got := b.save(sc, "A/USDT", opened, closed)
		prices, _ := currentBinanceUSReadSelection().FetchPrices([]string{"A/USDT"}, venueRequestTrading)
		if n := len(v.goRequests()) - before; got.Status != diagMetricsFetchFailed || len(prices) != 0 || n != 0 {
			t.Errorf("%s: during the pause diagnostics saved %+v, trading read %v, %d requests left", c.name, got, prices, n)
		}
	}
	v.set(func() { v.fault = nil })

	for _, c := range []struct {
		name   string
		set    func(*binanceUSClient)
		used   string
		want   string
		prices int
	}{
		{"no published demand", func(*binanceUSClient) {}, "", diagMetricsFetchFailed, 1},
		{"demand above the limit", func(c *binanceUSClient) { c.budget.setTradingDemand(7000) }, "", diagMetricsFetchFailed, 1},
		{"weight used near the demand", func(c *binanceUSClient) { c.budget.setTradingDemand(4000) }, "2000", diagMetricsFetchFailed, 1},
		{"weight used under the demand", func(c *binanceUSClient) { c.budget.setTradingDemand(4000) }, "1900", diagMetricsOK, 1},
		{"half of the limit used", func(c *binanceUSClient) { c.budget.setTradingDemand(0) }, "3000", diagMetricsFetchFailed, 1},
	} {
		client := useBinanceUSReads(t, binanceUSReadsGo, v.srv.URL)
		c.set(client)
		v.set(func() { v.used = c.used })
		if prices, err := currentBinanceUSReadSelection().FetchPrices([]string{"A/USDT"}, venueRequestTrading); err != nil || len(prices) != 1 {
			t.Fatalf("%s: trading read %v, %v", c.name, prices, err)
		}
		if got := b.save(sc, "A/USDT", opened, closed); got.Status != c.want {
			t.Errorf("%s: %+v, want %s", c.name, got, c.want)
		}
		prices, _ := currentBinanceUSReadSelection().FetchPrices([]string{"A/USDT"}, venueRequestTrading)
		if _, err := client.klines(t.Context(), "AUSDT", "1h", 50); err != nil || len(prices) != c.prices {
			t.Errorf("%s: after the diagnostics request trading read %v and candles %v", c.name, prices, err)
		}
	}
	v.set(func() { v.used = "" })

	for _, c := range []struct {
		name         string
		tradingFirst bool
		lists        int
	}{{"a held diagnostics list load", false, 2}, {"a held trading list load", true, 1}} {
		client := useBinanceUSReads(t, binanceUSReadsGo, v.srv.URL)
		client.budget.setTradingDemand(0)
		held, free := make(chan struct{}), make(chan struct{})
		lists := 0
		v.set(func() {
			v.fault = func(r bnRequest, _ http.ResponseWriter) bool {
				if r.Path != binanceUSMarketsPath {
					return false
				}
				first := false
				v.set(func() { lists++; first = lists == 1 })
				if first {
					close(held)
					<-free
				}
				return false
			}
		})
		saved, priced := make(chan tdSaved, 1), make(chan int, 1)
		diagnose := func() { saved <- b.save(sc, "A/USDT", opened, closed) }
		trade := func() {
			prices, _ := currentBinanceUSReadSelection().FetchPrices([]string{"A/USDT"}, venueRequestTrading)
			priced <- len(prices)
		}
		if c.tradingFirst {
			go trade()
			<-held
			go diagnose()
			select {
			case got := <-saved:
				t.Errorf("%s: diagnostics did not join the load: %+v", c.name, got)
			case <-time.After(300 * time.Millisecond):
			}
			close(free)
			if n := <-priced; n != 1 {
				t.Errorf("%s: trading read %d prices", c.name, n)
			}
		} else {
			go diagnose()
			<-held
			trade()
			if n := <-priced; n != 1 || len(saved) != 0 {
				t.Errorf("%s: trading read %d prices, diagnostics ended %d times before its reply", c.name, n, len(saved))
			}
			close(free)
		}
		if got := <-saved; got.Status != diagMetricsOK {
			t.Errorf("%s: %+v", c.name, got)
		}
		v.set(func() {
			v.fault = nil
			if lists != c.lists {
				t.Errorf("%s: %d market list requests, want %d", c.name, lists, c.lists)
			}
		})
	}
	if _, all := bnPriceLaunches(t, launches); all != 0 {
		t.Errorf("the Go reader started Python %d times", all)
	}

	for name, code := range map[string]int{"yahoo-500": 500, "yahoo-429": 429, "yahoo-timeout": 0} {
		client := newYahooClient(server.scene(name, rhYahooScene{fault: func(w http.ResponseWriter, _ *http.Request) bool {
			if code == 0 {
				<-release
				return true
			}
			w.WriteHeader(code)
			return true
		}}))
		client.requestTimeout = 300 * time.Millisecond
		tdUseYahoo(t, client)
		want := 2
		if code == 429 {
			want = 1
		}
		for range 2 {
			if got := b.save(tdSpot("robinhood", "BTC", "1h", "paper"), "BTC", opened, closed); got.Status != diagMetricsFetchFailed {
				t.Errorf("%s: %+v", name, got)
			}
		}
		if code == 429 {
			if _, err := client.chart(t.Context(), yahooAsk{Ticker: "BTC-USD", Interval: "1h", Range: "1mo"}); err == nil {
				t.Errorf("%s: a trading read left during the pause", name)
			}
		}
		if n := server.seen(func(h rhYahooHit) bool { return h.Case == name }); n != want {
			t.Errorf("%s: %d requests for two rows, want %d", name, n, want)
		}
	}
}

func tdRangeEvidence(t *testing.T) {
	root, dir := htfITRoot(t), t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "shared_scripts"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, ".venv"), filepath.Join(dir, ".venv")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, uiCandlesScript), []byte("print(open('reply.json').read())\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	b := newTDBench(t)
	hour := time.Now().UTC().Truncate(time.Hour)
	opened, closed := hour.Add(-6*time.Hour), hour.Add(-2*time.Hour)
	useBinanceUSReads(t, binanceUSReadsPython, "http://127.0.0.1:9")
	useHLReads(t, hlReadsPython, "http://127.0.0.1:9", "http://127.0.0.1:9")
	binance := tdSpot("binanceus", "A/USDT", "1h", "paper")
	tdUseYahoo(t, newYahooClient("http://127.0.0.1:9"))
	stock := StrategyConfig{ID: "td-stock", Platform: "robinhood", Type: "options", Args: []string{"covered_call", "SPY", "--platform=robinhood", "--mode=paper"}}
	okx := StrategyConfig{ID: "td-okx", Platform: "okx", Type: "perps", Args: []string{"hold", "BTC", "1h", "--mode=paper"}}
	perps := StrategyConfig{ID: "td-hl", Platform: "hyperliquid", Type: "perps", Args: []string{"hold", "BTC", "1h", "--mode=paper"}}
	var candles []UICandle
	for at := opened; !at.After(closed); at = at.Add(time.Hour) {
		candles = append(candles, UICandle{Time: at.Unix(), Open: 100, High: 102, Low: 99, Close: 101, Volume: 1})
	}
	with := func(edits ...any) map[string]any {
		out := map[string]any{"supported": true, "requests": 1, "truncated": false, "stalled": false, "instrument": "A/USDT", "from_ms": opened.UnixMilli(), "to_ms": closed.UnixMilli(), "timestamp": "open", "invalid_rows": 0}
		for i := 0; i < len(edits); i += 2 {
			if edits[i+1] == nil {
				delete(out, edits[i].(string))
			} else {
				out[edits[i].(string)] = edits[i+1]
			}
		}
		return out
	}
	for _, c := range []struct {
		name     string
		sc       StrategyConfig
		evidence any
		want     string
	}{
		{"complete", binance, with(), diagMetricsOK},
		{"truncated", binance, with("truncated", true), diagMetricsFetchFailed},
		{"stalled", binance, with("stalled", true), diagMetricsFetchFailed},
		{"no range", binance, nil, diagMetricsFetchFailed},
		{"a list", binance, []any{}, diagMetricsFetchFailed},
		{"no truncated flag", binance, with("truncated", nil), diagMetricsFetchFailed},
		{"a text flag", binance, with("stalled", "false"), diagMetricsFetchFailed},
		{"unsupported", binance, with("supported", false), diagMetricsFetchFailed},
		{"another start", binance, with("from_ms", opened.UnixMilli()+1), diagMetricsFetchFailed},
		{"no end", binance, with("to_ms", nil), diagMetricsFetchFailed},
		{"unverified times", binance, with("timestamp", "unverified"), diagMetricsFetchFailed},
		{"another instrument", binance, with("instrument", "B/USDT"), diagMetricsFetchFailed},
		{"no invalid count", binance, with("invalid_rows", nil), diagMetricsFetchFailed},
		{"an invalid row", binance, with("invalid_rows", 1), diagMetricsWindowUncovered},
		{"Robinhood stock of a covered call", stock, with("supported", false, "timestamp", "unverified"), diagMetricsOK},
		{"OKX without a range", okx, nil, diagMetricsOK},
		{"OKX stalled", okx, with("stalled", true), diagMetricsFetchFailed},
		{"Hyperliquid truncated", perps, with("truncated", true), diagMetricsFetchFailed},
		{"Hyperliquid complete", perps, with("instrument", "BTC"), diagMetricsOK},
	} {
		reply := map[string]any{"source": "stub", "candles": candles}
		if c.evidence != nil {
			reply["range"] = c.evidence
		}
		blob, err := json.Marshal(reply)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile("reply.json", blob, 0o600); err != nil {
			t.Fatal(err)
		}
		if got := b.save(c.sc, c.sc.Args[1], opened, closed); got.Status != c.want {
			t.Errorf("%s: %+v, want %s", c.name, got, c.want)
		}
	}
}

func tdCandleLaunches(t *testing.T, f *bnDaemonFixture, probe bool) []string {
	t.Helper()
	blob, err := os.ReadFile(f.launches)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var out []string
	for _, line := range strings.Split(string(blob), "\n") {
		if strings.Contains(line, "fetch_candles.py") && strings.Contains(line, "--probe-only") == probe {
			out = append(out, line)
		}
	}
	return out
}

func tdProbes(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, reads, hl string
		strategies      []map[string]any
		want            []string
	}{
		{"go only", "go", "go", []map[string]any{rhYahooEntry("rh", "hold", "BTC", "1h", nil), bnStrategy("bn", "hold", "A/USDT", map[string]any{"strategy_engine": ""}), poPerps("hl", "BTC")}, nil},
		{"covered call", "go", "go", []map[string]any{rhYahooEntry("rh", "covered_call", "SPY", "1h", map[string]any{"type": "options", "script": optionsCheckScript,
			"args": []any{"covered_call", "SPY", "--platform=robinhood", "--mode=paper"}, "allow_no_edge": true})}, []string{"--type=options"}},
		{"Hyperliquid rollback", "go", "python", []map[string]any{rhYahooEntry("rh", "hold", "BTC", "1h", nil), poPerps("hl", "BTC")}, []string{"--platform=binanceus"}},
		{"Binance US proxy hold", "", "go", []map[string]any{bnStrategy("bn", "hold", "A/USDT", map[string]any{"strategy_engine": ""})}, []string{"--platform=binanceus"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newBNDaemonFixture(t)
			f.writeChecks(c.reads, nil, c.strategies...)
			f.editConfig(func(doc map[string]any) {
				doc["hyperliquid_client"] = map[string]any{"reads": c.hl}
				if c.reads == "" {
					delete(doc, "binanceus_client")
				}
			})
			if c.reads == "" {
				f.env = append(f.env, binanceUSTestURLEnv+"=http://venue.invalid")
			}
			out, code := f.command("probe", "--config", f.cfgPath)
			got := tdCandleLaunches(t, f, true)
			if code != 0 || len(got) != len(c.want) {
				t.Fatalf("exit %d, candle probes %v, want %v\n%s", code, got, c.want, out)
			}
			for i, want := range c.want {
				if !strings.Contains(got[i], want) {
					t.Errorf("candle probe %s, want %s", got[i], want)
				}
			}
		})
	}
}

func tdDaemon(t *testing.T) {
	t.Parallel()
	if left := time.Until(time.Now().Truncate(time.Hour).Add(time.Hour)); left < 30*time.Second {
		time.Sleep(left + time.Second)
	}
	f, _ := rhYahooDaemon(t)
	refuse := filepath.Join(f.dir, "refuse-candles")
	f.env = append(f.env, "BN_TEST_REFUSE_CANDLES="+refuse)
	full := func(extra map[string]any) map[string]any {
		out := map[string]any{"strategy_engine": "", "close_strategy": map[string]any{"name": "tiered_tp_pct", "params": map[string]any{"tp_tiers": []any{map[string]any{"profit_pct": 0.05, "close_fraction": 1.0}}}}}
		for k, v := range extra {
			out[k] = v
		}
		return out
	}
	flat := func(base string, last float64) {
		rows := bnSeries(11, "1h", time.Now(), 1400, 100)
		for i, row := range rows {
			px := 100.0
			if i == len(rows)-1 {
				px = last
			}
			for k, v := range []float64{px, px + 0.2, px - 0.2, px} {
				row[k+1] = strconv.FormatFloat(v, 'f', 2, 64)
			}
		}
		f.v.market(base, "USDT", "TRADING", strconv.Quote(strconv.FormatFloat(last, 'f', 2, 64)))
		f.v.series(base+"USDT", "1h", rows)
	}
	strategies := []map[string]any{rhYahooEntry("rh-eth", "hold", "ETH", "4h", full(nil))}
	long := map[string]string{"rh-eth": "ETH"}
	for _, base := range []string{"A", "B", "C", "D", "E"} {
		flat(base, 100)
		id := "bn-" + strings.ToLower(base)
		strategies = append(strategies, bnStrategy(id, "hold", base+"/USDT", full(nil)))
		long[id] = base + "/USDT"
	}
	write := func(reads string) {
		f.writeChecks(reads, nil, strategies...)
		f.peerPartition("rh-eth")
		f.editConfig(func(doc map[string]any) { doc["interval_seconds"] = 1 })
	}
	write("go")
	cfg := f.seedLongs(long)
	env := openEntryTestEnv(t, cfg)
	env.strat("bn-b").Positions["B/USDT"].OpenedAt = time.Now().UTC().Add(-1200 * time.Hour).Truncate(time.Second)
	env.saveAll()
	env.store.Close()
	saved := func(id string, where ...string) tdSaved {
		file := "state.db"
		if id == "rh-eth" {
			file = "peer.db"
		}
		db, err := sql.Open("sqlite", "file:"+filepath.Join(f.dir, file)+"?mode=ro&_pragma=busy_timeout(5000)")
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		return tdRead(t, db, "strategy_id LIKE ? "+strings.Join(where, " "), "%"+id)
	}
	d := f.start()
	waitStatus := func(id, want string) tdSaved {
		t.Helper()
		var got tdSaved
		d.waitLog(id+" saves "+want, 60*time.Second, func(string) bool { got = saved(id); return got.Status == want })
		return got
	}
	cycles := func() int { return strings.Count(d.output(), "=== Cycle ") }
	reload := func(reads, line string) {
		t.Helper()
		write(reads)
		seen := strings.Count(d.output(), line)
		if err := d.cmd.Process.Signal(syscall.SIGHUP); err != nil {
			t.Fatal(err)
		}
		d.waitLog("the reload to "+reads, 30*time.Second, func(out string) bool { return strings.Count(out, line) > seen })
	}

	if got := waitStatus("rh-eth", diagMetricsOK); got.Timeframe != "4h" || got.Metrics[0].Float64 != 120.2 {
		t.Errorf("the Robinhood row: %+v", got)
	}
	flat("A", 120)
	if got := waitStatus("bn-a", diagMetricsOK); got.Timeframe != "1h" || got.Metrics[0].Float64 != 120.2 || got.Metrics[1].Float64 != 99.8 {
		t.Errorf("the Binance US row: %+v", got)
	}
	if a, b := saved("rh-eth", "AND rowid = 1"), saved("bn-a", "AND rowid = 1"); a.Status != diagMetricsOK || b.Status != diagMetricsOK || a == b {
		t.Errorf("the rows with the same identifier in the two files: %+v and %+v", a, b)
	}
	if probes, runs := tdCandleLaunches(t, f, true), tdCandleLaunches(t, f, false); len(probes)+len(runs) != 0 {
		t.Errorf("Go diagnostics started the candle script: %v %v", probes, runs)
	}

	pages, free := make(chan struct{}, 4), make(chan struct{})
	f.v.set(func() {
		f.v.fault = func(r bnRequest, _ http.ResponseWriter) bool {
			if r.Path == "/api/v3/klines" && r.Symbol == "BUSDT" && strings.Contains(r.Query, "startTime=") {
				pages <- struct{}{}
				<-free
			}
			return false
		}
	})
	flat("B", 120)
	<-pages
	flat("C", 120)
	waitStatus("bn-c", diagMetricsPending)
	n := cycles()
	d.waitLog("a cycle beside the held diagnostics page", 8*time.Second, func(string) bool { return cycles() > n+1 })
	if got := saved("bn-b"); got.Status != diagMetricsPending {
		t.Errorf("the held row ended early: %+v", got)
	}
	free <- struct{}{}
	<-pages
	reload("python", "Config reload applied")
	close(free)
	waitStatus("bn-b", diagMetricsOK)
	waitStatus("bn-c", diagMetricsOK)
	if probes, runs := tdCandleLaunches(t, f, true), tdCandleLaunches(t, f, false); len(probes) != 1 || len(runs) != 1 || !strings.Contains(runs[0], "C/USDT") {
		t.Errorf("after the reload: candle probes %v, candle runs %v", probes, runs)
	}

	reload("go", "Config reload applied")
	if err := os.WriteFile(refuse, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	before := bnGetStatus(t, d.port).Client
	reload("python", "the required Python check failed: shared_scripts/fetch_candles.py candles:")
	if after := bnGetStatus(t, d.port).Client; after.Effective != "go" || after.Generation != before.Generation {
		t.Errorf("a failed probe changed the reader from %+v to %+v", before, after)
	}
	flat("D", 120)
	waitStatus("bn-d", diagMetricsOK)
	if runs := tdCandleLaunches(t, f, false); len(runs) != 1 {
		t.Errorf("the refused reload started the candle script: %v", runs)
	}

	f.v.set(func() {
		f.v.fault = func(r bnRequest, w http.ResponseWriter) bool {
			if r.Path != "/api/v3/klines" || !strings.Contains(r.Query, "startTime=") {
				return false
			}
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(http.StatusTooManyRequests)
			return true
		}
	})
	flat("E", 120)
	waitStatus("bn-e", diagMetricsFetchFailed)
	limited := time.Now()
	n = cycles()
	d.waitLog("a pass during the pause", 30*time.Second, func(out string) bool { return cycles() > n })
	for _, r := range f.v.goRequests() {
		if r.At.After(limited) {
			t.Errorf("a request left during the pause: %+v", r)
			break
		}
	}
	d.stop()
	demand := binanceUSTradingDemand(cfg, nil, buildPricePlan(cfg.Strategies, nil, binanceUSReadSelection{}))
	var sent []bnRequest
	for _, r := range f.v.goRequests() {
		if strings.Contains(r.Query, "startTime=") {
			continue
		}
		for range map[bool]int{true: binanceUSMarketsWeight, false: 1}[r.Path == binanceUSMarketsPath] {
			sent = append(sent, r)
		}
		for r.At.Sub(sent[0].At) >= venueBudgetWindow {
			sent = sent[1:]
		}
		if len(sent) > demand {
			t.Errorf("trading sent weight %d in one minute, above the reserved %d", len(sent), demand)
			break
		}
	}
	if t.Failed() {
		t.Logf("%s", d.output())
	}
}
