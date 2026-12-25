package strategyengine

import (
	"fmt"
	"math"
	"math/big"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	fomcEvent        = "us_fomc_rate_statement"
	fomcControlEvent = "research_control_us_fomc_rate_statement"
	quoteScale       = 12
	macroSupportRows = 200
)

var (
	macroEventTypes  = map[string][]string{"official": {fomcEvent}, "research_control": {fomcControlEvent}, "fixture": {fomcEvent, fomcControlEvent}}
	macroEventIDRE   = regexp.MustCompile(`^[A-Za-z0-9_./:-]{1,128}$`)
	macroHashFields  = []string{"event_id", "event_type", "revision", "status", "scheduled_local", "source_timezone", "scheduled_utc_ms", "known_ms", "publication_evidence", "source_id"}
	quoteHashFields  = []string{"event_ms", "recv_ms", "bid", "ask", "source_id"}
	macroRecordKeys  = sortedCopy(append(slices.Clone(macroHashFields), "record_sha256"))
	quoteRecordKeys  = sortedCopy(append(slices.Clone(quoteHashFields), "record_sha256"))
	macroPayloadKeys = sortedCopy([]string{"kind", "available", "reason", "calendar_sha256", "schema", "artifact_kind", "event_types", "coverage", "cutoff_ms", "records"})
	quotePayloadKeys = sortedCopy([]string{"kind", "available", "reason", "quote_sha256", "schema", "artifact_kind", "venue", "namespace", "coin", "cutoff_ms", "window_ms", "records"})
	coverageKeys     = []string{"end_ms", "event_type", "start_ms"}
)

func sortedCopy(items []string) []string {
	out := slices.Clone(items)
	slices.Sort(out)
	return out
}

func macroRows(p Params) int {
	return p.between("cooldown_bars", 0, 96) + p.between("post_window_bars", 1, 48) + p.between("range_bars", 1, 48) + 1
}

func init() {
	registerOpen("macro_event_breakout", openStrategy{run: macroEventBreakout, sealed: []string{"event_records", "spread_records"}, validate: func(p Params) error {
		rows := macroRows(p)
		interval := p.oneOf("expected_interval_ms", 900_000, 3_600_000)
		age, confirm := p.between("max_quote_age_ms", 1_000, 3_600_000), p.between("confirm_bars", 1, 6)
		p.between("holding_bars", 1, 240)
		if event := p.text("event_type"); event != fomcEvent && event != fomcControlEvent {
			p.refuse("event_type", "a known event type")
		}
		p.within("max_spread_frac", func(v float64) bool { return v > 0 && v <= 0.01 }, "in (0, 0.01]")
		p.boolean("spread_gate")
		switch {
		case confirm > p.integer("post_window_bars"):
			return fmt.Errorf("confirm_bars %d is above post_window_bars %d", confirm, p.integer("post_window_bars"))
		case age > interval:
			return fmt.Errorf("max_quote_age_ms %d is longer than one %d ms bar", age, interval)
		case rows > macroSupportRows:
			return fmt.Errorf("the event needs %d rows, over the %d-row check window", rows, macroSupportRows)
		}
		for _, name := range []string{"calendar", "quote"} {
			path, digest := p.text(name+"_path"), p.text(name+"_sha256")
			if digest != "" && !isHex64(digest) {
				p.refuse(name+"_sha256", "a lowercase 64-hex sha256")
			}
			if (path == "") != (digest == "") {
				return fmt.Errorf("%s_path and %s_sha256 must both be set or both be empty", name, name)
			}
		}
		return nil
	}})
}

type macroRecord struct {
	id, kind, status, sha string
	revision, at, known   int64
}

type macroCalendar struct {
	err      string
	sha      string
	cutoff   *int64
	coverage map[string][][2]int64
	events   map[string][]macroRecord
}

func recordSHA256(record map[string]any, fields []string) string {
	values := make([]any, len(fields))
	for i, field := range fields {
		values[i] = record[field]
	}
	return jsonSHA256(values)
}

func plainText(v any, limit int) bool {
	s, ok := v.(string)
	return ok && s != "" && len(s) <= limit && !strings.ContainsFunc(s, func(r rune) bool { return r < 0x20 || r > 0x7e })
}

// localToUTC converts a wall-clock time. It refuses a time that a clock change skips or repeats.
func localToUTC(v, zone any) (int64, bool) {
	text, okText := v.(string)
	name, okName := zone.(string)
	if !okText || !okName || name == "" || name == "Local" {
		return 0, false
	}
	const layout = "2006-01-02T15:04:05"
	wall, err := time.Parse(layout, text)
	if err != nil || len(text) != len(layout) {
		return 0, false
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return 0, false
	}
	var found []int64
	for _, near := range []time.Duration{-24 * time.Hour, 24 * time.Hour} {
		_, offset := wall.Add(near).In(loc).Zone()
		at := wall.Add(-time.Duration(offset) * time.Second)
		if at.In(loc).Format(layout) == text && !slices.Contains(found, at.UnixMilli()) {
			found = append(found, at.UnixMilli())
		}
	}
	if len(found) != 1 {
		return 0, false
	}
	return found[0], true
}

func parseMacroRecord(v any, types []any) (r macroRecord, ok bool) {
	raw, _ := v.(map[string]any)
	if !hasExactKeys(raw, macroRecordKeys) {
		return r, false
	}
	r.id, _ = raw["event_id"].(string)
	r.kind, _ = raw["event_type"].(string)
	r.status, _ = raw["status"].(string)
	r.sha, _ = raw["record_sha256"].(string)
	var okRevision, okKnown bool
	r.revision, okRevision = boundedInt(raw["revision"], 1, math.MaxInt64)
	r.known, okKnown = boundedInt(raw["known_ms"], 1, math.MaxInt64)
	at, okAt := localToUTC(raw["scheduled_local"], raw["source_timezone"])
	declared, okDeclared := wholeInt(raw["scheduled_utc_ms"])
	r.at = at
	return r, macroEventIDRE.MatchString(r.id) && slices.Contains(types, any(r.kind)) && okRevision && okKnown && okAt && okDeclared && declared == at &&
		slices.Contains([]string{"scheduled", "postponed", "cancelled"}, r.status) && plainText(raw["publication_evidence"], 512) && isHex64(r.sha) &&
		recordSHA256(raw, macroHashFields) == r.sha
}

func (r macroRecord) before(o macroRecord) bool {
	switch {
	case r.id != o.id:
		return r.id < o.id
	case r.revision != o.revision:
		return r.revision < o.revision
	case r.known != o.known:
		return r.known < o.known
	}
	return r.sha < o.sha
}

func parseMacroCalendar(input any) macroCalendar {
	malformed := macroCalendar{err: "calendar_malformed"}
	if input == nil {
		return macroCalendar{err: "calendar_unavailable"}
	}
	obs, ok := input.(map[string]any)
	if !ok || !sameJSON(obs["kind"], "macro_calendar") {
		return malformed
	}
	if !truthy(obs["available"]) {
		return macroCalendar{err: "calendar_unavailable"}
	}
	kind, _ := obs["artifact_kind"].(string)
	allowed, okKind := macroEventTypes[kind]
	types, okTypes := obs["event_types"].([]any)
	coverage, okCoverage := obs["coverage"].([]any)
	records, okRecords := obs["records"].([]any)
	if !hasExactKeys(obs, macroPayloadKeys) || !sameJSON(obs["schema"], "macro_event_calendar/v1") || !okKind || !okTypes || !okCoverage || !okRecords ||
		!isHex64(obs["calendar_sha256"]) {
		return malformed
	}
	c := macroCalendar{sha: obs["calendar_sha256"].(string), coverage: map[string][][2]int64{}, events: map[string][]macroRecord{}}
	if obs["cutoff_ms"] != nil {
		cutoff, ok := boundedInt(obs["cutoff_ms"], 1, math.MaxInt64)
		if !ok {
			return malformed
		}
		c.cutoff = &cutoff
	}
	for _, t := range types {
		if name, ok := t.(string); !ok || !slices.Contains(allowed, name) {
			return malformed
		}
	}
	for _, item := range coverage {
		span, _ := item.(map[string]any)
		from, okFrom := strictInt(span["start_ms"])
		to, okTo := strictInt(span["end_ms"])
		name, _ := span["event_type"].(string)
		if !hasExactKeys(span, coverageKeys) || !slices.Contains(types, any(name)) || !okFrom || !okTo || to <= from {
			return malformed
		}
		c.coverage[name] = append(c.coverage[name], [2]int64{from, to})
	}
	var last macroRecord
	for i, item := range records {
		r, ok := parseMacroRecord(item, types)
		if !ok || (c.cutoff != nil && r.known > *c.cutoff) || (i > 0 && (!last.before(r) || r.sha == last.sha)) {
			return malformed
		}
		if group := c.events[r.id]; len(group) > 0 && group[0].kind != r.kind {
			return malformed
		}
		c.events[r.id], last = append(c.events[r.id], r), r
	}
	return c
}

func (c *macroCalendar) covered(kind string, from, to int64) bool {
	return slices.ContainsFunc(c.coverage[kind], func(span [2]int64) bool { return span[0] <= from && to <= span[1] })
}

// selected gives the newest revision that was known at a time. Two records of that revision are a conflict.
func (c *macroCalendar) selected(id string, at int64) (record *macroRecord, conflict bool) {
	records := c.events[id]
	for i := range records {
		r := &records[i]
		switch {
		case r.known > at:
		case record == nil || r.revision > record.revision:
			record, conflict = r, false
		case r.revision == record.revision:
			conflict = true
		}
	}
	return record, conflict
}

type macroQuote struct {
	event, recv   int64
	bid, ask, sha string
}

func (q *macroQuote) spread() float64 {
	bid, ask := decimalUnits(q.bid, quoteScale), decimalUnits(q.ask, quoteScale)
	float := func(v *big.Int) float64 {
		f, _ := new(big.Float).SetInt(v).Float64()
		return f
	}
	return float(new(big.Int).Sub(ask, bid)) / (float(new(big.Int).Add(ask, bid)) / 2)
}

type macroQuotes struct {
	err     string
	sha     string
	cutoff  *int64
	records []macroQuote
}

func parseMacroQuote(v any) (q macroQuote, ok bool) {
	raw, _ := v.(map[string]any)
	if !hasExactKeys(raw, quoteRecordKeys) {
		return q, false
	}
	var okEvent, okRecv, okBid, okAsk bool
	var fractions [2]int
	q.event, okEvent = boundedInt(raw["event_ms"], 1, math.MaxInt64)
	q.recv, okRecv = boundedInt(raw["recv_ms"], 1, math.MaxInt64)
	q.bid, fractions[0], okBid = canonicalDecimal(raw["bid"])
	q.ask, fractions[1], okAsk = canonicalDecimal(raw["ask"])
	if !okEvent || !okRecv || q.recv < q.event || !okBid || !okAsk || !isHex64(raw["record_sha256"]) {
		return q, false
	}
	for i, text := range []string{q.bid, q.ask} {
		if whole, _, _ := strings.Cut(text, "."); fractions[i] > quoteScale || len(whole) > 15 {
			return q, false
		}
	}
	q.sha = raw["record_sha256"].(string)
	bid := decimalUnits(q.bid, quoteScale)
	return q, bid.Sign() > 0 && decimalUnits(q.ask, quoteScale).Cmp(bid) >= 0 && recordSHA256(raw, quoteHashFields) == q.sha
}

func parseMacroQuotes(input any) macroQuotes {
	malformed := macroQuotes{err: "quotes_malformed"}
	if input == nil {
		return macroQuotes{err: "quotes_unavailable"}
	}
	obs, ok := input.(map[string]any)
	if !ok || !sameJSON(obs["kind"], "macro_quotes") {
		return malformed
	}
	if !truthy(obs["available"]) {
		return macroQuotes{err: "quotes_unavailable"}
	}
	records, okRecords := obs["records"].([]any)
	if !hasExactKeys(obs, quotePayloadKeys) || !sameJSON(obs["schema"], "macro_event_quotes/v1") || !sameJSON(obs["venue"], "hyperliquid") ||
		!sameJSON(obs["namespace"], "perps") || !isHex64(obs["quote_sha256"]) || !okRecords {
		return malformed
	}
	out := macroQuotes{sha: obs["quote_sha256"].(string)}
	from := int64(math.MinInt64)
	if obs["cutoff_ms"] != nil {
		cutoff, ok := boundedInt(obs["cutoff_ms"], 1, math.MaxInt64)
		if !ok {
			return malformed
		}
		out.cutoff = &cutoff
	}
	if obs["window_ms"] != nil {
		window, ok := boundedInt(obs["window_ms"], 1, math.MaxInt64)
		if !ok {
			return malformed
		}
		if out.cutoff != nil {
			from = *out.cutoff - window
		}
	}
	for i, item := range records {
		q, ok := parseMacroQuote(item)
		if !ok || (out.cutoff != nil && q.recv > *out.cutoff) || q.recv < from {
			return malformed
		}
		if i > 0 {
			last := out.records[i-1]
			if q.event < last.event || (q.event == last.event && (q.recv < last.recv || (q.recv == last.recv && q.sha <= last.sha))) {
				return malformed
			}
		}
		out.records = append(out.records, q)
	}
	return out
}

// selected gives the newest quote that a deadline can use, with a hold reason.
func (s *macroQuotes) selected(at, maxAge int64) (*macroQuote, string) {
	var best *macroQuote
	count := 0
	for i := len(s.records) - 1; i >= 0; i-- {
		q := &s.records[i]
		if q.event > at {
			continue
		}
		if q.event < at-maxAge || (best != nil && q.event < best.event) {
			break
		}
		if q.recv <= at {
			if best == nil || q.sha != best.sha {
				count++
			}
			if best == nil || q.sha < best.sha {
				best = q
			}
		}
	}
	switch count {
	case 0:
		return nil, "quote_missing"
	case 1:
		return best, ""
	}
	return best, "quote_conflict"
}

var macroCodes = map[string]float64{"entry_long": 1, "entry_short": -1, "no_event": 0, "awaiting_confirmation": 2, "inside_range": 3, "event_consumed": 4,
	"cooldown": 5, "bar_not_closed": 6, "decision_bar_stale": 7, "decision_time_missing": 8, "inconsistent_ohlc": 11, "timestamp_order": 12, "cadence_mismatch": 14,
	"calendar_unavailable": 20, "calendar_malformed": 21, "calendar_not_covered": 22, "event_overlap": 23, "event_conflict": 24, "event_postponed": 25,
	"event_cancelled": 26, "event_not_known_before_release": 27, "schedule_revised": 28, "range_incomplete": 29, "confirm_incomplete": 30, "quotes_unavailable": 40,
	"quotes_malformed": 41, "quote_missing": 42, "quote_conflict": 43, "spread_too_wide": 44}

func macroEventBreakout(f *Frame, p Params) *Result {
	n := f.Len()
	r := newResult(n)
	interval, gate, kind := int64(p.integer("expected_interval_ms")), p.boolean("spread_gate"), p.text("event_type")
	rangeBars, confirmBars, cooldown := p.integer("range_bars"), p.integer("confirm_bars"), int64(p.integer("cooldown_bars"))
	post, support := int64(p.integer("post_window_bars"))*interval, int64(macroRows(p))*interval
	r.constant("meb_spread_gate", flag01(gate))
	e := newEvidence(n, "meb_", []string{"event_id", "event_record_sha256", "calendar_sha256", "side", "quote_sha256", "quote_record_sha256", "bid", "ask", "params"},
		[]string{"event_revision", "release_ms", "range_start_ms", "range_end_ms", "range_high", "range_low", "window_start_ms", "window_end_ms", "confirm_start_ms",
			"deadline_ms", "quote_event_ms", "quote_recv_ms", "spread_frac"})
	hold := func(reason string) *Result {
		r.constant("meb_carried", 0)
		return r.sealedHold(e, reason, macroCodes)
	}
	if f.cadenceMismatch(interval) {
		return hold("cadence_mismatch")
	}
	calendar, quotes := parseMacroCalendar(p["event_records"]), parseMacroQuotes(p["spread_records"])
	if pin := p.text("calendar_sha256"); calendar.err == "" && pin != "" && pin != calendar.sha {
		calendar.err = "calendar_malformed"
	}
	if pin := p.text("quote_sha256"); quotes.err == "" && pin != "" && pin != quotes.sha {
		quotes.err = "quotes_malformed"
	}
	opens := f.gridOpens(interval)
	rows := sealedRowReasons(f, opens, interval, false)
	rowAt := map[int64]int{}
	for i, reason := range rows {
		if reason == "" {
			rowAt[opens[i]] = i
		}
	}
	cutoff := calendar.cutoff
	if quotes.cutoff != nil && (cutoff == nil || *quotes.cutoff < *cutoff) {
		cutoff = quotes.cutoff
	}
	if f.Decision != nil {
		if f.Decision.CutoffMS > 0 {
			cutoff = &f.Decision.CutoffMS
		}
		if cutoff == nil {
			return hold("decision_time_missing")
		}
	}
	values := map[string]any{"expected_interval_ms": interval, "event_type": kind, "spread_gate": gate, "max_spread_frac": p.num("max_spread_frac")}
	for _, name := range []string{"range_bars", "post_window_bars", "confirm_bars", "max_quote_age_ms", "cooldown_bars", "holding_bars"} {
		values[name] = p.integer(name)
	}
	for _, name := range []string{"calendar_path", "calendar_sha256", "quote_path", "quote_sha256"} {
		values[name] = p.text(name)
	}
	params := string(appendPythonJSON(nil, values))
	var ids []string
	for _, id := range sortedNames(calendar.events) {
		if calendar.events[id][0].kind == kind {
			ids = append(ids, id)
		}
	}
	windowStart := func(release int64) int64 { return -floorDiv(-release, interval) * interval }
	inWindow := func(release, t int64) bool { return t >= windowStart(release) && t < windowStart(release)+post }
	consumed := map[[2]string]bool{}
	// span gives the rows that open at from and at the following count-1 bars, or nil when one is missing.
	span := func(from int64, count int) []int {
		out := make([]int, count)
		for k := range out {
			row, ok := rowAt[from+int64(k)*interval]
			if !ok {
				return nil
			}
			out[k] = row
		}
		return out
	}

	decide := func(i int) (float64, string) {
		t := opens[i]
		deadline := t + interval
		e.num("deadline_ms", i, float64(deadline))
		switch {
		case cutoff != nil && deadline > *cutoff:
			return 0, "bar_not_closed"
		case calendar.err != "":
			return 0, calendar.err
		case !calendar.covered(kind, t-support, deadline):
			return 0, "calendar_not_covered"
		}
		var found []string
		var event *macroRecord
		conflicted := false
		for _, id := range ids {
			record, conflict := calendar.selected(id, deadline)
			near := record != nil && !conflict && inWindow(record.at, t)
			if conflict {
				near = slices.ContainsFunc(calendar.events[id], func(r macroRecord) bool { return r.known <= deadline && inWindow(r.at, t) })
			}
			if near {
				found, event, conflicted = append(found, id), record, conflict
			}
		}
		if len(found) == 0 {
			return 0, "no_event"
		}
		e.text("event_id", i, strings.Join(found, ","))
		if len(found) > 1 {
			return 0, "event_overlap"
		}
		e.put(i, evidenceRow{texts: map[string]string{"calendar_sha256": calendar.sha, "params": params}})
		if conflicted {
			return 0, "event_conflict"
		}
		release := event.at
		e.put(i, evidenceRow{texts: map[string]string{"event_record_sha256": event.sha},
			numbers: map[string]float64{"event_revision": float64(event.revision), "release_ms": float64(release)}})
		if event.status != "scheduled" {
			return 0, "event_" + event.status
		}
		switch known, conflict := calendar.selected(event.id, release); {
		case known == nil:
			return 0, "event_not_known_before_release"
		case conflict || known.sha != event.sha:
			return 0, "schedule_revised"
		}
		start, end := windowStart(release), floorDiv(release, interval)*interval
		from := end - int64(rangeBars)*interval
		e.put(i, evidenceRow{numbers: map[string]float64{"window_start_ms": float64(start), "window_end_ms": float64(start + post),
			"range_start_ms": float64(from), "range_end_ms": float64(end)}})
		before := span(from, rangeBars)
		if before == nil {
			return 0, "range_incomplete"
		}
		top, bottom := math.Inf(-1), math.Inf(1)
		for _, row := range before {
			top, bottom = math.Max(top, f.High[row]), math.Min(bottom, f.Low[row])
		}
		first := t - int64(confirmBars-1)*interval
		e.put(i, evidenceRow{numbers: map[string]float64{"range_high": top, "range_low": bottom, "confirm_start_ms": float64(first)}})
		if first < start {
			return 0, "awaiting_confirmation"
		}
		confirm := span(first, confirmBars)
		if confirm == nil {
			return 0, "confirm_incomplete"
		}
		up, down := true, true
		for _, row := range confirm {
			up, down = up && f.Close[row] > top, down && f.Close[row] < bottom
		}
		side, name := 1.0, "long"
		if !up {
			if side, name = -1, "short"; !down {
				return 0, "inside_range"
			}
		}
		e.text("side", i, name)
		token := [2]string{event.id, event.sha}
		if consumed[token] {
			return 0, "event_consumed"
		}
		if gate {
			if quotes.err != "" {
				return 0, quotes.err
			}
			quote, reason := quotes.selected(deadline, int64(p.integer("max_quote_age_ms")))
			e.text("quote_sha256", i, quotes.sha)
			if quote != nil {
				e.put(i, evidenceRow{texts: map[string]string{"bid": quote.bid, "ask": quote.ask, "quote_record_sha256": quote.sha},
					numbers: map[string]float64{"quote_event_ms": float64(quote.event), "quote_recv_ms": float64(quote.recv)}})
			}
			if reason != "" {
				return 0, reason
			}
			spread := quote.spread()
			if e.num("spread_frac", i, spread); spread > p.num("max_spread_frac") {
				return 0, "spread_too_wide"
			}
		}
		consumed[token] = true
		return side, "entry_" + name
	}
	reasons := slices.Clone(rows)
	lastEntry, entered := int64(0), false
	for i := range reasons {
		if rows[i] != "" {
			continue
		}
		side, reason := decide(i)
		reasons[i] = reason
		if side == 0 {
			continue
		}
		// An entry inside the cooldown still starts a new cooldown, as in Python.
		if entered && lastEntry >= opens[i]-cooldown*interval {
			reasons[i] = "cooldown"
		} else {
			r.Signal[i] = side
		}
		lastEntry, entered = opens[i], true
	}
	r.set("meb_carried", carryDecision(r, f, e, rows, reasons, cutoff, interval))
	return r.sealed(e, reasons, macroCodes)
}
