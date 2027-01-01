package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"regexp"
	"strconv"
	"strings"
	"time"

	"trading-scheduler/strategyengine"
)

const hlReadMaxBytes = 16 << 20

const (
	hlFillsMinPage     = 500
	hlFillsRecentLimit = 10000
)

var (
	hlExactIntPattern = regexp.MustCompile(`^(0|[1-9][0-9]{0,18})$`)
	hlCloidPattern    = regexp.MustCompile(`^0x[0-9a-fA-F]{32}$`)
)

func (op hlReadOp) post(reqType string, payload map[string]any, rowBound int, decode func(any) (int, error)) error {
	return op.postRaw(reqType, payload, rowBound, func(data []byte) (int, error) {
		reply, err := decodeHLReply(data)
		if err != nil {
			return 0, fmt.Errorf("%s reply: %w", reqType, err)
		}
		return decode(reply)
	})
}

func (op hlReadOp) postRaw(reqType string, payload map[string]any, rowBound int, decode func([]byte) (int, error)) error {
	if err := op.ctx.Err(); err != nil {
		return op.failure(err)
	}
	if err := op.hostPause(); err != nil {
		return err
	}
	payload["type"] = reqType
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal %s request: %w", reqType, err)
	}
	return op.failure(hlInfoPost(op.ctx, hlInfoCall{
		BaseURL: op.Endpoint, Type: reqType, Body: body, Timeout: hlReadRequestTimeout, MaxBytes: hlReadMaxBytes, RowBound: rowBound, Decode: decode,
	}))
}

func (op hlReadOp) hostPause() error {
	host := feedHostOf(op.Endpoint)
	if until := op.pauses.pausedUntil(host); time.Now().Before(until) {
		return &feedHostPausedError{Host: host, Until: until}
	}
	return nil
}

func decodeHLReply(data []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var out any
	if err := dec.Decode(&out); err != nil {
		return nil, fmt.Errorf("not valid JSON: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("not valid JSON: data after the first value")
	}
	return out, nil
}

func hlExactInt(v any) (int64, bool) {
	var text string
	switch x := v.(type) {
	case json.Number:
		text = string(x)
	case string:
		text = strings.TrimSpace(x)
	default:
		return 0, false
	}
	if !hlExactIntPattern.MatchString(text) {
		return 0, false
	}
	n, err := strconv.ParseInt(text, 10, 64)
	return n, err == nil
}

func hlPositiveMs(v any) int64 {
	n, _ := hlExactInt(v)
	return n
}

func hlNumberText(v any) (string, bool) {
	switch x := v.(type) {
	case json.Number:
		return string(x), true
	case string:
		text := strings.TrimSpace(x)
		return text, text != ""
	}
	return "", false
}

func hlExactNumber(v any, label string) (*big.Rat, error) {
	text, ok := hlNumberText(v)
	if !ok {
		return nil, fmt.Errorf("%s is not a number: %s", label, hlReplyText(v))
	}
	r, err := parseQuoteDecimal(text)
	if err != nil {
		return nil, fmt.Errorf("%s is not a number: %s", label, hlReplyText(v))
	}
	return r, nil
}

func hlFloatNumber(v any, label string) (float64, error) {
	if _, err := hlExactNumber(v, label); err != nil {
		return 0, err
	}
	text, _ := hlNumberText(v)
	f, err := strconv.ParseFloat(text, 64)
	if err != nil || math.IsInf(f, 0) || math.IsNaN(f) {
		return 0, fmt.Errorf("%s is not finite: %s", label, hlReplyText(v))
	}
	return f, nil
}

func hlReplyText(v any) string {
	text := string(strategyengine.PythonJSON(v))
	if len(text) > 200 {
		text = text[:200] + "..."
	}
	return text
}

func hlPythonStr(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case string:
		return x
	case bool:
		if x {
			return "True"
		}
		return "False"
	}
	return string(strategyengine.PythonJSON(v))
}

func hlRatRound(r *big.Rat, digits int) float64 {
	if r.Sign() == 0 {
		return 0
	}
	num, den := new(big.Int).Abs(r.Num()), new(big.Int).Set(r.Denom())
	exp := len(num.String()) - len(den.String()) - digits
	scale := func(exp int) (*big.Int, *big.Int) {
		n, d := new(big.Int).Set(num), new(big.Int).Set(den)
		if exp < 0 {
			n.Mul(n, pow10Big(-exp))
		} else {
			d.Mul(d, pow10Big(exp))
		}
		return n, d
	}
	n, d := scale(exp)
	if len(new(big.Int).Quo(n, d).String()) > digits {
		exp++
		n, d = scale(exp)
	}
	q, rem := new(big.Int).QuoRem(n, d, new(big.Int))
	switch new(big.Int).Lsh(rem, 1).Cmp(d) {
	case 1:
		q.Add(q, big.NewInt(1))
	case 0:
		if q.Bit(0) == 1 {
			q.Add(q, big.NewInt(1))
		}
	}
	text := q.String() + "e" + strconv.Itoa(exp)
	if r.Sign() < 0 {
		text = "-" + text
	}
	f, _ := strconv.ParseFloat(text, 64)
	return f
}

type hlOrderReply struct {
	Known   bool
	Wrapper map[string]any
	Order   map[string]any
	Status  string
	OID     int64
	Coin    string
	Cloid   string
}

func (op hlReadOp) orderStatus(id any) (hlOrderReply, error) {
	var out hlOrderReply
	cloid, byCloid := id.(string)
	oid, _ := id.(int64)
	if byCloid && !hlCloidPattern.MatchString(cloid) {
		return out, fmt.Errorf("client order id %q is not a 16-byte hex value", cloid)
	}
	err := op.post("orderStatus", map[string]any{"user": op.Account, "oid": id}, 0, func(reply any) (int, error) {
		body, ok := reply.(map[string]any)
		if !ok {
			return 0, fmt.Errorf("orderStatus returned no object: %s", hlReplyText(reply))
		}
		switch body["status"] {
		case "unknownOid":
			return 0, nil
		case "order":
		default:
			return 0, fmt.Errorf("orderStatus returned an unexpected status %s", hlReplyText(body["status"]))
		}
		wrapper, _ := body["order"].(map[string]any)
		order, _ := wrapper["order"].(map[string]any)
		if order == nil {
			return 0, errors.New("orderStatus returned no order body")
		}
		status, _ := wrapper["status"].(string)
		if status == "" {
			return 0, errors.New("orderStatus returned no order state")
		}
		gotOID, ok := hlExactInt(order["oid"])
		if !ok || gotOID <= 0 {
			return 0, fmt.Errorf("orderStatus carries no exact order id: %s", hlReplyText(order["oid"]))
		}
		gotCloid, _ := order["cloid"].(string)
		coin, _ := order["coin"].(string)
		if byCloid && !strings.EqualFold(gotCloid, cloid) {
			return 0, fmt.Errorf("orderStatus answered for client order id %s, not the requested %q", hlReplyText(order["cloid"]), cloid)
		}
		if !byCloid && gotOID != oid {
			return 0, fmt.Errorf("orderStatus answered for order %d, not the requested %d", gotOID, oid)
		}
		if coin == "" {
			return 0, errors.New("orderStatus carries no coin")
		}
		out = hlOrderReply{Known: true, Wrapper: wrapper, Order: order, Status: status, OID: gotOID, Coin: coin, Cloid: strings.ToLower(gotCloid)}
		return 0, nil
	})
	return out, err
}

type hlFill struct {
	Raw    map[string]any
	Body   string
	OID    int64
	Coin   string
	Cloid  string
	TimeMs int64
	Timed  bool
	TID    string
}

func (f hlFill) key() string {
	if f.TID != "" {
		return "tid|" + f.TID
	}
	parts := []string{"row"}
	for _, k := range []string{"hash", "oid", "time", "sz", "px"} {
		parts = append(parts, hlPythonStr(f.Raw[k]))
	}
	return strings.Join(parts, "|")
}

func decodeHLFills(reply any) ([]hlFill, error) {
	rows, ok := reply.([]any)
	if !ok {
		return nil, fmt.Errorf("userFillsByTime returned no list: %s", hlReplyText(reply))
	}
	fills := make([]hlFill, 0, len(rows))
	for _, row := range rows {
		raw, ok := row.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("userFillsByTime returned a non-object fill: %s", hlReplyText(row))
		}
		f := hlFill{Raw: raw, Body: string(strategyengine.PythonJSON(raw))}
		if f.OID, ok = hlExactInt(raw["oid"]); !ok {
			return nil, fmt.Errorf("a fill carries no exact order id: %s", hlReplyText(raw))
		}
		if f.Coin, _ = raw["coin"].(string); f.Coin == "" {
			return nil, fmt.Errorf("a fill carries no coin: %s", hlReplyText(raw))
		}
		f.TimeMs, f.Timed = hlExactInt(raw["time"])
		if raw["cloid"] != nil {
			f.Cloid = strings.ToLower(hlPythonStr(raw["cloid"]))
		}
		if raw["tid"] != nil {
			f.TID = hlPythonStr(raw["tid"])
		}
		fills = append(fills, f)
	}
	return fills, nil
}

func (op hlReadOp) userFills(startMs int64, endMs *int64) ([]hlFill, error) {
	var end any
	if endMs != nil {
		end = *endMs
	}
	var fills []hlFill
	err := op.post("userFillsByTime", map[string]any{"user": op.Account, "startTime": startMs, "endTime": end, "aggregateByTime": false},
		hlUserFillsRowCap, func(reply any) (int, error) {
			rows, derr := decodeHLFills(reply)
			fills = rows
			return len(rows), derr
		})
	if err != nil {
		return nil, err
	}
	return fills, nil
}

func hlFillsOrdered(fills []hlFill) bool {
	for i := 1; i < len(fills); i++ {
		if fills[i].TimeMs < fills[i-1].TimeMs {
			return false
		}
	}
	return true
}

func hlFillAmounts(f hlFill) (size, px, fee *big.Rat, err error) {
	if size, err = hlExactNumber(f.Raw["sz"], "fill size"); err != nil {
		return nil, nil, nil, err
	}
	if px, err = hlExactNumber(f.Raw["px"], "fill price"); err != nil {
		return nil, nil, nil, err
	}
	if size.Sign() <= 0 || px.Sign() <= 0 {
		return nil, nil, nil, fmt.Errorf("a fill of order %d carries a non-positive size or price", f.OID)
	}
	if fee, err = hlExactNumber(f.Raw["fee"], "fill fee"); err != nil {
		return nil, nil, nil, err
	}
	return size, px, fee, nil
}

func hlFillFloats(f hlFill) (size, px, fee float64, err error) {
	if _, _, _, err = hlFillAmounts(f); err != nil {
		return 0, 0, 0, err
	}
	size, err = hlFloatNumber(f.Raw["sz"], "fill size")
	if err == nil {
		px, err = hlFloatNumber(f.Raw["px"], "fill price")
	}
	if err == nil {
		fee, err = hlFloatNumber(f.Raw["fee"], "fill fee")
	}
	return size, px, fee, err
}
