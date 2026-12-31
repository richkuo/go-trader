package main

import (
	"context"
	"slices"
	"strings"
	"time"
)

type optionLegSpot struct {
	tradePositionID string
	price           float64
	reason          string
}

func optionLegSpotKey(id, key string) string { return id + "|" + key }

func optionLegsForSpots(cfg *Config, state *AppState, parts []RiskPartition, at time.Time) map[string][]optionLegRequest {
	out := map[string][]optionLegRequest{}
	if cfg == nil || state == nil {
		return out
	}
	for _, part := range parts {
		if !exposureCapConfigured(partitionRiskConfig(cfg, part)) {
			continue
		}
		for _, sc := range strategiesInPartition(cfg.Strategies, part) {
			s := state.Strategies[sc.ID]
			if sc.Type != "options" || s == nil {
				continue
			}
			for _, req := range collectOptionLegRequests(s, sc.Platform, at) {
				if optionLegAwaitingSettlement(sc.Platform, s.OptionPositions[req.Key], at) {
					continue
				}
				req.Key = optionLegSpotKey(sc.ID, req.Key)
				out[sc.Platform] = append(out[sc.Platform], req)
			}
		}
	}
	return out
}

func readOptionLegSpots(cfg *Config, legs map[string][]optionLegRequest, at time.Time, limit time.Duration) map[string]optionLegSpot {
	ctx, cancel := context.WithTimeout(shutdownReadOnlyCtx, limit)
	defer cancel()
	out := map[string]optionLegSpot{}
	replies := map[string]chan []optionLegReply{}
	for platform, reqs := range legs {
		reply := make(chan []optionLegReply, 1)
		replies[platform] = reply
		go func() { reply <- refreshOptionLegs(optionSpotPricer(ctx, cfg, platform), reqs, at) }()
	}
	for platform, reply := range replies {
		var spots []optionLegReply
		select {
		case spots = <-reply:
		case <-ctx.Done():
			spots = failAllOptionLegs(legs[platform], priceReadTimedOut)
		}
		for i, r := range spots {
			spot := optionLegSpot{tradePositionID: legs[platform][i].TradePositionID, reason: firstNonEmpty(r.Err, r.Pending)}
			switch {
			case spot.reason != "":
			case r.Mark == nil || !finitePositive(r.Mark.Spot):
				spot.reason = "the source returned no price"
			default:
				spot.price = r.Mark.Spot
			}
			out[r.Key] = spot
		}
	}
	return out
}

func optionSpotPricer(ctx context.Context, cfg *Config, platform string) OptionPricer {
	switch platform {
	case regimePlatformIBKR:
		return optionSpotReader{platform, func(underlyings []string) map[string]mark {
			return binanceUSOptionSpots(binanceUSReadSelectionFor(binanceUSClientReads(cfg)), underlyings)
		}}
	case regimePlatformRobinhood:
		return optionSpotReader{platform, func(underlyings []string) map[string]mark { return stockOptionSpots(ctx, underlyings) }}
	}
	return optionPricerFor(StrategyConfig{Type: "options", Platform: platform}, newOptionPricers(), nil)
}

type optionSpotReader struct {
	platform string
	read     func(underlyings []string) map[string]mark
}

func (r optionSpotReader) Name() string { return r.platform }

func (r optionSpotReader) Refresh(reqs []optionLegRequest, _ time.Time) []optionLegReply {
	var underlyings []string
	for _, req := range reqs {
		if name := strings.ToUpper(req.Underlying); !slices.Contains(underlyings, name) {
			underlyings = append(underlyings, name)
		}
	}
	spots := r.read(underlyings)
	out := make([]optionLegReply, len(reqs))
	for i, req := range reqs {
		spot := spots[strings.ToUpper(req.Underlying)]
		out[i] = optionLegReply{Key: req.Key, Err: spot.unusable()}
		if out[i].Err == "" {
			out[i].Mark = &optionLegMark{Spot: spot.Price, Source: spot.Source}
		}
	}
	return out
}

func binanceUSOptionSpots(sel binanceUSReadSelection, underlyings []string) map[string]mark {
	out := map[string]mark{}
	for _, suffix := range optionQuoteSuffixes {
		var symbols []string
		for _, name := range underlyings {
			if out[name].unusable() != "" {
				symbols = append(symbols, name+suffix)
			}
		}
		if len(symbols) == 0 {
			break
		}
		prices, missing, err := sel.FetchPricesWithReasons(symbols, venueRequestView)
		for _, symbol := range symbols {
			name := strings.TrimSuffix(symbol, suffix)
			switch {
			case finitePositive(prices[symbol]):
				out[name] = mark{Price: prices[symbol], Source: markVenueBinanceUS}
			case err != nil:
				out[name] = failedMark(markVenueBinanceUS, "%s: %v", symbol, err)
			case missing[symbol] != nil:
				out[name] = failedMark(markVenueBinanceUS, "%s: %v", symbol, missing[symbol])
			default:
				out[name] = failedMark(markVenueBinanceUS, "%s: the source returned no price", symbol)
			}
		}
	}
	return out
}

func stockOptionSpots(ctx context.Context, underlyings []string) map[string]mark {
	out := map[string]mark{}
	plan := newStockOptionPlan(tradingNow(), nil, false, nil)
	var needs []candleNeed
	for _, name := range underlyings {
		needs = append(needs, candleNeed{name, optionDailyTF, robinhoodStockDailyRows, candleRankOptions})
	}
	if err := plan.start(ctx, yahooVenue, needs); err != nil {
		for _, name := range underlyings {
			out[name] = failedMark("yahoo", "%v", err)
		}
		return out
	}
	for _, name := range underlyings {
		price, err := stockOptionMarket{stockOptionView{plan: plan}, name}.spot(optionQuoteFailure)
		if err != nil {
			out[name] = failedMark("yahoo", "%v", err)
			continue
		}
		out[name] = mark{Price: price, Source: "yahoo"}
	}
	return out
}
