package main

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

func diMomFeedWorkload(t *testing.T, enabled bool) []feedConsumer {
	t.Helper()
	consumers := rdWorkload(t, false)
	if !enabled {
		return consumers
	}
	var live []StrategyConfig
	for _, coin := range rdCoins {
		for _, tf := range []string{"5m", "15m"} {
			sc := rdStrategy("live-"+coin+"-"+tf, map[string]string{"5m": "sma_crossover", "15m": "rsi"}[tf], coin, tf, 300, false, false, true)
			sc.DIMomentumAlert = &DIMomentumAlertConfig{Enabled: true, Profiles: []DIMomentumProfile{diMomentumFeedProfile("5m_24", "5m", 24, 20), diMomentumFeedProfile("30m_28", "30m", 28, 18)}}
			live = append(live, sc)
		}
	}
	consumers[0] = rdConsumer(t, "/live.json", live)
	return consumers
}

func diMomentumFeedProfile(name, tf string, period int, adx float64) DIMomentumProfile {
	return DIMomentumProfile{Name: name, Timeframe: tf, Period: period, ADXThreshold: &adx}
}

func diMomFeedItem(symbol string, profiles ...DIMomentumProfile) diMomentumItem {
	it := diMomentumItem{StrategyID: "s-" + symbol, FeedSymbol: symbol, Symbol: symbol, Position: diMomentumPositionCopy{PositionID: "p", Side: "long", Quantity: 1}}
	for _, p := range profiles {
		it.Profiles = append(it.Profiles, diMomentumItemProfile{Profile: p, Digest: p.digest()})
	}
	return it
}

func TestDIMomentumFeedDemandAndProvenance(t *testing.T) {
	t0 := rdBase()
	type sealRun struct {
		keys      map[string]int
		requests  int
		readiness []any
	}
	deadlines := []int64{t0, t0 + 75, t0 + 300}
	runSeals := func(f *rdFixture) ([]sealRun, *feedSealDoc) {
		var out []sealRun
		var last *feedSealDoc
		for _, d := range deadlines {
			doc, reqs := f.seal(d)
			r := sealRun{keys: rdCandleKeys(reqs), requests: len(reqs)}
			for _, k := range doc.Keys {
				r.readiness = append(r.readiness, k.Readiness)
			}
			out = append(out, r)
			last = doc
		}
		return out, last
	}
	plain, advisory := diMomFeedWorkload(t, false), diMomFeedWorkload(t, true)
	for i := range plain {
		if !reflect.DeepEqual(plain[i].Req, advisory[i].Req) || !reflect.DeepEqual(plain[i].Cadences, advisory[i].Cadences) {
			t.Fatalf("consumer %s: enabling the advisory changed mandatory demand, lookback or cadence", plain[i].Path)
		}
	}
	if !reflect.DeepEqual(unionFeedRequirements(diMomFeedWorkload(t, false)), unionFeedRequirements(diMomFeedWorkload(t, true))) {
		t.Fatal("enabling the advisory changed the feed union")
	}
	off, _ := newRDFixture(t, time.Unix(t0-600, 0).UTC(), func() []feedConsumer { return diMomFeedWorkload(t, false) })
	offRuns, _ := runSeals(off)
	on, _ := newRDFixture(t, time.Unix(t0-600, 0).UTC(), func() []feedConsumer { return diMomFeedWorkload(t, true) })
	onRuns, onDoc := runSeals(on)
	if !reflect.DeepEqual(offRuns, onRuns) {
		t.Fatalf("enabled and disabled runs differ in venue requests or readiness:\noff=%+v\non=%+v", offRuns, onRuns)
	}

	snap := onDoc.snapshot()
	items := []diMomentumItem{
		diMomFeedItem("BTC", diMomentumFeedProfile("30m_28", "30m", 28, 18)),
		diMomFeedItem("ETH", diMomentumFeedProfile("3m_24", "3m", 24, 20)),
		diMomFeedItem("SOL", diMomentumFeedProfile("30m_28", "30m", 28, 18)),
		diMomFeedItem("BNB", diMomentumFeedProfile("30m_28", "30m", 28, 18)),
	}
	snap.keys[feedKeyFor("SOL", "30m")].FilledFrom = "backup"
	bnb := *snap.keys[feedKeyFor("BNB", "30m")]
	bnb.Readiness.Ready = false
	snap.keys[feedKeyFor("BNB", "30m")] = &bnb
	mark := on.venue.mark()
	frames, cutoff := buildDIMomentumFrames(items, diMomentumFrameSource{Snapshot: snap, Shared: true, SharedStatus: feedFetchSealed}, time.Now)
	if on.venue.mark() != mark {
		t.Fatal("building advisory frames from a seal made a venue request")
	}
	if cutoff != snap.decisionCutoff().UnixMilli() {
		t.Fatalf("cutoff %d is not the seal's decision cutoff", cutoff)
	}
	if f := frames[feedKeyFor("BTC", "30m")]; f.Provenance != diMomentumProvenanceShared || f.Frame.Timing == nil || len(f.Frame.Rows) != diMomentumRequiredRows(28)+1 {
		t.Fatalf("complete shared seal: want a timed shared_seal frame, got %+v", f.Reason)
	}
	if f := frames[feedKeyFor("ETH", "3m")]; f.Provenance != "" || !strings.Contains(f.Reason, "does not cover") {
		t.Fatalf("missing optional coverage: want unavailable, got %q %q", f.Provenance, f.Reason)
	}
	if f := frames[feedKeyFor("SOL", "30m")]; f.Provenance != "" || !strings.HasPrefix(f.Reason, "backup_fill_excluded") {
		t.Fatalf("per-key backup fill: want excluded, got %q %q", f.Provenance, f.Reason)
	}
	if f := frames[feedKeyFor("BNB", "30m")]; f.Provenance != "" {
		t.Fatalf("incomplete seal key: want unavailable, got %q", f.Provenance)
	}
	degraded, _ := buildDIMomentumFrames(items[:1], diMomentumFrameSource{Snapshot: snap, Shared: true, SharedStatus: feedFetchDegraded}, time.Now)
	if f := degraded[feedKeyFor("BTC", "30m")]; f.Provenance != "" {
		t.Fatal("a degraded shared fetch must not serve the advisory")
	}

	due := cycleMarketRequirements{Keys: []cycleMarketRequirement{{Key: feedKeyFor("BTC", "5m"), Required: 50}}}
	mark = on.venue.mark()
	sealedAt := on.clock.Now()
	embedded := freezeMarketSnapshot(on.owner, due, "eval", sealedAt, sealedAt)
	if _, ok := embedded.keys[feedKeyFor("BTC", "30m")]; ok {
		t.Fatal("the embedded cycle seal must hold only the due keys")
	}
	eItems := []diMomentumItem{
		diMomFeedItem("BTC", diMomentumFeedProfile("5m_24", "5m", 24, 20), diMomentumFeedProfile("30m_28", "30m", 28, 18)),
		diMomFeedItem("ETH", diMomentumFeedProfile("3m_24", "3m", 24, 20)),
	}
	eFrames, _ := buildDIMomentumFrames(eItems, diMomentumFrameSource{Snapshot: embedded, Owner: on.owner}, time.Now)
	if f := eFrames[feedKeyFor("BTC", "5m")]; f.Provenance != diMomentumProvenanceSnapshot {
		t.Fatalf("a due key comes from the cycle snapshot, got %q %q", f.Provenance, f.Reason)
	}
	copyRef := eFrames[feedKeyFor("BTC", "30m")]
	if copyRef.Provenance != diMomentumProvenanceOwnerCopy || copyRef.Frame.Timing == nil {
		t.Fatalf("an independently maintained ready key comes from a bounded owner copy, got %q %q", copyRef.Provenance, copyRef.Reason)
	}
	interval, _ := hlCandleIntervalMs("30m")
	for _, b := range copyRef.Frame.Timing.Bars {
		if b[0].(int64)+interval > embedded.decisionCutoff().UnixMilli() {
			t.Fatal("the owner copy holds a bar that closes after the cycle cutoff")
		}
	}
	if f := eFrames[feedKeyFor("ETH", "3m")]; f.Provenance != "" || !strings.HasPrefix(f.Reason, "untracked") {
		t.Fatalf("an untracked key reports unavailable, got %q %q", f.Provenance, f.Reason)
	}
	on.owner.feedMu.Lock()
	busy, _ := buildDIMomentumFrames(eItems[:1], diMomentumFrameSource{Snapshot: embedded, Owner: on.owner}, time.Now)
	on.owner.feedMu.Unlock()
	if f := busy[feedKeyFor("BTC", "30m")]; f.Reason != "feed_busy" {
		t.Fatalf("a held feed lock: want feed_busy with no wait, got %q", f.Reason)
	}
	stale := *embedded
	stale.ConfigGeneration++
	genFrames, _ := buildDIMomentumFrames(eItems[:1], diMomentumFrameSource{Snapshot: &stale, Owner: on.owner}, time.Now)
	if f := genFrames[feedKeyFor("BTC", "30m")]; f.Reason != "generation_changed" {
		t.Fatalf("an owner generation change: want generation_changed, got %q", f.Reason)
	}
	if on.venue.mark() != mark {
		t.Fatal("owner copies made a venue request")
	}

	w := newDIMomentumWorker(diMomentumDeps{Logf: func(string, ...any) {}})
	if !w.enqueue(diMomentumJob{Cycle: 1}) || w.enqueue(diMomentumJob{Cycle: 2}) || w.overloads.Load() != 1 {
		t.Fatal("a full advisory queue must drop the new job without blocking")
	}
}
