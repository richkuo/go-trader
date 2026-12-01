package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestBacktestDriftVenueAdmission(t *testing.T) {
	baseMs := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	hourMs := int64(3_600_000)

	newTestVenue := func(t *testing.T, handler func(w http.ResponseWriter, reqType string, payload map[string]any)) (*httptest.Server, *int, *[]int64) {
		t.Helper()
		var mu sync.Mutex
		sends := 0
		var candleBounds []int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			reqType, _ := body["type"].(string)
			mu.Lock()
			sends++
			if reqType == "candleSnapshot" {
				if inner, ok := body["req"].(map[string]any); ok {
					s, _ := inner["startTime"].(float64)
					e, _ := inner["endTime"].(float64)
					iv, _ := inner["interval"].(string)
					if bound, berr := hlCandleRowBound(iv, int64(s), int64(e)); berr == nil {
						candleBounds = append(candleBounds, int64(bound))
					}
				}
			}
			mu.Unlock()
			handler(w, reqType, body)
		}))
		prevURL := hlMainnetURL
		hlMainnetURL = srv.URL
		t.Cleanup(func() {
			hlMainnetURL = prevURL
			srv.Close()
		})
		return srv, &sends, &candleBounds
	}

	writeStandardVenue := func(dropLastCandle bool) func(w http.ResponseWriter, reqType string, payload map[string]any) {
		return func(w http.ResponseWriter, reqType string, payload map[string]any) {
			w.Header().Set("Content-Type", "application/json")
			switch reqType {
			case "meta":
				_, _ = w.Write([]byte(`{"universe":[{"name":"BTC","szDecimals":5}]}`))
			case "candleSnapshot":
				inner, _ := payload["req"].(map[string]any)
				startMs := int64(inner["startTime"].(float64))
				endMs := int64(inner["endTime"].(float64))
				iv := inner["interval"].(string)
				ivMs, _ := hlCandleIntervalMs(iv)
				var rows []map[string]any
				for ts := startMs; ts <= endMs; ts += ivMs {
					if dropLastCandle && ts+ivMs > endMs {
						continue
					}
					rows = append(rows, map[string]any{
						"t": ts, "T": ts + ivMs - 1,
						"o": "60000", "h": "60100", "l": "59900", "c": "60050", "v": "10",
					})
				}
				_ = json.NewEncoder(w).Encode(rows)
			case "fundingHistory":
				startMs := int64(payload["startTime"].(float64))
				endMs := int64(payload["endTime"].(float64))
				var rows []map[string]any
				for ts := startMs; ts <= endMs; ts += hourMs {
					rows = append(rows, map[string]any{"time": ts, "fundingRate": "0.0001"})
				}
				_ = json.NewEncoder(w).Encode(rows)
			default:
				http.Error(w, "unexpected type", http.StatusBadRequest)
			}
		}
	}

	sampleReq := driftVenueAcquireRequest{
		Coin:           "BTC",
		Interval:       "1h",
		CandleStartMs:  baseMs,
		CandleEndMs:    baseMs + 5*hourMs,
		FundingStartMs: baseMs,
		FundingEndMs:   baseMs + 5*hourMs,
	}

	t.Run("RefusesWithoutEnforcingLedger", func(t *testing.T) {
		_, sends, _ := newTestVenue(t, writeStandardVenue(false))

		checkRefusal := func(name string, ctx context.Context, mode string) {
			t.Run(name, func(t *testing.T) {
				b := newDriftVenueBudget(t.TempDir(), mode)
				b.setBudget(ctx, nil)
				_, err := b.acquireMarket(context.Background(), sampleReq)
				var ve *driftVenueError
				if !errors.As(err, &ve) || ve.Code != "no_enforced_weight_policy" {
					t.Fatalf("err = %v, want no_enforced_weight_policy", err)
				}
				if *sends != 0 {
					t.Fatalf("sends = %d, want 0", *sends)
				}
			})
		}

		// 1. No ledger
		checkRefusal("NoLedger", context.Background(), "shared")

		// 2. Ledger with no weight policy
		noPolicy := newFeedRequestLedger(&feedBudgetConfig{PerMinute: 60, Startup: 10}, true, nil)
		checkRefusal("NoWeightPolicy", withFeedLedger(context.Background(), noPolicy), "websocket")

		// 3. Ledger with weight policy but no attached authority
		noAuth := newFeedRequestLedger(&feedBudgetConfig{
			PerMinute: 60, Startup: 10,
			WeightPerMinute: feedIntPtr(400), WeightStartup: feedIntPtr(0), WeightReserve: feedIntPtr(0),
		}, true, nil)
		checkRefusal("NoAuthority", withFeedLedger(context.Background(), noAuth), "websocket")
	})

	t.Run("AdmittedWithAttachedAuthorityAndRowCap", func(t *testing.T) {
		_, sends, bounds := newTestVenue(t, writeStandardVenue(false))
		env := newFAEnv(t)
		policy := &feedBudgetConfig{
			PerMinute: 60, Startup: 10,
			WeightPerMinute: feedIntPtr(600), WeightStartup: feedIntPtr(0), WeightReserve: feedIntPtr(0),
		}
		o := env.owner("drift-ok", policy)
		env.settle(o)

		var hookReasons []string
		var hookLedgers []*feedRequestLedger
		hlInfoBeforeSendHook = func(ctx context.Context, _ string) {
			spec := feedAcquireSpecFrom(ctx, hlMainnetURL, "", -1)
			hookReasons = append(hookReasons, spec.reason)
			hookLedgers = append(hookLedgers, feedLedgerFrom(ctx))
		}
		t.Cleanup(func() { hlInfoBeforeSendHook = nil })

		// Span > 5000 bars (5005 bars) to prove chunking never exceeds 5000 rows per request.
		bigReq := driftVenueAcquireRequest{
			Coin:           "BTC",
			Interval:       "1h",
			CandleStartMs:  baseMs,
			CandleEndMs:    baseMs + 5005*hourMs,
			FundingStartMs: baseMs,
			FundingEndMs:   baseMs + 10*hourMs,
		}
		b := newDriftVenueBudget(t.TempDir(), "websocket")
		b.clock = env.clock.Wall
		b.waitTimeout = 200 * time.Millisecond
		b.pollInterval = 10 * time.Millisecond
		b.setBudget(withFeedLedger(context.Background(), o.l), nil)

		res, err := b.acquireMarket(context.Background(), bigReq)
		if err != nil {
			t.Fatalf("acquireMarket: %v", err)
		}
		if len(res.Candles) != 5005 {
			t.Fatalf("candles = %d, want 5005", len(res.Candles))
		}
		if len(res.Funding) != 10 {
			t.Fatalf("funding = %d, want 10", len(res.Funding))
		}
		if *sends != res.Requests || res.Requests != 4 { // meta + 2 candle chunks + 1 funding page
			t.Fatalf("sends=%d res.Requests=%d, want 4", *sends, res.Requests)
		}
		for i, r := range hookReasons {
			if r != string(feedRestDrift) {
				t.Fatalf("hook reason[%d] = %q, want %q", i, r, feedRestDrift)
			}
			if hookLedgers[i] != o.l {
				t.Fatalf("hook ledger[%d] != enforcing ledger", i)
			}
		}
		for i, bound := range *bounds {
			if bound > hlCandleRowCap {
				t.Fatalf("candle request[%d] row bound %d exceeds %d", i, bound, hlCandleRowCap)
			}
		}
		wt := o.l.weightSnapshot()
		if wt.ReservedByReason[string(feedRestDrift)] != res.Weight {
			t.Fatalf("ReservedByReason[backtest_drift] = %d, want %d", wt.ReservedByReason[string(feedRestDrift)], res.Weight)
		}
	})

	t.Run("PreChargedLedgerGivesBudgetRoomUnavailable", func(t *testing.T) {
		_, sends, _ := newTestVenue(t, writeStandardVenue(false))
		env := newFAEnv(t)
		policy := &feedBudgetConfig{
			PerMinute: 60, Startup: 10,
			WeightPerMinute: feedIntPtr(60), WeightStartup: feedIntPtr(0), WeightReserve: feedIntPtr(0),
		}
		o := env.owner("drift-tight", policy)
		env.settle(o)

		// Consume 50 of 60 weight so meta (cost 20) cannot fit in residual room.
		p, err := o.l.acquireShared(context.Background(), feedAcquireSpec{
			host: feedHostOf(hlMainnetURL), reason: string(feedRestFunding), reqType: "fundingHistory", input: "funding:BTC", rows: 500,
		}, false)
		if err != nil {
			t.Fatalf("precharge acquire: %v", err)
		}
		_ = p.beginSend()
		p.finish(200, "")

		b := newDriftVenueBudget(t.TempDir(), "websocket")
		b.clock = env.clock.Wall
		b.waitTimeout = 40 * time.Millisecond
		b.pollInterval = 10 * time.Millisecond
		b.setBudget(withFeedLedger(context.Background(), o.l), nil)

		_, err = b.acquireMarket(context.Background(), sampleReq)
		var ve *driftVenueError
		if !errors.As(err, &ve) || ve.Code != "budget_room_unavailable" {
			t.Fatalf("err = %v, want budget_room_unavailable", err)
		}
		if *sends != 0 {
			t.Fatalf("sends = %d, want 0", *sends)
		}
		if o.l.weightStatus().Episode.Open {
			t.Fatalf("refused drift read must not open a weight episode")
		}
	})

	t.Run("RefusedDriftReadOpensNoWeightEpisode", func(t *testing.T) {
		env := newFAEnv(t)
		policy := &feedBudgetConfig{
			PerMinute: 60, Startup: 10,
			WeightPerMinute: feedIntPtr(10), WeightStartup: feedIntPtr(0), WeightReserve: feedIntPtr(0),
		}
		o := env.owner("drift-refuse", policy)
		env.settle(o)
		_, err := feedBudgetAcquireBounded(
			withFeedInput(withFeedReason(withFeedLedger(context.Background(), o.l), string(feedRestDrift)), string(feedRestDrift)),
			hlMainnetURL, "meta", 0,
		)
		if err == nil {
			t.Fatalf("expected weight refusal when per-minute budget < meta cost")
		}
		if o.l.weightStatus().Episode.Open {
			t.Fatalf("refused drift read opened weight episode")
		}
	})

	t.Run("PausedHostGivesVenueHostPausedZeroSends", func(t *testing.T) {
		_, sends, _ := newTestVenue(t, writeStandardVenue(false))
		env := newFAEnv(t)
		policy := &feedBudgetConfig{
			PerMinute: 60, Startup: 10,
			WeightPerMinute: feedIntPtr(400), WeightStartup: feedIntPtr(0), WeightReserve: feedIntPtr(0),
		}
		o := env.owner("drift-paused", policy)
		env.settle(o)

		// Trigger a host pause on the ledger.
		p, err := o.l.acquireShared(context.Background(), feedAcquireSpec{
			host: feedHostOf(hlMainnetURL), reason: string(feedRestMids), reqType: "allMids", input: "mids", rows: 0,
		}, false)
		if err != nil {
			t.Fatalf("acquire for pause: %v", err)
		}
		_ = p.beginSend()
		p.finish(429, "10")

		lockDir := t.TempDir()
		b := newDriftVenueBudget(lockDir, "websocket")
		b.clock = env.clock.Wall
		b.setBudget(withFeedLedger(context.Background(), o.l), nil)

		_, err = b.acquireMarket(context.Background(), sampleReq)
		var ve *driftVenueError
		if !errors.As(err, &ve) || ve.Code != "venue_host_paused" {
			t.Fatalf("err = %v, want venue_host_paused", err)
		}
		if *sends != 0 {
			t.Fatalf("sends = %d, want 0", *sends)
		}
		if _, err := os.Stat(filepath.Join(lockDir, driftVenueLockoutFile)); err != nil {
			t.Fatalf("expected lockout file after host pause refusal: %v", err)
		}
	})

	t.Run("RateLimit429WritesLockoutAndBlocksSubsequentCallsAndNewManager", func(t *testing.T) {
		_, sends, _ := newTestVenue(t, func(w http.ResponseWriter, _ string, _ map[string]any) {
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
		})
		env := newFAEnv(t)
		policy := &feedBudgetConfig{
			PerMinute: 60, Startup: 10,
			WeightPerMinute: feedIntPtr(400), WeightStartup: feedIntPtr(0), WeightReserve: feedIntPtr(0),
		}
		o := env.owner("drift-429", policy)
		env.settle(o)

		lockDir := t.TempDir()
		b := newDriftVenueBudget(lockDir, "websocket")
		b.clock = env.clock.Wall
		b.setBudget(withFeedLedger(context.Background(), o.l), nil)

		_, err := b.acquireMarket(context.Background(), sampleReq)
		var ve *driftVenueError
		if !errors.As(err, &ve) || ve.Code != "venue_rate_limited" {
			t.Fatalf("err = %v, want venue_rate_limited", err)
		}
		if *sends != 1 {
			t.Fatalf("sends = %d, want 1 (no retry)", *sends)
		}
		if _, err := os.Stat(filepath.Join(lockDir, driftVenueLockoutFile)); err != nil {
			t.Fatalf("lockout file missing: %v", err)
		}

		// Advance past host pause (60s) but still inside 30-minute lockout.
		env.clock.advance(2 * time.Minute)
		_, err = b.acquireMarket(context.Background(), sampleReq)
		if !errors.As(err, &ve) || ve.Code != "venue_lockout" {
			t.Fatalf("second call err = %v, want venue_lockout", err)
		}
		if *sends != 1 {
			t.Fatalf("sends after lockout = %d, want 1", *sends)
		}

		// New budget/manager instance on the same directory also honors durable lockout.
		b2 := newDriftVenueBudget(lockDir, "websocket")
		b2.clock = env.clock.Wall
		b2.setBudget(withFeedLedger(context.Background(), o.l), nil)
		_, err = b2.acquireMarket(context.Background(), sampleReq)
		if !errors.As(err, &ve) || ve.Code != "venue_lockout" {
			t.Fatalf("new manager call err = %v, want venue_lockout", err)
		}
		if *sends != 1 {
			t.Fatalf("sends after restart lockout = %d, want 1", *sends)
		}
	})

	t.Run("MissingLastClosedBarGivesMarketDataStale", func(t *testing.T) {
		_, _, _ = newTestVenue(t, writeStandardVenue(true))
		env := newFAEnv(t)
		policy := &feedBudgetConfig{
			PerMinute: 60, Startup: 10,
			WeightPerMinute: feedIntPtr(400), WeightStartup: feedIntPtr(0), WeightReserve: feedIntPtr(0),
		}
		o := env.owner("drift-stale", policy)
		env.settle(o)

		b := newDriftVenueBudget(t.TempDir(), "websocket")
		b.clock = env.clock.Wall
		b.setBudget(withFeedLedger(context.Background(), o.l), nil)

		_, err := b.acquireMarket(context.Background(), sampleReq)
		var ve *driftVenueError
		if !errors.As(err, &ve) || ve.Code != "market_data_stale" {
			t.Fatalf("err = %v, want market_data_stale", err)
		}
	})

	t.Run("ProtectiveKeepReservesKillSwitchAndLotMetadata", func(t *testing.T) {
		account := "0x0000000000000000000000000000000000000001"
		srv, _, _ := newTestVenue(t, func(w http.ResponseWriter, reqType string, payload map[string]any) {
			w.Header().Set("Content-Type", "application/json")
			switch reqType {
			case "clearinghouseState":
				_, _ = w.Write([]byte(`{"assetPositions":[],"marginSummary":{"accountValue":"1000"}}`))
			default:
				writeStandardVenue(false)(w, reqType, payload)
			}
		})

		// Verify roster derivation matches the kill switch's live HL roster and tracks updates.
		paperOnly := driftProtectiveDemandFromRoster([]StrategyConfig{
			{ID: "hl-p", Platform: "hyperliquid", Type: "perps", Args: []string{"sma", "BTC", "1h", "--mode=paper"}},
		})
		if paperOnly.KillSwitchHLAccounts != 0 || !paperOnly.ReserveLotMeta {
			t.Fatalf("paperOnly protective demand = %+v, want accounts=0 lotMeta=true", paperOnly)
		}
		liveRoster := driftProtectiveDemandFromRoster([]StrategyConfig{
			{ID: "hl-l", Platform: "hyperliquid", Type: "perps", Args: []string{"sma", "BTC", "1h", "--mode=live"}},
		})
		if liveRoster.KillSwitchHLAccounts != 1 || !liveRoster.ReserveLotMeta {
			t.Fatalf("liveRoster protective demand = %+v, want accounts=1 lotMeta=true", liveRoster)
		}

		// Compute exact weights for 1 ready feed key (K), 1 drift acquire (meta + 6-bar candleSnapshot + fundingHistory),
		// 1 clearinghouseState read, and 1 lot-metadata meta read.
		env := newFAEnv(t)
		now := env.clock.Wall()
		nowMs := now.UnixMilli()
		feedOwner := newMarketFeedOwner(nil, func(string, ...any) {})
		feedOwner.connected = true
		feedKey := marketFeedKey{Host: feedHostOf(srv.URL), Symbol: "BTC", Timeframe: "1h"}
		feedOwner.keys[feedKey] = &feedKeyState{
			Key:             feedKey,
			IntervalMs:      hourMs,
			Required:        1,
			historyTarget:   10,
			historyLookback: 1,
			Bars:            []feedBar{{OpenMs: nowMs - hourMs, CloseMs: nowMs - 1}},
			LastRecvAt:      now,
		}
		corrW, err := hlInfoWeight("candleSnapshot", feedIncrementalRows)
		if err != nil {
			t.Fatalf("corr weight: %v", err)
		}
		csW, err := hlInfoWeight("clearinghouseState", 0)
		if err != nil {
			t.Fatalf("clearinghouseState weight: %v", err)
		}
		metaW, err := hlInfoWeight("meta", 0)
		if err != nil {
			t.Fatalf("meta weight: %v", err)
		}
		candleChunkW, err := hlInfoWeight("candleSnapshot", 6)
		if err != nil {
			t.Fatalf("candle chunk weight: %v", err)
		}
		fundingChunkW, err := hlInfoWeight("fundingHistory", 6)
		if err != nil {
			t.Fatalf("funding chunk weight: %v", err)
		}
		// Base feed keep K (with 0 protective accounts, 0 lotMeta).
		feedKeepK, err := driftFeedKeepWeightAndReady(feedOwner, now, driftProtectiveDemand{})
		if err != nil {
			t.Fatalf("feedKeepK: %v", err)
		}
		// Total drift acquire weight = metaW (20) + candleChunkW (20) + fundingChunkW (20) = 60.
		// Choose PerMinute = 60 + feedKeepK + 1*csW + metaW (exact to the single weight unit):
		// - With 1 live HL account: drift succeeds, leaving exact room for K + 1*clearinghouseState + meta.
		// - With 2 live HL accounts: keep grows by +csW, so the final drift chunk leaves less than keep
		//   and returns budget_room_unavailable.
		perMinute := metaW + candleChunkW + fundingChunkW + feedKeepK + csW + metaW

		// Cases 1 & 2: 1 live HL account + feed keep K + lot-metadata meta.
		policy := &feedBudgetConfig{
			PerMinute: 60, Startup: 10,
			WeightPerMinute: feedIntPtr(perMinute), WeightStartup: feedIntPtr(0), WeightReserve: feedIntPtr(0),
		}
		o := env.owner("drift-protective-1", policy)
		env.settle(o)

		b := newDriftVenueBudget(t.TempDir(), "websocket")
		b.clock = env.clock.Wall
		b.waitTimeout = 30 * time.Millisecond
		b.pollInterval = 5 * time.Millisecond
		ledgerCtx := withFeedLedger(context.Background(), o.l)
		b.setBudget(ledgerCtx, feedOwner)
		b.setProtectiveKeep(func() driftProtectiveDemand {
			return driftProtectiveDemand{KillSwitchHLAccounts: 1, ReserveLotMeta: true}
		})

		if _, err := b.acquireMarket(context.Background(), sampleReq); err != nil {
			t.Fatalf("acquireMarket with 1 live HL account failed: %v", err)
		}

		// Consume K (feedKeepK) via feed correction requests in the same window.
		for corrUsed := 0; corrUsed+corrW <= feedKeepK; corrUsed += corrW {
			p, aerr := o.l.acquireShared(context.Background(), feedAcquireSpec{
				host: feedHostOf(srv.URL), reason: string(feedRestCorrection), reqType: "candleSnapshot", input: feedKey.String(), rows: feedIncrementalRows,
			}, false)
			if aerr != nil {
				t.Fatalf("feed correction acquire at used=%d/%d failed: %v", corrUsed, feedKeepK, aerr)
			}
			_ = p.beginSend()
			p.finish(200, "")
		}

		// Kill-switch clearinghouseState read in the same window must be admitted.
		ksReader := newHLKillSwitchPositionReader(ledgerCtx)
		if _, err := ksReader(context.Background(), hlPositionTarget{Account: account, Endpoint: srv.URL}); err != nil {
			t.Fatalf("kill-switch clearinghouseState read was refused after drift + K corrections: %v", err)
		}

		// Lot-metadata meta refresh in the same window must also be admitted.
		if _, err := fetchHLLotMetadataRaw(ledgerCtx, srv.URL); err != nil {
			t.Fatalf("lot-metadata meta refresh was refused after drift + K corrections + kill switch: %v", err)
		}

		// Case 3: Two live Hyperliquid accounts grows keep by 2 * clearinghouseState weight.
		// With the exact same PerMinute, keep grows by +csW, so the drift funding chunk
		// would leave less than keep and must return budget_room_unavailable.
		keep1, err := driftFeedKeepWeightAndReady(feedOwner, now, driftProtectiveDemand{KillSwitchHLAccounts: 1, ReserveLotMeta: true})
		if err != nil {
			t.Fatalf("keep1: %v", err)
		}
		keep2, err := driftFeedKeepWeightAndReady(feedOwner, now, driftProtectiveDemand{KillSwitchHLAccounts: 2, ReserveLotMeta: true})
		if err != nil {
			t.Fatalf("keep2: %v", err)
		}
		if keep2-feedKeepK-metaW != 2*csW || keep2-keep1 != csW {
			t.Fatalf("keep1=%d keep2=%d feedKeepK=%d metaW=%d csW=%d, want keep2 = K + meta + 2*csW", keep1, keep2, feedKeepK, metaW, csW)
		}

		env2 := newFAEnv(t)
		now2 := env2.clock.Wall()
		now2Ms := now2.UnixMilli()
		feedOwner.keys[feedKey].Bars = []feedBar{{OpenMs: now2Ms - hourMs, CloseMs: now2Ms - 1}}
		feedOwner.keys[feedKey].LastRecvAt = now2
		o2 := env2.owner("drift-protective-2", policy)
		env2.settle(o2)

		b2 := newDriftVenueBudget(t.TempDir(), "websocket")
		b2.clock = env2.clock.Wall
		b2.waitTimeout = 30 * time.Millisecond
		b2.pollInterval = 5 * time.Millisecond
		b2.setBudget(withFeedLedger(context.Background(), o2.l), feedOwner)
		b2.setProtectiveKeep(func() driftProtectiveDemand {
			return driftProtectiveDemand{KillSwitchHLAccounts: 2, ReserveLotMeta: true}
		})

		_, err = b2.acquireMarket(context.Background(), sampleReq)
		var ve *driftVenueError
		if !errors.As(err, &ve) || ve.Code != "budget_room_unavailable" {
			t.Fatalf("two-account acquire err = %v, want budget_room_unavailable", err)
		}
	})
}
