package strategyengine

import (
	"fmt"
	"math"
	"math/big"
	"slices"
)

const (
	absorptionATR         = 14
	absorptionSearchMS    = 24 * hourMS
	absorptionPivot       = 2
	absorptionMaxBars     = 200
	absorptionRetentionMS = 26 * hourMS
)

type absorptionSupport struct {
	session, interval, flowWindow int64
	sessionBars, prelude, post    int
}

func newAbsorptionSupport(p Params) absorptionSupport {
	start, end := p.between("session_start_hour_utc", 0, 23), p.between("session_end_hour_utc", 0, 23)
	s := absorptionSupport{interval: int64(p.between("expected_interval_ms", 60_000, 1_800_000)), session: floorMod(int64(end-start), 24) * hourMS}
	s.sessionBars = int(s.session / s.interval)
	s.prelude = max(s.sessionBars, p.between("gap_window", 1, 48)+absorptionATR)
	s.post = p.between("sweep_window", 1, 96) + p.between("max_sweep_bars", 1, 24) + p.between("confirm_window", 1, 48) + p.between("setup_expiry", 1, 96) - 1
	s.flowWindow = s.session + int64(s.post+1)*s.interval + flowMinuteMS
	return s
}

func init() {
	registerOpen("sweep_absorption_ifvg", openStrategy{run: sweepAbsorption, sealed: []string{"trade_flow_observations", "htf_candles"}, validate: func(p Params) error {
		s := newAbsorptionSupport(p)
		p.within("sweep_atr_mult", func(v float64) bool { return v >= 0 && v <= 5 }, "in [0, 5]")
		p.within("absorption_threshold", func(v float64) bool { return v >= 0 && v < 1 }, "in [0, 1)")
		for _, name := range []string{"min_fvg_atr", "min_displacement_atr"} {
			p.within(name, func(v float64) bool { return v >= 0 && v <= 10 }, "in [0, 10]")
		}
		p.within("entry_level", func(v float64) bool { return v >= 0 && v <= 1 }, "in [0, 1]")
		p.boolean("absorption_filter")
		switch {
		case s.session == 0:
			return fmt.Errorf("session_start_hour_utc equals session_end_hour_utc")
		case s.interval%flowMinuteMS != 0 || hourMS%s.interval != 0:
			return fmt.Errorf("expected_interval_ms %d is not a whole number of minutes that divides one hour", s.interval)
		case s.sessionBars < 2:
			return fmt.Errorf("the session holds %d bars; it needs at least 2", s.sessionBars)
		case s.prelude+s.post+1 > absorptionMaxBars:
			return fmt.Errorf("the setup needs %d bars, over the %d-bar decision window", s.prelude+s.post+1, absorptionMaxBars)
		case s.flowWindow > absorptionRetentionMS:
			return fmt.Errorf("the trade-flow window %d ms is over the %d ms retention", s.flowWindow, int64(absorptionRetentionMS))
		case s.session+int64(s.post)*s.interval > dayMS:
			return fmt.Errorf("the session and its setups span more than 24 hours")
		}
		return nil
	}})
}

// hourlyContext is the one-hour candle frame that gives the higher-timeframe bias.
type hourlyContext struct {
	opens     []int64
	high, low []float64
}

func parseHourly(input any) *hourlyContext {
	obs, _ := input.(map[string]any)
	if !truthy(obs["available"]) || !sameJSON(obs["kind"], "htf_candles") {
		return nil
	}
	if interval, ok := wholeInt(obs["interval_ms"]); !ok || interval != hourMS {
		return nil
	}
	kind, given := obs["timestamp_kind"]
	if !given {
		kind = TimestampOpen
	}
	if kind != any(TimestampOpen) && kind != any(TimestampNativeClose) {
		return nil
	}
	rows, ok := obs["rows"].([]any)
	if !ok {
		return nil
	}
	h := &hourlyContext{}
	for _, item := range rows {
		row, _ := item.([]any)
		if len(row) < 5 {
			return nil
		}
		open, ok := wholeInt(row[0])
		var v [4]float64
		for k := range v {
			price, okPrice := pythonFloat(row[k+1])
			v[k], ok = price, ok && okPrice && finite(price)
		}
		o, hi, lo, c := v[0], v[1], v[2], v[3]
		if kind == any(TimestampNativeClose) {
			open += 1 - hourMS
		}
		if !ok || hi < lo || o > hi || o < lo || c > hi || c < lo || lo <= 0 || floorMod(open, hourMS) != 0 ||
			(len(h.opens) > 0 && open <= h.opens[len(h.opens)-1]) {
			return nil
		}
		h.opens, h.high, h.low = append(h.opens, open), append(h.high, hi), append(h.low, lo)
	}
	return h
}

// lastTwoPivots gives the two newest confirmed pivots of the search window that ends with the close of row j.
func (h *hourlyContext) lastTwoPivots(s []float64, better func(v, other float64) bool, j int, closeMS int64) []int {
	var out []int
	for k := j - absorptionPivot; k >= absorptionPivot && h.opens[k] >= closeMS-absorptionSearchMS && len(out) < 2; k-- {
		if h.opens[k+absorptionPivot]-h.opens[k-absorptionPivot] != 2*absorptionPivot*hourMS || h.opens[k]+(absorptionPivot+1)*hourMS > closeMS {
			continue
		}
		strict := true
		for m := k - absorptionPivot; m <= k+absorptionPivot; m++ {
			strict = strict && (m == k || better(s[k], s[m]))
		}
		if strict {
			out = append(out, k)
		}
	}
	slices.Reverse(out)
	return out
}

func (h *hourlyContext) biasAtClose(j int) (float64, bool) {
	closeMS := h.opens[j] + hourMS
	first := closeMS - absorptionSearchMS - absorptionPivot*hourMS
	need := int((closeMS - first) / hourMS)
	if j-need+1 < 0 || h.opens[j-need+1] != first {
		return 0, false
	}
	lows, highs := h.lastTwoPivots(h.low, below, j, closeMS), h.lastTwoPivots(h.high, above, j, closeMS)
	long := len(lows) == 2 && h.low[lows[1]] > h.low[lows[0]]
	short := len(highs) == 2 && h.high[highs[1]] < h.high[highs[0]]
	switch {
	case long && !short:
		return 1, true
	case short && !long:
		return -1, true
	}
	return 0, true
}

func (h *hourlyContext) biasAt(deadline int64) (float64, bool) {
	if h == nil || len(h.opens) == 0 {
		return 0, false
	}
	boundary := floorDiv(deadline, hourMS) * hourMS
	j, found := slices.BinarySearch(h.opens, boundary-hourMS)
	if !found {
		return 0, false
	}
	// Python shifts the bias by one row and then fills forward, so a gap after row j leaves the bias of the row before it.
	if j+1 < len(h.opens) && h.opens[j+1] != boundary {
		j--
	}
	if j < 0 {
		return 0, false
	}
	return h.biasAtClose(j)
}

var absorptionCodes = map[string]float64{"entry_long": 1, "entry_short": -1, "no_setup": 0, "armed_long": 2, "armed_short": 3, "setup_active": 4, "awaiting_sweep": 5,
	"awaiting_reclaim": 6, "awaiting_displacement": 7, "in_session": 8, "opposing_entries": 9, "sweep_not_reclaimed": 20, "no_gap": 21, "displacement_weak": 22,
	"no_displacement": 23, "absorption_new_delta_extreme": 24, "absorption_failed": 25, "zero_flow_volume": 26, "flow_unavailable": 27, "flow_volume_mismatch": 28,
	"htf_bias_rejected": 29, "setup_expired": 30, "wick_broken": 31, "retest_failed": 32, "setup_cleared_flow": 33, "session_reset": 34, "insufficient_history": 40,
	"inconsistent_ohlc": 42, "timestamp_order": 43, "bar_spacing": 45, "cadence_mismatch": 46, "bar_not_closed": 48, "trade_flow_unavailable": 50,
	"unsupported_trade_flow": 51, "side_unverified": 52, "htf_unavailable": 53, "decision_time_missing": 60, "decision_bar_stale": 61, "decision_bar_future": 62,
	"decision_boundary_mismatch": 63}

var absorptionPriority = []string{"entry_long", "entry_short", "opposing_entries", "armed_long", "armed_short", "setup_cleared_flow", "wick_broken", "retest_failed",
	"setup_expired", "absorption_new_delta_extreme", "absorption_failed", "zero_flow_volume", "flow_volume_mismatch", "flow_unavailable", "htf_bias_rejected",
	"displacement_weak", "no_displacement", "no_gap", "sweep_not_reclaimed"}

const (
	awaitSweep = iota
	inSweep
	awaitConfirm
	sweepArmed
	sweepDone
)

type absorptionSide struct {
	name             string
	sign             float64
	state            int
	start, end       int
	extreme          float64
	gap              int
	bottom, top      float64
	armed            int
	minutes          []*flowMinute
	entry            float64
	row              evidenceRow
	level            float64
	levelAt          int
	sessionStartedAt int
}

type absorptionRun struct {
	f        *Frame
	p        Params
	flow     *tradeFlow
	bars     []*barFlow
	hourly   *hourlyContext
	opens    []int64
	atr      []float64
	coin     string
	maxSweep int
	confirm  int
	expiry   int
	window   int
}

func (a *absorptionRun) findGap(s *absorptionSide) bool {
	for k := s.start - 1; k >= max(s.start-a.p.integer("gap_window"), 2); k-- {
		if isNaN(a.atr[k]) {
			continue
		}
		bottom, top := a.f.High[k], a.f.Low[k-2]
		if s.sign < 0 {
			bottom, top = a.f.High[k-2], a.f.Low[k]
		}
		if top > bottom && top-bottom >= a.p.num("min_fvg_atr")*a.atr[k] {
			s.gap, s.bottom, s.top = k, bottom, top
			return true
		}
	}
	return false
}

func (a *absorptionRun) arm(s *absorptionSide, i int, day, deadline int64) string {
	minutes := []*flowMinute{}
	for j := s.sessionStartedAt; j <= s.end; j++ {
		b := a.bars[j]
		if b == nil {
			return "flow_unavailable"
		}
		if !b.matches {
			return "flow_volume_mismatch"
		}
		minutes = append(minutes, b.minutes...)
	}
	for _, m := range minutes {
		if !m.available(deadline) {
			return "flow_unavailable"
		}
	}
	running, level := new(big.Int), new(big.Int)
	var extreme *big.Int
	at := 0
	for j := s.sessionStartedAt; j <= s.end; j++ {
		running.Add(running, a.bars[j].delta)
		if j == s.levelAt {
			level.Set(running)
		}
		if j >= s.start && (extreme == nil || running.Cmp(extreme) == -int(s.sign)) {
			extreme, at = new(big.Int).Set(running), j
		}
	}
	total := new(big.Int)
	for j := s.levelAt + 1; j <= at; j++ {
		total.Add(total, a.bars[j].total)
	}
	if total.Sign() == 0 {
		return "zero_flow_volume"
	}
	change := new(big.Int).Sub(extreme, level)
	if s.sign < 0 {
		change.Neg(change)
	}
	ratio := ratFloat(new(big.Rat).SetFrac(change, total))
	if a.p.flag("absorption_filter") {
		if change.Sign() <= 0 {
			return "absorption_new_delta_extreme"
		}
		if !(ratio > a.p.num("absorption_threshold")) {
			return "absorption_failed"
		}
	}
	bias, known := a.hourly.biasAt(deadline)
	switch {
	case !known:
		return "htf_unavailable"
	case bias != s.sign:
		return "htf_bias_rejected"
	}
	depth := float64(a.p.num("entry_level") * (s.top - s.bottom))
	if s.entry = s.top - depth; s.sign < 0 {
		s.entry = s.bottom + depth
	}
	s.armed, s.minutes = i, minutes
	ms := func(j int) float64 { return float64(a.opens[j]) }
	s.row = evidenceRow{texts: map[string]string{"side": s.name, "flow_sha256": flowSHA256(minutes),
		"setup_id": fmt.Sprintf("%s:%d:%s:%d:%d:%d", a.coin, day, s.name, a.opens[s.start], a.opens[s.end], a.opens[s.gap])},
		numbers: map[string]float64{"session_ms": float64(day), "session_level": s.level, "session_level_ms": ms(s.levelAt), "sweep_start_ms": ms(s.start),
			"sweep_end_ms": ms(s.end), "sweep_wick": s.extreme, "delta_session_level": unitsFloat(level), "delta_sweep": unitsFloat(extreme),
			"flow_volume": unitsFloat(total), "absorption_ratio": ratio, "gap_bottom": s.bottom, "gap_top": s.top, "gap_ms": ms(s.gap),
			"ce": (s.bottom + s.top) / 2, "entry_price": s.entry, "displacement_body": math.Abs(a.f.Close[i] - a.f.Open[i]), "displacement_atr": a.atr[i],
			"confirm_ms": ms(i), "htf_bias": bias, "flow_minutes": float64(len(minutes))}}
	return ""
}

// step moves one side by one bar. It returns the event of the bar, and a hold that taints the session.
func (a *absorptionRun) step(s *absorptionSide, i, j int, day, deadline int64) (event, hold string) {
	f, up := a.f, s.sign > 0
	beyond := func(price float64) bool { return (up && price < s.extreme) || (!up && price > s.extreme) }
	reach := f.Low[i]
	if !up {
		reach = f.High[i]
	}
	done := func(event string) (string, string) {
		s.state = sweepDone
		return event, ""
	}
	if s.state == awaitSweep {
		if j >= a.window {
			return done("")
		}
		if isNaN(a.atr[i]) {
			return "", "insufficient_history"
		}
		distance := (s.level - reach) * s.sign
		if !(distance > 0 && distance >= a.p.num("sweep_atr_mult")*a.atr[i]) {
			return "", ""
		}
		s.state, s.start, s.extreme = inSweep, i, reach
	}
	switch s.state {
	case inSweep:
		if beyond(reach) {
			s.extreme = reach
		}
		if (up && f.Close[i] > s.level) || (!up && f.Close[i] < s.level) {
			if s.end = i; !a.findGap(s) {
				return done("no_gap")
			}
			s.state = awaitConfirm
			return "", ""
		}
		if i-s.start+1 >= a.maxSweep {
			return done("sweep_not_reclaimed")
		}
	case awaitConfirm:
		switch {
		case i-s.end > a.confirm:
			return done("no_displacement")
		case beyond(f.Close[i]):
			return done("wick_broken")
		case (up && !(f.Close[i] > s.top)) || (!up && !(f.Close[i] < s.bottom)):
			if i-s.end == a.confirm {
				return done("no_displacement")
			}
			return "", ""
		case isNaN(a.atr[i]):
			return "", "insufficient_history"
		}
		body := (f.Close[i] - f.Open[i]) * s.sign
		if !(body > 0 && body >= a.p.num("min_displacement_atr")*a.atr[i]) {
			return done("displacement_weak")
		}
		if a.flow.err != "" {
			return "", a.flow.err
		}
		switch why := a.arm(s, i, day, deadline); why {
		case "":
			s.state = sweepArmed
			return "armed_" + s.name, ""
		case "htf_unavailable":
			return "", why
		default:
			return done(why)
		}
	case sweepArmed:
		if i-s.armed > a.expiry {
			return done("setup_expired")
		}
		if a.flow.err != "" {
			return "", a.flow.err
		}
		for _, m := range s.minutes {
			if !m.available(deadline) {
				return done("setup_cleared_flow")
			}
		}
		switch {
		case beyond(f.Close[i]):
			return done("wick_broken")
		case (up && f.High[i] < s.bottom) || (!up && f.Low[i] > s.top):
			return done("retest_failed")
		case (up && f.Low[i] <= s.entry) || (!up && f.High[i] >= s.entry):
			return done("entry_" + s.name)
		case i-s.armed == a.expiry:
			return done("setup_expired")
		}
	}
	return "", ""
}

func sweepAbsorption(f *Frame, p Params) *Result {
	n := f.Len()
	r := newResult(n)
	support := newAbsorptionSupport(p)
	interval := support.interval
	e := newEvidence(n, "sai_", []string{"side", "setup_id", "flow_sha256"}, []string{"session_ms", "session_level", "session_level_ms", "sweep_start_ms",
		"sweep_end_ms", "sweep_wick", "delta_session_level", "delta_sweep", "flow_volume", "absorption_ratio", "gap_bottom", "gap_top", "gap_ms", "ce", "entry_price",
		"displacement_body", "displacement_atr", "confirm_ms", "htf_bias", "flow_minutes", "deadline_ms"})
	flowOK := make([]float64, n)
	r.set("sai_flow_available", flowOK)
	if f.cadenceMismatch(interval) {
		return r.sealedHold(e, "cadence_mismatch", absorptionCodes)
	}
	opens := f.gridOpens(interval)
	flow := parseTradeFlow(p["trade_flow_observations"])
	if flow.err == "" && flow.hasInterval && flow.barInterval != interval {
		flow.err = "unsupported_trade_flow"
	}
	rows := sealedRowReasons(f, opens, interval, true)
	a := &absorptionRun{f: f, p: p, flow: &flow, bars: flow.barFlows(f, opens, rows, interval), hourly: parseHourly(p["htf_candles"]), opens: opens,
		maxSweep: p.integer("max_sweep_bars"), confirm: p.integer("confirm_window"), expiry: p.integer("setup_expiry"), window: p.integer("sweep_window")}
	if obs, ok := p["trade_flow_observations"].(map[string]any); ok {
		a.coin = orText(obs["coin"], "")
	}
	// runStart is the first row of the unbroken run that holds row i, or i+1 for a bad row.
	runStart := make([]int, n)
	tr := trueRange(f.High, f.Low, f.Close)
	for i := range runStart {
		switch {
		case rows[i] != "":
			runStart[i] = i + 1
		case i > 0 && rows[i-1] == "" && opens[i]-opens[i-1] == interval:
			runStart[i] = runStart[i-1]
			continue
		default:
			runStart[i] = i
		}
		tr[i] = nan
	}
	a.atr = newSeries(n, nan)
	for i := absorptionATR - 1; i < n; i++ {
		a.atr[i] = npMean(tr[i-absorptionATR+1 : i+1])
	}
	startOffset := int64(p.integer("session_start_hour_utc")) * hourMS

	reasons := make([]string, n)
	var (
		day         int64
		following   bool
		sides       []*absorptionSide
		taint       string
		supportFrom int
	)
	for i := range reasons {
		if reasons[i] = rows[i]; rows[i] != "" {
			continue
		}
		t := opens[i]
		deadline := t + interval
		e.num("deadline_ms", i, float64(deadline))
		if !flow.closedAt(deadline) {
			reasons[i] = "bar_not_closed"
			continue
		}
		active := slices.ContainsFunc(sides, func(s *absorptionSide) bool { return s.state != sweepDone })
		phase := floorMod(t-startOffset, dayMS)
		if phase < support.session {
			if reasons[i] = "in_session"; following && active && taint == "" {
				reasons[i] = "session_reset"
			}
			following, sides, taint = false, nil, ""
			continue
		}
		start := t - phase
		j := int((t - start - support.session) / interval)
		if !following || day != start {
			day, following, taint = start, true, ""
			sides = []*absorptionSide{{name: tradeSides[0], sign: 1}, {name: tradeSides[1], sign: -1}}
			if j < support.post {
				from := i - j - support.prelude
				if from < 0 || runStart[i] > from {
					taint = "insufficient_history"
				} else {
					supportFrom = from
					open := i - j - support.sessionBars
					for _, s := range sides {
						series, better := f.Low, below
						if s.sign < 0 {
							series, better = f.High, above
						}
						s.sessionStartedAt, s.levelAt = open, open
						for k := open; k < i-j; k++ {
							if better(series[k], series[s.levelAt]) {
								s.levelAt = k
							}
						}
						s.level = series[s.levelAt]
					}
				}
				if j > 0 && taint == "" {
					taint = "insufficient_history"
				}
			}
		}
		if j >= support.post {
			for _, s := range sides {
				s.state = sweepDone
			}
		}
		if taint != "" {
			reasons[i] = taint
			continue
		}
		if !slices.ContainsFunc(sides, func(s *absorptionSide) bool { return s.state != sweepDone }) {
			reasons[i] = "no_setup"
			continue
		}
		if runStart[i] > supportFrom {
			taint = "bar_spacing"
			reasons[i] = taint
			continue
		}
		events := map[string]bool{}
		for _, s := range sides {
			if s.state == sweepDone {
				continue
			}
			event, hold := a.step(s, i, j, day, deadline)
			if event != "" {
				events[event] = true
			}
			if hold != "" {
				taint = hold
			}
		}
		if taint != "" {
			reasons[i] = taint
			continue
		}
		if events["entry_long"] && events["entry_short"] {
			events = map[string]bool{"opposing_entries": true}
		}
		for _, s := range sides {
			if events["entry_"+s.name] {
				r.Signal[i] = s.sign
				e.put(i, s.row)
			}
		}
		otherwise := "no_setup"
		for _, s := range sides {
			if events["armed_"+s.name] && e.texts["side"][i] == "" {
				e.put(i, s.row)
			}
		}
		if reasons[i] = firstEvent(events, absorptionPriority, ""); reasons[i] == "" {
			states := []string{awaitSweep: "awaiting_sweep", inSweep: "awaiting_reclaim", awaitConfirm: "awaiting_displacement", sweepArmed: "setup_active"}
			best := -1
			for _, s := range sides {
				if s.state != sweepDone {
					best = max(best, s.state)
				}
				if s.state == sweepArmed && e.texts["side"][i] == "" {
					e.put(i, s.row)
				}
			}
			if best >= 0 {
				otherwise = states[best]
			}
			reasons[i] = otherwise
		}
		if flow.err == "" {
			flowOK[i] = flag01(a.bars[i] != nil && a.bars[i].matches)
		}
	}
	if last := n - 1; f.Decision != nil && rows[last] == "" {
		d, boundary := f.Decision, opens[last]+interval
		held := ""
		switch {
		case d.CutoffMS <= 0 || d.BoundaryMS <= 0:
			held = "decision_time_missing"
		case boundary != d.BoundaryMS:
			held = "decision_boundary_mismatch"
		case d.CutoffMS < boundary:
			held = "decision_bar_future"
		case d.CutoffMS-boundary >= interval:
			held = "decision_bar_stale"
		}
		if held != "" {
			r.Signal[last], reasons[last] = 0, held
		}
	}
	return r.sealed(e, reasons, absorptionCodes)
}
