package main

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"sync"
	"sync/atomic"

	"trading-scheduler/strategyengine"
)

const (
	diMomentumEngineMaxJobs  = 256
	diMomentumEngineMaxBytes = 8 << 20
)

type diMomentumEngineSelection struct {
	Mode       string
	Explicit   bool
	Generation int64
}

func (s diMomentumEngineSelection) useGo() bool {
	return s.Mode == supportJobEngineGo
}

func (s diMomentumEngineSelection) view() supportJobView {
	v := supportJobView{Engine: supportJobEnginePython, Source: supportJobSourceDefault, Generation: s.Generation}
	if s.useGo() {
		v.Engine = supportJobEngineGo
	}
	if s.Explicit {
		v.Source = supportJobSourceConfig
	}
	return v
}

var (
	diMomentumEngineState     atomic.Pointer[diMomentumEngineSelection]
	diMomentumEnginePublishMu sync.Mutex
)

func currentDIMomentumEngine() diMomentumEngineSelection {
	if sel := diMomentumEngineState.Load(); sel != nil {
		return *sel
	}
	return diMomentumEngineSelection{}
}

func publishDIMomentumEngine(cfg *Config) diMomentumEngineSelection {
	diMomentumEnginePublishMu.Lock()
	defer diMomentumEnginePublishMu.Unlock()
	want := cfg.diMomentumEngine()
	cur := currentDIMomentumEngine()
	next := diMomentumEngineSelection{Mode: want.Engine, Explicit: want.Source == supportJobSourceConfig, Generation: cur.Generation}
	if cur == next {
		return cur
	}
	next.Generation++
	diMomentumEngineState.Store(&next)
	return next
}

type diMomentumEngineFrame struct {
	rows   [][]float64
	timing *strategyengine.SealedTiming
	err    error
}

func diMomentumWireFloat(v float64) float64 {
	if v == 0 {
		return 0
	}
	return v
}

func newDIMomentumEngineFrame(f diMomentumEnvelopeFrame) diMomentumEngineFrame {
	out := diMomentumEngineFrame{rows: make([][]float64, len(f.Rows))}
	for i := range f.Rows {
		row := make([]float64, len(f.Rows[i]))
		for k, v := range f.Rows[i] {
			row[k] = diMomentumWireFloat(v)
		}
		out.rows[i] = row
	}
	if f.Timing == nil {
		return out
	}
	out.timing = &strategyengine.SealedTiming{Rule: f.Timing.Rule, IntervalMS: f.Timing.IntervalMs, Bars: make([]strategyengine.BarTiming, len(f.Timing.Bars))}
	for i, bar := range f.Timing.Bars {
		open, okOpen := bar[0].(int64)
		closed, okClose := bar[1].(int64)
		has, okHas := bar[2].(bool)
		if !okOpen || !okClose || !okHas {
			out.err = fmt.Errorf("timing row %d holds %T, %T, %T, want int64, int64, bool", i, bar[0], bar[1], bar[2])
			return out
		}
		out.timing.Bars[i] = strategyengine.BarTiming{OpenMS: open, CloseMS: closed, HasClose: has}
	}
	return out
}

func diMomentumEngineRefusal(stdin []byte, jobs int, label string) error {
	switch {
	case len(stdin) > diMomentumEngineMaxBytes:
		return errors.New("calculation refused: input is larger than the limit")
	case jobs > diMomentumEngineMaxJobs:
		return fmt.Errorf("calculation refused: input has %d %s, above %d", jobs, label, diMomentumEngineMaxJobs)
	}
	return nil
}

func diMomentumEngineStopped(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("calculation stopped: %w", err)
	}
	return nil
}

type diMomentumEngineBatch struct {
	frames map[string]diMomentumEnvelopeFrame
	ready  map[string]diMomentumEngineFrame
	hook   func()
	logf   func(format string, a ...any)
}

func (b *diMomentumEngineBatch) frame(id string) (diMomentumEngineFrame, error) {
	f, ok := b.ready[id]
	if !ok {
		f = newDIMomentumEngineFrame(b.frames[id])
		b.ready[id] = f
	}
	return f, f.err
}

func (b *diMomentumEngineBatch) guard(what string, calculate func() error) (failure string) {
	defer func() {
		if r := recover(); r != nil {
			b.logf("[di-momentum] WARN: the Go calculation of %s stopped by a panic (%v); the other calculations continue (trading unaffected)\n%s", what, r, debug.Stack())
			failure = fmt.Sprintf("calculation failed: panic: %v", r)
		}
	}()
	if b.hook != nil {
		b.hook()
	}
	if err := calculate(); err != nil {
		return "calculation failed: " + err.Error()
	}
	return ""
}

func diMomentumHoldReason(err error) (string, error) {
	var h *strategyengine.ClosedBarHold
	if errors.As(err, &h) {
		return h.Reason, nil
	}
	return "", err
}

func (b *diMomentumEngineBatch) warnings(ctx context.Context, stdin []byte, jobs []diMomentumEnvelopeJob) ([]diMomentumCalcResult, map[string]string, error) {
	if err := diMomentumEngineRefusal(stdin, len(jobs), "jobs"); err != nil {
		return nil, nil, err
	}
	results := make([]diMomentumCalcResult, 0, len(jobs))
	failures := make(map[string]string)
	for _, j := range jobs {
		if err := diMomentumEngineStopped(ctx); err != nil {
			return nil, nil, err
		}
		failure := b.guard(fmt.Sprintf("warning %s (%s, period %d)", j.ID, j.Timeframe, j.Period), func() error {
			r, err := b.warning(j)
			if err == nil {
				results = append(results, r)
			}
			return err
		})
		if failure != "" {
			failures[j.ID] = failure
		}
	}
	return results, failures, diMomentumEngineStopped(ctx)
}

func (b *diMomentumEngineBatch) warning(j diMomentumEnvelopeJob) (diMomentumCalcResult, error) {
	f, err := b.frame(j.Frame)
	if err != nil {
		return diMomentumCalcResult{}, err
	}
	m, err := strategyengine.ComputeDIMomentum(f.rows, f.timing, j.Timeframe, j.Period, j.CutoffMs)
	if err != nil {
		reason, err := diMomentumHoldReason(err)
		return diMomentumCalcResult{ID: j.ID, Reason: reason}, err
	}
	return diMomentumCalcResult{
		ID: j.ID, OK: true, ADX: m.ADX, PlusDI: m.PlusDI, MinusDI: m.MinusDI, ATR: m.ATR, BarOpenMs: m.BarOpenMS, BoundaryMs: m.BoundaryMS,
		Rows: m.Rows, FormingRowsDropped: m.FormingRows, InputSHA256: m.InputSHA256, CalcVersion: strategyengine.DIMomentumVersion, Period: m.Period,
		Close: m.Close, ClosureRule: strategyengine.RuleHyperliquidNative, ATRPeriod: strategyengine.DIMomentumATRPeriod, ATRMethod: strategyengine.DIMomentumATRMethod,
	}, nil
}

func (b *diMomentumEngineBatch) outcomes(ctx context.Context, stdin []byte, jobs []diMomentumOutcomeEnvelopeJob) (map[string]diMomentumOutcomeChildResult, map[string]string, error) {
	if err := diMomentumEngineRefusal(stdin, len(jobs), "outcome jobs"); err != nil {
		return nil, nil, err
	}
	results := make(map[string]diMomentumOutcomeChildResult, len(jobs))
	failures := make(map[string]string)
	for _, j := range jobs {
		if err := diMomentumEngineStopped(ctx); err != nil {
			return nil, nil, err
		}
		failure := b.guard("outcome "+j.ID, func() error {
			r, err := b.outcome(j)
			if err == nil {
				results[j.ID] = r
			}
			return err
		})
		if failure != "" {
			failures[j.ID] = failure
		}
	}
	return results, failures, diMomentumEngineStopped(ctx)
}

func (b *diMomentumEngineBatch) outcome(j diMomentumOutcomeEnvelopeJob) (diMomentumOutcomeChildResult, error) {
	f, err := b.frame(j.Frame)
	if err != nil {
		return diMomentumOutcomeChildResult{}, err
	}
	var stop *float64
	if j.StopATR != nil {
		v := diMomentumWireFloat(*j.StopATR)
		stop = &v
	}
	p, err := strategyengine.AdvanceDIMomentumOutcome(strategyengine.OutcomeJob{
		Rows: f.rows, Timing: f.timing, Timeframe: j.Timeframe, CutoffMS: j.CutoffMs, IntervalMS: j.IntervalMs, Direction: j.Direction,
		RuleVersion: j.RuleVersion, HorizonBars: j.HorizonBars, Pullback: diMomentumWireFloat(j.PullbackATR), Stop: stop, StopOmitted: j.StopOmitted,
		AnchorOpenMS: j.AnchorOpenMs, AnchorClose: diMomentumWireFloat(j.AnchorClose), ATR: diMomentumWireFloat(j.ATR),
		Cursor: strategyengine.OutcomeCursor{BarsDone: j.Cursor.BarsDone, Running: diMomentumWireFloat(j.Cursor.Running), StopReached: j.Cursor.StopReached,
			LastOpenMS: j.Cursor.LastOpenMs, LastBarSHA: j.Cursor.LastBarSHA256, EvidenceSHA: j.Cursor.EvidenceSHA},
	})
	if err != nil {
		reason, err := diMomentumHoldReason(err)
		return diMomentumOutcomeChildResult{ID: j.ID, Reason: reason}, err
	}
	c := p.Cursor
	out := diMomentumOutcomeChildResult{ID: j.ID, OK: true, RuleVersion: strategyengine.DIMomentumReachVersion, Advanced: p.Advanced, Hold: p.Hold,
		Cursor: diMomentumOutcomeCursor{BarsDone: c.BarsDone, Running: c.Running, StopReached: c.StopReached, LastOpenMs: c.LastOpenMS,
			LastBarSHA256: c.LastBarSHA, EvidenceSHA: c.EvidenceSHA}}
	if t := p.Terminal; t != nil {
		out.Terminal = &diMomentumOutcomeTerminal{Status: t.Status, MoveATR: t.Move, Bars: t.Bars, Reason: t.Reason, StopResult: t.StopResult, StopReason: t.StopReason}
	}
	return out, nil
}
