package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"
)

var okxMainnetURL = "https://www.okx.com"

type okxTicker struct {
	Last  string
	Stamp string
}

func (t okxTicker) price() float64 {
	p, err := strconv.ParseFloat(t.Last, 64)
	if err != nil || !finitePositive(p) {
		return 0
	}
	return p
}

func (t okxTicker) mark(instID string, now time.Time) mark {
	m := mark{Price: t.price(), Source: "okx ticker " + instID, ReceivedAt: now}
	if ms, err := strconv.ParseInt(t.Stamp, 10, 64); err == nil && ms > 0 {
		m.AsOf = time.UnixMilli(ms).UTC()
	}
	switch {
	case t == (okxTicker{}):
		m.Reason = "the venue lists no ticker"
	case m.Price == 0:
		m.Reason = "the last price is not a finite positive number"
	default:
		m.Reason = markTimeProblem(m.AsOf, now)
	}
	return m
}

func fetchOKXTickers(ctx context.Context, instType string) (map[string]okxTicker, error) {
	url := okxMainnetURL + "/api/v5/market/tickers?instType=" + instType
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("http request: %w", err)
	}
	resp, err := egressHTTPClient(10 * time.Second).Do(req)
	if err != nil {
		return nil, fmt.Errorf("http request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("http %d from %s", resp.StatusCode, url)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read tickers response: %w", err)
	}

	var env struct {
		Code string `json:"code"`
		Msg  string `json:"msg"`
		Data []struct {
			InstID string `json:"instId"`
			Last   string `json:"last"`
			TS     string `json:"ts"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, fmt.Errorf("parse tickers response: %w", err)
	}
	if env.Code != "0" {
		return nil, fmt.Errorf("okx api error code=%s msg=%s", env.Code, env.Msg)
	}

	tickers := make(map[string]okxTicker, len(env.Data))
	for _, t := range env.Data {
		tickers[t.InstID] = okxTicker{Last: t.Last, Stamp: t.TS}
	}
	return tickers, nil
}

func fetchOKXTickerMids(instType string) (map[string]float64, error) {
	tickers, err := fetchOKXTickers(context.Background(), instType)
	if err != nil {
		return nil, err
	}
	lasts := make(map[string]float64, len(tickers))
	for instID, t := range tickers {
		if p := t.price(); p > 0 {
			lasts[instID] = p
		}
	}
	return lasts, nil
}

func fetchOKXPerpsMids(coins []string) (map[string]float64, error) {
	if len(coins) == 0 {
		return map[string]float64{}, nil
	}
	lasts, err := fetchOKXTickerMids("SWAP")
	if err != nil {
		return nil, err
	}
	marks := make(map[string]float64, len(coins))
	for _, c := range coins {
		if p, ok := lasts[c+"-USDT-SWAP"]; ok {
			marks[c] = p
		}
	}
	return marks, nil
}

var okxSpotQuoteOrder = []string{"USDT", "USD", "USDC"}

func fetchOKXSpotMids(coins []string) (map[string]float64, map[string]string, error) {
	if len(coins) == 0 {
		return map[string]float64{}, map[string]string{}, nil
	}
	lasts, err := fetchOKXTickerMids("SPOT")
	if err != nil {
		return nil, nil, err
	}
	marks := make(map[string]float64, len(coins))
	instIDs := make(map[string]string, len(coins))
	for _, c := range coins {
		for _, quote := range okxSpotQuoteOrder {
			inst := c + "-" + quote
			if p, ok := lasts[inst]; ok {
				marks[c] = p
				instIDs[c] = inst
				break
			}
		}
	}
	return marks, instIDs, nil
}
