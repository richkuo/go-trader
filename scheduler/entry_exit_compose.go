package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	"trading-scheduler/strategyengine"
)

// openEvaluator returns the result columns of one open strategy.
type openEvaluator func(name string, params map[string]interface{}, protection bool) (*strategyengine.Result, error)

type entryExitRequest struct {
	Strategy     string
	OpenStrategy string
	Closes       []StrategyRef
	CloseOwner   string
	PositionSide string
	Position     closeEvalPosition
	Market       closeEvalMarket
	OpenParams   map[string]interface{}
	// DecisionHeld means that no closed bar can decide an entry. Protection says that a separate protection frame exists.
	DecisionHeld bool
	Protection   bool
	Invert       bool
	Evaluate     openEvaluator
	// CheckParams refuses parameters that the open strategy cannot run with, for a held decision that does not run it.
	CheckParams func(name string, params map[string]interface{}) error
}

type entryExitEvaluation struct {
	request     entryExitRequest
	openName    string
	closeNames  []string
	closes      []namedCloseResult
	Open        *strategyengine.Result
	OpenSignal  int
	MissingLine bool
}

type namedCloseResult struct {
	name string
	closeEvalResult
}

func lastSignal(r *strategyengine.Result) int {
	if r == nil || len(r.Signal) == 0 {
		return 0
	}
	switch v := math.Trunc(r.Signal[len(r.Signal)-1]); {
	case v > 0:
		return 1
	case v < 0:
		return -1
	}
	return 0
}

func lastColumnValue(r *strategyengine.Result, name string) float64 {
	if r != nil {
		for _, c := range r.Columns {
			if c.Name == name && len(c.Values) > 0 {
				return c.Values[len(c.Values)-1]
			}
		}
	}
	return math.NaN()
}

// evaluateEntryExit mirrors evaluate_open_close: the open strategy, then each configured close, and the open strategy as its own close when none is configured.
func evaluateEntryExit(r entryExitRequest) (*entryExitEvaluation, error) {
	if r.DecisionHeld && !r.Protection {
		return nil, errors.New("evaluate_open_close needs a decision frame or a protection frame")
	}
	if r.Evaluate == nil || r.CheckParams == nil {
		return nil, errors.New("the entry-exit composer needs an evaluator and a parameter check")
	}
	e := &entryExitEvaluation{request: r, openName: strings.TrimSpace(r.OpenStrategy), closeNames: []string{}}
	if e.openName == "" {
		e.openName = strings.TrimSpace(r.Strategy)
	}
	params := map[string]map[string]interface{}{}
	switch r.CloseOwner {
	case hlCloseOwnerOnChainTP:
	case "":
		for _, ref := range r.Closes {
			if name := strings.TrimSpace(ref.Name); name != "" {
				e.closeNames = append(e.closeNames, name)
				if len(ref.Params) > 0 {
					params[name] = ref.Params
				}
			}
		}
		if len(e.closeNames) == 0 {
			e.closeNames = []string{e.openName}
		}
	default:
		return nil, fmt.Errorf("close_owner must be one of ['%s'], got '%s'", hlCloseOwnerOnChainTP, r.CloseOwner)
	}
	var err error
	if r.DecisionHeld {
		if err = r.CheckParams(e.openName, r.OpenParams); err != nil && len(e.closeNames) > 0 {
			return nil, err
		}
	} else {
		if e.Open, err = r.Evaluate(e.openName, r.OpenParams, false); err != nil {
			return nil, err
		}
		e.OpenSignal = lastSignal(e.Open)
	}
	market := r.Market
	for _, name := range e.closeNames {
		if canonicalCloseEvalName(name) != closeEvalAVWAPStop {
			continue
		}
		source := e.Open
		if r.Protection {
			if source, err = r.Evaluate(e.openName, r.OpenParams, true); err != nil {
				return nil, err
			}
		}
		if line := lastColumnValue(source, "avwap"); line > 0 {
			market.AVWAP = line
		} else {
			e.MissingLine = true
		}
		break
	}
	for _, name := range e.closeNames {
		resolved := canonicalCloseEvalName(name)
		given, ok := params[name]
		if !ok {
			if given, ok = params[resolved]; !ok && (name == e.openName || resolved == e.openName) {
				given = r.OpenParams
			}
		}
		if out, registered := evaluateClose(name, r.Position, market, given); registered {
			e.closes = append(e.closes, namedCloseResult{resolved, out})
			continue
		}
		out := closeEvalResult{}
		if !r.DecisionHeld {
			result := e.Open
			if resolved != e.openName || ok {
				if result, err = r.Evaluate(resolved, given, false); err != nil {
					return nil, err
				}
			}
			signal := lastSignal(result)
			if r.Invert && resolved == e.openName {
				signal = -signal
			}
			out.CloseFraction = signalCloseFraction(signal, r.PositionSide)
		}
		e.closes = append(e.closes, namedCloseResult{resolved, out})
	}
	return e, nil
}

func signalCloseFraction(signal int, side string) float64 {
	side = strings.ToLower(strings.TrimSpace(side))
	if (side == "long" && signal < 0) || (side == "short" && signal > 0) {
		return 1
	}
	return 0
}

func (e *entryExitEvaluation) best() *namedCloseResult {
	var best *namedCloseResult
	for i := range e.closes {
		if c := &e.closes[i]; c.CloseFraction > 0 && (best == nil || c.CloseFraction > best.CloseFraction) {
			best = c
		}
	}
	return best
}

// restingFill is the evidence of the winning close, or else the first evidence of any close.
func (e *entryExitEvaluation) restingFill() *restingEvidence {
	if best := e.best(); best != nil && best.RestingFill != nil {
		return best.RestingFill
	}
	for _, c := range e.closes {
		if c.RestingFill != nil {
			return c.RestingFill
		}
	}
	return nil
}

// decide mirrors finalize_decision for the entry signal that is left after the open-side and higher-timeframe rules.
func (e *entryExitEvaluation) decide(signal int) (StrategyDecisionFields, int, error) {
	side := strings.ToLower(strings.TrimSpace(e.request.PositionSide))
	if side != "" && side != "long" && side != "short" {
		return StrategyDecisionFields{}, 0, fmt.Errorf("position_side must be one of ['', 'long', 'short'], got '%s'", side)
	}
	if e.request.Invert {
		signal = -signal
	}
	out := StrategyDecisionFields{OpenStrategy: e.openName, CloseStrategies: e.closeNames, OpenAction: "none",
		CloseOwner: e.request.CloseOwner, OpenSignalInverted: e.request.Invert}
	switch {
	case signal > 0:
		out.OpenAction = "long"
	case signal < 0:
		out.OpenAction = "short"
	}
	if best := e.best(); best != nil {
		out.CloseFraction, out.CloseStrategy, out.CloseTierFillPrice = best.CloseFraction, best.name, best.TierFillPrice
	}
	fill := e.restingFill()
	if fill != nil {
		raw, err := json.Marshal(fill)
		if err != nil {
			return StrategyDecisionFields{}, 0, err
		}
		out.CloseRestingFill = raw
	}
	return out, composeOpenCloseSignal(out.OpenAction, out.CloseFraction, side), nil
}
