package main

import (
	"encoding/json"
	"math"
	"math/big"
	"strconv"
)

const restingTickCap = 100000

type restingBar struct {
	OpenMs    int64
	Favorable float64
	Adverse   float64
}

// restingRuleInput is the closed-bar evidence for one paper take-profit check (`build_resting_rule` in Python).
type restingRuleInput struct {
	SzDecimals    *int
	PriorReachPx  *float64
	Bars          []restingBar
	StopTriggerPx float64
	HoldReason    string
	Coverage      string
}

type restingTierEvidence struct {
	ATRMultiple    float64  `json:"atr_multiple"`
	Hit            bool     `json:"hit"`
	LimitPx        *float64 `json:"limit_px"`
	RequiredPx     any      `json:"required_px,omitempty"`
	CrossBarOpenMs *int64   `json:"cross_bar_open_ms,omitempty"`
	CrossSource    string   `json:"cross_source,omitempty"`
	TicksThrough   *int     `json:"ticks_through,omitempty"`
	BpsThrough     *float64 `json:"bps_through,omitempty"`
}

type restingScanEvidence struct {
	AnchorPx             float64               `json:"anchor_px"`
	ATR                  float64               `json:"atr"`
	Regime               string                `json:"regime"`
	ReachPx              *float64              `json:"reach_px"`
	ReachBarOpenMs       int64                 `json:"reach_bar_open_ms"`
	StopReachedBarOpenMs int64                 `json:"stop_reached_bar_open_ms"`
	ScannedBars          int                   `json:"scanned_bars"`
	Tiers                []restingTierEvidence `json:"tiers"`
}

type restingEvidence struct {
	Rule          string  `json:"rule"`
	KTicks        int     `json:"k_ticks"`
	SzDecimals    *int    `json:"sz_decimals"`
	Coverage      string  `json:"coverage"`
	StopTriggerPx float64 `json:"stop_trigger_px"`
	Verdict       string  `json:"verdict"`
	HoldReason    string  `json:"hold_reason,omitempty"`
	*restingScanEvidence
	FillPx float64 `json:"fill_px,omitempty"`
}

type restingReach struct {
	OpenMs *int64
	Px     float64
}

type restingScan struct {
	Reaches     []restingReach
	Best        *restingReach
	StopBar     int64
	LastScanned int64
}

func priceReaches(price, target float64, side string) bool {
	if side == "long" {
		return price >= target
	}
	return price <= target
}

// scanRestingRule stops at the first bar that reaches the stop, because that bar cannot prove which price came first.
func scanRestingRule(rule restingRuleInput, side string) restingScan {
	var s restingScan
	if rule.PriorReachPx != nil {
		s.Reaches = append(s.Reaches, restingReach{Px: *rule.PriorReachPx})
	}
	stopSide := "long"
	if side == "long" {
		stopSide = "short"
	}
	for i := range rule.Bars {
		bar := &rule.Bars[i]
		s.LastScanned = bar.OpenMs
		if rule.StopTriggerPx > 0 && priceReaches(bar.Adverse, rule.StopTriggerPx, stopSide) {
			s.StopBar = bar.OpenMs
			break
		}
		s.Reaches = append(s.Reaches, restingReach{OpenMs: &bar.OpenMs, Px: bar.Favorable})
	}
	for i := range s.Reaches {
		if r := &s.Reaches[i]; s.Best == nil || (r.Px != s.Best.Px && priceReaches(r.Px, s.Best.Px, side)) {
			s.Best = r
		}
	}
	return s
}

// hlGridPrice is a Hyperliquid perpetual price in units of 1e-6. The venue accepts at most six decimals, so the unit is exact.
type hlGridPrice int64

const hlGridUnit = 1_000_000

func (p hlGridPrice) float() float64 { return float64(p) / hlGridUnit }

func (p hlGridPrice) rat() *big.Rat { return big.NewRat(int64(p), hlGridUnit) }

func (p hlGridPrice) log10() int {
	if p == 0 {
		return 0 // A price below half a step rounds to zero, and Python gives that zero one integer digit.
	}
	return len(strconv.FormatInt(int64(p), 10)) - 7
}

func (p hlGridPrice) step(szDecimals int) hlGridPrice {
	unit := hlGridPrice(hlGridUnit)
	for places := min(max(0, 6-szDecimals), max(0, 4-p.log10())); places > 0; places-- {
		unit /= 10
	}
	return unit
}

func (p hlGridPrice) next(side string, szDecimals int) hlGridPrice {
	if side == "long" {
		return p + p.step(szDecimals)
	}
	below := p - p.step(szDecimals)
	if below <= 0 {
		return below
	}
	return p - below.step(szDecimals)
}

func floorLog10(px float64) int {
	text := strconv.FormatFloat(px, 'e', -1, 64)
	for i := range text {
		if text[i] == 'e' {
			exponent, _ := strconv.Atoi(text[i+1:])
			return exponent
		}
	}
	return 0
}

func hlRoundLimit(px float64, szDecimals int) hlGridPrice {
	decimals := min(max(0, 6-szDecimals), max(0, 4-floorLog10(px)))
	text := strconv.FormatFloat(px, 'f', decimals, 64)
	units, _ := new(big.Rat).SetString(text)
	units.Mul(units, big.NewRat(hlGridUnit, 1))
	return hlGridPrice(units.Num().Int64())
}

func decimalRat(v float64) *big.Rat {
	r, ok := new(big.Rat).SetString(strconv.FormatFloat(v, 'g', -1, 64))
	if !ok {
		return new(big.Rat)
	}
	return r
}

// hlGridReach is the last grid unit that the price reaches: down for a long and up for a short.
func hlGridReach(px float64, side string) hlGridPrice {
	scaled := decimalRat(px)
	scaled.Mul(scaled, big.NewRat(hlGridUnit, 1))
	quotient, rest := new(big.Int).QuoRem(scaled.Num(), scaled.Denom(), new(big.Int))
	if side == "short" && rest.Sign() > 0 {
		quotient.Add(quotient, big.NewInt(1))
	}
	if !quotient.IsInt64() {
		return math.MaxInt64
	}
	return hlGridPrice(quotient.Int64())
}

func (p hlGridPrice) reaches(target hlGridPrice, side string) bool {
	if side == "long" {
		return p >= target
	}
	return p <= target
}

func hlTicksThrough(reach, limit hlGridPrice, side string, szDecimals int) int {
	ticks := 0
	for cursor := limit; reach.reaches(limit, side) && ticks < restingTickCap; ticks++ {
		if cursor = cursor.next(side, szDecimals); cursor <= 0 || !reach.reaches(cursor, side) {
			break
		}
	}
	return ticks
}

func bpsThrough(reach float64, limit hlGridPrice, side string) float64 {
	if limit <= 0 {
		return 0
	}
	diff := new(big.Rat).Sub(decimalRat(reach), limit.rat())
	if side == "short" {
		diff.Neg(diff)
	}
	diff.Quo(diff, limit.rat())
	bps, _ := diff.Mul(diff, big.NewRat(10000, 1)).Float64()
	return math.Max(bps, 0)
}

func (r tieredATRRule) evaluateRestingRule(p closeEvalPosition, m closeEvalMarket, params map[string]interface{}) closeEvalResult {
	if r.name == dynamicCloseStrategyName {
		return closeNoop("resting_rule_unsupported_close")
	}
	if !p.RestingLimit {
		return closeNoop("resting_rule_without_resting_model")
	}
	if !p.open() || p.AvgCost <= 0 {
		return closeNoop("missing_position")
	}
	rule := *m.RestingRule
	evidence := &restingEvidence{Rule: "trade_through", KTicks: restingTPTradeThroughTicks, SzDecimals: rule.SzDecimals,
		Coverage: rule.Coverage, StopTriggerPx: rule.StopTriggerPx}
	noop := func(reason, verdict string) closeEvalResult {
		out := closeNoop(reason)
		evidence.Verdict = verdict
		out.RestingFill = evidence
		return out
	}
	held := rule.HoldReason
	switch {
	case held != "":
	case p.EntryATR <= 0:
		held = "entry_atr_missing"
	case r.regime && p.Regime == "":
		held = "position_regime_missing"
	case rule.SzDecimals == nil:
		held = "sz_decimals_missing"
	}
	if held != "" {
		evidence.HoldReason = held
		return noop("resting_rule_held:"+held, "held")
	}
	g := tierGeometry{anchor: p.anchor(), atr: p.EntryATR, atrLabel: "entry", resting: true}
	if r.regime {
		g.regime, g.regimeLabel = p.Regime, "frozen"
	}
	tiers, refused := r.ladder(params, g)
	if refused != "" {
		return closeNoop(refused)
	}
	scan := scanRestingRule(rule, p.Side)
	evidence.restingScanEvidence = &restingScanEvidence{AnchorPx: g.anchor, ATR: g.atr, Regime: g.regime, StopReachedBarOpenMs: scan.StopBar,
		Tiers: make([]restingTierEvidence, 0, len(tiers))}
	for _, reach := range scan.Reaches {
		if reach.OpenMs != nil {
			evidence.ScannedBars++
		}
	}
	if scan.Best != nil {
		evidence.ReachPx = &scan.Best.Px
		if scan.Best.OpenMs != nil {
			evidence.ReachBarOpenMs = *scan.Best.OpenMs
		}
	}
	var hit []hlProtectionTier
	var limits []hlGridPrice
	for _, t := range tiers {
		tier, limit := restingTierHit(g.tierPrice(p.Side, t.Multiple), t.Multiple, scan, p.Side, *rule.SzDecimals)
		evidence.Tiers = append(evidence.Tiers, tier)
		if tier.Hit {
			hit, limits = append(hit, t), append(limits, limit)
		}
	}
	if len(hit) == 0 {
		return noop("resting_not_traded_through", "not_traded_through")
	}
	out := tierClose(p, hit, func(multiple float64) string { return r.reason(g, multiple) })
	if out.CloseFraction <= 0 {
		return noop("already_taken", "already_taken")
	}
	price := restingRuleFillPrice(p, hit, limits)
	if !finitePositive(price) {
		return noop("resting_rule_invalid:fill_price", "invalid")
	}
	evidence.Verdict, evidence.FillPx = "traded_through", price
	out.TierFillPrice, out.RestingFill = price, evidence
	return out
}

func restingTierHit(rawPx, multiple float64, scan restingScan, side string, szDecimals int) (restingTierEvidence, hlGridPrice) {
	tier := restingTierEvidence{ATRMultiple: multiple}
	if !finitePositive(rawPx) {
		return tier, 0
	}
	limit := hlRoundLimit(rawPx, szDecimals)
	limitPx := limit.float()
	tier.LimitPx, tier.RequiredPx = &limitPx, json.RawMessage("null")
	required := limit
	for i := 0; i < restingTPTradeThroughTicks && (i == 0 || required > 0); i++ {
		required = required.next(side, szDecimals)
	}
	if required > 0 {
		tier.RequiredPx = required.float()
		for _, reach := range scan.Reaches {
			if !hlGridReach(reach.Px, side).reaches(required, side) {
				continue
			}
			tier.Hit, tier.CrossSource, tier.CrossBarOpenMs = true, "prior_reach", new(int64)
			if reach.OpenMs != nil {
				tier.CrossSource, tier.CrossBarOpenMs = "bar", reach.OpenMs
			}
			break
		}
	}
	if scan.Best != nil {
		ticks, bps := hlTicksThrough(hlGridReach(scan.Best.Px, side), limit, side, szDecimals), bpsThrough(scan.Best.Px, limit, side)
		tier.TicksThrough, tier.BpsThrough = &ticks, &bps
	}
	return tier, limit
}

func restingRuleFillPrice(p closeEvalPosition, hit []hlProtectionTier, limits []hlGridPrice) float64 {
	weighted, filled, previous := new(big.Rat), new(big.Rat), 0.0
	for i, t := range hit {
		qty, next := tierFillSpan(p, previous, t.Fraction)
		previous = next
		if qty <= 0 {
			continue
		}
		exact := decimalRat(qty)
		filled.Add(filled, exact)
		weighted.Add(weighted, exact.Mul(exact, limits[i].rat()))
	}
	if filled.Sign() <= 0 {
		return limits[len(limits)-1].float()
	}
	price, _ := weighted.Quo(weighted, filled).Float64()
	return price
}
