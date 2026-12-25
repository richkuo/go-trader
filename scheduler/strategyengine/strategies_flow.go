package strategyengine

import (
	"fmt"
	"math/big"
)

const (
	flowMinuteMS = 60_000
	flowGraceMS  = 5_000
	flowScale    = 8
	flowSide     = "hyperliquid-trades-side-aggressor/1638-v1"
)

var tradeFlowContract = map[string]any{"source": "hyperliquid_ws_trades", "units": "base", "time_basis": "event_time_receipt_cutoff",
	"identity": "venue+namespace+coin+time+tid", "interval_ms": flowMinuteMS, "reorder_grace_ms": flowGraceMS, "max_event_gap_ms": 30_000, "decimal_scale": flowScale}

func init() {
	registerOpen("cumulative_volume_delta_divergence", openStrategy{run: volumeDeltaDivergence, sealed: []string{"trade_flow_observations"}, validate: func(p Params) error {
		left, right := p.between("left_span", 1, 10), p.between("right_span", 1, 10)
		low, high := p.between("min_separation", 1, 96), p.between("max_separation", 2, 288)
		p.between("setup_expiry", 1, 96)
		hours := p.oneOf("session_hours", 1, 2, 3, 4, 6, 8, 12, 24)
		interval := p.between("expected_interval_ms", 60_000, 3_600_000)
		p.within("delta_threshold", func(v float64) bool { return v >= 0 && v < 1 }, "in [0, 1)")
		p.boolean("delta_confirmation")
		session := hours * int(hourMS)
		switch {
		case interval%flowMinuteMS != 0:
			return fmt.Errorf("expected_interval_ms %d is not a multiple of one minute", interval)
		case session%interval != 0:
			return fmt.Errorf("expected_interval_ms %d does not divide the %d ms session", interval, session)
		case low > high:
			return fmt.Errorf("min_separation %d is above max_separation %d", low, high)
		case left+right+low+1 > session/interval:
			return fmt.Errorf("the pivot spans do not fit one %d-bar session", session/interval)
		}
		return nil
	}})
}

type flowMinute struct {
	start            int64
	buy, sell, total string
	delta, volume    *big.Int
	trades           int64
	finalized        int64
	invalid          int64
	invalidated      bool
	hash             string
}

func (m *flowMinute) available(at int64) bool {
	return m.finalized <= at && (!m.invalidated || at < m.invalid)
}

type tradeFlow struct {
	err         string
	minutes     map[int64]*flowMinute
	cutoff      *int64
	barInterval int64
	hasInterval bool
}

func parseTradeFlow(input any) tradeFlow {
	unsupported := tradeFlow{err: "unsupported_trade_flow"}
	if input == nil {
		return tradeFlow{err: "trade_flow_unavailable"}
	}
	obs, ok := input.(map[string]any)
	switch {
	case !ok:
		return unsupported
	case !truthy(obs["available"]):
		return tradeFlow{err: "trade_flow_unavailable"}
	case !sameJSON(obs["kind"], "trade_flow"):
		return unsupported
	}
	for key, want := range tradeFlowContract {
		if !sameJSON(obs[key], want) {
			return unsupported
		}
	}
	if !sameJSON(obs["side_evidence"], flowSide) {
		return tradeFlow{err: "side_unverified"}
	}
	flow := tradeFlow{minutes: map[int64]*flowMinute{}}
	flow.barInterval, flow.hasInterval = wholeInt(obs["bar_interval_ms"])
	if obs["cutoff_ms"] != nil {
		cutoff, ok := wholeInt(obs["cutoff_ms"])
		if !ok {
			return unsupported
		}
		flow.cutoff = &cutoff
	}
	intervals, ok := obs["intervals"].([]any)
	if !ok {
		return unsupported
	}
	for _, item := range intervals {
		m := parseFlowMinute(item, flow.cutoff)
		if m == nil || flow.minutes[m.start] != nil {
			return unsupported
		}
		flow.minutes[m.start] = m
	}
	return flow
}

func parseFlowMinute(item any, cutoff *int64) *flowMinute {
	iv, _ := item.(map[string]any)
	m := &flowMinute{invalidated: iv["invalid_ms"] != nil}
	start, okStart := wholeInt(iv["start_ms"])
	end, okEnd := wholeInt(iv["end_ms"])
	finalized, okFinal := wholeInt(iv["finalized_ms"])
	trades, okTrades := wholeInt(iv["trades"])
	okInvalid := true
	if m.invalidated {
		m.invalid, okInvalid = wholeInt(iv["invalid_ms"])
	}
	if !okStart || !okEnd || !okFinal || !okTrades || !okInvalid || floorMod(start, flowMinuteMS) != 0 || end != start+flowMinuteMS || trades < 0 {
		return nil
	}
	m.start, m.finalized, m.trades = start, finalized, trades
	units := [3]*big.Int{}
	for i, text := range []*string{&m.buy, &m.sell, &m.total} {
		s, fraction, ok := canonicalDecimal(iv[[]string{"buy", "sell", "total"}[i]])
		if !ok || fraction > flowScale {
			return nil
		}
		*text, units[i] = s, decimalUnits(s, flowScale)
	}
	m.volume = units[2]
	if m.delta = new(big.Int).Sub(units[0], units[1]); new(big.Int).Add(units[0], units[1]).Cmp(m.volume) != 0 {
		return nil
	}
	if (trades == 0) != (m.volume.Sign() == 0) || finalized < start {
		return nil
	}
	switch iv["status"] {
	case any("complete"):
		if finalized < end+flowGraceMS || (cutoff != nil && m.invalidated && m.invalid <= *cutoff) {
			return nil
		}
	case any("invalid"):
		if !m.invalidated {
			return nil
		}
	default:
		return nil
	}
	m.hash = orText(iv["records_hash"], "")
	return m
}

func (m *flowMinute) evidence() any {
	return []any{m.start, decimalText(m.buy), decimalText(m.sell), decimalText(m.total), m.trades, m.hash}
}

func flowSHA256(minutes []*flowMinute) string {
	parts := make([]any, len(minutes))
	for i, m := range minutes {
		parts[i] = m.evidence()
	}
	return jsonSHA256(parts)
}

func unitsFloat(units *big.Int) float64 { return ratFloat(new(big.Rat).SetFrac(units, flowUnit)) }

var flowUnit = big.NewInt(100_000_000)

type barFlow struct {
	delta, total *big.Int
	minutes      []*flowMinute
	matches      bool
}

func (b *barFlow) available(at int64) bool {
	for _, m := range b.minutes {
		if !m.available(at) {
			return false
		}
	}
	return true
}

// barFlows gives the trade flow of each clean bar, or nil when a minute of the bar is missing.
func (flow *tradeFlow) barFlows(f *Frame, opens []int64, rows []string, interval int64) []*barFlow {
	out := make([]*barFlow, f.Len())
	if flow.err != "" {
		return out
	}
	for i := range out {
		if rows[i] != "" || flow.minutes[opens[i]] == nil {
			continue
		}
		b := &barFlow{delta: new(big.Int), total: new(big.Int)}
		for start := opens[i]; start < opens[i]+interval; start += flowMinuteMS {
			m := flow.minutes[start]
			if m == nil {
				b = nil
				break
			}
			b.delta.Add(b.delta, m.delta)
			b.total.Add(b.total, m.volume)
			b.minutes = append(b.minutes, m)
		}
		if b != nil {
			b.matches = unitsFloat(b.total) == f.Volume[i]
			out[i] = b
		}
	}
	return out
}

func (flow *tradeFlow) closedAt(deadline int64) bool {
	return flow.cutoff == nil || deadline <= *flow.cutoff
}

var volumeDeltaCodes = map[string]float64{"entry_long": 1, "entry_short": -1, "no_setup": 0, "setup_active": 2, "armed_long": 3, "armed_short": 4,
	"delta_not_confirmed": 5, "opposing_entries": 6, "setup_cleared_flow": 7, "setup_expired": 8, "superseded": 9, "inconsistent_ohlc": 12, "timestamp_order": 13,
	"bar_not_closed": 16, "incomplete_session_start": 17, "incomplete_session_candles": 18, "trade_flow_unavailable": 20, "unsupported_trade_flow": 21,
	"side_unverified": 22, "flow_unavailable": 23, "zero_flow_volume": 24, "cadence_mismatch": 25}

var volumeDeltaPriority = []string{"entry_long", "entry_short", "opposing_entries", "armed_long", "armed_short", "setup_cleared_flow", "setup_expired",
	"superseded", "delta_not_confirmed", "zero_flow_volume", "flow_unavailable"}

type deltaSetup struct {
	confirmed, pivot int
	reclaim          float64
	row              evidenceRow
}

func firstEvent(events map[string]bool, priority []string, otherwise string) string {
	for _, name := range priority {
		if events[name] {
			return name
		}
	}
	return otherwise
}

var tradeSides = [2]string{"long", "short"}

func volumeDeltaDivergence(f *Frame, p Params) *Result {
	n := f.Len()
	r := newResult(n)
	interval := int64(p.integer("expected_interval_ms"))
	threshold, session := p.num("delta_threshold"), int64(p.integer("session_hours"))*hourMS
	left, right, expiry := p.integer("left_span"), p.integer("right_span"), p.integer("setup_expiry")
	minGap, maxGap := p.integer("min_separation"), p.integer("max_separation")
	e := newEvidence(n, "cvd_", []string{"side", "setup_id", "flow_sha256"}, []string{"p1_ms", "p2_ms", "confirm_ms", "p1_price", "p2_price", "p1_delta",
		"p2_delta", "delta_change", "total_volume", "ratio", "reclaim", "session_ms", "flow_bars", "deadline_ms"})
	flowOK, carried := make([]float64, n), make([]float64, n)
	r.constant("cvd_threshold", threshold)
	r.set("cvd_flow_available", flowOK)
	r.set("cvd_carried", carried)
	if f.cadenceMismatch(interval) {
		return r.sealedHold(e, "cadence_mismatch", volumeDeltaCodes)
	}
	flow := parseTradeFlow(p["trade_flow_observations"])
	if flow.err == "" && flow.hasInterval && flow.barInterval != interval {
		flow = tradeFlow{err: "unsupported_trade_flow"}
	}
	opens := f.gridOpens(interval)
	rows := sealedRowReasons(f, opens, interval, true)
	bars := flow.barFlows(f, opens, rows, interval)
	usable := func(j int) bool { return bars[j] != nil && bars[j].matches }

	reasons := make([]string, n)
	var (
		sessionID    int64
		inSession    bool
		first        int
		broken       bool
		lows, highs  []int
		setups       [2]*deltaSetup
		cumulative   map[int]*big.Int
		previous     int64
		havePrevious bool
	)
	for i := range reasons {
		if reasons[i] = rows[i]; rows[i] != "" {
			if inSession {
				broken, setups = true, [2]*deltaSetup{}
			}
			havePrevious = false
			continue
		}
		t := opens[i]
		deadline := t + interval
		e.num("deadline_ms", i, float64(deadline))
		id := floorDiv(t, session)
		spacing := havePrevious && t-previous != interval && inSession && id == sessionID
		previous, havePrevious = t, true
		if !inSession || id != sessionID {
			inSession, sessionID, first, broken = true, id, i, t != id*session
			lows, highs, setups, cumulative = nil, nil, [2]*deltaSetup{}, map[int]*big.Int{}
			running := new(big.Int)
			for j := i; j < n && rows[j] == "" && floorDiv(opens[j], session) == id && usable(j); j++ {
				running = new(big.Int).Add(running, bars[j].delta)
				cumulative[j] = running
			}
		}
		if spacing {
			broken, setups = true, [2]*deltaSetup{}
		}
		switch {
		case !flow.closedAt(deadline):
			reasons[i] = "bar_not_closed"
			continue
		case broken && opens[first] != id*session:
			reasons[i] = "incomplete_session_start"
			continue
		case broken:
			reasons[i] = "incomplete_session_candles"
			continue
		case flow.err != "":
			reasons[i] = flow.err
			continue
		}
		gap := first
		for gap <= i && usable(gap) && bars[gap].available(deadline) {
			gap++
		}
		flowOK[i] = flag01(gap >= i)
		events := map[string]bool{}
		for k, s := range setups {
			switch {
			case s == nil:
			case gap <= s.pivot:
				setups[k], events["setup_cleared_flow"] = nil, true
			case i > s.confirmed+expiry:
				setups[k], events["setup_expired"] = nil, true
			}
		}
		longHit, shortHit := setups[0] != nil && f.Close[i] > setups[0].reclaim, setups[1] != nil && f.Close[i] < setups[1].reclaim
		switch {
		case longHit && shortHit:
			setups, events["opposing_entries"] = [2]*deltaSetup{}, true
		case longHit:
			e.put(i, setups[0].row)
			setups[0], r.Signal[i], events["entry_long"] = nil, 1, true
		case shortHit:
			e.put(i, setups[1].row)
			setups[1], r.Signal[i], events["entry_short"] = nil, -1, true
		}
		pivot := i - right
		for k := range setups {
			if pivot-left < first {
				break
			}
			series, book, better, trigger := f.Low, &lows, below, f.High[i]
			if k == 1 {
				series, book, better, trigger = f.High, &highs, above, f.Low[i]
			}
			strict := true
			for j := pivot - left; j <= i; j++ {
				strict = strict && (j == pivot || better(series[pivot], series[j]))
			}
			if !strict {
				continue
			}
			prior := -1
			if len(*book) > 0 {
				prior = (*book)[len(*book)-1]
			}
			*book = append(*book, pivot)
			if prior < 0 || pivot-prior < minGap || pivot-prior > maxGap || !better(series[pivot], series[prior]) {
				continue
			}
			if gap <= pivot {
				events["flow_unavailable"] = true
				continue
			}
			total := new(big.Int)
			for j := prior + 1; j <= pivot; j++ {
				total.Add(total, bars[j].total)
			}
			if total.Sign() == 0 {
				events["zero_flow_volume"] = true
				continue
			}
			change := new(big.Int).Sub(cumulative[pivot], cumulative[prior])
			ratio := ratFloat(new(big.Rat).SetFrac(change, total))
			if confirmed := (k == 0 && ratio > threshold) || (k == 1 && ratio < -threshold); p.flag("delta_confirmation") && !confirmed {
				events["delta_not_confirmed"] = true
				continue
			}
			var minutes []*flowMinute
			for j := first; j <= pivot; j++ {
				minutes = append(minutes, bars[j].minutes...)
			}
			if setups[k] != nil {
				events["superseded"] = true
			}
			side := tradeSides[k]
			setups[k] = &deltaSetup{confirmed: i, pivot: pivot, reclaim: trigger, row: evidenceRow{
				texts: map[string]string{"side": side, "setup_id": fmt.Sprintf("%s:%d", side, t), "flow_sha256": flowSHA256(minutes)},
				numbers: map[string]float64{"p1_ms": float64(opens[prior]), "p2_ms": float64(opens[pivot]), "confirm_ms": float64(t),
					"p1_price": series[prior], "p2_price": series[pivot], "p1_delta": unitsFloat(cumulative[prior]), "p2_delta": unitsFloat(cumulative[pivot]),
					"delta_change": unitsFloat(change), "total_volume": unitsFloat(total), "ratio": ratio, "reclaim": trigger,
					"session_ms": float64(id * session), "flow_bars": float64(pivot - first + 1)}}}
			events["armed_"+side] = true
			if r.Signal[i] == 0 && e.texts["side"][i] == "" {
				e.put(i, setups[k].row)
			}
		}
		otherwise := "no_setup"
		if setups[0] != nil || setups[1] != nil {
			otherwise = "setup_active"
		}
		reasons[i] = firstEvent(events, volumeDeltaPriority, otherwise)
	}
	if last := n - 1; flow.cutoff != nil && n >= 2 && reasons[last] == "bar_not_closed" && !isNaN(e.numbers["deadline_ms"][last-1]) {
		if age := float64(*flow.cutoff) - e.numbers["deadline_ms"][last-1]; age >= 0 && age < float64(interval) {
			r.Signal[last], reasons[last], flowOK[last], carried[last] = r.Signal[last-1], reasons[last-1], flowOK[last-1], 1
			e.copyRow(last, last-1)
		}
	}
	return r.sealed(e, reasons, volumeDeltaCodes)
}
