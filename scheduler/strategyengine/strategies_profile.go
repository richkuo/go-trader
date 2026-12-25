package strategyengine

import (
	"fmt"
	"math"
	"math/big"
	"slices"
	"strconv"
	"strings"
)

const (
	profileSchema     = "go_trader_volume_profile/v1"
	profileProxy      = "candle_typical_price_proxy/1665"
	profileMaxEntries = 16_384
	profileMaxPrice   = 24
	profileMaxBytes   = 1 << 20
	profileMaxReason  = 240
)

// The order decides which mismatch the status text names.
var profileContract = []struct {
	key  string
	want any
}{{"schema", profileSchema}, {"units", "base"}, {"identity", "venue+namespace+coin+time+tid"}, {"time_basis", "event_time_receipt_cutoff"},
	{"session_ms", dayMS}, {"reorder_grace_ms", flowGraceMS}, {"decimal_scale", flowScale}, {"max_entries", profileMaxEntries},
	{"max_price_chars", profileMaxPrice}, {"max_pair_bytes", profileMaxBytes}}

var (
	profileArtifactKeys = []string{"available_ms", "complete_minutes", "first_event_ms", "last_event_ms", "prices", "session_end_ms", "session_start_ms", "sha256",
		"trades", "trades_hash", "volume"}
	profileSessionKeys = []string{"artifact", "invalid_ms", "reason", "reason_code", "session_start_ms", "status"}
)

func init() {
	registerOpen("volume_profile_reclaim", openStrategy{run: volumeProfileReclaim, sealed: []string{"volume_profile_observations"}, validate: func(p Params) error {
		p.between("profile_bins", 2, 512)
		p.within("value_area_fraction", func(v float64) bool { return v > 0 && v < 1 }, "in (0, 1)")
		p.boolean("session_bounds")
		p.oneOf("expected_interval_ms", 300_000, 900_000, 1_800_000, 3_600_000)
		return nil
	}})
}

type profilePrice struct {
	text  string
	units *big.Int
}

type profileArtifact struct {
	sha, tradesHash string
	available       int64
	prices          []profilePrice
}

type profileSession struct {
	status, code, reason string
	invalid              int64
	invalidated          bool
	artifact             *profileArtifact
}

func (s *profileSession) usable(at int64) bool {
	return s != nil && s.artifact != nil && s.artifact.available <= at && (!s.invalidated || s.invalid > at)
}

type profileInput struct {
	err, detail string
	source      string
	cutoff      *int64
	barInterval int64
	hasInterval bool
	sessions    map[int64]*profileSession
}

func pythonRepr(items []string) string {
	list := make([]any, len(items))
	for i, item := range items {
		list[i] = item
	}
	return repr(list)
}

func hasExactKeys(m map[string]any, sorted []string) bool {
	return len(m) == len(sorted) && slices.Equal(sortedNames(m), sorted)
}

func sealedSessions(cutoff int64) []any {
	current := floorDiv(cutoff-1, dayMS) * dayMS
	if cutoff-current < hourMS {
		return []any{current - 2*dayMS, current - dayMS}
	}
	return []any{current - dayMS}
}

func parseProfile(input any) profileInput {
	fail := func(reason, format string, args ...any) profileInput {
		return profileInput{err: reason, detail: fmt.Sprintf(format, args...)}
	}
	unsupported := func(format string, args ...any) profileInput { return fail("unsupported_profile", format, args...) }
	malformed := func(format string, args ...any) profileInput { return fail("profile_malformed", format, args...) }
	obs, ok := input.(map[string]any)
	switch {
	case !ok:
		return unsupported("the volume profile input must be an object")
	case !truthy(obs["available"]):
		return fail("profile_input_missing", "%s", orText(obs["reason"], "the volume profile input is marked unavailable"))
	case !sameJSON(obs["kind"], "volume_profile"):
		return unsupported("kind %s is not 'volume_profile'", repr(obs["kind"]))
	}
	for _, term := range profileContract {
		if !sameJSON(obs[term.key], term.want) {
			return unsupported("%s %s is not the frozen contract value %s", term.key, repr(obs[term.key]), repr(term.want))
		}
	}
	if !sameJSON(obs["interval_ms"], flowMinuteMS) {
		return unsupported("interval_ms %s is not %d", repr(obs["interval_ms"]), flowMinuteMS)
	}
	coin, _ := obs["coin"].(string)
	if coin == "" {
		return unsupported("the volume profile input names no coin")
	}
	out := profileInput{sessions: map[int64]*profileSession{}}
	if out.source, _ = obs["source"].(string); out.source != "hyperliquid_ws_trades" && out.source != profileProxy {
		return unsupported("source %s is not one of ('hyperliquid_ws_trades', '%s')", repr(obs["source"]), profileProxy)
	}
	if obs["cutoff_ms"] != nil {
		cutoff, ok := boundedInt(obs["cutoff_ms"], 1, math.MaxInt64)
		if !ok {
			return unsupported("cutoff_ms %s is not a positive integer", repr(obs["cutoff_ms"]))
		}
		out.cutoff = &cutoff
	}
	out.barInterval, out.hasInterval = strictInt(obs["bar_interval_ms"])
	sessions, ok := obs["sessions"].([]any)
	if !ok {
		return unsupported("sessions must be a list")
	}
	if out.cutoff != nil {
		starts, same := make([]any, len(sessions)), true
		want := sealedSessions(*out.cutoff)
		for i, item := range sessions {
			session, _ := item.(map[string]any)
			starts[i] = session["session_start_ms"]
			same = same && i < len(want) && sameJSON(starts[i], want[i])
		}
		if !same || len(starts) != len(want) {
			return malformed("sessions %s are not the sessions %s sealed at the cutoff %d", repr(starts), repr(want), *out.cutoff)
		}
	}
	for i, item := range sessions {
		raw, ok := item.(map[string]any)
		if !ok || !hasExactKeys(raw, profileSessionKeys) {
			return malformed("session %d keys must be exactly %s", i, pythonRepr(profileSessionKeys))
		}
		start, ok := strictInt(raw["session_start_ms"])
		if !ok || floorMod(start, dayMS) != 0 {
			return malformed("session %d start %s is not a UTC session boundary", i, repr(raw["session_start_ms"]))
		}
		if out.sessions[start] != nil {
			return malformed("session %d appears twice", start)
		}
		s := &profileSession{invalidated: raw["invalid_ms"] != nil}
		var okText [3]bool
		s.status, okText[0] = raw["status"].(string)
		s.code, okText[1] = raw["reason_code"].(string)
		s.reason, okText[2] = raw["reason"].(string)
		if okText != [3]bool{true, true, true} || !slices.Contains([]string{"available", "invalidated", "pending", "unavailable"}, s.status) ||
			len([]rune(s.reason)) > profileMaxReason {
			return malformed("session %d status %s or its reason is malformed", start, repr(raw["status"]))
		}
		if s.invalidated {
			if s.invalid, ok = boundedInt(raw["invalid_ms"], 1, math.MaxInt64); !ok {
				return malformed("session %d invalid_ms %s is not a positive integer", start, repr(raw["invalid_ms"]))
			}
		}
		if s.status == "available" || s.status == "invalidated" {
			if raw["artifact"] == nil {
				return malformed("session %d is %s without an artifact", start, s.status)
			}
			if available := s.status == "available"; available == s.invalidated || (available && s.code != "") {
				return malformed("session %d status %s disagrees with its invalidation", start, s.status)
			}
			var defect string
			if s.artifact, defect = parseProfileArtifact(coin, raw["artifact"], start, out.cutoff); defect != "" {
				return malformed("session %d: %s", start, defect)
			}
			if s.invalidated && (s.invalid < s.artifact.available || (out.cutoff != nil && s.invalid > *out.cutoff)) {
				return malformed("session %d invalidation %d is outside its availability", start, s.invalid)
			}
		} else if raw["artifact"] != nil || s.invalidated || s.code == "" {
			return malformed("session %d is %s but carries an artifact or no reason", start, s.status)
		}
		out.sessions[start] = s
	}
	return out
}

func profileUnits(text string) (*big.Int, string) {
	s, fraction, ok := canonicalDecimal(text)
	if !ok {
		return nil, repr(text) + " is not a canonical nonnegative decimal"
	}
	whole, _, _ := strings.Cut(s, ".")
	if fraction > flowScale || len(whole) > 12 {
		return nil, fmt.Sprintf("%s does not fit the %d-decimal accumulator", repr(text), flowScale)
	}
	units := decimalUnits(s, flowScale)
	if !units.IsInt64() {
		return nil, repr(text) + " overflows the volume accumulator"
	}
	return units, ""
}

func formatUnits(units *big.Int) string {
	text := fmt.Sprintf("%0*s", flowScale+1, units.String())
	return strings.TrimRight(strings.TrimRight(text[:len(text)-flowScale]+"."+text[len(text)-flowScale:], "0"), ".")
}

func lessDecimal(a, b string) bool {
	wholeA, fracA, _ := strings.Cut(a, ".")
	wholeB, fracB, _ := strings.Cut(b, ".")
	if len(wholeA) != len(wholeB) {
		return len(wholeA) < len(wholeB)
	}
	if wholeA != wholeB {
		return wholeA < wholeB
	}
	return fracA < fracB
}

func parseProfileArtifact(coin string, input any, start int64, cutoff *int64) (*profileArtifact, string) {
	raw, ok := input.(map[string]any)
	if !ok || !hasExactKeys(raw, profileArtifactKeys) {
		return nil, "artifact keys must be exactly " + pythonRepr(profileArtifactKeys)
	}
	ints := map[string]int64{}
	for _, key := range []string{"session_start_ms", "session_end_ms", "trades", "first_event_ms", "last_event_ms", "complete_minutes", "available_ms"} {
		if ints[key], ok = strictInt(raw[key]); !ok {
			return nil, fmt.Sprintf("artifact %s %s is not an integer", key, repr(raw[key]))
		}
	}
	end := ints["session_end_ms"]
	if ints["session_start_ms"] != start || end != start+dayMS {
		return nil, fmt.Sprintf("artifact session [%d, %d) is not session %d", ints["session_start_ms"], end, start)
	}
	if ints["complete_minutes"] != 1440 {
		return nil, fmt.Sprintf("artifact holds %d complete minutes, want 1440", ints["complete_minutes"])
	}
	a := &profileArtifact{available: ints["available_ms"]}
	if a.available < end+flowGraceMS || (cutoff != nil && a.available > *cutoff) {
		limit := "None"
		if cutoff != nil {
			limit = strconv.FormatInt(*cutoff, 10)
		}
		return nil, fmt.Sprintf("artifact became available at %d, before %d or after the cutoff %s", a.available, end+flowGraceMS, limit)
	}
	if first, last := ints["first_event_ms"], ints["last_event_ms"]; !(start <= first && first <= last && last < end) {
		return nil, "artifact event bounds are outside its session"
	}
	if !isHex64(raw["trades_hash"]) {
		return nil, "artifact trades_hash is malformed"
	}
	if !isHex64(raw["sha256"]) {
		return nil, "artifact sha256 is malformed"
	}
	a.tradesHash, a.sha = raw["trades_hash"].(string), raw["sha256"].(string)
	prices, ok := raw["prices"].([]any)
	if !ok || len(prices) < 2 || len(prices) > profileMaxEntries {
		return nil, fmt.Sprintf("artifact must hold 2 to %d prices", profileMaxEntries)
	}
	if ints["trades"] < int64(len(prices)) {
		return nil, fmt.Sprintf("artifact counts %d trades for %d distinct prices", ints["trades"], len(prices))
	}
	volumeText, ok := raw["volume"].(string)
	if !ok {
		return nil, repr(raw["volume"]) + " is not a canonical nonnegative decimal"
	}
	volume, defect := profileUnits(volumeText)
	if defect != "" {
		return nil, defect
	}
	if volume.Sign() <= 0 {
		return nil, "artifact volume is not positive"
	}
	text := make([]byte, 0, 64+32*len(prices))
	text = fmt.Appendf(text, "%s\ncoin=%s\nsession_start_ms=%d\nsession_end_ms=%d\ntrades=%d\nvolume=%s\ntrades_hash=%s\nfirst_event_ms=%d\nlast_event_ms=%d\n",
		profileSchema, coin, start, end, ints["trades"], volumeText, a.tradesHash, ints["first_event_ms"], ints["last_event_ms"])
	total, size := new(big.Int), 0
	for i, item := range prices {
		pair, _ := item.([]any)
		if len(pair) != 2 {
			return nil, fmt.Sprintf("artifact price %d is not a [price, size] string pair", i)
		}
		px, okPrice := pair[0].(string)
		sz, okSize := pair[1].(string)
		if !okPrice || !okSize {
			return nil, fmt.Sprintf("artifact price %d is not a [price, size] string pair", i)
		}
		if _, _, ok := canonicalDecimal(px); !ok || px == "0" || len(px) > profileMaxPrice {
			return nil, fmt.Sprintf("artifact price %d %s is not a positive canonical decimal of at most %d characters", i, repr(px), profileMaxPrice)
		}
		if i > 0 && !lessDecimal(a.prices[i-1].text, px) {
			return nil, fmt.Sprintf("artifact prices are not strictly increasing at %d", i)
		}
		units, defect := profileUnits(sz)
		if defect != "" {
			return nil, defect
		}
		if units.Sign() <= 0 {
			return nil, fmt.Sprintf("artifact size %d is not positive", i)
		}
		if total.Add(total, units); !total.IsInt64() {
			return nil, "artifact sizes overflow"
		}
		size += len(px) + len(sz) + 8
		a.prices = append(a.prices, profilePrice{px, units})
		text = append(append(append(append(text, px...), ' '), sz...), '\n')
	}
	if total.Cmp(volume) != 0 {
		return nil, fmt.Sprintf("artifact sizes sum to %s, volume is %s", formatUnits(total), volumeText)
	}
	if size > profileMaxBytes {
		return nil, fmt.Sprintf("artifact pairs serialize to %d bytes, over the %d-byte cap", size, profileMaxBytes)
	}
	if want := textSHA256(text); want != a.sha {
		return nil, fmt.Sprintf("artifact sha256 %s does not match its content (%s)", a.sha, want)
	}
	return a, ""
}

type valueArea struct {
	defect                                      string
	low, high, width, pocLow, pocHigh, val, vah *big.Rat
	volume                                      []any
	total, included, pocVolume                  *big.Int
}

func fractionText(r *big.Rat) string {
	if r.IsInt() {
		return r.Num().String()
	}
	return r.String()
}

func newValueArea(a *profileArtifact, bins int, fraction *big.Rat, wholeSession bool) *valueArea {
	digits := 0
	for _, entry := range a.prices {
		_, frac, _ := strings.Cut(entry.text, ".")
		digits = max(digits, len(frac))
	}
	prices := make([]*big.Int, len(a.prices))
	for i, entry := range a.prices {
		prices[i] = decimalUnits(entry.text, digits)
	}
	lo, hi := prices[0], prices[len(prices)-1]
	span := new(big.Int).Sub(hi, lo)
	if span.Sign() <= 0 {
		return &valueArea{defect: "the profile has a zero price range"}
	}
	volume := make([]*big.Int, bins)
	for i := range volume {
		volume[i] = new(big.Int)
	}
	total, count, at := new(big.Int), big.NewInt(int64(bins)), new(big.Int)
	for i, price := range prices {
		k := bins - 1
		if price.Cmp(hi) != 0 {
			k = int(at.Quo(at.Mul(at.Sub(price, lo), count), span).Int64())
		}
		volume[k].Add(volume[k], a.prices[i].units)
		total.Add(total, a.prices[i].units)
	}
	poc := 0
	for i := range volume {
		if volume[i].Cmp(volume[poc]) > 0 {
			poc = i
		}
	}
	low, high, included := poc, poc, new(big.Int).Set(volume[poc])
	target := new(big.Int).Mul(fraction.Num(), total)
	for new(big.Int).Mul(included, fraction.Denom()).Cmp(target) < 0 {
		if high == bins-1 || (low > 0 && volume[low-1].Cmp(volume[high+1]) >= 0) {
			low--
			included.Add(included, volume[low])
		} else {
			high++
			included.Add(included, volume[high])
		}
	}
	denominator := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(digits)), nil)
	v := &valueArea{total: total, included: included, pocVolume: volume[poc], low: new(big.Rat).SetFrac(lo, denominator), high: new(big.Rat).SetFrac(hi, denominator),
		width: new(big.Rat).SetFrac(span, new(big.Int).Mul(denominator, count))}
	edge := func(k int) *big.Rat {
		step := new(big.Rat).Mul(v.width, big.NewRat(int64(k), 1))
		return step.Add(step, v.low)
	}
	v.pocLow, v.pocHigh, v.val, v.vah = edge(poc), edge(poc+1), edge(low), edge(high+1)
	if wholeSession {
		v.val, v.vah = v.low, v.high
	}
	v.volume = make([]any, bins)
	for i := range volume {
		v.volume[i] = volume[i]
	}
	return v
}

var profileCodes = map[string]float64{"entry_long": 1, "entry_short": -1, "inside_value_area": 0, "outside_value_area": 2, "boundary_touch": 3,
	"opposite_boundary_overshoot": 4, "session_start": 5, "bar_gap": 6, "bar_not_closed": 7, "decision_bar_stale": 8, "decision_time_missing": 9,
	"inconsistent_ohlc": 11, "timestamp_order": 12, "cadence_mismatch": 14, "profile_input_missing": 20, "unsupported_profile": 21, "profile_malformed": 22,
	"profile_unavailable": 23, "profile_pending": 24, "profile_invalidated": 25, "profile_changed": 26}

// carryDecision gives a forming last bar the decision of the bar that just closed, and holds a last bar that is too old.
func carryDecision(r *Result, f *Frame, e evidence, rows, reasons []string, cutoff *int64, interval int64) []float64 {
	carried, last := make([]float64, f.Len()), f.Len()-1
	if cutoff == nil || rows[last] != "" {
		return carried
	}
	deadlines := e.numbers["deadline_ms"]
	switch {
	case reasons[last] != "bar_not_closed":
		if float64(*cutoff)-deadlines[last] >= float64(interval) {
			r.Signal[last], reasons[last] = 0, "decision_bar_stale"
		}
	case last > 0 && rows[last-1] == "":
		if age := float64(*cutoff) - deadlines[last-1]; age >= 0 && age < float64(interval) {
			r.Signal[last], reasons[last], carried[last] = r.Signal[last-1], reasons[last-1], 1
			e.copyRow(last, last-1)
		}
	}
	return carried
}

func volumeProfileReclaim(f *Frame, p Params) *Result {
	n := f.Len()
	r := newResult(n)
	if p["volume_profile_observations"] == nil {
		panic(errInputMissing)
	}
	interval, bins := int64(p.integer("expected_interval_ms")), p.integer("profile_bins")
	e := newEvidence(n, "vpr_", []string{"side", "profile_source", "profile_sha256", "trades_hash", "profile_status", "val", "vah", "poc_low", "poc_high", "bin_width",
		"profile_low", "profile_high", "bins_json", "params"}, []string{"session_ms", "profile_session_ms", "available_ms", "invalid_ms", "bins", "total_volume",
		"va_volume", "poc_volume", "prev_open_ms", "prev_close", "close", "prev_deadline_ms", "deadline_ms", "val_f", "vah_f"})
	hold := func(reason string) *Result {
		r.constant("vpr_carried", 0)
		return r.sealedHold(e, reason, profileCodes)
	}
	if f.cadenceMismatch(interval) {
		return hold("cadence_mismatch")
	}
	profile := parseProfile(p["volume_profile_observations"])
	if profile.err == "" && profile.hasInterval && profile.barInterval != interval {
		profile.err, profile.detail = "unsupported_profile", fmt.Sprintf("bar_interval_ms %d differs from expected_interval_ms %d", profile.barInterval, interval)
	}
	opens := f.gridOpens(interval)
	rows := sealedRowReasons(f, opens, interval, false)
	cutoff := profile.cutoff
	if f.Decision != nil {
		if f.Decision.CutoffMS > 0 {
			cutoff = &f.Decision.CutoffMS
		}
		if cutoff == nil {
			if profile.err != "" {
				return hold(profile.err)
			}
			return hold("decision_time_missing")
		}
	}
	params := string(appendPythonJSON(nil, map[string]any{"profile_bins": bins, "value_area_fraction": p.num("value_area_fraction"),
		"session_bounds": p.flag("session_bounds"), "expected_interval_ms": interval}))
	areas := map[string]*valueArea{}
	decide := func(i int) (float64, string) {
		t := opens[i]
		deadline, session := t+interval, t-floorMod(t, dayMS)
		e.put(i, evidenceRow{texts: map[string]string{"params": params}, numbers: map[string]float64{"deadline_ms": float64(deadline),
			"session_ms": float64(session), "close": f.Close[i]}})
		if cutoff != nil && deadline > *cutoff {
			return 0, "bar_not_closed"
		}
		if profile.err != "" {
			e.text("profile_status", i, profile.detail)
			return 0, profile.err
		}
		prior := session - dayMS
		e.num("profile_session_ms", i, float64(prior))
		s := profile.sessions[prior]
		if !s.usable(deadline) {
			if s == nil {
				e.text("profile_status", i, fmt.Sprintf("no record for session %d", prior))
				return 0, "profile_unavailable"
			}
			e.text("profile_status", i, s.code+": "+s.reason)
			switch {
			case s.artifact != nil && s.invalidated && s.invalid <= deadline:
				e.num("invalid_ms", i, float64(s.invalid))
				return 0, "profile_invalidated"
			case s.artifact != nil || s.status == "pending":
				if s.code == "" {
					e.text("profile_status", i, "not available by this deadline")
				}
				return 0, "profile_pending"
			}
			return 0, "profile_unavailable"
		}
		a := s.artifact
		e.put(i, evidenceRow{texts: map[string]string{"profile_source": profile.source, "profile_sha256": a.sha, "trades_hash": a.tradesHash},
			numbers: map[string]float64{"available_ms": float64(a.available)}})
		if s.invalidated {
			e.num("invalid_ms", i, float64(s.invalid))
		}
		v := areas[a.sha]
		if v == nil {
			v = newValueArea(a, bins, floatRat(p.num("value_area_fraction")), p.flag("session_bounds"))
			areas[a.sha] = v
		}
		if v.defect != "" {
			e.text("profile_status", i, v.defect)
			return 0, "profile_malformed"
		}
		e.put(i, evidenceRow{texts: map[string]string{"val": fractionText(v.val), "vah": fractionText(v.vah), "poc_low": fractionText(v.pocLow),
			"poc_high": fractionText(v.pocHigh), "bin_width": fractionText(v.width), "profile_low": fractionText(v.low), "profile_high": fractionText(v.high)},
			numbers: map[string]float64{"val_f": ratFloat(v.val), "vah_f": ratFloat(v.vah), "bins": float64(bins), "total_volume": unitsFloat(v.total),
				"va_volume": unitsFloat(v.included), "poc_volume": unitsFloat(v.pocVolume)}})
		if t == session {
			return 0, "session_start"
		}
		if i == 0 || rows[i-1] != "" || opens[i-1] != t-interval {
			return 0, "bar_gap"
		}
		e.put(i, evidenceRow{numbers: map[string]float64{"prev_open_ms": float64(t - interval), "prev_deadline_ms": float64(t), "prev_close": f.Close[i-1]}})
		if !s.usable(t) {
			return 0, "profile_changed"
		}
		before, now := new(big.Rat).SetFloat64(f.Close[i-1]), new(big.Rat).SetFloat64(f.Close[i])
		low, high := now.Cmp(v.val), now.Cmp(v.vah)
		inside, touch := low > 0 && high < 0, low == 0 || high == 0
		switch below, above := before.Cmp(v.val) < 0, before.Cmp(v.vah) > 0; {
		case below && inside:
			return 1, "entry_long"
		case above && inside:
			return -1, "entry_short"
		case below && high >= 0, above && low <= 0:
			return 0, "opposite_boundary_overshoot"
		case inside:
			return 0, "inside_value_area"
		case touch:
			return 0, "boundary_touch"
		}
		return 0, "outside_value_area"
	}
	reasons := slices.Clone(rows)
	for i := range reasons {
		if rows[i] != "" {
			continue
		}
		if r.Signal[i], reasons[i] = decide(i); r.Signal[i] != 0 {
			side := "long"
			if r.Signal[i] < 0 {
				side = "short"
			}
			e.text("side", i, side)
			e.text("bins_json", i, string(appendPythonJSON(nil, areas[e.texts["profile_sha256"][i]].volume)))
		}
	}
	r.set("vpr_carried", carryDecision(r, f, e, rows, reasons, cutoff, interval))
	return r.sealed(e, reasons, profileCodes)
}
