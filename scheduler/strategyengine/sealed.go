package strategyengine

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"sort"
	"strconv"
	"strings"
)

// A sealed input is one section of the market payload that a check passes to its strategy as a parameter. It stays a JSON value here, because
// the strategy itself refuses a malformed section, and a refusal depends on the JSON type of each field.

var errInputMissing = errors.New("the strategy needs a sealed market section that this run does not supply")

func DecodeSealed(raw []byte) (any, error) {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var v any
	return v, d.Decode(&v)
}

// strictInt is Python's isinstance(v, int) with bool excluded.
func strictInt(v any) (int64, bool) {
	switch n := v.(type) {
	case int64:
		return n, true
	case int:
		return int64(n), true
	case json.Number:
		i, err := strconv.ParseInt(string(n), 10, 64)
		return i, err == nil
	}
	return 0, false
}

// wholeInt also takes a float that has no fraction.
func wholeInt(v any) (int64, bool) {
	if i, ok := strictInt(v); ok {
		return i, true
	}
	switch v.(type) {
	case json.Number, float64:
		if f, ok := pythonFloat(v); ok && f == math.Trunc(f) && math.Abs(f) < 1<<63 {
			return int64(f), true
		}
	}
	return 0, false
}

func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	}
	f, ok := pythonFloat(v)
	return !ok || f != 0
}

func sameJSON(v, want any) bool {
	if s, ok := want.(string); ok {
		got, isText := v.(string)
		return isText && got == s
	}
	if _, isText := v.(string); isText || v == nil {
		return false
	}
	a, okA := pythonFloat(v)
	b, okB := pythonFloat(want)
	return okA && okB && a == b
}

// orText is Python's str(v or fallback).
func orText(v any, fallback string) string {
	if !truthy(v) {
		return fallback
	}
	if s, ok := v.(string); ok {
		return s
	}
	return repr(v)
}

func repr(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case bool:
		if x {
			return "True"
		}
		return "False"
	case string:
		quote := "'"
		if strings.Contains(x, "'") && !strings.Contains(x, `"`) {
			quote = `"`
		}
		text := strings.NewReplacer(`\`, `\\`, "\n", `\n`, "\r", `\r`, "\t", `\t`).Replace(x)
		if quote == "'" {
			text = strings.ReplaceAll(text, "'", `\'`)
		}
		return quote + text + quote
	case []any:
		parts := make([]string, len(x))
		for i, item := range x {
			parts[i] = repr(item)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case map[string]any:
		return "{...}"
	}
	return string(appendPythonJSON(nil, v))
}

// appendPythonJSON writes what json.dumps(v, sort_keys=True, separators=(",", ":")) writes.
func appendPythonJSON(b []byte, v any) []byte {
	switch x := v.(type) {
	case nil:
		return append(b, "null"...)
	case bool:
		return strconv.AppendBool(b, x)
	case int:
		return strconv.AppendInt(b, int64(x), 10)
	case int64:
		return strconv.AppendInt(b, x, 10)
	case *big.Int:
		return x.Append(b, 10)
	case float64:
		switch {
		case math.IsNaN(x):
			return append(b, "NaN"...)
		case math.IsInf(x, 0):
			if x < 0 {
				b = append(b, '-')
			}
			return append(b, "Infinity"...)
		}
		return appendPythonFloat(b, x)
	case json.Number:
		if !strings.ContainsAny(string(x), ".eE") {
			return append(b, x...)
		}
		f, _ := pythonFloat(x)
		return appendPythonFloat(b, f)
	case string:
		return appendPythonText(b, x)
	case []any:
		b = append(b, '[')
		for i, item := range x {
			if i > 0 {
				b = append(b, ',')
			}
			b = appendPythonJSON(b, item)
		}
		return append(b, ']')
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		b = append(b, '{')
		for i, k := range keys {
			if i > 0 {
				b = append(b, ',')
			}
			b = appendPythonJSON(append(appendPythonText(b, k), ':'), x[k])
		}
		return append(b, '}')
	}
	panic(fmt.Sprintf("strategyengine: no JSON form for %T", v))
}

func appendPythonText(b []byte, s string) []byte {
	b = append(b, '"')
	for _, r := range s {
		switch {
		case r == '"' || r == '\\':
			b = append(b, '\\', byte(r))
		case r == '\n':
			b = append(b, `\n`...)
		case r == '\r':
			b = append(b, `\r`...)
		case r == '\t':
			b = append(b, `\t`...)
		case r == '\b':
			b = append(b, `\b`...)
		case r == '\f':
			b = append(b, `\f`...)
		case r >= 0x20 && r < 0x7f:
			b = append(b, byte(r))
		case r > 0xffff:
			r -= 0x10000
			b = fmt.Appendf(b, `\u%04x\u%04x`, 0xd800+(r>>10), 0xdc00+(r&0x3ff))
		default:
			b = fmt.Appendf(b, `\u%04x`, r)
		}
	}
	return append(b, '"')
}

func textSHA256(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func jsonSHA256(v any) string { return textSHA256(appendPythonJSON(nil, v)) }

func isHex64(v any) bool {
	s, ok := v.(string)
	if !ok || len(s) != 64 {
		return false
	}
	return strings.Trim(s, "0123456789abcdef") == ""
}

func digitsOnly(s string) bool { return s != "" && strings.Trim(s, "0123456789") == "" }

// canonicalDecimal accepts a plain decimal without a leading or trailing zero.
func canonicalDecimal(v any) (text string, fraction int, ok bool) {
	s, isText := v.(string)
	if !isText {
		return "", 0, false
	}
	whole, frac, dot := strings.Cut(s, ".")
	if !digitsOnly(whole) || (len(whole) > 1 && whole[0] == '0') || (dot && (!digitsOnly(frac) || frac[len(frac)-1] == '0')) {
		return "", 0, false
	}
	return s, len(frac), true
}

// decimalUnits is a canonical decimal as a count of 10^-scale.
func decimalUnits(text string, scale int) *big.Int {
	whole, frac, _ := strings.Cut(text, ".")
	out, ok := new(big.Int).SetString(whole+frac+strings.Repeat("0", scale-len(frac)), 10)
	if !ok {
		panic("strategyengine: decimal " + text + " was not checked")
	}
	return out
}

func decimalRat(text string) *big.Rat {
	r, ok := new(big.Rat).SetString(text)
	if !ok {
		panic("strategyengine: decimal " + text + " was not checked")
	}
	return r
}

func ratFloat(r *big.Rat) float64 {
	f, _ := r.Float64()
	return f
}

// decimalText is Python's str(Decimal(text)), which changes to an exponent below 0.000001.
func decimalText(text string) string {
	whole, frac, _ := strings.Cut(text, ".")
	if whole != "0" || !strings.HasPrefix(frac, "000000") {
		return text
	}
	digits := strings.TrimLeft(frac, "0")
	exponent := len(digits) - len(frac) - 1
	if len(digits) > 1 {
		digits = digits[:1] + "." + digits[1:]
	}
	return fmt.Sprintf("%sE%d", digits, exponent)
}

// floatRat is Fraction(repr(v)).
func floatRat(v float64) *big.Rat { return decimalRat(strconv.FormatFloat(v, 'g', -1, 64)) }

func (p Params) between(name string, lo, hi int) int {
	v := p.integer(name)
	if v < lo || v > hi {
		p.refuse(name, fmt.Sprintf("in [%d, %d]", lo, hi))
	}
	return v
}

func (p Params) within(name string, ok func(v float64) bool, want string) float64 {
	v := p.num(name)
	if !finite(v) || !ok(v) {
		p.refuse(name, want)
	}
	return v
}

func (p Params) oneOf(name string, allowed ...int) int {
	v := p.integer(name)
	for _, a := range allowed {
		if v == a {
			return v
		}
	}
	p.refuse(name, fmt.Sprintf("one of %v", allowed))
	return 0
}

// gridOpens gives the open time of each row. Without a declared kind, rows that all sit on the last millisecond of a bar are close times.
func (f *Frame) gridOpens(interval int64) []int64 {
	closing := f.TimestampKind == TimestampNativeClose
	if f.TimestampKind == "" {
		closing = true
		for _, ms := range f.TimeMS {
			closing = closing && floorMod(ms, interval) == interval-1
		}
	}
	out := make([]int64, f.Len())
	for i, ms := range f.TimeMS {
		out[i] = ms
		if closing {
			out[i] = ms - interval + 1
		}
	}
	return out
}

func (f *Frame) cadenceMismatch(interval int64) bool {
	return f.IntervalMS != 0 && f.IntervalMS != interval
}

func sealedRowReasons(f *Frame, opens []int64, interval int64, volume bool) []string {
	return reasonSeries(f.Len(), func(i int) string {
		switch {
		case badOHLC(f, i) || f.Low[i] <= 0 || (volume && f.Volume[i] < 0):
			return "inconsistent_ohlc"
		case floorMod(opens[i], interval) != 0 || (i > 0 && opens[i] <= opens[i-1]):
			return "timestamp_order"
		}
		return ""
	})
}

// evidence holds the diagnostic columns of a sealed-input strategy, so that a row can copy the evidence of another row.
type evidence struct {
	prefix  string
	numbers map[string][]float64
	texts   map[string][]string
}

func newEvidence(n int, prefix string, texts, numbers []string) evidence {
	e := evidence{prefix, map[string][]float64{}, map[string][]string{}}
	for _, name := range texts {
		e.texts[name] = make([]string, n)
	}
	for _, name := range numbers {
		e.numbers[name] = newSeries(n, nan)
	}
	return e
}

func (e evidence) num(name string, i int, v float64) {
	col, ok := e.numbers[name]
	if !ok {
		panic("strategyengine: " + e.prefix + " has no column " + name)
	}
	col[i] = v
}

func (e evidence) text(name string, i int, v string) {
	col, ok := e.texts[name]
	if !ok {
		panic("strategyengine: " + e.prefix + " has no column " + name)
	}
	col[i] = v
}

func (e evidence) copyRow(to, from int) {
	for _, col := range e.numbers {
		col[to] = col[from]
	}
	for _, col := range e.texts {
		col[to] = col[from]
	}
}

type evidenceRow struct {
	numbers map[string]float64
	texts   map[string]string
}

func (e evidence) put(i int, row evidenceRow) {
	for name, v := range row.numbers {
		e.num(name, i, v)
	}
	for name, v := range row.texts {
		e.text(name, i, v)
	}
}

func sortedNames[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for name := range m {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// sealed writes the evidence, the reasons and their codes.
func (r *Result) sealed(e evidence, reasons []string, codes map[string]float64) *Result {
	for _, name := range sortedNames(e.numbers) {
		r.set(e.prefix+name, e.numbers[name])
	}
	for _, name := range sortedNames(e.texts) {
		r.setText(e.prefix+name, e.texts[name])
	}
	r.setText(e.prefix+"reason", reasons)
	code := make([]float64, len(reasons))
	for i, reason := range reasons {
		v, ok := codes[reason]
		if !ok {
			panic("strategyengine: " + e.prefix + " has no code for reason " + reason)
		}
		code[i] = v
	}
	r.set(e.prefix+"reason_code", code)
	return r
}

func (r *Result) sealedHold(e evidence, reason string, codes map[string]float64) *Result {
	return r.sealed(e, reasonSeries(len(r.Signal), func(int) string { return reason }), codes)
}

func PythonRepr(v any) string { return repr(v) }

func PythonJSON(v any) []byte { return appendPythonJSON(nil, v) }
