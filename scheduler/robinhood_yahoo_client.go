package main

import (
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
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const (
	yahooAPIURL         = "https://query1.finance.yahoo.com"
	yahooChartPath      = "/v8/finance/chart/"
	yahooUserAgent      = "Mozilla/5.0"
	yahooRangeMax       = "max"
	yahooMaxSpanSeconds = 3_122_064_000 - 5
	yahooRequestTimeout = 10 * time.Second
	yahooBatchTimeout   = 30 * time.Second
	yahooLimitPause     = time.Minute
	yahooLongestPause   = 72 * time.Hour
	yahooMaxBody        = 8 << 20
	yahooErrorMaxBody   = 64 << 10
	yahooErrorMaxText   = 200
	yahooRequestLimit   = 120
)

type yahooClient struct {
	base           string
	budget         *venueRequestBudget
	requestTimeout time.Duration
	batchTimeout   time.Duration
}

func newYahooClient(base string) *yahooClient {
	budget := newVenueRequestBudget(yahooRequestLimit)
	budget.setTradingDemand(0)
	return &yahooClient{base: base, budget: budget, requestTimeout: yahooRequestTimeout, batchTimeout: yahooBatchTimeout}
}

var yahooVenue = newYahooClient(yahooAPIURL)

type yahooAsk struct {
	Ticker, Interval, Range string
	From, To                int64
}

func (a yahooAsk) path() string { return yahooChartPath + url.PathEscape(a.Ticker) }

func (a yahooAsk) query() url.Values {
	q := url.Values{"interval": {a.Interval}, "includePrePost": {"False"}, "events": {"div,splits,capitalGains"}}
	if a.To > 0 {
		q.Set("period1", strconv.FormatInt(a.From, 10))
		q.Set("period2", strconv.FormatInt(a.To, 10))
	} else {
		q.Set("range", a.Range)
	}
	return q
}

type yahooRow struct {
	At                                     int64
	Open, High, Low, Close, Adjust, Volume float64
}

type yahooSpan struct{ Start, End int64 }

type yahooEvent struct {
	At    int64
	Split bool
	Ratio float64
}

func (e yahooEvent) changesBasis() (bool, error) {
	switch {
	case !e.Split:
		return false, nil
	case !finiteAmount(e.Ratio):
		return false, errors.New("malformed split field")
	}
	return e.Ratio != 0 && e.Ratio != 1, nil
}

type yahooChart struct {
	Rows        []yahooRow
	Events      []yahooEvent
	EventsErr   error
	Zone        string
	Periods     []yahooSpan
	ValidRanges []string
	ReceivedAt  time.Time
	Market      yahooMarketQuote
}

type yahooMarketQuote struct {
	Symbol, Currency, Kind string
	Price                  float64
	At                     time.Time
	Session                yahooSpan
}

func (c *yahooClient) chart(ctx context.Context, ask yahooAsk) (*yahooChart, error) {
	path := ask.path()
	if err := ctx.Err(); err != nil {
		return nil, yahooTransportFailure(path, err)
	}
	if _, err := c.budget.admit(0, venueRequestCandle); err != nil {
		return nil, &upstreamStatusError{http.StatusTooManyRequests, fmt.Sprintf("rate limited: %s: %v", path, err)}
	}
	ctx, cancel := context.WithTimeout(ctx, c.requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path+"?"+ask.query().Encode(), nil)
	if err != nil {
		return nil, yahooTransportFailure(path, err)
	}
	req.Header.Set("User-Agent", yahooUserAgent)
	client := egressHTTPClient(c.requestTimeout)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return nil, yahooTransportFailure(path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		if until, longer := c.budget.pause(resp.Header.Get("Retry-After"), yahooLimitPause, yahooLongestPause); longer {
			fmt.Fprintf(os.Stderr, "[yahoo-candles] WARN: status 429 from Yahoo; no request leaves before %s\n", until.UTC().Format(time.RFC3339))
		}
		return nil, &upstreamStatusError{resp.StatusCode, fmt.Sprintf("rate limited: %s: status %d", path, resp.StatusCode)}
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, yahooErrorMaxBody))
		var reply yahooReply
		if json.Unmarshal(body, &reply) == nil {
			if text := reply.Chart.Error.text(); text != "" {
				return nil, &upstreamStatusError{resp.StatusCode, fmt.Sprintf("%s: status %d: %s", path, resp.StatusCode, text)}
			}
		}
		return nil, &upstreamStatusError{resp.StatusCode, fmt.Sprintf("%s: status %d", path, resp.StatusCode)}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, yahooMaxBody+1))
	if err != nil {
		return nil, yahooTransportFailure(path, err)
	}
	if len(body) > yahooMaxBody {
		return nil, fmt.Errorf("%s: the reply is larger than %d bytes", path, yahooMaxBody)
	}
	chart, err := parseYahooChart(body)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	chart.ReceivedAt = c.budget.now()
	return chart, nil
}

type upstreamStatusError struct {
	status int
	text   string
}

func (e *upstreamStatusError) Error() string { return e.text }

func upstreamStatusText(err error) string {
	var failure *upstreamStatusError
	if errors.As(err, &failure) && (failure.status == http.StatusTooManyRequests || failure.status >= 500 && failure.status <= 599) {
		return fmt.Sprintf(" (upstream status %d)", failure.status)
	}
	return ""
}

func yahooTransportFailure(path string, err error) error {
	return fmt.Errorf("%s: %s", path, processEgress.redact(err.Error()))
}

type yahooReplyError struct {
	Description string `json:"description"`
}

func (e *yahooReplyError) text() string {
	if e == nil {
		return ""
	}
	line := strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return ' '
	}, processEgress.redact(e.Description))
	return strings.TrimSpace(fmt.Sprintf("%.*s", yahooErrorMaxText, line))
}

type yahooReplyEvent struct {
	Date        int64    `json:"date"`
	Numerator   *float64 `json:"numerator"`
	Denominator *float64 `json:"denominator"`
}

type yahooReply struct {
	Chart struct {
		Error  *yahooReplyError `json:"error"`
		Result []struct {
			Meta struct {
				Zone        string          `json:"exchangeTimezoneName"`
				Periods     json.RawMessage `json:"tradingPeriods"`
				ValidRanges []string        `json:"validRanges"`
				Symbol      any             `json:"symbol"`
				Currency    any             `json:"currency"`
				Kind        any             `json:"instrumentType"`
				MarketPrice any             `json:"regularMarketPrice"`
				MarketTime  any             `json:"regularMarketTime"`
				Current     json.RawMessage `json:"currentTradingPeriod"`
			} `json:"meta"`
			Timestamp  []int64         `json:"timestamp"`
			Events     json.RawMessage `json:"events"`
			Indicators struct {
				Quote []struct {
					Open   []*float64 `json:"open"`
					High   []*float64 `json:"high"`
					Low    []*float64 `json:"low"`
					Close  []*float64 `json:"close"`
					Volume []*float64 `json:"volume"`
				} `json:"quote"`
				AdjClose []struct {
					AdjClose []*float64 `json:"adjclose"`
				} `json:"adjclose"`
			} `json:"indicators"`
		} `json:"result"`
	} `json:"chart"`
}

func parseYahooChart(body []byte) (*yahooChart, error) {
	malformed := func(format string, a ...any) error {
		return fmt.Errorf("malformed reply: "+format, a...)
	}
	var reply yahooReply
	if err := json.Unmarshal(body, &reply); err != nil {
		return nil, malformed("%s", processEgress.redact(err.Error()))
	}
	if reply.Chart.Error != nil {
		return nil, malformed("Yahoo reports %q", reply.Chart.Error.text())
	}
	if len(reply.Chart.Result) != 1 {
		return nil, malformed("%d chart results", len(reply.Chart.Result))
	}
	result := reply.Chart.Result[0]
	chart := &yahooChart{Zone: result.Meta.Zone, ValidRanges: result.Meta.ValidRanges}
	chart.Market.Symbol, _ = result.Meta.Symbol.(string)
	chart.Market.Currency, _ = result.Meta.Currency.(string)
	chart.Market.Kind, _ = result.Meta.Kind.(string)
	chart.Market.Price, _ = result.Meta.MarketPrice.(float64)
	if at, _ := result.Meta.MarketTime.(float64); at > 0 && at <= 1<<40 {
		chart.Market.At = time.Unix(int64(at), 0).UTC()
	}
	var current struct {
		Regular yahooSpan `json:"regular"`
	}
	if json.Unmarshal(result.Meta.Current, &current) == nil {
		chart.Market.Session = current.Regular
	}
	if chart.Zone == "" {
		return nil, malformed("no exchange time zone")
	}
	if raw := result.Meta.Periods; len(raw) > 0 && string(raw) != "null" {
		var days [][]struct {
			Start int64 `json:"start"`
			End   int64 `json:"end"`
		}
		if err := json.Unmarshal(raw, &days); err != nil {
			return nil, malformed("unreadable trading periods")
		}
		for _, day := range days {
			for _, span := range day {
				if span.Start <= 0 || span.End < span.Start {
					return nil, malformed("unreadable trading periods")
				}
				chart.Periods = append(chart.Periods, yahooSpan{span.Start, span.End})
			}
		}
	}
	chart.Events, chart.EventsErr = parseYahooEvents(result.Events)
	if len(result.Timestamp) == 0 {
		return chart, nil
	}
	if len(result.Indicators.Quote) != 1 {
		return nil, malformed("%d quote blocks", len(result.Indicators.Quote))
	}
	quote := result.Indicators.Quote[0]
	adjust := quote.Close
	if len(result.Indicators.AdjClose) > 0 {
		adjust = result.Indicators.AdjClose[0].AdjClose
	}
	n := len(result.Timestamp)
	for _, column := range [][]*float64{quote.Open, quote.High, quote.Low, quote.Close, quote.Volume, adjust} {
		if len(column) != n {
			return nil, malformed("a column has %d values for %d rows", len(column), n)
		}
	}
	number := func(v *float64) float64 {
		if v == nil {
			return math.NaN()
		}
		return *v
	}
	chart.Rows = make([]yahooRow, n)
	for i, at := range result.Timestamp {
		if at <= 0 || at > 1<<40 {
			return nil, malformed("row %d has no usable opening time", i)
		}
		chart.Rows[i] = yahooRow{at, number(quote.Open[i]), number(quote.High[i]), number(quote.Low[i]), number(quote.Close[i]), number(adjust[i]), number(quote.Volume[i])}
	}
	slices.SortStableFunc(chart.Rows, func(a, b yahooRow) int { return cmp.Compare(a.At, b.At) })
	return chart, nil
}

func parseYahooEvents(raw json.RawMessage) ([]yahooEvent, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var groups struct {
		Dividends    map[string]yahooReplyEvent `json:"dividends"`
		CapitalGains map[string]yahooReplyEvent `json:"capitalGains"`
		Splits       map[string]yahooReplyEvent `json:"splits"`
	}
	if err := json.Unmarshal(raw, &groups); err != nil {
		return nil, errors.New("malformed reply: unreadable events")
	}
	var out []yahooEvent
	for _, group := range []struct {
		events map[string]yahooReplyEvent
		split  bool
	}{{groups.Dividends, false}, {groups.CapitalGains, false}, {groups.Splits, true}} {
		for _, key := range sortedStringKeys(group.events) {
			event := group.events[key]
			if event.Date <= 0 || event.Date > 1<<40 {
				return nil, errors.New("malformed reply: an event has no usable date")
			}
			ratio := math.NaN()
			if event.Numerator != nil && event.Denominator != nil && *event.Denominator != 0 {
				ratio = *event.Numerator / *event.Denominator
			}
			out = append(out, yahooEvent{event.Date, group.split, ratio})
		}
	}
	slices.SortStableFunc(out, func(a, b yahooEvent) int { return cmp.Compare(a.At, b.At) })
	return out, nil
}

func (c *yahooChart) quote() float64 {
	for _, row := range slices.Backward(c.Rows) {
		if finitePositive(row.Close) {
			return row.Close
		}
	}
	return 0
}
