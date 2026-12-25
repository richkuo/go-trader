package strategyengine

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/big"
	"slices"
	"strconv"
	"strings"
)

const (
	bookContractName = "hyperliquid-l2book-native-slow/1635-v1"
	bookWindowMS     = 60_000
	bookGridMS       = 1000
	bookMaxLevels    = 20
	bookSpec         = "order_book_imbalance/1635-v1"
)

var bookContract = map[string]any{"source": "hyperliquid_ws_l2Book", "contract": bookContractName, "time_semantics": "source_event_ms+first_receipt_ms/1635-v1",
	"identity_semantics": "sha256-lp(host,namespace,coin,event_ms,levels)/1635-v1", "max_future_skew_ms": 250, "max_lag_ms": 5000, "max_gap_ms": 10000}

var bookMarkers = []string{"epoch_start", "subscribed", "subscription_failed", "disconnected", "invalid_frame", "conflict", "out_of_order", "clock_regression",
	"silence", "evidence_loss", "depth_raised"}

func init() {
	registerOpen("order_book_imbalance", openStrategy{run: bookImbalance, sealed: []string{"l2_book_observations"}, validate: func(p Params) error {
		p.between("depth_levels", 1, bookMaxLevels)
		p.between("confirmation_observations", 2, 5)
		p.between("max_snapshot_age_ms", 250, 5000)
		p.within("entry_threshold", func(v float64) bool { return v > 0 && v < 1 }, "in (0, 1)")
		p.within("max_spread_bps", func(v float64) bool { return v > 0 && v <= 100 }, "in (0, 100]")
		p.within("min_combined_depth_usd", func(v float64) bool { return v > 0 && v <= 1e9 }, "in (0, 1000000000]")
		return nil
	}})
}

type bookLevel struct{ px, notional *big.Rat }

// bookEvent is one depth observation, or a marker that breaks a run of observations.
type bookEvent struct {
	at, seq, event int64
	identity       string
	bids, asks     []bookLevel
	marker         string
}

type bookSection struct {
	hold           string
	cutoff, window int64
	retained       int64
	prefixComplete bool
	events         []bookEvent
}

func boundedInt(v any, lo, hi int64) (int64, bool) {
	i, ok := strictInt(v)
	return i, ok && i >= lo && i <= hi
}

func parseBookSide(v any, bids bool, depth int64) ([]bookLevel, bool) {
	raw, ok := v.([]any)
	if !ok || len(raw) == 0 || len(raw) > bookMaxLevels || int64(len(raw)) > depth {
		return nil, false
	}
	out := make([]bookLevel, len(raw))
	for i, item := range raw {
		level, _ := item.([]any)
		if len(level) != 3 {
			return nil, false
		}
		var values [2]*big.Rat
		for k := range values {
			s, fraction, ok := canonicalDecimal(level[k])
			if !ok || s == "0" || len(s) > 32 || fraction > 18 {
				return nil, false
			}
			values[k] = decimalRat(s)
		}
		if _, ok := boundedInt(level[2], 1, 4_294_967_295); !ok {
			return nil, false
		}
		if i > 0 {
			if order := values[0].Cmp(out[i-1].px); (bids && order >= 0) || (!bids && order <= 0) {
				return nil, false
			}
		}
		out[i] = bookLevel{values[0], new(big.Rat).Mul(values[0], values[1])}
	}
	return out, true
}

func parseBookObservation(v any) (bookEvent, bool) {
	o, _ := v.(map[string]any)
	var e bookEvent
	bidDepth, okBidDepth := boundedInt(o["bid_depth"], 1, bookMaxLevels)
	askDepth, okAskDepth := boundedInt(o["ask_depth"], 1, bookMaxLevels)
	if !okBidDepth || !okAskDepth || !isHex64(o["identity"]) {
		return e, false
	}
	var ok [6]bool
	e.bids, ok[0] = parseBookSide(o["bids"], true, bidDepth)
	e.asks, ok[1] = parseBookSide(o["asks"], false, askDepth)
	e.seq, ok[2] = boundedInt(o["seq"], 1, 1<<63-1)
	e.event, ok[3] = boundedInt(o["event_ms"], 1, 1<<63-1)
	e.at, ok[4] = boundedInt(o["recv_ms"], 1, 1<<63-1)
	_, ok[5] = boundedInt(o["session"], 0, 1<<63-1)
	if ok != [6]bool{true, true, true, true, true, true} || e.bids[0].px.Cmp(e.asks[0].px) >= 0 {
		return e, false
	}
	e.identity = o["identity"].(string)
	return e, true
}

func parseBookMarker(v any) (bookEvent, bool) {
	m, _ := v.(map[string]any)
	reason, _ := m["reason"].(string)
	seq, okSeq := boundedInt(m["seq"], 1, 1<<63-1)
	at, okAt := boundedInt(m["at_ms"], 1, 1<<63-1)
	_, okSession := boundedInt(m["session"], 0, 1<<63-1)
	_, okDetail := m["detail"].(string)
	if _, given := m["detail"]; !given {
		okDetail = true
	}
	return bookEvent{at: at, seq: seq, marker: reason}, slices.Contains(bookMarkers, reason) && okSeq && okAt && okSession && okDetail
}

func parseBook(input any) bookSection {
	malformed := bookSection{hold: "book_malformed"}
	section, ok := input.(map[string]any)
	switch {
	case !ok:
		return malformed
	case !truthy(section["available"]):
		return bookSection{hold: "book_unavailable"}
	case !sameJSON(section["kind"], "l2_book"):
		return malformed
	}
	if _, named := section["coin"].(string); !named {
		return malformed
	}
	for key, want := range bookContract {
		if !sameJSON(section[key], want) {
			return malformed
		}
	}
	var b bookSection
	var okInts [5]bool
	var depth, capacity int64
	b.cutoff, okInts[0] = boundedInt(section["cutoff_ms"], 1, 1<<63-1)
	b.window, okInts[1] = boundedInt(section["window_ms"], 1, 900_000)
	depth, okInts[2] = boundedInt(section["depth"], 1, bookMaxLevels)
	capacity, okInts[3] = boundedInt(section["capacity"], 1, 4096)
	b.retained, okInts[4] = boundedInt(section["retained_from_ms"], 0, 1<<63-1)
	prefix, okPrefix := section["prefix_complete"].(bool)
	observations, okObservations := section["observations"].([]any)
	markers, okMarkers := section["markers"].([]any)
	if okInts != [5]bool{true, true, true, true, true} || !okPrefix || !okObservations || !okMarkers || int64(len(observations)) > capacity {
		return malformed
	}
	b.prefixComplete = prefix
	start := b.cutoff - b.window
	seen := map[string]bool{}
	for i, item := range observations {
		o, ok := parseBookObservation(item)
		if !ok || o.at < start || o.at > b.cutoff || o.at-o.event > 5000 || o.event-o.at > 250 || int64(len(o.bids)) > depth || int64(len(o.asks)) > depth || seen[o.identity] {
			return malformed
		}
		if i > 0 {
			if last := b.events[i-1]; o.seq <= last.seq || o.event <= last.event || o.at < last.at {
				return malformed
			}
		}
		seen[o.identity] = true
		b.events = append(b.events, o)
	}
	for i, item := range markers {
		m, ok := parseBookMarker(item)
		if !ok || m.at < start || m.at > b.cutoff || (i > 0 && m.seq <= b.events[len(b.events)-1].seq) {
			return malformed
		}
		b.events = append(b.events, m)
	}
	return b
}

type bookFeatures struct{ bid, ask, total, imbalance, spread *big.Rat }

func sideNotional(levels []bookLevel, depth int) *big.Rat {
	total := new(big.Rat)
	for _, level := range levels[:depth] {
		total.Add(total, level.notional)
	}
	return total
}

func (o *bookEvent) features(depth int) *bookFeatures {
	if len(o.bids) < depth || len(o.asks) < depth {
		return nil
	}
	x := &bookFeatures{bid: sideNotional(o.bids, depth), ask: sideNotional(o.asks, depth)}
	x.total = new(big.Rat).Add(x.bid, x.ask)
	x.imbalance = new(big.Rat).Sub(x.bid, x.ask)
	x.imbalance.Quo(x.imbalance, x.total)
	bid, ask := o.bids[0].px, o.asks[0].px
	x.spread = new(big.Rat).Sub(ask, bid)
	x.spread.Mul(x.spread, big.NewRat(20_000, 1)).Quo(x.spread, new(big.Rat).Add(ask, bid))
	return x
}

func partsSHA256(parts ...string) string {
	var b strings.Builder
	for _, part := range parts {
		fmt.Fprintf(&b, "%d:%s;", len(part), part)
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

type bookDecision struct {
	signal        float64
	reason        string
	episode       string
	entry         string
	boundary      string
	used          []any
	confirmations int
	crossing      *bookEvent
	features      *bookFeatures
	crossingMS    int64
	episodeEnd    int64
}

func (b *bookSection) decide(coin string, deadline int64, p Params, text string) bookDecision {
	d := bookDecision{used: []any{}}
	hold := func(reason string) bookDecision {
		d.reason = reason
		return d
	}
	switch {
	case b.hold != "":
		return hold(b.hold)
	case deadline%bookGridMS != 0:
		return hold("deadline_off_grid")
	case !b.prefixComplete || b.retained > b.cutoff-b.window:
		return hold("evidence_truncated")
	}
	var events []*bookEvent
	for i := range b.events {
		if e := &b.events[i]; e.at >= deadline-bookWindowMS && e.at <= deadline && (e.marker != "" || e.event <= deadline) {
			events = append(events, e)
		}
	}
	// Python lists the markers first and then sorts by time and sequence, so a marker comes before an observation with the same key.
	slices.SortStableFunc(events, func(a, c *bookEvent) int {
		for _, pair := range [][2]int64{{a.at, c.at}, {a.seq, c.seq}} {
			if pair[0] != pair[1] {
				return int(max(-1, min(1, pair[0]-pair[1])))
			}
		}
		if (a.marker != "") == (c.marker != "") {
			return 0
		}
		if a.marker != "" {
			return -1
		}
		return 1
	})
	spread, depth, threshold := floatRat(p.num("max_spread_bps")), floatRat(p.num("min_combined_depth_usd")), floatRat(p.num("entry_threshold"))
	opposite := new(big.Rat).Neg(threshold)
	var run []*bookEvent
	var features []*bookFeatures
	direction, proven, runProven, boundary, runBoundary := 0, false, false, "", ""
	for _, e := range events {
		if e.marker != "" {
			run, features, direction = nil, nil, 0
			boundary, proven = fmt.Sprintf("marker:%d:%s:%d", e.seq, e.marker, e.at), true
			continue
		}
		x, side := e.features(p.integer("depth_levels")), 0
		if x != nil && x.spread.Cmp(spread) <= 0 && x.total.Cmp(depth) >= 0 {
			if x.imbalance.Cmp(threshold) > 0 {
				side = 1
			} else if x.imbalance.Cmp(opposite) < 0 {
				side = -1
			}
		}
		switch {
		case side == 0:
			run, features, direction = nil, nil, 0
			boundary, proven = "book:"+e.identity, true
		case side != direction:
			if direction != 0 {
				boundary, proven = "book:"+run[len(run)-1].identity, true
			}
			run, features, direction = []*bookEvent{e}, []*bookFeatures{x}, side
			runProven, runBoundary = proven, boundary
		default:
			run, features = append(run, e), append(features, x)
		}
	}
	if len(run) == 0 {
		return hold("no_episode")
	}
	if d.confirmations = len(run); !runProven {
		return hold("evidence_truncated")
	}
	d.boundary = runBoundary
	need := p.integer("confirmation_observations")
	if len(run) < need {
		return hold("confirming")
	}
	d.crossing, d.features = run[need-1], features[need-1]
	d.crossingMS = max(d.crossing.event, d.crossing.at)
	d.episodeEnd = -floorDiv(-d.crossingMS, bookGridMS) * bookGridMS
	source := "https://api.hyperliquid.xyz|perps|" + coin + "|l2_book"
	d.episode = partsSHA256(bookContractName, source, bookSpec, text, runBoundary, strconv.Itoa(direction), run[0].identity)
	for _, e := range run[:need] {
		d.used = append(d.used, e.identity)
	}
	maxAge := int64(p.integer("max_snapshot_age_ms"))
	switch {
	case deadline > d.episodeEnd:
		return hold("consumed")
	case deadline-d.crossing.event > maxAge || deadline-d.crossing.at > maxAge:
		return hold("stale_crossing")
	}
	d.entry = partsSHA256(d.episode, d.crossing.identity, strconv.FormatInt(d.episodeEnd, 10))
	d.signal = float64(direction)
	if direction > 0 {
		return hold("entry_long")
	}
	return hold("entry_short")
}

func bookImbalance(f *Frame, p Params) *Result {
	n := f.Len()
	r := newResult(n)
	if p["l2_book_observations"] == nil {
		panic(errInputMissing)
	}
	e := newEvidence(n, "obi_", []string{"reason", "episode_id", "entry_id", "boundary", "params", "specification", "used_json"}, []string{"deadline_ms",
		"crossing_ms", "episode_deadline_ms", "confirmations", "imbalance", "spread_bps", "total", "bid_notional", "ask_notional", "event_age_ms", "receipt_age_ms"})
	for i := range e.texts["reason"] {
		e.text("reason", i, "not_decision_row")
	}
	params := string(appendPythonJSON(nil, map[string]any{"depth_levels": p.integer("depth_levels"), "entry_threshold": p.num("entry_threshold"),
		"confirmation_observations": p.integer("confirmation_observations"), "max_spread_bps": p.num("max_spread_bps"),
		"min_combined_depth_usd": p.num("min_combined_depth_usd"), "max_snapshot_age_ms": p.integer("max_snapshot_age_ms")}))
	section, _ := p["l2_book_observations"].(map[string]any)
	coin := orText(section["coin"], "")
	deadline, _ := looseInt(section["cutoff_ms"])
	book := parseBook(p["l2_book_observations"])
	d := book.decide(coin, deadline, p, params)
	last := n - 1
	r.Signal[last] = d.signal
	e.put(last, evidenceRow{texts: map[string]string{"reason": d.reason, "episode_id": d.episode, "entry_id": d.entry, "boundary": d.boundary, "params": params,
		"specification": bookSpec, "used_json": string(appendPythonJSON(nil, d.used))},
		numbers: map[string]float64{"deadline_ms": float64(deadline), "confirmations": float64(d.confirmations)}})
	if d.crossing != nil {
		x := d.features
		e.put(last, evidenceRow{numbers: map[string]float64{"crossing_ms": float64(d.crossingMS), "episode_deadline_ms": float64(d.episodeEnd),
			"imbalance": ratFloat(x.imbalance), "spread_bps": ratFloat(x.spread), "total": ratFloat(x.total), "bid_notional": ratFloat(x.bid),
			"ask_notional": ratFloat(x.ask), "event_age_ms": float64(deadline - d.crossing.event), "receipt_age_ms": float64(deadline - d.crossing.at)}})
	}
	for _, name := range sortedNames(e.numbers) {
		r.set("obi_"+name, e.numbers[name])
	}
	for _, name := range sortedNames(e.texts) {
		r.setText("obi_"+name, e.texts[name])
	}
	return r
}
