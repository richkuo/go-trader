package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"sync"
	"time"
)

type HLFillLookup struct {
	Fee            float64
	ClosedPnLGross float64
	FilledQty      float64
	Px             float64
	Count          int
	OID            int64
	Unreadable     bool
}

func splitHyperliquidFillLookupByQty(lookup HLFillLookup, qty, totalQty float64) (HLFillLookup, bool) {
	if qty <= 0 || totalQty <= 0 {
		return HLFillLookup{}, false
	}
	share := qty / totalQty
	if share <= 0 {
		return HLFillLookup{}, false
	}
	if share > 1 {
		share = 1
	}
	out := lookup
	out.Fee = lookup.Fee * share
	out.ClosedPnLGross = lookup.ClosedPnLGross * share
	if lookup.FilledQty > 0 {
		out.FilledQty = lookup.FilledQty * share
	}
	return out, true
}

type hlFillRecord struct {
	Coin          string      `json:"coin"`
	Sz            string      `json:"sz"`
	Px            string      `json:"px"`
	Side          string      `json:"side"`
	StartPosition string      `json:"startPosition"`
	OID           json.Number `json:"oid"`
	Fee           string      `json:"fee"`
	ClosedPnl     string      `json:"closedPnl"`
	Time          int64       `json:"time"`
	Dir           string      `json:"dir"`
	Tid           json.Number `json:"tid"`
	Hash          string      `json:"hash"`
}

var fetchHyperliquidUserFillsByTime = defaultFetchHyperliquidUserFillsByTime

var (
	hlFillLookupRetries    = 4
	hlFillLookupRetryDelay = 500 * time.Millisecond
)

func hlFillsByOID(fills []hlFillRecord, oid int64) (HLFillLookup, bool) {
	if oid <= 0 {
		return HLFillLookup{}, false
	}
	out := HLFillLookup{OID: oid}
	pxNumerator := 0.0
	for _, f := range fills {
		if !fillOIDMatches(f, oid) {
			continue
		}
		sz := parseHLFloat(f.Sz)
		out.Fee += parseHLFloat(f.Fee)
		out.ClosedPnLGross += parseHLFloat(f.ClosedPnl)
		out.FilledQty += sz
		pxNumerator += sz * parseHLFloat(f.Px)
		out.Count++
	}
	if out.Count == 0 {
		return HLFillLookup{}, false
	}
	if out.FilledQty > 0 {
		out.Px = pxNumerator / out.FilledQty
	}
	return out, true
}

func hlFillsByCoinSize(fills []hlFillRecord, coin string, absSize, tolerance float64) (HLFillLookup, bool) {
	if coin == "" || absSize <= 0 {
		return HLFillLookup{}, false
	}
	sorted := append([]hlFillRecord(nil), fills...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Time > sorted[j].Time })
	for _, anchor := range sorted {
		if anchor.Coin != coin || math.Abs(math.Abs(parseHLFloat(anchor.Sz))-absSize) > tolerance {
			continue
		}
		anchorOID, err := anchor.OID.Int64()
		if err != nil || anchorOID <= 0 {
			return HLFillLookup{
				Fee:            parseHLFloat(anchor.Fee),
				ClosedPnLGross: parseHLFloat(anchor.ClosedPnl),
				FilledQty:      parseHLFloat(anchor.Sz),
				Px:             parseHLFloat(anchor.Px),
				Count:          1,
			}, true
		}
		return hlFillsByOID(fills, anchorOID)
	}
	return HLFillLookup{}, false
}

var hlReconcileFillLookupWindow = 24 * time.Hour

func reconcileFillLookupSinceMs(now time.Time) int64 {
	return now.Add(-hlReconcileFillLookupWindow).UnixMilli()
}

const hlReconcileFillSizeTolerance = 1e-4

func fillOIDMatches(f hlFillRecord, oid int64) bool {
	if f.OID == "" {
		return false
	}
	if v, err := f.OID.Int64(); err == nil {
		return v == oid
	}
	return f.OID.String() == strconv.FormatInt(oid, 10)
}

func parseHLFloat(s string) float64 {
	if s == "" {
		return 0
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0
	}
	return v
}

var lookupHyperliquidReconcileFillFee func(accountAddress, coin string, oid int64, expectedQty float64) (HLFillLookup, bool)

func logHyperliquidReconcileFillLookup(logger *StrategyLogger, coin string, oid int64, expectedQty float64, lookup HLFillLookup, useFillFee bool) {
	if logger == nil {
		return
	}
	if useFillFee && lookup.Count > 0 {
		logger.Info("hl-sync: %s userFills hit oid=%d qty=%.6f → fee=$%.4f closedPnl_gross=$%.2f (%d fills)", coin, oid, expectedQty, lookup.Fee, lookup.ClosedPnLGross, lookup.Count)
		return
	}
	if oid > 0 || expectedQty > 0 {
		logger.Info("hl-sync: %s userFills miss oid=%d qty=%.6f — falling back to modeled fee", coin, oid, expectedQty)
	}
}

func matchHyperliquidReconcileFill(fills []hlFillRecord, coin string, oid int64, expectedQty float64) (HLFillLookup, bool) {
	if lookup, ok := hlFillsByOID(fills, oid); ok {
		return lookup, true
	}
	return hlFillsByCoinSize(fills, coin, expectedQty, hlReconcileFillSizeTolerance)
}

type hlFillCandidate struct {
	coin string
	oid  int64
	qty  float64
}

func (c hlFillCandidate) key() hyperliquidReconcileFeeCacheKey {
	return makeHLReconcileFeeCacheKey(c.coin, c.oid, c.qty)
}

func (c hlFillCandidate) found(fills []hlFillRecord) bool {
	if c.oid > 0 {
		_, ok := hlFillsByOID(fills, c.oid)
		return ok
	}
	_, ok := hlFillsByCoinSize(fills, c.coin, c.qty, hlReconcileFillSizeTolerance)
	return ok
}

var hlFillMisses = struct {
	sync.Mutex
	known map[hyperliquidReconcileFeeCacheKey]bool
}{}

func (op hlReadOp) readFillsInto(fills []hlFillRecord, seen map[string]bool, startMs int64) ([]hlFillRecord, int64, error) {
	scan, err := op.scanFills(startMs, 0)
	if err != nil {
		return fills, startMs, err
	}
	if !scan.Complete || len(scan.Conflicts) > 0 {
		return fills, startMs, fmt.Errorf("the fill history is incomplete: %s", firstNonEmpty(scan.Reason, "one fill has two different bodies"))
	}
	records, err := hlFillRecords(scan.Fills)
	if err != nil {
		return fills, startMs, err
	}
	next := startMs
	for i, f := range scan.Fills {
		next = max(next, f.TimeMs)
		if !seen[f.key()] {
			seen[f.key()] = true
			fills = append(fills, records[i])
		}
	}
	return fills, next, nil
}

func readHyperliquidFillEvidence(account string, candidates []hlFillCandidate, now time.Time) ([]hlFillRecord, error) {
	hlFillMisses.Lock()
	missed := hlFillMisses.known
	hlFillMisses.Unlock()
	op, cancel, err := beginHLAccountOp(shutdownSideEffectCtx, account, feedRestHLFillEvidence, hlFillEvidenceTimeout)
	defer cancel()
	if err != nil {
		return nil, err
	}
	var fills []hlFillRecord
	seen, read, start := map[string]bool{}, false, reconcileFillLookupSinceMs(now)
	waiting := func() bool {
		return slices.ContainsFunc(candidates, func(c hlFillCandidate) bool { return !missed[c.key()] && !c.found(fills) })
	}
	attempt := 0
	for ; attempt < hlFillLookupRetries; attempt++ {
		if attempt > 0 {
			select {
			case <-op.ctx.Done():
			case <-time.After(hlFillLookupRetryDelay):
			}
		}
		fills, start, err = op.readFillsInto(fills, seen, start)
		if err == nil {
			read = true
			if !waiting() {
				break
			}
		} else if feedRateLimitErr(err) || feedWeightRefusalCause(err) != "" || errors.Is(err, errFeedBudgetExhausted) || op.ctx.Err() != nil {
			break
		}
	}
	if !read {
		return nil, err
	}
	missed = map[hyperliquidReconcileFeeCacheKey]bool{}
	for _, c := range candidates {
		if !c.found(fills) {
			missed[c.key()] = true
		}
	}
	hlFillMisses.Lock()
	hlFillMisses.known = missed
	hlFillMisses.Unlock()
	return fills, nil
}

type hlReconcileFillResolver func(coin string, oid int64, expectedQty float64) (HLFillLookup, bool)

type HyperliquidProtectionFillHint struct {
	OID       int64   `json:"oid"`
	Filled    bool    `json:"filled"`
	Fee       float64 `json:"fee,omitempty"`
	ClosedPnl float64 `json:"closed_pnl,omitempty"`
	Count     int     `json:"count,omitempty"`
}

var noFillFeeResolver hlReconcileFillResolver = func(string, int64, float64) (HLFillLookup, bool) {
	return HLFillLookup{}, false
}

type hyperliquidReconcileFeeCacheKey struct {
	coin string
	oid  int64
	qty  int64
}

func makeHLReconcileFeeCacheKey(coin string, oid int64, qty float64) hyperliquidReconcileFeeCacheKey {
	return hyperliquidReconcileFeeCacheKey{
		coin: coin,
		oid:  oid,
		qty:  int64(math.Round(qty * 1e8)),
	}
}

func buildCachedHyperliquidReconcileFillResolver(accountAddress string, allStrategies []StrategyConfig, state *AppState, mu *sync.RWMutex, positions []HLPosition) (hlReconcileFillResolver, []HyperliquidProtectionFillHint) {
	if accountAddress == "" {
		return noFillFeeResolver, nil
	}

	onChainByCoin := make(map[string]float64, len(positions))
	for _, p := range positions {
		onChainByCoin[p.Coin] = p.Size
	}

	seen := make(map[hyperliquidReconcileFeeCacheKey]bool)
	var candidates []hlFillCandidate
	addCandidate := func(coin string, oid int64, qty float64) {
		if coin == "" || qty <= 0 {
			return
		}
		key := makeHLReconcileFeeCacheKey(coin, oid, qty)
		if seen[key] {
			return
		}
		seen[key] = true
		candidates = append(candidates, hlFillCandidate{coin: coin, oid: oid, qty: qty})
	}

	mu.RLock()
	for _, sc := range allStrategies {
		ss := state.Strategies[sc.ID]
		if ss == nil {
			continue
		}
		sym := hyperliquidSymbol(sc.Args)
		if sym == "" {
			continue
		}
		if w, ok := pendingHLStopFillWatch(sc.ID, sym); ok {
			addCandidate(sym, w.oid, w.qty)
		}
		pos := ss.Positions[sym]
		if pos == nil || pos.Quantity <= 0 {
			continue
		}
		onChainSize, present := onChainByCoin[sym]
		mismatched := !present || math.Abs(math.Abs(onChainSize)-pos.Quantity) > 1e-9
		if !mismatched {
			continue
		}
		if pos.StopLossOID > 0 && pos.StopLossTriggerPx > 0 {
			addCandidate(sym, pos.StopLossOID, pos.Quantity)
		}
		for _, tpOID := range pos.TPOIDs {
			if tpOID > 0 {
				addCandidate(sym, tpOID, pos.Quantity)
			}
		}
		addCandidate(sym, 0, pos.Quantity)
		if present && onChainSize != 0 {
			signedVirtual := pos.Quantity
			if pos.Side == "short" {
				signedVirtual = -pos.Quantity
			}
			sameDirection := (signedVirtual > 0 && onChainSize > 0) || (signedVirtual < 0 && onChainSize < 0)
			onChainAbs := math.Abs(onChainSize)
			if sameDirection && onChainAbs+1e-9 < pos.Quantity {
				addCandidate(sym, 0, pos.Quantity-onChainAbs)
			}
			if sameDirection && hyperliquidAllTiersArmedAndCleared(sc, pos) {
				tiers := strategyTPTiersForRegime(sc, positionATRRegimeLabel(pos, sc))
				initQty := pos.InitialQuantity
				if initQty <= 0 {
					initQty = pos.Quantity
				}
				lookupOIDs := tpOIDsForReconcileLookup(ss, pos, sym, len(tiers))
				for i := range tiers {
					tierQty := hyperliquidTPTierIncrementalCloseQty(initQty, tiers, i)
					if tierQty <= 0 {
						continue
					}
					if i < len(lookupOIDs) && lookupOIDs[i] > 0 {
						addCandidate(sym, lookupOIDs[i], tierQty)
					}
					addCandidate(sym, 0, tierQty)
				}
			}
		}
		if hCoin := hedgeCoin(sc); hCoin != "" {
			if hPos := ss.Positions[hCoin]; hPos != nil && hPos.isHedgeLeg() && hPos.Quantity > 0 {
				onChainSize, present := onChainByCoin[hCoin]
				if !present || math.Abs(math.Abs(onChainSize)-hPos.Quantity) > 1e-9 {
					addCandidate(hCoin, 0, hPos.Quantity)
					if present && onChainSize != 0 {
						onChainAbs := math.Abs(onChainSize)
						if onChainAbs+1e-9 < hPos.Quantity {
							addCandidate(hCoin, 0, hPos.Quantity-onChainAbs)
						}
					}
				}
			}
		}
	}
	coinStratCount := make(map[string]int)
	coinVirtualQty := make(map[string]float64)
	for _, sc := range allStrategies {
		ss := state.Strategies[sc.ID]
		if ss == nil {
			continue
		}
		sym := hyperliquidSymbol(sc.Args)
		if sym == "" {
			continue
		}
		coinStratCount[sym]++
		pos := ss.Positions[sym]
		if pos == nil || pos.Quantity <= 0 {
			continue
		}
		switch pos.Side {
		case "long":
			coinVirtualQty[sym] += pos.Quantity
		case "short":
			coinVirtualQty[sym] -= pos.Quantity
		}
	}
	for coin, count := range coinStratCount {
		if count < 2 {
			continue
		}
		onChainQty := onChainByCoin[coin]
		if math.Abs(onChainQty) < 1e-6 && math.Abs(coinVirtualQty[coin]) > 1e-6 {
			addCandidate(coin, 0, math.Abs(coinVirtualQty[coin]))
		}
		if _, closeQty, ok := hyperliquidSharedPartialCloseDrift(coinVirtualQty[coin], onChainQty); ok {
			addCandidate(coin, 0, closeQty)
		}
	}
	mu.RUnlock()

	if len(candidates) == 0 {
		return noFillFeeResolver, nil
	}

	type cacheEntry struct {
		lookup HLFillLookup
		ok     bool
	}
	cache := make(map[hyperliquidReconcileFeeCacheKey]cacheEntry, len(candidates))
	lookupFill := lookupHyperliquidReconcileFillFee
	if lookupFill == nil {
		fills, err := readHyperliquidFillEvidence(accountAddress, candidates, time.Now().UTC())
		if err != nil {
			fmt.Printf("[WARN] hl-sync: the fill history is unreadable, so no stop or close fill is confirmed in this pass: %v\n", err)
		}
		lookupFill = func(_, coin string, oid int64, qty float64) (HLFillLookup, bool) {
			if err != nil {
				return HLFillLookup{Unreadable: true}, false
			}
			return matchHyperliquidReconcileFill(fills, coin, oid, qty)
		}
	}
	for _, c := range candidates {
		lookup, ok := lookupFill(accountAddress, c.coin, c.oid, c.qty)
		cache[makeHLReconcileFeeCacheKey(c.coin, c.oid, c.qty)] = cacheEntry{lookup: lookup, ok: ok}
	}

	hintsByOID := make(map[int64]HyperliquidProtectionFillHint, len(candidates))
	for _, c := range candidates {
		if c.oid <= 0 {
			continue
		}
		key := makeHLReconcileFeeCacheKey(c.coin, c.oid, c.qty)
		ent := cache[key]
		if _, exists := hintsByOID[c.oid]; exists {
			continue
		}
		filled := ent.ok && ent.lookup.Count > 0
		hintsByOID[c.oid] = HyperliquidProtectionFillHint{
			OID:       c.oid,
			Filled:    filled,
			Fee:       ent.lookup.Fee,
			ClosedPnl: ent.lookup.ClosedPnLGross,
			Count:     ent.lookup.Count,
		}
	}
	var hintOIDs []int64
	for oid := range hintsByOID {
		hintOIDs = append(hintOIDs, oid)
	}
	sort.Slice(hintOIDs, func(i, j int) bool { return hintOIDs[i] < hintOIDs[j] })
	fillHints := make([]HyperliquidProtectionFillHint, 0, len(hintOIDs))
	for _, oid := range hintOIDs {
		fillHints = append(fillHints, hintsByOID[oid])
	}

	resolver := func(coin string, oid int64, expectedQty float64) (HLFillLookup, bool) {
		entry, hit := cache[makeHLReconcileFeeCacheKey(coin, oid, expectedQty)]
		if !hit {
			return HLFillLookup{}, false
		}
		return entry.lookup, entry.ok
	}
	return resolver, fillHints
}
