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
	if sel, use := selectHLBuiltinRead(uiCandlesScript, false); use && sc.Platform == "hyperliquid" && !req.From.IsZero() {
		return goHyperliquidCandleRange(sel, symbol, timeframe, req.From, req.To)
	}
	stdout, stderr, runErr := runPythonReadOnly(uiCandlesScript, args)
	var resp struct {
		Candles []UICandle `json:"candles"`
		Source  string     `json:"source"`
		Error   string     `json:"error,omitempty"`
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
	sort.Slice(resp.Candles, func(i, j int) bool { return resp.Candles[i].Time < resp.Candles[j].Time })
	return resp.Candles, resp.Source, nil
}
