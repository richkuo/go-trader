package strategyengine

import (
	"fmt"
	"math"
	"slices"
)

const (
	leaderCoin          = "BTC"
	leadLagContext      = "bitcoin_lead_lag_inputs/v1"
	leadLagBasisSealed  = "sealed_closed"
	leadLagModeLeader   = "lead_lag"
	leadLagModeFollower = "follower_momentum"
	leadLagModeTrend    = "btc_trend_filter"
)

func init() {
	registerOpen("bitcoin_lead_lag", openStrategy{run: bitcoinLeadLag, sealed: []string{"leader_context"}, validate: func(p Params) error {
		p.between("lag_bars", 1, 6)
		p.between("horizon_bars", 1, 12)
		training := p.between("training_bars", 48, 720)
		p.between("max_data_age_ms", 60_000, 86_400_000)
		p.oneOf("expected_interval_ms", 900_000, 3_600_000, 14_400_000)
		p.within("impulse_z", func(v float64) bool { return v >= 0.5 && v <= 6 }, "in [0.5, 6]")
		p.within("min_r2", func(v float64) bool { return v >= 0 && v < 1 }, "in [0, 1)")
		for _, name := range []string{"min_edge_bps", "cost_bps"} {
			p.within(name, func(v float64) bool { return v >= 0 && v <= 500 }, "in [0, 500]")
		}
		if mode := p.text("signal_mode"); mode != leadLagModeLeader && mode != leadLagModeFollower && mode != leadLagModeTrend {
			p.refuse("signal_mode", "a known mode")
		}
		if training%2 != 0 {
			return fmt.Errorf("training_bars must be even, got %d", training)
		}
		return nil
	}})
}

// LeadLagSupportBars is the count of closed bars that bitcoin_lead_lag needs with these resolved parameters.
func LeadLagSupportBars(p Params) int {
	return p.integer("training_bars") + 2*p.integer("lag_bars") + 2*p.integer("horizon_bars") - 2
}

var leadLagCodes = map[string]float64{"entry_long": 1, "entry_short": -1, "no_event": 0, "event_active": 2, "event_consumed": 3, "conflicting_events": 4,
	"insufficient_history": 10, "cadence_mismatch": 12, "nonfinite_input": 14, "timestamp_order": 15, "bar_spacing": 16, "leader_bar_missing": 17,
	"leader_unavailable": 18, "follower_is_leader": 19, "context_mismatch": 20, "decision_boundary_mismatch": 21, "event_stale": 22, "event_future": 23,
	"receipt_unknown": 24, "receipt_future": 25, "receipt_stale": 26}

func leaderTable(v any, follower string) (table map[int64]float64, reason, detail string) {
	ctx, ok := v.(map[string]any)
	switch {
	case v == nil:
		return nil, "leader_unavailable", "no leader context was supplied; leader rows come only from supplied inputs"
	case !ok || !sameJSON(ctx["kind"], leadLagContext):
		return nil, "leader_unavailable", "leader context is not a " + leadLagContext + " object"
	case !truthy(ctx["available"]):
		code := orText(ctx["hold_reason"], "leader_unavailable")
		if code == "follower_is_leader" {
			return nil, code, orText(ctx["detail"], "")
		}
		return nil, "leader_unavailable", code + ": " + orText(ctx["detail"], "")
	case !sameJSON(ctx["leader"], leaderCoin):
		return nil, "context_mismatch", fmt.Sprintf("leader %s is not %s", repr(ctx["leader"]), leaderCoin)
	}
	opens, okOpens := ctx["leader_open_ms"].([]any)
	closes, okCloses := ctx["leader_close"].([]any)
	if !okOpens || !okCloses || len(opens) != len(closes) {
		return nil, "context_mismatch", "leader rows are malformed"
	}
	table = make(map[int64]float64, len(opens))
	last := int64(math.MinInt64)
	for i := range opens {
		t, ok := wholeInt(opens[i])
		if !ok || t <= last {
			return nil, "context_mismatch", fmt.Sprintf("leader row %d has a missing, duplicate or reordered opening time", i)
		}
		last = t
		if c, ok := pythonFloat(closes[i]); ok && finite(c) && c > 0 {
			table[t] = c
		}
	}
	return table, "", ""
}

type leadLagFit struct {
	slope, intercept, r2, early, late, sigmaLeader, sigmaFollower float64
	first, last                                                   int
}

type leadLagEvent struct {
	at                 int
	move, sigma, trend float64
	direction          float64
	next, found        int
	info               *leadLagForecast
}

type leadLagForecast struct {
	fit                            *leadLagFit
	forecast, completed, remaining float64
}

func leastSquares(x, y []float64) (slope, intercept, r2 float64, ok bool) {
	mx, my := npMean(x), npMean(y)
	var sxx, sxy, syy float64
	for i := range x {
		dx, dy := x[i]-mx, y[i]-my
		sxx += float64(dx * dx)
		sxy += float64(dx * dy)
		syy += float64(dy * dy)
	}
	if !(sxx > 0) {
		return 0, 0, 0, false
	}
	slope = sxy / sxx
	intercept = my - float64(slope*mx)
	if syy > 0 {
		r2 = float64(sxy*sxy) / float64(sxx*syy)
	}
	return slope, intercept, r2, finite(slope, intercept, r2)
}

func bitcoinLeadLag(f *Frame, p Params) *Result {
	n := f.Len()
	r := newResult(n)
	interval, mode := int64(p.integer("expected_interval_ms")), p.text("signal_mode")
	lag, horizon, training, support := p.integer("lag_bars"), p.integer("horizon_bars"), p.integer("training_bars"), LeadLagSupportBars(p)
	minR2, impulse := p.num("min_r2"), p.num("impulse_z")
	threshold := p.num("cost_bps") + p.num("min_edge_bps")
	e := newEvidence(n, "bll_", []string{"event_id", "input_reason", "support_sha256", "mode"}, []string{"event_open_ms", "event_return", "event_sigma", "event_z",
		"direction", "forecast_start_ms", "forecast_end_ms", "slope", "intercept", "r2", "slope_first", "slope_second", "train_first_ms", "train_last_ms", "train_pairs",
		"forecast", "completed", "remaining_bps", "threshold_bps", "btc_trend", "decision_open_ms", "follower_close", "leader_close", "support_first_ms", "support_bars",
		"cutoff_ms", "boundary_ms", "event_age_ms"})
	hold := func(reason, detail string) *Result {
		for i := range n {
			e.text("mode", i, mode)
			e.text("input_reason", i, detail)
		}
		return r.sealedHold(e, reason, leadLagCodes)
	}
	if f.cadenceMismatch(interval) {
		return hold("cadence_mismatch", fmt.Sprintf("frame cadence %d != %d", f.IntervalMS, interval))
	}
	ctx, _ := p["leader_context"].(map[string]any)
	follower := orText(ctx["follower"], "")
	if follower == leaderCoin {
		return hold("follower_is_leader", "the follower is the BTC leader")
	}
	table, why, detail := leaderTable(p["leader_context"], follower)
	if why != "" {
		return hold(why, detail)
	}

	opens := f.gridOpens(interval)
	leader, logFollower, logLeader := newSeries(n, nan), newSeries(n, nan), newSeries(n, nan)
	reasons, runStart := make([]string, n), make([]int, n)
	previous := int64(math.MinInt64)
	for i, t := range opens {
		runStart[i] = -1
		if floorMod(t, interval) != 0 {
			reasons[i] = "bar_spacing"
			continue
		}
		ordered := t > previous
		previous = max(previous, t)
		c, known := table[t]
		switch {
		case !ordered:
			reasons[i] = "timestamp_order"
		case !(f.Close[i] > 0):
			reasons[i] = "nonfinite_input"
		case !known:
			reasons[i] = "leader_bar_missing"
		default:
			leader[i], logFollower[i], logLeader[i] = c, math.Log(f.Close[i]), math.Log(c)
			if runStart[i] = i; i > 0 && runStart[i-1] >= 0 && t-opens[i-1] == interval {
				runStart[i] = runStart[i-1]
			}
		}
	}
	clean := func(lo, hi int) bool { return lo >= 0 && hi < n && runStart[hi] >= 0 && runStart[hi] <= lo }
	moveLeader, moveFollower, ahead := newSeries(n, nan), newSeries(n, nan), newSeries(n, nan)
	for i := range opens {
		if clean(i-1, i) {
			moveLeader[i], moveFollower[i] = logLeader[i]-logLeader[i-1], logFollower[i]-logFollower[i-1]
		}
		if from, to := i+lag-1, i+lag+horizon-1; clean(from, to) {
			ahead[i] = logFollower[to] - logFollower[from]
		}
	}
	fits := map[int]*leadLagFit{}
	fitAt := func(d int) *leadLagFit {
		if fit, ok := fits[d]; ok {
			return fit
		}
		fits[d] = nil
		last := d - lag - horizon + 1
		first := last - training + 1
		if !clean(first-1, d) {
			return nil
		}
		x, y, own := moveLeader[first:last+1], ahead[first:last+1], moveFollower[first:last+1]
		if !finite(x...) || !finite(y...) || !finite(own...) {
			return nil
		}
		fit := &leadLagFit{first: first, last: last, early: nan, late: nan, sigmaLeader: npStd(x), sigmaFollower: npStd(own)}
		var ok bool
		if fit.slope, fit.intercept, fit.r2, ok = leastSquares(x, y); !ok {
			return nil
		}
		half := training / 2
		if slope, _, _, ok := leastSquares(x[:half], y[:half]); ok {
			fit.early = slope
		}
		if slope, _, _, ok := leastSquares(x[half:], y[half:]); ok {
			fit.late = slope
		}
		fits[d] = fit
		return fit
	}
	newEvent := func(j int) *leadLagEvent {
		if j < 0 {
			return nil
		}
		fit := fitAt(j)
		if fit == nil || isNaN(moveLeader[j]) || isNaN(moveFollower[j]) {
			return nil
		}
		ev := &leadLagEvent{at: j, move: moveLeader[j], sigma: fit.sigmaLeader, trend: nan, direction: 1, next: j, found: -1}
		if mode != leadLagModeLeader {
			ev.move, ev.sigma = moveFollower[j], fit.sigmaFollower
		}
		if !(ev.sigma > 0) || ev.move == 0 || !(math.Abs(ev.move) >= impulse*ev.sigma) {
			return nil
		}
		if ev.move < 0 {
			ev.direction = -1
		}
		if mode == leadLagModeTrend {
			if !clean(j-horizon, j) {
				return nil
			}
			if ev.trend = pairwiseSum(moveLeader[j-horizon+1 : j+1]); !(ev.trend*ev.direction > 0) {
				return nil
			}
		}
		return ev
	}
	qualifies := func(ev *leadLagEvent, d int) (bool, *leadLagForecast) {
		if mode != leadLagModeLeader {
			return d == ev.at, nil
		}
		fit, from := fitAt(d), ev.at+lag-1
		if fit == nil || d < ev.at || d > ev.at+lag+horizon-2 || !(fit.slope > 0 && fit.early > 0 && fit.late > 0 && fit.r2 >= minR2) {
			return false, nil
		}
		x := &leadLagForecast{fit: fit, forecast: fit.intercept + float64(fit.slope*ev.move)}
		if d > from {
			x.completed = logFollower[d] - logFollower[from]
		}
		x.remaining = (x.forecast - x.completed) * 10_000
		return ev.direction*x.forecast > 0 && ev.direction*x.remaining > threshold, x
	}
	span := 1
	if mode == leadLagModeLeader {
		span = lag + horizon - 1
	}
	events := map[int]*leadLagEvent{}
	timeframe := map[int64]string{900_000: "15m", 3_600_000: "1h", 14_400_000: "4h"}[interval]
	for i := range reasons {
		e.text("mode", i, mode)
		if reasons[i] != "" {
			continue
		}
		reasons[i] = "no_event"
		e.put(i, evidenceRow{numbers: map[string]float64{"decision_open_ms": float64(opens[i]), "follower_close": f.Close[i], "leader_close": leader[i]}})
		from := i - support + 1
		if !clean(from, i) {
			reasons[i] = "insufficient_history"
			continue
		}
		e.put(i, evidenceRow{numbers: map[string]float64{"support_first_ms": float64(opens[from]), "support_bars": float64(support)}})
		var latest, fired *leadLagEvent
		consumed, conflict := false, false
		for j := i - span + 1; j <= i; j++ {
			ev, ok := events[j]
			if !ok {
				ev = newEvent(j)
				events[j] = ev
			}
			if ev == nil {
				continue
			}
			for latest = ev; ev.found < 0 && ev.next <= min(i, ev.at+span-1); ev.next++ {
				if ok, info := qualifies(ev, ev.next); ok {
					ev.found, ev.info = ev.next, info
				}
			}
			switch {
			case ev.found == i:
				conflict = conflict || (fired != nil && fired.direction != ev.direction)
				fired = ev
			case ev.found >= 0:
				consumed = true
			}
		}
		switch {
		case latest == nil:
			continue
		case fired == nil:
			if reasons[i] = "event_active"; consumed {
				reasons[i] = "event_consumed"
			}
			e.num("event_open_ms", i, float64(opens[latest.at]))
			continue
		case conflict:
			reasons[i] = "conflicting_events"
			continue
		}
		source, way := leaderCoin, "up"
		if mode != leadLagModeLeader {
			if source = follower; source == "" {
				source = "follower"
			}
		}
		if r.Signal[i], reasons[i] = fired.direction, "entry_long"; fired.direction < 0 {
			reasons[i], way = "entry_short", "down"
		}
		at := float64(opens[fired.at])
		sample := make([]any, 0, support)
		for k := from; k <= i; k++ {
			sample = append(sample, []any{opens[k], f.Close[k], leader[k]})
		}
		e.put(i, evidenceRow{texts: map[string]string{"event_id": fmt.Sprintf("%s:%s:%d:%s:%s", source, timeframe, opens[fired.at], way, mode),
			"support_sha256": jsonSHA256(sample)},
			numbers: map[string]float64{"event_open_ms": at, "event_return": fired.move, "event_sigma": fired.sigma, "event_z": math.Abs(fired.move) / fired.sigma,
				"direction": fired.direction, "btc_trend": fired.trend, "threshold_bps": threshold}})
		fit := fitAt(i)
		if x := fired.info; x != nil {
			fit = x.fit
			e.put(i, evidenceRow{numbers: map[string]float64{"forecast": x.forecast, "completed": x.completed, "remaining_bps": x.remaining,
				"forecast_start_ms": at + float64(int64(lag-1)*interval), "forecast_end_ms": at + float64(int64(lag+horizon-1)*interval)}})
		}
		if fit != nil {
			e.put(i, evidenceRow{numbers: map[string]float64{"slope": fit.slope, "intercept": fit.intercept, "r2": fit.r2, "slope_first": fit.early,
				"slope_second": fit.late, "train_first_ms": float64(opens[fit.first]), "train_last_ms": float64(opens[fit.last]), "train_pairs": float64(training)}})
		}
	}
	if sameJSON(ctx["basis"], leadLagBasisSealed) {
		if reason, detail := leadLagGate(ctx, e, n-1, opens[n-1]+interval, int64(p.integer("max_data_age_ms"))); reason != "" {
			r.Signal[n-1], reasons[n-1] = 0, reason
			e.text("input_reason", n-1, detail)
		}
	}
	return r.sealed(e, slices.Clone(reasons), leadLagCodes)
}

// leadLagGate holds the last row when the sealed inputs do not prove that it is the bar that just closed.
func leadLagGate(ctx map[string]any, e evidence, i int, rowBoundary, limit int64) (reason, detail string) {
	cutoff, okCutoff := wholeInt(ctx["cutoff_ms"])
	boundary, okBoundary := wholeInt(ctx["boundary_ms"])
	sealed, okSealed := wholeInt(ctx["sealed_at_ms"])
	if okCutoff {
		e.num("cutoff_ms", i, float64(cutoff))
	}
	if okBoundary {
		e.num("boundary_ms", i, float64(boundary))
	}
	if !okCutoff || !okBoundary || rowBoundary != boundary {
		declared := "None"
		if okBoundary {
			declared = fmt.Sprint(boundary)
		}
		return "decision_boundary_mismatch", fmt.Sprintf("decision row boundary %d != sealed boundary %s", rowBoundary, declared)
	}
	age := cutoff - boundary
	e.num("event_age_ms", i, float64(age))
	switch {
	case age < 0:
		return "event_future", fmt.Sprintf("boundary %d is after the cutoff %d", boundary, cutoff)
	case age > limit:
		return "event_stale", fmt.Sprintf("closed bar is %d ms old, over max_data_age_ms %d", age, limit)
	}
	for _, role := range []string{"leader", "follower"} {
		recv, ok := wholeInt(ctx[role+"_last_recv_at_ms"])
		switch {
		case !ok || !okSealed:
			return "receipt_unknown", role + " frame carries no receipt time"
		case recv > sealed:
			return "receipt_future", fmt.Sprintf("%s receipt %d is after the seal %d", role, recv, sealed)
		case sealed-recv > limit:
			return "receipt_stale", fmt.Sprintf("%s receipt is %d ms old, over %d", role, sealed-recv, limit)
		}
	}
	return "", ""
}
