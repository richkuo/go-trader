package main

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

const (
	diMomentumProvenanceSnapshot  = "snapshot"
	diMomentumProvenanceOwnerCopy = "owner_copy"
	diMomentumProvenanceShared    = "shared_seal"

	diMomentumMaxItemsPerCycle      = 64
	diMomentumMaxFramesPerCycle     = 32
	diMomentumMaxOwnerCopiesPerCyle = 8
	diMomentumCaptureBudget         = 50 * time.Millisecond
)

type diMomentumPositionCopy struct {
	PositionID        string
	Side              string
	Quantity          float64
	AvgCost           float64
	OpenedAt          time.Time
	StopLossOID       int64
	StopLossTriggerPx float64
	CopiedAt          time.Time
}

type diMomentumItemProfile struct {
	Profile DIMomentumProfile
	Digest  string
	Epoch   uint64
	Startup bool
}

type diMomentumItem struct {
	StrategyID  string
	Platform    string
	Type        string
	Args        []string
	PaperSource string
	Symbol      string
	FeedSymbol  string
	Live        bool
	Part        RiskPartition
	Mark        float64
	Flat        bool
	Position    diMomentumPositionCopy
	Profiles    []diMomentumItemProfile
}

type diMomentumFrameRef struct {
	Key        marketFeedKey
	Need       int
	Provenance string
	Frame      marketFrame
	Reason     string

	SourceClass  string
	SourceDetail string
}

type diMomentumJob struct {
	Cycle      int
	CutoffMs   int64
	CapturedAt time.Time
	Engine     diMomentumEngineSelection
	Lease      pythonToolLease
	Items      []diMomentumItem
	Frames     map[marketFeedKey]*diMomentumFrameRef
}

func captureDIMomentumItems(cfg *Config, state *AppState, evaluated map[string]bool, prices map[string]float64,
	failedParts map[RiskPartition]bool, reg *diMomentumRegistry) []diMomentumItem {
	if cfg == nil || state == nil || reg.empty() || len(evaluated) == 0 {
		return nil
	}
	var items []diMomentumItem
	copiedAt := time.Now().UTC()
	for _, sc := range cfg.Strategies {
		if !evaluated[sc.ID] || !diMomentumEnabled(sc) {
			continue
		}
		part := partitionFor(sc)
		if failedParts[part] {
			continue
		}
		entries := reg.entriesFor(sc.ID)
		if len(entries) == 0 {
			continue
		}
		feedSymbol, _ := strategyArgSymbolTimeframe(sc.Args)
		coin := hyperliquidRawCoin(sc)
		item := diMomentumItem{
			StrategyID: sc.ID, Platform: sc.Platform, Type: sc.Type, Args: append([]string(nil), sc.Args...), PaperSource: sc.PaperSource,
			Symbol: coin, FeedSymbol: feedSymbol, Live: isLiveArgs(sc.Args), Part: part, Mark: prices[coin],
		}
		if pos, ok := strategyOwnPrimaryPosition(sc, state.Strategies[sc.ID]); ok {
			item.Position = diMomentumPositionCopy{
				PositionID: pos.TradePositionID, Side: pos.Side, Quantity: pos.Quantity, AvgCost: pos.AvgCost, OpenedAt: pos.OpenedAt,
				StopLossOID: pos.StopLossOID, StopLossTriggerPx: pos.StopLossTriggerPx, CopiedAt: copiedAt,
			}
		} else {
			item.Flat = true
		}
		for _, e := range entries {
			p := e.Profile
			p.ADXThreshold = cloneFloatPtr(e.Profile.ADXThreshold)
			item.Profiles = append(item.Profiles, diMomentumItemProfile{Profile: p, Digest: e.Digest, Epoch: e.Epoch, Startup: e.Startup})
		}
		items = append(items, item)
		if len(items) >= diMomentumMaxItemsPerCycle {
			break
		}
	}
	return items
}

type diMomentumFrameSource struct {
	Snapshot     *marketSnapshot
	Shared       bool
	SharedStatus string
	Owner        *marketFeedOwner

	SharedEndpoint string
	SharedPrimary  string
	SharedSource   string
	SharedInstance string
	SharedGen      uint64
	SharedHash     string
}

func (src diMomentumFrameSource) sharedClass() (string, string) {
	detail := fmt.Sprintf("shared endpoint=%s source=%s instance=%s generation=%d hash=%s", src.SharedEndpoint, src.SharedSource, src.SharedInstance, src.SharedGen, src.SharedHash)
	if src.SharedPrimary != "" && src.SharedEndpoint == src.SharedPrimary {
		return diMomentumSourceSharedPrimary, detail
	}
	return diMomentumSourceSharedBackup, detail
}

func buildDIMomentumFrames(items []diMomentumItem, src diMomentumFrameSource, now func() time.Time) (map[marketFeedKey]*diMomentumFrameRef, int64) {
	frames := make(map[marketFeedKey]*diMomentumFrameRef)
	cutoff := src.Snapshot.decisionCutoff()
	var keys []marketFeedKey
	for _, it := range items {
		if it.Flat {
			continue
		}
		for _, p := range it.Profiles {
			key := feedKeyFor(it.FeedSymbol, p.Profile.Timeframe)
			need := diMomentumRequiredRows(p.Profile.Period)
			if ref, ok := frames[key]; ok {
				if need > ref.Need {
					ref.Need = need
				}
				continue
			}
			frames[key] = &diMomentumFrameRef{Key: key, Need: need}
			keys = append(keys, key)
		}
	}
	sortMarketFeedKeys(keys)
	if src.Snapshot == nil || cutoff.IsZero() {
		for _, k := range keys {
			frames[k].Reason = "no sealed market snapshot this cycle"
		}
		return frames, 0
	}
	started := now()
	copies := 0
	for i, k := range keys {
		ref := frames[k]
		if i >= diMomentumMaxFramesPerCycle {
			ref.Reason = "per-cycle frame cap reached"
			continue
		}
		if now().Sub(started) > diMomentumCaptureBudget {
			ref.Reason = "capture budget elapsed"
			continue
		}
		if src.Shared {
			if src.SharedStatus != feedFetchSealed {
				ref.Reason = "the shared feed served no seal this cycle"
				continue
			}
			entry := src.Snapshot.keys[k]
			if entry == nil {
				ref.Reason = "the selected shared seal does not cover " + k.PayloadID()
				continue
			}
			if entry.FilledFrom != "" {
				ref.Reason = "backup_fill_excluded: " + k.PayloadID() + " came from the per-key backup fill"
				continue
			}
			frame, ok := src.Snapshot.frameWithTiming(k, ref.Need+1, true)
			if !ok || frame.Stale || frame.CoverageShort {
				ref.Reason = "the shared seal has no ready coverage of " + k.PayloadID() + " for this profile"
				continue
			}
			ref.Frame, ref.Provenance = frame, diMomentumProvenanceShared
			ref.SourceClass, ref.SourceDetail = src.sharedClass()
			continue
		}
		if _, present := src.Snapshot.keys[k]; present {
			frame, ok := src.Snapshot.frameWithTiming(k, ref.Need+1, true)
			if !ok || frame.Stale || frame.CoverageShort {
				ref.Reason = "the cycle snapshot has no ready coverage of " + k.PayloadID() + " for this profile"
				continue
			}
			ref.Frame, ref.Provenance = frame, diMomentumProvenanceSnapshot
			ref.SourceClass, ref.SourceDetail = diMomentumSourceEmbedded, fmt.Sprintf("embedded snapshot generation=%d", src.Snapshot.ConfigGeneration)
			continue
		}
		if copies >= diMomentumMaxOwnerCopiesPerCyle {
			ref.Reason = "per-cycle owner copy cap reached"
			continue
		}
		copies++
		frame, why := src.Owner.advisoryFrame(k, ref.Need, cutoff, src.Snapshot.ConfigGeneration)
		if why != "" {
			ref.Reason = why
			continue
		}
		ref.Frame, ref.Provenance = frame, diMomentumProvenanceOwnerCopy
		ref.SourceClass, ref.SourceDetail = diMomentumSourceEmbedded, fmt.Sprintf("embedded owner copy generation=%d", src.Snapshot.ConfigGeneration)
	}
	return frames, cutoff.UTC().UnixMilli()
}

func diMomentumCaptureLine(job diMomentumJob) string {
	counts := make(map[string]int)
	for _, ref := range job.Frames {
		if ref.Provenance != "" {
			counts[ref.Provenance]++
		} else {
			counts["unavailable"]++
		}
	}
	names := make([]string, 0, len(counts))
	for n := range counts {
		names = append(names, n)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, n := range names {
		parts = append(parts, fmt.Sprintf("%s=%d", n, counts[n]))
	}
	line := fmt.Sprintf("[di-momentum] cycle=%d capture items=%d frames=%d provenance=%s engine=%s", job.Cycle, len(job.Items), len(job.Frames), strings.Join(parts, ","), job.Engine.view().Engine)
	if !job.Engine.useGo() && job.Lease.refused != nil && !pythonToolUnchecked(job.Lease.refused) {
		line += " held: " + job.Lease.refused.Error()
	}
	return line
}
