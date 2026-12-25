package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"

	"trading-scheduler/strategyengine"
)

const strategyEvalProtocol = 1

// strategyEvalCall is one JSON line of `strategy-eval --serve`. Exactly one of Frame, Drop and Strategy is set.
//
// A frame call is followed by Rows*(6+len(Columns)) little-endian float64 values: time_ms, open, high, low, close, volume and then the extra
// columns, one column after the other. An evaluation answers with one JSON line, and then with the signal and the number columns in the same way.
type strategyEvalCall struct {
	Frame   int64                 `json:"frame,omitempty"`
	Rows    int                   `json:"rows,omitempty"`
	Columns []string              `json:"columns,omitempty"`
	Timing  strategyengine.Timing `json:"timing"`

	Drop int64 `json:"drop,omitempty"`

	Strategy string                `json:"strategy,omitempty"`
	Platform string                `json:"platform,omitempty"`
	On       int64                 `json:"on,omitempty"`
	Params   strategyengine.Params `json:"params,omitempty"`
}

type strategyEvalAnswer struct {
	Rows    int                 `json:"rows"`
	Numbers []string            `json:"numbers,omitempty"`
	Text    map[string][]string `json:"text,omitempty"`
	Error   string              `json:"error,omitempty"`
}

type strategyEvalHello struct {
	Protocol      int      `json:"protocol"`
	Engine        string   `json:"engine"`
	Version       string   `json:"version"`
	SourceCommit  string   `json:"source_commit"`
	CatalogSHA256 string   `json:"catalog_sha256"`
	Strategies    []string `json:"strategies"`
	ExtraColumns  []string `json:"extra_columns"`
}

func readFloatColumns(r io.Reader, rows, count int) ([][]float64, error) {
	if rows < 0 || count < 0 || rows > strategyEvalMaxInput/8/max(count, 1) {
		return nil, fmt.Errorf("frame of %d rows and %d columns is larger than %d bytes", rows, count, strategyEvalMaxInput)
	}
	raw := make([]byte, 8*rows*count)
	if _, err := io.ReadFull(r, raw); err != nil {
		return nil, err
	}
	out := make([][]float64, count)
	for c := range out {
		out[c] = make([]float64, rows)
		for i := range out[c] {
			out[c][i] = math.Float64frombits(binary.LittleEndian.Uint64(raw[8*(c*rows+i):]))
		}
	}
	return out, nil
}

func strategyEvalFrame(call strategyEvalCall, columns [][]float64) (*strategyengine.Frame, error) {
	candles := make([][]float64, call.Rows)
	cells := make([]float64, 6*call.Rows)
	for i := range candles {
		candles[i] = cells[6*i : 6*i+6]
		for c := range candles[i] {
			candles[i][c] = columns[c][i]
		}
	}
	extra := map[string][]float64{}
	for i, name := range call.Columns {
		extra[name] = columns[6+i]
	}
	return strategyengine.NewFrame(candles, extra, call.Timing)
}

// serveStrategyEval answers calls until the input ends. A refused evaluation is an answer; a broken stream ends the process.
func serveStrategyEval(in io.Reader, out io.Writer) error {
	reader, writer := bufio.NewReaderSize(in, 1<<20), bufio.NewWriterSize(out, 1<<20)
	encoder := json.NewEncoder(writer)
	sum := sha256.Sum256(strategyengine.CatalogJSON())
	hello := strategyEvalHello{Protocol: strategyEvalProtocol, Engine: "go", Version: Version, SourceCommit: SourceCommit, CatalogSHA256: hex.EncodeToString(sum[:]),
		Strategies: strategyengine.Ported(), ExtraColumns: strategyengine.ExtraColumns()}
	if err := errors.Join(encoder.Encode(hello), writer.Flush()); err != nil {
		return err
	}
	frames := map[int64]*strategyengine.Frame{}
	for {
		line, err := reader.ReadBytes('\n')
		if errors.Is(err, io.EOF) && len(bytes.TrimSpace(line)) == 0 {
			return nil
		}
		if err != nil {
			return err
		}
		var call strategyEvalCall
		dec := json.NewDecoder(bytes.NewReader(line))
		dec.DisallowUnknownFields()
		dec.UseNumber()
		if err := dec.Decode(&call); err != nil {
			return fmt.Errorf("call: %w", err)
		}
		answer := strategyEvalAnswer{}
		var numbers [][]float64
		switch {
		case call.Frame != 0:
			columns, err := readFloatColumns(reader, call.Rows, 6+len(call.Columns))
			if err != nil {
				return fmt.Errorf("frame %d: %w", call.Frame, err)
			}
			frame, err := strategyEvalFrame(call, columns)
			if err != nil {
				answer.Error = err.Error()
			} else {
				frames[call.Frame], answer.Rows = frame, frame.Len()
			}
		case call.Drop != 0:
			delete(frames, call.Drop)
		case call.Strategy != "":
			frame := frames[call.On]
			if frame == nil {
				return fmt.Errorf("frame %d is not loaded", call.On)
			}
			answer, numbers = evaluateServed(call, frame)
		default:
			return errors.New("a call needs frame, drop or strategy")
		}
		if err := encoder.Encode(answer); err != nil {
			return err
		}
		cell := make([]byte, 0, 8*answer.Rows)
		for _, column := range numbers {
			cell = cell[:0]
			for _, v := range column {
				cell = binary.LittleEndian.AppendUint64(cell, math.Float64bits(v))
			}
			if _, err := writer.Write(cell); err != nil {
				return err
			}
		}
		if err := writer.Flush(); err != nil {
			return err
		}
	}
}

func evaluateServed(call strategyEvalCall, frame *strategyengine.Frame) (strategyEvalAnswer, [][]float64) {
	err := floatParams(call.Params)
	var result *strategyengine.Result
	if err == nil {
		result, _, err = strategyengine.Evaluate(call.Strategy, call.Platform, call.Params, frame)
	}
	if err != nil {
		return strategyEvalAnswer{Error: err.Error()}, nil
	}
	answer := strategyEvalAnswer{Rows: frame.Len(), Numbers: []string{"signal"}, Text: map[string][]string{}}
	numbers := [][]float64{result.Signal}
	for _, c := range result.Columns {
		if c.Text != nil {
			answer.Text[c.Name] = c.Text
			continue
		}
		answer.Numbers, numbers = append(answer.Numbers, c.Name), append(numbers, c.Values)
	}
	return answer, numbers
}
