package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"sort"
	"sync"
	"time"
)

const (
	driftVenueLockoutFile      = "venue_lockout.json"
	driftVenueLockoutAfter     = 30 * time.Minute
	driftVenueDefaultWait      = 600 * time.Second
	driftVenueDefaultPoll      = 250 * time.Millisecond
	driftVenueCandleChunkBars  = 4998
	driftVenueFundingPageHours = hlFundingRowCap
)

type driftVenueError struct {
	Code   string
	Detail string
}

func (e *driftVenueError) Error() string {
	if e.Detail != "" {
		return e.Code + ": " + e.Detail
	}
	return e.Code
}

type driftVenueLockout struct {
	Host       string `json:"host"`
	Reason     string `json:"reason"`
	RecordedAt string `json:"recorded_at"`
	Until      string `json:"until"`
}

type driftMarketCostValue struct {
	Value  float64 `json:"value"`
	Source string  `json:"source"`
}

type driftMarketCosts struct {
	TakerFeePct            driftMarketCostValue `json:"taker_fee_pct"`
	MakerFeePct            driftMarketCostValue `json:"maker_fee_pct"`
	SlippagePct            driftMarketCostValue `json:"slippage_pct"`
	MinOrderNotionalUSD    driftMarketCostValue `json:"min_order_notional_usd"`
	MinOrderNotionalMargin driftMarketCostValue `json:"min_order_notional_margin"`
	HalfSpreadBps          driftMarketCostValue `json:"half_spread_bps"`
}

func defaultDriftMarketCosts() driftMarketCosts {
	return driftMarketCosts{
		TakerFeePct:            driftMarketCostValue{Value: HyperliquidTakerFeePct, Source: "scheduler/fees.go:HyperliquidTakerFeePct"},
		MakerFeePct:            driftMarketCostValue{Value: HyperliquidMakerFeePct, Source: "scheduler/fees.go:HyperliquidMakerFeePct"},
		SlippagePct:            driftMarketCostValue{Value: SlippagePct, Source: "scheduler/fees.go:SlippagePct"},
		MinOrderNotionalUSD:    driftMarketCostValue{Value: hlVenueMinOrderNotionalUSD, Source: "scheduler/hyperliquid_shared_close_floor.go:hlVenueMinOrderNotionalUSD"},
		MinOrderNotionalMargin: driftMarketCostValue{Value: hlVenueMinOrderNotionalMargin, Source: "scheduler/hyperliquid_shared_close_floor.go:hlVenueMinOrderNotionalMargin"},
		HalfSpreadBps:          driftMarketCostValue{Value: 0, Source: "unmeasured: l2Book has no weight rule"},
	}
}

type driftVenueAcquireRequest struct {
	Coin           string
	Interval       string
	CandleStartMs  int64
	CandleEndMs    int64
	FundingStartMs int64
	FundingEndMs   int64
}

type driftVenueAcquireResult struct {
	MetaJSON []byte
	Candles  []hlCandleRaw
	Funding  []feedFundingRecord
	Requests int
	Weight   int
	Costs    driftMarketCosts
}

type driftProtectiveDemand struct {
	KillSwitchHLAccounts int
	ReserveLotMeta       bool
}

func driftProtectiveDemandFromRoster(strategies []StrategyConfig) driftProtectiveDemand {
	var hlReconcileAll []StrategyConfig
	var demand driftProtectiveDemand
	for _, sc := range strategies {
		if sc.Platform == "hyperliquid" && sc.Type == "perps" {
			demand.ReserveLotMeta = true
		}
		if isHLLiveReconcilable(sc) {
			hlReconcileAll = append(hlReconcileAll, sc)
		}
	}
	if len(withoutQuoteOwned(hlReconcileAll, nil)) > 0 {
		demand.KillSwitchHLAccounts = 1
	}
	return demand
}

type driftVenueBudget struct {
	mu                  sync.RWMutex
	ledgerCtx           context.Context
	owner               *marketFeedOwner
	feedMode            string
	lockoutDir          string
	clock               func() time.Time
	waitTimeout         time.Duration
	pollInterval        time.Duration
	protectiveKeep      func() driftProtectiveDemand
	cachedLockoutUntil  time.Time
	cachedLockoutReason string
}

func newDriftVenueBudget(lockoutDir, feedMode string) *driftVenueBudget {
	b := &driftVenueBudget{
		feedMode:     feedMode,
		lockoutDir:   lockoutDir,
		clock:        func() time.Time { return time.Now().UTC() },
		waitTimeout:  driftVenueDefaultWait,
		pollInterval: driftVenueDefaultPoll,
	}
	// Seed the in-memory lockout snapshot once at startup so /status never blocks
	// on venue_lockout.json reads; acquireMarket and venueStatus still read disk
	// fail-closed.
	_, _, _ = b.readLockout(b.now())
	return b
}

func (b *driftVenueBudget) setBudget(ledgerCtx context.Context, owner *marketFeedOwner) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.ledgerCtx = ledgerCtx
	b.owner = owner
}

func (b *driftVenueBudget) setProtectiveKeep(fn func() driftProtectiveDemand) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.protectiveKeep = fn
}

func (b *driftVenueBudget) protectiveDemand() driftProtectiveDemand {
	if b == nil {
		return driftProtectiveDemand{}
	}
	b.mu.RLock()
	fn := b.protectiveKeep
	b.mu.RUnlock()
	if fn == nil {
		return driftProtectiveDemand{}
	}
	return fn()
}

func (b *driftVenueBudget) enforcesVenueBudget() bool {
	ledger, _, feedMode, _, _, _ := b.snapshotConfig()
	return feedMode == "websocket" && ledger != nil && ledger.enforcesSharedWeight()
}

func (b *driftVenueBudget) setCachedLockout(until time.Time, reason string) {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.cachedLockoutUntil = until.UTC()
	b.cachedLockoutReason = reason
	b.mu.Unlock()
}

func (b *driftVenueBudget) activeLockout() (time.Time, string, bool) {
	if b == nil {
		return time.Time{}, "", false
	}
	now := b.now()
	b.mu.RLock()
	until := b.cachedLockoutUntil
	reason := b.cachedLockoutReason
	b.mu.RUnlock()
	if until.IsZero() || !now.Before(until) {
		return time.Time{}, "", false
	}
	return until, reason, true
}

func (b *driftVenueBudget) now() time.Time {
	if b != nil && b.clock != nil {
		return b.clock().UTC()
	}
	return time.Now().UTC()
}

func (b *driftVenueBudget) snapshotConfig() (ledger *feedRequestLedger, owner *marketFeedOwner, feedMode, lockoutDir string, waitTimeout, pollInterval time.Duration) {
	if b == nil {
		return nil, nil, "none", "", driftVenueDefaultWait, driftVenueDefaultPoll
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	ledger = feedLedgerFrom(b.ledgerCtx)
	owner = b.owner
	feedMode = b.feedMode
	if feedMode == "" {
		feedMode = "none"
	}
	lockoutDir = b.lockoutDir
	waitTimeout = b.waitTimeout
	if waitTimeout <= 0 {
		waitTimeout = driftVenueDefaultWait
	}
	pollInterval = b.pollInterval
	if pollInterval <= 0 {
		pollInterval = driftVenueDefaultPoll
	}
	return
}

func (b *driftVenueBudget) readLockout(now time.Time) (*driftVenueLockout, time.Time, error) {
	_, _, _, lockoutDir, _, _ := b.snapshotConfig()
	if lockoutDir == "" {
		return nil, time.Time{}, nil
	}
	root, err := os.OpenRoot(lockoutDir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			b.setCachedLockout(time.Time{}, "")
			return nil, time.Time{}, nil
		}
		return nil, time.Time{}, err
	}
	defer root.Close()
	raw, err := root.ReadFile(driftVenueLockoutFile)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			b.setCachedLockout(time.Time{}, "")
			return nil, time.Time{}, nil
		}
		return nil, time.Time{}, err
	}
	var lo driftVenueLockout
	if err := json.Unmarshal(raw, &lo); err != nil {
		return nil, time.Time{}, fmt.Errorf("parse %s: %w", driftVenueLockoutFile, err)
	}
	until, err := time.Parse(time.RFC3339Nano, lo.Until)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("parse lockout until %q: %w", lo.Until, err)
	}
	if !now.Before(until) {
		b.setCachedLockout(time.Time{}, "")
		return nil, time.Time{}, nil
	}
	b.setCachedLockout(until, lo.Reason)
	return &lo, until.UTC(), nil
}

func (b *driftVenueBudget) writeLockout(host, reason string, pauseUntil, now time.Time) {
	_, _, _, lockoutDir, _, _ := b.snapshotConfig()
	if lockoutDir == "" {
		return
	}
	base := pauseUntil.UTC()
	if base.IsZero() || base.Before(now) {
		base = now.Add(feedRateLimitPause)
	}
	until := base.Add(driftVenueLockoutAfter).UTC()
	if _, existingUntil, err := b.readLockout(now); err == nil && existingUntil.After(until) {
		until = existingUntil
	}
	lo := driftVenueLockout{
		Host:       host,
		Reason:     reason,
		RecordedAt: now.UTC().Format(time.RFC3339Nano),
		Until:      until.Format(time.RFC3339Nano),
	}
	// Update the in-memory lockout cache even before disk persistence so /status
	// reflects the lockout immediately without blocking on filesystem I/O.
	b.setCachedLockout(until, reason)
	data, err := json.MarshalIndent(lo, "", "  ")
	if err != nil {
		return
	}
	data = append(data, '\n')
	if err := os.MkdirAll(lockoutDir, 0o700); err != nil {
		return
	}
	root, err := os.OpenRoot(lockoutDir)
	if err != nil {
		return
	}
	defer root.Close()
	suffix, err := ledgerRandomSuffix()
	if err != nil {
		return
	}
	tmp := "." + driftVenueLockoutFile + "." + suffix + ".tmp"
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		root.Remove(tmp)
		return
	}
	if err := f.Sync(); err != nil {
		f.Close()
		root.Remove(tmp)
		return
	}
	if err := f.Close(); err != nil {
		root.Remove(tmp)
		return
	}
	if err := root.Rename(tmp, driftVenueLockoutFile); err != nil {
		root.Remove(tmp)
		return
	}
	_ = syncRootDir(root)
}

func (b *driftVenueBudget) venueStatus() (mode, reason, lockoutUntil string) {
	ledger, _, feedMode, _, _, _ := b.snapshotConfig()
	mode = feedMode
	if !ledger.enforcesSharedWeight() {
		return mode, "no_enforced_weight_policy", ""
	}
	if hlInfoEndpoint() != hlMainnetURL {
		return mode, "venue_network_unsupported", ""
	}
	now := b.now()
	if _, until, err := b.readLockout(now); err != nil {
		return mode, "venue_lockout", ""
	} else if !until.IsZero() {
		return mode, "venue_lockout", until.Format(time.RFC3339)
	}
	return mode, "", ""
}

const driftKillSwitchReadsPerAccount = 2 // pre-close position read + post-close flat verification

func driftFeedKeepWeightAndReady(owner *marketFeedOwner, now time.Time, protective driftProtectiveDemand) (int, error) {
	keep := 0
	if owner != nil {
		owner.feedMu.Lock()
		defer owner.feedMu.Unlock()

		corrWeight, err := hlInfoWeight("candleSnapshot", feedIncrementalRows)
		if err != nil {
			return 0, err
		}
		maxRecovery := 0
		for k, st := range owner.keys {
			ks := keyReadiness(st, now, owner.connected)
			if !ks.Ready {
				return 0, &driftVenueError{
					Code:   "feed_not_ready",
					Detail: fmt.Sprintf("trading feed key %s is %s", k, ks.Status),
				}
			}
			keep += corrWeight
			target := st.historyTarget
			if target <= 0 {
				target = feedIncrementalRows
			}
			if target > hlCandleRowCap {
				target = hlCandleRowCap
			}
			if rw, rerr := hlInfoWeight("candleSnapshot", target); rerr == nil && rw > maxRecovery {
				maxRecovery = rw
			}
		}
		keep += maxRecovery

		needFundingRecords := len(owner.accountingCoins) > 0
		if len(owner.fundingNeeds) > 0 {
			if fw, ferr := hlInfoWeight("metaAndAssetCtxs", 0); ferr == nil {
				keep += fw
			}
			for _, need := range owner.fundingNeeds {
				if need.Records {
					needFundingRecords = true
					break
				}
			}
		}
		if needFundingRecords {
			if pw, perr := hlInfoWeightAtCap("fundingHistory"); perr == nil {
				keep += pw
			}
		}
		if len(owner.midCoins) > 0 {
			if mw, merr := hlInfoWeight("allMids", 0); merr == nil {
				keep += mw
			}
		}
	}
	if protective.KillSwitchHLAccounts > 0 {
		csWeight, err := hlInfoWeight("clearinghouseState", 0)
		if err != nil {
			return 0, err
		}
		keep += driftKillSwitchReadsPerAccount * protective.KillSwitchHLAccounts * csWeight
	}
	if protective.ReserveLotMeta {
		metaWeight, err := hlInfoWeight("meta", 0)
		if err != nil {
			return 0, err
		}
		keep += metaWeight
	}
	return keep, nil
}

func driftHostNotClear(st feedBudgetStatus, host string) (paused bool, until time.Time, detail string) {
	for _, rl := range st.RateLimit {
		if rl.Host == host && rl.State != feedRateLimitStateClear {
			var u time.Time
			if rl.PausedUntil != "" {
				u, _ = time.Parse(time.RFC3339, rl.PausedUntil)
			}
			return true, u, fmt.Sprintf("host %s rate-limit state is %s", host, rl.State)
		}
	}
	for _, sh := range st.Weight.Shared.Hosts {
		if sh.Host == host && sh.Pause != "" && sh.Pause != feedRateLimitStateClear {
			var u time.Time
			if sh.PausedUntil != "" {
				u, _ = time.Parse(time.RFC3339, sh.PausedUntil)
			}
			return true, u, fmt.Sprintf("shared host %s state is %s", host, sh.Pause)
		}
	}
	return false, time.Time{}, ""
}

func (b *driftVenueBudget) preflightAndKeep(ledger *feedRequestLedger, owner *marketFeedOwner, feedMode, host string) (int, error) {
	if !ledger.enforcesSharedWeight() {
		return 0, &driftVenueError{
			Code:   "no_enforced_weight_policy",
			Detail: fmt.Sprintf("feed mode %q has no enforcing shared request weight ledger", feedMode),
		}
	}
	if hlInfoEndpoint() != hlMainnetURL {
		return 0, &driftVenueError{
			Code:   "venue_network_unsupported",
			Detail: "backtest drift venue reads support mainnet only",
		}
	}
	now := b.now()
	if lo, until, err := b.readLockout(now); err != nil {
		return 0, &driftVenueError{
			Code:   "venue_lockout",
			Detail: fmt.Sprintf("lockout record unreadable: %v", err),
		}
	} else if lo != nil {
		return 0, &driftVenueError{
			Code:   "venue_lockout",
			Detail: fmt.Sprintf("venue reads locked out until %s (%s)", until.Format(time.RFC3339), lo.Reason),
		}
	}
	keep, err := driftFeedKeepWeightAndReady(owner, now, b.protectiveDemand())
	if err != nil {
		return 0, err
	}
	st := ledger.status()
	if st.Weight.Episode.Open {
		return 0, &driftVenueError{
			Code:   "feed_weight_episode_open",
			Detail: "a trading feed weight refusal episode is currently open",
		}
	}
	if paused, until, detail := driftHostNotClear(st, host); paused {
		b.writeLockout(host, "venue_host_paused", until, now)
		return 0, &driftVenueError{Code: "venue_host_paused", Detail: detail}
	}
	return keep, nil
}

func (b *driftVenueBudget) waitForRoom(ctx context.Context, ledger *feedRequestLedger, owner *marketFeedOwner, feedMode, host string, cost int, deadline time.Time, poll time.Duration) (int, error) {
	for {
		keep, err := b.preflightAndKeep(ledger, owner, feedMode, host)
		if err != nil {
			return 0, err
		}
		room, reqRoom := ledger.roomUntil(host, nil, 0, 0)
		if room >= cost+keep && reqRoom >= 1 {
			return keep, nil
		}
		now := time.Now()
		if !now.Before(deadline) {
			return 0, &driftVenueError{
				Code:   "budget_room_unavailable",
				Detail: fmt.Sprintf("residual weight room %d below required %d (cost %d + keep %d)", room, cost+keep, cost, keep),
			}
		}
		wait := poll
		if rem := deadline.Sub(now); rem < wait {
			wait = rem
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return 0, ctx.Err()
		case <-timer.C:
		}
	}
}

func (b *driftVenueBudget) classifyVenueError(ledger *feedRequestLedger, host string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	now := b.now()
	if errors.Is(err, errHLInfoRateLimited) {
		b.writeLockout(host, "venue_rate_limited", ledger.pausedUntil(host), now)
		return &driftVenueError{Code: "venue_rate_limited", Detail: err.Error()}
	}
	var pausedErr *feedHostPausedError
	if errors.As(err, &pausedErr) || errors.Is(err, errFeedHostPaused) {
		until := ledger.pausedUntil(host)
		if pausedErr != nil && !pausedErr.Until.IsZero() {
			until = pausedErr.Until
		}
		b.writeLockout(host, "venue_host_paused", until, now)
		return &driftVenueError{Code: "venue_host_paused", Detail: err.Error()}
	}
	if errors.Is(err, errFeedWeightRefused) || errors.Is(err, errFeedBudgetExhausted) {
		return &driftVenueError{Code: "budget_refused", Detail: err.Error()}
	}
	return &driftVenueError{Code: "venue_request_failed", Detail: err.Error()}
}

func (b *driftVenueBudget) acquireMarket(ctx context.Context, req driftVenueAcquireRequest) (driftVenueAcquireResult, error) {
	ledger, owner, feedMode, _, waitTimeout, poll := b.snapshotConfig()
	host := feedHostOf(hlMainnetURL)
	if _, err := b.preflightAndKeep(ledger, owner, feedMode, host); err != nil {
		return driftVenueAcquireResult{}, err
	}
	intervalMs, ok := hlCandleIntervalMs(req.Interval)
	if !ok || intervalMs <= 0 {
		return driftVenueAcquireResult{}, &driftVenueError{
			Code:   "timeframe_unsupported",
			Detail: fmt.Sprintf("unsupported Hyperliquid interval %q", req.Interval),
		}
	}
	if req.CandleEndMs <= req.CandleStartMs || (req.CandleEndMs-req.CandleStartMs)%intervalMs != 0 {
		return driftVenueAcquireResult{}, &driftVenueError{
			Code:   "interval_invalid",
			Detail: "candle range bounds are not aligned to the strategy timeframe",
		}
	}
	deadline := time.Now().Add(waitTimeout)
	res := driftVenueAcquireResult{Costs: defaultDriftMarketCosts()}

	makeReqCtx := func(keep int) context.Context {
		return withFeedKeepWeight(
			withFeedInput(
				withFeedReason(
					withFeedLedger(ctx, ledger),
					string(feedRestDrift),
				),
				string(feedRestDrift),
			),
			keep,
		)
	}

	// 1. Fetch venue metadata.
	metaCost, err := hlInfoWeight("meta", 0)
	if err != nil {
		return driftVenueAcquireResult{}, &driftVenueError{Code: "budget_refused", Detail: err.Error()}
	}
	keep, err := b.waitForRoom(ctx, ledger, owner, feedMode, host, metaCost, deadline, poll)
	if err != nil {
		return driftVenueAcquireResult{}, err
	}
	metaRaw, err := fetchHLLotMetadataRaw(makeReqCtx(keep), hlMainnetURL)
	if err != nil {
		return driftVenueAcquireResult{}, b.classifyVenueError(ledger, host, err)
	}
	res.MetaJSON = metaRaw
	res.Requests++
	res.Weight += metaCost

	// 2. Fetch candles in chunks of at most driftVenueCandleChunkBars bars.
	candleByOpen := make(map[int64]hlCandleRaw)
	for chunkStart := req.CandleStartMs; chunkStart < req.CandleEndMs; chunkStart += int64(driftVenueCandleChunkBars) * intervalMs {
		lastOpen := chunkStart + int64(driftVenueCandleChunkBars-1)*intervalMs
		if maxOpen := req.CandleEndMs - intervalMs; lastOpen > maxOpen {
			lastOpen = maxOpen
		}
		chunkEnd := lastOpen + intervalMs - 1
		rowBound, rerr := hlCandleRowBound(req.Interval, chunkStart, chunkEnd)
		if rerr != nil {
			return driftVenueAcquireResult{}, &driftVenueError{Code: "interval_invalid", Detail: rerr.Error()}
		}
		cost, cerr := hlInfoWeight("candleSnapshot", rowBound)
		if cerr != nil {
			return driftVenueAcquireResult{}, &driftVenueError{Code: "budget_refused", Detail: cerr.Error()}
		}
		keep, err = b.waitForRoom(ctx, ledger, owner, feedMode, host, cost, deadline, poll)
		if err != nil {
			return driftVenueAcquireResult{}, err
		}
		raws, err := fetchHyperliquidCandleSnapshotFn(makeReqCtx(keep), req.Coin, req.Interval, chunkStart, chunkEnd)
		if err != nil {
			return driftVenueAcquireResult{}, b.classifyVenueError(ledger, host, err)
		}
		res.Requests++
		res.Weight += cost
		for _, bar := range raws {
			if bar.OpenMs < req.CandleStartMs || bar.OpenMs+intervalMs > req.CandleEndMs {
				continue
			}
			if (bar.OpenMs-req.CandleStartMs)%intervalMs != 0 {
				continue
			}
			candleByOpen[bar.OpenMs] = bar
		}
	}

	// Validate candle coverage.
	expectedCandles := int((req.CandleEndMs - req.CandleStartMs) / intervalMs)
	if len(candleByOpen) == 0 {
		return driftVenueAcquireResult{}, &driftVenueError{
			Code:   "market_data_stale",
			Detail: fmt.Sprintf("venue returned no candles for %s %s", req.Coin, req.Interval),
		}
	}
	candles := make([]hlCandleRaw, 0, len(candleByOpen))
	for _, bar := range candleByOpen {
		candles = append(candles, bar)
	}
	sort.Slice(candles, func(i, j int) bool { return candles[i].OpenMs < candles[j].OpenMs })
	lastExpectedOpen := req.CandleEndMs - intervalMs
	if candles[len(candles)-1].OpenMs < lastExpectedOpen {
		return driftVenueAcquireResult{}, &driftVenueError{
			Code:   "market_data_stale",
			Detail: fmt.Sprintf("newest candle open %d precedes last closed bar %d", candles[len(candles)-1].OpenMs, lastExpectedOpen),
		}
	}
	if candles[0].OpenMs > req.CandleStartMs {
		return driftVenueAcquireResult{}, &driftVenueError{
			Code:   "market_history_unavailable",
			Detail: fmt.Sprintf("oldest candle open %d is after required start %d", candles[0].OpenMs, req.CandleStartMs),
		}
	}
	if len(candles) != expectedCandles {
		return driftVenueAcquireResult{}, &driftVenueError{
			Code:   "market_data_missing",
			Detail: fmt.Sprintf("got %d candles, expected %d on grid [%d, %d)", len(candles), expectedCandles, req.CandleStartMs, req.CandleEndMs),
		}
	}
	for i := 0; i < len(candles); i++ {
		wantOpen := req.CandleStartMs + int64(i)*intervalMs
		if candles[i].OpenMs != wantOpen {
			return driftVenueAcquireResult{}, &driftVenueError{
				Code:   "market_data_missing",
				Detail: fmt.Sprintf("candle grid gap at index %d: got %d, want %d", i, candles[i].OpenMs, wantOpen),
			}
		}
	}
	res.Candles = candles

	// 3. Fetch funding history in pages of at most driftVenueFundingPageHours hours.
	fundingByTime := make(map[int64]feedFundingRecord)
	if req.FundingEndMs > req.FundingStartMs {
		for pageStart := req.FundingStartMs; pageStart < req.FundingEndMs; pageStart += int64(driftVenueFundingPageHours) * hlFundingRecordStepMs {
			pageEnd := pageStart + int64(driftVenueFundingPageHours-1)*hlFundingRecordStepMs
			if maxEnd := req.FundingEndMs - hlFundingRecordStepMs; pageEnd > maxEnd {
				pageEnd = maxEnd
			}
			rowBound, rerr := hlFundingRowBound(pageStart, pageEnd)
			if rerr != nil {
				return driftVenueAcquireResult{}, &driftVenueError{Code: "interval_invalid", Detail: rerr.Error()}
			}
			cost, cerr := hlInfoWeight("fundingHistory", rowBound)
			if cerr != nil {
				return driftVenueAcquireResult{}, &driftVenueError{Code: "budget_refused", Detail: cerr.Error()}
			}
			keep, err = b.waitForRoom(ctx, ledger, owner, feedMode, host, cost, deadline, poll)
			if err != nil {
				return driftVenueAcquireResult{}, err
			}
			recs, err := fetchHyperliquidFundingHistoryFn(makeReqCtx(keep), req.Coin, pageStart, pageEnd)
			if err != nil {
				return driftVenueAcquireResult{}, b.classifyVenueError(ledger, host, err)
			}
			res.Requests++
			res.Weight += cost
			for _, rec := range recs {
				if rec.TimeMs < req.FundingStartMs || rec.TimeMs >= req.FundingEndMs {
					continue
				}
				fundingByTime[rec.TimeMs] = rec
			}
		}

		expectedFunding := int((req.FundingEndMs - req.FundingStartMs) / hlFundingRecordStepMs)
		if len(fundingByTime) == 0 {
			return driftVenueAcquireResult{}, &driftVenueError{
				Code:   "market_data_stale",
				Detail: fmt.Sprintf("venue returned no funding records for %s", req.Coin),
			}
		}
		funding := make([]feedFundingRecord, 0, len(fundingByTime))
		for _, rec := range fundingByTime {
			funding = append(funding, rec)
		}
		sort.Slice(funding, func(i, j int) bool { return funding[i].TimeMs < funding[j].TimeMs })
		lastExpectedFunding := req.FundingEndMs - hlFundingRecordStepMs
		if funding[len(funding)-1].TimeMs < lastExpectedFunding {
			return driftVenueAcquireResult{}, &driftVenueError{
				Code:   "market_data_stale",
				Detail: fmt.Sprintf("newest funding timestamp %d precedes %d", funding[len(funding)-1].TimeMs, lastExpectedFunding),
			}
		}
		if funding[0].TimeMs > req.FundingStartMs {
			return driftVenueAcquireResult{}, &driftVenueError{
				Code:   "market_history_unavailable",
				Detail: fmt.Sprintf("oldest funding timestamp %d is after required start %d", funding[0].TimeMs, req.FundingStartMs),
			}
		}
		if len(funding) != expectedFunding {
			return driftVenueAcquireResult{}, &driftVenueError{
				Code:   "market_data_missing",
				Detail: fmt.Sprintf("got %d funding rows, expected %d on grid [%d, %d)", len(funding), expectedFunding, req.FundingStartMs, req.FundingEndMs),
			}
		}
		for i := 0; i < len(funding); i++ {
			wantTs := req.FundingStartMs + int64(i)*hlFundingRecordStepMs
			if funding[i].TimeMs != wantTs {
				return driftVenueAcquireResult{}, &driftVenueError{
					Code:   "market_data_missing",
					Detail: fmt.Sprintf("funding grid gap at index %d: got %d, want %d", i, funding[i].TimeMs, wantTs),
				}
			}
		}
		res.Funding = funding
	}

	return res, nil
}
