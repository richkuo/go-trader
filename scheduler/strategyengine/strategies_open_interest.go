package strategyengine

import (
	"fmt"
	"math"
	"sort"
	"strings"
)

func init() {
	registerOpen("open_interest_breakout", openStrategy{run: openInterestBreakout, sealed: []string{"open_interest_observations"}, validate: func(p Params) error {
		p.between("price_lookback", 2, 200)
		p.between("oi_lookback", 1, 96)
		age := p.between("max_observation_age_ms", 1_000, 3_600_000)
		cadence := p.between("observation_cadence_ms", 1_000, 3_600_000)
		gap := p.between("max_gap_ms", 1_000, 86_400_000)
		p.within("oi_change_threshold", func(v float64) bool { return v >= 0 && v < 1 }, "in [0, 1)")
		p.within("min_coverage", func(v float64) bool { return v > 0 && v <= 1 }, "in (0, 1]")
		if gap < cadence || age > gap {
			return fmt.Errorf("max_gap_ms %d is below observation_cadence_ms %d or max_observation_age_ms %d", gap, cadence, age)
		}
		return nil
	}})
}

var openInterestCodes = map[string]float64{"entry_long": 1, "entry_short": -1, "no_breakout": 0, "oi_below_threshold": 2, "breakout_continuation": 3,
	"insufficient_history": 10, "inconsistent_hlc": 13, "timestamp_order": 14, "bar_spacing": 17, "bar_not_closed": 18, "observations_unavailable": 20,
	"unsupported_observations": 21, "observation_order": 22, "observation_duplicate": 23, "unaligned_endpoint": 24, "insufficient_observation_history": 25,
	"stale_endpoint": 26, "observation_gap": 27, "session_change": 28, "insufficient_coverage": 29, "max_gap_exceeded": 30, "nonpositive_open_interest": 31,
	"nonfinite_open_interest": 32}

type observationGap struct {
	start, end, detected int64
	open                 bool
	reason               string
}

type observationSeries struct {
	err, detail               string
	t, session                []int64
	v                         []float64
	gaps                      []observationGap
	source, timeBasis         string
	cadence, offset, interval int64
	cutoff                    *int64
}

// looseInt is int(float(v)) for a whole number, so it also reads a number that is given as text.
func looseInt(v any) (int64, bool) {
	if i, ok := strictInt(v); ok {
		return i, true
	}
	if _, isBool := v.(bool); isBool || v == nil {
		return 0, false
	}
	f, ok := pythonFloat(v)
	if !ok || f != math.Trunc(f) || math.Abs(f) >= 1<<63 {
		return 0, false
	}
	return int64(f), true
}

func parseObservations(input any, cadence int64) observationSeries {
	fail := func(reason, format string, args ...any) observationSeries {
		return observationSeries{err: reason, detail: fmt.Sprintf(format, args...)}
	}
	unsupported := func(format string, args ...any) observationSeries {
		return fail("unsupported_observations", format, args...)
	}
	if input == nil {
		return fail("observations_unavailable", "no open-interest observations were supplied")
	}
	obs, ok := input.(map[string]any)
	if !ok {
		return unsupported("observations must be an object")
	}
	if !truthy(obs["available"]) {
		return fail("observations_unavailable", "%s", orText(obs["reason"], "observations marked unavailable"))
	}
	s := observationSeries{source: orText(obs["source"], ""), timeBasis: orText(obs["time_basis"], "")}
	if obs["kind"] != any("open_interest") {
		return unsupported("kind %s is not 'open_interest'", repr(obs["kind"]))
	}
	if obs["units"] != any("base") {
		return unsupported("units %s are not one of ('base',)", repr(obs["units"]))
	}
	if s.timeBasis != "receipt" && s.timeBasis != "archive_timestamp" {
		return unsupported("time basis %s is not one of ('receipt', 'archive_timestamp')", repr(s.timeBasis))
	}
	if s.source == "" {
		return unsupported("observations carry no source identity")
	}
	if s.cadence, ok = looseInt(obs["cadence_ms"]); !ok || s.cadence != cadence {
		return unsupported("observation cadence %s differs from the specified %d", repr(obs["cadence_ms"]), cadence)
	}
	offset, okOffset := looseInt(obs["bar_endpoint_offset_ms"])
	interval, okInterval := looseInt(obs["bar_interval_ms"])
	if !okOffset || !okInterval || interval <= 0 || offset <= 0 {
		return unsupported("bar_interval_ms and bar_endpoint_offset_ms must be positive integers")
	}
	s.offset, s.interval = offset, interval
	if obs["cutoff_ms"] != nil {
		cutoff, ok := looseInt(obs["cutoff_ms"])
		if !ok {
			return unsupported("cutoff_ms %s is not an integer", repr(obs["cutoff_ms"]))
		}
		s.cutoff = &cutoff
	}
	samples, ok := obs["samples"].([]any)
	if !ok {
		return unsupported("samples must be a list")
	}
	seen := map[[2]int64]bool{}
	seq := make([]int64, len(samples))
	for i, item := range samples {
		sample, ok := item.(map[string]any)
		if !ok {
			return unsupported("sample %d is not an object", i)
		}
		at, okAt := looseInt(sample["recv_ms"])
		session, okSession := looseInt(sample["session"])
		number, okNumber := looseInt(sample["seq"])
		if !okAt || !okSession || !okNumber {
			return unsupported("sample %d lacks an integer recv_ms, session or seq", i)
		}
		v, ok := pythonFloat(sample["value"])
		if !ok {
			v = nan
		}
		s.t, s.v, s.session, seq[i] = append(s.t, at), append(s.v, v), append(s.session, session), number
	}
	for i := 1; i < len(s.t); i++ {
		if s.t[i] < s.t[i-1] {
			return fail("observation_order", "samples are not in non-decreasing time order")
		}
	}
	if len(s.t) > 1 {
		for i, session := range s.session {
			key := [2]int64{session, seq[i]}
			if seen[key] {
				return fail("observation_duplicate", "session %d sequence %d appears twice", session, seq[i])
			}
			seen[key] = true
		}
	}
	for i := 1; i < len(s.t); i++ {
		if s.session[i] == s.session[i-1] && seq[i] <= seq[i-1] {
			return fail("observation_order", "sequence numbers are not increasing within a session")
		}
	}
	gaps, _ := obs["gaps"].([]any)
	for i, item := range gaps {
		gap, ok := item.(map[string]any)
		if !ok {
			return unsupported("gap %d is not an object", i)
		}
		g := observationGap{open: gap["end_ms"] == nil, reason: orText(gap["reason"], "gap")}
		start, okStart := looseInt(gap["start_ms"])
		okEnd, okDetected := true, true
		if g.start, g.detected = start, start; !g.open {
			g.end, okEnd = looseInt(gap["end_ms"])
		}
		if gap["detected_ms"] != nil {
			g.detected, okDetected = looseInt(gap["detected_ms"])
		}
		if !okStart || !okEnd || !okDetected || (!g.open && g.end < g.start) || g.detected < g.start {
			return unsupported("gap %d is malformed", i)
		}
		s.gaps = append(s.gaps, g)
	}
	return s
}

func (s *observationSeries) windowSHA256(from, to int, gaps []observationGap) string {
	samples := make([]any, 0, to-from+1)
	for k := from; k <= to; k++ {
		samples = append(samples, []any{s.t[k], s.v[k], s.session[k]})
	}
	listed := make([]any, len(gaps))
	for i, g := range gaps {
		end := any(g.end)
		if g.open {
			end = nil
		}
		listed[i] = []any{g.start, end, g.detected, g.reason}
	}
	b := appendPythonJSON([]byte(`{"samples":`), samples)
	b = appendPythonJSON(append(b, `,"gaps":`...), listed)
	return textSHA256(append(b, '}'))
}

func openInterestBreakout(f *Frame, p Params) *Result {
	n := f.Len()
	r := newResult(n)
	lookback, oiLookback := p.integer("price_lookback"), p.integer("oi_lookback")
	threshold, minCoverage := p.num("oi_change_threshold"), p.num("min_coverage")
	maxAge, maxGap := float64(p.integer("max_observation_age_ms")), float64(p.integer("max_gap_ms"))
	s := parseObservations(p["open_interest_observations"], int64(p.integer("observation_cadence_ms")))
	e := newEvidence(n, "oib_", []string{"window_sha256"}, []string{"upper", "lower", "breakout_state", "endpoint_ms", "oi_current", "oi_prior", "oi_current_ms",
		"oi_prior_ms", "oi_change", "coverage", "max_gap_ms", "oi_current_age_ms", "oi_prior_age_ms"})
	num := e.numbers

	rows := reasonSeries(n, func(i int) string {
		switch {
		case badHLC(f, i):
			return "inconsistent_hlc"
		case i > 0 && f.TimeMS[i] <= f.TimeMS[i-1]:
			return "timestamp_order"
		case s.interval != 0 && i > 0 && (i < 2 || f.TimeMS[i-1] > f.TimeMS[i-2]) && f.TimeMS[i]-f.TimeMS[i-1] != s.interval:
			return "bar_spacing"
		}
		return ""
	})
	bad := countReasons(rows)
	stateOK, up, down := make([]bool, n), make([]bool, n), make([]bool, n)
	for i := range stateOK {
		if rows[i] != "" || !bad.clear(i-1, lookback) {
			continue
		}
		stateOK[i] = true
		hi, lo := highest(window(f.High, i-1, lookback)), lowest(window(f.Low, i-1, lookback))
		up[i], down[i] = f.Close[i] > hi, f.Close[i] < lo
		num["upper"][i], num["lower"][i] = hi, lo
		num["breakout_state"][i] = 0
		if up[i] {
			num["breakout_state"][i] = 1
		}
		if down[i] {
			num["breakout_state"][i] = -1
		}
	}
	var buckets []int64
	for _, t := range s.t {
		if b := -floorDiv(-t, s.cadence) * s.cadence; len(buckets) == 0 || buckets[len(buckets)-1] != b {
			buckets = append(buckets, b)
		}
	}
	upTo := func(sorted []int64, v int64) int {
		return sort.Search(len(sorted), func(k int) bool { return sorted[k] > v })
	}

	judge := func(i int, hash bool) string {
		end := f.TimeMS[i] + s.offset
		prior := end - int64(oiLookback)*s.interval
		if s.interval%s.cadence != 0 || floorMod(end, s.cadence) != 0 || floorMod(prior, s.cadence) != 0 {
			return "unaligned_endpoint"
		}
		c, q := upTo(s.t, end)-1, upTo(s.t, prior)-1
		if q < 0 {
			return "insufficient_observation_history"
		}
		num["oi_current_ms"][i], num["oi_prior_ms"][i] = float64(s.t[c]), float64(s.t[q])
		num["oi_current"][i], num["oi_prior"][i] = s.v[c], s.v[q]
		var gaps []observationGap
		for _, g := range s.gaps {
			if g.start < end && g.detected <= end && (g.open || g.end > s.t[q]) {
				gaps = append(gaps, g)
			}
		}
		if hash {
			e.text("window_sha256", i, s.windowSHA256(q, c, gaps))
		}
		if len(gaps) > 0 {
			return "observation_gap"
		}
		if float64(end-s.t[c]) > maxAge || float64(prior-s.t[q]) > maxAge {
			return "stale_endpoint"
		}
		longest := end - s.t[c]
		for k := q; k <= c; k++ {
			if s.session[k] != s.session[c] {
				return "session_change"
			}
			if k > q {
				longest = max(longest, s.t[k]-s.t[k-1])
			}
		}
		num["coverage"][i] = float64(upTo(buckets, end)-upTo(buckets, prior)) / float64((end-prior)/s.cadence)
		num["max_gap_ms"][i] = float64(longest)
		switch {
		case !(num["coverage"][i] >= minCoverage):
			return "insufficient_coverage"
		case float64(longest) > maxGap:
			return "max_gap_exceeded"
		case !finite(s.v[c], s.v[q]):
			return "nonfinite_open_interest"
		case s.v[c] <= 0 || s.v[q] <= 0:
			return "nonpositive_open_interest"
		}
		return ""
	}

	reasons := make([]string, n)
	valid, closed, oiValid, carried := make([]bool, n), make([]bool, n), make([]bool, n), make([]bool, n)
	need := max(lookback+2, oiLookback+1)
	for i := range reasons {
		end := f.TimeMS[i] + s.offset
		if s.err == "" {
			num["endpoint_ms"][i] = float64(end)
		}
		closed[i] = s.cutoff == nil || end <= *s.cutoff
		if !(stateOK[i] && after(stateOK, i) && bad.clear(i, oiLookback+1)) {
			if reasons[i] = rows[i]; reasons[i] == "" {
				if _, reasons[i] = lastReason(rows, i-need+1, i-1); reasons[i] == "" {
					reasons[i] = "insufficient_history"
				}
			}
			continue
		}
		if !closed[i] {
			reasons[i] = "bar_not_closed"
			continue
		}
		valid[i] = true
		newUp, newDown := up[i] && !up[i-1], down[i] && !down[i-1]
		hold := s.err
		if hold == "" {
			hold = judge(i, newUp || newDown)
			oiValid[i] = hold == ""
		}
		if oiValid[i] {
			num["oi_change"][i] = num["oi_current"][i]/num["oi_prior"][i] - 1
		}
		switch {
		case (newUp || newDown) && hold != "":
			reasons[i] = hold
		case (newUp || newDown) && !(num["oi_change"][i] > threshold):
			reasons[i] = "oi_below_threshold"
		case newUp:
			reasons[i], r.Signal[i] = "entry_long", 1
		case newDown:
			reasons[i], r.Signal[i] = "entry_short", -1
		case up[i] || down[i]:
			reasons[i] = "breakout_continuation"
		default:
			reasons[i] = "no_breakout"
		}
	}
	for i := range reasons {
		num["oi_current_age_ms"][i] = num["endpoint_ms"][i] - num["oi_current_ms"][i]
		num["oi_prior_age_ms"][i] = num["endpoint_ms"][i] - float64(int64(oiLookback)*s.interval) - num["oi_prior_ms"][i]
	}
	if last := n - 1; s.cutoff != nil && n >= 2 && !closed[last] && closed[last-1] && valid[last-1] {
		if age := float64(*s.cutoff) - num["endpoint_ms"][last-1]; age >= 0 && age <= maxAge {
			r.Signal[last], reasons[last], oiValid[last] = r.Signal[last-1], reasons[last-1], oiValid[last-1]
			e.copyRow(last, last-1)
			valid[last], carried[last] = true, true
		}
	}
	cutoff, source := nan, s.source
	if s.cutoff != nil {
		cutoff = float64(*s.cutoff)
	}
	if s.err != "" {
		source = strings.Join([]string{s.err, s.detail}, ": ")
	}
	r.constant("oib_cutoff_ms", cutoff)
	r.constant("oib_threshold", threshold)
	r.setText("oib_source", reasonSeries(n, func(int) string { return source }))
	r.setText("oib_time_basis", reasonSeries(n, func(int) string { return s.timeBasis }))
	r.set("oib_oi_valid", boolSeries(n, func(i int) bool { return oiValid[i] }))
	r.set("oib_valid", boolSeries(n, func(i int) bool { return valid[i] }))
	r.set("oib_carried", boolSeries(n, func(i int) bool { return carried[i] }))
	return r.sealed(e, reasons, openInterestCodes)
}
