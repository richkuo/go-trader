package strategyengine

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode"
)

type OrderedField struct {
	Name  string
	Value any
}

type OrderedObject []OrderedField

func DecodeOrderedJSON(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	v, err := decodeOrderedValue(dec)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("data after the first JSON value")
	}
	return v, nil
}

func decodeOrderedValue(dec *json.Decoder) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch tok {
	case json.Delim('{'):
		out := OrderedObject{}
		for dec.More() {
			name, err := dec.Token()
			if err != nil {
				return nil, err
			}
			value, err := decodeOrderedValue(dec)
			if err != nil {
				return nil, err
			}
			out = append(out, OrderedField{Name: name.(string), Value: value})
		}
		_, err := dec.Token()
		return out, err
	case json.Delim('['):
		out := []any{}
		for dec.More() {
			value, err := decodeOrderedValue(dec)
			if err != nil {
				return nil, err
			}
			out = append(out, value)
		}
		_, err := dec.Token()
		return out, err
	}
	return tok, nil
}

func SpacedPythonJSON(v any) string { return string(appendSpacedPythonJSON(nil, v)) }

func appendSpacedPythonJSON(b []byte, v any) []byte {
	switch x := v.(type) {
	case OrderedObject:
		b = append(b, '{')
		for i, f := range x {
			if i > 0 {
				b = append(b, ", "...)
			}
			b = append(appendPythonText(b, f.Name), ": "...)
			b = appendSpacedPythonJSON(b, f.Value)
		}
		return append(b, '}')
	case []any:
		b = append(b, '[')
		for i, item := range x {
			if i > 0 {
				b = append(b, ", "...)
			}
			b = appendSpacedPythonJSON(b, item)
		}
		return append(b, ']')
	case json.Number:
		if x == "-0" {
			return append(b, '0')
		}
	case map[string]any:
		panic(fmt.Sprintf("strategyengine: %T has no field order", v))
	}
	return appendPythonJSON(b, v)
}

func pythonSpace(r rune) bool { return unicode.IsSpace(r) || r >= 0x1c && r <= 0x1f }

func PythonFields(s string) []string { return strings.FieldsFunc(s, pythonSpace) }

func PythonStrip(s string) string { return strings.TrimFunc(s, pythonSpace) }
