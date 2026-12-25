package strategyengine

import (
	"fmt"
	"math"
	"math/big"
)

const premiumSampleMS = 60_000

var premiumContract = map[string]any{"source": "hyperliquid_ws_activeAssetCtx+bbo", "contract": "perp-premium-quote-oracle/1639-v1",
	"time_basis": "receipt_cutoff_latest_component", "oracle_time_basis": "receipt_only_no_source_time", "sample_ms": premiumSampleMS, "max_future_skew_ms": 5_000}

func init() {
	registerOpen("perpetual_premium_reversion", openStrategy{run: premiumReversion, sealed: []string{"premium_observations"}, validate: func(p Params) error {
		lookback, span := p.between("lookback_samples", 10, 720), p.between("turn_span", 1, 5)
		p.between("max_quote_age_ms", 100, 60_000)
		p.between("max_oracle_age_ms", 100, 60_000)
		p.between("max_skew_ms", 0, 60_000)
		interval := p.between("expected_interval_ms", 60_000, 3_600_000)
		for name, limit := range map[string]float64{"entry_z": 10, "variance_floor": 1e-4, "max_spread_bps": 1000, "max_abs_premium": 0.5, "max_mark_dislocation": 0.5} {
			p.within(name, func(v float64) bool { return v > 0 && v <= limit }, fmt.Sprintf("in (0, %v]", limit))
		}
		if interval%premiumSampleMS != 0 {
			return fmt.Errorf("expected_interval_ms %d is not a multiple of the %d ms sample grid", interval, premiumSampleMS)
		}
		if span >= lookback {
			return fmt.Errorf("turn_span %d must be below lookback_samples %d", span, lookback)
		}
		return nil
	}})
}

var premiumCodes = map[string]float64{"entry_long": 1, "entry_short": -1, "no_extreme": 0, "no_turn": 2, "wrong_premium_sign": 3, "inconsistent_ohlc": 12,
	"timestamp_order": 13, "bar_not_closed": 16, "premium_unavailable": 20, "unsupported_premium": 21, "cadence_mismatch": 25, "sample_missing": 30,
	"sample_not_sampled": 31, "sample_invalidated": 32, "stale_quote": 33, "stale_oracle": 34, "component_skew": 35, "wide_spread": 36, "premium_dislocation": 37,
	"mark_dislocation": 38, "session_change": 39, "variance_floor": 40, "malformed_sample": 41}

type premiumSample struct {
	t           int64
	status      string
	malformed   bool
	invalid     int64
	invalidated bool

	bid, ask, oracle, mark              string
	quoteEvent, quoteRecv, contextRecv  int64
	quoteSession, contextSession        int64
	judged                              bool
	hold                                string
	premium, mid, spread                float64
	bidPx, askPx, oraclePx, markPx, gap float64
}

type premiumSeries struct {
	err         string
	samples     map[int64]*premiumSample
	cutoff      *int64
	barInterval int64
	hasInterval bool
}

func positiveDecimal(v any) (string, bool) {
	s, _, ok := canonicalDecimal(v)
	return s, ok && s != "0"
}

// wholeInts reads integer fields. It reports false when a field is missing or is not a whole number.
func wholeInts(m map[string]any, fields map[string]*int64) bool {
	for name, to := range fields {
		v, ok := wholeInt(m[name])
		if !ok {
			return false
		}
		if to != nil {
			*to = v
		}
	}
	return true
}

func (s *premiumSample) readQuote(v any) bool {
	q, ok := v.(map[string]any)
	if !ok {
		return false
	}
	bid, okBid := positiveDecimal(q["bid"])
	ask, okAsk := positiveDecimal(q["ask"])
	_, okBidSize := positiveDecimal(q["bid_sz"])
	_, okAskSize := positiveDecimal(q["ask_sz"])
	if !okBid || !okAsk || !okBidSize || !okAskSize || decimalRat(bid).Cmp(decimalRat(ask)) >= 0 {
		return false
	}
	s.bid, s.ask = bid, ask
	return wholeInts(q, map[string]*int64{"event_ms": &s.quoteEvent, "recv_ms": &s.quoteRecv, "session": &s.quoteSession, "seq": nil, "bid_n": nil, "ask_n": nil})
}

func (s *premiumSample) readContext(v any) bool {
	c, ok := v.(map[string]any)
	if !ok || c["oracle_event_ms"] != nil {
		return false
	}
	var okOracle, okMark bool
	s.oracle, okOracle = positiveDecimal(c["oracle"])
	s.mark, okMark = positiveDecimal(c["mark"])
	if _, okMid := positiveDecimal(c["mid"]); !okOracle || !okMark || (c["mid"] != nil && !okMid) {
		return false
	}
	return wholeInts(c, map[string]*int64{"recv_ms": &s.contextRecv, "session": &s.contextSession, "seq": nil})
}

func parsePremium(input any) premiumSeries {
	unsupported := premiumSeries{err: "unsupported_premium"}
	if input == nil {
		return premiumSeries{err: "premium_unavailable"}
	}
	obs, ok := input.(map[string]any)
	switch {
	case !ok:
		return unsupported
	case !truthy(obs["available"]):
		return premiumSeries{err: "premium_unavailable"}
	case !sameJSON(obs["kind"], "perp_premium"):
		return unsupported
	}
	for key, want := range premiumContract {
		if !sameJSON(obs[key], want) {
			return unsupported
		}
	}
	series := premiumSeries{samples: map[int64]*premiumSample{}}
	series.barInterval, series.hasInterval = wholeInt(obs["bar_interval_ms"])
	if obs["cutoff_ms"] != nil {
		cutoff, ok := wholeInt(obs["cutoff_ms"])
		if !ok {
			return unsupported
		}
		series.cutoff = &cutoff
	}
	samples, ok := obs["samples"].([]any)
	if !ok {
		return unsupported
	}
	last := int64(math.MinInt64)
	for _, item := range samples {
		raw, _ := item.(map[string]any)
		s := &premiumSample{invalidated: raw["invalid_ms"] != nil}
		t, okTime := wholeInt(raw["t"])
		finalized, okFinal := wholeInt(raw["finalized_ms"])
		okInvalid := true
		if s.invalidated {
			s.invalid, okInvalid = wholeInt(raw["invalid_ms"])
		}
		if !okTime || floorMod(t, premiumSampleMS) != 0 || !okFinal || finalized <= t || !okInvalid || t <= last {
			return unsupported
		}
		last, s.t = t, t
		s.status, _ = raw["status"].(string)
		if s.status != "sampled" && s.status != "missing" && s.status != "invalid" {
			return unsupported
		}
		quote, context := raw["quote"] != nil, raw["context"] != nil
		s.malformed = (quote && !s.readQuote(raw["quote"])) || (context && !s.readContext(raw["context"])) || (s.status == "sampled" && (!quote || !context))
		if !s.malformed && ((quote && (s.quoteRecv > t || s.quoteEvent > s.quoteRecv+5_000)) || (context && s.contextRecv > t)) {
			s.malformed = true
		}
		series.samples[t] = s
	}
	return series
}

type premiumLimits struct {
	quoteAge, oracleAge, skew int64
	spread, premium, mark     float64
}

func abs64(v int64) int64 { return max(v, -v) }

// judge gives the hold reason of a sample apart from its invalidation, which depends on the decision time.
func (s *premiumSample) judge(l premiumLimits) string {
	switch {
	case s.t-s.quoteEvent > l.quoteAge || s.t-s.quoteRecv > l.quoteAge:
		return "stale_quote"
	case s.t-s.contextRecv > l.oracleAge:
		return "stale_oracle"
	case abs64(s.quoteRecv-s.contextRecv) > l.skew:
		return "component_skew"
	case s.quoteSession != s.contextSession:
		return "session_change"
	}
	bid, ask, oracle, mark := decimalRat(s.bid), decimalRat(s.ask), decimalRat(s.oracle), decimalRat(s.mark)
	one := big.NewRat(1, 1)
	mid := new(big.Rat).Add(bid, ask)
	mid.Mul(mid, big.NewRat(1, 2))
	spread := new(big.Rat).Sub(ask, bid)
	spread.Quo(spread, mid).Mul(spread, big.NewRat(10_000, 1))
	premium := new(big.Rat).Quo(mid, oracle)
	gap := new(big.Rat).Quo(mid, mark)
	s.spread, s.premium, s.gap = ratFloat(spread), ratFloat(premium.Sub(premium, one)), math.Abs(ratFloat(gap.Sub(gap, one)))
	s.mid, s.bidPx, s.askPx, s.oraclePx, s.markPx = ratFloat(mid), ratFloat(bid), ratFloat(ask), ratFloat(oracle), ratFloat(mark)
	switch {
	case s.spread > l.spread:
		return "wide_spread"
	case math.Abs(s.premium) > l.premium:
		return "premium_dislocation"
	case s.gap > l.mark:
		return "mark_dislocation"
	}
	return ""
}

func (s *premiumSample) holdAt(decision int64, l premiumLimits) string {
	switch {
	case s == nil:
		return "sample_missing"
	case s.malformed:
		return "malformed_sample"
	case s.status != "sampled":
		return "sample_not_sampled"
	case s.invalidated && s.invalid <= decision:
		return "sample_invalidated"
	}
	if !s.judged {
		s.judged, s.hold = true, s.judge(l)
	}
	return s.hold
}

func premiumReversion(f *Frame, p Params) *Result {
	n := f.Len()
	r := newResult(n)
	interval := int64(p.integer("expected_interval_ms"))
	lookback, span, entry, floor := p.integer("lookback_samples"), p.integer("turn_span"), p.num("entry_z"), p.num("variance_floor")
	limits := premiumLimits{quoteAge: int64(p.integer("max_quote_age_ms")), oracleAge: int64(p.integer("max_oracle_age_ms")), skew: int64(p.integer("max_skew_ms")),
		spread: p.num("max_spread_bps"), premium: p.num("max_abs_premium"), mark: p.num("max_mark_dislocation")}
	e := newEvidence(n, "ppr_", []string{"side", "window_sha256"}, []string{"sample_ms", "bid", "ask", "mid", "oracle", "mark", "spread_bps", "quote_event_ms",
		"quote_recv_ms", "context_recv_ms", "session", "premium", "extreme_premium", "mean", "std", "z_extreme", "z_current", "deadline_ms"})
	carried := make([]float64, n)
	r.set("ppr_carried", carried)
	if f.cadenceMismatch(interval) {
		return r.sealedHold(e, "cadence_mismatch", premiumCodes)
	}
	series := parsePremium(p["premium_observations"])
	if series.err == "" && series.hasInterval && series.barInterval != interval {
		series = premiumSeries{err: "unsupported_premium"}
	}
	opens := f.gridOpens(interval)
	reasons := sealedRowReasons(f, opens, interval, false)

	window := make([]*premiumSample, lookback+1)
	decide := func(i int, decision int64) (float64, string) {
		for k := range window {
			s := series.samples[decision-int64(lookback-k)*premiumSampleMS]
			if hold := s.holdAt(decision, limits); hold != "" {
				return 0, hold
			}
			window[k] = s
		}
		premiums, keys := make([]float64, lookback+1), make([]any, lookback+1)
		for k, s := range window {
			if s.quoteSession != window[0].quoteSession {
				return 0, "session_change"
			}
			premiums[k] = s.premium
			keys[k] = []any{s.t, decimalText(s.bid), decimalText(s.ask), decimalText(s.oracle), s.quoteEvent, s.quoteRecv, s.contextRecv, s.quoteSession}
		}
		mean := exactSum(premiums[:lookback]) / float64(lookback)
		squares := make([]float64, lookback)
		for k := range squares {
			d := premiums[k] - mean
			squares[k] = float64(d * d)
		}
		variance := exactSum(squares) / float64(lookback)
		std := 0.0
		if variance > 0 {
			std = math.Sqrt(variance)
		}
		cur, extreme := window[lookback], window[lookback-span]
		e.put(i, evidenceRow{texts: map[string]string{"window_sha256": jsonSHA256(keys)}, numbers: map[string]float64{"sample_ms": float64(cur.t),
			"bid": cur.bidPx, "ask": cur.askPx, "mid": cur.mid, "oracle": cur.oraclePx, "mark": cur.markPx, "spread_bps": cur.spread,
			"quote_event_ms": float64(cur.quoteEvent), "quote_recv_ms": float64(cur.quoteRecv), "context_recv_ms": float64(cur.contextRecv),
			"session": float64(cur.quoteSession), "premium": cur.premium, "extreme_premium": extreme.premium, "mean": mean, "std": std}})
		if !(variance > floor) {
			return 0, "variance_floor"
		}
		z := (extreme.premium - mean) / std
		e.num("z_extreme", i, z)
		e.num("z_current", i, (cur.premium-mean)/std)
		side := 0.0
		switch {
		case z > entry:
			side = -1
		case z < -entry:
			side = 1
		default:
			return 0, "no_extreme"
		}
		if !(extreme.premium*side < 0 && cur.premium*side < 0) {
			return 0, "wrong_premium_sign"
		}
		turned := (cur.premium-mean)*side < 0
		for k := lookback - span; k < lookback; k++ {
			turned = turned && ((premiums[k+1]-mean)-(premiums[k]-mean))*side > 0
		}
		if !turned {
			return 0, "no_turn"
		}
		if side < 0 {
			e.text("side", i, "short")
			return side, "entry_short"
		}
		e.text("side", i, "long")
		return side, "entry_long"
	}

	for i := range reasons {
		if reasons[i] != "" {
			continue
		}
		deadline := opens[i] + interval
		e.num("deadline_ms", i, float64(deadline))
		switch {
		case series.cutoff != nil && deadline > *series.cutoff:
			reasons[i] = "bar_not_closed"
		case series.err != "":
			reasons[i] = series.err
		default:
			r.Signal[i], reasons[i] = decide(i, deadline)
		}
	}
	if last := n - 1; series.cutoff != nil && n >= 2 && reasons[last] == "bar_not_closed" && !isNaN(e.numbers["deadline_ms"][last-1]) {
		if age := float64(*series.cutoff) - e.numbers["deadline_ms"][last-1]; age >= 0 && age < float64(interval) {
			r.Signal[last], reasons[last], carried[last] = r.Signal[last-1], reasons[last-1], 1
			e.copyRow(last, last-1)
		}
	}
	return r.sealed(e, reasons, premiumCodes)
}
