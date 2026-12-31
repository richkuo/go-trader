package main

import (
	"iter"
	"slices"
	"time"
)

type tailReader struct {
	id     string
	bundle regimeBundleKey
	wait   func()
	stop   func()
}

type marketTail struct {
	readers      []tailReader
	regimes      map[regimeBundleKey]chan struct{}
	regimesReady <-chan struct{}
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

func regimeReadsInTail(key regimeBundleKey) bool {
	return venueRegimePlatform(key) && key.Platform != regimePlatformBinanceUS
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

func (c *marketFeedContext) strategiesInReadOrder(due []StrategyConfig, waitUntil func(waiting func(id string) bool) time.Time, ready func(id string)) iter.Seq[StrategyConfig] {
	return func(yield func(StrategyConfig) bool) {
		later := map[string]StrategyConfig{}
		for _, sc := range due {
			if c.readsInTail(sc.ID) {
				later[sc.ID] = sc
			} else if !yield(sc) {
				return
			}
		}
		if c == nil || c.tail == nil {
			return
		}
		checked := map[string]bool{}
		waiting := func(id string) bool { return !checked[id] && c.readsInTail(id) }
		for id := range c.tail.inReadyOrder(func() time.Time { return waitUntil(waiting) }) {
			ready(id)
			if sc, ok := later[id]; ok && !yield(sc) {
				return
			}
			checked[id] = true
		}
		if c.tail.regimesReady != nil {
			<-c.tail.regimesReady
		}
	}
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
