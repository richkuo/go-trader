package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"trading-scheduler/strategyengine"
)

const strategyEvalMaxInput = 256 << 20

type strategyEvalRequest struct {
	Strategy string                           `json:"strategy"`
	Platform string                           `json:"platform"`
	Params   strategyengine.Params            `json:"params"`
	Candles  [][]strategyengine.Cell          `json:"candles"`
	Columns  map[string][]strategyengine.Cell `json:"columns"`
	Timing   strategyengine.Timing            `json:"timing"`
}

type strategyEvalResponse struct {
	Strategy string                 `json:"strategy,omitempty"`
	Platform string                 `json:"platform,omitempty"`
	Engine   string                 `json:"engine"`
	Params   strategyengine.Params  `json:"params,omitempty"`
	Columns  *strategyengine.Result `json:"columns,omitempty"`
	Error    string                 `json:"error,omitempty"`
}

func evaluateStrategyRequest(raw []byte) (strategyEvalResponse, error) {
	out := strategyEvalResponse{Engine: "go"}
	var req strategyEvalRequest
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	dec.UseNumber()
	if err := dec.Decode(&req); err != nil {
		return out, fmt.Errorf("request: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return out, errors.New("request: more than one JSON value")
	}
	out.Strategy, out.Platform = req.Strategy, req.Platform
	if err := floatParams(req.Params); err != nil {
		return out, err
	}
	extra := make(map[string][]float64, len(req.Columns))
	for name, column := range req.Columns {
		extra[name] = strategyengine.CellValues(column)
	}
	frame, err := strategyengine.NewFrame(strategyengine.CellRows(req.Candles), extra, req.Timing)
	if err != nil {
		return out, err
	}
	out.Columns, out.Params, err = strategyengine.Evaluate(req.Strategy, req.Platform, req.Params, frame)
	return out, err
}

// floatParams makes each number a float64. A sealed market section keeps its JSON numbers, because a strategy refuses a float where it needs
// an integer.
func floatParams(params strategyengine.Params) error {
	for name, v := range params {
		if number, ok := v.(json.Number); ok {
			f, err := number.Float64()
			if err != nil {
				return fmt.Errorf("params.%s: %w", name, err)
			}
			params[name] = f
		}
	}
	return nil
}

func runStrategyEval(args []string) int {
	if len(args) == 1 && args[0] == "--list" {
		json.NewEncoder(os.Stdout).Encode(map[string]any{"engine": "go", "strategies": strategyengine.Ported()})
		return 0
	}
	if len(args) == 1 && args[0] == "--serve" {
		if err := serveStrategyEval(os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "strategy-eval --serve:", err)
			return 1
		}
		return 0
	}
	if len(args) == 2 && args[0] == "--engines" {
		cfg, err := loadTuningValidateConfig(args[1])
		if err != nil {
			fmt.Fprintf(os.Stderr, "strategy-eval --engines: %v\n", err)
			return 1
		}
		engines := make(map[string]string, len(cfg.Strategies))
		for _, sc := range cfg.Strategies {
			engines[sc.ID] = strategyEngineByConfig(sc, cfg).Engine
		}
		json.NewEncoder(os.Stdout).Encode(engines)
		return 0
	}
	if len(args) != 0 {
		fmt.Fprintln(os.Stderr, "usage: go-trader strategy-eval [--list | --serve | --engines CONFIG] (without an option it reads one JSON request on stdin: strategy, platform, params, candles, columns, timing)")
		return 2
	}
	raw, err := io.ReadAll(io.LimitReader(os.Stdin, strategyEvalMaxInput+1))
	if err == nil && len(raw) > strategyEvalMaxInput {
		err = fmt.Errorf("request: larger than %d bytes", strategyEvalMaxInput)
	}
	var out strategyEvalResponse
	if err == nil {
		out, err = evaluateStrategyRequest(raw)
	} else {
		out.Engine = "go"
	}
	code := 0
	if err != nil {
		out.Columns, out.Params, out.Error, code = nil, nil, err.Error(), 1
	}
	if err := json.NewEncoder(os.Stdout).Encode(out); err != nil {
		fmt.Fprintf(os.Stderr, "strategy-eval: %v\n", err)
		return 1
	}
	return code
}
