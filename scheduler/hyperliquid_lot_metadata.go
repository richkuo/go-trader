package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	hlLotMetadataRefreshAfter     = time.Hour
	hlLotMetadataExpiry           = 6 * time.Hour
	hlLotMetadataFetchTimeout     = 10 * time.Second
	hlLotMetadataRetryInitial     = 30 * time.Second
	hlLotMetadataRetryMax         = 10 * time.Minute
	hlLotMetadataMaxResponseBytes = 8 << 20
	hlLotMetadataMaxSzDecimals    = 12
	hlLotMetadataLedgerPerMinute  = 4
)

var hlTestnetURL = "https://api.hyperliquid-testnet.xyz"

func hlInfoEndpoint() string {
	if os.Getenv("HYPERLIQUID_TESTNET") == "1" {
		return hlTestnetURL
	}
	return hlMainnetURL
}

type hlLotKey struct {
	Endpoint string
	Coin     string
}

type hlLotEntry struct {
	SzDecimals int
	Problem    string
	Index      int
	Indexed    bool
}

type hlLotSnapshot struct {
	Endpoint  string
	FetchedAt time.Time
	Coins     map[string]hlLotEntry
}

type hlLotLookup struct {
	Known      bool
	SzDecimals int
	Endpoint   string
	Coin       string
	Reason     string
	Kind       string
}

const (
	hlLotKnown   = "known"
	hlLotCold    = "cold"
	hlLotExpired = "expired"
	hlLotAbsent  = "absent"
	hlLotInvalid = "invalid"
)

func (l hlLotLookup) state() string {
	if l.Known {
		return hlLotKnown
	}
	return l.Kind
}

type hlLotMetadataCache struct {
	mu        sync.Mutex
	clock     func() time.Time
	endpoint  func() string
	fetch     func(ctx context.Context, endpoint string) ([]byte, error)
	logf      func(format string, a ...any)
	baseCtx   context.Context
	snaps     map[string]*hlLotSnapshot
	inflight  map[string]chan struct{}
	retryAt   map[string]time.Time
	retryWait map[string]time.Duration
	lastErr   map[string]string
	outages   map[hlLotKey]string
	frozen    bool
}

var hlLotMetadata = newHLLotMetadataCache(nil)

func newHLLotMetadataCache(ctx context.Context) *hlLotMetadataCache {
	c := &hlLotMetadataCache{
		clock:     func() time.Time { return time.Now() },
		endpoint:  hlInfoEndpoint,
		fetch:     fetchHLLotMetadataRaw,
		logf:      func(format string, a ...any) { fmt.Printf(format+"\n", a...) },
		snaps:     map[string]*hlLotSnapshot{},
		inflight:  map[string]chan struct{}{},
		retryAt:   map[string]time.Time{},
		retryWait: map[string]time.Duration{},
		lastErr:   map[string]string{},
		outages:   map[hlLotKey]string{},
	}
	c.baseCtx = hlLotMetadataLedgerContext(ctx)
	return c
}

const hlFrozenLotEndpoint = "frozen-replay-lot-metadata"

func newFrozenHLLotMetadataCache(coins map[string]int, logf func(format string, a ...any)) *hlLotMetadataCache {
	c := newHLLotMetadataCache(nil)
	c.frozen = true
	c.endpoint = func() string { return hlFrozenLotEndpoint }
	c.fetch = func(context.Context, string) ([]byte, error) {
		return nil, errors.New("the offline replay refuses venue metadata fetches")
	}
	if logf != nil {
		c.logf = logf
	}
	entries := make(map[string]hlLotEntry, len(coins))
	for coin, sz := range coins {
		entries[coin] = hlLotEntry{SzDecimals: sz}
	}
	c.snaps[hlFrozenLotEndpoint] = &hlLotSnapshot{Endpoint: hlFrozenLotEndpoint, Coins: entries}
	return c
}

func hlLotMetadataLedgerContext(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if feedLedgerFrom(ctx) != nil {
		return ctx
	}
	metaWeight, _ := hlInfoWeight("meta", 0)
	local := newFeedRequestLedger(&feedBudgetConfig{PerMinute: hlLotMetadataLedgerPerMinute, Startup: 1,
		WeightPerMinute: feedIntPtr(hlLotMetadataLedgerPerMinute * metaWeight), WeightStartup: feedIntPtr(0), WeightReserve: feedIntPtr(0)}, true, nil)
	local.closeOnSuccess = true
	local.coverage = feedSharedCoverageLotLocal
	local.joinHostPauses(hlProcessHostPauses())
	return withFeedLedger(ctx, local)
}

func (c *hlLotMetadataCache) requestLedger() *feedRequestLedger {
	c.mu.Lock()
	defer c.mu.Unlock()
	return feedLedgerFrom(c.baseCtx)
}

func (c *hlLotMetadataCache) configure(ctx context.Context) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.baseCtx = hlLotMetadataLedgerContext(ctx)
}

func fetchHLLotMetadataRaw(ctx context.Context, endpoint string) ([]byte, error) {
	return hlPostInfoTo(ctx, endpoint, map[string]string{"type": "meta"}, hlLotMetadataMaxResponseBytes)
}

func (c *hlLotMetadataCache) RefreshInBackground() {
	endpoint := c.endpoint()
	c.mu.Lock()
	ctx, done := c.claimLocked(endpoint)
	c.mu.Unlock()
	if done != nil {
		go c.fetchClaimed(ctx, endpoint, done)
	}
}

func (c *hlLotMetadataCache) awaitRefresh(ctx context.Context) error {
	endpoint := c.endpoint()
	c.mu.Lock()
	wait := c.inflight[endpoint]
	c.mu.Unlock()
	if wait != nil {
		select {
		case <-wait:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if e := c.lastErr[endpoint]; e != "" {
		return errors.New(e)
	}
	return nil
}

func (c *hlLotMetadataCache) freshLocked(endpoint string) bool {
	snap := c.snaps[endpoint]
	if snap == nil {
		return false
	}
	age := c.clock().Sub(snap.FetchedAt)
	return age >= 0 && age < hlLotMetadataRefreshAfter
}

func (c *hlLotMetadataCache) claimLocked(endpoint string) (context.Context, chan struct{}) {
	if c.frozen || c.freshLocked(endpoint) || c.inflight[endpoint] != nil {
		return nil, nil
	}
	if at, ok := c.retryAt[endpoint]; ok && c.clock().Before(at) {
		return nil, nil
	}
	done := make(chan struct{})
	c.inflight[endpoint] = done
	return c.baseCtx, done
}

func (c *hlLotMetadataCache) fetchClaimed(ctx context.Context, endpoint string, done chan struct{}) {
	var snap *hlLotSnapshot
	err := errors.New("the refresh did not finish")
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("the refresh panicked: %v", r)
			c.logf("[hl-lot] refresh at %s panicked: %v\n%s", endpoint, r, debug.Stack())
		}
		c.mu.Lock()
		delete(c.inflight, endpoint)
		if err != nil {
			wait := min(max(c.retryWait[endpoint]*2, hlLotMetadataRetryInitial), hlLotMetadataRetryMax)
			c.retryWait[endpoint] = wait
			c.retryAt[endpoint] = c.clock().Add(wait)
			c.lastErr[endpoint] = err.Error()
		} else {
			c.snaps[endpoint] = snap
			delete(c.retryWait, endpoint)
			delete(c.retryAt, endpoint)
			delete(c.lastErr, endpoint)
		}
		c.mu.Unlock()
		close(done)
	}()
	snap, err = c.refresh(ctx, endpoint)
}

func (c *hlLotMetadataCache) refresh(base context.Context, endpoint string) (*hlLotSnapshot, error) {
	ctx, cancel := context.WithTimeout(withFeedInput(withFeedReason(base, string(feedRestLotMeta)), string(feedRestLotMeta)), hlLotMetadataFetchTimeout)
	defer cancel()
	data, err := c.fetch(ctx, endpoint)
	if err != nil {
		return nil, err
	}
	coins, err := parseHLLotMetadata(data)
	if err != nil {
		return nil, err
	}
	return &hlLotSnapshot{Endpoint: endpoint, FetchedAt: c.clock(), Coins: coins}, nil
}

const hlLotMetadataMissingCoinRefresh = time.Minute

func hlLotCoinInPerps(coin string) bool {
	return coin != "" && !strings.HasPrefix(coin, "@") && !strings.Contains(coin, "/")
}

func (c *hlLotMetadataCache) ensureFresh(ctx context.Context, endpoint string, coins ...string) (*hlLotSnapshot, error) {
	if c.frozen {
		return nil, errors.New("the offline replay refuses venue metadata fetches")
	}
	for {
		c.mu.Lock()
		if c.freshLocked(endpoint) {
			snap := c.snaps[endpoint]
			missing := false
			for _, coin := range coins {
				if _, ok := snap.Coins[coin]; !ok && hlLotCoinInPerps(coin) {
					missing = true
				}
			}
			if !missing || c.clock().Sub(snap.FetchedAt) < hlLotMetadataMissingCoinRefresh {
				c.mu.Unlock()
				return snap, nil
			}
		}
		wait := c.inflight[endpoint]
		if wait == nil {
			done := make(chan struct{})
			c.inflight[endpoint] = done
			c.mu.Unlock()
			return c.fetchForRead(ctx, endpoint, done)
		}
		c.mu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (c *hlLotMetadataCache) fetchForRead(ctx context.Context, endpoint string, done chan struct{}) (snap *hlLotSnapshot, err error) {
	err = errors.New("the refresh did not finish")
	defer func() {
		c.mu.Lock()
		delete(c.inflight, endpoint)
		if err == nil {
			c.snaps[endpoint] = snap
			delete(c.retryWait, endpoint)
			delete(c.retryAt, endpoint)
			delete(c.lastErr, endpoint)
		}
		c.mu.Unlock()
		close(done)
	}()
	fetchCtx, cancel := context.WithTimeout(ctx, hlLotMetadataFetchTimeout)
	defer cancel()
	data, err := c.fetch(fetchCtx, endpoint)
	if err != nil {
		return nil, err
	}
	coins, err := parseHLLotMetadata(data)
	if err != nil {
		return nil, err
	}
	return &hlLotSnapshot{Endpoint: endpoint, FetchedAt: c.clock(), Coins: coins}, nil
}

func (s *hlLotSnapshot) lotDecimals(coin string) (int, error) {
	entry, ok := s.Coins[coin]
	if !ok {
		return 0, fmt.Errorf("lot metadata for %s is unknown", coin)
	}
	if entry.Problem != "" {
		return 0, fmt.Errorf("lot metadata for %s is unusable: %s", coin, entry.Problem)
	}
	return entry.SzDecimals, nil
}

func (s *hlLotSnapshot) assetIndex(coin string) (int, error) {
	if coin == "" || strings.HasPrefix(coin, "@") || strings.ContainsAny(coin, "/:") {
		return 0, fmt.Errorf("%q does not name a coin of the main perps universe", coin)
	}
	entry, ok := s.Coins[coin]
	if !ok {
		return 0, fmt.Errorf("the asset index of %s is unknown", coin)
	}
	if !entry.Indexed {
		return 0, fmt.Errorf("the asset index of %s is unusable: %s", coin, entry.Problem)
	}
	return entry.Index, nil
}

func (c *hlLotMetadataCache) Lookup(coin string) hlLotLookup {
	endpoint := c.endpoint()
	c.mu.Lock()
	defer c.mu.Unlock()
	res := c.lookupLocked(endpoint, coin)
	key := hlLotKey{Endpoint: endpoint, Coin: coin}
	if res.Known {
		if prev, was := c.outages[key]; was {
			delete(c.outages, key)
			c.logf("[hl-lot] %s lot size restored at %s (szDecimals=%d) after outage: %s", coin, endpoint, res.SzDecimals, prev)
		}
		return res
	}
	if _, was := c.outages[key]; !was {
		c.outages[key] = res.Reason
		c.logf("[hl-lot] %s lot size unavailable at %s: %s; paper entries, scale-in adds and partial closes hold until it recovers (full closes and stops still run)", coin, endpoint, res.Reason)
	}
	return res
}

func (c *hlLotMetadataCache) Peek(coin string) hlLotLookup {
	if c == nil {
		return hlLotLookup{Coin: coin, Kind: hlLotCold, Reason: "no venue metadata source"}
	}
	endpoint := c.endpoint()
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lookupLocked(endpoint, coin)
}

func (c *hlLotMetadataCache) lookupLocked(endpoint, coin string) hlLotLookup {
	res := hlLotLookup{Endpoint: endpoint, Coin: coin}
	snap := c.snaps[endpoint]
	if snap == nil {
		res.Kind, res.Reason = hlLotCold, "no venue metadata fetched yet"
		if e := c.lastErr[endpoint]; e != "" {
			res.Reason += " (last refresh: " + e + ")"
		}
		return res
	}
	if c.frozen {
		entry, ok := snap.Coins[coin]
		if !ok {
			res.Kind, res.Reason = hlLotAbsent, "coin absent from the frozen replay lot metadata; the offline replay never fetches venue metadata"
			return res
		}
		res.Known = true
		res.SzDecimals = entry.SzDecimals
		return res
	}
	age := c.clock().Sub(snap.FetchedAt)
	if age < 0 || age >= hlLotMetadataExpiry {
		res.Kind, res.Reason = hlLotExpired, fmt.Sprintf("venue metadata expired (age %s, limit %s)", age.Round(time.Second), hlLotMetadataExpiry)
		if e := c.lastErr[endpoint]; e != "" {
			res.Reason += " (last refresh: " + e + ")"
		}
		return res
	}
	entry, ok := snap.Coins[coin]
	if !ok {
		res.Kind, res.Reason = hlLotAbsent, "coin absent from the venue perps universe"
		return res
	}
	if entry.Problem != "" {
		res.Kind, res.Reason = hlLotInvalid, entry.Problem
		return res
	}
	res.Known = true
	res.SzDecimals = entry.SzDecimals
	return res
}

func parseHLLotMetadata(data []byte) (map[string]hlLotEntry, error) {
	var top map[string]json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&top); err != nil {
		return nil, fmt.Errorf("parse meta: %w", err)
	}
	rawUniverse, ok := top["universe"]
	if !ok {
		return nil, errors.New("meta response has no universe")
	}
	var universe []map[string]json.RawMessage
	if err := json.Unmarshal(rawUniverse, &universe); err != nil {
		return nil, fmt.Errorf("parse meta universe: %w", err)
	}
	if len(universe) == 0 {
		return nil, errors.New("meta universe is empty")
	}
	coins := make(map[string]hlLotEntry, len(universe))
	for index, asset := range universe {
		var name string
		if raw, ok := asset["name"]; !ok || json.Unmarshal(raw, &name) != nil || name == "" {
			continue
		}
		entry := hlLotEntry{Index: index, Indexed: true}
		if sz, problem := parseHLSzDecimals(asset["szDecimals"]); problem != "" {
			entry.Problem = problem
		} else {
			entry.SzDecimals = sz
		}
		if _, dup := coins[name]; dup {
			coins[name] = hlLotEntry{Problem: "duplicate venue universe entries for the coin"}
			continue
		}
		coins[name] = entry
	}
	return coins, nil
}

func parseHLSzDecimals(raw json.RawMessage) (int, string) {
	text := strings.TrimSpace(string(raw))
	if text == "" {
		return 0, "szDecimals absent"
	}
	if text == "null" {
		return 0, "szDecimals is null"
	}
	if text[0] != '-' && (text[0] < '0' || text[0] > '9') {
		return 0, fmt.Sprintf("szDecimals %s is not a number", text)
	}
	v, err := strconv.ParseInt(text, 10, 64)
	if err != nil {
		return 0, fmt.Sprintf("szDecimals %s is not an integer", text)
	}
	if v < 0 || v > hlLotMetadataMaxSzDecimals {
		return 0, fmt.Sprintf("szDecimals %d is outside 0..%d", v, hlLotMetadataMaxSzDecimals)
	}
	return int(v), ""
}
