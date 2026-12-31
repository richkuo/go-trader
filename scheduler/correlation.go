package main

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

type StrategyExposure struct {
	StrategyID string  `json:"strategy_id"`
	DeltaUSD   float64 `json:"delta_usd"`
	Type       string  `json:"type"`
}

type AssetExposure struct {
	Asset            string             `json:"asset"`
	NetDeltaUSD      float64            `json:"net_delta_usd"`
	GrossDeltaUSD    float64            `json:"gross_delta_usd"`
	Strategies       []StrategyExposure `json:"strategies"`
	ConcentrationPct float64            `json:"concentration_pct"`
}

type CorrelationSnapshot struct {
	Partition         RiskPartition             `json:"scope,omitempty"`
	Timestamp         time.Time                 `json:"timestamp"`
	Assets            map[string]*AssetExposure `json:"assets"`
	PortfolioGrossUSD float64                   `json:"portfolio_gross_usd"`
	Warnings          []string                  `json:"warnings,omitempty"`
	Incomplete        string                    `json:"incomplete,omitempty"`
}

func computeAssetDeltas(strategies map[string]*StrategyState, cfgStrategies []StrategyConfig, marks strategyMarks) (assets map[string]*AssetExposure, skipped, gaps []string) {
	cfgMap := make(map[string]StrategyConfig)
	for _, sc := range cfgStrategies {
		cfgMap[sc.ID] = sc
	}
	ids := make([]string, 0, len(strategies))
	for id := range strategies {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	assets = make(map[string]*AssetExposure)
	now := tradingNow().UTC()

	for _, id := range ids {
		ss := strategies[id]
		if ss == nil {
			continue
		}
		sc, ok := cfgMap[id]
		if !ok {
			continue
		}
		asset := extractAsset(sc)
		if asset == "" {
			continue
		}

		prices := marksFor(marks, id)
		var deltaUSD float64

		switch sc.Type {
		case "spot", "perps", "manual":
			syms := make([]string, 0, len(ss.Positions))
			for sym := range ss.Positions {
				syms = append(syms, sym)
			}
			sort.Strings(syms)
			for _, sym := range syms {
				pos := ss.Positions[sym]
				if pos == nil {
					continue
				}
				posAsset := strings.TrimSuffix(strings.ToUpper(pos.Symbol), "/USDT")
				if posAsset != asset {
					continue
				}
				if pos.Quantity <= 0 {
					skipped = append(skipped, fmt.Sprintf("%s/%s: non-positive quantity", id, pos.Symbol))
					continue
				}
				px := prices[sym]
				if !finitePositive(px) {
					gaps = append(gaps, fmt.Sprintf("%s %s has no current mark (%s)", id, sym, missingMarkReason(marks, id, sym)))
					continue
				}
				legUSD := pos.Quantity * positionMultiplier(pos) * px
				if pos.Side == "short" {
					deltaUSD -= legUSD
				} else {
					deltaUSD += legUSD
				}
			}
		case "options":
			optIDs := make([]string, 0, len(ss.OptionPositions))
			for oid := range ss.OptionPositions {
				optIDs = append(optIDs, oid)
			}
			sort.Strings(optIDs)
			for _, oid := range optIDs {
				opt := ss.OptionPositions[oid]
				if opt == nil {
					continue
				}
				optAsset := strings.ToUpper(opt.Underlying)
				if optAsset != asset {
					continue
				}
				if optionLegAwaitingSettlement(ss.Platform, opt, now) {
					skipped = append(skipped, fmt.Sprintf("%s/%s: expired, awaits settlement", id, oid))
					continue
				}
				spotPrice := opt.markSpot
				if !finitePositive(spotPrice) {
					gap := fmt.Sprintf("%s option %s has no verified underlying price", id, oid)
					if opt.MarkError != "" {
						gap += " (" + priceReason(opt.MarkError) + ")"
					}
					gaps = append(gaps, gap)
					continue
				}
				sign := 1.0
				if opt.Action == "sell" {
					sign = -1.0
				}
				units := opt.Quantity * optionRiskMultiplier(optionOwnerPlatform(ss), opt)
				if opt.Greeks.Delta != 0 {
					deltaUSD += sign * opt.Greeks.Delta * units * spotPrice
				} else {
					coarseDelta := 1.0
					if opt.OptionType == "put" {
						coarseDelta = -1.0
					}
					deltaUSD += sign * coarseDelta * units * spotPrice
				}
			}
		}

		if deltaUSD == 0 {
			continue
		}

		ae, exists := assets[asset]
		if !exists {
			ae = &AssetExposure{Asset: asset}
			assets[asset] = ae
		}
		ae.Strategies = append(ae.Strategies, StrategyExposure{
			StrategyID: id,
			DeltaUSD:   deltaUSD,
			Type:       sc.Type,
		})
		ae.NetDeltaUSD += deltaUSD
		ae.GrossDeltaUSD += math.Abs(deltaUSD)
	}

	sort.Strings(skipped)
	return assets, skipped, gaps
}

func ComputeCorrelation(strategies map[string]*StrategyState, cfgStrategies []StrategyConfig, marks strategyMarks, corrCfg *CorrelationConfig) *CorrelationSnapshot {
	snap := &CorrelationSnapshot{
		Timestamp: time.Now().UTC(),
	}
	var gaps []string
	snap.Assets, _, gaps = computeAssetDeltas(strategies, cfgStrategies, marks)
	snap.Incomplete = strings.Join(gaps, "; ")

	for _, ae := range snap.Assets {
		snap.PortfolioGrossUSD += ae.GrossDeltaUSD
	}

	if snap.PortfolioGrossUSD > 0 {
		for _, ae := range snap.Assets {
			ae.ConcentrationPct = math.Abs(ae.NetDeltaUSD) / snap.PortfolioGrossUSD * 100

			if corrCfg != nil && ae.ConcentrationPct > corrCfg.MaxConcentrationPct {
				direction := "long"
				if ae.NetDeltaUSD < 0 {
					direction = "short"
				}
				snap.Warnings = append(snap.Warnings,
					fmt.Sprintf("%s concentration %.0f%% (net %s $%.0f) exceeds %.0f%% threshold",
						ae.Asset, ae.ConcentrationPct, direction, math.Abs(ae.NetDeltaUSD), corrCfg.MaxConcentrationPct))
			}
		}
	}

	if snap.Incomplete != "" {
		snap.Warnings = nil
		return snap
	}

	if corrCfg != nil {
		for _, ae := range snap.Assets {
			if len(ae.Strategies) < 2 {
				continue
			}
			longCount, shortCount := 0, 0
			for _, se := range ae.Strategies {
				if se.DeltaUSD > 0 {
					longCount++
				} else if se.DeltaUSD < 0 {
					shortCount++
				}
			}
			maxSame := longCount
			direction := "long"
			if shortCount > longCount {
				maxSame = shortCount
				direction = "short"
			}
			sameDirectionPct := float64(maxSame) / float64(len(ae.Strategies)) * 100
			if sameDirectionPct > corrCfg.MaxSameDirectionPct {
				snap.Warnings = append(snap.Warnings,
					fmt.Sprintf("%s: %d/%d strategies %s (%.0f%%) exceeds %.0f%% same-direction threshold",
						ae.Asset, maxSame, len(ae.Strategies), direction, sameDirectionPct, corrCfg.MaxSameDirectionPct))
			}
		}
	}

	return snap
}
