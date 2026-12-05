package main

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	diMomentumEvidenceMaxKeys      = 64
	diMomentumEvidenceMaxBars      = 4096
	diMomentumEvidenceCopyBars     = 2048
	diMomentumEvidenceBudget       = 20 * time.Millisecond
	diMomentumEvidenceMaxConflicts = 1024
)

type diMomentumSeriesKey struct {
	Key   marketFeedKey
	Class string
}

func diMomentumSeriesLess(a, b diMomentumSeriesKey) bool {
	if a.Key != b.Key {
		return marketFeedKeyLess(a.Key, b.Key)
	}
	return a.Class < b.Class
}

type diMomentumEvidenceBar struct {
	OpenMs  int64
	CloseMs int64
	Open    float64
	High    float64
	Low     float64
	Close   float64
}

type diMomentumSeriesCache struct {
	intervalMs        int64
	bars              map[int64]diMomentumEvidenceBar
	conflicts         map[int64]bool
	inspectedCutoffMs int64
	sourceDetail      string
	unserved          string
	absent            int
}

type diMomentumPublication struct {
	Snapshot       *marketSnapshot
	Shared         bool
	SharedStatus   string
	SharedEndpoint string
	SharedPrimary  string
	SharedSource   string
	SharedInstance string
	SharedGen      uint64
	SharedHash     string
	Owner          *marketFeedOwner
}

type diMomentumOutcomeEvidence struct {
	watch  atomic.Pointer[map[diMomentumSeriesKey]bool]
	mu     sync.Mutex
	series map[diMomentumSeriesKey]*diMomentumSeriesCache
	slots  int
	rot    int
	wake   chan struct{}
	off    atomic.Bool

	maxKeys   int
	maxBars   int
	copyBars  int
	budget    time.Duration
	now       func() time.Time
	logf      func(format string, a ...any)
	offReason atomic.Pointer[string]

	inspected atomic.Int64
	refused   atomic.Int64
	busy      atomic.Int64
}

func newDIMomentumOutcomeEvidence(logf func(format string, a ...any)) *diMomentumOutcomeEvidence {
	if logf == nil {
		logf = func(format string, a ...any) { fmt.Printf(format+"\n", a...) }
	}
	return &diMomentumOutcomeEvidence{
		series:   make(map[diMomentumSeriesKey]*diMomentumSeriesCache),
		wake:     make(chan struct{}, 1),
		maxKeys:  diMomentumEvidenceMaxKeys,
		maxBars:  diMomentumEvidenceMaxBars,
		copyBars: diMomentumEvidenceCopyBars,
		budget:   diMomentumEvidenceBudget,
		now:      time.Now,
		logf:     logf,
	}
}

func (e *diMomentumOutcomeEvidence) setWatch(keys map[diMomentumSeriesKey]bool) {
	if e == nil {
		return
	}
	cp := make(map[diMomentumSeriesKey]bool, len(keys))
	for k := range keys {
		cp[k] = true
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.watch.Store(&cp)
	for sk, c := range e.series {
		if cp[sk] {
			continue
		}
		if c.bars != nil {
			e.slots--
		}
		delete(e.series, sk)
	}
}

func (e *diMomentumOutcomeEvidence) watched() []diMomentumSeriesKey {
	p := e.watch.Load()
	if p == nil {
		return nil
	}
	out := make([]diMomentumSeriesKey, 0, len(*p))
	for k := range *p {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool { return diMomentumSeriesLess(out[i], out[j]) })
	return out
}

func (e *diMomentumOutcomeEvidence) disable(reason string) {
	if e.off.Swap(true) {
		return
	}
	e.offReason.Store(&reason)
	e.logf("[di-momentum] WARN: outcome evidence observer stopped (%s); outcome rows stay pending until restart (warnings and trading unaffected)", reason)
}

func (e *diMomentumOutcomeEvidence) signal() {
	select {
	case e.wake <- struct{}{}:
	default:
	}
}

func diMomentumClosedBars(bars []feedBar, intervalMs, cutoffMs int64, limit int) []diMomentumEvidenceBar {
	out := make([]diMomentumEvidenceBar, 0, len(bars))
	for _, b := range bars {
		if !b.HasClose || b.OpenMs+intervalMs > cutoffMs || b.CloseMs != b.OpenMs+intervalMs-1 {
			continue
		}
		out = append(out, diMomentumEvidenceBar{OpenMs: b.OpenMs, CloseMs: b.CloseMs, Open: b.Open, High: b.High, Low: b.Low, Close: b.Close})
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out
}

func (e *diMomentumOutcomeEvidence) observe(pub diMomentumPublication) {
	if e == nil || e.off.Load() {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			e.disable(fmt.Sprintf("panic: %v", r))
		}
	}()
	if len(e.watched()) == 0 || pub.Snapshot == nil {
		return
	}
	cutoff := pub.Snapshot.decisionCutoff()
	if cutoff.IsZero() {
		return
	}
	cutoffMs := cutoff.UTC().UnixMilli()
	if !e.mu.TryLock() {
		e.busy.Add(1)
		return
	}
	defer e.mu.Unlock()
	keys := e.watched()
	n := len(keys)
	if n == 0 {
		return
	}
	started := e.now()
	sharedOK := pub.Shared && pub.SharedStatus == feedFetchSealed && pub.SharedPrimary != "" && pub.SharedEndpoint == pub.SharedPrimary
	mode := "an embedded feed publication"
	if pub.Shared {
		mode = "a shared feed publication"
	}
	accepted := false
	limit := min(n, e.maxKeys)
	start := e.rot % n
	visited := 0
	for j := 0; j < limit; j++ {
		if j > 0 && e.now().Sub(started) > e.budget {
			break
		}
		visited++
		sk := keys[(start+j)%n]
		want, ok := hlCandleIntervalMs(sk.Key.Timeframe)
		if !ok {
			e.markUnservedLocked(sk, cutoffMs, fmt.Sprintf("the timeframe %q has no candle interval", sk.Key.Timeframe))
			accepted = true
			continue
		}
		var closed []diMomentumEvidenceBar
		detail := ""
		switch sk.Class {
		case diMomentumSourceSharedPrimary:
			if !pub.Shared {
				e.markUnservedLocked(sk, cutoffMs, "the row was recorded from the shared primary feed and "+mode+" can never serve it")
				accepted = true
				continue
			}
			if !sharedOK {
				e.refused.Add(1)
				continue
			}
			entry := pub.Snapshot.keys[sk.Key]
			if entry == nil {
				if pub.SharedGen > 0 {
					e.markAbsentLocked(sk)
				}
				continue
			}
			e.markCarriedLocked(sk)
			if entry.FilledFrom != "" {
				e.refused.Add(1)
				continue
			}
			if !entry.Readiness.Ready || entry.Readiness.Stale || entry.IntervalMs != want {
				continue
			}
			closed = diMomentumClosedBars(entry.Bars, want, cutoffMs, e.copyBars)
			detail = fmt.Sprintf("shared endpoint=%s source=%s instance=%s generation=%d hash=%s", pub.SharedEndpoint, pub.SharedSource, pub.SharedInstance, pub.SharedGen, pub.SharedHash)
		case diMomentumSourceEmbedded:
			if pub.Shared {
				e.markUnservedLocked(sk, cutoffMs, "the row was recorded from the embedded feed and "+mode+" can never serve it")
				accepted = true
				continue
			}
			if entry, present := pub.Snapshot.keys[sk.Key]; present {
				e.markCarriedLocked(sk)
				if entry == nil || !entry.Readiness.Ready || entry.Readiness.Stale || entry.IntervalMs != want {
					continue
				}
				closed = diMomentumClosedBars(entry.Bars, want, cutoffMs, e.copyBars)
				detail = fmt.Sprintf("embedded snapshot generation=%d", pub.Snapshot.ConfigGeneration)
			} else {
				bars, interval, why := pub.Owner.advisoryClosedTail(sk.Key, e.copyBars, cutoff, pub.Snapshot.ConfigGeneration)
				if strings.HasPrefix(why, "untracked:") {
					if pub.Snapshot.ConfigGeneration > 0 {
						e.markAbsentLocked(sk)
					}
					continue
				}
				if strings.HasPrefix(why, "coverage not ready") {
					e.markCarriedLocked(sk)
				}
				if why != "" || interval != want {
					continue
				}
				closed = diMomentumClosedBars(bars, want, cutoffMs, e.copyBars)
				detail = fmt.Sprintf("embedded owner copy generation=%d", pub.Snapshot.ConfigGeneration)
			}
		default:
			e.markUnservedLocked(sk, cutoffMs, fmt.Sprintf("the source class %q can never be served as outcome evidence", sk.Class))
			accepted = true
			continue
		}
		e.mergeLocked(sk, want, closed, cutoffMs, detail)
		accepted = true
	}
	e.rot = (start + visited) % n
	if accepted {
		e.inspected.Add(1)
		e.signal()
	}
}

func (e *diMomentumOutcomeEvidence) mergeLocked(sk diMomentumSeriesKey, intervalMs int64, bars []diMomentumEvidenceBar, cutoffMs int64, detail string) {
	c := e.series[sk]
	if c == nil {
		c = &diMomentumSeriesCache{intervalMs: intervalMs}
		e.series[sk] = c
	}
	c.absent = 0
	if c.bars == nil && e.slots < e.maxKeys {
		c.bars, c.conflicts = make(map[int64]diMomentumEvidenceBar), make(map[int64]bool)
		e.slots++
	}
	if cutoffMs > c.inspectedCutoffMs {
		c.inspectedCutoffMs = cutoffMs
		c.sourceDetail = detail
	}
	if c.bars == nil {
		return
	}
	for _, b := range bars {
		if c.conflicts[b.OpenMs] {
			continue
		}
		if prev, ok := c.bars[b.OpenMs]; ok {
			if prev != b {
				delete(c.bars, b.OpenMs)
				if len(c.conflicts) < diMomentumEvidenceMaxConflicts {
					c.conflicts[b.OpenMs] = true
				}
			}
			continue
		}
		c.bars[b.OpenMs] = b
	}
	if len(c.bars) > e.maxBars {
		opens := make([]int64, 0, len(c.bars))
		for o := range c.bars {
			opens = append(opens, o)
		}
		sort.Slice(opens, func(i, j int) bool { return opens[i] < opens[j] })
		for _, o := range opens[:len(opens)-e.maxBars] {
			delete(c.bars, o)
		}
	}
}

func (e *diMomentumOutcomeEvidence) markAbsentLocked(sk diMomentumSeriesKey) {
	c := e.series[sk]
	if c == nil {
		c = &diMomentumSeriesCache{}
		e.series[sk] = c
	}
	c.absent++
}

func (e *diMomentumOutcomeEvidence) markCarriedLocked(sk diMomentumSeriesKey) {
	if c := e.series[sk]; c != nil {
		c.absent = 0
	}
}

func (e *diMomentumOutcomeEvidence) markUnservedLocked(sk diMomentumSeriesKey, cutoffMs int64, reason string) {
	c := e.series[sk]
	if c == nil {
		c = &diMomentumSeriesCache{}
		e.series[sk] = c
	}
	c.unserved = reason
	if cutoffMs > c.inspectedCutoffMs {
		c.inspectedCutoffMs = cutoffMs
		c.sourceDetail = reason
	}
}

type diMomentumEvidenceView struct {
	Bars              []diMomentumEvidenceBar
	InspectedCutoffMs int64
	ConflictAt        int64
	SourceDetail      string
	Unserved          string
	Absent            int
}

func (e *diMomentumOutcomeEvidence) view(sk diMomentumSeriesKey, conflictFromMs, fromOpenMs, toOpenMs int64, limit int) diMomentumEvidenceView {
	var out diMomentumEvidenceView
	if e == nil {
		return out
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	c := e.series[sk]
	if c == nil {
		return out
	}
	out.InspectedCutoffMs = c.inspectedCutoffMs
	out.SourceDetail = c.sourceDetail
	out.Absent = c.absent
	switch {
	case c.unserved != "":
		out.Unserved = c.unserved
	case c.bars == nil:
		out.Unserved = fmt.Sprintf("the evidence cache had no free slot for this series (limit %d series)", e.maxKeys)
	}
	for o := range c.conflicts {
		if o >= conflictFromMs && o <= toOpenMs && (out.ConflictAt == 0 || o < out.ConflictAt) {
			out.ConflictAt = o
		}
	}
	for o, b := range c.bars {
		if o >= fromOpenMs && o <= toOpenMs {
			out.Bars = append(out.Bars, b)
		}
	}
	sort.Slice(out.Bars, func(i, j int) bool { return out.Bars[i].OpenMs < out.Bars[j].OpenMs })
	if limit > 0 && len(out.Bars) > limit {
		out.Bars = out.Bars[:limit]
	}
	return out
}
