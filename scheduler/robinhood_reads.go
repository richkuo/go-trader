package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"
	"time"

	"trading-scheduler/strategyengine"
)

const (
	rhReadBudget      = 30 * time.Second
	rhAccountDeadline = 15 * time.Second
	rhHoldingsPageCap = 50
	rhPageCap         = 20
	rhHoldingsError   = "Robinhood holdings read failed:"
)

type rhReader struct {
	session *rhSession
	client  *rhClient
	token   rhToken
	renewed bool
}

func newRHReader(ctx context.Context, session *rhSession) (*rhReader, error) {
	token, err := session.acquire(ctx)
	if err != nil {
		return nil, err
	}
	return &rhReader{session: session, client: session.client, token: token}, nil
}

func (r *rhReader) fetch(ctx context.Context, address string) (rhReply, error) {
	for {
		reply, failed := r.client.roundTrip(ctx, rhCall{method: "GET", url: address, contentType: rhFormContent, authorization: r.token.authorization()})
		if failed != nil {
			return reply, failed
		}
		if reply.status != 401 {
			return reply, nil
		}
		r.session.refuse(r.token)
		if r.renewed {
			return reply, nil
		}
		r.renewed = true
		token, err := r.session.acquire(ctx)
		if err != nil {
			return reply, fmt.Errorf("the session was refused and no new login worked: %w", err)
		}
		r.token = token
	}
}

func (r *rhReader) redact(text string) string { return r.session.redact(text) }

func (r *rhReader) object(ctx context.Context, address, what string) (map[string]any, error) {
	reply, err := r.fetch(ctx, address)
	if err != nil {
		return nil, fmt.Errorf("%s: request failed (%v)", what, err)
	}
	if reply.status != 200 {
		return nil, &upstreamStatusError{reply.status, fmt.Sprintf("%s: HTTP status %d", what, reply.status)}
	}
	v, ok := reply.document()
	if !ok {
		return nil, fmt.Errorf("%s: response is not valid JSON", what)
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s: response is not a JSON object", what)
	}
	return m, nil
}

type rhListing struct {
	what   string
	host   rhHost
	path   string
	cap    int
	tooBig string
	repeat string
}

func (r *rhReader) pages(ctx context.Context, list rhListing, visit func(page int, rows []any, last bool) (stop bool, err error)) error {
	requested := map[string]bool{}
	address := list.host.base + list.path
	for page := 1; address != ""; page++ {
		if page > list.cap {
			return errors.New(list.tooBig)
		}
		if requested[address] {
			return fmt.Errorf(list.repeat, page)
		}
		requested[address] = true
		where := strings.TrimSpace(fmt.Sprintf("%s page %d", list.what, page))
		body, err := r.object(ctx, address, where)
		if err != nil {
			return err
		}
		rows, ok := body["results"].([]any)
		if !ok {
			return fmt.Errorf("%s: response has no results list", where)
		}
		next, present := body["next"]
		if !present {
			return fmt.Errorf("%s: response has no next key", where)
		}
		address = ""
		if next != nil {
			link, ok := next.(string)
			if !ok {
				return fmt.Errorf("%s: next link is not a string", where)
			}
			if link != "" && !list.host.owns(link) {
				return fmt.Errorf("%s: next link is not https on %s", where, list.host.name)
			}
			address = link
		}
		if stop, err := visit(page, rows, address == ""); err != nil || stop {
			return err
		}
	}
	return nil
}

func rhCurrencyCode(row map[string]any, key string) string {
	currency, _ := row[key].(map[string]any)
	return strings.ToUpper(strings.TrimSpace(rhText(currency, "code")))
}

func (r *rhReader) pairRows(ctx context.Context) ([]map[string]any, error) {
	var out []map[string]any
	list := rhListing{what: "currency pairs", host: r.client.nummus, path: "/currency_pairs/", cap: rhPageCap,
		tooBig: fmt.Sprintf("currency pairs: more than %d pages", rhPageCap), repeat: "currency pairs: page %d repeats a next link"}
	err := r.pages(ctx, list, func(_ int, rows []any, _ bool) (bool, error) {
		for _, raw := range rows {
			if row, ok := raw.(map[string]any); ok {
				out = append(out, row)
			}
		}
		return false, nil
	})
	return out, err
}

func rhPairFor(rows []map[string]any, symbol string) (string, map[string]any, error) {
	want := strings.ToUpper(strings.TrimSpace(symbol))
	var matches []map[string]any
	for _, row := range rows {
		if code := rhCurrencyCode(row, "asset_currency"); code != "" && code == want {
			matches = append(matches, row)
		}
	}
	if len(matches) > 1 {
		var usd []map[string]any
		for _, row := range matches {
			if rhCurrencyCode(row, "quote_currency") == "USD" {
				usd = append(usd, row)
			}
		}
		matches = usd
	}
	if len(matches) != 1 {
		return "", nil, fmt.Errorf("currency pairs: %d tradable pairs match %s, expected exactly one", len(matches), want)
	}
	id := strings.TrimSpace(rhText(matches[0], "id"))
	if id == "" {
		return "", nil, fmt.Errorf("currency pairs: the %s pair has no id", want)
	}
	return id, matches[0], nil
}

func (r *rhReader) pair(ctx context.Context, symbol string) (string, map[string]any, error) {
	rows, err := r.pairRows(ctx)
	if err != nil {
		return "", nil, err
	}
	return rhPairFor(rows, symbol)
}

func (r *rhReader) accountID(parent context.Context, expected string) (string, error) {
	ctx, cancel := context.WithTimeout(parent, rhAccountDeadline)
	defer cancel()
	body, err := r.object(ctx, r.client.nummus.base+"/accounts/", "crypto account")
	if err != nil {
		return "", err
	}
	rows, ok := body["results"].([]any)
	if !ok {
		return "", errors.New("crypto account: response has no results list")
	}
	var ids []string
	for _, raw := range rows {
		row, _ := raw.(map[string]any)
		if id := strings.TrimSpace(rhText(row, "id")); id != "" {
			ids = append(ids, id)
		}
	}
	if len(ids) != 1 || len(rows) != 1 {
		return "", fmt.Errorf("crypto account: %d account rows, expected exactly one with an id", len(rows))
	}
	if expected != "" && ids[0] != expected {
		return "", errors.New("crypto account: the account id differs from the attempt's account")
	}
	return ids[0], nil
}

type rhHolding struct {
	symbol       string
	quantity     float64
	avgPrice     float64
	rawQuantity  any
	rawAvailable any
	hasAvailable bool
}

func parseRHHolding(raw any, page, index int) (*rhHolding, error) {
	fail := func(text string) (*rhHolding, error) {
		return nil, fmt.Errorf("page %d row %d: %s", page, index, text)
	}
	row, ok := raw.(map[string]any)
	if !ok {
		return fail("row is not an object")
	}
	rawQuantity, ok := row["quantity"]
	if !ok {
		return fail("quantity is missing")
	}
	quantity, ok := parseRHFloat(rawQuantity)
	switch {
	case !ok:
		return fail("quantity is not a finite number")
	case quantity < 0:
		return fail("quantity is negative")
	case quantity == 0:
		return nil, nil
	}
	symbol := rhCurrencyCode(row, "currency")
	if symbol == "" {
		return fail("held row has no currency code")
	}
	h := &rhHolding{symbol: symbol, quantity: quantity, rawQuantity: rawQuantity}
	h.rawAvailable, h.hasAvailable = row["quantity_available"]
	if bases, _ := row["cost_bases"].([]any); len(bases) > 0 {
		first, _ := bases[0].(map[string]any)
		if basis, ok := parseRHFloat(first["direct_cost_basis"]); ok && basis >= 0 && !math.IsInf(basis/quantity, 0) {
			h.avgPrice = basis / quantity
		}
	}
	return h, nil
}

func (r *rhReader) holdings(parent context.Context) ([]*rhHolding, error) {
	ctx, cancel := context.WithTimeout(parent, rhAccountDeadline)
	defer cancel()
	var out []*rhHolding
	seen := map[string]bool{}
	list := rhListing{host: r.client.nummus, path: "/holdings/", cap: rhHoldingsPageCap,
		tooBig: fmt.Sprintf("more than %d holdings pages", rhHoldingsPageCap), repeat: "page %d: repeated next link"}
	err := r.pages(ctx, list, func(page int, rows []any, _ bool) (bool, error) {
		for index, raw := range rows {
			h, err := parseRHHolding(raw, page, index)
			if err != nil {
				return true, err
			}
			if h == nil {
				continue
			}
			if seen[h.symbol] {
				return true, fmt.Errorf("page %d row %d: duplicate holding for %s", page, index, h.symbol)
			}
			seen[h.symbol] = true
			out = append(out, h)
		}
		return false, nil
	})
	if err != nil {
		return nil, fmt.Errorf("%s %w", rhHoldingsError, err)
	}
	return out, nil
}

type rhHeldAmounts struct{ quantity, available rhDecimal }

func (r *rhReader) held(ctx context.Context, symbol string) (rhHeldAmounts, error) {
	rows, err := r.holdings(ctx)
	if err != nil {
		return rhHeldAmounts{}, err
	}
	want := strings.ToUpper(strings.TrimSpace(symbol))
	for _, h := range rows {
		if h.symbol != want {
			continue
		}
		fail := func(format string, args ...any) (rhHeldAmounts, error) {
			return rhHeldAmounts{}, fmt.Errorf(rhHoldingsError+" the "+want+" "+format, args...)
		}
		if !h.hasAvailable {
			return fail("holding has no quantity_available")
		}
		available, ok := parseRHDecimal(h.rawAvailable)
		if !ok {
			return fail("quantity_available %s is not a bounded finite decimal", strategyengine.PythonRepr(h.rawAvailable))
		}
		if available.sign() < 0 {
			return fail("quantity_available %s is negative", strategyengine.PythonRepr(h.rawAvailable))
		}
		quantity, ok := parseRHDecimal(h.rawQuantity)
		if !ok {
			return fail("quantity %s is not a bounded finite decimal", strategyengine.PythonRepr(h.rawQuantity))
		}
		if available.cmp(quantity) > 0 {
			return fail("quantity_available %s is above the quantity %s", strategyengine.PythonRepr(h.rawAvailable), strategyengine.PythonRepr(h.rawQuantity))
		}
		return rhHeldAmounts{quantity: quantity, available: available}, nil
	}
	zero, _ := parseRHDecimal("0")
	return rhHeldAmounts{quantity: zero, available: zero}, nil
}

func (r *rhReader) quote(ctx context.Context, pairID string) (map[string]any, error) {
	return r.object(ctx, r.client.api.base+"/marketdata/forex/quotes/"+url.PathEscape(pairID)+"/", "crypto quote")
}

func (r *rhReader) orderPrice(ctx context.Context, pairID, side string) (float64, any, error) {
	body, err := r.quote(ctx, pairID)
	if err != nil {
		return 0, nil, err
	}
	key := "bid_price"
	if side == "buy" {
		key = "ask_price"
	}
	price, ok := parseRHFloat(body[key])
	if !ok || price <= 0 {
		return 0, nil, fmt.Errorf("crypto quote: %s %s is not a finite positive number", key, strategyengine.PythonRepr(body[key]))
	}
	return price, body[key], nil
}

func (r *rhReader) balance(ctx context.Context) (float64, error) {
	body, err := r.object(ctx, r.client.api.base+"/accounts/?default_to_all_accounts=true", "account profile")
	if err != nil {
		return 0, err
	}
	rows, _ := body["results"].([]any)
	if len(rows) == 0 {
		return 0, errors.New("account profile: response has no account row")
	}
	row, ok := rows[0].(map[string]any)
	if !ok {
		return 0, errors.New("account profile: the account row is not an object")
	}
	for _, key := range []string{"crypto_buying_power", "portfolio_cash"} {
		raw, present := row[key]
		if !present {
			continue
		}
		value, ok := parseRHFloat(raw)
		if !ok {
			return 0, fmt.Errorf("account profile: %s is not a finite number", key)
		}
		if value > 0 || key == "portfolio_cash" {
			return value, nil
		}
	}
	return 0, nil
}

func fetchRobinhoodPositions(session *rhSession) (*RobinhoodPositionsResult, error) {
	ctx, cancel := context.WithTimeout(shutdownReadOnlyCtx, rhReadBudget)
	defer cancel()
	out := &RobinhoodPositionsResult{Platform: "robinhood"}
	read := func() error {
		reader, err := newRHReader(ctx, session)
		if err != nil {
			return err
		}
		if out.AccountID, err = reader.accountID(ctx, ""); err != nil {
			return err
		}
		rows, err := reader.holdings(ctx)
		if err != nil {
			return err
		}
		for _, h := range rows {
			out.Positions = append(out.Positions, RobinhoodPositionJSON{Coin: h.symbol, Size: h.quantity, AvgPrice: h.avgPrice})
		}
		return nil
	}
	err := read()
	out.Timestamp = robinhoodTimestamp()
	if err != nil {
		out.AccountID, out.Positions, out.Error = "", nil, session.redact(err.Error())
		return out, fmt.Errorf("fetch positions failed: %s", out.Error)
	}
	return out, nil
}

func fetchRobinhoodBalance(session *rhSession) (float64, error) {
	ctx, cancel := context.WithTimeout(shutdownReadOnlyCtx, rhReadBudget)
	defer cancel()
	reader, err := newRHReader(ctx, session)
	if err == nil {
		var balance float64
		if balance, err = reader.balance(ctx); err == nil {
			return balance, nil
		}
	}
	return 0, fmt.Errorf("balance check robinhood: %s", session.redact(err.Error()))
}

func robinhoodTimestamp() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05.000000") + "+00:00"
}

func rhState(v any) string {
	s, _ := v.(string)
	return strings.ToLower(strings.TrimSpace(s))
}

func rhEvidenceText(v any) string {
	switch x := v.(type) {
	case bool:
		return strconv.FormatBool(x)
	case string:
		return x
	}
	text, _ := rhNumberText(v)
	return text
}

func rhOrderEvidence(order map[string]any) RobinhoodOrderEvidence {
	text := func(key string) string { return rhEvidenceText(order[key]) }
	return RobinhoodOrderEvidence{ID: text("id"), RefID: text("ref_id"), State: text("state"), Side: text("side"), CurrencyPairID: text("currency_pair_id"),
		AccountID: text("account_id"), Quantity: text("quantity"), Price: text("price"), CumulativeQuantity: text("cumulative_quantity"),
		AveragePrice: text("average_price"), CreatedAt: text("created_at")}
}

var (
	rhFeeContainerKeys = []string{"fee", "fees", "commission", "commission_paid", "total_fee", "totalFee", "estimated_fee", "regulatory_fee"}
	rhFeeValueKeys     = []string{"cost", "amount", "total", "value"}
)

func rhFeeValue(v any, inFee bool) (float64, bool) {
	switch x := v.(type) {
	case nil:
		return 0, false
	case map[string]any:
		keys := rhFeeContainerKeys
		if inFee {
			keys = rhFeeValueKeys
		}
		for _, key := range keys {
			if fee, ok := rhFeeValue(x[key], true); ok {
				return fee, true
			}
		}
		return 0, false
	case []any:
		total, found := 0.0, false
		for _, item := range x {
			if fee, ok := rhFeeValue(item, inFee); ok {
				total, found = total+fee, true
			}
		}
		return total, found
	}
	if !inFee {
		return 0, false
	}
	return strategyengine.PythonFloat(v)
}

func rhOrderFee(order map[string]any) float64 {
	usable := func(fee float64) float64 {
		if math.IsNaN(fee) || math.IsInf(fee, 0) || fee < 0 {
			return 0
		}
		return fee
	}
	for _, key := range rhFeeContainerKeys {
		if fee, ok := rhFeeValue(order[key], true); ok {
			return usable(fee)
		}
	}
	fee, _ := rhFeeValue(order["executions"], false)
	return usable(fee)
}

var rhTimeLayouts = []string{"2006-01-02T15:04:05Z07:00", "2006-01-02 15:04:05Z07:00", "2006-01-02T15:04:05-0700", "2006-01-02 15:04:05-0700", "2006-01-02T15:04:05-07", "2006-01-02T15:04Z07:00"}

func rhCreatedAtMs(v any) (int64, bool) {
	s, _ := v.(string)
	s = strings.TrimSpace(s)
	for _, layout := range rhTimeLayouts {
		if at, err := time.Parse(layout, s); err == nil {
			return int64(float64(at.UnixMicro()) / 1e6 * 1000), true
		}
	}
	return 0, false
}
