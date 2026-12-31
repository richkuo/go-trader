package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"runtime/debug"
	"time"

	"trading-scheduler/strategyengine"
)

func regimeBundleFrameSpec(req regimeBundleRequest) marketPayloadFrameSpec {
	return marketPayloadFrameSpec{Key: feedKeyFor(req.Key.Symbol, req.Key.Timeframe), Required: req.OhlcvLimit, Timing: req.ClosedHistory}
}

// regimeBundleEngine is "go" when every due consumer of a bundle decides in Go with each parameter set that it can use. One Python consumer
// keeps the Python bundle for all of them.
func regimeBundleEngine(req regimeBundleRequest, due []StrategyConfig, rc *RegimeConfig, feed *marketFeedContext) string {
	engine := strategyEnginePython
	for _, sc := range due {
		if got, ok := strategyRegimeBundleRequest(sc, rc); !ok || got.Key != req.Key {
			continue
		}
		if !strategyEnginePlanFor(sc, rc, feed).alwaysDecidesInGo() {
			return strategyEnginePython
		}
		engine = strategyEngineGo
	}
	return engine
}

func (c *marketFeedContext) regimeCycle(platform string) *engineCycle {
	switch {
	case platform != regimePlatformBinanceUS && platform != regimePlatformIBKR && platform != regimePlatformRobinhood:
		return c.engineCycle()
	case c != nil && platform == regimePlatformRobinhood:
		return c.yahoo
	case c != nil && platform == regimePlatformBinanceUS:
		return c.spot
	case c != nil && c.options != nil:
		return c.options.cycle
	}
	return nil
}

func (c *marketFeedContext) bundleCycle(key regimeBundleKey) *engineCycle {
	if key.Platform == regimePlatformRobinhood && key.AssetClass == robinhoodAssetClassStock {
		if c == nil || c.stocks == nil {
			return nil
		}
		return c.stocks.cycle
	}
	return c.regimeCycle(key.Platform)
}

func venueRegimePlatform(key regimeBundleKey) bool {
	switch key.Platform {
	case regimePlatformBinanceUS, regimePlatformIBKR:
		return true
	case regimePlatformRobinhood:
		return key.AssetClass == robinhoodAssetClassCrypto || key.AssetClass == robinhoodAssetClassStock
	}
	return false
}

func regimeBundleShadowReaders(req regimeBundleRequest, due []StrategyConfig, rc *RegimeConfig, feed *marketFeedContext) []string {
	var readers []string
	for _, sc := range due {
		if got, ok := strategyRegimeBundleRequest(sc, rc); ok && got.Key == req.Key && strategyEnginePlanFor(sc, rc, feed).compares() {
			readers = append(readers, sc.ID)
		}
	}
	return readers
}

func runRegimeBundle(ctx context.Context, req regimeBundleRequest, marketStdin []byte, engine string, feed *marketFeedContext) (*RegimeBundle, error) {
	if engine != strategyEngineGo {
		return runRegimeBundleCheckFn(ctx, req, marketStdin)
	}
	cycle := feed.bundleCycle(req.Key)
	if cycle == nil {
		return nil, fmt.Errorf("regime bundle %s: strategy engine: no candle was read for this bundle", req.Key)
	}
	bundle, err := runRegimeBundleEngine(req, cycle, time.Now().UTC())
	strategyEngineStatus.checked(strategyEngineRegimeID, err != nil)
	return bundle, err
}

type engineRegimeView struct {
	ADX3       strategyengine.RegimeSnapshot `json:"adx3"`
	Composite7 strategyengine.RegimeSnapshot `json:"composite7"`
}

// runRegimeBundleEngine writes the document of check_regime.py and reads it back with the same parser and validation.
func runRegimeBundleEngine(req regimeBundleRequest, cycle *engineCycle, now time.Time) (bundle *RegimeBundle, err error) {
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintf(os.Stderr, "[ERROR] regime bundle %s: strategy engine panic: %v\n%s\n", req.Key, r, debug.Stack())
			bundle, err = nil, fmt.Errorf("regime bundle %s: strategy engine panic: %v", req.Key, r)
		}
	}()
	doc, err := engineRegimeDocument(req, cycle)
	if err != nil {
		return nil, fmt.Errorf("regime bundle %s: strategy engine: %w", req.Key, err)
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("regime bundle %s: strategy engine: %w", req.Key, err)
	}
	if bundle, err = parseRegimeBundleOutput(req.Key, raw, now); err != nil {
		return nil, err
	}
	if req.ClosedHistory {
		bundle.History = parseRegimeBundleHistory(req, raw, bundle.BarTime, now)
	}
	return bundle, nil
}

func engineRegimeDocument(req regimeBundleRequest, cycle *engineCycle) (map[string]any, error) {
	specs, err := parseEngineRegimeSpecs(req.Key.SpecJSON)
	if err != nil {
		return nil, err
	}
	if len(specs) == 0 {
		return nil, fmt.Errorf("empty regime window specification")
	}
	sealed, err := cycle.bundleFrame(req)
	if err != nil {
		return nil, err
	}
	frame, err := strategyengine.NewFrame(sealed.rows, nil, strategyengine.Timing{})
	if err != nil {
		return nil, err
	}
	windows, err := measureRegimeWindows(frame, specs)
	if err != nil {
		return nil, err
	}
	views := make(map[string]engineRegimeView, len(specs))
	for name, spec := range specs {
		adx, composite := spec, spec
		adx.Classifier, composite.Classifier = strategyengine.ClassifierADX, strategyengine.ClassifierComposite
		if spec.Classifier == strategyengine.ClassifierComposite {
			adx.ADXThreshold = spec.Thresholds.ADX
			if adx.ADXThreshold == 0 {
				adx.ADXThreshold = 25
			}
		}
		var v engineRegimeView
		if v.ADX3, err = strategyengine.MeasureRegime(frame, adx); err != nil {
			return nil, err
		}
		if v.Composite7, err = strategyengine.MeasureRegime(frame, composite); err != nil {
			return nil, err
		}
		views[name] = v
	}
	doc := map[string]any{"platform": req.Key.Platform, "symbol": req.Key.Symbol, "timeframe": req.Key.Timeframe,
		"bar_time": cycle.market.barTime(frame.TimeMS[frame.Len()-1]), "regime": windows, "views": views}
	if req.Key.AssetClass != "" {
		doc["asset_class"] = req.Key.AssetClass
	}
	if req.ClosedHistory {
		doc["closed_history"] = engineClosedHistory(req, sealed, specs, cycle)
	}
	return doc, nil
}

func (c *engineCycle) bundleFrame(req regimeBundleRequest) (*engineFrame, error) {
	if c.candles == nil {
		return c.frame(regimeBundleFrameSpec(req))
	}
	f, err := c.candleFrame(spotBundleNeed(req))
	if err == nil && len(f.rows) == 0 {
		err = errors.New("Insufficient data: 0 candles (need 1)")
	}
	return f, err
}

func measureRegimeWindows(f *strategyengine.Frame, specs map[string]strategyengine.RegimeSpec) (map[string]strategyengine.RegimeSnapshot, error) {
	out := make(map[string]strategyengine.RegimeSnapshot, len(specs))
	for name, spec := range specs {
		snap, err := strategyengine.MeasureRegime(f, spec)
		if err != nil {
			return nil, fmt.Errorf("window %s: %w", name, err)
		}
		out[name] = snap
	}
	return out, nil
}

func pythonISOTime(ms int64) string {
	t := time.UnixMilli(ms).UTC()
	if ms%1000 == 0 {
		return t.Format("2006-01-02T15:04:05+00:00")
	}
	return t.Format("2006-01-02T15:04:05.000000+00:00")
}

func engineClosedHistory(req regimeBundleRequest, sealed *engineFrame, specs map[string]strategyengine.RegimeSpec, cycle *engineCycle) map[string]any {
	cutoffMs, source := cycle.cutoffMs(), req.Key.Platform
	if cycle.market.historySource != "" {
		source = cycle.market.historySource
	}
	doc := map[string]any{"version": regimeHistoryWireVersion, "source": source, "cutoff_ms": cutoffMs, "last_open_ms": 0, "last_bar_ms": 0, "gap": ""}
	gap := func(err error) map[string]any {
		doc["gap"] = err.Error()
		return doc
	}
	if why := cycle.market.closedGap; why != "" {
		return gap(errors.New(why))
	}
	if why, refused := cycle.market.closedRefused[req.Key.Timeframe]; refused {
		return gap(fmt.Errorf("Robinhood %s bars have no closed-bar rule: %s", req.Key.Timeframe, why))
	}
	rows, timing := sealed.tail(req.OhlcvLimit)
	if err := cycle.market.checkTiming(rows, timing, req.Key.Timeframe); err != nil {
		return gap(err)
	}
	doc["last_open_ms"], doc["last_bar_ms"] = timing.Bars[len(rows)-1].OpenMS, int64(rows[len(rows)-1][0])
	selection, err := cycle.market.fresh(rows, timing, req.Key.Timeframe, cutoffMs, cutoffMs, 0, 1)
	if err != nil {
		return gap(err)
	}
	frame, err := cycle.market.closedFrame(selection)
	if err != nil {
		return gap(err)
	}
	windows, err := measureRegimeWindows(frame, specs)
	if err != nil {
		return gap(err)
	}
	doc["closed"] = map[string]any{"rule": cycle.market.closureRule, "interval_ms": selection.IntervalMS, "cutoff_ms": selection.CutoffMS,
		"bar_open_ms": selection.BarOpenMS, "boundary_ms": selection.BoundaryMS, "forming_rows_dropped": selection.FormingRows,
		"rows": len(selection.Rows), "windows": windows}
	return doc
}
