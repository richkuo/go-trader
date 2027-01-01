package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	binanceUSAPIURL            = "https://api.binance.us"
	binanceUSMarketsPath       = "/api/v3/exchangeInfo"
	binanceUSDefaultLimit      = 1200
	binanceUSMarketsWeight     = 20
	binanceUSTickerWeight      = 1
	binanceUSKlinesWeight      = 1
	binanceUSKlinesMaxRows     = 1000
	binanceUSParallelReads     = 4
	binanceUSRequestTimeout    = 10 * time.Second
	binanceUSBatchTimeout      = 30 * time.Second
	binanceUSMarketsLifetime   = time.Hour
	binanceUSMarketsRetryAfter = time.Minute
	binanceUSLimitPause        = time.Minute
	binanceUSBanPause          = 2 * time.Minute
	binanceUSLongestBan        = 72 * time.Hour
	binanceUSTickerMaxBody     = 1 << 20
	binanceUSKlinesMaxBody     = 4 << 20
	binanceUSMarketsMaxBody    = 64 << 20
	binanceUSErrorMaxBody      = 64 << 10
)

type binanceUSMarkets struct {
	bySymbol map[string]string
	byID     map[string]string
	at       time.Time
}

func (m *binanceUSMarkets) resolve(symbol string) (string, bool) {
	if id, ok := m.bySymbol[symbol]; ok {
		return id, true
	}
	id, ok := m.byID[symbol]
	return id, ok
}

type binanceUSMarketLoad struct {
	done    chan struct{}
	markets *binanceUSMarkets
	err     error
}

type binanceUSClient struct {
	base           string
	budget         *venueRequestBudget
	requestTimeout time.Duration
	batchTimeout   time.Duration
	record         func(path string, query url.Values, status int, body []byte)
	replay         func(path string, query url.Values) (status int, body []byte)

	mu        sync.Mutex
	markets   *binanceUSMarkets
	refreshAt time.Time
	loading   *binanceUSMarketLoad
}

func newBinanceUSClient(base string) *binanceUSClient {
	return &binanceUSClient{base: base, budget: newVenueRequestBudget(binanceUSDefaultLimit),
		requestTimeout: binanceUSRequestTimeout, batchTimeout: binanceUSBatchTimeout}
}

var binanceUSVenue = newBinanceUSClient(binanceUSAPIURL)

type binanceUSReadError struct {
	kind string
	msg  string
}

func (e *binanceUSReadError) Error() string { return e.msg }

func binanceUSFailure(kind, format string, a ...any) *binanceUSReadError {
	return &binanceUSReadError{kind: kind, msg: fmt.Sprintf(format, a...)}
}

func (c *binanceUSClient) get(ctx context.Context, path string, query url.Values, weight int, class venueRequestClass, maxBody int64, out any) *binanceUSReadError {
	if err := ctx.Err(); err != nil {
		return binanceUSTransportFailure(path, err)
	}
	if c.replay != nil {
		status, body := c.replay(path, query)
		return binanceUSReply(path, status, body, out)
	}
	seq, err := c.budget.admit(weight, class)
	if err != nil {
		var paused *venuePausedError
		if errors.As(err, &paused) {
			return &binanceUSReadError{kind: "paused", msg: err.Error()}
		}
		return &binanceUSReadError{kind: "budget", msg: err.Error()}
	}
	ctx, cancel := context.WithTimeout(ctx, c.requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path+"?"+query.Encode(), nil)
	if err != nil {
		return binanceUSFailure("request", "%s: %s", path, processEgress.redact(err.Error()))
	}
	client := egressHTTPClient(c.requestTimeout)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		c.recordReply(path, query, 0, nil)
		return binanceUSTransportFailure(path, err)
	}
	defer resp.Body.Close()
	c.budget.report(seq, resp.Header.Get("X-MBX-USED-WEIGHT-1M"))
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusTeapot {
		fallback := binanceUSLimitPause
		if resp.StatusCode == http.StatusTeapot {
			fallback = binanceUSBanPause
		}
		if until, longer := c.budget.pause(resp.Header.Get("Retry-After"), fallback, binanceUSLongestBan); longer {
			fmt.Fprintf(os.Stderr, "[binanceus-reads] WARN: status %d from Binance US; no Go request leaves before %s\n", resp.StatusCode, until.UTC().Format(time.RFC3339))
		}
	}
	if resp.StatusCode != http.StatusOK {
		if c.record != nil {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, binanceUSErrorMaxBody))
			c.recordReply(path, query, resp.StatusCode, body)
		}
		return binanceUSReply(path, resp.StatusCode, nil, out)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		c.recordReply(path, query, 0, nil)
		return binanceUSTransportFailure(path, err)
	}
	if int64(len(body)) > maxBody {
		return binanceUSFailure("body", "%s: the reply is larger than %d bytes", path, maxBody)
	}
	c.recordReply(path, query, http.StatusOK, body)
	return binanceUSReply(path, http.StatusOK, body, out)
}

func (c *binanceUSClient) recordReply(path string, query url.Values, status int, body []byte) {
	if c.record != nil {
		c.record(path, query, status, body)
	}
}

func binanceUSReply(path string, status int, body []byte, out any) *binanceUSReadError {
	switch {
	case status == 0:
		return binanceUSFailure("transport", "%s: the capture holds no reply", path)
	case status != http.StatusOK:
		return binanceUSFailure(fmt.Sprintf("status %d", status), "%s: status %d", path, status)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return binanceUSFailure("body", "%s: malformed reply: %s", path, processEgress.redact(err.Error()))
	}
	return nil
}

func binanceUSTransportFailure(path string, err error) *binanceUSReadError {
	kind := "transport"
	var timeout interface{ Timeout() bool }
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &timeout) && timeout.Timeout()) {
		kind = "timeout"
	}
	return binanceUSFailure(kind, "%s: %s", path, processEgress.redact(err.Error()))
}

var binanceUSCurrencyAliases = map[string]string{"XBT": "BTC", "BCHSV": "BSV", "YOYO": "YOYOW"}

func binanceUSCurrency(asset string) string {
	code := strings.ToUpper(asset)
	if alias, ok := binanceUSCurrencyAliases[code]; ok {
		return alias
	}
	return code
}

func (c *binanceUSClient) loadMarkets(ctx context.Context, class venueRequestClass) (*binanceUSMarkets, error) {
	var info struct {
		RateLimits []struct {
			Type     string `json:"rateLimitType"`
			Interval string `json:"interval"`
			Num      int    `json:"intervalNum"`
			Limit    int    `json:"limit"`
		} `json:"rateLimits"`
		Symbols []struct {
			ID    string `json:"symbol"`
			Base  string `json:"baseAsset"`
			Quote string `json:"quoteAsset"`
		} `json:"symbols"`
	}
	if err := c.get(ctx, binanceUSMarketsPath, url.Values{"showPermissionSets": {"false"}}, binanceUSMarketsWeight, class, binanceUSMarketsMaxBody, &info); err != nil {
		return nil, err
	}
	m := &binanceUSMarkets{bySymbol: map[string]string{}, byID: map[string]string{}, at: c.budget.now()}
	for _, s := range info.Symbols {
		if s.ID == "" || s.Base == "" || s.Quote == "" {
			continue
		}
		m.bySymbol[binanceUSCurrency(s.Base)+"/"+binanceUSCurrency(s.Quote)] = s.ID
		m.byID[s.ID] = s.ID
	}
	if len(m.byID) == 0 {
		return nil, binanceUSFailure("markets", "/api/v3/exchangeInfo: the reply has no usable market")
	}
	for _, r := range info.RateLimits {
		if r.Type == "REQUEST_WEIGHT" && r.Interval == "MINUTE" && r.Num == 1 {
			c.budget.setLimit(r.Limit)
		}
	}
	return m, nil
}

func (c *binanceUSClient) startMarketLoadLocked(ctx context.Context, class venueRequestClass) *binanceUSMarketLoad {
	load := &binanceUSMarketLoad{done: make(chan struct{})}
	c.loading = load
	c.refreshAt = c.budget.now().Add(binanceUSMarketsRetryAfter)
	refresh := c.markets != nil
	go func() {
		m, err := c.loadMarkets(ctx, class)
		if refresh {
			logBinanceUSMarketsRefresh(err)
		}
		c.mu.Lock()
		load.markets, load.err = m, err
		if err == nil {
			c.markets, c.refreshAt = m, m.at.Add(binanceUSMarketsLifetime)
		}
		if c.loading == load {
			c.loading = nil
		}
		c.mu.Unlock()
		close(load.done)
	}()
	return load
}

func (c *binanceUSClient) currentMarkets(ctx context.Context, class venueRequestClass) (*binanceUSMarkets, error) {
	for waited := false; ; waited = true {
		c.mu.Lock()
		if c.markets != nil {
			m := c.markets
			c.mu.Unlock()
			return m, nil
		}
		load, own := c.loading, false
		if load == nil || waited {
			load, own = c.startMarketLoadLocked(ctx, class), true
		}
		c.mu.Unlock()
		select {
		case <-load.done:
		case <-ctx.Done():
			return nil, binanceUSTransportFailure(binanceUSMarketsPath, ctx.Err())
		}
		if load.err == nil {
			return load.markets, nil
		}
		if own {
			return nil, load.err
		}
	}
}

func (c *binanceUSClient) refreshMarketsWhenDue(class venueRequestClass) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.markets == nil || c.loading != nil || c.budget.now().Before(c.refreshAt) {
		return
	}
	c.startMarketLoadLocked(shutdownReadOnlyCtx, class)
}

func logBinanceUSMarketsRefresh(err error) {
	var failure *binanceUSReadError
	if !errors.As(err, &failure) {
		logChanges.changed("binanceus-markets", "")
		return
	}
	logOnChangef("binanceus-markets", failure.kind, "[binanceus-reads] WARN: the market list refresh failed, so the earlier list stays in use: %v\n", failure)
}

var binanceUSDecimalPrice = regexp.MustCompile(`^\+?[0-9]+(\.[0-9]+)?([eE][+-]?[0-9]+)?$`)

func binanceUSPrice(raw json.RawMessage) (float64, *binanceUSReadError) {
	text := string(bytes.TrimSpace(raw))
	if strings.HasPrefix(text, `"`) {
		if err := json.Unmarshal(raw, &text); err != nil {
			return 0, binanceUSFailure("price", "the last price is unreadable")
		}
	}
	if text == "" || text == "null" {
		return 0, binanceUSFailure("price", "the reply has no last price")
	}
	if len(text) > 64 || !binanceUSDecimalPrice.MatchString(text) {
		return 0, binanceUSFailure("price", "the last price %.64q is not a finite price above zero", text)
	}
	px, err := strconv.ParseFloat(text, 64)
	if err != nil || math.IsInf(px, 0) || math.IsNaN(px) || px <= 0 {
		return 0, binanceUSFailure("price", "the last price %q is not a finite price above zero", text)
	}
	return px, nil
}

func (c *binanceUSClient) lastPrice(ctx context.Context, id string, class venueRequestClass) (float64, *binanceUSReadError) {
	var ticker map[string]json.RawMessage
	if err := c.get(ctx, "/api/v3/ticker/24hr", url.Values{"symbol": {id}}, binanceUSTickerWeight, class, binanceUSTickerMaxBody, &ticker); err != nil {
		return 0, err
	}
	var got string
	if err := json.Unmarshal(ticker["symbol"], &got); err != nil || got != id {
		return 0, binanceUSFailure("symbol", "the reply for %s names another symbol", id)
	}
	return binanceUSPrice(ticker["lastPrice"])
}

func (c *binanceUSClient) klines(ctx context.Context, id, timeframe string, rows int) ([]candleRow, *binanceUSReadError) {
	return c.readKlines(ctx, url.Values{"symbol": {id}, "interval": {timeframe}, "limit": {strconv.Itoa(min(rows, binanceUSKlinesMaxRows))}}, venueRequestCandle)
}

func (c *binanceUSClient) klinesFrom(ctx context.Context, id, timeframe string, startMs int64, rows int, class venueRequestClass) ([]candleRow, *binanceUSReadError) {
	return c.readKlines(ctx, url.Values{"symbol": {id}, "interval": {timeframe}, "startTime": {strconv.FormatInt(startMs, 10)}, "limit": {strconv.Itoa(rows)}}, class)
}

func (c *binanceUSClient) readKlines(ctx context.Context, query url.Values, class venueRequestClass) ([]candleRow, *binanceUSReadError) {
	const path = "/api/v3/klines"
	var raw []json.RawMessage
	if err := c.get(ctx, path, query, binanceUSKlinesWeight, class, binanceUSKlinesMaxBody, &raw); err != nil {
		return nil, err
	}
	if raw == nil {
		return nil, binanceUSFailure("body", "%s: malformed reply: want an array of candles", path)
	}
	return parseBinanceUSKlines(raw, c.budget.now()), nil
}

const (
	candleFields       = 6
	candleMaxClockSkew = time.Minute
)

var candleFieldNames = [candleFields]string{"opening time", "open", "high", "low", "close", "volume"}

func parseBinanceUSKlines(raw []json.RawMessage, receivedAt time.Time) []candleRow {
	out := make([]candleRow, len(raw))
	for i, text := range raw {
		row := &out[i]
		if i > 0 {
			row.OpenMs = out[i-1].OpenMs
		}
		var cells []json.RawMessage
		if err := json.Unmarshal(text, &cells); err != nil || len(cells) < candleFields {
			row.Broken = "has another shape than a candle"
			row.Defect = row.Broken
			continue
		}
		open, err := strconv.ParseInt(string(bytes.Trim(cells[0], `"`)), 10, 64)
		if err != nil || open <= 0 || open > 1<<53 {
			row.Broken = "has no usable opening time"
			row.Defect = row.Broken
			continue
		}
		row.OpenMs, row.Cells[0] = open, float64(open)
		for k := 1; k < candleFields; k++ {
			value, ok := binanceUSNumber(cells[k])
			if !ok {
				value = math.NaN()
				if row.Defect == "" {
					row.Defect = fmt.Sprintf("has a %s value that is not a finite number", candleFieldNames[k])
				}
			}
			row.Cells[k] = value
		}
		if open > receivedAt.Add(candleMaxClockSkew).UnixMilli() {
			row.breakRow("opens after the reply arrived")
		}
	}
	slices.SortStableFunc(out, func(a, b candleRow) int { return cmp.Compare(a.OpenMs, b.OpenMs) })
	for i := 1; i < len(out); i++ {
		if timed := out[i].Cells[0] != 0 && out[i-1].Cells[0] != 0; timed && out[i].OpenMs == out[i-1].OpenMs {
			out[i].breakRow("repeats an opening time")
		}
	}
	return out
}

func (r *candleRow) breakRow(why string) {
	r.Broken = cmp.Or(r.Broken, why)
	r.Defect = cmp.Or(r.Defect, why)
}

var binanceUSDecimalNumber = regexp.MustCompile(`^[+-]?[0-9]+(\.[0-9]*)?([eE][+-]?[0-9]+)?$`)

func binanceUSNumber(raw json.RawMessage) (float64, bool) {
	text := string(bytes.TrimSpace(raw))
	if strings.HasPrefix(text, `"`) && json.Unmarshal(raw, &text) != nil {
		return 0, false
	}
	if len(text) > 64 || !binanceUSDecimalNumber.MatchString(text) {
		return 0, false
	}
	v, err := strconv.ParseFloat(text, 64)
	return v, err == nil && !math.IsInf(v, 0)
}

func (c *binanceUSClient) fetchPrices(parent context.Context, symbols []string, class venueRequestClass) (map[string]float64, map[string]*binanceUSReadError, error) {
	prices, missing := map[string]float64{}, map[string]*binanceUSReadError{}
	wanted := slices.Clone(symbols)
	slices.Sort(wanted)
	wanted = slices.Compact(wanted)
	if len(wanted) == 0 {
		return prices, missing, nil
	}
	ctx, cancel := context.WithTimeout(parent, c.batchTimeout)
	defer cancel()
	markets, err := c.currentMarkets(ctx, class)
	ids := map[string]string{}
	for _, sym := range wanted {
		if err != nil {
			reason := binanceUSFailure("markets", "%v", err)
			var read *binanceUSReadError
			if errors.As(err, &read) {
				reason = read
			}
			missing[sym] = reason
		} else if id, ok := markets.resolve(sym); ok {
			ids[sym] = id
		} else {
			missing[sym] = binanceUSFailure("unknown symbol", "Binance US lists no market %s", sym)
		}
	}

	var mu sync.Mutex
	read := func(sym string) {
		px, failure := c.lastPrice(ctx, ids[sym], class)
		mu.Lock()
		defer mu.Unlock()
		if failure != nil {
			missing[sym] = failure
			return
		}
		prices[sym] = px
	}
	pending := sortedStringKeys(ids)
	if len(pending) > 0 {
		read(pending[0])
		c.refreshMarketsWhenDue(class)
		var workers sync.WaitGroup
		slots := make(chan struct{}, binanceUSParallelReads)
		for _, sym := range pending[1:] {
			slots <- struct{}{}
			workers.Add(1)
			go func() {
				defer func() { <-slots; workers.Done() }()
				read(sym)
			}()
		}
		workers.Wait()
	}
	if len(prices) == 0 && ctx.Err() != nil {
		return nil, missing, fmt.Errorf("the Binance US price batch ended with no price: %w", ctx.Err())
	}
	return prices, missing, nil
}
