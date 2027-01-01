package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"trading-scheduler/internal/notifybroker"
)

const (
	feedRateLimitPause         = feedBudgetWindow
	feedRetryAfterMaxBytes     = 64
	feedRateLimitStatePaused   = "paused"
	feedRateLimitStateRecovery = "recovering"
	feedRateLimitStateClear    = "clear"
	feedRateLimitEventPaused   = "paused"
	feedRateLimitEventRecover  = "recovered"
)

var errFeedHostPaused = errors.New("venue host paused after a rate limit")

type feedHostPausedError struct {
	Host  string
	Until time.Time
}

func (e *feedHostPausedError) Error() string {
	return fmt.Sprintf("%v: %s until %s", errFeedHostPaused, e.Host, e.Until.UTC().Format(time.RFC3339))
}

func (e *feedHostPausedError) Unwrap() error { return errFeedHostPaused }

func feedRateLimitErr(err error) bool {
	return errors.Is(err, errHLInfoRateLimited) || errors.Is(err, errFeedHostPaused)
}

func feedHostOf(baseURL string) string {
	raw := strings.TrimSpace(baseURL)
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return strings.ToLower(strings.TrimRight(raw, "/"))
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host)
}

type feedHostPause struct {
	host           string
	until          time.Time
	inflight       int
	lastRetryAfter string
	lastRateLimit  time.Time
	episode        bool
	openedAt       time.Time
	extensions     int
	refused        int
	refusedInputs  map[string]bool
	pauseAlerted   bool
	successAfter   bool
	origin         string
}

type feedRateLimitHostStatus struct {
	Host           string   `json:"host"`
	State          string   `json:"state"`
	Origin         string   `json:"origin,omitempty"`
	PausedUntil    string   `json:"paused_until,omitempty"`
	OpenedAt       string   `json:"opened_at,omitempty"`
	Extensions     int      `json:"extensions"`
	Refused        int      `json:"refused"`
	RefusedInputs  []string `json:"refused_inputs"`
	InFlight       int      `json:"in_flight"`
	LastRetryAfter string   `json:"last_retry_after,omitempty"`
	LastRateLimit  string   `json:"last_rate_limit,omitempty"`
}

type feedRateLimitEvent struct {
	Kind       string
	Host       string
	Until      time.Time
	OpenedAt   time.Time
	Inputs     []string
	Refused    int
	Extensions int
	RetryAfter string
}

const (
	feedPermitPending = iota + 1
	feedPermitInFlight
	feedPermitClosed
)

type feedRequestPermit struct {
	l           *feedRequestLedger
	host        string
	reason      string
	reqType     string
	input       string
	began       time.Time
	sending     bool
	done        bool
	cost        int
	startupPart int
	epoch       int
	wState      int
	atCap       bool

	durable        bool
	id             string
	durableEpoch   string
	durableState   string
	usedReqStartup bool
	reqAt          time.Time

	protective     bool
	action         bool
	mustSend       bool
	unrecorded     bool
	protectiveKeep int
	op             *hlChildOp
}

func (p *feedRequestPermit) rowBound(callBound int) int {
	if p == nil || !p.atCap {
		return callBound
	}
	if c := hlInfoRowCap(p.reqType); c > 0 {
		return c
	}
	return callBound
}

func (l *feedRequestLedger) hostLocked(host string) *feedHostPause {
	p := l.hosts[host]
	if p == nil {
		p = &feedHostPause{host: host, refusedInputs: map[string]bool{}}
		l.hosts[host] = p
	}
	return p
}

func (l *feedRequestLedger) pauseRefusalLocked(host, reason, input string, now time.Time) error {
	l.adoptHostPausesLocked(now)
	p := l.hosts[host]
	if p == nil || !now.Before(p.until) {
		return nil
	}
	p.refused++
	if input != "" {
		p.refusedInputs[input] = true
	}
	l.totals.Paused++
	l.totals.PausedByReason[reason]++
	return &feedHostPausedError{Host: host, Until: p.until}
}

func (p *feedRequestPermit) beginSend() error {
	if p == nil || p.l == nil {
		return nil
	}
	l := p.l
	if a := l.sharedAuthority(); a != nil {
		if p.durable {
			return p.beginSendShared(a)
		}
		if p.unrecorded {
			if err := a.beforeUnrecorded(p); err != nil {
				p.refusePaused(err)
				return err
			}
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.clock().UTC()
	if err := l.pauseRefusalLocked(p.host, p.reason, p.input, now); err != nil {
		p.done = true
		l.releaseLocked(p)
		return err
	}
	if refusal := l.revalidateLocked(p, now); refusal != nil {
		p.done = true
		l.releaseLocked(p)
		spec := feedAcquireSpec{host: p.host, reason: p.reason, reqType: p.reqType, input: p.input}
		l.countWeightRefusalLocked(spec, refusal.Cause, now)
		return refusal
	}
	if p.wState == feedPermitPending {
		l.wPending -= p.cost
		l.wInFlight += p.cost
		p.wState = feedPermitInFlight
	}
	l.hostLocked(p.host).inflight++
	p.began = now
	p.sending = true
	return nil
}

func (p *feedRequestPermit) refusePaused(err error) {
	l := p.l
	l.mu.Lock()
	defer l.mu.Unlock()
	p.done = true
	l.releaseLocked(p)
	var paused *feedHostPausedError
	if errors.As(err, &paused) {
		now := l.clock().UTC()
		l.adoptPauseLocked(p.host, paused.Until, now, "peer")
		l.pauseRefusalLocked(p.host, p.reason, p.input, now)
	}
}

func (p *feedRequestPermit) beginSendShared(a *feedWeightAuthority) error {
	l := p.l
	l.mu.Lock()
	now := l.clock().UTC()
	if err := l.pauseRefusalLocked(p.host, p.reason, p.input, now); err != nil {
		p.done = true
		l.releaseLocked(p)
		l.mu.Unlock()
		a.releasePermit(context.Background(), p)
		return err
	}
	if refusal := l.revalidateLocked(p, now); refusal != nil {
		p.done = true
		l.releaseLocked(p)
		spec := feedAcquireSpec{host: p.host, reason: p.reason, reqType: p.reqType, input: p.input}
		l.countWeightRefusalLocked(spec, refusal.Cause, now)
		l.mu.Unlock()
		a.releasePermit(context.Background(), p)
		return refusal
	}
	l.mu.Unlock()
	err := a.markSending(context.Background(), p)
	if err != nil && p.mustSend && feedWeightRefusalCause(err) != "" {
		a.sendUnrecorded(p, err)
		err = a.beforeUnrecorded(p)
	}
	if err != nil {
		l.mu.Lock()
		p.done = true
		l.releaseLocked(p)
		spec := feedAcquireSpec{host: p.host, reason: p.reason, reqType: p.reqType, input: p.input}
		var paused *feedHostPausedError
		var r *feedWeightRefusal
		if errors.As(err, &paused) {
			if h := l.hosts[p.host]; h != nil {
				h.refused++
				if p.input != "" {
					h.refusedInputs[p.input] = true
				}
			}
			l.totals.Paused++
			l.totals.PausedByReason[p.reason]++
		} else if errors.As(err, &r) {
			cp := *r
			cp.Reason, cp.ReqType, cp.Input, cp.Cost = p.reason, p.reqType, p.input, p.cost
			r = &cp
			err = r
			l.countWeightRefusalLocked(spec, r.Cause, l.clock().UTC())
		}
		l.mu.Unlock()
		if r != nil {
			a.noteRefusal(r)
		}
		a.releasePermit(context.Background(), p)
		return err
	}
	feedAuthorityHookAt("send:after_commit")
	l.mu.Lock()
	if p.wState == feedPermitPending {
		l.wPending -= p.cost
		l.wInFlight += p.cost
		p.wState = feedPermitInFlight
	}
	l.hostLocked(p.host).inflight++
	p.began = l.clock().UTC()
	p.sending = true
	l.mu.Unlock()
	return nil
}

func (p *feedRequestPermit) sharedClose(c feedAuthClose) {
	if p == nil || (!p.durable && !p.unrecorded) || p.l == nil {
		return
	}
	if a := p.l.sharedAuthority(); a != nil {
		if p.unrecorded {
			a.owe(p, c.charge+c.debt)
			if !c.pause {
				return
			}
		}
		a.closePermit(context.Background(), p, c)
	}
}

func (p *feedRequestPermit) sharedRelease() {
	if p == nil || !p.durable || p.l == nil {
		return
	}
	if a := p.l.sharedAuthority(); a != nil {
		a.releasePermit(context.Background(), p)
	}
}

func (p *feedRequestPermit) finish(status int, retryAfter string) {
	if p == nil || p.l == nil || !p.sending || p.done {
		return
	}
	p.done = true
	l := p.l
	l.mu.Lock()
	now := l.clock().UTC()
	h := l.hostLocked(p.host)
	if h.inflight > 0 {
		h.inflight--
	}
	closedNow := false
	if status != 200 {
		closedNow = p.wState != feedPermitClosed
		l.chargeLocked(p, now, p.cost)
	}
	var line string
	switch {
	case status == 429:
		l.totals.RateLimited++
		line = l.rateLimitedLocked(h, now, p, retryAfter)
	case status == 200 && h.episode && !now.Before(h.until) && !p.began.Before(h.until):
		h.successAfter = true
		if l.closeOnSuccess {
			line = fmt.Sprintf("[feed-ratelimit] host=%s status=recovered opened_at=%s extensions=%d refused=%d refused_inputs=%s (no alert route for this ledger)",
				h.host, h.openedAt.Format(time.RFC3339), h.extensions, h.refused, joinFeedNames(sortedFeedSet(h.refusedInputs)))
			l.closeEpisodeLocked(h)
		}
	}
	logf := l.logf
	l.mu.Unlock()
	if closedNow || status == 429 {
		p.sharedClose(feedAuthClose{charge: p.cost, startup: p.startupPart, pause: status == 429, retryAfter: quoteFeedRetryAfter(retryAfter)})
	}
	if line != "" && logf != nil {
		logf("%s", line)
	}
}

func (l *feedRequestLedger) rateLimitedLocked(h *feedHostPause, now time.Time, p *feedRequestPermit, retryAfter string) string {
	next := now.Add(feedRateLimitPause)
	if next.After(h.until) {
		h.until = next
	}
	l.hostPauses.note(h.host, h.until)
	h.lastRateLimit = now
	h.lastRetryAfter = quoteFeedRetryAfter(retryAfter)
	status := "paused"
	if !h.episode {
		h.episode = true
		h.openedAt = now
		h.extensions = 0
		h.refused = 0
		h.refusedInputs = map[string]bool{}
		h.pauseAlerted = false
		h.origin = "local"
	} else {
		h.extensions++
		status = "extended"
	}
	h.successAfter = false
	if p.input != "" {
		h.refusedInputs[p.input] = true
	}
	return fmt.Sprintf("[feed-ratelimit] host=%s status=%s until=%s reason=%s type=%s input=%s extensions=%d in_flight=%d retry_after=%s",
		h.host, status, h.until.Format(time.RFC3339), p.reason, p.reqType, p.input, h.extensions, h.inflight, h.lastRetryAfter)
}

func (l *feedRequestLedger) adoptPauseLocked(host string, until, now time.Time, origin string) {
	hp := l.hostLocked(host)
	if !until.After(hp.until) {
		return
	}
	hp.until = until
	if !hp.episode {
		hp.episode = true
		hp.openedAt = now
		hp.extensions = 0
		hp.refused = 0
		hp.refusedInputs = map[string]bool{}
		hp.pauseAlerted = false
		hp.origin = origin
	}
	hp.successAfter = false
}

func (l *feedRequestLedger) closeEpisodeLocked(h *feedHostPause) {
	h.episode = false
	h.pauseAlerted = false
	h.successAfter = false
	h.extensions = 0
	h.refused = 0
	h.refusedInputs = map[string]bool{}
	h.openedAt = time.Time{}
}

func quoteFeedRetryAfter(v string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return ""
	}
	if len(v) > feedRetryAfterMaxBytes {
		v = v[:feedRetryAfterMaxBytes]
	}
	return strconv.Quote(v)
}

func (l *feedRequestLedger) pausedUntil(host string) time.Time {
	if l == nil {
		return time.Time{}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.adoptHostPausesLocked(l.clock().UTC())
	if p := l.hosts[host]; p != nil {
		return p.until
	}
	return time.Time{}
}

func (l *feedRequestLedger) rateLimitStatusLocked(now time.Time) []feedRateLimitHostStatus {
	l.adoptHostPausesLocked(now)
	hosts := make([]string, 0, len(l.hosts))
	for h := range l.hosts {
		hosts = append(hosts, h)
	}
	sort.Strings(hosts)
	out := make([]feedRateLimitHostStatus, 0, len(hosts))
	for _, host := range hosts {
		p := l.hosts[host]
		st := feedRateLimitHostStatus{
			Host:           host,
			Origin:         p.origin,
			State:          feedRateLimitStateClear,
			Extensions:     p.extensions,
			Refused:        p.refused,
			RefusedInputs:  sortedFeedSet(p.refusedInputs),
			InFlight:       p.inflight,
			LastRetryAfter: p.lastRetryAfter,
		}
		if !p.lastRateLimit.IsZero() {
			st.LastRateLimit = p.lastRateLimit.Format(time.RFC3339)
		}
		if p.episode {
			st.State = feedRateLimitStateRecovery
			st.OpenedAt = p.openedAt.Format(time.RFC3339)
			st.PausedUntil = p.until.Format(time.RFC3339)
		}
		if now.Before(p.until) {
			st.State = feedRateLimitStatePaused
			st.PausedUntil = p.until.Format(time.RFC3339)
		}
		out = append(out, st)
	}
	return out
}

func (l *feedRequestLedger) rateLimitStatus() []feedRateLimitHostStatus {
	if l == nil {
		return []feedRateLimitHostStatus{}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.rateLimitStatusLocked(l.clock().UTC())
}

func (l *feedRequestLedger) rateLimitReport(outstanding map[string][]string) []feedRateLimitEvent {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.clock().UTC()
	l.adoptHostPausesLocked(now)
	hosts := make([]string, 0, len(l.hosts))
	for h := range l.hosts {
		hosts = append(hosts, h)
	}
	sort.Strings(hosts)
	var out []feedRateLimitEvent
	for _, host := range hosts {
		p := l.hosts[host]
		if !p.episode {
			continue
		}
		if !p.pauseAlerted {
			p.pauseAlerted = true
			inputs := make(map[string]bool, len(p.refusedInputs))
			for k := range p.refusedInputs {
				inputs[k] = true
			}
			for _, k := range outstanding[host] {
				inputs[k] = true
			}
			out = append(out, feedRateLimitEvent{
				Kind: feedRateLimitEventPaused, Host: host, Until: p.until, OpenedAt: p.openedAt,
				Inputs: sortedFeedSet(inputs), Refused: p.refused, Extensions: p.extensions, RetryAfter: p.lastRetryAfter,
			})
		}
		if now.Before(p.until) || !p.successAfter || len(outstanding[host]) > 0 {
			continue
		}
		out = append(out, feedRateLimitEvent{
			Kind: feedRateLimitEventRecover, Host: host, Until: p.until, OpenedAt: p.openedAt,
			Inputs: sortedFeedSet(p.refusedInputs), Refused: p.refused, Extensions: p.extensions, RetryAfter: p.lastRetryAfter,
		})
		l.closeEpisodeLocked(p)
	}
	return out
}

func sortedFeedSet(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func formatFeedRateLimitStatus(hosts []feedRateLimitHostStatus) string {
	if len(hosts) == 0 {
		return "none"
	}
	parts := make([]string, 0, len(hosts))
	for _, h := range hosts {
		part := h.Host + ":" + h.State
		if h.PausedUntil != "" {
			part += ":until=" + h.PausedUntil
		}
		if h.State != feedRateLimitStateClear {
			part += fmt.Sprintf(":refused=%d:inputs=%s", h.Refused, joinFeedNames(h.RefusedInputs))
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, ",")
}

func (ev feedRateLimitEvent) logLine() string {
	return fmt.Sprintf("host=%s status=%s until=%s opened_at=%s extensions=%d refused=%d refused_inputs=%s retry_after=%s",
		ev.Host, ev.Kind, ev.Until.UTC().Format(time.RFC3339), ev.OpenedAt.UTC().Format(time.RFC3339), ev.Extensions, ev.Refused,
		joinFeedNames(ev.Inputs), ev.RetryAfter)
}

func formatFeedRateLimitAlert(ev feedRateLimitEvent, source, instance string) string {
	if ev.Kind == feedRateLimitEventRecover {
		return fmt.Sprintf("**MARKET FEED RATE LIMIT RECOVERED** [%s] host %s: the pause ended at %s, a read succeeded after it, and every refused input that is still required has recovered (refused inputs %s; %d refused request(s), %d extension(s); instance %s).",
			source, ev.Host, ev.Until.UTC().Format(time.RFC3339), joinFeedNames(ev.Inputs), ev.Refused, ev.Extensions, instance)
	}
	return fmt.Sprintf("**MARKET FEED RATE LIMITED** [%s] host %s answered HTTP 429; every feed read to this host waits until %s. Refused inputs: %s. Consumers hold entries on those inputs; protection continues on verified inputs (instance %s).",
		source, ev.Host, ev.Until.UTC().Format(time.RFC3339), joinFeedNames(ev.Inputs), instance)
}

type feedAlertProducer struct {
	delivery *alertDeliveryService
	notifier *MultiNotifier
	logf     func(string, ...any)
}

func (p feedAlertProducer) send(msg string) {
	for _, d := range p.notifier.ownerDMDestinations() {
		route := d.route()
		admission := p.delivery.submit(alertRequest{Feature: alertFeatureFeed, Route: route, Content: msg, OnResult: func(res alertResult) {
			if res.Outcome != notifybroker.SendOutcomeDelivered {
				p.logf("[feed-alert] %s: outcome %s, the alert is not sent again (%s): %s", route, res.Outcome, res.Detail, msg)
			}
		}})
		switch admission.State {
		case alertFull:
			p.logf("[feed-alert] %s: alert queue full (%d); dropped: %s", route, alertFeedQueueLimit, msg)
		case alertStopped:
			p.logf("[feed-alert] %s: the delivery service is stopping; not sent: %s", route, msg)
		}
	}
}

func (o *marketFeedOwner) markRateLimitedLocked(st *feedKeyState, detail string) {
	st.Status = feedStatusRateLimited
	st.StatusDetail = detail
	st.restVerified = false
	if o.fetchSeq == 0 {
		o.fetchSeq = 1
	}
	st.rlSeq = o.fetchSeq
}

func (o *marketFeedOwner) setMidsRateLimited(limited bool) {
	o.feedMu.Lock()
	defer o.feedMu.Unlock()
	o.midsRateLimited = limited
}

func (o *marketFeedOwner) rateLimitedInputs() []string {
	if o == nil {
		return nil
	}
	o.feedMu.Lock()
	defer o.feedMu.Unlock()
	var out []string
	for key, st := range o.keys {
		if st.rlSeq != 0 {
			out = append(out, key.PayloadID())
		}
	}
	for coin, f := range o.funding {
		if need := o.fundingNeeds[coin]; f != nil && (f.scalarLimited && need.Scalar || f.recordsLimited && need.Records) {
			out = append(out, "funding:"+coin)
		}
	}
	for coin, f := range o.accountingFunding {
		if f != nil && f.rateLimited && o.accountingCoins[coin] {
			out = append(out, "accounting_funding:"+coin)
		}
	}
	if o.midsRateLimited && len(o.midCoins) > 0 {
		out = append(out, "mids")
	}
	sort.Strings(out)
	return out
}

func (o *marketFeedOwner) holdMidsWeight(coins []string) {
	o.feedMu.Lock()
	defer o.feedMu.Unlock()
	for _, coin := range coins {
		o.midsWeightHeld[coin] = true
	}
}

func (o *marketFeedOwner) validateMidsWeight(mids map[string]float64) bool {
	o.feedMu.Lock()
	defer o.feedMu.Unlock()
	for coin := range o.midsWeightHeld {
		if !o.midCoins[coin] || isFiniteFeedPrice(mids[coin]) {
			delete(o.midsWeightHeld, coin)
		}
	}
	return len(o.midsWeightHeld) == 0
}

func (o *marketFeedOwner) midsWeightHeldLocked() bool {
	for coin := range o.midsWeightHeld {
		if o.midCoins[coin] {
			return true
		}
	}
	return false
}

func (o *marketFeedOwner) weightInputRequired(input string) bool {
	o.feedMu.Lock()
	defer o.feedMu.Unlock()
	if coin, ok := strings.CutPrefix(input, "accounting_funding:"); ok {
		return o.accountingCoins[coin]
	}
	if coin, ok := strings.CutPrefix(input, "funding:"); ok {
		need := o.fundingNeeds[coin]
		return need.Scalar || need.Records
	}
	switch input {
	case "mids":
		return len(o.midCoins) > 0
	case feedFundingContextInput:
		for _, need := range o.fundingNeeds {
			if need.Scalar {
				return true
			}
		}
		return false
	}
	for key := range o.keys {
		if key.PayloadID() == input {
			return true
		}
	}
	return false
}

func (o *marketFeedOwner) weightRefusedInputs() []string {
	if o == nil {
		return nil
	}
	o.feedMu.Lock()
	defer o.feedMu.Unlock()
	var out []string
	for key, st := range o.keys {
		if st.weightHeld {
			out = append(out, key.PayloadID())
		}
	}
	for coin, f := range o.funding {
		if need := o.fundingNeeds[coin]; f != nil && (f.scalarWeightHeld && need.Scalar || f.recordsWeightHeld && need.Records) {
			out = append(out, "funding:"+coin)
		}
	}
	for coin, f := range o.accountingFunding {
		if f != nil && f.weightHeld && o.accountingCoins[coin] {
			out = append(out, "accounting_funding:"+coin)
		}
	}
	if o.midsWeightHeldLocked() {
		out = append(out, "mids")
	}
	sort.Strings(out)
	return out
}

func feedRateLimitOutstanding(o *marketFeedOwner) map[string][]string {
	return map[string][]string{feedHostOf(hlMainnetURL): o.rateLimitedInputs()}
}

func (o *marketFeedOwner) ledger() *feedRequestLedger {
	o.feedMu.Lock()
	defer o.feedMu.Unlock()
	return o.requestLedger
}

type feedRateLimitLedgerView struct {
	Name      string                    `json:"name"`
	Enforced  bool                      `json:"enforced"`
	RateLimit []feedRateLimitHostStatus `json:"rate_limit"`
	Weight    *feedWeightStatus         `json:"weight,omitempty"`
}

func schedulerFeedRateLimitView() []feedRateLimitLedgerView {
	var out []feedRateLimitLedgerView
	var feedLedger *feedRequestLedger
	if owner, _ := globalMarketFeedStatus.read(); owner != nil {
		feedLedger = owner.ledger()
	}
	if feedLedger != nil {
		st := feedLedger.status()
		out = append(out, feedRateLimitLedgerView{Name: "feed", Enforced: st.Enforced, RateLimit: st.RateLimit, Weight: &st.Weight})
	}
	if lot := hlLotMetadata.requestLedger(); lot != nil && lot != feedLedger {
		st := lot.status()
		out = append(out, feedRateLimitLedgerView{Name: "lot_metadata", Enforced: st.Enforced, RateLimit: st.RateLimit, Weight: &st.Weight})
	}
	if reads := hlReadBudgetState.Load(); reads != nil {
		if reads.ledger != feedLedger && reads.active() {
			st := reads.ledger.status()
			out = append(out, feedRateLimitLedgerView{Name: "hyperliquid_reads", Enforced: st.Enforced, RateLimit: st.RateLimit, Weight: &st.Weight})
		}
		if burst := reads.killSwitch; burst != nil && burst.snapshot().Total > 0 {
			st := burst.status()
			out = append(out, feedRateLimitLedgerView{Name: "kill_switch_positions", Enforced: st.Enforced, RateLimit: st.RateLimit, Weight: &st.Weight})
		}
	}
	for name, l := range hlWeight.openLedgers() {
		if l.snapshot().Total > 0 {
			st := l.status()
			out = append(out, feedRateLimitLedgerView{Name: name, Enforced: st.Enforced, RateLimit: st.RateLimit, Weight: &st.Weight})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	if out == nil {
		out = []feedRateLimitLedgerView{}
	}
	return out
}
