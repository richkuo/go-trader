package main

import (
	"encoding/json"
	"fmt"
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
)

type bnRequest struct {
	Path   string
	Query  string
	Symbol string
	Agent  string
	At     time.Time
}

func (r bnRequest) fromGo() bool { return strings.HasPrefix(r.Agent, "Go-http-client") }

type bnVenue struct {
	srv *httptest.Server

	mu       sync.Mutex
	markets  []map[string]any
	last     map[string]string
	limit    int
	used     string
	candles  map[string][][]any
	requests []bnRequest
	fault    func(r bnRequest, w http.ResponseWriter) bool
}

func newBNVenue(t *testing.T) *bnVenue {
	t.Helper()
	v := &bnVenue{last: map[string]string{}, limit: 6000, candles: map[string][][]any{}}
	v.srv = httptest.NewServer(http.HandlerFunc(v.serve))
	t.Cleanup(v.srv.Close)
	return v
}

func (v *bnVenue) set(f func()) {
	v.mu.Lock()
	defer v.mu.Unlock()
	f()
}

func (v *bnVenue) market(base, quote, status, last string) {
	v.set(func() {
		id := base + quote
		for _, m := range v.markets {
			if m["symbol"] == id {
				v.last[id] = last
				return
			}
		}
		v.markets = append(v.markets, map[string]any{"symbol": id, "status": status, "baseAsset": base, "quoteAsset": quote,
			"baseAssetPrecision": 8, "quotePrecision": 8, "filters": []any{}, "permissions": []any{}})
		v.last[id] = last
	})
}

func (v *bnVenue) serve(w http.ResponseWriter, r *http.Request) {
	req := bnRequest{Path: r.URL.Path, Query: r.URL.RawQuery, Symbol: r.URL.Query().Get("symbol"), Agent: r.UserAgent(), At: time.Now()}
	v.mu.Lock()
	v.requests = append(v.requests, req)
	fault, used, limit := v.fault, v.used, v.limit
	last, listed := v.last[req.Symbol]
	markets, _ := json.Marshal(v.markets)
	series, recorded := v.candles[req.Symbol+"|"+r.URL.Query().Get("interval")]
	v.mu.Unlock()
	if used != "" {
		w.Header().Set("X-MBX-USED-WEIGHT-1M", used)
	}
	if fault != nil && fault(req, w) {
		return
	}
	switch {
	case req.Path == "/api/v3/exchangeInfo":
		fmt.Fprintf(w, `{"timezone":"UTC","rateLimits":[{"rateLimitType":"ORDERS","interval":"SECOND","intervalNum":10,"limit":7},{"rateLimitType":"REQUEST_WEIGHT","interval":"MINUTE","intervalNum":1,"limit":%d}],"symbols":%s}`, limit, markets)
	case req.Path == "/api/v3/ticker/24hr" && listed:
		if last != "" {
			last = `,"lastPrice":` + last
		}
		fmt.Fprintf(w, `{"symbol":%q,"bidQty":"1.0"%s}`, req.Symbol, last)
	case req.Path == "/api/v3/klines" && recorded:
		n, err := strconv.Atoi(r.URL.Query().Get("limit"))
		if err != nil || n > len(series) {
			n = len(series)
		}
		if start, err := strconv.ParseInt(r.URL.Query().Get("startTime"), 10, 64); err == nil {
			series = slices.DeleteFunc(slices.Clone(series), func(row []any) bool { at, ok := row[0].(int64); return ok && at < start })
			series = series[:min(n, len(series))]
		} else {
			series = series[len(series)-n:]
		}
		_ = json.NewEncoder(w).Encode(series)
	case req.Path == "/api/v3/klines":
		now := time.Now().Truncate(time.Hour)
		rows := make([][]any, 0, 200)
		for i := 199; i >= 0; i-- {
			rows = append(rows, []any{now.Add(-time.Duration(i) * time.Hour).UnixMilli(), "100", "101", "99", "100", "5"})
		}
		_ = json.NewEncoder(w).Encode(rows)
	default:
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `{"code":-1121,"msg":"Invalid symbol."}`)
	}
}

func (v *bnVenue) series(id, interval string, rows [][]any) {
	v.set(func() { v.candles[id+"|"+interval] = rows })
}

func bnSeries(seed int64, interval string, now time.Time, count int, price float64) [][]any {
	step := candleBoundaryMs(0, interval, 1)
	rng := rand.New(rand.NewSource(seed))
	last := now.UnixMilli() / step * step
	text := func(v float64) string { return strconv.FormatFloat(v, 'f', 5, 64) }
	rows := make([][]any, 0, count)
	drift := rng.Float64()*0.002 - 0.001
	for i := range count {
		open := price
		price *= math.Exp(drift + rng.NormFloat64()*0.008 + 0.01*math.Sin(float64(i)/17))
		high, low := math.Max(open, price)*(1+rng.Float64()*0.004), math.Min(open, price)*(1-rng.Float64()*0.004)
		at := last - int64(count-1-i)*step
		volume := text(math.Exp(rng.NormFloat64() + 5))
		rows = append(rows, []any{at, text(open), text(high), text(low), text(price), volume, at + step - 1, "1.0", 9, "0.5", "0.5", "0"})
	}
	return rows
}

func (v *bnVenue) goRequests() []bnRequest {
	v.mu.Lock()
	defer v.mu.Unlock()
	var out []bnRequest
	for _, r := range v.requests {
		if r.fromGo() {
			out = append(out, r)
		}
	}
	return out
}

func bnStatus(code int, headers ...string) func(bnRequest, http.ResponseWriter) bool {
	return func(r bnRequest, w http.ResponseWriter) bool {
		if !r.fromGo() {
			return false
		}
		for i := 0; i+1 < len(headers); i += 2 {
			w.Header().Set(headers[i], headers[i+1])
		}
		w.WriteHeader(code)
		return true
	}
}

func useBinanceUSReads(t *testing.T, mode, url string) *binanceUSClient {
	t.Helper()
	prevVenue, prevSel, prevLog := binanceUSVenue, binanceUSReadSelectionState.Load(), logChanges
	binanceUSVenue, logChanges = newBinanceUSClient(url), &logChangeGate{}
	publishBinanceUSReadSelection(&Config{BinanceUSClient: &BinanceUSClientConfig{Reads: mode}})
	t.Cleanup(func() {
		binanceUSVenue, logChanges = prevVenue, prevLog
		binanceUSReadSelectionState.Store(prevSel)
	})
	return binanceUSVenue
}
