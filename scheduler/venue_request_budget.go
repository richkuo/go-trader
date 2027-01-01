package main

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	venueBudgetWindow = time.Minute

	venueLimitDefault = "default"
	venueLimitVenue   = "venue"
)

type venueRequestClass string

const (
	venueRequestTrading     venueRequestClass = "trading"
	venueRequestView        venueRequestClass = "view"
	venueRequestCandle      venueRequestClass = "candle"
	venueRequestDiagnostics venueRequestClass = "diagnostics"
)

type venueRequestSent struct {
	seq    int64
	at     time.Time
	weight int
}

type venueRequestBudget struct {
	mu          sync.Mutex
	now         func() time.Time
	limit       int
	limitSource string
	reserve     int
	demand      int
	demandKnown bool
	seq         int64
	sent        []venueRequestSent
	reported    int
	reportedSeq int64
	reportedAt  time.Time
	pausedUntil time.Time
}

func newVenueRequestBudget(limit int) *venueRequestBudget {
	return &venueRequestBudget{now: time.Now, limit: limit, limitSource: venueLimitDefault}
}

type venuePausedError struct{ until time.Time }

func (e *venuePausedError) Error() string {
	return "the venue asked for a pause; no request leaves before " + e.until.UTC().Format(time.RFC3339)
}

type venueBudgetError struct {
	class             venueRequestClass
	used, weight, cap int
}

func (e *venueBudgetError) Error() string {
	return fmt.Sprintf("the request weight budget is used up for %s reads (used %d, request %d, share %d per minute)", e.class, e.used, e.weight, e.cap)
}

func (b *venueRequestBudget) usedLocked(now time.Time) int {
	kept := b.sent[:0]
	own, sinceReply := 0, 0
	for _, s := range b.sent {
		if now.Sub(s.at) >= venueBudgetWindow {
			continue
		}
		kept = append(kept, s)
		own += s.weight
		if s.seq > b.reportedSeq {
			sinceReply += s.weight
		}
	}
	b.sent = kept
	if b.reportedAt.IsZero() || now.Sub(b.reportedAt) >= venueBudgetWindow {
		return own
	}
	return max(own, b.reported+sinceReply)
}

func (b *venueRequestBudget) admit(weight int, class venueRequestClass) (int64, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	if now.Before(b.pausedUntil) {
		return 0, &venuePausedError{until: b.pausedUntil}
	}
	share := b.limit
	switch class {
	case venueRequestTrading:
	case venueRequestCandle:
		share = max(0, b.limit-b.reserve)
	case venueRequestDiagnostics:
		share = 0
		if b.demandKnown {
			share = max(0, min(b.limit/2, b.limit-b.demand))
		}
	default:
		share = b.limit / 2
	}
	if used := b.usedLocked(now); used+weight > share {
		return 0, &venueBudgetError{class: class, used: used, weight: weight, cap: share}
	}
	b.seq++
	b.sent = append(b.sent, venueRequestSent{seq: b.seq, at: now, weight: weight})
	return b.seq, nil
}

func (b *venueRequestBudget) report(seq int64, header string) {
	used, err := strconv.Atoi(strings.TrimSpace(header))
	if err != nil || used < 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if seq <= b.reportedSeq {
		return
	}
	b.reported, b.reportedSeq, b.reportedAt = used, seq, b.now()
}

func (b *venueRequestBudget) setLimit(limit int) {
	if limit <= 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.limit, b.limitSource = limit, venueLimitVenue
}

func (b *venueRequestBudget) setReserve(weight int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.reserve = max(0, weight)
}

func (b *venueRequestBudget) setTradingDemand(weight int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.demand, b.demandKnown = max(0, weight), true
}

func (b *venueRequestBudget) pause(retryAfter string, fallback, longest time.Duration) (time.Time, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	until := venueRetryAt(strings.TrimSpace(retryAfter), now, fallback, longest)
	if last := now.Add(longest); until.After(last) {
		until = last
	}
	if !until.After(b.pausedUntil) {
		return b.pausedUntil, false
	}
	b.pausedUntil = until
	return until, true
}

func venueRetryAt(value string, now time.Time, fallback, longest time.Duration) time.Time {
	if value != "" && strings.Trim(value, "0123456789") == "" {
		seconds, err := strconv.ParseInt(value, 10, 64)
		switch {
		case err != nil || seconds > int64(1<<63-1)/int64(time.Second):
			return now.Add(longest)
		case seconds > 0:
			return now.Add(time.Duration(seconds) * time.Second)
		}
	} else if at, err := http.ParseTime(value); err == nil && at.After(now) {
		return at
	}
	return now.Add(fallback)
}

type venueRequestBudgetView struct {
	Limit       int    `json:"limit_per_minute"`
	LimitSource string `json:"limit_source"`
	Used        int    `json:"used_weight"`
	PausedUntil string `json:"paused_until,omitempty"`
}

func (b *venueRequestBudget) view() venueRequestBudgetView {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	v := venueRequestBudgetView{Limit: b.limit, LimitSource: b.limitSource, Used: b.usedLocked(now)}
	if now.Before(b.pausedUntil) {
		v.PausedUntil = b.pausedUntil.UTC().Format(time.RFC3339)
	}
	return v
}
