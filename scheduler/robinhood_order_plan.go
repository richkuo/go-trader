package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"regexp"
	"strconv"
	"strings"

	"trading-scheduler/strategyengine"
)

const (
	rhDecimalMinExponent = -30
	rhDecimalMaxAdjusted = 15
	rhSizingPrecision    = 100
	rhWireStepCap        = 64
	rhQuantityTolerance  = 1e-9
)

type rhDecimal struct {
	coef *big.Int
	exp  int
}

var (
	rhDecimalText      = regexp.MustCompile(`^([+-]?)(?:(\d+)(?:\.(\d*))?|\.(\d+))(?:[eE]([+-]?\d+))?$`)
	rhFloorQuotientCap = rhPowerOfTen(36)
	rhBuyLimitHeadroom = rhDecimal{coef: big.NewInt(5), exp: -3}
	rhSellOneStep      = rhDecimal{coef: big.NewInt(1), exp: -6}

	errRHInexact            = errors.New("Inexact")
	errRHInvalidOperation   = errors.New("InvalidOperation: [<class 'decimal.InvalidOperation'>]")
	errRHDivisionImpossible = errors.New("InvalidOperation: [<class 'decimal.DivisionImpossible'>]")
)

func rhPowerOfTen(n int) *big.Int {
	return new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(n)), nil)
}

func rhDecimalParts(text string) (d rhDecimal, digits string, ok bool) {
	m := rhDecimalText.FindStringSubmatch(strings.TrimSpace(text))
	if m == nil {
		return rhDecimal{}, "", false
	}
	fraction := m[3] + m[4]
	digits = strings.TrimLeft(m[2]+fraction, "0")
	if digits == "" {
		return rhDecimal{coef: new(big.Int)}, "", true
	}
	exp := 0
	if m[5] != "" {
		n, err := strconv.Atoi(m[5])
		if err != nil || n > 1<<20 || n < -(1<<20) {
			return rhDecimal{}, "", false
		}
		exp = n
	}
	exp -= len(fraction)
	trimmed := strings.TrimRight(digits, "0")
	exp += len(digits) - len(trimmed)
	if len(trimmed) > 1<<10 {
		return rhDecimal{}, "", false
	}
	coef, _ := new(big.Int).SetString(m[1]+trimmed, 10)
	return rhDecimal{coef: coef, exp: exp}, trimmed, true
}

func rhNumberText(v any) (string, bool) {
	switch x := v.(type) {
	case string:
		return x, true
	case json.Number:
		if !strings.ContainsAny(string(x), ".eE") {
			return string(x), true
		}
		f, ok := strategyengine.PythonFloat(x)
		if !ok || math.IsInf(f, 0) || math.IsNaN(f) {
			return "", false
		}
		return rhFloatText(f), true
	case float64:
		if math.IsInf(x, 0) || math.IsNaN(x) {
			return "", false
		}
		return rhFloatText(x), true
	}
	return "", false
}

func rhFloatText(f float64) string { return string(strategyengine.PythonJSON(f)) }

func parseRHDecimal(v any) (rhDecimal, bool) {
	text, ok := rhNumberText(v)
	if !ok {
		return rhDecimal{}, false
	}
	d, digits, ok := rhDecimalParts(text)
	if !ok {
		return rhDecimal{}, false
	}
	if d.sign() != 0 && (d.exp < rhDecimalMinExponent || d.exp+len(digits)-1 > rhDecimalMaxAdjusted) {
		return rhDecimal{}, false
	}
	return d, true
}

func parseRHFloat(v any) (float64, bool) {
	text, ok := rhNumberText(v)
	if !ok {
		return 0, false
	}
	text = strings.TrimSpace(text)
	if !rhDecimalText.MatchString(text) {
		return 0, false
	}
	f, _ := strconv.ParseFloat(text, 64)
	return f, !math.IsInf(f, 0) && !math.IsNaN(f)
}

func rhFloatDecimal(f float64) rhDecimal {
	d, _, _ := rhDecimalParts(rhFloatText(f))
	return d
}

func (d rhDecimal) sign() int { return d.coef.Sign() }

func (d rhDecimal) digits() int { return len(new(big.Int).Abs(d.coef).String()) }

func (d rhDecimal) aligned(o rhDecimal) (a, b *big.Int, exp int) {
	exp = min(d.exp, o.exp)
	return new(big.Int).Mul(d.coef, rhPowerOfTen(d.exp-exp)), new(big.Int).Mul(o.coef, rhPowerOfTen(o.exp-exp)), exp
}

func (d rhDecimal) cmp(o rhDecimal) int {
	a, b, _ := d.aligned(o)
	return a.Cmp(b)
}

func (d rhDecimal) add(o rhDecimal) (rhDecimal, error) {
	a, b, exp := d.aligned(o)
	return rhDecimal{coef: a.Add(a, b), exp: exp}.exact()
}

func (d rhDecimal) sub(o rhDecimal) (rhDecimal, error) {
	return d.add(rhDecimal{coef: new(big.Int).Neg(o.coef), exp: o.exp})
}

func (d rhDecimal) mul(o rhDecimal) (rhDecimal, error) {
	return rhDecimal{coef: new(big.Int).Mul(d.coef, o.coef), exp: d.exp + o.exp}.exact()
}

func (d rhDecimal) exact() (rhDecimal, error) {
	drop := d.digits() - rhSizingPrecision
	if drop <= 0 {
		return d, nil
	}
	q, r := new(big.Int).QuoRem(d.coef, rhPowerOfTen(drop), new(big.Int))
	if r.Sign() != 0 {
		return rhDecimal{}, errRHInexact
	}
	return rhDecimal{coef: q, exp: d.exp + drop}, nil
}

func (d rhDecimal) steps(step rhDecimal) (count, rest *big.Int, err error) {
	a, b, _ := d.aligned(step)
	count, rest = new(big.Int).QuoRem(a, b, new(big.Int))
	if len(count.String()) > rhSizingPrecision {
		return nil, nil, errRHDivisionImpossible
	}
	return count, rest, nil
}

func (d rhDecimal) floorPlaces(places int) (rhDecimal, error) {
	exp := -places
	if d.exp >= exp {
		out := rhDecimal{coef: new(big.Int).Mul(d.coef, rhPowerOfTen(d.exp-exp)), exp: exp}
		if out.digits() > rhSizingPrecision {
			return rhDecimal{}, errRHInvalidOperation
		}
		return out, nil
	}
	out := rhDecimal{coef: new(big.Int).Quo(d.coef, rhPowerOfTen(exp-d.exp)), exp: exp}
	if out.digits() > rhSizingPrecision {
		return rhDecimal{}, errRHInvalidOperation
	}
	return out, nil
}

func (d rhDecimal) text() string {
	digits := new(big.Int).Abs(d.coef).String()
	sign := ""
	if d.sign() < 0 {
		sign = "-"
	}
	if d.exp >= 0 {
		if d.sign() == 0 {
			return "0"
		}
		return sign + digits + strings.Repeat("0", d.exp)
	}
	places := -d.exp
	if len(digits) <= places {
		digits = strings.Repeat("0", places-len(digits)+1) + digits
	}
	return sign + digits[:len(digits)-places] + "." + digits[len(digits)-places:]
}

func (d rhDecimal) float() float64 {
	f, _ := strconv.ParseFloat(d.coef.String()+"e"+strconv.Itoa(d.exp), 64)
	return f
}

func (d rhDecimal) wire() (float64, bool) {
	f := d.float()
	return f, !math.IsInf(f, 0) && rhFloatDecimal(f).cmp(d) == 0
}

func rhOptionalText(d *rhDecimal) string {
	if d == nil {
		return "none"
	}
	return d.text()
}

func rhOptionalFloat(d *rhDecimal) *float64 {
	if d == nil {
		return nil
	}
	f := d.float()
	return &f
}

func rhErrorClass(err error) string {
	class, _, _ := strings.Cut(err.Error(), ":")
	return class
}

type rhQuantityRules struct {
	min, increment rhDecimal
	max            *rhDecimal
}

func rhPairQuantityRules(row map[string]any, symbol string) (rhQuantityRules, error) {
	want := strings.ToUpper(strings.TrimSpace(symbol))
	read := func(key string, required, positive bool) (*rhDecimal, error) {
		raw := row[key]
		if raw == nil {
			if required {
				return nil, fmt.Errorf("currency pairs: the %s pair has no %s", want, key)
			}
			return nil, nil
		}
		d, ok := parseRHDecimal(raw)
		switch {
		case !ok:
			return nil, fmt.Errorf("currency pairs: the %s pair %s %s is not a bounded finite decimal", want, key, strategyengine.PythonRepr(raw))
		case positive && d.sign() <= 0:
			return nil, fmt.Errorf("currency pairs: the %s pair %s %s is not positive", want, key, strategyengine.PythonRepr(raw))
		case d.sign() < 0:
			return nil, fmt.Errorf("currency pairs: the %s pair %s %s is negative", want, key, strategyengine.PythonRepr(raw))
		}
		return &d, nil
	}
	minimum, err := read("min_order_size", true, false)
	if err != nil {
		return rhQuantityRules{}, err
	}
	increment, err := read("min_order_quantity_increment", true, true)
	if err != nil {
		return rhQuantityRules{}, err
	}
	maximum, err := read("max_order_size", false, true)
	if err != nil {
		return rhQuantityRules{}, err
	}
	return rhQuantityRules{min: *minimum, increment: *increment, max: maximum}, nil
}

func rhPairPriceIncrement(row map[string]any) (*rhDecimal, string) {
	raw := row["min_order_price_increment"]
	if raw == nil {
		return nil, "the pair has no min_order_price_increment"
	}
	d, ok := parseRHDecimal(raw)
	if !ok {
		return nil, fmt.Sprintf("the pair min_order_price_increment %s is not a bounded finite decimal", strategyengine.PythonRepr(raw))
	}
	if d.sign() <= 0 {
		return nil, fmt.Sprintf("the pair min_order_price_increment %s is not positive", strategyengine.PythonRepr(raw))
	}
	return &d, ""
}

func planRobinhoodSell(asked, available rhDecimal, rules rhQuantityRules, closeKind string, soleOwner bool) (*RobinhoodSellSizing, error) {
	refuse := func(reason string, sent *rhDecimal) (*RobinhoodSellSizing, error) {
		return nil, fmt.Errorf("sell refused before sending: %s (requested R=%s, available A=%s, min_order_size M=%s, increment I=%s, max_order_size=%s, computed S=%s)",
			reason, asked.text(), available.text(), rules.min.text(), rules.increment.text(), rhOptionalText(rules.max), rhOptionalText(sent))
	}
	failed := func(err error) (*RobinhoodSellSizing, error) {
		return refuse(fmt.Sprintf("exact decimal sizing failed (%s)", rhErrorClass(err)), nil)
	}
	if asked.sign() <= 0 {
		return refuse("the requested quantity is not positive", nil)
	}
	room, err := available.sub(asked)
	if err != nil {
		return failed(err)
	}
	sweep := closeKind == robinhoodCloseKindWhole && soleOwner && room.sign() > 0 && room.cmp(rules.min) < 0
	target := asked
	if sweep || available.cmp(asked) < 0 {
		target = available
	}
	if target.sign() <= 0 {
		return refuse("the account has no sellable quantity", &target)
	}
	units, _, err := target.steps(rules.increment)
	if err != nil {
		return failed(err)
	}
	if units.Cmp(rhFloorQuotientCap) > 0 {
		return refuse("the quantity is too many increments to floor exactly", &target)
	}
	sent, err := rhDecimal{coef: units}.mul(rules.increment)
	if err != nil {
		return failed(err)
	}
	residue, err := available.sub(sent)
	if err != nil {
		return failed(err)
	}
	switch {
	case sent.sign() <= 0:
		return refuse("the quantity floors to zero at the pair increment", &sent)
	case sent.cmp(rules.min) < 0:
		return refuse("the quantity is below the venue minimum", &sent)
	case rules.max != nil && sent.cmp(*rules.max) > 0:
		return refuse("the quantity is above the venue maximum", &sent)
	}
	wire, ok := sent.wire()
	if !ok {
		return refuse("the floored quantity has no exact JSON number form", &sent)
	}
	out := &RobinhoodSellSizing{
		AskedQuantity: asked.float(), AccountAvailable: available.float(), SentQuantity: wire,
		MinOrderSize: rules.min.float(), QuantityIncrement: rules.increment.float(),
		CloseKind: closeKind, SoleOwner: soleOwner, Swept: sweep && sent.cmp(asked) > 0, Capped: sent.cmp(asked) != 0,
		AccountShort: available.cmp(asked) < 0, ResidueQuantity: residue.float(),
	}
	if rules.max != nil {
		out.MaxOrderSize = rules.max.float()
	}
	return out, nil
}

func planRobinhoodBuy(budget, ask rhDecimal, rules rhQuantityRules, priceIncrement rhDecimal) (*RobinhoodBuySizing, error) {
	var limit, sent *rhDecimal
	refuse := func(reason string) (*RobinhoodBuySizing, error) {
		return nil, fmt.Errorf("buy refused before sending: %s (budget B=%s, ask a=%s, price_increment P=%s, quantity increment I=%s, min_order_size M=%s, max_order_size X=%s, headroom H=%s, limit L=%s, quantity Q=%s)",
			reason, budget.text(), ask.text(), priceIncrement.text(), rules.increment.text(), rules.min.text(), rhOptionalText(rules.max), rhBuyLimitHeadroom.text(), rhOptionalText(limit), rhOptionalText(sent))
	}
	failed := func(err error) (*RobinhoodBuySizing, error) {
		return refuse(fmt.Sprintf("exact decimal sizing failed (%s)", rhErrorClass(err)))
	}
	if budget.sign() <= 0 {
		return refuse("the budget is not positive")
	}
	if ask.sign() <= 0 {
		return refuse("the ask is not positive")
	}
	factor, err := rhDecimal{coef: big.NewInt(1)}.add(rhBuyLimitHeadroom)
	if err != nil {
		return failed(err)
	}
	target, err := ask.mul(factor)
	if err != nil {
		return failed(err)
	}
	steps, rest, err := target.steps(priceIncrement)
	if err != nil {
		return failed(err)
	}
	if steps.Cmp(rhFloorQuotientCap) > 0 {
		return refuse("the limit is too many price increments to round exactly")
	}
	if rest.Sign() > 0 {
		steps.Add(steps, big.NewInt(1))
	}
	price, err := rhDecimal{coef: steps}.mul(priceIncrement)
	if err != nil {
		return failed(err)
	}
	limit = &price
	unitCost, err := price.mul(rules.increment)
	if err != nil {
		return failed(err)
	}
	units, _, err := budget.steps(unitCost)
	if err != nil {
		return failed(err)
	}
	if units.Cmp(rhFloorQuotientCap) > 0 {
		return refuse("the quantity is too many increments to floor exactly")
	}
	quantity, err := rhDecimal{coef: units}.mul(rules.increment)
	if err != nil {
		return failed(err)
	}
	sent = &quantity
	capped := false
	if rules.max != nil && quantity.cmp(*rules.max) > 0 {
		most, _, err := rules.max.steps(rules.increment)
		if err != nil {
			return failed(err)
		}
		if most.Cmp(rhFloorQuotientCap) > 0 {
			return refuse("the maximum is too many increments to floor exactly")
		}
		if quantity, err = (rhDecimal{coef: most}).mul(rules.increment); err != nil {
			return failed(err)
		}
		capped = true
	}
	cost, err := quantity.mul(price)
	if err != nil {
		return failed(err)
	}
	switch {
	case price.cmp(ask) < 0:
		return refuse("the limit is below the ask")
	case quantity.sign() <= 0:
		return refuse("the budget floors to zero quantity at the pair increment")
	case quantity.cmp(rules.min) < 0:
		return refuse("the quantity is below the venue minimum")
	case cost.cmp(budget) > 0:
		return refuse("the order notional is above the budget")
	}
	wireQuantity, ok := quantity.wire()
	if !ok {
		return refuse("the floored quantity has no exact JSON number form")
	}
	wireLimit, ok := price.wire()
	if !ok {
		return refuse("the limit price has no exact JSON number form")
	}
	return &RobinhoodBuySizing{
		BudgetUSD: budget.float(), AskPrice: ask.float(), LimitPrice: wireLimit, PriceIncrement: priceIncrement.float(),
		Headroom: rhBuyLimitHeadroom.float(), SentQuantity: wireQuantity, MinOrderSize: rules.min.float(),
		QuantityIncrement: rules.increment.float(), MaxOrderSize: rhOptionalFloat(rules.max), MaxCostUSD: cost.float(), CappedByMax: capped,
	}, nil
}

func rhRoundPrice(price float64) float64 {
	places := 2
	if price <= 1e-2 {
		places = 6
	} else if price < 1 {
		places = 4
	}
	f, _ := strconv.ParseFloat(strconv.FormatFloat(price, 'f', places, 64), 64)
	return f
}

func rhSellPriceDecimals(bid rhDecimal) int {
	if bid.cmp(rhDecimal{coef: big.NewInt(1), exp: -2}) <= 0 {
		return 6
	}
	if bid.cmp(rhDecimal{coef: big.NewInt(1)}) < 0 {
		return 4
	}
	return 2
}

func rhWireAtOrBelow(limit rhDecimal) (float64, bool) {
	wire := min(limit.float(), math.MaxFloat64)
	for step := 0; rhFloatDecimal(wire).cmp(limit) > 0; step++ {
		if step >= rhWireStepCap {
			return 0, false
		}
		wire = math.Nextafter(wire, 0)
	}
	return wire, wire > 0
}

func rhLeast(first rhDecimal, rest ...*rhDecimal) rhDecimal {
	for _, d := range rest {
		if d != nil && d.cmp(first) < 0 {
			first = *d
		}
	}
	return first
}

func planRobinhoodSellPrice(bidRaw any, bidFloat float64, increment *rhDecimal, problem string, today float64) *RobinhoodSellPrice {
	out := &RobinhoodSellPrice{BidPrice: bidFloat, TodayPrice: today, PriceIncrement: rhOptionalFloat(increment)}
	if increment == nil {
		out.PriceIncrementProblem = problem
	}
	exactBid := rhFloatDecimal(bidFloat)
	bid, ok := parseRHDecimal(bidRaw)
	if !ok || bid.sign() <= 0 {
		bid = exactBid
	}
	out.PriceDecimals = rhSellPriceDecimals(bid)
	var exactToday *rhDecimal
	if today > 0 {
		d := rhFloatDecimal(today)
		exactToday = &d
	}
	fallback := func(reason string) *RobinhoodSellPrice {
		out.FallbackReason, out.Rule = reason, robinhoodSellPriceWireFloor
		wire, ok := rhWireAtOrBelow(rhLeast(exactBid, &bid, exactToday))
		if !ok {
			wire = bidFloat
			if today > 0 {
				wire = min(bidFloat, today)
			}
		}
		out.SentPrice = wire
		return out
	}
	candidate, err := bid.floorPlaces(out.PriceDecimals)
	if err != nil {
		return fallback(err.Error())
	}
	rule := robinhoodSellPriceFloorDecimals
	if increment != nil {
		units, _, err := candidate.steps(*increment)
		if err != nil {
			return fallback(err.Error())
		}
		if units.Cmp(rhFloorQuotientCap) > 0 {
			return fallback("ValueError: the price is too many increments to floor exactly")
		}
		if candidate, err = (rhDecimal{coef: units}).mul(*increment); err != nil {
			return fallback(err.Error())
		}
		rule = robinhoodSellPriceFloorIncrement
	}
	limit := candidate
	switch {
	case candidate.sign() > 0:
		limit = rhLeast(candidate, &bid, exactToday)
	case exactToday != nil:
		limit, rule = *exactToday, robinhoodSellPriceRoundFallback
	case increment != nil:
		limit, rule = *increment, robinhoodSellPriceOneStep
	default:
		limit, rule = rhSellOneStep, robinhoodSellPriceOneStep
	}
	wire, ok := rhWireAtOrBelow(limit)
	if !ok {
		return fallback("ValueError: the price has no finite positive JSON number form")
	}
	if (rule == robinhoodSellPriceFloorIncrement || rule == robinhoodSellPriceFloorDecimals) && rhFloatDecimal(wire).cmp(candidate) != 0 {
		rule = robinhoodSellPriceWireFloor
	}
	out.SentPrice, out.Rule = wire, rule
	return out
}
