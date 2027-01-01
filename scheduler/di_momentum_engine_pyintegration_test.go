//go:build pyintegration

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

var (
	diMomPython = diMomentumEngineSelection{Mode: supportJobEnginePython, Explicit: true}
	diMomGo     = diMomentumEngineSelection{Mode: supportJobEngineGo, Explicit: true}
)

func diMomBits(v any) string {
	var walk func(v reflect.Value) string
	walk = func(v reflect.Value) string {
		switch v.Kind() {
		case reflect.Float64:
			return fmt.Sprintf("%016x(%v)", math.Float64bits(v.Float()), v.Float())
		case reflect.Pointer:
			if v.IsNil() {
				return "nil"
			}
			return walk(v.Elem())
		case reflect.Struct:
			parts := make([]string, v.NumField())
			for i := range parts {
				parts[i] = v.Type().Field(i).Name + "=" + walk(v.Field(i))
			}
			return "{" + strings.Join(parts, " ") + "}"
		}
		return fmt.Sprintf("%v", v.Interface())
	}
	return walk(reflect.ValueOf(v))
}

type diMomTally struct {
	mu     sync.Mutex
	counts map[string]int
}

func (c *diMomTally) add(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.counts == nil {
		c.counts = map[string]int{}
	}
	c.counts[key]++
}

func (c *diMomTally) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	parts := make([]string, 0, len(c.counts))
	for k, n := range c.counts {
		parts = append(parts, fmt.Sprintf("%s=%d", k, n))
	}
	sort.Strings(parts)
	return strings.Join(parts, " ")
}

func diMomCompareChild(t *testing.T, stdin, raw []byte, tally *diMomTally) {
	t.Helper()
	var env struct {
		Jobs        []diMomentumEnvelopeJob            `json:"jobs"`
		OutcomeJobs []diMomentumOutcomeEnvelopeJob     `json:"outcome_jobs"`
		Frames      map[string]diMomentumEnvelopeFrame `json:"frames"`
	}
	var doc struct {
		Results        []diMomentumCalcResult         `json:"results"`
		OutcomeResults []diMomentumOutcomeChildResult `json:"outcome_results"`
	}
	if err := json.Unmarshal(stdin, &env); err != nil {
		t.Errorf("decode the envelope: %v", err)
		return
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Errorf("decode the answer: %v", err)
		return
	}
	for _, f := range env.Frames {
		if f.Timing == nil {
			continue
		}
		for i := range f.Timing.Bars {
			for k := range 2 {
				f.Timing.Bars[i][k] = int64(f.Timing.Bars[i][k].(float64))
			}
		}
	}
	b := diMomentumEngineBatch{frames: env.Frames, ready: map[string]diMomentumEngineFrame{}, logf: t.Logf}
	warnings, failures, err := b.warnings(context.Background(), stdin, env.Jobs)
	if err != nil || len(failures) != 0 || len(warnings) != len(doc.Results) {
		t.Errorf("Go gave %d warning results, failures %v, error %v; Python gave %d", len(warnings), failures, err, len(doc.Results))
		return
	}
	for i, got := range warnings {
		if g, p := diMomBits(got), diMomBits(doc.Results[i]); g != p {
			t.Errorf("warning %+v\nGo     %s\nPython %s", env.Jobs[i], g, p)
		}
		if got.OK {
			tally.add(fmt.Sprintf("warning/%s/p%d", env.Jobs[i].Timeframe, got.Period))
		} else {
			tally.add("warning/hold")
		}
	}
	outcomes, failures, err := b.outcomes(context.Background(), stdin, env.OutcomeJobs)
	if err != nil || len(failures) != 0 || len(outcomes) != len(doc.OutcomeResults) {
		t.Errorf("Go gave %d outcome results, failures %v, error %v; Python gave %d", len(outcomes), failures, err, len(doc.OutcomeResults))
		return
	}
	for i, want := range doc.OutcomeResults {
		if g, p := diMomBits(outcomes[want.ID]), diMomBits(want); g != p {
			t.Errorf("outcome %+v\nGo     %s\nPython %s", env.OutcomeJobs[i], g, p)
		}
		diMomTallyOutcome(tally, env.OutcomeJobs[i].Direction, want)
	}
}

func diMomComparedChild(t *testing.T) func(ctx context.Context, stdin []byte) ([]byte, error) {
	tally := &diMomTally{}
	t.Cleanup(func() {
		if text := tally.String(); text != "" {
			t.Logf("scenario calculations of Python repeated in Go, differences are test errors: %s", text)
		}
	})
	return func(ctx context.Context, stdin []byte) ([]byte, error) {
		raw, err := runDIMomentumChild(ctx, stdin)
		if err == nil {
			diMomCompareChild(t, stdin, raw, tally)
		}
		return raw, err
	}
}

func diMomTallyOutcome(tally *diMomTally, direction string, r diMomentumOutcomeChildResult) {
	tally.add("rows/" + direction)
	for range r.Advanced {
		tally.add("steps/" + direction)
	}
	switch {
	case !r.OK:
		tally.add("status/refused")
	case r.Terminal == nil:
		tally.add("status/pending")
	default:
		tally.add("status/" + r.Terminal.Status)
		tally.add("stop/" + strings.TrimSuffix(r.Terminal.StopResult+":"+r.Terminal.StopReason, ":"))
	}
}

type diMomWarningCase struct {
	name   string
	tf     string
	period int
	frame  marketFrame
	hold   string
	source string
}

func diMomFrame(tf string, cutoffMs int64, closed int, bar func(i int) hlCandleRow) marketFrame {
	interval, _ := hlCandleIntervalMs(tf)
	first := cutoffMs/interval*interval - int64(closed)*interval
	f := marketFrame{Timing: &marketFrameTiming{Rule: marketFrameTimingRuleHyperliquid, IntervalMs: interval}}
	for i := range closed {
		r, open := bar(i), first+int64(i)*interval
		r.TimestampMs = open + interval - 1
		f.Rows = append(f.Rows, r)
		f.Timing.Bars = append(f.Timing.Bars, [3]any{open, r.TimestampMs, true})
	}
	return f
}

func diMomWalk(seed int64, price, step, digits float64) func(int) hlCandleRow {
	rng := rand.New(rand.NewSource(seed))
	round := func(v float64) float64 { return math.Round(v*digits) / digits }
	return func(int) hlCandleRow {
		open := price
		price = math.Max(price+step*(rng.Float64()*2-1), step*4)
		return hlCandleRow{Open: round(open), Close: round(price), High: round(math.Max(open, price) + step*rng.Float64()), Low: round(math.Min(open, price) - step*rng.Float64()),
			Volume: round(rng.Float64() * 1000)}
	}
}

func diMomWarningCases(t *testing.T, cutoffMs int64) []diMomWarningCase {
	var out []diMomWarningCase
	add := func(name, tf string, period int, hold string, frame marketFrame, mutate ...func(f *marketFrame, last int)) {
		for _, m := range mutate {
			m(&frame, len(frame.Rows)-1)
		}
		out = append(out, diMomWarningCase{name: name, tf: tf, period: period, frame: frame, hold: hold, source: "generated"})
	}
	seed := int64(0)
	walk := func(price, step, digits float64) func(int) hlCandleRow {
		seed++
		return diMomWalk(seed, price, step, digits)
	}
	for _, tf := range []string{"1m", "5m", "30m", "1h", "4h", "1d"} {
		for _, period := range []int{2, 7, 14, 24, 50, 129, 200} {
			add(fmt.Sprintf("walk %s %d", tf, period), tf, period, "", diMomFrame(tf, cutoffMs, diMomentumRequiredRows(period)+2, walk(1500, 9, 100)))
		}
		add("small prices "+tf, tf, 14, "", diMomFrame(tf, cutoffMs, 29, walk(0.00006, 0.000004, 1e9)))
		add("whole prices "+tf, tf, 14, "", diMomFrame(tf, cutoffMs, 29, walk(60000, 700, 1)))
		add("all digits "+tf, tf, 5, "", diMomFrame(tf, cutoffMs, 15, walk(7, 0.3, 1e15)))
	}
	add("longest period", "1m", 2000, "", diMomFrame("1m", cutoffMs, 4001, walk(1500, 2, 1000)))
	flat := func(i int) hlCandleRow { return hlCandleRow{Open: 100, High: 100, Low: 100, Close: 100, Volume: 1} }
	add("zero ATR", "5m", 7, "", diMomFrame("5m", cutoffMs, 15, flat))
	add("negative zero volume", "5m", 7, "", diMomFrame("5m", cutoffMs, 15, func(i int) hlCandleRow {
		return hlCandleRow{Open: 100, High: 101, Low: 99, Close: 100, Volume: math.Copysign(0, -1)}
	}))
	for _, width := range []float64{99.5, 100, 100.5, 101.5, 149.49999999999997} {
		add(fmt.Sprintf("ATR %v", width), "5m", 7, "", diMomFrame("5m", cutoffMs, 15, func(i int) hlCandleRow {
			return hlCandleRow{Open: 1000, High: 1000 + width/2, Low: 1000 - width/2, Close: 1000, Volume: 1}
		}))
	}
	plain := func() marketFrame { return diMomFrame("5m", cutoffMs, 20, walk(1500, 9, 100)) }
	retime := func(f *marketFrame, i int, open int64) {
		f.Timing.Bars[i] = [3]any{open, open + 299999, true}
		f.Rows[i].TimestampMs = open + 299999
	}
	openOf := func(f *marketFrame, i int) int64 { return f.Timing.Bars[i][0].(int64) }
	drop := func(f *marketFrame, i int) {
		f.Rows = append(f.Rows[:i:i], f.Rows[i+1:]...)
		f.Timing.Bars = append(f.Timing.Bars[:i:i], f.Timing.Bars[i+1:]...)
	}
	add("period 1", "5m", 1, "period 1 is outside 2..2000", plain())
	add("period 2001", "5m", 2001, "period 2001 is outside 2..2000", plain())
	add("no rows", "5m", 7, "the candle frame carries no rows", plain(), func(f *marketFrame, _ int) { f.Rows = nil })
	add("no timing", "5m", 7, "carries no per-row timing", plain(), func(f *marketFrame, _ int) { f.Timing = nil })
	add("wrong rule", "5m", 7, "timing rule 'opening_time_fixed_duration' is not", plain(), func(f *marketFrame, _ int) { f.Timing.Rule = "opening_time_fixed_duration" })
	add("wrong interval", "5m", 7, "interval 60000 ms does not match 5m", plain(), func(f *marketFrame, _ int) { f.Timing.IntervalMs = 60000 })
	add("wrong timeframe", "1m", 7, "interval 300000 ms does not match 1m", plain())
	add("uncovered row", "5m", 7, "does not cover every row", plain(), func(f *marketFrame, last int) { f.Timing.Bars = f.Timing.Bars[:last] })
	add("wrong row time", "5m", 7, "contradicts its timing", plain(), func(f *marketFrame, last int) { f.Rows[last].TimestampMs-- })
	add("wrong close time", "5m", 7, "which contradicts the 300000 ms interval", plain(), func(f *marketFrame, last int) {
		f.Timing.Bars[last] = [3]any{openOf(f, last), openOf(f, last) + 299998, true}
		f.Rows[last].TimestampMs = openOf(f, last) + 299998
	})
	add("equal opens", "5m", 7, "share opening time", plain(), func(f *marketFrame, last int) { retime(f, last, openOf(f, last-1)) })
	add("reversed opens", "5m", 7, "opens before row 18", plain(), func(f *marketFrame, last int) { retime(f, last, openOf(f, last-1)-300000) })
	add("overlap", "5m", 7, "opens before row 18 closes", plain(), func(f *marketFrame, last int) { retime(f, last, openOf(f, last-1)+1000) })
	add("gap", "5m", 7, "closed rows are not contiguous: row 11 opens at", plain(), func(f *marketFrame, _ int) { drop(f, 15) })
	add("gap before the used rows", "5m", 7, "", plain(), func(f *marketFrame, _ int) { drop(f, 2) })
	add("stale", "5m", 7, "the frame is stale", plain(), func(f *marketFrame, last int) { drop(f, last) })
	add("too few rows", "5m", 24, "insufficient closed history: 20 closed bars (need 49)", plain())
	add("least rows", "5m", 2, "insufficient closed history: 14 closed bars (need 15)", diMomFrame("5m", cutoffMs, 14, walk(1500, 9, 100)))
	add("no closed bar", "5m", 7, "no bar in the frame closed at or before the cutoff", plain(), func(f *marketFrame, _ int) {
		shift := 30 * int64(300000)
		for i := range f.Rows {
			retime(f, i, openOf(f, i)+shift)
		}
	})
	add("zero price", "5m", 7, "carries a non-positive price", plain(), func(f *marketFrame, last int) { f.Rows[last-1].Close = 0 })
	add("high below low", "5m", 7, "has high below low", plain(), func(f *marketFrame, last int) { f.Rows[last].High = f.Rows[last].Low / 2 })
	add("negative volume", "5m", 7, "has negative volume", plain(), func(f *marketFrame, last int) { f.Rows[last].Volume = -1 })
	add("overflow", "5m", 7, "is not finite", diMomFrame("5m", cutoffMs, 15, func(i int) hlCandleRow {
		return hlCandleRow{Open: 1e308, High: 1.7e308, Low: 1, Close: 1e308, Volume: 1}
	}))
	forming := func(hasClose bool) func(f *marketFrame, last int) {
		return func(f *marketFrame, last int) {
			open := openOf(f, last) + 300000
			row := f.Rows[last]
			row.Close, row.High, row.TimestampMs = row.Close*3, row.High*3, open
			if hasClose {
				row.TimestampMs = open + 299999
			}
			f.Rows = append(f.Rows, row)
			f.Timing.Bars = append(f.Timing.Bars, [3]any{open, open + 299999, hasClose})
		}
	}
	add("forming last row", "5m", 7, "", plain(), forming(false))
	add("forming last row with its native close", "5m", 7, "", plain(), forming(true))
	return out
}

func diMomFeedCases(t *testing.T) ([]diMomWarningCase, int64) {
	t.Helper()
	t0 := rdBase()
	fx, _ := newRDFixture(t, time.Unix(t0-600, 0).UTC(), func() []feedConsumer { return diMomFeedWorkload(t, true) })
	doc, _ := fx.seal(t0)
	items := []diMomentumItem{diMomFeedItem("BTC", diMomentumFeedProfile("30m_28", "30m", 28, 18), diMomentumFeedProfile("5m_24", "5m", 24, 20)),
		diMomFeedItem("ETH", diMomentumFeedProfile("30m_28", "30m", 28, 18))}
	sealedAt := doc.snapshot().decisionCutoff()
	due := cycleMarketRequirements{Keys: []cycleMarketRequirement{{Key: feedKeyFor("BTC", "5m"), Required: 50}}}
	embedded := freezeMarketSnapshot(fx.owner, due, "eval", sealedAt, sealedAt)
	var out []diMomWarningCase
	var cutoff int64
	for _, src := range []diMomentumFrameSource{{Snapshot: doc.snapshot(), Shared: true, SharedStatus: feedFetchSealed}, {Snapshot: embedded, Owner: fx.owner}} {
		frames, cut := buildDIMomentumFrames(items, src, time.Now)
		if cutoff != 0 && cut != cutoff {
			t.Fatalf("the shared and the embedded frames need one cutoff: %d and %d", cutoff, cut)
		}
		cutoff = cut
		for key, ref := range frames {
			if ref.Provenance == "" {
				t.Fatalf("%s: %s", key.PayloadID(), ref.Reason)
			}
			period := 28
			if key.Timeframe == "5m" {
				period = 24
			}
			out = append(out, diMomWarningCase{name: ref.Provenance + " " + key.PayloadID(), tf: key.Timeframe, period: period, frame: ref.Frame, source: ref.Provenance})
		}
	}
	return out, cutoff
}

func diMomWarningsAgree(t *testing.T, cases []diMomWarningCase, cutoffMs int64, tally *diMomTally) {
	t.Helper()
	job := diMomentumJob{CutoffMs: cutoffMs, Frames: map[marketFeedKey]*diMomentumFrameRef{}}
	keys := make([]diMomentumCalcKey, len(cases))
	for i, c := range cases {
		symbol := fmt.Sprintf("C%03d", i)
		keys[i] = diMomentumCalcKey{Key: feedKeyFor(symbol, c.tf), Period: c.period}
		job.Items = append(job.Items, diMomentumItem{FeedSymbol: symbol, Profiles: []diMomentumItemProfile{{Profile: DIMomentumProfile{Timeframe: c.tf, Period: c.period}}}})
		job.Frames[keys[i].Key] = &diMomentumFrameRef{Key: keys[i].Key, Provenance: c.source, Frame: c.frame, SourceClass: diMomentumSourceEmbedded}
	}
	w := newDIMomentumWorker(diMomentumDeps{Logf: t.Logf, RunPython: diMomComparedChild(t)})
	job.Engine = diMomPython
	python := w.calculate(context.Background(), job)
	if w.children.Load() != 1 {
		t.Fatalf("Python used %d children, want 1", w.children.Load())
	}
	job.Engine = diMomGo
	got := w.calculate(context.Background(), job)
	if w.children.Load() != 1 {
		t.Fatal("the Go engine started a child")
	}
	for i, c := range cases {
		g, p := got[keys[i]], python[keys[i]]
		if diMomBits(g) != diMomBits(p) {
			t.Errorf("%s\nGo     %s\nPython %s", c.name, diMomBits(g), diMomBits(p))
		}
		if c.hold == "" && p.Reason != "" || c.hold != "" && (!strings.HasPrefix(p.Reason, "calculation hold: ") || !strings.Contains(p.Reason, c.hold)) {
			t.Errorf("%s: reason %q, want a hold that holds %q", c.name, p.Reason, c.hold)
		}
		switch {
		case p.Reason != "":
			tally.add("held")
		default:
			tally.add("calculated")
			tally.add("timeframe/" + c.tf)
			tally.add(fmt.Sprintf("period/%d", c.period))
			tally.add("source/" + c.source)
		}
	}
}

func diMomWarningEnginesAgree(t *testing.T) {
	const cutoff = int64(1_796_439_660_123)
	var tally diMomTally
	cases := diMomWarningCases(t, cutoff)
	diMomWarningsAgree(t, cases, cutoff, &tally)
	diMomWarningsAgree(t, []diMomWarningCase{{name: "no cutoff", tf: "5m", period: 7, hold: "no evaluation cutoff was captured", frame: diMomFrame("5m", cutoff, 20, diMomWalk(1, 1500, 9, 100)), source: "generated"}}, 0, &tally)
	feed, feedCutoff := diMomFeedCases(t)
	diMomWarningsAgree(t, feed, feedCutoff, &tally)
	var recorded []diMomWarningCase
	for tf, interval := range map[string]int64{"5m": 300000, "30m": 1800000} {
		bars := diMomLoadCandles(t, tf)
		last := (bars[len(bars)-1].OpenMs + interval) / 1800000 * 1800000
		for period := 2; 2*period+1 <= 60; period += 3 {
			f := marketFrame{Timing: &marketFrameTiming{Rule: marketFrameTimingRuleHyperliquid, IntervalMs: interval}}
			for _, b := range bars {
				if b.OpenMs < last {
					f.Rows = append(f.Rows, b.row())
					f.Timing.Bars = append(f.Timing.Bars, [3]any{b.OpenMs, b.CloseMs, b.HasClose})
				}
			}
			recorded = append(recorded, diMomWarningCase{name: fmt.Sprintf("recorded %s %d", tf, period), tf: tf, period: period, frame: f, source: "recorded"})
		}
		diMomWarningsAgree(t, recorded, last, &tally)
		recorded = nil
	}
	for _, want := range []string{"source/" + diMomentumProvenanceShared, "source/" + diMomentumProvenanceSnapshot, "source/" + diMomentumProvenanceOwnerCopy, "source/recorded", "period/2000", "held"} {
		if tally.counts[want] == 0 {
			t.Errorf("no comparison for %s", want)
		}
	}
	t.Logf("warning calculations compared, differences are test errors: %s", &tally)
}

type diMomMove struct{ open, adverse, favorable, close float64 }

type diMomOutcomeCase struct {
	name   string
	job    diMomentumOutcomeEnvelopeJob
	bars   []diMomentumEvidenceBar
	frame  func(f *diMomentumEnvelopeFrame)
	status string
	stop   string
	hold   string
	reason string
	steps  int
}

func diMomOutcomeCases() []diMomOutcomeCase {
	const interval = int64(300000)
	const anchor = int64(1_796_432_100_000)
	var out []diMomOutcomeCase
	price := func(direction string, move float64) float64 {
		if direction == "down" {
			return 100 - 2*move
		}
		return 100 + 2*move
	}
	path := func(direction string, moves ...diMomMove) []diMomentumEvidenceBar {
		var bars []diMomentumEvidenceBar
		for i, m := range moves {
			b := diMomentumEvidenceBar{OpenMs: anchor + int64(i+1)*interval, Open: price(direction, m.open), Close: price(direction, m.close),
				Low: price(direction, m.adverse), High: price(direction, m.favorable)}
			if direction == "up" {
				b.Low, b.High = b.High, b.Low
			}
			b.CloseMs = b.OpenMs + interval - 1
			bars = append(bars, b)
		}
		return bars
	}
	quiet := diMomMove{0, 0.25, -0.25, 0.125}
	rise := diMomMove{0, 0.75, -0.125, 0.5}
	steady := diMomMove{0.25, 0.5, 0, 0.25}
	atOpen := diMomMove{-0.5, 0, -1, -0.75}
	inside := diMomMove{0.5, 0.75, -0.5, -0.25}
	unclear := diMomMove{0, 2, -0.25, 1.75}
	stop := func(v float64) *float64 { return &v }
	for _, direction := range []string{"down", "up"} {
		add := func(name, status, stopText, hold string, steps int, moves []diMomMove, edits ...func(c *diMomOutcomeCase)) {
			c := diMomOutcomeCase{name: direction + " " + name, status: status, stop: stopText, hold: hold, steps: steps, bars: path(direction, moves...),
				job: diMomentumOutcomeEnvelopeJob{Timeframe: "5m", CutoffMs: anchor + 100*interval, IntervalMs: interval, Direction: direction,
					RuleVersion: diMomentumOutcomeRuleVersion, HorizonBars: 4, PullbackATR: 1, AnchorOpenMs: anchor, AnchorClose: 100, ATR: 2}}
			for _, e := range edits {
				e(&c)
			}
			out = append(out, c)
		}
		withStop := func(v float64) func(c *diMomOutcomeCase) {
			return func(c *diMomOutcomeCase) { c.job.StopATR = stop(v) }
		}
		next := func(bars int) string {
			return fmt.Sprintf("no verified closed bar opening at %d", anchor+int64(bars+1)*interval)
		}
		refused := func(name, reason string, edit func(c *diMomOutcomeCase)) {
			add(name, "", "", "", 0, []diMomMove{quiet}, edit, func(c *diMomOutcomeCase) { c.reason = reason })
		}
		all := []diMomMove{quiet, quiet, quiet, quiet}
		add("pullback at the open", diMomentumOutcomeResolved, "not_reached", "", 2, []diMomMove{rise, atOpen}, withStop(3))
		add("pullback inside the bar", diMomentumOutcomeResolved, "not_reached", "", 2, []diMomMove{rise, inside}, withStop(3))
		add("stop reached before the pullback", diMomentumOutcomeResolved, "reached", "", 2, []diMomMove{rise, atOpen}, withStop(0.5))
		add("stop reached at the open", diMomentumOutcomeExpired, "reached", "", 4, []diMomMove{{0.625, 0.75, 0.5, 0.625}, steady, steady, steady}, withStop(0.625))
		add("stop order unclear", diMomentumOutcomeResolved, "unknown order_ambiguous", "", 1, []diMomMove{{}, inside}, withStop(0.625), func(c *diMomOutcomeCase) {
			c.bars = c.bars[1:]
			c.job.Cursor = diMomentumOutcomeCursor{BarsDone: 1, Running: 0.75, LastOpenMs: anchor + interval, LastBarSHA256: "x", EvidenceSHA: "y"}
		})
		add("horizon", diMomentumOutcomeExpired, "not_reached", "", 4, all, withStop(3))
		add("horizon with a reached stop", diMomentumOutcomeExpired, "reached", "", 4, []diMomMove{rise, steady, steady, steady}, withStop(0.5))
		add("unclear order", diMomentumOutcomeAmbiguous, "unknown order_ambiguous", "", 1, []diMomMove{unclear}, withStop(3))
		add("unclear order after a reached stop", diMomentumOutcomeAmbiguous, "reached", "", 2, []diMomMove{rise, unclear}, withStop(0.5))
		add("unclear order, no stop", diMomentumOutcomeAmbiguous, "unknown no_recorded_stop", "", 1, []diMomMove{unclear})
		add("no recorded stop", diMomentumOutcomeExpired, "unknown no_recorded_stop", "", 4, all)
		add("omitted stop", diMomentumOutcomeResolved, "unknown the stop distance is not positive", "", 2, []diMomMove{rise, inside}, func(c *diMomOutcomeCase) {
			c.job.StopOmitted = "the stop distance is not positive"
		})
		add("repeated equal bars", "", "", next(2), 2, all[:2], func(c *diMomOutcomeCase) { c.bars = append(c.bars, c.bars...) })
		add("conflicting copies", "", "", "conflicting copies of the bar opening at", 0, all[:2], func(c *diMomOutcomeCase) {
			other := c.bars[1]
			other.Close += 0.25
			c.bars = append(c.bars, other)
		})
		add("changed consumed bar", "", "", "the consumed bar opening at", 0, all[:2], func(c *diMomOutcomeCase) {
			c.job.Cursor = diMomentumOutcomeCursor{BarsDone: 1, Running: 0.25, LastOpenMs: anchor + interval, LastBarSHA256: "x", EvidenceSHA: "y"}
		})
		add("invalid bar", "", "", "is invalid", 1, all[:3], func(c *diMomOutcomeCase) { c.bars[1].Close = c.bars[1].High * 2 })
		add("negative zero price", "", "", "is invalid", 1, all[:3], func(c *diMomOutcomeCase) { c.bars[1].Low = math.Copysign(0, -1) })
		add("missing next bar", "", "", next(1), 1, all[:3], func(c *diMomOutcomeCase) { c.bars = append(c.bars[:1:1], c.bars[2]) })
		add("no closed bar at the cutoff", "", "", next(1), 1, all[:2], func(c *diMomOutcomeCase) { c.job.CutoffMs = anchor + 3*interval - 1 })
		add("bar with no native close", "", "", next(1), 1, all[:3], func(c *diMomOutcomeCase) {
			c.frame = func(f *diMomentumEnvelopeFrame) {
				f.Timing.Bars[1][2] = false
				f.Rows[1][0] = float64(f.Timing.Bars[1][0].(int64))
			}
		})
		add("cursor at the horizon", "", "", "the cursor is already at the horizon", 0, all[:1], func(c *diMomOutcomeCase) {
			c.job.Cursor = diMomentumOutcomeCursor{BarsDone: 4, Running: 0.25, LastOpenMs: anchor + 4*interval, LastBarSHA256: "x", EvidenceSHA: "y"}
		})
		add("zero ATR", "", "", "the anchor close or ATR is not finite and positive", 0, all, func(c *diMomOutcomeCase) { c.job.ATR = 0 })
		add("negative anchor", "", "", "the anchor close or ATR is not finite and positive", 0, all, func(c *diMomOutcomeCase) { c.job.AnchorClose = -1 })
		add("negative zero running value", "", "", next(2), 2, all[:2], func(c *diMomOutcomeCase) { c.job.Cursor.Running = math.Copysign(0, -1) })
		add("small prices", "", "", next(2), 2, nil, func(c *diMomOutcomeCase) {
			c.job.AnchorClose, c.job.ATR = 0.00012, 0.00005
			c.bars = []diMomentumEvidenceBar{{anchor + interval, anchor + 2*interval - 1, 0.00012, 0.00013, 0.00011, 0.000125}, {anchor + 2*interval, anchor + 3*interval - 1, 0.0001, 0.00012, 1e-4, 1.1e-4}}
		})
		add("price text with an exponent", "", "", next(1), 1, nil, func(c *diMomOutcomeCase) {
			c.job.PullbackATR = 1000
			c.bars = []diMomentumEvidenceBar{{anchor + interval, anchor + 2*interval - 1, 100, 101.5, 1e-05, 100}}
		})
		refused("unknown timeframe", "timeframe '7m' has no supported", func(c *diMomOutcomeCase) { c.job.Timeframe = "7m" })
		refused("other interval", "outcome step failed: interval_ms does not match the timeframe", func(c *diMomOutcomeCase) { c.job.IntervalMs = 60000 })
		refused("other direction", "outcome step failed: direction is not down or up", func(c *diMomOutcomeCase) { c.job.Direction = "long" })
		refused("other rule", "outcome step failed: rule_version must be 'di_momentum_reach.v1'", func(c *diMomOutcomeCase) { c.job.RuleVersion = "di_momentum_reach.v2" })
		refused("no horizon", "outcome step failed: horizon_bars or pullback_atr is not positive", func(c *diMomOutcomeCase) { c.job.HorizonBars = 0 })
		refused("no pullback", "outcome step failed: horizon_bars or pullback_atr is not positive", func(c *diMomOutcomeCase) { c.job.PullbackATR = math.Copysign(0, -1) })
		refused("no stop distance", "outcome step failed: stop_atr is not positive", withStop(0))
		refused("negative cursor", "outcome step failed: cursor.bars_done is negative", func(c *diMomOutcomeCase) { c.job.Cursor.BarsDone = -1 })
		refused("no timing", "carries no per-row timing", func(c *diMomOutcomeCase) { c.frame = func(f *diMomentumEnvelopeFrame) { f.Timing = nil } })
		refused("other row time", "contradicts its timing", func(c *diMomOutcomeCase) { c.frame = func(f *diMomentumEnvelopeFrame) { f.Rows[0][0]++ } })
		refused("other close time", "which contradicts the 300000 ms interval", func(c *diMomOutcomeCase) { c.bars[0].CloseMs++ })
	}
	rng := rand.New(rand.NewSource(7))
	for i := range 150 {
		direction, name := "down", "down"
		if i%2 == 1 {
			direction, name = "up", "up"
		}
		c := diMomOutcomeCase{name: fmt.Sprintf("random %s %d", name, i), status: "any", job: diMomentumOutcomeEnvelopeJob{Timeframe: "5m", CutoffMs: anchor + 100*interval, IntervalMs: interval,
			Direction: direction, RuleVersion: diMomentumOutcomeRuleVersion, HorizonBars: 3 + rng.Intn(12), PullbackATR: 0.3 + 2*rng.Float64(), AnchorOpenMs: anchor}}
		if i%3 != 0 {
			c.job.StopATR = stop(0.1 + 2*rng.Float64())
		}
		base := []float64{1500, 0.00007, 64000, 3.3}[i%4]
		walk := diMomWalk(int64(1000+i), base, base/200, []float64{100, 1e10, 1, 1e16}[i%4])
		c.job.AnchorClose, c.job.ATR = walk(0).Close, base/100*(0.5+rng.Float64())
		for k := range 2 + rng.Intn(14) {
			r, open := walk(0), anchor+int64(k+1)*interval
			c.bars = append(c.bars, diMomentumEvidenceBar{open, open + interval - 1, r.Open, r.High, r.Low, r.Close})
		}
		out = append(out, c)
	}
	return out
}

func diMomOutcomeEnginesAgree(t *testing.T) {
	diMomRepoRoot(t)
	cases := diMomOutcomeCases()
	jobs := make([]diMomentumOutcomeEnvelopeJob, len(cases))
	frames := map[string]diMomentumEnvelopeFrame{}
	for i, c := range cases {
		id := fmt.Sprintf("o%d", i)
		c.job.ID, c.job.Frame = id, id
		f := diMomentumOutcomeFrame(c.bars, c.job.IntervalMs)
		if c.job.Timeframe == "5m" && c.job.IntervalMs != 300000 {
			f = diMomentumOutcomeFrame(c.bars, 300000)
		}
		if c.frame != nil {
			c.frame(&f)
		}
		jobs[i], frames[id] = c.job, f
	}
	lane := newDIMomentumOutcomeLane(nil, nil, nil, DIMomentumOutcomeConfig{}, t.Logf)
	run := func(engine diMomentumEngineSelection, jobs []diMomentumOutcomeEnvelopeJob) map[string]diMomentumOutcomeChildResult {
		t.Helper()
		results, failures, err := lane.calculate(context.Background(), engine, jobs, frames, time.Now().Add(time.Minute))
		if err != nil || len(failures) != 0 || len(results) != len(jobs) {
			t.Fatalf("%s: %d results for %d jobs, failures %v, error %v", engine.Mode, len(results), len(jobs), failures, err)
		}
		return results
	}
	var tally diMomTally
	agree := func(name string, j diMomentumOutcomeEnvelopeJob, g, p diMomentumOutcomeChildResult) {
		t.Helper()
		if diMomBits(g) != diMomBits(p) {
			t.Errorf("%s\nGo     %s\nPython %s", name, diMomBits(g), diMomBits(p))
		}
		diMomTallyOutcome(&tally, j.Direction, p)
	}
	python, got := run(diMomPython, jobs), run(diMomGo, jobs)
	for i, c := range cases {
		p := python[jobs[i].ID]
		agree(c.name, jobs[i], got[jobs[i].ID], p)
		if c.status == "any" {
			continue
		}
		status, stop := "", ""
		if p.Terminal != nil {
			status, stop = p.Terminal.Status, strings.TrimSpace(p.Terminal.StopResult+" "+p.Terminal.StopReason)
		}
		if status != c.status || stop != c.stop || p.Advanced != c.steps || p.OK != (c.reason == "") || !strings.Contains(p.Hold, c.hold) || c.hold == "" && p.Hold != "" || !strings.Contains(p.Reason, c.reason) {
			t.Errorf("%s: %s, want status %q, stop %q, hold %q, reason %q after %d steps", c.name, diMomBits(p), c.status, c.stop, c.hold, c.reason, c.steps)
		}
	}
	for round := 1; round <= 3; round++ {
		var rest []diMomentumOutcomeEnvelopeJob
		for i, c := range cases {
			if c.status != "any" {
				continue
			}
			j := jobs[i]
			j.CutoffMs = j.AnchorOpenMs + int64(1+round*3)*j.IntervalMs
			if round > 1 {
				prior := python[j.ID]
				if prior.Terminal != nil {
					continue
				}
				j.Cursor = prior.Cursor
			}
			rest = append(rest, j)
		}
		python, got = run(diMomPython, rest), run(diMomGo, rest)
		for _, j := range rest {
			agree(fmt.Sprintf("%s resumed in round %d", j.ID, round), j, got[j.ID], python[j.ID])
		}
	}
	for _, want := range []string{"resolved", "expired", "ambiguous", "pending", "refused"} {
		if tally.counts["status/"+want] == 0 {
			t.Errorf("no comparison ended %s", want)
		}
	}
	t.Logf("outcome rows and steps compared, differences are test errors: %s", &tally)
	t.Log("path_incomplete is not reachable in a calculation: an ambiguous bar gives order_ambiguous first, in both engines; the scheduler gives path_incomplete to an incomplete row")

	tiny := jobs[slices.IndexFunc(cases, func(c diMomOutcomeCase) bool { return c.name == "down stop reached at the open" })]
	tiny.ATR = 1e-310
	pair := []diMomentumOutcomeEnvelopeJob{tiny, jobs[1]}
	if _, _, err := lane.calculate(context.Background(), diMomPython, pair, frames, time.Now().Add(time.Minute)); err == nil {
		t.Error("Python must refuse its whole answer when one value is infinite")
	}
	isolated := run(diMomGo, pair)
	row := diMomentumOutcomeRow{RuleVersion: tiny.RuleVersion, HorizonBars: tiny.HorizonBars, AnchorOpenMs: tiny.AnchorOpenMs, IntervalMs: tiny.IntervalMs}
	if why := diMomentumValidateOutcomeResult(row, isolated[tiny.ID]); why != "running excursion is not finite" {
		t.Errorf("the infinite Go result must be refused, got %q from %s", why, diMomBits(isolated[tiny.ID]))
	}
	if why := diMomentumValidateOutcomeResult(row, isolated[jobs[1].ID]); why != "" {
		t.Errorf("the other Go row must stay valid: %s", why)
	}
}

func diMomPublish(t *testing.T, cfg *Config) {
	t.Helper()
	t.Cleanup(func() { diMomentumEngineState.Store(nil) })
	diMomentumEngineState.Store(nil)
	publishDIMomentumEngine(cfg)
}

func diMomReload(t *testing.T, cfg *Config, state *AppState, mu *sync.RWMutex, rt *diMomentumRuntime, edit func(next *Config)) {
	t.Helper()
	next := *cfg
	next.Strategies = append([]StrategyConfig(nil), cfg.Strategies...)
	edit(&next)
	mu.Lock()
	defer mu.Unlock()
	if _, err := applyHotReloadConfig(cfg, &next, state, nil, nil); err != nil {
		t.Fatal(err)
	}
	rt.reloadLocked(cfg)
	publishDIMomentumEngine(cfg)
}

func diMomUseEngine(engine string) func(next *Config) {
	return func(next *Config) { next.SupportJobs = &SupportJobsConfig{DIMomentum: engine} }
}

type diMomEngineRig struct {
	h  *diMomHarness
	rt *diMomentumRuntime
}

func newDIMomEngineRig(t *testing.T, strategies ...StrategyConfig) *diMomEngineRig {
	db, tg := diMomBackends()
	h := newDIMomHarness(t, strategies, db, tg)
	h.cfg.Discord = DiscordConfig{DMChannels: map[string]string{"hyperliquid": diMomDiscordOwner}}
	h.worker.deps.Notifier.ReloadConfig(h.cfg)
	diMomPublish(t, h.cfg)
	h.cycle(diMomCutoff(h.fx.bars["5m"], 70))
	for _, sc := range strategies {
		h.setPosition(sc.ID, &Position{TradePositionID: sc.ID + "-1", Side: "long", Quantity: 1, AvgCost: 1500, OpenedAt: time.UnixMilli(diMomCutoff(h.fx.bars["5m"], 70)).UTC()})
	}
	return &diMomEngineRig{h: h, rt: &diMomentumRuntime{registry: h.registry, worker: h.worker, views: h.views}}
}

func (r *diMomEngineRig) dispatch(bar int) {
	r.h.t.Helper()
	cut := diMomCutoff(r.h.fx.bars["5m"], bar)
	r.h.now = time.UnixMilli(cut + 1000).UTC()
	evaluated := map[string]bool{}
	for _, sc := range r.h.cfg.Strategies {
		evaluated[sc.ID] = true
	}
	r.h.mu.Lock()
	items := r.rt.captureLocked(r.h.cfg, r.h.state, evaluated, map[string]float64{"ETH": 1500}, nil)
	r.h.mu.Unlock()
	r.rt.dispatch(bar, items, diMomentumFrameSource{Snapshot: r.h.fx.snapshot(cut, "ETH")})
}

func (r *diMomEngineRig) run(ctx context.Context) {
	r.h.t.Helper()
	select {
	case job := <-r.h.worker.queue:
		r.h.worker.process(ctx, job)
	default:
		r.h.t.Fatal("no batch is queued")
	}
	r.h.waitSettled()
}

func (r *diMomEngineRig) expect(what string, children, sends int) {
	r.h.t.Helper()
	ds, _ := r.h.discord.snapshot()
	if got := int(r.h.worker.children.Load()); got != children || len(ds) != sends {
		r.h.t.Errorf("%s: %d children and %d sends, want %d and %d\n%s", what, got, len(ds), children, sends, strings.Join(r.h.logs, "\n"))
	}
}

func diMomQueuedEngine(t *testing.T) {
	r := newDIMomEngineRig(t, diMomStrategy("hl-live", "live", "", diMomProfile5m))
	reload := func(edit func(next *Config)) { diMomReload(t, r.h.cfg, r.h.state, &r.h.mu, r.rt, edit) }
	ctx := context.Background()

	r.dispatch(76)
	reload(diMomUseEngine(supportJobEngineGo))
	r.run(ctx)
	r.expect("a batch queued on Python", 1, 0)
	r.dispatch(77)
	reload(diMomUseEngine(supportJobEnginePython))
	r.run(ctx)
	r.expect("a batch queued on Go warns once", 1, 1)
	epoch, _ := r.h.registry.lookup(diMomentumProfileKey{StrategyID: "hl-live", Profile: "5m_24"})
	r.dispatch(78)
	r.run(ctx)
	r.expect("the next batch uses Python and repeats nothing", 2, 1)
	reload(diMomUseEngine(supportJobEngineGo))
	r.dispatch(79)
	r.run(ctx)
	r.expect("an engine change alone repeats nothing", 2, 1)
	if now, _ := r.h.registry.lookup(diMomentumProfileKey{StrategyID: "hl-live", Profile: "5m_24"}); now.Epoch != epoch.Epoch {
		t.Errorf("an engine change moved the profile epoch from %d to %d", epoch.Epoch, now.Epoch)
	}
	live := diMomentumRawFile(t, r.h.cfg.DBFile)
	if n := diMomentumCount(t, live, `SELECT COUNT(*) FROM di_momentum_activations`); n != 1 {
		t.Errorf("an engine change must keep the one activation, got %d", n)
	}

	r.dispatch(80)
	reload(func(next *Config) {
		next.SupportJobs = nil
		next.Strategies[0].DIMomentumAlert = &DIMomentumAlertConfig{Enabled: true, Profiles: []DIMomentumProfile{{Name: "5m_24", Timeframe: "5m", Period: 24, ADXThreshold: diMomThreshold(19)}}}
	})
	r.run(ctx)
	if _, ok := r.h.view("hl-live", "5m_24"); ok {
		t.Error("a batch of the old profile published a view after the reload")
	}
	r.expect("the old batch of an engine and profile change", 2, 1)
	r.dispatch(81)
	r.run(ctx)
	r.expect("the new profile seeds silently on the default engine", 3, 1)
	if sel := currentDIMomentumEngine(); sel.useGo() || sel.Explicit || sel.Generation != 5 {
		t.Errorf("the running selection is %+v", sel)
	}
}

func diMomGoWarningFailures(t *testing.T) {
	r := newDIMomEngineRig(t, diMomStrategy("hl-a", "live", "", diMomProfile5m), diMomStrategy("hl-b", "live", "", diMomProfile30m))
	r.h.worker.deps.RunPython = func(context.Context, []byte) ([]byte, error) {
		t.Error("the Go engine started a child")
		return nil, context.Canceled
	}
	diMomReload(t, r.h.cfg, r.h.state, &r.h.mu, r.rt, diMomUseEngine(supportJobEngineGo))
	reason := func(id, profile string) string {
		v, _ := r.h.view(id, profile)
		return v.State + ": " + v.Reason
	}
	onCall := func(n int, act func()) {
		calls := 0
		r.h.worker.deps.Hook = func(stage string, _ diMomentumProfileKey) {
			if stage == "calculation" {
				if calls++; calls == n {
					act()
				}
			}
		}
	}

	onCall(1, func() { panic("injected") })
	r.dispatch(77)
	r.run(context.Background())
	if got := reason("hl-a", "5m_24"); got != "unavailable: calculation failed: panic: injected" {
		t.Errorf("the failed calculation: %s", got)
	}
	if v, ok := r.h.view("hl-b", "30m_28"); !ok || v.ADX == nil {
		t.Errorf("the other calculation must continue: %+v", v)
	}
	if r.h.logged("the Go calculation of warning j0 (5m, period 24) stopped by a panic (injected)") != 1 {
		t.Errorf("the panic is not logged: %v", r.h.logs)
	}
	r.expect("a panic", 0, 0)

	for _, stop := range []struct {
		name string
		ctx  func() context.Context
		want string
	}{
		{"cancellation after the last calculation", func() context.Context {
			ctx, cancel := context.WithCancel(context.Background())
			onCall(2, cancel)
			return ctx
		}, "unavailable: calculation stopped: context canceled"},
		{"an elapsed limit", func() context.Context {
			ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
			t.Cleanup(cancel)
			onCall(1, func() { t.Error("a batch out of time was calculated") })
			return ctx
		}, "unavailable: calculation stopped: context deadline exceeded"},
	} {
		r.dispatch(77)
		r.run(stop.ctx())
		if a, b := reason("hl-a", "5m_24"), reason("hl-b", "30m_28"); a != stop.want || b != stop.want {
			t.Errorf("%s: %s and %s", stop.name, a, b)
		}
		r.expect(stop.name, 0, 0)
	}

	r.h.worker.deps.Hook = nil
	r.dispatch(77)
	r.run(context.Background())
	r.expect("recovery", 0, 1)

	entered, release := make(chan struct{}), make(chan struct{})
	onCall(1, func() { close(entered); <-release })
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	r.dispatch(78)
	go func() { r.h.worker.run(ctx); close(stopped) }()
	<-entered
	started := time.Now()
	r.dispatch(79)
	r.dispatch(80)
	if n := r.h.worker.overloads.Load(); n != 1 {
		t.Errorf("one running and one queued batch must drop the third one, got %d drops", n)
	}
	if !r.h.mu.TryLock() {
		t.Error("the running calculation holds the state lock")
	} else {
		r.h.mu.Unlock()
	}
	for part, err := range r.h.store.SaveAllCycle(r.h.state, nil) {
		if err != nil {
			t.Errorf("the trading save of %s failed: %v", part, err)
		}
	}
	if waited := time.Since(started); waited > 5*time.Second {
		t.Errorf("the cycle waited %s for the advisory work", waited)
	}
	close(release)
	alertWait(t, "the queued batch", func() bool {
		v, ok := r.h.view("hl-a", "5m_24")
		return ok && v.BarOpenMs == r.h.fx.bars["5m"][79].OpenMs
	})
	cancel()
	<-stopped
	r.h.waitSettled()
	r.expect("after the overload", 0, 1)
}

func diMomWarningLimits(t *testing.T) {
	diMomRepoRoot(t)
	const cutoff = int64(1_796_439_660_123)
	key := feedKeyFor("ETH", "5m")
	batch := func(rows, periods int) diMomentumJob {
		job := diMomentumJob{CutoffMs: cutoff, Items: []diMomentumItem{{FeedSymbol: "ETH"}},
			Frames: map[marketFeedKey]*diMomentumFrameRef{key: {Key: key, Provenance: diMomentumProvenanceSnapshot, Frame: diMomFrame("5m", cutoff, rows, diMomWalk(1, 1500, 9, 100))}}}
		for p := range periods {
			job.Items[0].Profiles = append(job.Items[0].Profiles, diMomentumItemProfile{Profile: DIMomentumProfile{Timeframe: "5m", Period: 2 + p}})
		}
		return job
	}
	for want, job := range map[string]diMomentumJob{"input has 257 jobs, above 256": batch(15, 257), "input is larger than the limit": batch(110000, 1)} {
		for _, engine := range []diMomentumEngineSelection{diMomPython, diMomGo} {
			w := newDIMomentumWorker(diMomentumDeps{Logf: t.Logf, Hook: func(stage string, _ diMomentumProfileKey) {
				if stage == "calculation" {
					t.Errorf("%s: an input above the limit was calculated", want)
				}
			}})
			job.Engine = engine
			for ck, calc := range w.calculate(context.Background(), job) {
				if !strings.Contains(calc.Reason, want) {
					t.Fatalf("%s period %d: %q, want %q", engine.Mode, ck.Period, calc.Reason, want)
				}
			}
		}
	}
}

func diMomOneRowThroughBothEngines(t *testing.T) {
	diMomRepoRoot(t)
	const interval = int64(300000)
	run := func(engines [4]string) string {
		r := newDIMomOutcomeBoundRig(t)
		r.lane.childRun = diMomComparedChild(t)
		diMomPublish(t, r.cfg)
		state, mu, rt := NewAppState(), &sync.RWMutex{}, &diMomentumRuntime{registry: newDIMomentumRegistry(r.cfg), views: newDIMomentumViewStore(), gate: r.lane.gate}
		sk := diMomentumSeriesKey{feedKeyFor("ETH", "5m"), diMomentumSourceEmbedded}
		id := r.reserve(sk)
		children := int64(0)
		for phase, engine := range engines {
			diMomReload(t, r.cfg, state, mu, rt, diMomUseEngine(engine))
			if phase == 3 {
				lane := r.lane
				r.evd = newDIMomentumOutcomeEvidence(func(string, ...any) {})
				r.lane = newDIMomentumOutcomeLane(newDIMomentumStore(openSplitStore(t, r.cfg)), r.evd, newDIMomentumOutcomeGate(r.cfg), *diMomOutcomePolicy, lane.logf)
				r.lane.childRun = lane.childRun
			}
			closed := 3 * (phase + 1)
			cutoff := r.bar + int64(closed+1)*interval
			r.at(cutoff)
			walk := diMomWalk(11, 1500, 1.5, 100)
			var bars []feedBar
			for k := range closed {
				row, open := walk(k), r.bar+int64(k+1)*interval
				bars = append(bars, feedBar{OpenMs: open, CloseMs: open + interval - 1, HasClose: true, Open: row.Open, High: row.High, Low: row.Low, Close: row.Close})
			}
			r.lane.pass(context.Background())
			r.evd.observe(diMomentumPublication{Snapshot: &marketSnapshot{SealedAt: time.UnixMilli(cutoff).UTC(), keys: map[marketFeedKey]*marketSnapshotKey{
				sk.Key: {Key: sk.Key, IntervalMs: interval, Bars: bars, Readiness: feedKeyReadiness{Key: sk.Key, Ready: true}}}}})
			before := r.lane.childCalls.Load()
			st := r.lane.pass(context.Background())
			if st.Advanced+st.Finalized != 1 {
				t.Fatalf("phase %d on %s must write once: %+v", phase, engine, st)
			}
			if used := r.lane.childCalls.Load() - before; (used == 1) != (engine == supportJobEnginePython) {
				t.Errorf("phase %d on %s used %d children", phase, engine, used)
			}
			children += r.lane.childCalls.Load() - before
		}
		t.Logf("%v: %d children, row %s", engines, children, r.storedRow(id))
		return r.storedRow(id)
	}
	python := run([4]string{"python", "python", "python", "python"})
	if !strings.Contains(python, "|expired|") || !strings.HasSuffix(python, "|12|4") {
		t.Errorf("the reference row must end at its horizon after 4 writes: %s", python)
	}
	for _, engines := range [][4]string{{"go", "go", "go", "go"}, {"python", "go", "python", "python"}} {
		if got := run(engines); got != python {
			t.Errorf("%v\ngot    %s\nPython %s", engines, got, python)
		}
	}
}
