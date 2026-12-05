package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	feedClientDialTimeout   = 2 * time.Second
	feedClientIOTimeout     = 10 * time.Second
	feedClientSlack         = 5 * time.Second
	feedClientBackupReserve = 3 * time.Second
	feedClientProbeFloor    = 2 * time.Second

	feedFetchSealed   = "sealed"
	feedFetchDegraded = "degraded"
)

type sharedFeedEndpoint struct {
	Name   string
	Socket string
}

type feedEndpointError struct {
	Kind   string
	Detail string
}

func (e *feedEndpointError) Error() string {
	return e.Kind + ": " + e.Detail
}

const (
	feedErrTransport    = "unreachable"
	feedErrIncompatible = "incompatible"
	feedErrUnavailable  = "unavailable"
	feedErrPendingLimit = "pending past its give-up time"
	feedErrServer       = "feed error"
	feedErrMalformed    = "malformed"
)

type feedEndpointState struct {
	Name         string `json:"name"`
	Socket       string `json:"socket"`
	LastStatus   string `json:"last_status,omitempty"`
	LastDetail   string `json:"last_detail,omitempty"`
	Incompatible bool   `json:"incompatible,omitempty"`
	Instance     string `json:"instance,omitempty"`
	LastKey      int64  `json:"last_key,omitempty"`
}

type sharedFeedFetchReport struct {
	Key              int64                  `json:"key"`
	Status           string                 `json:"status"`
	Endpoint         string                 `json:"endpoint,omitempty"`
	Source           string                 `json:"source,omitempty"`
	Instance         string                 `json:"instance,omitempty"`
	Generation       uint64                 `json:"generation,omitempty"`
	Hash             string                 `json:"hash,omitempty"`
	Bytes            int                    `json:"bytes,omitempty"`
	SealedAtMs       int64                  `json:"sealed_at_ms,omitempty"`
	KeysTotal        int                    `json:"keys_total"`
	KeysReady        int                    `json:"keys_ready"`
	Gaps             []string               `json:"gaps,omitempty"`
	Reason           string                 `json:"reason,omitempty"`
	Attempts         []string               `json:"attempts,omitempty"`
	WaitedMs         int64                  `json:"waited_ms"`
	AtUnix           int64                  `json:"at"`
	FillRequest      string                 `json:"fill_request,omitempty"`
	BackupEndpoint   string                 `json:"backup_endpoint,omitempty"`
	BackupSource     string                 `json:"backup_source,omitempty"`
	BackupInstance   string                 `json:"backup_instance,omitempty"`
	BackupGeneration uint64                 `json:"backup_generation,omitempty"`
	BackupHash       string                 `json:"backup_hash,omitempty"`
	BackupSealedAtMs int64                  `json:"backup_sealed_at_ms,omitempty"`
	Filled           []string               `json:"filled,omitempty"`
	FillDetails      []sharedFeedKeyFill    `json:"fill_details,omitempty"`
	Unready          []sharedFeedUnreadyKey `json:"unready,omitempty"`
	Alerts           []string               `json:"-"`
}

type sharedFeedKeyFill struct {
	Key            string `json:"key"`
	PrimaryStatus  string `json:"primary_status"`
	PrimaryDetail  string `json:"primary_detail,omitempty"`
	BackupBars     int    `json:"backup_bars"`
	BackupRequired int    `json:"backup_required"`
}

type sharedFeedUnreadyKey struct {
	Key          string `json:"key"`
	Status       string `json:"status"`
	Detail       string `json:"detail,omitempty"`
	BackupStatus string `json:"backup_status,omitempty"`
	BackupDetail string `json:"backup_detail,omitempty"`
}

type feedKeyFallback struct {
	Key            string `json:"key"`
	StartKey       int64  `json:"start_key"`
	StartedAt      int64  `json:"started_at"`
	LastKey        int64  `json:"last_key"`
	Cycles         int    `json:"cycles"`
	PrimaryStatus  string `json:"primary_status"`
	PrimaryDetail  string `json:"primary_detail,omitempty"`
	BackupInstance string `json:"backup_instance"`
}

type sharedFeedClient struct {
	endpoints []sharedFeedEndpoint
	dial      func(ctx context.Context, path string) (net.Conn, error)
	clock     func() time.Time
	sleep     func(ctx context.Context, d time.Duration) error

	settle  time.Duration
	prepare time.Duration
	grace   time.Duration

	mu       sync.Mutex
	states   map[string]*feedEndpointState
	outage   bool
	servedBy string
	lastGaps string
	last     *sharedFeedFetchReport
	fallback map[marketFeedKey]*feedKeyFallback
	fillSlow string
}

func newSharedFeedClient(cfg *Config) *sharedFeedClient {
	primary, backup := cfg.sharedMarketFeedSockets()
	eps := []sharedFeedEndpoint{{Name: "primary", Socket: primary}}
	if backup != "" {
		eps = append(eps, sharedFeedEndpoint{Name: "backup", Socket: backup})
	}
	return newSharedFeedClientWithEndpoints(eps)
}

func newSharedFeedClientWithEndpoints(eps []sharedFeedEndpoint) *sharedFeedClient {
	c := &sharedFeedClient{
		endpoints: eps,
		dial: func(ctx context.Context, path string) (net.Conn, error) {
			d := net.Dialer{Timeout: feedClientDialTimeout}
			return d.DialContext(ctx, "unix", path)
		},
		clock:    func() time.Time { return time.Now().UTC() },
		sleep:    sleepCtx,
		settle:   feedSealSettleDelay,
		prepare:  feedSealPrepareBudget,
		grace:    feedSealPublishGrace,
		states:   make(map[string]*feedEndpointState, len(eps)),
		fallback: make(map[marketFeedKey]*feedKeyFallback),
	}
	for _, ep := range eps {
		c.states[ep.Name] = &feedEndpointState{Name: ep.Name, Socket: ep.Socket}
	}
	return c
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (c *sharedFeedClient) giveUpWindow() time.Duration {
	return c.settle + c.prepare + c.grace + feedClientSlack
}

func (c *sharedFeedClient) giveUpAt(key int64) time.Time {
	return time.Unix(key, 0).UTC().Add(c.giveUpWindow())
}

func sharedFeedScheduleFor(cfg *Config, client *sharedFeedClient) *sharedFeedSchedule {
	if client == nil || !cfg.marketFeedSharedEnabled() {
		return nil
	}
	return &sharedFeedSchedule{Cadences: feedConsumerCadences(cfg), Window: client.giveUpWindow()}
}

func sharedFeedSkipLines(stale map[int64][]string, logged map[int64]bool, now time.Time, cadences []int) []string {
	for k := range logged {
		if k < now.Unix()-2*86400 {
			delete(logged, k)
		}
	}
	keys := make([]int64, 0, len(stale))
	for k := range stale {
		if !logged[k] {
			keys = append(keys, k)
		}
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		logged[k] = true
		out = append(out, fmt.Sprintf("[feed-audit] key=%d status=skipped strategies=%d ids=%s cadences=%s at=%d reason=%q",
			k, len(stale[k]), strings.Join(stale[k], ","), joinInts(cadences), now.Unix(),
			"the key passed its give-up time before this consumer evaluated it; its strategies run on the next fresh key and never on this seal"))
	}
	return out
}

func (c *sharedFeedClient) roundTrip(ctx context.Context, socket string, req feedWireRequest) (feedWireHeader, []byte, error) {
	var h feedWireHeader
	conn, err := c.dial(ctx, socket)
	if err != nil {
		return h, nil, &feedEndpointError{Kind: feedErrTransport, Detail: err.Error()}
	}
	defer conn.Close()
	ioDeadline := c.clock().Add(feedClientIOTimeout)
	if cd, ok := ctx.Deadline(); ok && cd.Before(ioDeadline) {
		ioDeadline = cd
	}
	_ = conn.SetDeadline(ioDeadline)
	if err := writeFeedJSONFrame(conn, req); err != nil {
		return h, nil, &feedEndpointError{Kind: feedErrTransport, Detail: fmt.Sprintf("send request: %v", err)}
	}
	blob, err := readFeedFrame(conn, feedWireMaxHeaderBytes)
	if err != nil {
		return h, nil, &feedEndpointError{Kind: feedErrTransport, Detail: fmt.Sprintf("read reply: %v", err)}
	}
	var head struct {
		V              int `json:"v"`
		SealVersion    int `json:"seal_version"`
		PayloadVersion int `json:"payload_version"`
	}
	if err := json.Unmarshal(blob, &head); err != nil {
		return h, nil, &feedEndpointError{Kind: feedErrMalformed, Detail: fmt.Sprintf("reply header: %v", err)}
	}
	if head.V != feedWireVersion || !feedSealVersionSupported(head.SealVersion) || head.PayloadVersion != marketSnapshotVersion {
		return h, nil, &feedEndpointError{Kind: feedErrIncompatible, Detail: fmt.Sprintf(
			"feed speaks wire v%d, seal v%d, payload v%d; this consumer needs wire v%d, seal v%d through v%d, payload v%d",
			head.V, head.SealVersion, head.PayloadVersion, feedWireVersion, feedSealVersionBase, feedSealVersionFunding, marketSnapshotVersion)}
	}
	if err := decodeFeedStrict(blob, &h); err != nil {
		return h, nil, &feedEndpointError{Kind: feedErrMalformed, Detail: fmt.Sprintf("reply header: %v", err)}
	}
	if h.Status != feedWireStatusSealed {
		return h, nil, nil
	}
	if h.Bytes <= 0 || h.Bytes > feedSealMaxBytes {
		return h, nil, &feedEndpointError{Kind: feedErrMalformed, Detail: fmt.Sprintf("sealed reply announces %d bytes", h.Bytes)}
	}
	body, err := readFeedFrame(conn, feedSealMaxBytes)
	if err != nil {
		return h, nil, &feedEndpointError{Kind: feedErrTransport, Detail: fmt.Sprintf("read seal: %v", err)}
	}
	if len(body) != h.Bytes {
		return h, nil, &feedEndpointError{Kind: feedErrMalformed, Detail: fmt.Sprintf("seal is %d bytes, header announced %d", len(body), h.Bytes)}
	}
	return h, body, nil
}

func (c *sharedFeedClient) fetchFrom(ctx context.Context, ep sharedFeedEndpoint, key int64, giveUp time.Time) (*feedSealDoc, feedWireHeader, error) {
	req := feedWireRequest{V: feedWireVersion, Op: feedWireOpSnapshot, Key: key}
	for {
		h, body, err := c.roundTrip(ctx, ep.Socket, req)
		if err != nil {
			return nil, h, err
		}
		switch h.Status {
		case feedWireStatusSealed:
			if h.Key != key {
				return nil, h, &feedEndpointError{Kind: feedErrMalformed, Detail: fmt.Sprintf("reply for key %d, requested %d", h.Key, key)}
			}
			if got := feedSealHash(body); got != h.Hash {
				return nil, h, &feedEndpointError{Kind: feedErrMalformed, Detail: fmt.Sprintf("seal hash %s does not match the announced %s", got, h.Hash)}
			}
			doc, derr := decodeFeedSeal(body, key)
			if derr != nil {
				return nil, h, &feedEndpointError{Kind: feedErrMalformed, Detail: derr.Error()}
			}
			if doc.Instance != h.Instance || doc.Generation != h.Generation || doc.Source != h.Source || doc.SealedAtMs != h.SealedAtMs || doc.V != h.SealVersion {
				return nil, h, &feedEndpointError{Kind: feedErrMalformed, Detail: "seal metadata does not match its reply header"}
			}
			return doc, h, nil
		case feedWireStatusPending:
			wait := time.Duration(h.RetryAfterMs) * time.Millisecond
			if wait < feedPendingRetryFloor {
				wait = feedPendingRetryFloor
			}
			if wait > feedPendingRetryCap {
				wait = feedPendingRetryCap
			}
			limit := giveUp
			if h.GiveUpAtMs > 0 {
				if feedGive := time.UnixMilli(h.GiveUpAtMs).UTC(); feedGive.Before(limit) {
					limit = feedGive
				}
			}
			if !c.clock().Add(wait).Before(limit) {
				return nil, h, &feedEndpointError{Kind: feedErrPendingLimit, Detail: fmt.Sprintf("key %d still pending at %s", key, limit.Format(time.RFC3339))}
			}
			if err := c.sleep(ctx, wait); err != nil {
				return nil, h, &feedEndpointError{Kind: feedErrTransport, Detail: err.Error()}
			}
		case feedWireStatusUnavailable:
			return nil, h, &feedEndpointError{Kind: feedErrUnavailable, Detail: h.Detail}
		case feedWireStatusError:
			return nil, h, &feedEndpointError{Kind: feedErrServer, Detail: h.Detail}
		default:
			return nil, h, &feedEndpointError{Kind: feedErrMalformed, Detail: fmt.Sprintf("unknown reply status %q", h.Status)}
		}
	}
}

func (c *sharedFeedClient) Fetch(ctx context.Context, key int64, reqs cycleMarketRequirements) (*marketSnapshot, sharedFeedFetchReport) {
	started := c.clock()
	giveUp := c.giveUpAt(key)
	report := sharedFeedFetchReport{Key: key}
	var snap *marketSnapshot
	served := -1
	for i, ep := range c.endpoints {
		if !c.clock().Before(giveUp) {
			err := &feedEndpointError{Kind: feedErrPendingLimit, Detail: fmt.Sprintf("key %d give-up time %s passed before this endpoint was asked", key, giveUp.Format(time.RFC3339))}
			c.recordEndpoint(ep, key, feedWireHeader{}, err, &report)
			report.Attempts = append(report.Attempts, fmt.Sprintf("%s=%v", ep.Name, err))
			continue
		}
		epGiveUp := giveUp
		epCtx, cancel := ctx, context.CancelFunc(func() {})
		if i < len(c.endpoints)-1 {
			epGiveUp = giveUp.Add(-feedClientBackupReserve)
			bound := epGiveUp
			if floor := c.clock().Add(feedClientProbeFloor); floor.After(bound) {
				bound = floor
			}
			if bound.After(giveUp) {
				bound = giveUp
			}
			epCtx, cancel = c.clockDeadlineCtx(ctx, bound)
		}
		doc, h, err := c.fetchFrom(epCtx, ep, key, epGiveUp)
		cancel()
		c.recordEndpoint(ep, key, h, err, &report)
		if err != nil {
			report.Attempts = append(report.Attempts, fmt.Sprintf("%s=%v", ep.Name, err))
			continue
		}
		report.Attempts = append(report.Attempts, ep.Name+"=sealed")
		snap = doc.snapshot()
		served = i
		report.Status = feedFetchSealed
		report.Endpoint = ep.Name
		report.Source = doc.Source
		report.Instance = doc.Instance
		report.Generation = doc.Generation
		report.Hash = h.Hash
		report.Bytes = h.Bytes
		report.SealedAtMs = doc.SealedAtMs
		report.KeysTotal = len(doc.Keys)
		for _, k := range doc.Keys {
			if k.Readiness.Ready {
				report.KeysReady++
			}
		}
		break
	}
	var primaryReady, filled []marketFeedKey
	stopping := false
	if snap == nil {
		snap = degradedSharedSnapshot(key, c.clock())
		report.Status = feedFetchDegraded
		report.Reason = "no endpoint served a compatible seal: " + strings.Join(report.Attempts, "; ")
		if ctx.Err() != nil {
			stopping = true
			report.Reason = "the consumer is stopping; " + report.Reason
		}
	} else {
		required := cycleRequirementKeys(reqs)
		var backupDoc *feedSealDoc
		if served == 0 && len(c.endpoints) > 1 {
			fillSet := unreadyCandleKeys(snap, required)
			if len(fillSet) == 0 {
				report.FillRequest = "none"
			} else {
				backupDoc = c.fetchFill(ctx, c.endpoints[1], key, giveUp, &report)
				if backupDoc != nil {
					primaryEntries := make(map[marketFeedKey]*marketSnapshotKey, len(fillSet))
					for _, k := range fillSet {
						primaryEntries[k] = snap.keys[k]
					}
					filled = applyKeyFills(snap, backupDoc, c.endpoints[1].Name, fillSet)
					for _, k := range filled {
						st, detail := sharedFeedEntryStatus(primaryEntries[k])
						e := snap.keys[k]
						report.Filled = append(report.Filled, k.PayloadID())
						report.FillDetails = append(report.FillDetails, sharedFeedKeyFill{
							Key: k.PayloadID(), PrimaryStatus: st, PrimaryDetail: detail,
							BackupBars: e.Readiness.Bars, BackupRequired: e.Readiness.Required,
						})
					}
				}
			}
			for _, k := range required {
				if !containsFeedKey(fillSet, k) {
					primaryReady = append(primaryReady, k)
				}
			}
		}
		report.Unready = sharedFeedUnreadyKeys(snap, required, backupDoc)
		report.Gaps = applySealCoverage(snap, reqs)
	}
	report.WaitedMs = c.clock().Sub(started).Milliseconds()
	report.AtUnix = started.Unix()

	c.mu.Lock()
	switch {
	case stopping:
	case report.Status == feedFetchDegraded && !c.outage:
		c.outage = true
		report.Alerts = append(report.Alerts, fmt.Sprintf("**SHARED MARKET FEED OUTAGE** key %d: %s. Entries are held; closes, stops, ratchet and protection continue on verified inputs.", key, strings.Join(report.Attempts, "; ")))
	case report.Status == feedFetchSealed && c.outage:
		c.outage = false
		report.Alerts = append(report.Alerts, fmt.Sprintf("**SHARED MARKET FEED RECOVERED** key %d served by %s (source %s, instance %s, generation %d).", key, report.Endpoint, report.Source, report.Instance, report.Generation))
	}
	if report.Status == feedFetchSealed {
		prev := c.servedBy
		c.servedBy = report.Endpoint
		primary := c.endpoints[0].Name
		switch {
		case report.Endpoint != primary && prev != report.Endpoint:
			why := "no attempt recorded"
			if len(report.Attempts) > 0 {
				why = report.Attempts[0]
			}
			report.Alerts = append(report.Alerts, fmt.Sprintf("**SHARED MARKET FEED FAILOVER** key %d served by %s (source %s, instance %s, generation %d, hash %s); the %s endpoint did not serve it (%s).",
				key, report.Endpoint, report.Source, report.Instance, report.Generation, report.Hash, primary, why))
		case report.Endpoint == primary && prev != "" && prev != primary:
			report.Alerts = append(report.Alerts, fmt.Sprintf("**SHARED MARKET FEED PRIMARY RESTORED** key %d served by %s again (source %s, instance %s, generation %d, hash %s).",
				key, primary, report.Source, report.Instance, report.Generation, report.Hash))
		}
	} else if !stopping {
		c.servedBy = ""
	}
	if report.Status == feedFetchSealed {
		gaps := strings.Join(report.Gaps, "; ")
		if gaps != c.lastGaps {
			if gaps != "" {
				report.Alerts = append(report.Alerts, fmt.Sprintf("**SHARED MARKET FEED COVERAGE GAP** key %d: %s. Affected strategies hold entries; reload the feed with this consumer's config first.", key, gaps))
			} else {
				report.Alerts = append(report.Alerts, fmt.Sprintf("**SHARED MARKET FEED COVERAGE RESTORED** key %d: the seal covers every key this consumer needs.", key))
			}
			c.lastGaps = gaps
		}
	}
	if report.Status == feedFetchSealed && served == 0 {
		c.updateFallbackEpisodes(key, snap, filled, primaryReady, &report)
	}
	if report.Status == feedFetchSealed && served > 0 {
		c.fillSlow = ""
	}
	cp := report
	cp.Alerts = nil
	c.last = &cp
	c.mu.Unlock()
	return snap, report
}

func (c *sharedFeedClient) clockDeadlineCtx(ctx context.Context, bound time.Time) (context.Context, context.CancelFunc) {
	return context.WithDeadline(ctx, time.Now().Add(bound.Sub(c.clock())))
}

func (c *sharedFeedClient) fetchFill(ctx context.Context, ep sharedFeedEndpoint, key int64, giveUp time.Time, report *sharedFeedFetchReport) *feedSealDoc {
	name := ep.Name + "(fill)"
	if !c.clock().Before(giveUp) {
		err := &feedEndpointError{Kind: feedErrPendingLimit, Detail: fmt.Sprintf("key %d give-up time %s passed before the fill request", key, giveUp.Format(time.RFC3339))}
		c.recordEndpoint(ep, key, feedWireHeader{}, err, report)
		report.Attempts = append(report.Attempts, fmt.Sprintf("%s=%v", name, err))
		report.FillRequest = err.Error()
		return nil
	}
	c.mu.Lock()
	slow := c.fillSlow
	c.mu.Unlock()
	bound := giveUp
	probing := false
	if slow != "" {
		if probe := c.clock().Add(feedClientProbeFloor); probe.Before(bound) {
			bound, probing = probe, true
		}
	}
	fctx, cancel := c.clockDeadlineCtx(ctx, bound)
	doc, h, err := c.fetchFrom(fctx, ep, key, bound)
	cancel()
	answered := h.Status != ""
	var ee *feedEndpointError
	if probing && answered && errors.As(err, &ee) && ee.Kind == feedErrPendingLimit && c.clock().Before(giveUp) {
		probing = false
		fctx, cancel = c.clockDeadlineCtx(ctx, giveUp)
		doc, h, err = c.fetchFrom(fctx, ep, key, giveUp)
		cancel()
	}
	c.recordEndpoint(ep, key, h, err, report)
	c.mu.Lock()
	c.fillSlow = ""
	if !answered && errors.As(err, &ee) && ee.Kind == feedErrTransport {
		c.fillSlow = ee.Kind
	}
	c.mu.Unlock()
	if err != nil {
		report.Attempts = append(report.Attempts, fmt.Sprintf("%s=%v", name, err))
		report.FillRequest = err.Error()
		if probing {
			report.FillRequest = fmt.Sprintf("probe %s after an earlier fill request ended %s: %v", feedClientProbeFloor, slow, err)
		}
		return nil
	}
	report.Attempts = append(report.Attempts, name+"=sealed")
	report.FillRequest = feedFetchSealed
	report.BackupEndpoint = ep.Name
	report.BackupSource = doc.Source
	report.BackupInstance = doc.Instance
	report.BackupGeneration = doc.Generation
	report.BackupHash = h.Hash
	report.BackupSealedAtMs = doc.SealedAtMs
	return doc
}

func cycleRequirementKeys(reqs cycleMarketRequirements) []marketFeedKey {
	out := make([]marketFeedKey, 0, len(reqs.Keys))
	for _, cr := range reqs.Keys {
		out = append(out, cr.Key)
	}
	return out
}

func containsFeedKey(keys []marketFeedKey, k marketFeedKey) bool {
	for _, x := range keys {
		if x == k {
			return true
		}
	}
	return false
}

func unreadyCandleKeys(snap *marketSnapshot, keys []marketFeedKey) []marketFeedKey {
	var out []marketFeedKey
	for _, k := range keys {
		if entry, ok := snap.keys[k]; !ok || entry == nil || !entry.Readiness.Ready {
			out = append(out, k)
		}
	}
	return out
}

func applyKeyFills(snap *marketSnapshot, doc *feedSealDoc, endpoint string, fillSet []marketFeedKey) []marketFeedKey {
	want := make(map[marketFeedKey]bool, len(fillSet))
	for _, k := range fillSet {
		want[k] = true
	}
	var filled []marketFeedKey
	for _, sk := range doc.Keys {
		if !sk.Readiness.Ready {
			continue
		}
		key, entry := sk.snapshotKey()
		if !want[key] {
			continue
		}
		entry.FilledFrom = endpoint
		snap.keys[key] = entry
		filled = append(filled, key)
		delete(want, key)
	}
	sort.Slice(filled, func(i, j int) bool { return marketFeedKeyLess(filled[i], filled[j]) })
	return filled
}

func sharedFeedEntryStatus(entry *marketSnapshotKey) (string, string) {
	if entry == nil {
		return "missing", "the key is not in the seal"
	}
	st := string(entry.Readiness.Status)
	if st == "" {
		st = "not_ready"
	}
	return st, entry.Readiness.Detail
}

func sharedFeedUnreadyKeys(snap *marketSnapshot, keys []marketFeedKey, backup *feedSealDoc) []sharedFeedUnreadyKey {
	var backupStatus map[marketFeedKey]feedSealReadiness
	if backup != nil {
		backupStatus = make(map[marketFeedKey]feedSealReadiness, len(backup.Keys))
		for _, sk := range backup.Keys {
			backupStatus[marketFeedKey{Host: sk.Host, Namespace: sk.Namespace, Symbol: sk.Symbol, Timeframe: sk.Timeframe}] = sk.Readiness
		}
	}
	var out []sharedFeedUnreadyKey
	for _, k := range unreadyCandleKeys(snap, keys) {
		st, detail := sharedFeedEntryStatus(snap.keys[k])
		u := sharedFeedUnreadyKey{Key: k.PayloadID(), Status: st, Detail: detail}
		if backup != nil {
			if r, ok := backupStatus[k]; ok {
				u.BackupStatus, u.BackupDetail = r.Status, r.Detail
			} else {
				u.BackupStatus, u.BackupDetail = "missing", "the key is not in the seal"
			}
		}
		out = append(out, u)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

func (c *sharedFeedClient) updateFallbackEpisodes(key int64, snap *marketSnapshot, filled, primaryReady []marketFeedKey, report *sharedFeedFetchReport) {
	details := make(map[string]sharedFeedKeyFill, len(report.FillDetails))
	for _, d := range report.FillDetails {
		details[d.Key] = d
	}
	var started, ended []marketFeedKey
	for _, k := range filled {
		entry, ok := snap.keys[k]
		if !ok || entry == nil || entry.FilledFrom == "" {
			continue
		}
		if ep, open := c.fallback[k]; open {
			ep.LastKey = key
			ep.Cycles++
			ep.BackupInstance = report.BackupInstance
			continue
		}
		d := details[k.PayloadID()]
		c.fallback[k] = &feedKeyFallback{
			Key: k.PayloadID(), StartKey: key, StartedAt: c.clock().Unix(), LastKey: key, Cycles: 1,
			PrimaryStatus: d.PrimaryStatus, PrimaryDetail: d.PrimaryDetail, BackupInstance: report.BackupInstance,
		}
		started = append(started, k)
	}
	for _, k := range primaryReady {
		if _, open := c.fallback[k]; open {
			delete(c.fallback, k)
			ended = append(ended, k)
		}
	}
	if len(started) > 0 {
		parts := make([]string, 0, len(started))
		for _, k := range started {
			d := details[k.PayloadID()]
			why := d.PrimaryStatus
			if d.PrimaryDetail != "" {
				why += ": " + d.PrimaryDetail
			}
			parts = append(parts, fmt.Sprintf("%s (primary %s; backup %d bars, required %d)", k.PayloadID(), why, d.BackupBars, d.BackupRequired))
		}
		report.Alerts = append(report.Alerts, fmt.Sprintf("**SHARED MARKET FEED KEY FALLBACK** key %d: %s. These keys come from the %s seal (source %s, instance %s, generation %d, hash %s); every other input comes from the %s seal (source %s, instance %s, generation %d, hash %s).",
			key, strings.Join(parts, "; "), report.BackupEndpoint, report.BackupSource, report.BackupInstance, report.BackupGeneration, report.BackupHash,
			report.Endpoint, report.Source, report.Instance, report.Generation, report.Hash))
	}
	if len(ended) > 0 {
		ids := make([]string, 0, len(ended))
		for _, k := range ended {
			ids = append(ids, k.PayloadID())
		}
		report.Alerts = append(report.Alerts, fmt.Sprintf("**SHARED MARKET FEED KEY FALLBACK ENDED** key %d: %s come from the %s seal again (source %s, instance %s, generation %d, hash %s).",
			key, strings.Join(ids, ", "), report.Endpoint, report.Source, report.Instance, report.Generation, report.Hash))
	}
}

func (c *sharedFeedClient) closeFallbackEpisodes(req feedRequirements) []string {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var closed []string
	for k := range c.fallback {
		if _, ok := req.Keys[k]; !ok {
			delete(c.fallback, k)
			closed = append(closed, k.PayloadID())
		}
	}
	sort.Strings(closed)
	return closed
}

func (c *sharedFeedClient) recordEndpoint(ep sharedFeedEndpoint, key int64, h feedWireHeader, err error, report *sharedFeedFetchReport) {
	c.mu.Lock()
	defer c.mu.Unlock()
	st := c.states[ep.Name]
	if st == nil {
		st = &feedEndpointState{Name: ep.Name, Socket: ep.Socket}
		c.states[ep.Name] = st
	}
	st.LastKey = key
	if h.Instance != "" {
		st.Instance = h.Instance
	}
	incompatible := st.Incompatible
	if err != nil {
		var fe *feedEndpointError
		if errors.As(err, &fe) {
			st.LastStatus = fe.Kind
			st.LastDetail = fe.Detail
			switch fe.Kind {
			case feedErrIncompatible:
				incompatible = true
			case feedErrUnavailable, feedErrPendingLimit, feedErrServer:
				incompatible = false
			}
		} else {
			st.LastStatus = "error"
			st.LastDetail = err.Error()
		}
	} else {
		st.LastStatus = feedFetchSealed
		st.LastDetail = ""
		incompatible = false
	}
	if incompatible != st.Incompatible {
		st.Incompatible = incompatible
		if incompatible {
			report.Alerts = append(report.Alerts, fmt.Sprintf("**SHARED MARKET FEED INCOMPATIBLE** %s endpoint %s is excluded: %s", ep.Name, ep.Socket, st.LastDetail))
		} else {
			report.Alerts = append(report.Alerts, fmt.Sprintf("**SHARED MARKET FEED COMPATIBLE AGAIN** %s endpoint %s serves this consumer again.", ep.Name, ep.Socket))
		}
	}
}

func degradedSharedSnapshot(key int64, now time.Time) *marketSnapshot {
	return &marketSnapshot{
		CorrectionUnknown: true,
		Version:           marketSnapshotVersion,
		EvaluationID:      feedSealEvaluationID(key),
		SealedAt:          now.UTC(),
		Deadline:          time.Unix(key, 0).UTC(),
		keys:              map[marketFeedKey]*marketSnapshotKey{},
		mids:              map[string]feedMid{},
		funding:           map[string]feedFunding{},
		observations:      map[feedObservationKey]*marketSnapshotObservation{},
		tradeFlows:        map[feedObservationKey]*marketSnapshotTradeFlow{},
		profiles:          map[feedObservationKey]*marketSnapshotProfile{},
		books:             map[feedObservationKey]*marketSnapshotBook{},
		premiums:          map[feedObservationKey]*marketSnapshotPremium{},
		macro:             map[feedMacroKey]*marketSnapshotMacro{},
	}
}

func applySealCoverage(snap *marketSnapshot, reqs cycleMarketRequirements) []string {
	var gaps []string
	for _, cr := range reqs.Keys {
		entry, ok := snap.keys[cr.Key]
		if !ok || entry == nil {
			gaps = append(gaps, fmt.Sprintf("%s is not in the seal", cr.Key.PayloadID()))
			continue
		}
		if entry.Readiness.Required < cr.Required {
			if entry.FilledFrom != "" {
				gaps = append(gaps, fmt.Sprintf("%s lookback %d in the %s seal is below the %d this consumer needs", cr.Key.PayloadID(), entry.Readiness.Required, entry.FilledFrom, cr.Required))
			} else {
				gaps = append(gaps, fmt.Sprintf("%s lookback %d is below the %d this consumer needs", cr.Key.PayloadID(), entry.Readiness.Required, cr.Required))
			}
			delete(snap.keys, cr.Key)
		}
	}
	coins := make([]string, 0, len(reqs.Funding))
	for coin := range reqs.Funding {
		coins = append(coins, coin)
	}
	sort.Strings(coins)
	for _, coin := range coins {
		need := reqs.Funding[coin]
		if !need.Scalar && !need.Records {
			continue
		}
		f, ok := snap.funding[coin]
		switch {
		case !ok:
			gaps = append(gaps, fmt.Sprintf("funding for %s is not in the seal", coin))
		case need.Records && f.RecordsContract != feedFundingRecordsContract:
			gaps = append(gaps, fmt.Sprintf("funding records for %s carry coverage contract %d, want %d", coin, f.RecordsContract, feedFundingRecordsContract))
		}
	}
	obsKeys := make([]feedObservationKey, 0, len(reqs.Observations))
	for k := range reqs.Observations {
		obsKeys = append(obsKeys, k)
	}
	sortFeedObservationKeys(obsKeys)
	for _, k := range obsKeys {
		if k.Kind == feedObservationPerpPremium {
			entry, ok := snap.premiums[k]
			switch {
			case !ok || entry == nil:
				gaps = append(gaps, fmt.Sprintf("%s is not in the seal", k.PayloadID()))
			case entry.WindowMs < reqs.Observations[k]:
				gaps = append(gaps, fmt.Sprintf("%s window %dms is below the %dms this consumer needs", k.PayloadID(), entry.WindowMs, reqs.Observations[k]))
			}
			continue
		}
		if k.Kind == feedObservationTradeFlow {
			flow, ok := snap.tradeFlows[k]
			switch {
			case !ok || flow == nil:
				gaps = append(gaps, fmt.Sprintf("%s is not in the seal", k.PayloadID()))
			case flow.WindowMs < reqs.Observations[k]:
				gaps = append(gaps, fmt.Sprintf("%s window %dms is below the %dms this consumer needs", k.PayloadID(), flow.WindowMs, reqs.Observations[k]))
			}
			continue
		}
		if k.Kind == feedObservationVolumeProfile {
			prof, ok := snap.profiles[k]
			switch {
			case !ok || prof == nil:
				gaps = append(gaps, fmt.Sprintf("%s is not in the seal", k.PayloadID()))
			case prof.WindowMs < reqs.Observations[k]:
				gaps = append(gaps, fmt.Sprintf("%s window %dms is below the %dms this consumer needs", k.PayloadID(), prof.WindowMs, reqs.Observations[k]))
			}
			continue
		}
		entry, ok := snap.observations[k]
		switch {
		case !ok || entry == nil:
			gaps = append(gaps, fmt.Sprintf("%s is not in the seal", k.PayloadID()))
		case entry.WindowMs < reqs.Observations[k]:
			gaps = append(gaps, fmt.Sprintf("%s window %dms is below the %dms this consumer needs", k.PayloadID(), entry.WindowMs, reqs.Observations[k]))
		}
	}
	for _, coin := range reqs.AccountingCoins {
		if _, ok := snap.accountingFunding[coin]; !ok {
			gaps = append(gaps, fmt.Sprintf("accounting funding for %s is not in the seal", coin))
		}
	}
	gaps = append(gaps, applyMacroSealCoverage(snap, reqs)...)
	gaps = append(gaps, applyBookSealCoverage(snap, reqs)...)
	return gaps
}

type feedEndpointDescription struct {
	Endpoint sharedFeedEndpoint
	Describe *feedDescribe
	Header   feedWireHeader
	Err      error
}

func (c *sharedFeedClient) Describe(ctx context.Context) []feedEndpointDescription {
	out := make([]feedEndpointDescription, 0, len(c.endpoints))
	for _, ep := range c.endpoints {
		h, _, err := c.roundTrip(ctx, ep.Socket, feedWireRequest{V: feedWireVersion, Op: feedWireOpDescribe})
		d := feedEndpointDescription{Endpoint: ep, Header: h, Err: err}
		if err == nil {
			if h.Status != feedWireStatusDescribe || h.Describe == nil {
				d.Err = &feedEndpointError{Kind: feedErrMalformed, Detail: fmt.Sprintf("describe returned status %q", h.Status)}
			} else {
				d.Describe = h.Describe
			}
		}
		out = append(out, d)
	}
	return out
}

func sharedFeedCompatibilityLines(prefix string, descs []feedEndpointDescription, req feedRequirements, cadences []int) (lines []string, problems []string) {
	for _, d := range descs {
		if d.Err != nil {
			msg := fmt.Sprintf("%s endpoint %s (%s): %v", d.Endpoint.Name, d.Endpoint.Socket, prefix, d.Err)
			lines = append(lines, "[feed] "+msg)
			problems = append(problems, msg)
			continue
		}
		desc := d.Describe
		lines = append(lines, fmt.Sprintf("[feed] %s endpoint %s: instance=%s source=%s generation=%d serving=%t first_deadline=%d keys=%d cadences=%s",
			d.Endpoint.Name, d.Endpoint.Socket, d.Header.Instance, d.Header.Source, d.Header.Generation, desc.Serving, desc.FirstDeadline, len(desc.Keys), formatDescribeCadences(desc.Cadences)))
		served := make(map[marketFeedKey]int, len(desc.Keys))
		for _, k := range desc.Keys {
			served[marketFeedKey{Host: k.Host, Namespace: k.Namespace, Symbol: k.Symbol, Timeframe: k.Timeframe}] = k.Required
		}
		var gaps []string
		for _, key := range req.Order {
			need := req.Keys[key]
			got, ok := served[key]
			switch {
			case !ok:
				gaps = append(gaps, key.PayloadID()+" not served")
			case got < need:
				gaps = append(gaps, fmt.Sprintf("%s lookback %d < %d", key.PayloadID(), got, need))
			}
		}
		fundingServed := make(map[string]feedDescribeFunding, len(desc.Funding))
		for _, f := range desc.Funding {
			fundingServed[f.Coin] = f
		}
		fundingCoins := make([]string, 0, len(req.Funding))
		for coin := range req.Funding {
			fundingCoins = append(fundingCoins, coin)
		}
		sort.Strings(fundingCoins)
		for _, coin := range fundingCoins {
			need := req.Funding[coin]
			got := fundingServed[coin]
			switch {
			case (need.Scalar && !got.Scalar) || (need.Records && !got.Records):
				gaps = append(gaps, "funding "+coin+" not served")
			case need.Records && got.RecordsContract != feedFundingRecordsContract:
				gaps = append(gaps, fmt.Sprintf("funding records %s coverage contract %d, want %d", coin, got.RecordsContract, feedFundingRecordsContract))
			case need.Records:
				for _, gap := range got.need().covers(need) {
					gaps = append(gaps, fmt.Sprintf("funding records %s reader %s", coin, gap))
				}
			}
		}
		obsServed := make(map[feedObservationKey]int64, len(desc.Observations))
		for _, ob := range desc.Observations {
			if ob.Source != feedObservationSourceFor(ob.Kind) {
				continue
			}
			obsServed[feedObservationKey{Host: ob.Host, Namespace: ob.Namespace, Coin: ob.Coin, Kind: ob.Kind}] = ob.WindowMs
		}
		for _, k := range req.observationKeys() {
			need := req.Observations[k]
			got, ok := obsServed[k]
			switch {
			case !ok:
				gaps = append(gaps, k.PayloadID()+" not served")
			case got < need:
				gaps = append(gaps, fmt.Sprintf("%s window %dms < %dms", k.PayloadID(), got, need))
			}
		}
		gaps = append(gaps, macroCoverageGaps(req, desc.Macro)...)
		gaps = append(gaps, describeBookCoverageGaps(req, desc.Books)...)
		accountingServed := make(map[string]bool, len(desc.AccountingFunding))
		for _, coin := range desc.AccountingFunding {
			accountingServed[coin] = true
		}
		for _, coin := range req.AccountingCoins {
			if !accountingServed[coin] {
				gaps = append(gaps, "accounting funding "+coin+" not served")
			}
		}
		cadenceSet := make(map[int]bool, len(desc.Cadences))
		for _, cd := range desc.Cadences {
			cadenceSet[cd.Seconds] = true
		}
		for _, cd := range cadences {
			if !cadenceSet[cd] {
				gaps = append(gaps, fmt.Sprintf("cadence %ds not scheduled", cd))
			}
		}
		if len(gaps) > 0 {
			msg := fmt.Sprintf("%s endpoint %s (%s) does not cover this consumer: %s; reload the feed with this consumer's config", d.Endpoint.Name, d.Endpoint.Socket, prefix, strings.Join(gaps, ", "))
			lines = append(lines, "[feed] "+msg)
			problems = append(problems, msg)
		} else {
			lines = append(lines, fmt.Sprintf("[feed] %s endpoint covers every key, funding need and cadence of this consumer", d.Endpoint.Name))
		}
	}
	return lines, problems
}

func formatDescribeCadences(cads []feedDescribeCadence) string {
	vals := make([]int, 0, len(cads))
	for _, c := range cads {
		vals = append(vals, c.Seconds)
	}
	return formatCadences(vals)
}

func (c *sharedFeedClient) status() *sharedFeedStatus {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	out := &sharedFeedStatus{Outage: c.outage, ServedBy: c.servedBy}
	names := make([]string, 0, len(c.states))
	for n := range c.states {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		out.Endpoints = append(out.Endpoints, *c.states[n])
	}
	for _, ep := range c.fallback {
		out.Fallbacks = append(out.Fallbacks, *ep)
	}
	sort.Slice(out.Fallbacks, func(i, j int) bool { return out.Fallbacks[i].Key < out.Fallbacks[j].Key })
	if c.last != nil {
		cp := *c.last
		out.Last = &cp
	}
	return out
}

type sharedFeedStatus struct {
	Outage    bool                   `json:"outage"`
	ServedBy  string                 `json:"served_by,omitempty"`
	Endpoints []feedEndpointState    `json:"endpoints"`
	Fallbacks []feedKeyFallback      `json:"key_fallbacks,omitempty"`
	Last      *sharedFeedFetchReport `json:"last,omitempty"`
}

func sharedFeedAuditLine(r sharedFeedFetchReport, strategies int, cadences []int) string {
	gaps := "none"
	if len(r.Gaps) > 0 {
		gaps = strings.Join(r.Gaps, "|")
	}
	if r.Status == feedFetchSealed {
		backupInstance, backupHash := "none", "none"
		if r.BackupHash != "" {
			backupInstance, backupHash = r.BackupInstance, r.BackupHash
		}
		filled := "none"
		if len(r.Filled) > 0 {
			filled = strings.Join(r.Filled, ",")
		}
		unready := "none"
		if len(r.Unready) > 0 {
			ids := make([]string, 0, len(r.Unready))
			for _, u := range r.Unready {
				ids = append(ids, u.Key)
			}
			unready = strings.Join(ids, ",")
		}
		fillRequest := r.FillRequest
		if fillRequest == "" {
			fillRequest = "none"
		}
		return fmt.Sprintf("[feed-audit] key=%d status=sealed endpoint=%s source=%s instance=%s generation=%d hash=%s bytes=%d keys=%d ready=%d strategies=%d cadences=%s at=%d waited_ms=%d backup_instance=%s backup_generation=%d backup_hash=%s filled=%s unready=%s fill_request=%q gaps=%q",
			r.Key, r.Endpoint, r.Source, r.Instance, r.Generation, r.Hash, r.Bytes, r.KeysTotal, r.KeysReady, strategies, joinInts(cadences), r.AtUnix, r.WaitedMs,
			backupInstance, r.BackupGeneration, backupHash, filled, unready, fillRequest, gaps)
	}
	return fmt.Sprintf("[feed-audit] key=%d status=degraded strategies=%d cadences=%s at=%d waited_ms=%d reason=%q",
		r.Key, strategies, joinInts(cadences), r.AtUnix, r.WaitedMs, r.Reason)
}

func joinInts(vals []int) string {
	if len(vals) == 0 {
		return "none"
	}
	parts := make([]string, 0, len(vals))
	for _, v := range vals {
		parts = append(parts, fmt.Sprintf("%d", v))
	}
	return strings.Join(parts, ",")
}

func splitDueByDeadline(due []StrategyConfig, marks map[string]feedEvaluationMark) ([]StrategyConfig, map[string]feedEvaluationMark, time.Time, int) {
	if len(marks) == 0 {
		return due, marks, time.Time{}, 0
	}
	var chosen time.Time
	for _, m := range marks {
		if chosen.IsZero() || m.Deadline.Before(chosen) {
			chosen = m.Deadline
		}
	}
	kept := make([]StrategyConfig, 0, len(due))
	keptMarks := make(map[string]feedEvaluationMark, len(marks))
	deferred := 0
	for _, sc := range due {
		m, isFeed := marks[sc.ID]
		if !isFeed {
			kept = append(kept, sc)
			continue
		}
		if m.Deadline.Equal(chosen) {
			kept = append(kept, sc)
			keptMarks[sc.ID] = m
			continue
		}
		deferred++
	}
	return kept, keptMarks, chosen, deferred
}

func cycleFeedCadences(marks map[string]feedEvaluationMark) []int {
	set := make(map[int]bool)
	for _, m := range marks {
		set[m.IntervalSeconds] = true
	}
	out := make([]int, 0, len(set))
	for v := range set {
		out = append(out, v)
	}
	sort.Ints(out)
	return out
}

func checkSharedFeedCoverage(client *sharedFeedClient, phase string, req feedRequirements, cadences []int, notifier *MultiNotifier) {
	ctx, cancel := context.WithTimeout(shutdownReadOnlyCtx, 2*feedClientIOTimeout)
	defer cancel()
	lines, problems := sharedFeedCompatibilityLines(phase, client.Describe(ctx), req, cadences)
	for _, line := range lines {
		fmt.Println(line)
	}
	if len(problems) == 0 || notifier == nil || !notifier.HasOwner() {
		return
	}
	notifier.SendOwnerDM("**Shared market feed** (" + phase + "): " + strings.Join(problems, "; ") + ". Entries hold for uncovered strategies; this consumer keeps running and retries every cycle.")
}

func feedEffectiveCadences(cfg *Config, intervals map[string]int) []int {
	set := make(map[int]bool)
	for _, sc := range cfg.Strategies {
		if !feedScopedStrategy(sc) || shouldSkipZeroCapital(sc) {
			continue
		}
		set[feedEvaluationInterval(sc, intervals, cfg.IntervalSeconds)] = true
	}
	out := make([]int, 0, len(set))
	for v := range set {
		out = append(out, v)
	}
	sort.Ints(out)
	return out
}

func sharedFeedMarkFallbackLine(key int64, missing []string, prices map[string]float64) string {
	var supplied, absent []string
	for _, coin := range missing {
		if _, ok := prices[coin]; ok {
			supplied = append(supplied, coin)
		} else {
			absent = append(absent, coin)
		}
	}
	sort.Strings(supplied)
	sort.Strings(absent)
	return fmt.Sprintf("[feed-audit] key=%d mark_fallback=%s absent=%s: REST marks outside the seal feed check prices, degraded results and valuation this cycle",
		key, strings.Join(supplied, ","), strings.Join(absent, ","))
}

func (c *sharedFeedClient) primaryEndpointName() string {
	if c == nil || len(c.endpoints) == 0 {
		return ""
	}
	return c.endpoints[0].Name
}
