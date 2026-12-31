package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/url"
	"strings"
	"time"

	"trading-scheduler/optionengine"
	"trading-scheduler/strategyengine"
)

var (
	errOptionMarkBlank      = errors.New("robinhood mark field missing")
	errOptionMalformed      = errors.New("robinhood option market data malformed")
	errOptionNoMarketData   = errors.New("robinhood option market data missing")
	errOptionNoContract     = errors.New("no tradable robinhood option matches")
	errOptionQuoteBasisGone = errors.New("the leg has Robinhood quotes, and the config no longer sets that price basis; no model price is used")
	errOptionWrongContract  = errors.New("robinhood option market data names another contract")
)

type rhOptionContract struct {
	underlying string
	optionType string
	expiry     string
	strike     float64
}

func (c rhOptionContract) text() string {
	return fmt.Sprintf("%s %s %s %s", c.underlying, c.expiry, strategyengine.PythonRepr(c.strike), c.optionType)
}

type rhOptionQuote struct {
	mark   float64
	blank  bool
	greeks optionengine.Greeks
}

func (r *rhReader) resultRows(ctx context.Context, path string, query url.Values, what string) ([]any, error) {
	body, err := r.object(ctx, r.client.api.base+path+"?"+query.Encode(), what)
	if err != nil {
		return nil, err
	}
	rows, ok := body["results"].([]any)
	if !ok {
		return nil, fmt.Errorf("%s: response has no results list", what)
	}
	return rows, nil
}

func (r *rhReader) symbolRow(ctx context.Context, path, key, ticker, what string) (map[string]any, error) {
	rows, err := r.resultRows(ctx, path, url.Values{key: {ticker}}, what)
	if err != nil {
		return nil, err
	}
	if len(rows) != 1 {
		return nil, fmt.Errorf("%s: %d rows for %s, expected exactly one", what, len(rows), ticker)
	}
	row, ok := rows[0].(map[string]any)
	if !ok || !strings.EqualFold(rhText(row, "symbol"), ticker) {
		return nil, fmt.Errorf("%s: the row is not for %s", what, ticker)
	}
	return row, nil
}

func (r *rhReader) stockPrice(ctx context.Context, ticker string) (float64, error) {
	const what = "stock quote"
	row, err := r.symbolRow(ctx, "/quotes/", "symbols", ticker, what)
	if err != nil {
		return 0, err
	}
	key := "last_extended_hours_trade_price"
	if row[key] == nil {
		key = "last_trade_price"
	}
	price, ok := parseRHFloat(row[key])
	if !ok || price <= 0 {
		return 0, fmt.Errorf("%s: %s is not a finite positive number", what, key)
	}
	return price, nil
}

func (r *rhReader) optionChain(ctx context.Context, ticker string) (string, error) {
	const what = "stock instrument"
	row, err := r.symbolRow(ctx, "/instruments/", "symbol", ticker, what)
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(rhText(row, "tradable_chain_id"))
	if id == "" {
		return "", fmt.Errorf("%s: %s has no option chain", what, ticker)
	}
	return id, nil
}

func (r *rhReader) optionExpiries(ctx context.Context, ticker, chain string) ([]time.Time, error) {
	const what = "option chain"
	body, err := r.object(ctx, r.client.api.base+"/options/chains/"+url.PathEscape(chain)+"/", what)
	if err != nil {
		return nil, err
	}
	if symbol := rhText(body, "symbol"); symbol != "" && !strings.EqualFold(symbol, ticker) {
		return nil, fmt.Errorf("%s: the chain is for %q, not for %s", what, symbol, ticker)
	}
	dates, ok := body["expiration_dates"].([]any)
	if !ok || len(dates) == 0 {
		return nil, fmt.Errorf("%s: response has no expiration dates", what)
	}
	out := make([]time.Time, len(dates))
	for i, raw := range dates {
		text, _ := raw.(string)
		if out[i], err = time.Parse(time.DateOnly, text); err != nil {
			return nil, fmt.Errorf("%s: expiration date %d is not a YYYY-MM-DD date", what, i+1)
		}
	}
	return out, nil
}

func (r *rhReader) optionInstruments(ctx context.Context, chain string, want rhOptionContract) ([]map[string]any, error) {
	const what = "option contracts"
	query := url.Values{"chain_id": {chain}, "chain_symbol": {want.underlying}, "state": {"active"}, "expiration_dates": {want.expiry}, "type": {want.optionType}}
	if want.strike > 0 {
		query.Set("strike_price", strategyengine.PythonRepr(want.strike))
	}
	var out []map[string]any
	list := rhListing{what: what, host: r.client.api, path: "/options/instruments/?" + query.Encode(), cap: rhPageCap,
		tooBig: fmt.Sprintf("%s: more than %d pages", what, rhPageCap), repeat: what + ": page %d repeats a next link"}
	err := r.pages(ctx, list, func(page int, rows []any, _ bool) (bool, error) {
		for index, raw := range rows {
			row, ok := raw.(map[string]any)
			if !ok {
				return true, fmt.Errorf("%s: page %d row %d is not an object", what, page, index)
			}
			strike, ok := parseRHFloat(row["strike_price"])
			if !ok {
				return true, fmt.Errorf("%s: page %d row %d has no strike", what, page, index)
			}
			if rhText(row, "chain_symbol") == want.underlying && rhText(row, "expiration_date") == want.expiry && rhText(row, "type") == want.optionType &&
				strike > 0 && (want.strike <= 0 || strike == want.strike) {
				out = append(out, row)
			}
		}
		return false, nil
	})
	return out, err
}

func (r *rhReader) optionStrikes(ctx context.Context, chain string, want rhOptionContract) ([]float64, error) {
	rows, err := r.optionInstruments(ctx, chain, want)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("option contracts: no %s %s contract expires on %s", want.underlying, want.optionType, want.expiry)
	}
	out := make([]float64, len(rows))
	for i, row := range rows {
		out[i], _ = parseRHFloat(row["strike_price"])
	}
	return out, nil
}

func (r *rhReader) optionLink(ctx context.Context, chain string, want rhOptionContract) (string, error) {
	rows, err := r.optionInstruments(ctx, chain, want)
	if err != nil {
		return "", err
	}
	if len(rows) != 1 {
		return "", fmt.Errorf("%w: %d contracts for %s, expected exactly one", errOptionNoContract, len(rows), want.text())
	}
	link := rhText(rows[0], "url")
	if !r.client.api.owns(link) {
		return "", fmt.Errorf("%w: the contract link is not https on %s", errOptionMalformed, r.client.api.name)
	}
	return link, nil
}

func (r *rhReader) optionQuote(ctx context.Context, link string) (rhOptionQuote, error) {
	rows, err := r.resultRows(ctx, "/marketdata/options/", url.Values{"instruments": {link}}, "option quote")
	if err != nil {
		return rhOptionQuote{}, err
	}
	if len(rows) != 1 {
		return rhOptionQuote{}, errOptionNoMarketData
	}
	row, ok := rows[0].(map[string]any)
	if !ok {
		return rhOptionQuote{}, errOptionNoMarketData
	}
	if named := rhText(row, "instrument"); named != "" && named != link {
		return rhOptionQuote{}, errOptionWrongContract
	}
	var q rhOptionQuote
	number := func(key string) (value float64, blank bool) {
		raw := row[key]
		if text, isText := raw.(string); raw == nil || isText && strings.TrimSpace(text) == "" {
			return 0, true
		}
		value, ok := parseRHFloat(raw)
		if !ok {
			err = errOptionMalformed
		}
		return value, false
	}
	q.mark, q.blank = number("adjusted_mark_price")
	for key, out := range map[string]*float64{"delta": &q.greeks.Delta, "gamma": &q.greeks.Gamma, "theta": &q.greeks.Theta, "vega": &q.greeks.Vega} {
		*out, _ = number(key)
	}
	return q, err
}

func nearestOptionExpiry(dates []time.Time, target time.Time) time.Time {
	best := dates[0]
	for _, day := range dates[1:] {
		if day.Sub(target).Abs() < best.Sub(target).Abs() {
			best = day
		}
	}
	return best
}

func nearestOptionStrike(strikes []float64, target float64) float64 {
	best := strikes[0]
	for _, strike := range strikes[1:] {
		if math.Abs(strike-target) < math.Abs(best-target) {
			best = strike
		}
	}
	return best
}
