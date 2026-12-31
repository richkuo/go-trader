package main

import (
	"iter"
	"slices"
	"time"
)

type tailReader struct {
	id     string
	bundle regimeBundleKey
	prices bool
	wait   func()
	stop   func()
}

type marketTail struct {
	readers      []tailReader
	regimes      map[regimeBundleKey]chan struct{}
	regimesReady <-chan struct{}
	ran          map[string]chan struct{}
}

func (c *marketFeedContext) joinTail(r tailReader) {
	if c.tail == nil {
		c.tail = &marketTail{regimes: map[regimeBundleKey]chan struct{}{}}
	}
	c.tail.readers = append(c.tail.readers, r)
}

func (c *marketFeedContext) deferredRegimes() map[regimeBundleKey]chan struct{} {
	if c == nil || c.tail == nil {
		return nil
	}
	return c.tail.regimes
}

func (c *marketFeedContext) readsInTail(id string) bool {
	return c != nil && c.tail != nil && slices.ContainsFunc(c.tail.readers, func(r tailReader) bool { return r.id == id })
}

func (t *marketTail) inReadyOrder(waitUntil func() time.Time) iter.Seq[string] {
	return func(yield func(string) bool) {
		arrived := make(chan int, len(t.readers))
		pending := map[int]bool{}
		for i, r := range t.readers {
			pending[i] = true
			go func() {
				r.wait()
				if ready := t.regimes[r.bundle]; ready != nil {
					<-ready
				}
				arrived <- i
			}()
		}
		var ready []int
		take := func(i int) {
			ready = append(ready, i)
			delete(pending, i)
		}
		ended := false
		for range t.readers {
			var bound <-chan time.Time
			if !ended {
				if until := waitUntil(); !until.IsZero() {
					timer := time.NewTimer(time.Until(until))
					defer timer.Stop()
					bound = timer.C
				}
			}
			for more := true; more; {
				select {
				case i := <-arrived:
					take(i)
					continue
				default:
				}
				if more = len(ready) == 0; !more {
					break
				}
				select {
				case i := <-arrived:
					take(i)
				case <-bound:
					ended = true
					for i := range pending {
						t.readers[i].stop()
					}
				}
			}
			slices.Sort(ready)
			next := ready[0]
			ready = ready[1:]
			if !yield(t.readers[next].id) {
				return
			}
		}
	}
}

func (c *marketFeedContext) strategiesInReadOrder(due []StrategyConfig, waitUntil func(waiting func(id string) bool) time.Time, ready func(id string) []StrategyConfig) iter.Seq[StrategyConfig] {
	return func(yield func(StrategyConfig) bool) {
		later := map[string]StrategyConfig{}
		all := func(strategies []StrategyConfig) bool {
			return !slices.ContainsFunc(strategies, func(sc StrategyConfig) bool { return !yield(sc) })
		}
		for _, sc := range due {
			if c.readsInTail(sc.ID) {
				later[sc.ID] = sc
			} else if !all(ready("")) || !yield(sc) {
				return
			}
		}
		if c == nil || c.tail == nil {
			return
		}
		checked := map[string]bool{}
		waiting := func(id string) bool { return !checked[id] && c.readsInTail(id) }
		for id := range c.tail.inReadyOrder(func() time.Time { return waitUntil(waiting) }) {
			if !all(ready(id)) {
				return
			}
			if sc, ok := later[id]; ok && !yield(sc) {
				return
			}
			checked[id] = true
			if ran := c.tail.ran[id]; ran != nil {
				close(ran)
			}
		}
		if c.tail.regimesReady != nil {
			<-c.tail.regimesReady
		}
	}
}

func (c *marketFeedContext) waitsForPrices(id string) bool {
	return c != nil && c.tail != nil && slices.ContainsFunc(c.tail.readers, func(r tailReader) bool { return r.id == id && r.prices })
}

func (c *marketFeedContext) priceReadersNextPass(waiting func(id string) bool, cycleStart time.Time, intervals map[string]int) (nextPass, waitUntil time.Time) {
	for _, r := range c.tail.readers {
		if !r.prices || !waiting(r.id) {
			continue
		}
		interval := time.Duration(intervals[r.id]) * time.Second
		if next := cycleStart.Add(interval); nextPass.IsZero() || next.Before(nextPass) {
			nextPass, waitUntil = next, next.Add(-min(interval/2, time.Second))
		}
	}
	return nextPass, waitUntil
}

func earliest(times ...time.Time) time.Time {
	var out time.Time
	for _, at := range times {
		if !at.IsZero() && (out.IsZero() || at.Before(out)) {
			out = at
		}
	}
	return out
}

func otherStrategiesNextPass(cfg *Config, waiting func(id string) bool, delay func(others *Config) time.Duration) (nextPass, waitUntil time.Time) {
	others := *cfg
	others.Strategies = slices.DeleteFunc(slices.Clone(cfg.Strategies), func(sc StrategyConfig) bool { return waiting(sc.ID) })
	if len(others.Strategies) == 0 {
		return time.Time{}, time.Time{}
	}
	now, left := time.Now(), delay(&others)
	return now.Add(left), now.Add(left - min(left/2, time.Second))
}
