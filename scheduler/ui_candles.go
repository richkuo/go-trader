package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

type UICandle struct {
	Time   int64   `json:"time"`
	Open   float64 `json:"open"`
	High   float64 `json:"high"`
	Low    float64 `json:"low"`
	Close  float64 `json:"close"`
	Volume float64 `json:"volume,omitempty"`
}

type UICandleRequest struct {
	Strategy StrategyConfig
	From     time.Time
	To       time.Time
	Limit    int

	Diagnostics bool
}

const uiCandlesScript = "shared_scripts/fetch_candles.py"

func FetchUICandles(req UICandleRequest) ([]UICandle, string, error) {
	sc := req.Strategy
	symbol := strategyDisplaySymbol(sc)
	timeframe := strategyDisplayTimeframe(sc)
	if symbol == "" || timeframe == "" {
		return nil, "", fmt.Errorf("strategy %s has no symbol/timeframe", sc.ID)
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 300
	}
	args := []string{
		"--platform", sc.Platform,
		"--type", sc.Type,
		"--symbol", symbol,
		"--timeframe", timeframe,
		"--limit", fmt.Sprintf("%d", limit),
	}
	mode := portfolioScopeFor(sc)
	if sc.Platform == "robinhood" {
		mode = ScopePaper
	}
	args = append(args, "--mode", string(mode))
	if !req.From.IsZero() {
		args = append(args, "--from", req.From.UTC().Format(time.RFC3339))
	}
	if !req.To.IsZero() {
		args = append(args, "--to", req.To.UTC().Format(time.RFC3339))
	}

	if err := venueReadOnlyLaunchRefusal(uiCandlesScript, args); err != nil {
		return nil, "", fmt.Errorf("fetch_candles: %w", err)
	}
	strict := req.Diagnostics && strictDiagnosticsRoute(sc)
	if strict && (sc.Platform == regimePlatformRobinhood || currentBinanceUSReadSelection().Mode == binanceUSReadsGo) {
		window, err := newDiagnosticsWindow(sc.Platform, timeframe, req.From, req.To)
		if err != nil {
			return nil, "", err
		}
		if sc.Platform == regimePlatformRobinhood {
			return goRobinhoodCandleRange(yahooVenue, symbol, timeframe, window)
		}
		return goBinanceUSCandleRange(binanceUSVenue, symbol, timeframe, window)
	}
	if sel, use := selectHLBuiltinRead(uiCandlesScript, false); use && sc.Platform == "hyperliquid" && !req.From.IsZero() {
		return goHyperliquidCandleRange(sel, symbol, timeframe, req.From, req.To)
	}
	if req.Diagnostics && sc.Type == "options" {
		pythonContracts.awaitTool(shutdownReadOnlyCtx, pythonToolOptionCandles, pythonToolCheckWait)
	}
	stdout, stderr, runErr := runPythonReadOnly(uiCandlesScript, args)
	var resp struct {
		Candles []UICandle      `json:"candles"`
		Source  string          `json:"source"`
		Error   string          `json:"error,omitempty"`
		Range   json.RawMessage `json:"range"`
	}
	err := json.Unmarshal(stdout, &resp)
	if runErr != nil {
		return nil, "", fmt.Errorf("fetch_candles: %w (error: %s; stderr: %s)", runErr, hlChannelDetail(resp.Error), strings.TrimSpace(string(stderr)))
	}
	if err != nil {
		return nil, "", fmt.Errorf("parse candles: %w", err)
	}
	if resp.Error != "" {
		return nil, "", errors.New(resp.Error)
	}
	if req.Diagnostics {
		if err := candleRangeEvidence(resp.Range, strict, symbol, req.From, req.To); err != nil {
			return nil, "", fmt.Errorf("fetch_candles: %w", err)
		}
	}
	sort.Slice(resp.Candles, func(i, j int) bool { return resp.Candles[i].Time < resp.Candles[j].Time })
	return resp.Candles, resp.Source, nil
}

func candleRangeEvidence(raw json.RawMessage, required bool, symbol string, from, to time.Time) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); required && (err != nil || fields == nil) {
		return errors.New("the reply holds no readable range evidence")
	}
	for _, name := range []string{"truncated", "stalled"} {
		switch flag := string(fields[name]); {
		case flag == "true":
			return fmt.Errorf("the candle range is %s", name)
		case required && flag != "false":
			return fmt.Errorf("the range evidence has no usable %s flag", name)
		}
	}
	if !required {
		return nil
	}
	for _, want := range []struct {
		name  string
		value any
	}{{"supported", true}, {"timestamp", "open"}, {"instrument", symbol}, {"from_ms", from.Unix() * 1000}, {"to_ms", to.Unix() * 1000}} {
		if text, err := json.Marshal(want.value); err != nil || string(fields[want.name]) != string(text) {
			return fmt.Errorf("the range evidence has %s %.64s, want %s", want.name, fields[want.name], text)
		}
	}
	var invalid *int
	if err := json.Unmarshal(fields["invalid_rows"], &invalid); err != nil || invalid == nil || *invalid < 0 {
		return errors.New("the range evidence has no usable number of invalid rows")
	}
	if *invalid > 0 {
		return candleCoverage("the source sent %d invalid candles", *invalid)
	}
	return nil
}
