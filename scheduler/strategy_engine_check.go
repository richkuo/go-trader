package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"trading-scheduler/strategyengine"
)

const engineMinCandles = 30

var engineHTFExcluded = []string{fundingScalarStrategyName, fundingRecordsStrategyName}

type engineFrameKey struct {
	Spec marketPayloadFrameSpec
}

// engineFrame is one sealed candle frame. Every check of a cycle shares it, so nothing may change it.
type engineFrame struct {
	id           string
	key          marketFeedKey
	rows         [][]float64
	timing       *strategyengine.SealedTiming
	stale        bool
	lastRecvAtMs int64
}

type engineSignalKey struct {
	Key   marketFeedKey
	Pair  marketFeedKey
	Limit int
	Timed bool
	Rows  int
}

type engineSignalState struct {
	frame     *strategyengine.Frame
	err       error
	timed     bool
	cutoffMs  int64
	selection *strategyengine.ClosedSelection
	decision  *strategyengine.Frame
	hold      string
}

// engineCycle keeps the frames and closed-bar selections that the checks of one sealed snapshot share.
type engineCycle struct {
	market   *engineMarket
	snapshot *marketSnapshot
	candles  *candleCycle
	mu       sync.Mutex
	frames   map[engineFrameKey]*engineFrame
	signals  map[engineSignalKey]*engineSignalState
	sections map[string]map[string]any
}

func (c *marketFeedContext) engineCycle() *engineCycle {
	c.engineMu.Lock()
	defer c.engineMu.Unlock()
	if c.engine == nil || c.engine.snapshot != c.Snapshot {
		c.engine = newEngineCycle(c.Snapshot)
	}
	return c.engine
}

func newEngineCycle(snapshot *marketSnapshot) *engineCycle {
	return &engineCycle{market: hyperliquidEngineMarket, snapshot: snapshot, frames: map[engineFrameKey]*engineFrame{}, signals: map[engineSignalKey]*engineSignalState{},
		sections: map[string]map[string]any{}}
}

func (c *engineCycle) cutoffMs() int64 {
	if c.candles != nil {
		<-c.candles.planned
		return c.candles.cutoff.UnixMilli()
	}
	return c.snapshot.decisionCutoff().UnixMilli()
}

func (c *engineCycle) frame(spec marketPayloadFrameSpec) (*engineFrame, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if f := c.frames[engineFrameKey{spec}]; f != nil {
		return f, nil
	}
	payload, err := marketPayloadFor(c.snapshot, []marketPayloadFrameSpec{spec}, nil)
	if err != nil {
		return nil, err
	}
	id := spec.Key.PayloadID()
	f := newEngineFrame(id, payload.Frames[id])
	c.frames[engineFrameKey{spec}] = f
	return f, nil
}

func newEngineFrame(id string, sealed marketFrame) *engineFrame {
	f := &engineFrame{id: id, rows: make([][]float64, len(sealed.Rows)), stale: sealed.Stale, lastRecvAtMs: sealed.LastRecvAtMs}
	cells := make([]float64, 0, 6*len(sealed.Rows))
	for i, r := range sealed.Rows {
		cells = append(cells, float64(r.TimestampMs), r.Open, r.High, r.Low, r.Close, r.Volume)
		f.rows[i] = cells[6*i : 6*i+6 : 6*i+6]
	}
	if t := sealed.Timing; t != nil {
		f.timing = &strategyengine.SealedTiming{Rule: t.Rule, IntervalMS: t.IntervalMs, Bars: make([]strategyengine.BarTiming, len(t.Bars))}
		for i, bar := range t.Bars {
			open, _ := bar[0].(int64)
			closed, _ := bar[1].(int64)
			has, _ := bar[2].(bool)
			f.timing.Bars[i] = strategyengine.BarTiming{OpenMS: open, CloseMS: closed, HasClose: has}
		}
	}
	return f
}

// tail keeps the newest rows with their timing, as market_frame_rows_with_timing does.
func (f *engineFrame) tail(limit int) ([][]float64, *strategyengine.SealedTiming) {
	from := max(0, len(f.rows)-limit)
	timing := f.timing
	if from > 0 && timing != nil && len(timing.Bars) == len(f.rows) {
		timing = &strategyengine.SealedTiming{Rule: timing.Rule, IntervalMS: timing.IntervalMS, Bars: timing.Bars[from:]}
	}
	return f.rows[from:], timing
}

func (c *engineCycle) signal(f, pair *engineFrame, pairSymbol string, key engineSignalKey) *engineSignalState {
	c.mu.Lock()
	defer c.mu.Unlock()
	if s := c.signals[key]; s != nil {
		return s
	}
	s := &engineSignalState{timed: key.Timed}
	c.signals[key] = s
	rows, _ := f.tail(key.Limit)
	var extra map[string][]float64
	if pair != nil {
		pairRows, _ := pair.tail(key.Limit)
		rows, extra = joinPairCloses(rows, pairRows)
	}
	if len(rows) < engineMinCandles {
		s.err = fmt.Errorf("Insufficient data: %d candles", len(rows))
		return s
	}
	timeframe := key.Key.Timeframe
	s.frame, s.err = strategyengine.NewFrame(rows, extra, c.market.currentTiming(timeframe, key.Timed))
	if s.err != nil || !key.Timed {
		return s
	}
	s.cutoffMs = c.cutoffMs()
	selection, err := c.selectClosed(f, timeframe, s.cutoffMs, key.Limit, strategyengine.MinClosedRows)
	if err == nil && pair != nil {
		s.decision, err = c.closedPair(selection, pair, key, pairSymbol)
	}
	if err != nil {
		s.hold = err.Error()
	}
	s.selection = selection
	return s
}

type engineStrategyRefs struct {
	Open           *StrategyRef                   `json:"open"`
	Closes         []StrategyRef                  `json:"closes"`
	CloseOwner     string                         `json:"close_owner"`
	Invert         bool                           `json:"invert_open_signal"`
	OpenSide       *string                        `json:"open_side"`
	RegimeOverride *strategyengine.RegimeOverride `json:"regime_override"`
}

type engineBooks struct {
	Sections map[string]marketL2BookPayload
	Refused  string
}

type engineCheckInput struct {
	id             string
	slot           hlBatchSlot
	pos            PositionCtx
	entry          feedStrategyRequirement
	specs          []marketPayloadFrameSpec
	snapshot       *marketSnapshot
	symbol         string
	tf             string
	limit          int
	atr            string
	mark           float64
	regimeEnabled  bool
	regimeWindows  string
	decisionTF     string
	injectedRegime *string
	spot           *spotCandlePlan
}

type engineCheck struct {
	*engineCheckInput
	refs   engineStrategyRefs
	cycle  *engineCycle
	frames map[marketFeedKey]*engineFrame
	signal *engineSignalState
	lot    hlLotLookup
	books  *engineBooks
	mark   float64
	notes  []string
	// closedFunding is the funding history that a closed-bar decision reads.
	closedFunding []any
}

func (e *engineCheck) note(format string, args ...any) {
	e.notes = append(e.notes, fmt.Sprintf(format, args...))
}

// engineCandleLimit is the count of candles that a check reads.
func engineCandleLimit(sc StrategyConfig, rc *RegimeConfig) int {
	if rc != nil && rc.Enabled {
		return regimeRequiredOhlcvLimit(regimeConfigForStrategy(sc, rc))
	}
	return hlBatchPythonDefaultOhlcvLimit
}

func recoverStrategyEngine(notes *string, err *error) {
	if r := recover(); r != nil {
		*notes = strings.TrimSpace(*notes + fmt.Sprintf("\nstrategy engine panic: %v\n%s", r, debug.Stack()))
		*err = fmt.Errorf("strategy engine panic: %v", r)
	}
}

// runStrategyEngineCheck decides one Hyperliquid check in this process, from the sealed snapshot that the Python check would get.
// The notes carry the text that Python writes to stderr.
func runStrategyEngineCheck(sc StrategyConfig, posCtx PositionCtx, rc *RegimeConfig, atrMethod string, mark float64, side regimeSideResolution, feed *marketFeedContext, lot hlLotLookup) (*HyperliquidResult, string, error) {
	in, notes, err := prepareEngineCheck(sc, posCtx, rc, atrMethod, mark, side, feed)
	if err != nil {
		return nil, notes, err
	}
	return in.decide(feed.engineCycle(), lot, nil)
}

func prepareEngineCheck(sc StrategyConfig, posCtx PositionCtx, rc *RegimeConfig, atrMethod string, mark float64, side regimeSideResolution, feed *marketFeedContext) (in *engineCheckInput, notes string, err error) {
	defer recoverStrategyEngine(&notes, &err)
	specs, _, ok := feed.frameSpecs(sc)
	if !ok {
		return nil, "", fmt.Errorf("strategy %s is outside the market feed contract", sc.ID)
	}
	in = &engineCheckInput{id: sc.ID, pos: posCtx, specs: specs, snapshot: feed.Snapshot, symbol: hyperliquidSymbol(sc.Args), tf: hyperliquidTimeframe(sc.Args),
		limit: engineCandleLimit(sc, rc), atr: atrMethod, mark: mark, decisionTF: closedBarDecisionRegimeTimeframe(sc, rc)}
	in.entry, _ = feed.entryFor(sc.ID)
	if in.slot, err = buildHyperliquidBatchSlotWithSide(sc, posCtx, rc, side); err != nil {
		return nil, "", err
	}
	if err = in.ownPosition(); err != nil {
		return nil, "", err
	}
	if rc != nil && rc.Enabled {
		in.regimeEnabled, in.regimeWindows = true, regimeWindowsSpecJSON(regimeConfigForStrategy(sc, rc))
	}
	if raw, injected := globalRegimeStore.InjectionJSONForStrategy(sc, rc); injected {
		in.injectedRegime = &raw
	}
	return in, "", nil
}

func (in *engineCheckInput) ownPosition() error {
	in.pos.RegimeWindows, in.pos.RegimeSnapshots, in.pos.DirectionCertifiedStatesAtOpen = nil, nil, nil
	if in.pos.RestingTP != nil {
		in.pos.RestingTP = &restingTPRuleRequest{}
		if err := json.Unmarshal(in.slot.RestingTPRule, in.pos.RestingTP); err != nil {
			return fmt.Errorf("resting take-profit rule: %w", err)
		}
	}
	if in.pos.StopATR != nil {
		in.pos.StopATR = &stopATRRequest{}
		if err := json.Unmarshal(in.slot.StopATR, in.pos.StopATR); err != nil {
			return fmt.Errorf("live_atr_stop request: %w", err)
		}
	}
	return nil
}

var runEngineCheckFn = (*engineCheck).run

func (in *engineCheckInput) decide(cycle *engineCycle, lot hlLotLookup, books *engineBooks) (result *HyperliquidResult, notes string, err error) {
	e := &engineCheck{engineCheckInput: in, cycle: cycle, frames: map[marketFeedKey]*engineFrame{}, mark: in.mark, lot: lot, books: books}
	defer func() {
		notes = strings.Join(e.notes, "\n")
		if err != nil {
			result = nil
		}
	}()
	defer func() {
		if r := recover(); r != nil {
			e.note("strategy engine panic: %v\n%s", r, debug.Stack())
			err = fmt.Errorf("strategy engine panic: %v", r)
		}
	}()
	if len(in.slot.StrategyRefs) > 0 {
		if err := json.Unmarshal(in.slot.StrategyRefs, &e.refs); err != nil {
			return nil, "", fmt.Errorf("strategy refs: %w", err)
		}
	}
	for _, spec := range in.specs {
		f, err := cycle.frame(spec)
		if err != nil {
			return nil, "", err
		}
		if !spec.Optional || len(f.rows) > 0 {
			e.frames[spec.Key] = f
		}
	}
	if e.mark <= 0 && in.snapshot != nil {
		if mid, ok := in.snapshot.mids[e.symbol]; ok && mid.Px > 0 && in.snapshot.SealedAt.Sub(mid.RecvAt) <= feedMidStaleAfter {
			e.mark = mid.Px
		}
	}
	result, err = runEngineCheckFn(e)
	return result, "", err
}

func (e *engineCheck) run() (*HyperliquidResult, error) {
	if e.refs.OpenSide != nil && (e.refs.Invert || e.slot.ClosedBar) {
		return nil, errors.New("open_side cannot be combined with invert_open_signal or closed_bar_decisions")
	}
	var err error
	if e.signal, err = e.signalState(); err != nil {
		return nil, err
	}
	if e.signal.err != nil {
		return nil, e.signal.err
	}
	frame := e.signal.frame
	atrNow := strategyengine.LatestATR(frame, e.atr)
	price := frame.Close[frame.Len()-1]
	markPrice := price
	if e.mark > 0 {
		price = e.mark
	}

	view, windows, err := e.regime(frame)
	if err != nil {
		return nil, err
	}
	view, echo := strategyengine.ApplyRegimeOverride(view, e.refs.RegimeOverride, e.slot.RegimeATRWindow)
	payload, regimeText, err := engineRegimePayload(view.Payload)
	if err != nil {
		return nil, err
	}
	out := &HyperliquidResult{raw: engineRawOutput{Regimes: map[string]json.RawMessage{"regime": regimeText}}, Strategy: e.slot.Strategy, Symbol: e.symbol, Timeframe: e.tf, Price: price, Indicators: map[string]interface{}{},
		Mode: e.slot.Mode, Platform: "hyperliquid", Timestamp: time.Now().UTC().Format("2006-01-02T15:04:05.000000+00:00")}

	openName := e.openName()
	htf := e.newHTF(openName)
	decision := frame
	if e.slot.ClosedBar {
		var decisionRegime *RegimePayload
		if decision, decisionRegime, err = e.closedDecision(htf, windows, echo, out); err != nil {
			return nil, err
		}
		out.DecisionRegime = decisionRegime
	}
	openParams, decision, err := e.openInputs(openName, frame, decision)
	if err != nil {
		return nil, err
	}
	if !e.slot.ClosedBar && e.mark <= 0 {
		out.Price = decision.Close[decision.Len()-1]
	}
	resting := e.restingObservation()
	market := closeEvalMarket{MarkPrice: markPrice, ATR: atrNow, Regime: view.LiveATR}
	if resting != nil {
		market.RestingRule = &resting.rule
	}
	evaluation, last, signal, err := e.evaluate(openName, openParams, frame, decision, market)
	if err != nil {
		return nil, err
	}
	if e.refs.OpenSide != nil {
		signal = applyOpenSide(signal, *e.refs.OpenSide)
		out.OpenSideApplied = e.refs.OpenSide
	}
	signal = htf.filter(signal, decision != nil)
	if evaluation != nil {
		fields, composed, err := evaluation.decide(signal)
		if err != nil {
			return nil, err
		}
		composed = e.applyVenueCloseGate(&fields, composed, out.Price)
		fields.OpenSideApplied, fields.ClosedBar, fields.DecisionRegime = out.OpenSideApplied, out.ClosedBar, out.DecisionRegime
		out.StrategyDecisionFields, signal = fields, composed
	}
	out.Signal, out.Regime, out.HTFFilter = signal, payload, htf.echo()
	e.indicators(out, last, decision)
	for name, v := range htf.indicators {
		out.Indicators[name] = v
	}
	if resting != nil {
		out.RestingTPRule = resting.echo(e.pos.RestingTP, evaluation)
	}
	if echo != nil {
		out.RegimeOverride = &RegimeOverrideEcho{Revision: echo.Revision, Label: echo.Label, Applied: echo.Applied, DecisionApplied: echo.DecisionApplied}
	}
	if e.pos.StopATR != nil {
		out.StopATR = e.stopATR(*e.pos.StopATR)
	}
	return out, nil
}

func (e *engineCheck) openName() string {
	if e.refs.Open != nil && e.refs.Open.Name != "" {
		return e.refs.Open.Name
	}
	return e.slot.Strategy
}

func (e *engineCheck) signalState() (*engineSignalState, error) {
	if e.spot != nil {
		return e.spotSignal()
	}
	key := feedKeyFor(e.symbol, e.tf)
	frame := e.frames[key]
	if frame == nil {
		return nil, fmt.Errorf("market payload has no frame for %s", key.PayloadID())
	}
	return e.cycle.signal(frame, nil, "", engineSignalKey{Key: key, Limit: e.limit, Rows: len(frame.rows),
		Timed: e.slot.ClosedBar || e.pos.RestingTP != nil || e.pos.StopATR != nil}), nil
}

func (e *engineCheck) sideFrame(timeframe string, spot *candleNeed) (*engineFrame, error) {
	if e.spot == nil {
		key := feedKeyFor(e.symbol, timeframe)
		if f := e.frames[key]; f != nil {
			return f, nil
		}
		return nil, fmt.Errorf("market payload has no frame for %s", key.PayloadID())
	}
	if spot == nil {
		return nil, fmt.Errorf("the %s %s candles are outside the read plan of this check", e.symbol, timeframe)
	}
	return e.cycle.candleFrame(*spot)
}

func (e *engineCheck) applyVenueCloseGate(fields *StrategyDecisionFields, signal int, price float64) int {
	fraction := fields.CloseFraction
	if e.cycle.market != hyperliquidEngineMarket || e.slot.Mode != string(ScopeLive) || fraction <= 0 || fraction >= 1 {
		return signal
	}
	fields.CloseGateInput = &venueCloseGateInput{}
	if !e.lot.Known {
		return signal
	}
	decimals := e.lot.SzDecimals
	fields.CloseGateInput.LotDecimals = &decimals
	quantity, _ := e.slot.PositionCtx["current_quantity"].(float64)
	if quantity <= 0 {
		return signal
	}
	detail := &venueCloseGateDetail{RequestedQty: quantity * fraction, LotDecimals: decimals, MinNotionalUSD: hlVenueMinOrderNotionalUSD, GateThresholdUSD: hlVenueCloseGateThresholdUSD()}
	detail.FlooredQty = hlFloorLotSize(detail.RequestedQty, decimals)
	notional := "None"
	if price > 0 {
		value := detail.FlooredQty * price
		detail.NotionalUSD, notional = &value, fmt.Sprint(value)
	}
	if detail.FlooredQty > 0 && (detail.NotionalUSD == nil || *detail.NotionalUSD >= detail.GateThresholdUSD) {
		return signal
	}
	e.note("Venue close gate: %s close_fraction %.6g -> 0 (requested %.10g, floored %.10g at %d decimals, notional %s, min %v, gate %.4g)",
		e.symbol, fraction, detail.RequestedQty, detail.FlooredQty, decimals, notional, detail.MinNotionalUSD, detail.GateThresholdUSD)
	fields.CloseFraction, fields.CloseGate, fields.CloseGateDetail = 0, venueCloseGateBelowMinimum, detail
	return composeOpenCloseSignal(fields.OpenAction, 0, e.slot.PositionSide)
}

func applyOpenSide(signal int, side string) int {
	switch {
	case signal == 0:
		return 0
	case side == regimeSideLong:
		return 1
	case side == regimeSideShort:
		return -1
	}
	return 0
}

var engineRegimeSpecs sync.Map

func parseEngineRegimeSpecs(raw string) (map[string]strategyengine.RegimeSpec, error) {
	if cached, ok := engineRegimeSpecs.Load(raw); ok {
		return cached.(map[string]strategyengine.RegimeSpec), nil
	}
	specs, err := strategyengine.ParseRegimeWindows(raw)
	if err == nil {
		engineRegimeSpecs.Store(raw, specs)
	}
	return specs, err
}

func (e *engineCheck) regime(frame *strategyengine.Frame) (strategyengine.RegimeView, map[string]strategyengine.RegimeSpec, error) {
	request := strategyengine.RegimeRequest{Enabled: e.regimeEnabled, ATRWindow: e.slot.RegimeATRWindow, Injected: e.injectedRegime}
	if request.Enabled {
		var err error
		if request.Windows, err = parseEngineRegimeSpecs(e.regimeWindows); err != nil {
			return strategyengine.RegimeView{}, nil, err
		}
	}
	view, err := strategyengine.PrepareRegime(frame, request)
	return view, request.Windows, err
}

// engineRegimePayload reads the payload as the scheduler reads the text of a Python check, so both engines pass the same validation.
func engineRegimePayload(p strategyengine.RegimePayload) (*RegimePayload, json.RawMessage, error) {
	raw, err := json.Marshal(p)
	if err != nil {
		return nil, nil, err
	}
	out := &RegimePayload{}
	return out, raw, json.Unmarshal(raw, out)
}

// closedDecision returns the closed frame that decides an entry, or nil when this check must hold its entry.
func (e *engineCheck) closedDecision(htf *engineHTF, windows map[string]strategyengine.RegimeSpec, echo *strategyengine.RegimeOverrideEcho, out *HyperliquidResult) (*strategyengine.Frame, *RegimePayload, error) {
	held := func(reason string) (*strategyengine.Frame, *RegimePayload, error) {
		out.ClosedBar = &ClosedBarDecision{Enabled: true, Held: true, HoldReason: reason, CutoffMs: e.signal.cutoffMs}
		e.note("Closed-bar decision held for %s %s: %s", e.symbol, e.tf, reason)
		htf.notEvaluated("the closed-bar decision held before the higher-timeframe filter ran: " + reason)
		return nil, nil, nil
	}
	if e.signal.hold != "" {
		return held(e.signal.hold)
	}
	selection := e.signal.selection
	own, err := e.cycle.market.closedFrame(selection)
	if err != nil {
		return nil, nil, err
	}
	frame := own
	if e.signal.decision != nil {
		frame = e.signal.decision
	}
	if htf.openName == fundingRecordsStrategyName {
		if e.closedFunding, err = e.fundingRecords(int64(selection.Rows[0][0]), selection.BoundaryMS); err != nil {
			return held("funding history: " + err.Error())
		}
	}
	var payload *RegimePayload
	if e.regimeEnabled {
		regimeFrame := own
		tf := e.decisionTF
		if tf == "" {
			tf = e.tf
		}
		if tf != e.tf {
			var need *candleNeed
			if e.spot != nil {
				need = e.spot.decisionRegime
			}
			closed, hold := e.closedFrame(tf, need, e.limit, selection.BoundaryMS, 1)
			if hold != "" {
				return held(e.cycle.market.hold("decision regime", tf, hold))
			}
			if regimeFrame, err = e.cycle.market.closedFrame(closed); err != nil {
				return nil, nil, err
			}
		}
		view, err := strategyengine.PrepareRegime(regimeFrame, strategyengine.RegimeRequest{Enabled: true, Windows: windows})
		if err != nil {
			return nil, nil, err
		}
		if _, applied := strategyengine.ApplyRegimeOverride(view, e.refs.RegimeOverride, ""); applied != nil && echo != nil {
			echo.DecisionApplied = applied.Applied
		}
		if payload, out.raw.Regimes["decision_regime"], err = engineRegimePayload(view.Payload); err != nil {
			return nil, nil, err
		}
	}
	if htf.applies {
		closed, hold := e.closedFrame(htf.timeframe, htf.need(), strategyengine.HTFLimit, selection.BoundaryMS, strategyengine.HTFEMAPeriod)
		if hold != "" {
			htf.unavailable(hold)
			return held(e.cycle.market.hold("higher timeframe", htf.timeframe, hold))
		}
		htf.closed = closed
	}
	out.ClosedBar = &ClosedBarDecision{Enabled: true, CutoffMs: selection.CutoffMS, DecisionBoundaryMs: selection.BoundaryMS, BarOpenMs: selection.BarOpenMS,
		ClosureRule: e.cycle.market.closureRule, IntervalMs: selection.IntervalMS, Rows: len(selection.Rows),
		FormingRowsDropped: selection.FormingRows, InputSHA256: selection.InputSHA256()}
	return frame, payload, nil
}

func (e *engineCheck) closedFrame(timeframe string, spot *candleNeed, limit int, cutoffMs int64, minRows int) (*strategyengine.ClosedSelection, string) {
	f, err := e.sideFrame(timeframe, spot)
	if err != nil {
		if e.spot != nil {
			err = fmt.Errorf("fetching %s %s candles failed: %w", e.symbol, timeframe, err)
		}
		return nil, err.Error()
	}
	selection, err := e.cycle.selectClosed(f, timeframe, cutoffMs, limit, minRows)
	if err != nil {
		return nil, err.Error()
	}
	return selection, ""
}

// evaluate runs the open strategy and the configured closes. Without strategy refs it runs the open strategy alone.
func (e *engineCheck) evaluate(openName string, params map[string]interface{}, frame, decision *strategyengine.Frame, market closeEvalMarket) (*entryExitEvaluation, *strategyengine.Result, int, error) {
	platform := e.cycle.market.platform
	run := func(name string, params map[string]interface{}, protection bool) (*strategyengine.Result, error) {
		on := decision
		if protection {
			on = frame
		}
		result, _, err := strategyengine.Evaluate(name, platform, params, on)
		return result, err
	}
	checkParams := func(name string, params map[string]interface{}) error {
		_, err := strategyengine.ResolveParams(name, platform, params)
		return err
	}
	if len(e.slot.StrategyRefs) == 0 {
		if decision == nil {
			return nil, nil, 0, checkParams(openName, params)
		}
		result, err := run(openName, params, false)
		return nil, result, lastSignal(result), err
	}
	request := entryExitRequest{Strategy: e.slot.Strategy, OpenStrategy: openName, Closes: e.refs.Closes, CloseOwner: e.refs.CloseOwner,
		PositionSide: e.slot.PositionSide, Market: market, OpenParams: params, DecisionHeld: decision == nil, Protection: e.slot.ClosedBar,
		Invert: e.refs.Invert, Evaluate: run, CheckParams: checkParams}
	if e.slot.PositionCtx != nil {
		request.Position = closeEvalPosition{Side: e.pos.Side, AvgCost: e.pos.AvgCost, Quantity: e.pos.Quantity, InitialQuantity: e.pos.InitialQuantity,
			EntryATR: e.pos.EntryATR, RiskAnchorPrice: e.pos.RiskAnchorPrice, Regime: e.pos.Regime, RestingLimit: e.cycle.market.restingLimit}
	}
	evaluation, err := evaluateEntryExit(request)
	if err != nil {
		return nil, nil, 0, err
	}
	if evaluation.MissingLine {
		e.note("[WARN] close strategy 'avwap_stop' is configured but the open strategy produced no usable 'avwap' value; the position is protected only by the engine stop-loss (#1196).")
	}
	return evaluation, evaluation.Open, evaluation.OpenSignal, nil
}

func (e *engineCheck) indicators(out *HyperliquidResult, last *strategyengine.Result, decision *strategyengine.Frame) {
	if last == nil || decision == nil {
		return
	}
	hasATR := false
	for _, c := range last.Columns {
		hasATR = hasATR || c.Name == "atr"
		switch {
		case c.Name == "position":
		case c.Text != nil && slices.Contains(e.cycle.market.textColumns, c.Name):
			if out.IndicatorLabels == nil {
				out.IndicatorLabels = map[string]string{}
			}
			out.IndicatorLabels[c.Name] = c.Text[len(c.Text)-1]
		case c.Text != nil:
			// Python also reports a text cell that reads as a number, such as a quote price.
			if v, ok := strategyengine.PythonFloat(c.Text[len(c.Text)-1]); ok {
				e.putIndicator(out.Indicators, c.Name, v)
			}
		default:
			e.putIndicator(out.Indicators, c.Name, c.Values[len(c.Values)-1])
		}
	}
	if !hasATR {
		e.putIndicator(out.Indicators, "atr", strategyengine.LastATR(decision, e.atr))
	}
}

func (e *engineCheck) putIndicator(out map[string]interface{}, name string, v float64) {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return
	}
	if !e.cycle.market.keepsFullPrecision(name) {
		v = strategyengine.RoundDigits(v, 6)
	}
	out[name] = v
}

type engineHTF struct {
	check      *engineCheck
	openName   string
	enabled    bool
	applies    bool
	timeframe  string
	block      *strategyengine.HTFBlock
	closed     *strategyengine.ClosedSelection
	indicators map[string]float64
}

func (e *engineCheck) newHTF(openName string) *engineHTF {
	h := &engineHTF{check: e, openName: openName, enabled: e.slot.HTFFilter, timeframe: strategyengine.HigherTimeframe(e.tf)}
	h.applies = h.enabled && !slices.Contains(engineHTFExcluded, openName)
	if h.enabled && !h.applies {
		block := strategyengine.HTFSkipped(e.tf, openName)
		h.block = &block
	}
	return h
}

func (h *engineHTF) notEvaluated(cause string) {
	if h.enabled && h.block == nil {
		block := strategyengine.HTFNotEvaluated(h.check.tf, cause)
		h.block = &block
	}
}

func (h *engineHTF) unavailable(reason string) {
	h.block = &strategyengine.HTFBlock{Status: strategyengine.HTFStatusUnavailable, Timeframe: h.timeframe, Reason: reason}
	h.check.note("HTF filter unavailable for %s %s: %s - the open signal is not filtered; the scheduler holds position-increasing entries", h.check.symbol, h.timeframe, reason)
}

func (h *engineHTF) filter(signal int, decided bool) int {
	if decided && h.applies && h.block == nil {
		filtered, block, indicators := strategyengine.FilterByHigherTimeframe(signal, h.check.symbol, h.check.tf, h.closes)
		if block.Status == strategyengine.HTFStatusUnavailable {
			h.unavailable(block.Reason)
		} else if filtered != signal {
			h.check.note("HTF filter: %d → %d (HTF trend=%d)", signal, filtered, block.Trend)
		}
		h.block, h.indicators, signal = &block, indicators, filtered
	}
	h.notEvaluated("the check produced no decision frame for the higher-timeframe filter")
	return signal
}

func (h *engineHTF) closes(timeframe string, limit int) ([]float64, error) {
	var rows [][]float64
	if h.closed != nil {
		rows = h.closed.Rows
	} else {
		f, err := h.check.sideFrame(timeframe, h.need())
		if err != nil && h.check.spot == nil {
			err = fmt.Errorf("MarketPayloadError: %w", err)
		}
		if err != nil {
			return nil, err
		}
		rows, _ = f.tail(limit)
	}
	if len(rows) == 0 && h.check.cycle.market.historySource == regimePlatformRobinhood {
		return nil, nil
	}
	out := make([]float64, len(rows))
	for i, row := range rows {
		out[i] = row[4]
	}
	return out, nil
}

func (h *engineHTF) need() *candleNeed {
	if h.check.spot == nil {
		return nil
	}
	return h.check.spot.htf
}

func (h *engineHTF) echo() *HTFFilterEcho {
	if h.block == nil {
		return nil
	}
	trend := h.block.Trend
	return &HTFFilterEcho{Status: h.block.Status, Timeframe: h.block.Timeframe, Trend: &trend, Reason: h.block.Reason}
}

type engineRestingObservation struct {
	rule       restingRuleInput
	cutoffMs   int64
	entryBarMs int64
	rows       [][]float64
	timings    []strategyengine.BarTiming
	next       int64
	nextReach  *float64
	stopBar    int64
}

func (e *engineCheck) restingObservation() *engineRestingObservation {
	request := e.pos.RestingTP
	if request == nil {
		return nil
	}
	obs := &engineRestingObservation{cutoffMs: e.signal.cutoffMs, next: request.ScannedThroughMs, nextReach: request.PriorReachPx,
		rule: restingRuleInput{SzDecimals: request.SzDecimals, PriorReachPx: request.PriorReachPx, StopTriggerPx: request.StopTriggerPx,
			HoldReason: strings.TrimSpace(request.HoldReason), Coverage: "complete"}}
	side := strings.ToLower(strings.TrimSpace(e.pos.Side))
	switch {
	case obs.rule.HoldReason != "":
	case request.EntryTimeMs <= 0:
		obs.rule.HoldReason = restingTPHoldEntryTime
	case side != "long" && side != "short":
		obs.rule.HoldReason = "position_missing"
	case e.signal.hold != "":
		obs.rule.HoldReason = "closed_history_unavailable: " + e.signal.hold
	}
	if obs.rule.HoldReason != "" {
		e.note("Resting take-profit rule held for %s %s: %s", e.symbol, e.tf, obs.rule.HoldReason)
		return obs
	}
	obs.collect(e.signal.selection, request, side)
	scan := scanRestingRule(obs.rule, side)
	if scan.LastScanned != 0 {
		obs.next = scan.LastScanned
	}
	if scan.Best != nil {
		obs.nextReach = &scan.Best.Px
	}
	obs.stopBar = scan.StopBar
	return obs
}

// collect takes the closed bars after the last scanned bar, or from the entry bar when no bar was scanned.
func (o *engineRestingObservation) collect(selection *strategyengine.ClosedSelection, request *restingTPRuleRequest, side string) {
	start, entryBar := -1, false
	for i, t := range selection.Timings {
		if t.OpenMS <= request.EntryTimeMs && request.EntryTimeMs < t.OpenMS+selection.IntervalMS {
			o.entryBarMs = t.OpenMS
			if request.ScannedThroughMs == 0 {
				start, entryBar = i, true
				break
			}
		}
		if (request.ScannedThroughMs != 0 && t.OpenMS > request.ScannedThroughMs) || (request.ScannedThroughMs == 0 && t.OpenMS > request.EntryTimeMs) {
			start = i
			break
		}
	}
	if start < 0 {
		return
	}
	if request.ScannedThroughMs != 0 && selection.Timings[start].OpenMS > request.ScannedThroughMs+selection.IntervalMS || request.ScannedThroughMs == 0 && !entryBar {
		o.rule.Coverage = restingTPCoverageTruncated
	}
	o.rows, o.timings = selection.Rows[start:], selection.Timings[start:]
	for i, row := range o.rows {
		bar := restingBar{OpenMs: o.timings[i].OpenMS, Favorable: row[2], Adverse: row[3]}
		if side == "short" {
			bar.Favorable, bar.Adverse = bar.Adverse, bar.Favorable
		}
		if entryBar && i == 0 {
			bar.Favorable, bar.Adverse = row[4], row[4]
		}
		o.rule.Bars = append(o.rule.Bars, bar)
	}
}

func (o *engineRestingObservation) echo(request *restingTPRuleRequest, evaluation *entryExitEvaluation) *RestingTPRuleEcho {
	out := &RestingTPRuleEcho{V: request.V, Enabled: true, Held: o.rule.HoldReason != "", HoldReason: o.rule.HoldReason, KTicks: request.KTicks,
		SzDecimals: request.SzDecimals, CutoffMs: o.cutoffMs, EntryTimeMs: request.EntryTimeMs, EntryBarOpenMs: o.entryBarMs,
		StopTriggerPx: request.StopTriggerPx, Coverage: o.rule.Coverage, ObservedBars: len(o.rule.Bars), ScannedThroughMs: request.ScannedThroughMs,
		PriorReachPx: request.PriorReachPx, NextScannedThroughMs: o.next, NextReachPx: o.nextReach, StopReachedBarOpenMs: o.stopBar}
	if n := len(o.timings); n > 0 {
		out.FirstObservedOpenMs, out.LastObservedOpenMs = o.timings[0].OpenMS, o.timings[n-1].OpenMS
		out.ObservedRowsSHA256 = (&strategyengine.ClosedSelection{Rows: o.rows, Timings: o.timings}).InputSHA256()
	}
	if evaluation != nil {
		if fill := evaluation.restingFill(); fill != nil {
			out.Verdict = fill.Verdict
			if fill.restingScanEvidence != nil {
				out.ReachBarOpenMs = fill.ReachBarOpenMs
			}
		}
	}
	return out
}

func (e *engineCheck) stopATR(request stopATRRequest) *StopATREcho {
	out := &StopATREcho{V: request.V, Timeframe: strings.TrimSpace(request.Timeframe), Period: request.Period, Method: request.Method, CutoffMs: e.signal.cutoffMs}
	hold := func(format string, args ...any) *StopATREcho {
		out.Held, out.HoldReason = true, fmt.Sprintf(format, args...)
		return out
	}
	switch {
	case out.Timeframe != e.tf:
		return hold("timeframe_mismatch: requested %s but the check runs %s", out.Timeframe, e.tf)
	case e.signal.hold != "":
		return hold("closed_history_unavailable: %s", e.signal.hold)
	}
	selection := e.signal.selection
	if len(selection.Rows) < request.Period+1 {
		return hold("insufficient_closed_history: %d closed bars (need %d)", len(selection.Rows), request.Period+1)
	}
	frame, err := selection.Frame()
	if err != nil {
		return hold("observation_failed: %v", err)
	}
	atr := strategyengine.LatestATR(frame, request.Method)
	if !finitePositive(atr) {
		return hold("atr_unusable: %v", atr)
	}
	out.BarOpenMs, out.BarCloseMs, out.IntervalMs, out.ATR, out.Rows, out.InputSHA256 =
		selection.BarOpenMS, selection.BoundaryMS, selection.IntervalMS, atr, len(selection.Rows), selection.InputSHA256()
	return out
}
