package hlsign

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
)

func WireDecimal(x float64) (string, error) {
	if math.IsNaN(x) || math.IsInf(x, 0) {
		return "", fmt.Errorf("the value %v is not finite", x)
	}
	text := strconv.FormatFloat(x, 'f', 8, 64)
	back, err := strconv.ParseFloat(text, 64)
	if err != nil || math.Abs(back-x) >= 1e-12 {
		return "", fmt.Errorf("the value %v does not fit 8 decimals", x)
	}
	text = strings.TrimRight(strings.TrimRight(text, "0"), ".")
	if text == "-0" || text == "" {
		text = "0"
	}
	return text, nil
}

type field struct {
	name  string
	value any
}

type object []field

type array []any

func appendMsgpack(out []byte, v any) ([]byte, error) {
	switch x := v.(type) {
	case nil:
		return append(out, 0xc0), nil
	case bool:
		if x {
			return append(out, 0xc3), nil
		}
		return append(out, 0xc2), nil
	case string:
		return appendMsgpackString(out, x)
	case uint64:
		return appendMsgpackUint(out, x), nil
	case object:
		if len(x) > 15 {
			return nil, fmt.Errorf("an action map of %d fields is not supported", len(x))
		}
		out = append(out, 0x80|byte(len(x)))
		for _, f := range x {
			var err error
			if out, err = appendMsgpackString(out, f.name); err != nil {
				return nil, err
			}
			if out, err = appendMsgpack(out, f.value); err != nil {
				return nil, err
			}
		}
		return out, nil
	case array:
		if len(x) > 15 {
			return nil, fmt.Errorf("an action list of %d entries is not supported", len(x))
		}
		out = append(out, 0x90|byte(len(x)))
		for _, item := range x {
			var err error
			if out, err = appendMsgpack(out, item); err != nil {
				return nil, err
			}
		}
		return out, nil
	}
	return nil, fmt.Errorf("an action value of type %T is not supported", v)
}

func appendMsgpackString(out []byte, s string) ([]byte, error) {
	switch {
	case len(s) <= 31:
		out = append(out, 0xa0|byte(len(s)))
	case len(s) <= math.MaxUint8:
		out = append(out, 0xd9, byte(len(s)))
	default:
		return nil, fmt.Errorf("an action string of %d bytes is not supported", len(s))
	}
	return append(out, s...), nil
}

func appendMsgpackUint(out []byte, n uint64) []byte {
	switch {
	case n <= 0x7f:
		return append(out, byte(n))
	case n <= math.MaxUint8:
		return append(out, 0xcc, byte(n))
	case n <= math.MaxUint16:
		return binary.BigEndian.AppendUint16(append(out, 0xcd), uint16(n))
	case n <= math.MaxUint32:
		return binary.BigEndian.AppendUint32(append(out, 0xce), uint32(n))
	}
	return binary.BigEndian.AppendUint64(append(out, 0xcf), n)
}

func appendJSON(out []byte, v any) ([]byte, error) {
	switch x := v.(type) {
	case nil:
		return append(out, "null"...), nil
	case bool:
		return strconv.AppendBool(out, x), nil
	case uint64:
		return strconv.AppendUint(out, x, 10), nil
	case string:
		for _, r := range x {
			if r < 0x20 || r > 0x7e {
				return nil, fmt.Errorf("an action string holds the unsupported character %q", r)
			}
		}
		quoted, err := json.Marshal(x)
		if err != nil {
			return nil, err
		}
		return append(out, quoted...), nil
	case object:
		out = append(out, '{')
		for i, f := range x {
			if i > 0 {
				out = append(out, ", "...)
			}
			var err error
			if out, err = appendJSON(out, f.name); err != nil {
				return nil, err
			}
			out = append(out, ": "...)
			if out, err = appendJSON(out, f.value); err != nil {
				return nil, err
			}
		}
		return append(out, '}'), nil
	case array:
		out = append(out, '[')
		for i, item := range x {
			if i > 0 {
				out = append(out, ", "...)
			}
			var err error
			if out, err = appendJSON(out, item); err != nil {
				return nil, err
			}
		}
		return append(out, ']'), nil
	}
	return nil, fmt.Errorf("an action value of type %T is not supported", v)
}
