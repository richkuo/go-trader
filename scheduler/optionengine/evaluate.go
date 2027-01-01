package optionengine

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"

	"trading-scheduler/strategyengine"
)

const (
	MaxPositions = 4

	minScore          = 0.3
	momentumPeriod    = 14
	momentumThreshold = 5.0
	premiumUnit       = "underlying_unit"
	structureContract = "options_structures_v1"
)

type Strike struct {
	Value float64
	Text  string
}

type Platform interface {
	Name() string
	Expiry(targetDays int) (expiry string, days int, err error)
	Strike(expiry, optionType string, target float64) (Strike, error)
	Premium(optionType string, strike Strike, expiry string, days int, spot, vol float64) (Premium, error)
}

type Market interface {
	Spot() (float64, error)
	Volatility() Volatility
	MomentumCloses() ([]float64, error)
}

type Request struct {
	Strategy   string
	Underlying string
	Positions  string
	Regime     string
	Timestamp  string
}

type Action struct {
	Action        string  `json:"action"`
	OptionType    string  `json:"option_type"`
	Strike        float64 `json:"strike"`
	Expiry        string  `json:"expiry"`
	DTE           int     `json:"dte"`
	Premium       float64 `json:"premium"`
	PremiumUSD    float64 `json:"premium_usd"`
	Greeks        Greeks  `json:"greeks"`
	Quantity      int     `json:"quantity,omitempty"`
	WheelPhase    int     `json:"wheel_phase,omitempty"`
	StructureID   string  `json:"structure_id"`
	StructureLegs int     `json:"structure_legs"`
	Score         float64 `json:"score"`
	ScoreReason   string  `json:"score_reason"`

	strikeText string
}

type Document struct {
	Strategy          string   `json:"strategy"`
	Underlying        string   `json:"underlying"`
	Signal            int      `json:"signal"`
	SpotPrice         float64  `json:"spot_price"`
	Actions           []Action `json:"actions"`
	IVRank            *float64 `json:"iv_rank"`
	Regime            *string  `json:"regime"`
	Platform          string   `json:"platform"`
	PremiumUnit       string   `json:"premium_unit"`
	StructureContract string   `json:"structure_contract"`
	Timestamp         string   `json:"timestamp"`
	VolMetricsError   string   `json:"vol_metrics_error,omitempty"`
	SkipReason        string   `json:"skip_reason,omitempty"`
	Error             string   `json:"error,omitempty"`
}

type position struct {
	Kind       string  `json:"position_type"`
	OptionType string  `json:"option_type"`
	Action     string  `json:"action"`
	Strike     float64 `json:"strike"`
	Expiry     string  `json:"expiry"`
	Delta      float64 `json:"delta"`
	PremiumUSD float64 `json:"entry_premium_usd"`
	Symbol     string  `json:"symbol"`
	Side       string  `json:"side"`
	Quantity   float64 `json:"quantity"`
}

type check struct {
	Request
	platform Platform
	market   Market
	spot     float64
	vol      Volatility
	options  []position
	holdings []position
	notes    []string
}

type evaluator func(c *check) (signal int, legs []Action, err error)

var evaluators = map[string]evaluator{
	"momentum_options":   (*check).momentumOptions,
	"vol_mean_reversion": (*check).volMeanReversion,
	"protective_puts":    (*check).protectivePuts,
	"covered_calls":      (*check).coveredCalls,
	"wheel":              (*check).wheel,
	"butterfly":          (*check).butterfly,
}

func Strategies() []string {
	out := make([]string, 0, len(evaluators))
	for name := range evaluators {
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

func NeedsMomentum(strategy string) bool { return strategy == "momentum_options" }

func needsRank(strategy string) bool {
	return strategy == "butterfly" || strategy == "vol_mean_reversion"
}

func Check(req Request, platform Platform, market Market) (Document, string) {
	c := &check{Request: req, platform: platform, market: market}
	doc := Document{Strategy: req.Strategy, Underlying: req.Underlying, Actions: []Action{}, Platform: platform.Name(),
		PremiumUnit: premiumUnit, StructureContract: structureContract, Timestamp: req.Timestamp}
	out, err := c.run(doc)
	if err != nil {
		doc.Error = err.Error()
		out = doc
	}
	return out, strings.Join(c.notes, "\n")
}

func (c *check) note(format string, a ...any) { c.notes = append(c.notes, fmt.Sprintf(format, a...)) }

func (c *check) run(doc Document) (Document, error) {
	evaluate := evaluators[c.Strategy]
	if evaluate == nil {
		return doc, fmt.Errorf("Unknown strategy: %s", c.Strategy)
	}
	var rows []position
	if err := json.Unmarshal([]byte(c.Positions), &rows); err != nil {
		c.note("positions JSON rejected: %v", err)
		return doc, errors.New("invalid positions JSON")
	}
	for _, p := range rows {
		if p.Kind == "spot" {
			c.holdings = append(c.holdings, p)
		} else {
			c.options = append(c.options, p)
		}
	}
	if len(c.options) >= MaxPositions {
		doc.SkipReason = fmt.Sprintf("Max positions reached (%d/%d)", len(c.options), MaxPositions)
		return doc, nil
	}
	var err error
	if c.spot, err = c.market.Spot(); err != nil {
		return doc, err
	}
	c.vol = c.market.Volatility()
	if c.vol.Reason != "" {
		c.note("volatility metrics unavailable for %s: %s", c.Underlying, c.vol.Reason)
	}
	if needsRank(c.Strategy) && !c.vol.HasRank {
		return doc, fmt.Errorf("%s needs iv rank: %s", c.Strategy, c.vol.Reason)
	}
	signal, legs, err := evaluate(c)
	if err != nil {
		if err.Error() == ModelNeedsVolatility && c.vol.Reason != "" {
			err = fmt.Errorf("%s: %s", ModelNeedsVolatility, c.vol.Reason)
		}
		return doc, err
	}
	doc.Actions = c.selectStructure(legs)
	if len(legs) > 0 && len(doc.Actions) == 0 {
		signal = 0
	}
	doc.Signal, doc.SpotPrice, doc.VolMetricsError = signal, c.spot, c.vol.Reason
	if c.vol.HasRank {
		rank := strategyengine.RoundDigits(c.vol.Rank, 1)
		doc.IVRank = &rank
	}
	if c.Regime != "" {
		doc.Regime = &c.Regime
	}
	return doc, nil
}

func (c *check) leg(action, optionType string, strike Strike, expiry string, days int) (Action, error) {
	p, err := c.platform.Premium(optionType, strike, expiry, days, c.spot, c.vol.Annual)
	if err != nil {
		return Action{}, err
	}
	if !Finite(p.Share) || !Finite(p.USD) {
		return Action{}, unavailable("option premium unavailable: entry premium is not finite")
	}
	amount := p.USD
	if amount <= 0 {
		amount = p.Share * c.spot
	}
	if !FinitePositive(amount) {
		return Action{}, unavailable("option premium unavailable: entry premium is not positive")
	}
	return Action{Action: action, OptionType: optionType, Strike: strike.Value, Expiry: expiry, DTE: days, Premium: p.Share, PremiumUSD: p.USD, Greeks: p.Greeks, strikeText: strike.Text}, nil
}

type legPlan struct {
	action     string
	optionType string
	target     float64
	quantity   int
	phase      int
}

func (c *check) legs(targetDays int, plans ...legPlan) ([]Action, error) {
	expiry, days, err := c.platform.Expiry(targetDays)
	if err != nil {
		return nil, err
	}
	out := make([]Action, 0, len(plans))
	for _, p := range plans {
		strike, err := c.platform.Strike(expiry, p.optionType, c.spot*p.target)
		if err != nil {
			return nil, err
		}
		leg, err := c.leg(p.action, p.optionType, strike, expiry, days)
		if err != nil {
			return nil, err
		}
		leg.Quantity, leg.WheelPhase = p.quantity, p.phase
		out = append(out, leg)
	}
	return out, nil
}

func (c *check) entry(signal, targetDays int, plans ...legPlan) (int, []Action, error) {
	legs, err := c.legs(targetDays, plans...)
	return signal, legs, err
}

func (c *check) holds(action, optionType string) bool {
	return slices.ContainsFunc(c.options, func(p position) bool { return p.Action == action && p.OptionType == optionType })
}

func (c *check) momentumOptions() (int, []Action, error) {
	closes, err := c.market.MomentumCloses()
	if err != nil {
		return 0, nil, err
	}
	n := len(closes)
	change := func(back int) float64 {
		now, before := closes[n-1-back], closes[n-1-back-momentumPeriod]
		return (now - before) / before * 100
	}
	now, before := change(0), change(1)
	switch {
	case now > momentumThreshold && before <= momentumThreshold:
		return c.entry(1, 37, legPlan{action: "buy", optionType: "call", target: 1.02})
	case now < -momentumThreshold && before >= -momentumThreshold:
		return c.entry(-1, 37, legPlan{action: "buy", optionType: "put", target: 0.98})
	}
	return 0, nil, nil
}

func (c *check) volMeanReversion() (int, []Action, error) {
	const days = 30
	switch {
	case c.vol.Rank > 75:
		return c.entry(-1, days, legPlan{action: "sell", optionType: "call", target: 1.10}, legPlan{action: "sell", optionType: "put", target: 0.90})
	case c.vol.Rank < 25:
		expiry, dte, err := c.platform.Expiry(days)
		if err != nil {
			return 0, nil, err
		}
		strike, err := c.platform.Strike(expiry, "call", c.spot)
		if err != nil {
			return 0, nil, err
		}
		var legs []Action
		for _, optionType := range []string{"call", "put"} {
			leg, err := c.leg("buy", optionType, strike, expiry, dte)
			if err != nil {
				return 0, nil, err
			}
			legs = append(legs, leg)
		}
		return 1, legs, nil
	}
	_, _, err := c.platform.Expiry(days)
	return 0, nil, err
}

func (c *check) protectivePuts() (int, []Action, error) {
	if c.holds("buy", "put") {
		return 0, nil, nil
	}
	return c.entry(1, 45, legPlan{action: "buy", optionType: "put", target: 0.88})
}

func (c *check) coveredCalls() (int, []Action, error) {
	if c.holds("sell", "call") {
		return 0, nil, nil
	}
	return c.entry(-1, 21, legPlan{action: "sell", optionType: "call", target: 1.12})
}

func (c *check) wheel() (int, []Action, error) {
	assigned := slices.ContainsFunc(c.holdings, func(p position) bool {
		return strings.EqualFold(p.Symbol, c.Underlying) && p.Side == "long" && p.Quantity > 0
	})
	if assigned {
		if c.holds("sell", "call") {
			return 0, nil, nil
		}
		return c.entry(-1, 21, legPlan{action: "sell", optionType: "call", target: 1.10, phase: 2})
	}
	if c.holds("sell", "put") {
		return 0, nil, nil
	}
	return c.entry(-1, 37, legPlan{action: "sell", optionType: "put", target: 0.94, phase: 1})
}

func (c *check) butterfly() (int, []Action, error) {
	if c.vol.Rank < 30 || c.vol.Rank > 70 {
		return 0, nil, nil
	}
	return c.entry(1, 30, legPlan{action: "buy", optionType: "call", target: 0.95}, legPlan{action: "sell", optionType: "call", target: 1, quantity: 2},
		legPlan{action: "buy", optionType: "call", target: 1.05})
}

func percentText(v float64) string { return fmt.Sprintf("%.1f%%", v*100) }

func (c *check) score(a Action) (float64, string) {
	if len(c.options) == 0 {
		return 1, "first position"
	}
	score := 0.5
	var reasons []string
	add := func(v float64, format string, args ...any) {
		score += v
		reasons = append(reasons, fmt.Sprintf(format, args...))
	}
	distance, sameType, sameExpiry := math.Inf(1), false, false
	deltas, soldPremiums := make([]float64, 0, len(c.options)), []float64(nil)
	for _, p := range c.options {
		if p.OptionType == a.OptionType {
			sameType = true
			distance = math.Min(distance, math.Abs(a.Strike-p.Strike)/c.spot)
		}
		sameExpiry = sameExpiry || p.Expiry == a.Expiry
		deltas = append(deltas, p.Delta)
		if p.Action == "sell" {
			soldPremiums = append(soldPremiums, p.PremiumUSD)
		}
	}
	if sameType && c.spot > 0 {
		switch {
		case distance > 0.10:
			add(0.4, "strike distance %s", percentText(distance))
		case distance > 0.05:
			add(0.2, "moderate strike distance %s", percentText(distance))
		default:
			add(-0.3, "overlapping strikes %s", percentText(distance))
		}
	}
	if sameExpiry {
		add(-0.1, "same expiry")
	} else {
		add(0.3, "different expiry")
	}
	held := PythonSum(deltas)
	combined := held + a.Greeks.Delta
	switch {
	case math.Abs(combined) > math.Abs(held) && math.Abs(combined) > 0.5:
		add(-0.3, "delta concentration %+.2f", combined)
	case math.Abs(combined) < math.Abs(held):
		add(0.2, "delta balancing %+.2f", combined)
	}
	if a.Action == "sell" && len(soldPremiums) > 0 {
		average := PythonSum(soldPremiums) / float64(len(soldPremiums))
		if a.PremiumUSD > average*1.1 {
			add(0.1, "better premium")
		}
	}
	return strategyengine.RoundDigits(score, 2), strings.Join(reasons, "; ")
}

func (c *check) selectStructure(legs []Action) []Action {
	if len(legs) == 0 {
		return []Action{}
	}
	id := c.Strategy + "-1"
	lowest := math.Inf(1)
	texts := make([]string, len(legs))
	number := func(v float64) string { return string(strategyengine.PythonJSON(v)) }
	for i := range legs {
		a := &legs[i]
		a.StructureID, a.StructureLegs = id, len(legs)
		a.Score, a.ScoreReason = c.score(*a)
		lowest = math.Min(lowest, a.Score)
		texts[i] = fmt.Sprintf("%s %s strike=%s score=%s (%s)", a.Action, a.OptionType, a.strikeText, number(a.Score), a.ScoreReason)
	}
	text := strings.Join(texts, ", ")
	if lowest < minScore {
		c.note("Skipping structure %s: minimum leg score %s < %s; legs: %s", id, number(lowest), number(minScore), text)
		return []Action{}
	}
	if len(c.options)+len(legs) > MaxPositions {
		c.note("Skipping structure %s: %d open + 0 selected + %d new option rows exceed the cap of %d; legs: %s", id, len(c.options), len(legs), MaxPositions, text)
		return []Action{}
	}
	return legs
}
