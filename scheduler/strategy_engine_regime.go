package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"runtime/debug"
	"time"

	"trading-scheduler/strategyengine"
)

func regimeBundleFrameSpec(req regimeBundleRequest) marketPayloadFrameSpec {
	return marketPayloadFrameSpec{Key: feedKeyFor(req.Key.Symbol, req.Key.Timeframe), Required: req.OhlcvLimit, Timing: req.ClosedHistory}
}

// regimeBundleEngine is "go" when every due consumer of a bundle runs the Go engine. One Python consumer keeps the Python bundle for all of
// them, and the Go bundle is then only compared.
func regimeBundleEngine(req regimeBundleRequest, due []StrategyConfig, rc *RegimeConfig, feed *marketFeedContext) string {
	python, compare := false, false
	for _, sc := range due {
		if got, ok := strategyRegimeBundleRequest(sc, rc); !ok || got.Key != req.Key {
			continue
		}
		switch engine, _ := strategyEngineRuns(sc, rc, feed); engine {
		case strategyEngineGo:
			compare = true
		case strategyEngineShadow:
			python, compare = true, true
		default:
			python = true
		}
	}
	switch {
	case !compare:
		return strategyEnginePython
	case python:
		return strategyEngineShadow
	}
	return strategyEngineGo
}

func runRegimeBundle(ctx context.Context, req regimeBundleRequest, marketStdin []byte, engine string, feed *marketFeedContext) (*RegimeBundle, error) {
	if engine == strategyEngineGo {
		bundle, err := runRegimeBundleEngine(req, feed)
		strategyEngineStatus.checked(strategyEngineRegimeID, err != nil)
		return bundle, err
	}
	bundle, err := runRegimeBundleCheckFn(ctx, req, marketStdin)
	if engine == strategyEngineShadow && ctx.Err() == nil {
		compareRegimeBundle(req, feed, bundle, err)
	}
	return bundle, err
}

type engineRegimeView struct {
	ADX3       strategyengine.RegimeSnapshot `json:"adx3"`
	Composite7 strategyengine.RegimeSnapshot `json:"composite7"`
}

// runRegimeBundleEngine writes the document of check_regime.py and reads it back with the same parser and validation.
func runRegimeBundleEngine(req regimeBundleRequest, feed *marketFeedContext) (bundle *RegimeBundle, err error) {
	defer func() {
		if r := recover(); r != nil {
			bundle, err = nil, fmt.Errorf("regime bundle %s: strategy engine panic: %v\n%s", req.Key, r, debug.Stack())
		}
	}()
	doc, err := engineRegimeDocument(req, feed)
	if err != nil {
		return nil, fmt.Errorf("regime bundle %s: strategy engine: %w", req.Key, err)
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("regime bundle %s: strategy engine: %w", req.Key, err)
	}
	now := time.Now().UTC()
	if bundle, err = parseRegimeBundleOutput(req.Key, raw, now); err != nil {
		return nil, err
	}
	if req.ClosedHistory {
		bundle.History = parseRegimeBundleHistory(req, raw, bundle.BarTime, now)
	}
	return bundle, nil
}

func engineRegimeDocument(req regimeBundleRequest, feed *marketFeedContext) (map[string]any, error) {
	specs, err := parseEngineRegimeSpecs(req.Key.SpecJSON)
	if err != nil {
		return nil, err
	}
	if len(specs) == 0 {
		return nil, fmt.Errorf("empty regime window specification")
	}
	cycle := feed.engineCycle()
	sealed, err := cycle.frame(regimeBundleFrameSpec(req))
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
		"bar_time": pythonISOTime(frame.TimeMS[frame.Len()-1]), "regime": windows, "views": views}
	if req.ClosedHistory {
		doc["closed_history"] = engineClosedHistory(req, sealed, specs, cycle.snapshot.decisionCutoff().UnixMilli())
	}
	return doc, nil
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

func engineClosedHistory(req regimeBundleRequest, sealed *engineFrame, specs map[string]strategyengine.RegimeSpec, cutoffMs int64) map[string]any {
	doc := map[string]any{"version": regimeHistoryWireVersion, "source": req.Key.Platform, "cutoff_ms": cutoffMs, "last_open_ms": 0, "last_bar_ms": 0, "gap": ""}
	gap := func(err error) map[string]any {
		doc["gap"] = err.Error()
		return doc
	}
	rows, timing := sealed.tail(req.OhlcvLimit)
	if err := strategyengine.CheckSealedTiming(rows, timing, req.Key.Timeframe); err != nil {
		return gap(err)
	}
	doc["last_open_ms"], doc["last_bar_ms"] = timing.Bars[len(rows)-1].OpenMS, int64(rows[len(rows)-1][0])
	selection, err := strategyengine.SelectClosed(rows, timing.Bars, req.Key.Timeframe, cutoffMs, 0, 1)
	if err != nil {
		return gap(err)
	}
	frame, err := selection.Frame()
	if err != nil {
		return gap(err)
	}
	windows, err := measureRegimeWindows(frame, specs)
	if err != nil {
		return gap(err)
	}
	doc["closed"] = map[string]any{"rule": strategyengine.RuleHyperliquidNative, "interval_ms": selection.IntervalMS, "cutoff_ms": selection.CutoffMS,
		"bar_open_ms": selection.BarOpenMS, "boundary_ms": selection.BoundaryMS, "forming_rows_dropped": selection.FormingRows,
		"rows": len(selection.Rows), "windows": windows}
	return doc
}

type regimeBundleComparison struct {
	Regime  json.RawMessage
	Views   map[string]RegimeBundleViews
	BarTime string
	History *regimeBundleHistory
}

var regimeInputAge = regexp.MustCompile(`cutoff is \d+ ms old`)

// comparableRegimeBundle leaves out the input age, because each engine measures it at its own instant.
func comparableRegimeBundle(b *RegimeBundle) regimeBundleComparison {
	history := b.History
	if history != nil {
		h := *history
		h.Gap = regimeInputAge.ReplaceAllString(h.Gap, "cutoff is old")
		history = &h
	}
	return regimeBundleComparison{json.RawMessage(b.RawRegimeJSON), b.Views, b.BarTime, history}
}

func compareRegimeBundle(req regimeBundleRequest, feed *marketFeedContext, python *RegimeBundle, pythonErr error) {
	engine, err := runRegimeBundleEngine(req, feed)
	strategyEngineStatus.checked(strategyEngineRegimeID, err != nil)
	bar := req.Key.Symbol + "|" + req.Key.Timeframe
	var diffs []strategyEngineDifference
	switch {
	case (err != nil) != (pythonErr != nil):
		diffs = []strategyEngineDifference{{At: time.Now().UTC(), Bar: bar, Field: "error", Python: fmt.Sprint(pythonErr), Go: fmt.Sprint(err)}}
	case err == nil:
		diffs = strategyEngineDifferences(python.BarTime, comparableRegimeBundle(python), comparableRegimeBundle(engine))
	}
	strategyEngineStatus.compared(strategyEngineRegimeID, diffs)
	logStrategyEngineDifferences("regime["+bar+"]", diffs, func(format string, args ...any) {
		fmt.Fprintf(os.Stderr, "[WARN] "+format+"\n", args...)
	})
}
