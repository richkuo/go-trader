package main

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestDIMomentumOutcomeFeedDemandAndEvidence(t *testing.T) {
	t0 := rdBase()
	plain, advisory := diMomFeedWorkload(t, true), diMomFeedWorkload(t, true)
	cfgOn := &Config{MarketFeed: marketFeedWebsocket, DIMomentumOutcome: diMomOutcomePolicy, Strategies: diMomentumTestConfig(t).Strategies}
	cfgOff := &Config{MarketFeed: marketFeedWebsocket, Strategies: cfgOn.Strategies}
	reqOn, errOn := deriveFeedRequirements(cfgOn)
	reqOff, errOff := deriveFeedRequirements(cfgOff)
	if errOn != nil || errOff != nil || !reflect.DeepEqual(reqOn, reqOff) {
		t.Fatalf("the outcome policy must not change feed requirements: %v %v", errOn, errOff)
	}
	changedPolicy := *cfgOn
	changedPolicy.DIMomentumOutcome = &DIMomentumOutcomeConfig{HorizonBars: 24, PullbackATR: 1, RetentionDays: 30}
	for _, next := range []*Config{cfgOff, &changedPolicy} {
		if err := validateHotReloadCompatible(cfgOn, next); err == nil || !strings.Contains(err.Error(), "di_momentum_outcome changed") || !strings.Contains(err.Error(), "restart required") {
			t.Fatalf("a SIGHUP that changes di_momentum_outcome must be refused as restart-required, got %v", err)
		}
	}
	if !reflect.DeepEqual(unionFeedRequirements(plain), unionFeedRequirements(advisory)) {
		t.Fatal("the feed union changed")
	}
	f, _ := newRDFixture(t, time.Unix(t0-600, 0).UTC(), func() []feedConsumer { return diMomFeedWorkload(t, true) })
	var reqCounts []int
	for _, d := range []int64{t0, t0 + 75, t0 + 300} {
		_, reqs := f.seal(d)
		reqCounts = append(reqCounts, len(reqs))
	}
	g, _ := newRDFixture(t, time.Unix(t0-600, 0).UTC(), func() []feedConsumer { return diMomFeedWorkload(t, true) })
	ev := newDIMomentumOutcomeEvidence(func(string, ...any) {})
	btc30 := feedKeyFor("BTC", "30m")
	btc5 := feedKeyFor("BTC", "5m")
	sol30 := feedKeyFor("SOL", "30m")
	ev.setWatch(map[diMomentumSeriesKey]bool{{btc30, diMomentumSourceSharedPrimary}: true, {sol30, diMomentumSourceSharedPrimary}: true,
		{btc5, diMomentumSourceEmbedded}: true, {btc30, diMomentumSourceEmbedded}: true})
	var withRows []int
	var doc *feedSealDoc
	for _, d := range []int64{t0, t0 + 75, t0 + 300} {
		gdoc, reqs := g.seal(d)
		doc = gdoc
		withRows = append(withRows, len(reqs))
		ev.observe(diMomentumPublication{Snapshot: gdoc.snapshot(), Shared: true, SharedStatus: feedFetchSealed, SharedEndpoint: "primary", SharedPrimary: "primary"})
	}
	if !reflect.DeepEqual(reqCounts, withRows) {
		t.Fatalf("pending outcome rows changed venue request counts: %v vs %v", reqCounts, withRows)
	}

	snap := doc.snapshot()
	cutoffMs := snap.decisionCutoff().UnixMilli()
	interval, _ := hlCandleIntervalMs("30m")
	shared := diMomentumSeriesKey{btc30, diMomentumSourceSharedPrimary}
	v := ev.view(shared, 0, 0, cutoffMs, 0)
	if len(v.Bars) == 0 || v.InspectedCutoffMs != cutoffMs {
		t.Fatalf("a primary seal must be accepted as evidence: bars=%d inspected=%d cutoff=%d", len(v.Bars), v.InspectedCutoffMs, cutoffMs)
	}
	for _, b := range v.Bars {
		if b.OpenMs+interval > cutoffMs || b.CloseMs != b.OpenMs+interval-1 {
			t.Fatalf("evidence holds a bar that is not closed at the cutoff: %+v", b)
		}
	}

	fresh := func() *diMomentumOutcomeEvidence {
		e := newDIMomentumOutcomeEvidence(func(string, ...any) {})
		e.setWatch(map[diMomentumSeriesKey]bool{shared: true, {sol30, diMomentumSourceSharedPrimary}: true})
		return e
	}
	refusals := []struct {
		name string
		pub  diMomentumPublication
	}{
		{"full failover", diMomentumPublication{Snapshot: snap, Shared: true, SharedStatus: feedFetchSealed, SharedEndpoint: "backup", SharedPrimary: "primary"}},
		{"degraded fetch", diMomentumPublication{Snapshot: snap, Shared: true, SharedStatus: feedFetchDegraded, SharedEndpoint: "", SharedPrimary: "primary"}},
	}
	for _, c := range refusals {
		e := fresh()
		e.observe(c.pub)
		if got := e.view(shared, 0, 0, cutoffMs, 0); len(got.Bars) != 0 || got.InspectedCutoffMs != 0 || e.refused.Load() == 0 {
			t.Fatalf("%s: must be refused and must not count as an inspection", c.name)
		}
	}
	filled := *snap.keys[sol30]
	filled.FilledFrom = "backup"
	snap.keys[sol30] = &filled
	e := fresh()
	e.observe(diMomentumPublication{Snapshot: snap, Shared: true, SharedStatus: feedFetchSealed, SharedEndpoint: "primary", SharedPrimary: "primary"})
	if got := e.view(diMomentumSeriesKey{sol30, diMomentumSourceSharedPrimary}, 0, 0, cutoffMs, 0); len(got.Bars) != 0 || got.InspectedCutoffMs != 0 {
		t.Fatal("a per-key backup fill must be refused as outcome evidence")
	}
	if got := e.view(shared, 0, 0, cutoffMs, 0); len(got.Bars) == 0 {
		t.Fatal("the primary keys of the same seal stay eligible")
	}
	if got := e.view(diMomentumSeriesKey{btc30, diMomentumSourceEmbedded}, 0, 0, cutoffMs, 0); len(got.Bars) != 0 {
		t.Fatal("a shared seal never feeds a row recorded from the embedded source")
	}

	due := cycleMarketRequirements{Keys: []cycleMarketRequirement{{Key: btc5, Required: 50}}}
	f = g
	mark := f.venue.mark()
	sealedAt := f.clock.Now()
	embedded := freezeMarketSnapshot(f.owner, due, "eval", sealedAt, sealedAt)
	ee := newDIMomentumOutcomeEvidence(func(string, ...any) {})
	ee.setWatch(map[diMomentumSeriesKey]bool{{btc5, diMomentumSourceEmbedded}: true, {btc30, diMomentumSourceEmbedded}: true, shared: true})
	ee.observe(diMomentumPublication{Snapshot: embedded, Owner: f.owner})
	ecut := embedded.decisionCutoff().UnixMilli()
	if got := ee.view(diMomentumSeriesKey{btc5, diMomentumSourceEmbedded}, 0, 0, ecut, 0); len(got.Bars) == 0 || got.InspectedCutoffMs != ecut {
		t.Fatal("an embedded snapshot key must be accepted")
	}
	tail := ee.view(diMomentumSeriesKey{btc30, diMomentumSourceEmbedded}, 0, 0, ecut, 0)
	if len(tail.Bars) == 0 {
		t.Fatal("an independently maintained key must come from the bounded owner copy")
	}
	for _, b := range tail.Bars {
		if b.OpenMs+interval > ecut {
			t.Fatal("the owner copy holds a bar that closes after the cycle cutoff")
		}
	}
	if got := ee.view(shared, 0, 0, ecut, 0); len(got.Bars) != 0 {
		t.Fatal("an embedded publication never feeds a shared_primary row")
	}
	f.owner.feedMu.Lock()
	busy := newDIMomentumOutcomeEvidence(func(string, ...any) {})
	busy.setWatch(map[diMomentumSeriesKey]bool{{btc30, diMomentumSourceEmbedded}: true})
	done := make(chan struct{})
	go func() { busy.observe(diMomentumPublication{Snapshot: embedded, Owner: f.owner}); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the observer waited on a held feed lock")
	}
	f.owner.feedMu.Unlock()
	if f.venue.mark() != mark {
		t.Fatal("observing publications made a venue request")
	}

	ce := newDIMomentumOutcomeEvidence(func(string, ...any) {})
	sk := diMomentumSeriesKey{btc5, diMomentumSourceEmbedded}
	bar := diMomentumEvidenceBar{OpenMs: 300000, CloseMs: 599999, Open: 10, High: 11, Low: 9, Close: 10}
	ce.mu.Lock()
	ce.mergeLocked(sk, 300000, []diMomentumEvidenceBar{bar}, 600000, "x")
	ce.mergeLocked(sk, 300000, []diMomentumEvidenceBar{bar}, 600000, "x")
	ce.mu.Unlock()
	if got := ce.view(sk, 0, 0, 600000, 0); len(got.Bars) != 1 || got.ConflictAt != 0 {
		t.Fatal("a repeated identical bar is a no-op")
	}
	changed := bar
	changed.Low = 8
	ce.mu.Lock()
	ce.mergeLocked(sk, 300000, []diMomentumEvidenceBar{changed}, 900000, "x")
	ce.mu.Unlock()
	if got := ce.view(sk, 0, 0, 600000, 0); len(got.Bars) != 0 || got.ConflictAt != 300000 {
		t.Fatalf("a changed copy must drop the bar and mark a conflict: %+v", got)
	}

	pe := newDIMomentumOutcomeEvidence(func(string, ...any) {})
	pe.setWatch(map[diMomentumSeriesKey]bool{shared: true})
	pe.observe(diMomentumPublication{Snapshot: &marketSnapshot{SealedAt: time.Now(), keys: map[marketFeedKey]*marketSnapshotKey{btc30: nil}}, Shared: true,
		SharedStatus: feedFetchSealed, SharedEndpoint: "primary", SharedPrimary: "primary"})
	pe.observe(diMomentumPublication{Snapshot: snap, Shared: true, SharedStatus: feedFetchSealed, SharedEndpoint: "primary", SharedPrimary: "primary"})
	if pe.off.Load() {
		t.Fatal("a missing key entry must not stop the observer")
	}
}
