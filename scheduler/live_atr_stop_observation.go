package main

import (
	"encoding/json"
	"fmt"
	"math"
	"sync"
)

const (
	stopATRFlag            = "--stop-atr-json"
	stopATRProbeJSONSample = `{"v":1,"timeframe":"1h","period":14,"method":"simple"}`
	stopATRMaxPriceShare   = 0.5
)

type stopATRRequest struct {
	V         int    `json:"v"`
	Timeframe string `json:"timeframe"`
	Period    int    `json:"period"`
	Method    string `json:"method"`
}

type StopATREcho struct {
	V           int     `json:"v"`
	Timeframe   string  `json:"timeframe"`
	Period      int     `json:"period"`
	Method      string  `json:"method"`
	Held        bool    `json:"held"`
	HoldReason  string  `json:"hold_reason,omitempty"`
	CutoffMs    int64   `json:"cutoff_ms"`
	BarOpenMs   int64   `json:"bar_open_ms"`
	BarCloseMs  int64   `json:"bar_close_ms"`
	IntervalMs  int64   `json:"interval_ms"`
	ATR         float64 `json:"atr"`
	Rows        int     `json:"rows"`
	InputSHA256 string  `json:"input_sha256"`
}

type stopATRStatus int

const (
	stopATRHold stopATRStatus = iota
	stopATRRepeat
	stopATRAccepted
)

func liveATRStopRequestFor(sc StrategyConfig, pos *Position) *stopATRRequest {
	if pos == nil || pos.Quantity <= 0 || !liveATRStopActive(sc) {
		return nil
	}
	st := pos.LiveATRStop
	if st == nil || st.FrozenReason != "" || st.Conflict != "" {
		return nil
	}
	method := normalizeATRMethod(st.ATRMethod)
	if method == "" || st.Timeframe == "" {
		return nil
	}
	return &stopATRRequest{V: liveATRStopRequestVersion, Timeframe: st.Timeframe, Period: liveATRStopATRPeriod, Method: method}
}

func stopATRRequestJSON(req *stopATRRequest) (json.RawMessage, error) {
	if req == nil {
		return nil, nil
	}
	blob, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(blob), nil
}

func appendStopATRArg(args []string, ctx PositionCtx) ([]string, error) {
	blob, err := stopATRRequestJSON(ctx.StopATR)
	if err != nil || blob == nil {
		return args, err
	}
	return append(args, stopATRFlag+"="+string(blob)), nil
}

func validateStopATREcho(sent *stopATRRequest, echo *StopATREcho, refPrice float64, lastBarCloseMs int64) (stopATRStatus, string) {
	if sent == nil {
		return stopATRHold, "no_request"
	}
	if echo == nil {
		return stopATRHold, "echo_missing: the check returned no stop_atr observation"
	}
	if echo.V != sent.V || echo.Timeframe != sent.Timeframe || echo.Period != sent.Period || echo.Method != sent.Method {
		return stopATRHold, fmt.Sprintf("echo_mismatch: sent v=%d timeframe=%s period=%d method=%s, got v=%d timeframe=%s period=%d method=%s",
			sent.V, sent.Timeframe, sent.Period, sent.Method, echo.V, echo.Timeframe, echo.Period, echo.Method)
	}
	if echo.Held {
		return stopATRHold, "observation_held: " + echo.HoldReason
	}
	interval, ok := hlCandleIntervalMs(sent.Timeframe)
	if !ok || echo.IntervalMs != interval {
		return stopATRHold, fmt.Sprintf("interval_mismatch: the bar interval %dms is not the %s interval", echo.IntervalMs, sent.Timeframe)
	}
	if echo.CutoffMs <= 0 || echo.BarCloseMs <= 0 || echo.BarCloseMs > echo.CutoffMs {
		return stopATRHold, fmt.Sprintf("forming_bar: bar close %d is not at or before the cutoff %d", echo.BarCloseMs, echo.CutoffMs)
	}
	if echo.BarOpenMs+interval != echo.BarCloseMs {
		return stopATRHold, fmt.Sprintf("bar_shape: bar open %d and close %d are not one %s interval apart", echo.BarOpenMs, echo.BarCloseMs, sent.Timeframe)
	}
	if lastBarCloseMs > 0 && echo.BarCloseMs == lastBarCloseMs {
		return stopATRRepeat, ""
	}
	if echo.BarCloseMs < lastBarCloseMs {
		return stopATRHold, fmt.Sprintf("stale_bar: bar close %s is before the processed bar %s", formatClosedBarMs(echo.BarCloseMs), formatClosedBarMs(lastBarCloseMs))
	}
	if expected := (echo.CutoffMs / interval) * interval; echo.BarCloseMs != expected {
		return stopATRHold, fmt.Sprintf("stale_bar: bar close %s is not the latest expected closed bar %s", formatClosedBarMs(echo.BarCloseMs), formatClosedBarMs(expected))
	}
	if math.IsNaN(echo.ATR) || math.IsInf(echo.ATR, 0) || echo.ATR <= 0 {
		return stopATRHold, fmt.Sprintf("atr_invalid: %g is not a finite positive ATR", echo.ATR)
	}
	if !finitePositive(refPrice) {
		return stopATRHold, "no_reference_price: the check has no verified price"
	}
	if echo.ATR > refPrice*stopATRMaxPriceShare {
		return stopATRHold, fmt.Sprintf("atr_out_of_range: ATR %g is above half the verified price %g", echo.ATR, refPrice)
	}
	return stopATRAccepted, ""
}

var liveATRStopObservationAlerts sync.Map

func liveATRStopAlertKey(strategyID, positionID string) string {
	return strategyID + "|" + positionID
}

func noteLiveATRStopObservationHold(sc StrategyConfig, symbol, positionID, reason string, notifier *MultiNotifier, logger *StrategyLogger) {
	key := liveATRStopAlertKey(sc.ID, positionID)
	if _, loaded := liveATRStopObservationAlerts.LoadOrStore(key, reason); loaded {
		if logger != nil {
			logger.Debug("live_atr_stop observation still held for %s: %s", symbol, reason)
		}
		return
	}
	msg := fmt.Sprintf("**HL LIVE ATR STOP HELD** [%s] %s: the closed-bar ATR observation is not usable (%s). The ATR update for this stop holds; the stop, exits and protective re-arms continue on their own inputs. One alert per continuous failure (#2216).", sc.ID, symbol, reason)
	if logger != nil {
		logger.Warn("%s", msg)
	}
	sendLiveATRStopAlert(sc, notifier, msg)
}

func sendLiveATRStopAlert(sc StrategyConfig, notifier *MultiNotifier, msg string) {
	if notifier == nil || !notifier.HasBackends() {
		return
	}
	part := partitionFor(sc)
	notifier.SendToPartitionChannels(part, msg)
	notifier.SendOwnerDM(partitionPrefixedDM(part, msg))
}

func clearLiveATRStopObservationHold(strategyID, positionID string) {
	liveATRStopObservationAlerts.Delete(liveATRStopAlertKey(strategyID, positionID))
}
