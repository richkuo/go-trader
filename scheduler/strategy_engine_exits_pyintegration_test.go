//go:build pyintegration

package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"trading-scheduler/strategyengine"
)

type pyClosePosition struct {
	Side     string  `json:"side"`
	AvgCost  float64 `json:"avg_cost"`
	Quantity float64 `json:"current_quantity"`
	Initial  float64 `json:"initial_quantity"`
	EntryATR float64 `json:"entry_atr"`
	Anchor   float64 `json:"risk_anchor_price"`
	Regime   string  `json:"regime"`
	BarsHeld *int    `json:"bars_held"`
	TPModel  string  `json:"tp_model"`
}

func (p pyClosePosition) eval() closeEvalPosition {
	return closeEvalPosition{Side: p.Side, AvgCost: p.AvgCost, Quantity: p.Quantity, InitialQuantity: p.Initial, EntryATR: p.EntryATR,
		RiskAnchorPrice: p.Anchor, Regime: p.Regime, BarsHeld: p.BarsHeld, RestingLimit: p.TPModel == "resting_limit"}
}

type pyCloseMarket struct {
	MarkPrice float64  `json:"mark_price"`
	ATR       float64  `json:"atr"`
	Regime    string   `json:"regime"`
	AVWAP     float64  `json:"avwap"`
	ZScore    *float64 `json:"zscore"`
	Rule      *struct {
		SzDecimals *int     `json:"sz_decimals"`
		Prior      *float64 `json:"prior_reach_px"`
		Bars       []struct {
			OpenMs    int64   `json:"open_ms"`
			Favorable float64 `json:"favorable_px"`
			Adverse   float64 `json:"adverse_px"`
		} `json:"bars"`
		Stop       float64 `json:"stop_trigger_px"`
		HoldReason string  `json:"hold_reason"`
		Coverage   string  `json:"coverage"`
	} `json:"resting_tp_rule"`
}

func (m pyCloseMarket) eval() closeEvalMarket {
	out := closeEvalMarket{MarkPrice: m.MarkPrice, ATR: m.ATR, Regime: m.Regime, AVWAP: m.AVWAP, ZScore: m.ZScore}
	if r := m.Rule; r != nil {
		out.RestingRule = &restingRuleInput{SzDecimals: r.SzDecimals, PriorReachPx: r.Prior, StopTriggerPx: r.Stop, HoldReason: r.HoldReason, Coverage: r.Coverage}
		for _, b := range r.Bars {
			out.RestingRule.Bars = append(out.RestingRule.Bars, restingBar{OpenMs: b.OpenMs, Favorable: b.Favorable, Adverse: b.Adverse})
		}
	}
	return out
}

// exitJSONMismatch compares a close fraction exactly, because a fraction just below 1 is a partial close.
func exitJSONMismatch(path string, got, want any) string {
	gm, gok := got.(map[string]any)
	wm, wok := want.(map[string]any)
	gl, glok := got.([]any)
	wl, wlok := want.([]any)
	switch {
	case gok && wok:
		for k := range gm {
			if _, ok := wm[k]; !ok {
				return path + "." + k + " is only in Go"
			}
		}
		for k, v := range wm {
			if _, ok := gm[k]; !ok {
				return path + "." + k + " is only in Python"
			}
			if diff := exitJSONMismatch(path+"."+k, gm[k], v); diff != "" {
				return diff
			}
		}
		return ""
	case glok && wlok && len(gl) == len(wl):
		for i := range gl {
			if diff := exitJSONMismatch(fmt.Sprintf("%s[%d]", path, i), gl[i], wl[i]); diff != "" {
				return diff
			}
		}
		return ""
	}
	g, gnum := got.(float64)
	w, wnum := want.(float64)
	if gnum && wnum && !strings.HasSuffix(path, ".close_fraction") && math.Abs(g-w) <= 1e-12*math.Max(math.Abs(g), math.Abs(w)) {
		return ""
	}
	if reflect.DeepEqual(got, want) {
		return ""
	}
	return fmt.Sprintf("%s: Go %v, Python %v", path, got, want)
}

func TestStrategyEngineExitsMatchPython(t *testing.T) {
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	// Go caches a test result and cannot see the Python files. Each CI lane has its own TMPDIR, so this read keeps a cached pass out of CI.
	_ = os.TempDir()
	cmd := exec.Command(filepath.Join(root, ".venv", "bin", "python3"), filepath.Join(root, "scripts", "strategy_engine_cases.py"), "exits")
	cmd.Dir = root
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("strategy_engine_cases.py exits: %v\n%s", err, stderr.String())
	}
	frames := map[string]*strategyengine.Frame{}
	closed, held, composed := map[string]int{}, map[string]int{}, map[string]int{}
	lines := bufio.NewScanner(&stdout)
	lines.Buffer(nil, 64<<20)
	for lines.Scan() {
		var c struct {
			Frame, Case, Name, Strategy, Open, Owner, Side string
			Candles                                        [][]float64
			Position                                       pyClosePosition
			Market                                         pyCloseMarket
			Params                                         map[string]interface{}
			Closes                                         []StrategyRef
			Held, Protection, Invert                       bool
			CaseFrame                                      string `json:"case_frame"`
			ProtectionFrame                                string `json:"protection_frame"`
			Error                                          string
			Want                                           any
		}
		if err := json.Unmarshal(lines.Bytes(), &c); err != nil {
			t.Fatal(err)
		}
		if c.Frame != "" {
			if frames[c.Frame], err = strategyengine.NewFrame(c.Candles, nil, strategyengine.Timing{}); err != nil {
				t.Fatal(err)
			}
			continue
		}
		var got any
		var caseErr error
		if c.Case == "close" {
			out, ok := evaluateClose(c.Name, c.Position.eval(), c.Market.eval(), c.Params)
			if !ok {
				t.Fatalf("%s is not a close evaluator", c.Name)
			}
			got = out
			if out.CloseFraction > 0 {
				closed[c.Name]++
			} else {
				held[c.Name]++
			}
		} else {
			e, evalErr := evaluateEntryExit(entryExitRequest{Strategy: c.Strategy, OpenStrategy: c.Open, Closes: c.Closes, CloseOwner: c.Owner,
				PositionSide: c.Side, Position: c.Position.eval(), Market: c.Market.eval(), OpenParams: c.Params, DecisionHeld: c.Held,
				Protection: c.Protection, Invert: c.Invert,
				CheckParams: func(name string, params map[string]interface{}) error {
					_, err := strategyengine.ResolveParams(name, "futures", params)
					return err
				},
				Evaluate: func(name string, params map[string]interface{}, protection bool) (*strategyengine.Result, error) {
					frame := frames[c.CaseFrame]
					if protection {
						frame = frames[c.ProtectionFrame]
					}
					result, _, err := strategyengine.Evaluate(name, "futures", params, frame)
					return result, err
				}})
			caseErr = evalErr
			if evalErr == nil {
				fields, signal, decideErr := e.decide(e.OpenSignal)
				caseErr = decideErr
				composed[fmt.Sprintf("signal=%d close=%t", signal, fields.CloseFraction > 0)]++
				got = map[string]any{"decision": fields, "signal": signal, "missing_line": e.MissingLine}
			}
		}
		if (caseErr != nil) != (c.Error != "") {
			t.Errorf("%.600s: Go error %v, Python error %q", lines.Bytes(), caseErr, c.Error)
			continue
		} else if caseErr != nil {
			composed["refused"]++
			continue
		}
		raw, err := json.Marshal(got)
		if err != nil {
			t.Fatal(err)
		}
		var decoded any
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatal(err)
		}
		if diff := exitJSONMismatch("result", decoded, c.Want); diff != "" {
			t.Errorf("%.900s: %s", lines.Bytes(), diff)
		}
	}
	if err := lines.Err(); err != nil {
		t.Fatal(err)
	}
	t.Logf("closed=%v held=%v composed=%v", closed, held, composed)
	for name := range closeEvaluators {
		if closed[name] == 0 || held[name] == 0 {
			t.Errorf("%s: closed=%d held=%d, so its parity is not proven", name, closed[name], held[name])
		}
	}
}
