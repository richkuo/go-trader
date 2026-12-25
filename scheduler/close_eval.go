package main

import (
	"fmt"
	"math"
	"sort"
	"strings"

	"trading-scheduler/strategyengine"
)

const (
	closeEvalTierPct      = "tiered_tp_pct"
	closeEvalTierPctAlias = "tp_at_pct"
	closeEvalAVWAPStop    = "avwap_stop"

	closeFractionNoise = 1e-9
)

type closeEvalPosition struct {
	Side            string
	AvgCost         float64
	Quantity        float64
	InitialQuantity float64
	EntryATR        float64
	RiskAnchorPrice float64
	Regime          string
	BarsHeld        *int
	RestingLimit    bool
}

type closeEvalMarket struct {
	MarkPrice   float64
	ATR         float64
	Regime      string
	AVWAP       float64
	ZScore      *float64
	RestingRule *restingRuleInput
}

type closeEvalResult struct {
	CloseFraction float64          `json:"close_fraction"`
	Reason        string           `json:"reason"`
	TierFillPrice float64          `json:"tier_fill_price,omitempty"`
	RestingFill   *restingEvidence `json:"resting_fill,omitempty"`
}

func closeNoop(reason string) closeEvalResult { return closeEvalResult{Reason: "noop:" + reason} }

type closeEvaluator func(closeEvalPosition, closeEvalMarket, map[string]interface{}) closeEvalResult

var closeEvaluators map[string]closeEvaluator

func init() {
	closeEvaluators = map[string]closeEvaluator{
		closeEvalTierPct:                 evalTieredPct,
		"tiered_tp_atr":                  tieredATREvaluator(tieredATRRule{name: "tiered_tp_atr"}),
		"tiered_tp_atr_live":             tieredATREvaluator(tieredATRRule{name: "tiered_tp_atr_live", liveATR: true}),
		"tiered_tp_atr_regime":           tieredATREvaluator(tieredATRRule{name: "tiered_tp_atr_regime", regime: true}),
		"tiered_tp_atr_live_regime":      tieredATREvaluator(tieredATRRule{name: "tiered_tp_atr_live_regime", liveATR: true, regime: true}),
		dynamicCloseStrategyName:         tieredATREvaluator(tieredATRRule{name: dynamicCloseStrategyName, liveATR: true, regime: true}),
		trailingTPRatchetCloseName:       ratchetEvaluator(false),
		trailingTPRatchetRegimeCloseName: ratchetEvaluator(true),
		"time_stop":                      evalTimeStop,
		"atr_stop":                       evalATRStop,
		"zscore_target":                  evalZScoreTarget,
		closeEvalAVWAPStop:               evalAVWAPStop,
	}
}

func canonicalCloseEvalName(name string) string {
	if name = strings.TrimSpace(name); name == closeEvalTierPctAlias {
		return closeEvalTierPct
	}
	return name
}

func rewriteCloseEvalParams(name string, params map[string]interface{}) map[string]interface{} {
	if strings.TrimSpace(name) != closeEvalTierPctAlias {
		return params
	}
	pct, ok := strategyengine.PythonFloat(params["pct"])
	if !ok {
		pct = 0.03
	}
	pct = math.Max(pct, 0)
	out := map[string]interface{}{"tp_tiers": []interface{}{map[string]interface{}{"profit_pct": pct, "close_fraction": 1.0}}}
	if v, ok := params["sl_after"]; ok {
		out["sl_after"] = v
	}
	return out
}

// evaluateClose runs one registered close evaluator. The second result is false for a name that is not a close strategy.
func evaluateClose(name string, pos closeEvalPosition, market closeEvalMarket, params map[string]interface{}) (closeEvalResult, bool) {
	evaluate, ok := closeEvaluators[canonicalCloseEvalName(name)]
	if !ok {
		return closeEvalResult{}, false
	}
	pos.Side = strings.ToLower(strings.TrimSpace(pos.Side))
	pos.Regime = strings.TrimSpace(pos.Regime)
	market.Regime = strings.TrimSpace(market.Regime)
	out := evaluate(pos, market, rewriteCloseEvalParams(name, params))
	out.CloseFraction = clampFraction(out.CloseFraction)
	if out.CloseFraction <= 0 || !finitePositive(out.TierFillPrice) {
		out.TierFillPrice = 0
	}
	return out, true
}

// closeParamFloat reads a number as Python float(x or 0) does: absent uses missing, and unreadable uses invalid.
func closeParamFloat(params map[string]interface{}, key string, missing, invalid float64) float64 {
	raw, ok := params[key]
	if !ok {
		return missing
	}
	if raw == nil || raw == "" {
		return 0
	}
	if v, ok := strategyengine.PythonFloat(raw); ok {
		return v
	}
	return invalid
}

func closeParamSource(params map[string]interface{}, fallback string) string {
	source, _ := params["atr_source"].(string)
	if source == "" {
		source = fallback
	}
	return strings.ToLower(strings.TrimSpace(source))
}

func clampFraction(v float64) float64 {
	if !(v > 0) {
		return 0
	}
	return math.Min(v, 1)
}

func (p closeEvalPosition) open() bool {
	return p.Quantity > 0 && (p.Side == "long" || p.Side == "short")
}

func (p closeEvalPosition) anchor() float64 {
	if p.RiskAnchorPrice > 0 {
		return p.RiskAnchorPrice
	}
	return p.AvgCost
}

func (p closeEvalPosition) initial() float64 {
	if p.InitialQuantity != 0 {
		return p.InitialQuantity
	}
	return p.Quantity
}

func (p closeEvalPosition) profitFrom(price, mark float64) float64 {
	if p.Side == "long" {
		return mark - price
	}
	return price - mark
}

func (p closeEvalPosition) lossReached(mark, line, distance float64) bool {
	if p.Side == "long" {
		return mark <= line-distance
	}
	return mark >= line+distance
}

// currentCloseFraction is the part of the open quantity that brings the closed quantity to the cumulative target.
func currentCloseFraction(p closeEvalPosition, target float64) float64 {
	initial := p.initial()
	if p.Quantity <= 0 || initial <= 0 {
		return 0
	}
	closed := math.Max(initial-p.Quantity, 0)
	qty := math.Min(math.Max(float64(initial*clampFraction(target))-closed, 0), p.Quantity)
	switch {
	case qty <= initial*closeFractionNoise:
		return 0
	case qty >= p.Quantity*(1-closeFractionNoise):
		return 1
	}
	return clampFraction(qty / p.Quantity)
}

type tieredATRRule struct {
	name            string
	liveATR, regime bool
}

type tierGeometry struct {
	anchor, atr         float64
	atrLabel            string
	regime, regimeLabel string
	resting             bool
}

func (r tieredATRRule) geometry(p closeEvalPosition, m closeEvalMarket, params map[string]interface{}) tierGeometry {
	g := tierGeometry{anchor: p.anchor(), resting: p.RestingLimit}
	source := closeParamSource(params, "live")
	switch {
	case !r.liveATR, source == "entry", g.resting && p.EntryATR > 0:
		g.atr, g.atrLabel = p.EntryATR, "entry"
	case m.ATR > 0:
		g.atr, g.atrLabel = m.ATR, "live"
	case !g.resting && p.EntryATR > 0:
		g.atr, g.atrLabel = p.EntryATR, "entry_fallback"
	default:
		g.atrLabel = "missing"
	}
	if !r.regime {
		return g
	}
	frozen, live := p.Regime, ""
	if r.liveATR {
		live = m.Regime
	}
	if live != "" && (!g.resting || frozen == "") {
		g.regime, g.regimeLabel = live, "live"
	} else if frozen != "" {
		g.regime, g.regimeLabel = frozen, "frozen"
	}
	return g
}

func (r tieredATRRule) reason(g tierGeometry, multiple float64) string {
	switch {
	case r.liveATR && r.regime:
		return fmt.Sprintf("%s:atr=%s:regime=%s:%s:%.6g", r.name, g.atrLabel, g.regimeLabel, g.regime, multiple)
	case r.liveATR:
		return fmt.Sprintf("%s:%s:%.6g", r.name, g.atrLabel, multiple)
	case r.regime:
		return fmt.Sprintf("%s:%s:%.6g", r.name, g.regime, multiple)
	}
	return fmt.Sprintf("%s:%.6g", r.name, multiple)
}

func (r tieredATRRule) ladder(params map[string]interface{}, g tierGeometry) ([]hlProtectionTier, string) {
	if r.regime {
		return regimeCloseLadder(params, g.regime, g.resting)
	}
	raw, _ := closeTierListParam(params)
	if !g.resting {
		return lenientTiers(raw, "atr_multiple", defaultHLProtectionTiers()), ""
	}
	tiers := parseHLProtectionTiers(raw)
	if len(tiers) == 0 {
		tiers = defaultHLProtectionTiers()
	}
	return restingLadder(tiers)
}

func restingLadder(tiers []hlProtectionTier) ([]hlProtectionTier, string) {
	if len(tiers) < 2 {
		return tiers, ""
	}
	if tiers = finalizeProtectionTiers(tiers); tiers == nil {
		return nil, "tier_ladder_rejected"
	}
	return tiers, ""
}

// lenientTiers reads a scalar tier list for a venue with no resting tiers. It keeps a tier with a zero multiple or a zero fraction.
func lenientTiers(raw interface{}, trigger string, defaults []hlProtectionTier) []hlProtectionTier {
	items, _ := raw.([]interface{})
	if len(items) == 0 {
		return defaults
	}
	tiers := make([]hlProtectionTier, 0, len(items))
	for _, item := range items {
		var multiple, fraction interface{}
		switch tier := item.(type) {
		case map[string]interface{}:
			multiple, fraction = tier[trigger], tier["close_fraction"]
		case []interface{}:
			if len(tier) != 2 {
				continue
			}
			multiple, fraction = tier[0], tier[1]
		}
		m, ok := strategyengine.PythonFloat(multiple)
		if !ok {
			continue
		}
		f, _ := strategyengine.PythonFloat(fraction)
		tiers = append(tiers, hlProtectionTier{Multiple: math.Max(m, 0), Fraction: clampFraction(f)})
	}
	sort.SliceStable(tiers, func(i, j int) bool { return tiers[i].Multiple < tiers[j].Multiple })
	return tiers
}

func regimeCloseLadder(params map[string]interface{}, regime string, resting bool) ([]hlProtectionTier, string) {
	tiers := regimeCloseTiers(params, regime)
	switch {
	case len(tiers) == 0:
		return nil, "tier_resolution_failed"
	case resting && len(tiers) > 1:
		return restingLadder(tiers)
	}
	tiers[len(tiers)-1].Fraction = 1
	return tiers, ""
}

func regimeCloseTiers(params map[string]interface{}, regime string) []hlProtectionTier {
	if closeParamsAreUnifiedRegime(params) {
		scalar, _, ok := unifiedRegimeScalarParams(params, regime)
		if !ok {
			return nil
		}
		return parseHLProtectionTiers(scalar["tp_tiers"])
	}
	raw, _ := closeTierListParam(params)
	if useDefaults, _ := params["use_defaults"].(bool); useDefaults {
		if raw != nil {
			return nil
		}
		group, _ := regimeCloseDefaultGroup(regime)
		return append([]hlProtectionTier(nil), regimeTPTierGroupDefaults[group]...)
	}
	// The Python evaluator reads the three adx labels only, so composite per-tier labels never resolve here (#2257).
	specs, errs := parseRegimeTPTiers(raw, "tiered_tp_atr_regime", canonicalTrendRegimeLabels)
	if len(errs) > 0 {
		return nil
	}
	tiers := resolveRegimeTierSpecs(specs, regime)
	sort.SliceStable(tiers, func(i, j int) bool { return tiers[i].Multiple < tiers[j].Multiple })
	return tiers
}

func tieredATREvaluator(r tieredATRRule) closeEvaluator {
	return func(p closeEvalPosition, m closeEvalMarket, params map[string]interface{}) closeEvalResult {
		if m.RestingRule != nil {
			return r.evaluateRestingRule(p, m, params)
		}
		if m.MarkPrice <= 0 {
			return closeNoop("missing_mark_price")
		}
		if !p.open() || p.AvgCost <= 0 {
			return closeNoop("missing_position")
		}
		g := r.geometry(p, m, params)
		switch {
		case !r.liveATR && p.EntryATR <= 0:
			return closeNoop("missing_entry_atr")
		case r.regime && g.regime == "" && r.liveATR:
			return closeNoop("missing_regime")
		case r.regime && g.regime == "":
			return closeNoop("missing_position_regime")
		case g.atr <= 0:
			return closeNoop("missing_atr")
		}
		tiers, refused := r.ladder(params, g)
		if refused != "" {
			return closeNoop(refused)
		}
		hit := hitTiers(tiers, p.profitFrom(g.anchor, m.MarkPrice)/g.atr)
		out := tierClose(p, hit, func(multiple float64) string { return r.reason(g, multiple) })
		if g.resting && out.CloseFraction > 0 {
			out.TierFillPrice = restingTierFillPrice(p, hit, g)
		}
		return out
	}
}

func hitTiers(tiers []hlProtectionTier, reached float64) []hlProtectionTier {
	var hit []hlProtectionTier
	for _, t := range tiers {
		if reached >= t.Multiple {
			hit = append(hit, t)
		}
	}
	return hit
}

func tierClose(p closeEvalPosition, hit []hlProtectionTier, reason func(multiple float64) string) closeEvalResult {
	if len(hit) == 0 {
		return closeNoop("not_hit")
	}
	top := hit[len(hit)-1]
	fraction := currentCloseFraction(p, top.Fraction)
	if fraction <= 0 {
		return closeNoop("already_taken")
	}
	return closeEvalResult{CloseFraction: fraction, Reason: reason(top.Multiple)}
}

func (g tierGeometry) tierPrice(side string, multiple float64) float64 {
	offset := float64(multiple * g.atr)
	if side == "short" {
		return g.anchor - offset
	}
	return g.anchor + offset
}

// tierFillSpan is the quantity of one hit tier that is still open, and the cumulative target that starts the next tier.
func tierFillSpan(p closeEvalPosition, previous, cumulative float64) (qty, next float64) {
	initial := p.initial()
	closed := math.Max(initial-p.Quantity, 0)
	next = clampFraction(cumulative)
	low := math.Max(float64(previous*initial), closed)
	high := math.Min(float64(next*initial), closed+p.Quantity)
	return high - low, next
}

func restingTierFillPrice(p closeEvalPosition, hit []hlProtectionTier, g tierGeometry) float64 {
	var weighted, filled, previous float64
	for _, t := range hit {
		qty, next := tierFillSpan(p, previous, t.Fraction)
		previous = next
		if qty <= 0 {
			continue
		}
		weighted += float64(qty * g.tierPrice(p.Side, t.Multiple))
		filled += qty
	}
	if filled <= 0 {
		return g.tierPrice(p.Side, hit[len(hit)-1].Multiple)
	}
	return weighted / filled
}

func evalTieredPct(p closeEvalPosition, m closeEvalMarket, params map[string]interface{}) closeEvalResult {
	if m.MarkPrice <= 0 {
		return closeNoop("missing_mark_price")
	}
	if !p.open() || p.AvgCost <= 0 {
		return closeNoop("missing_position")
	}
	raw, _ := closeTierListParam(params)
	tiers := lenientTiers(raw, "profit_pct", []hlProtectionTier{{Multiple: 0.01, Fraction: 0.25}, {Multiple: 0.02, Fraction: 0.50},
		{Multiple: 0.03, Fraction: 0.75}, {Multiple: 0.04, Fraction: 1}})
	return tierClose(p, hitTiers(tiers, p.profitFrom(p.AvgCost, m.MarkPrice)/p.AvgCost), func(pct float64) string {
		return fmt.Sprintf("%s:%.6g", closeEvalTierPct, pct)
	})
}

func ratchetEvaluator(regimeTable bool) closeEvaluator {
	return func(p closeEvalPosition, m closeEvalMarket, params map[string]interface{}) closeEvalResult {
		if m.MarkPrice <= 0 {
			return closeNoop("missing_mark_price")
		}
		if !p.open() || p.AvgCost <= 0 {
			return closeNoop("missing_position")
		}
		if p.EntryATR <= 0 {
			return closeNoop("missing_entry_atr")
		}
		tag := trailingTPRatchetCloseName
		if regimeTable {
			if p.Regime == "" {
				return closeNoop("missing_position_regime")
			}
			tag = trailingTPRatchetRegimeCloseName + ":" + p.Regime
		}
		tiers := ratchetCloseTiers(params, p.Regime, regimeTable)
		if len(tiers) == 0 {
			return closeNoop("tier_resolution_failed")
		}
		hit := hitTiers(tiers, p.profitFrom(p.AvgCost, m.MarkPrice)/p.EntryATR)
		return tierClose(p, hit, func(multiple float64) string { return fmt.Sprintf("%s:%.6g", tag, multiple) })
	}
}

// ratchetCloseTiers skips a tier that it cannot read, as the Python evaluator does. The config loader refuses such a tier before this point.
func ratchetCloseTiers(params map[string]interface{}, regime string, regimeTable bool) []hlProtectionTier {
	raw, _ := closeTierListParam(params)
	var tiers []trailingRatchetTier
	if raw == nil {
		tiers = defaultTrailingRatchetTiers()
		if regimeTable {
			tiers = defaultTrailingRatchetTiersForRegime(regime)
		}
	} else {
		if table, ok := raw.(map[string]interface{}); ok && regimeTable {
			if raw = table[regime]; raw == nil && regimeDirectionalSubs[regime] {
				raw = table[regimeDirectionalBare]
			}
		} else if ok {
			if raw, ok = table["default"]; !ok {
				raw = table["ranging"]
			}
		} else if regimeTable {
			return nil
		}
		items, _ := raw.([]interface{})
		for i, item := range items {
			if m, ok := item.(map[string]interface{}); ok {
				if tier, _ := parseTrailingRatchetTier(m, "tp_tiers", i); tier.ATRMultiple > 0 {
					tiers = append(tiers, tier)
				}
			}
		}
		sort.SliceStable(tiers, func(i, j int) bool { return tiers[i].ATRMultiple < tiers[j].ATRMultiple })
	}
	out := make([]hlProtectionTier, len(tiers))
	for i, t := range tiers {
		if i > 0 && (t.TrailingMultAfter > tiers[i-1].TrailingMultAfter+1e-12 || t.CloseFraction+1e-12 < tiers[i-1].CloseFraction) {
			return nil
		}
		out[i] = hlProtectionTier{Multiple: t.ATRMultiple, Fraction: t.CloseFraction}
	}
	return out
}

func evalTimeStop(p closeEvalPosition, _ closeEvalMarket, params map[string]interface{}) closeEvalResult {
	maxBars := math.Trunc(closeParamFloat(params, "max_bars", 0, 0))
	switch {
	case maxBars <= 0:
		return closeNoop("disabled")
	case p.BarsHeld == nil:
		return closeNoop("missing_bars_held")
	case float64(*p.BarsHeld) >= maxBars:
		return closeEvalResult{CloseFraction: 1, Reason: fmt.Sprintf("time_stop:%d", int64(maxBars))}
	}
	return closeNoop("within_window")
}

func closeEvalATR(p closeEvalPosition, m closeEvalMarket, live bool) (float64, string) {
	if live {
		return m.ATR, "missing_live_atr"
	}
	return p.EntryATR, "missing_entry_atr"
}

func evalATRStop(p closeEvalPosition, m closeEvalMarket, params map[string]interface{}) closeEvalResult {
	multiple := closeParamFloat(params, "atr_mult", 0, 0)
	if multiple <= 0 {
		return closeNoop("disabled")
	}
	if m.MarkPrice <= 0 {
		return closeNoop("missing_mark_price")
	}
	if !p.open() || p.AvgCost <= 0 {
		return closeNoop("missing_position")
	}
	atr, missing := closeEvalATR(p, m, closeParamSource(params, "entry") == "live")
	if atr <= 0 {
		return closeNoop(missing)
	}
	if p.lossReached(m.MarkPrice, p.AvgCost, float64(multiple*atr)) {
		return closeEvalResult{CloseFraction: 1, Reason: fmt.Sprintf("atr_stop:%.6g", multiple)}
	}
	return closeNoop("not_hit")
}

func evalZScoreTarget(p closeEvalPosition, m closeEvalMarket, params map[string]interface{}) closeEvalResult {
	target := closeParamFloat(params, "z_target", 0, 0)
	if math.Trunc(closeParamFloat(params, "lookback", 0, 0)) <= 0 || target <= 0 {
		return closeNoop("disabled")
	}
	if !p.open() {
		return closeNoop("missing_position")
	}
	if m.ZScore == nil || math.IsNaN(*m.ZScore) {
		return closeNoop("missing_zscore")
	}
	if (p.Side == "long" && *m.ZScore >= target) || (p.Side == "short" && *m.ZScore <= -target) {
		return closeEvalResult{CloseFraction: 1, Reason: fmt.Sprintf("zscore_target:%.6g", target)}
	}
	return closeNoop("not_hit")
}

func evalAVWAPStop(p closeEvalPosition, m closeEvalMarket, params map[string]interface{}) closeEvalResult {
	if !p.open() || p.AvgCost <= 0 {
		return closeNoop("missing_position")
	}
	if m.MarkPrice <= 0 {
		return closeNoop("missing_mark_price")
	}
	if m.AVWAP <= 0 {
		return closeNoop("missing_avwap")
	}
	multiple := math.Max(closeParamFloat(params, "buffer_atr_mult", 0.25, 0.25), 0)
	buffer := 0.0
	if multiple > 0 {
		atr, missing := closeEvalATR(p, m, closeParamSource(params, "live") != "entry")
		if atr <= 0 {
			return closeNoop(missing)
		}
		buffer = float64(multiple * atr)
	}
	if p.lossReached(m.MarkPrice, m.AVWAP, buffer) {
		return closeEvalResult{CloseFraction: 1, Reason: fmt.Sprintf("avwap_stop:line_lost:%.6g", multiple)}
	}
	return closeNoop("holding_line")
}
