//go:build pyintegration

package main

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type rhYahooRecording struct {
	File     string `json:"file"`
	Ticker   string `json:"ticker"`
	Interval string `json:"interval"`
	Range    string `json:"range"`
	Status   int    `json:"status"`
	SHA256   string `json:"sha256"`
	body     []byte
}

type rhYahooOp struct {
	Op       string `json:"op"`
	Ticker   string `json:"ticker"`
	Interval string `json:"interval"`
	At       int64  `json:"at"`
	To       int64  `json:"to"`
	Rows     int    `json:"rows"`
	Copy     int    `json:"copy"`
	Column   string `json:"column"`
	Value    any    `json:"value"`
}

type rhYahooIndex struct {
	Recordings []*rhYahooRecording `json:"recordings"`
	Edits      map[string]struct {
		Ops []rhYahooOp `json:"ops"`
	} `json:"edits"`
}

var rhYahooRecordings = sync.OnceValues(func() (*rhYahooIndex, error) {
	dir := filepath.Join("..", "shared_scripts", "testdata", "robinhood_yahoo")
	raw, err := os.ReadFile(filepath.Join(dir, "index.json"))
	if err != nil {
		return nil, err
	}
	index := &rhYahooIndex{}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(index); err != nil {
		return nil, err
	}
	for _, r := range index.Recordings {
		file, err := os.Open(filepath.Join(dir, r.File))
		if err != nil {
			return nil, err
		}
		defer file.Close()
		zip, err := gzip.NewReader(file)
		if err != nil {
			return nil, err
		}
		if r.body, err = io.ReadAll(zip); err != nil {
			return nil, err
		}
		if sum := sha256.Sum256(r.body); hex.EncodeToString(sum[:]) != r.SHA256 {
			return nil, fmt.Errorf("%s: the recording does not match its SHA-256", r.File)
		}
	}
	return index, nil
})

type rhYahooDoc struct {
	root   map[string]any
	result map[string]any
	meta   map[string]any
}

func rhYahooDocument(t testing.TB, body []byte) *rhYahooDoc {
	t.Helper()
	d := &rhYahooDoc{}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&d.root); err != nil {
		t.Fatal(err)
	}
	d.result = d.root["chart"].(map[string]any)["result"].([]any)[0].(map[string]any)
	d.meta = d.result["meta"].(map[string]any)
	return d
}

func (d *rhYahooDoc) column(name string) (map[string]any, string) {
	if name == "timestamp" {
		return d.result, name
	}
	block := name
	if name != "adjclose" {
		block = "quote"
	}
	blocks, _ := d.result["indicators"].(map[string]any)[block].([]any)
	if len(blocks) == 0 {
		return nil, name
	}
	return blocks[0].(map[string]any), name
}

func (d *rhYahooDoc) each(change func(name string, values []any) []any) {
	for _, name := range []string{"open", "high", "low", "close", "volume", "adjclose", "timestamp"} {
		if owner, key := d.column(name); owner != nil {
			owner[key] = change(name, owner[key].([]any))
		}
	}
}

func (d *rhYahooDoc) times() []int64 {
	values := d.result["timestamp"].([]any)
	out := make([]int64, len(values))
	for i, v := range values {
		out[i], _ = v.(json.Number).Int64()
	}
	return out
}

func (d *rhYahooDoc) keep(want func(i int, at int64) bool) {
	times := d.times()
	d.each(func(_ string, values []any) []any {
		out := []any{}
		for i, v := range values {
			if want(i, times[i]) {
				out = append(out, v)
			}
		}
		return out
	})
}

func (d *rhYahooDoc) apply(t testing.TB, op rhYahooOp) {
	t.Helper()
	times := d.times()
	row := slices.Index(times, op.At)
	at := func(sec int64) json.Number { return json.Number(fmt.Sprint(sec)) }
	needRow := func() {
		if row < 0 {
			t.Fatalf("edit %+v names a row that the recording does not hold", op)
		}
	}
	switch op.Op {
	case "until":
		needRow()
		d.keep(func(_ int, ts int64) bool { return ts <= op.At })
	case "from":
		needRow()
		d.keep(func(_ int, ts int64) bool { return ts >= op.At })
	case "drop":
		needRow()
		d.keep(func(i int, _ int64) bool { return i != row })
	case "last":
		d.keep(func(i int, _ int64) bool { return i >= len(times)-op.Rows })
	case "move":
		needRow()
		d.result["timestamp"].([]any)[row] = at(op.To)
	case "move_last":
		d.result["timestamp"].([]any)[len(times)-1] = at(op.To)
	case "repeat":
		needRow()
		d.each(func(_ string, values []any) []any { return slices.Insert(values, row, values[row]) })
	case "set":
		needRow()
		owner, key := d.column(op.Column)
		owner[key].([]any)[row+op.Copy] = op.Value
	case "set_last":
		owner, key := d.column(op.Column)
		owner[key].([]any)[len(times)-1] = op.Value
	case "zone":
		d.meta["exchangeTimezoneName"] = op.Value
	case "no_periods":
		delete(d.meta, "tradingPeriods")
	default:
		t.Fatalf("unknown edit %+v", op)
	}
}

func (d *rhYahooDoc) body(t testing.TB) []byte {
	t.Helper()
	raw, err := json.Marshal(d.root)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func (d *rhYahooDoc) lastClose() any {
	owner, _ := d.column("close")
	for _, v := range slices.Backward(owner["close"].([]any)) {
		if v != nil {
			return v
		}
	}
	return nil
}

type rhYahooHit struct {
	Case, Ticker, Interval, Range, Agent string
	Query                                url.Values
	Go                                   bool
}

type rhYahooScene struct {
	edit     string
	now      time.Time
	interval string
	chosen   map[yahooSeries]*rhYahooRecording
	fault    func(w http.ResponseWriter, r *http.Request) bool
	fixture  func(ticker, interval string) [][]any
}

type rhYahooServer struct {
	t      testing.TB
	srv    *httptest.Server
	index  *rhYahooIndex
	mu     sync.Mutex
	scenes map[string]*rhYahooScene
	hits   []rhYahooHit
}

func newRHYahooServer(t testing.TB) *rhYahooServer {
	t.Helper()
	index, err := rhYahooRecordings()
	if err != nil {
		t.Fatal(err)
	}
	s := &rhYahooServer{t: t, index: index, scenes: map[string]*rhYahooScene{}}
	s.srv = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *rhYahooServer) scene(name string, scene rhYahooScene) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	scene.chosen = map[yahooSeries]*rhYahooRecording{}
	s.scenes[name] = &scene
	return s.srv.URL + "/" + name
}

func (s *rhYahooServer) seen(want func(rhYahooHit) bool) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, hit := range s.hits {
		if want(hit) {
			n++
		}
	}
	return n
}

func (s *rhYahooServer) serve(w http.ResponseWriter, r *http.Request) {
	name, path, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	ticker, chart := strings.CutPrefix("/"+path, yahooChartPath)
	if !chart {
		fmt.Fprint(w, "crumb")
		return
	}
	q := r.URL.Query()
	hit := rhYahooHit{Case: name, Ticker: ticker, Interval: q.Get("interval"), Range: q.Get("range"), Agent: r.UserAgent(), Query: q, Go: r.UserAgent() == yahooUserAgent}
	if q.Get("period1") != "" {
		hit.Range = yahooRangeMax
	}
	s.mu.Lock()
	s.hits = append(s.hits, hit)
	scene := s.scenes[name]
	s.mu.Unlock()
	switch {
	case scene == nil:
		s.t.Errorf("a request names the unknown case %q", name)
		w.WriteHeader(http.StatusTeapot)
	case scene.fault != nil && scene.fault(w, r):
	case scene.fixture != nil:
		w.Write(rhYahooFixtureBody(ticker, hit.Interval, scene.fixture(ticker, hit.Interval)))
	default:
		status, body := s.reply(scene, hit)
		w.WriteHeader(status)
		w.Write(body)
	}
}

func (s *rhYahooServer) reply(scene *rhYahooScene, hit rhYahooHit) (int, []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if hit.Interval == yahooIntervalDay && hit.Range == yahooRanges[0].name {
		doc := s.recorded(scene, yahooSeries{hit.Ticker, scene.interval}, "", false)
		if doc == nil {
			return http.StatusNotFound, []byte(`{"chart":{"result":null,"error":{"code":"Not Found","description":"No data found, symbol may be delisted"}}}`)
		}
		price, opened := doc.lastClose(), json.Number(fmt.Sprint(scene.now.Truncate(24*time.Hour).Unix()))
		values := func(v any) []any { return []any{v} }
		doc.result["timestamp"] = values(opened)
		doc.result["indicators"] = map[string]any{"quote": []any{map[string]any{"open": values(price), "high": values(price), "low": values(price), "close": values(price), "volume": values(json.Number("1"))}},
			"adjclose": []any{map[string]any{"adjclose": values(price)}}}
		if price == nil {
			delete(doc.result, "timestamp")
			doc.result["indicators"] = map[string]any{"quote": []any{map[string]any{}}}
		}
		return http.StatusOK, doc.body(s.t)
	}
	series := yahooSeries{hit.Ticker, hit.Interval}
	for _, r := range s.index.Recordings {
		if r.Ticker == hit.Ticker && r.Status != http.StatusOK {
			return r.Status, r.body
		}
	}
	doc := s.recorded(scene, series, hit.Range, hit.Go)
	if doc == nil {
		s.t.Errorf("no recording serves %+v", hit)
		return http.StatusTeapot, nil
	}
	if len(doc.times()) == 0 {
		delete(doc.result, "timestamp")
		doc.result["indicators"] = map[string]any{"quote": []any{map[string]any{}}}
	}
	return http.StatusOK, doc.body(s.t)
}

func (s *rhYahooServer) recorded(scene *rhYahooScene, series yahooSeries, asked string, chooses bool) *rhYahooDoc {
	chosen := scene.chosen[series]
	if chosen == nil {
		for _, r := range s.index.Recordings {
			if r.Ticker == series.ticker && r.Interval == series.interval && r.Status == http.StatusOK && (asked == "" || yahooRangeRank(r.Range) >= yahooRangeRank(asked)) &&
				(chosen == nil || yahooRangeRank(r.Range) < yahooRangeRank(chosen.Range)) {
				chosen = r
			}
		}
		if chosen == nil {
			return nil
		}
		if chooses {
			scene.chosen[series] = chosen
		}
	}
	doc := rhYahooDocument(s.t, chosen.body)
	for _, op := range s.index.Edits[scene.edit].Ops {
		if op.Ticker == series.ticker && op.Interval == series.interval {
			doc.apply(s.t, op)
		}
	}
	if days := yahooRanges[yahooRangeRank(asked)].days; asked != "" && yahooRangeRank(asked) < yahooRangeRank(chosen.Range) {
		first := scene.now.Unix() - int64(days*86400)
		doc.keep(func(_ int, at int64) bool { return at >= first })
	}
	return doc
}

func rhYahooHTFFixture(t testing.TB) (base string, use func(path string)) {
	t.Helper()
	server := newRHYahooServer(t)
	var mu sync.Mutex
	series := map[string]any{}
	named := func(ticker, interval string) any {
		mu.Lock()
		defer mu.Unlock()
		if interval == "15m" {
			interval = yahooIntervalHalf
		}
		return series[ticker+"|"+interval]
	}
	base = server.scene("live", rhYahooScene{fixture: func(ticker, interval string) [][]any {
		var rows [][]any
		for _, row := range named(ticker, interval).([]any) {
			cells := slices.Clone(row.([]any))
			cells[0] = int64(cells[0].(float64))
			rows = append(rows, cells)
		}
		if n := len(rows); interval != yahooIntervalHour && n > 0 {
			late := htfITNow() - rows[n-1][0].(int64)
			for _, row := range rows {
				row[0] = row[0].(int64) + late
			}
		}
		return rows
	}, fault: func(w http.ResponseWriter, r *http.Request) bool {
		_, rows := named(strings.TrimPrefix(r.URL.Path, "/live"+yahooChartPath), r.URL.Query().Get("interval")).([]any)
		if !rows {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		return !rows
	}})
	return base, func(path string) {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Yahoo map[string]any `json:"yahoo"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		defer mu.Unlock()
		series = doc.Yahoo
	}
}

func rhYahooFixtureBody(ticker, interval string, rows [][]any) []byte {
	columns := map[string][]any{}
	var stamps []any
	days := map[int64]bool{}
	var periods []any
	for _, row := range rows {
		at := row[0].(int64) / 1000
		stamps = append(stamps, at)
		for i, name := range []string{"open", "high", "low", "close", "volume"} {
			v := row[i+1]
			if _, text := v.(string); text {
				v = nil
			}
			columns[name] = append(columns[name], v)
		}
		if start := at - at%86400; !days[start] {
			days[start] = true
			periods = append(periods, []any{map[string]any{"start": start, "end": start + 86400}})
		}
	}
	names := make([]string, len(yahooRanges))
	for i, r := range yahooRanges {
		names[i] = r.name
	}
	var last any
	for _, v := range slices.Backward(columns["close"]) {
		if v != nil {
			last = v
			break
		}
	}
	body, _ := json.Marshal(map[string]any{"chart": map[string]any{"error": nil, "result": []any{map[string]any{
		"meta":      map[string]any{"symbol": ticker, "currency": "USD", "instrumentType": yahooCryptoKind, "regularMarketPrice": last, "regularMarketTime": time.Now().Unix(), "exchangeTimezoneName": "UTC", "dataGranularity": interval, "validRanges": names, "tradingPeriods": periods},
		"timestamp": stamps, "indicators": map[string]any{"quote": []any{columns}}}}}})
	return body
}
