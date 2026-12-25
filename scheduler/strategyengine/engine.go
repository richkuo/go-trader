package strategyengine

import (
	"errors"
	"fmt"
	"math"
	"runtime/debug"
	"sort"
)

var ErrNotPorted = errors.New("the Go strategy engine does not implement this strategy")

type openStrategy struct {
	run      func(f *Frame, p Params) *Result
	spot     func(f *Frame, p Params) *Result
	validate func(p Params) error
	implicit Params
	// sealed names the parameters that carry a section of the market payload.
	sealed []string
}

var openStrategies = map[string]openStrategy{}

func registerOpen(name string, s openStrategy) {
	if _, ok := openStrategies[name]; ok {
		panic("strategyengine: duplicate strategy " + name)
	}
	openStrategies[name] = s
}

func Ported() []string {
	out := make([]string, 0, len(openStrategies))
	for name := range openStrategies {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

type paramError struct{ msg string }

func (e *paramError) Error() string { return e.msg }

func (p Params) refuse(name, want string) {
	panic(&paramError{fmt.Sprintf("parameter %s must be %s, got %v", name, want, p[name])})
}

func (p Params) num(name string) float64 {
	switch p[name].(type) {
	case string, bool, nil:
		p.refuse(name, "a number")
	}
	v, ok := pythonFloat(p[name])
	if !ok {
		p.refuse(name, "a number")
	}
	return v
}

func (p Params) integer(name string) int {
	v := p.num(name)
	if v != math.Trunc(v) || math.Abs(v) > 1<<31 {
		p.refuse(name, "an integer")
	}
	return int(v)
}

func (p Params) window(name string) int {
	v := p.integer(name)
	if v < 0 {
		p.refuse(name, "0 or greater")
	}
	return v
}

func (p Params) truncated(name string) int {
	v := p.num(name)
	if math.IsNaN(v) || math.Abs(v) > 1<<31 {
		p.refuse(name, "a finite number")
	}
	return int(v)
}

func (p Params) span(name string) float64 {
	v := p.num(name)
	if !(v >= 1) {
		p.refuse(name, "1 or greater")
	}
	return v
}

func (p Params) flag(name string) bool {
	switch v := p[name].(type) {
	case bool:
		return v
	case nil:
		return false
	case float64:
		return v != 0
	}
	p.refuse(name, "true or false")
	return false
}

func (p Params) boolean(name string) bool {
	if _, ok := p[name].(bool); !ok {
		p.refuse(name, "true or false")
	}
	return p.flag(name)
}

func (p Params) text(name string) string {
	v, ok := p[name].(string)
	if !ok {
		p.refuse(name, "text")
	}
	return v
}

// ResolveParams returns the parameters that a run uses, or the reason that the strategy refuses them.
func ResolveParams(name, platform string, overrides Params) (params Params, err error) {
	catalog, err := DefaultCatalog()
	if err != nil {
		return nil, err
	}
	entry, err := catalog.Entry(KindOpen, name)
	if err != nil {
		return nil, err
	}
	impl, ok := openStrategies[name]
	if !ok {
		return nil, fmt.Errorf("%s: %w", name, ErrNotPorted)
	}
	given := impl.implicit.clone()
	for k, v := range overrides {
		given[k] = v
	}
	params, err = entry.Resolve(platform, given)
	if err != nil {
		return nil, err
	}
	known := entry.knownParams()
	for k := range impl.implicit {
		known[k] = true
	}
	for _, k := range impl.sealed {
		known[k] = true
	}
	for k := range params {
		if !known[k] {
			return nil, fmt.Errorf("%s: unknown parameter %q", name, k)
		}
	}
	if impl.validate == nil {
		return params, nil
	}
	defer recoverRun(name, &err)
	if err := impl.validate(params); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return params, nil
}

// AcceptsParams reports a parameter that the Go code refuses when it runs. ResolveParams knows the registry rules only, and Python can
// accept a value type that Go does not read, such as true for a number. candles is the length of the frame that the check reads, because a
// strategy can return before it reads a parameter when the frame is short.
func AcceptsParams(name, platform string, overrides Params, candles int) error {
	rows := make([][]float64, candles)
	for i := range rows {
		price := 100 + 5*math.Sin(float64(i)/7) + 2*math.Sin(float64(i)*1.7)
		rows[i] = []float64{float64(int64(i) * hourMS), price - 0.5, price + 1, price - 1, price, 10 + float64(i%9)}
	}
	f, err := NewFrame(rows, nil, Timing{IntervalMS: hourMS, TimestampKind: TimestampOpen})
	if err == nil {
		_, _, err = Evaluate(name, platform, overrides, f)
	}
	if errors.Is(err, errInputMissing) {
		return nil
	}
	return err
}

func recoverRun(name string, err *error) {
	switch r := recover().(type) {
	case nil:
	case *paramError:
		*err = fmt.Errorf("%s: %w", name, r)
	case error:
		if errors.Is(r, errInputMissing) {
			*err = fmt.Errorf("%s: %w", name, r)
			return
		}
		*err = fmt.Errorf("%s: panic: %v\n%s", name, r, debug.Stack())
	default:
		*err = fmt.Errorf("%s: panic: %v\n%s", name, r, debug.Stack())
	}
}

func Evaluate(name, platform string, overrides Params, f *Frame) (result *Result, params Params, err error) {
	if params, err = ResolveParams(name, platform, overrides); err != nil {
		return nil, nil, err
	}
	impl := openStrategies[name]
	defer recoverRun(name, &err)
	run := impl.run
	if platform == "spot" && impl.spot != nil {
		run = impl.spot
	}
	return run(f, params), params, nil
}

func (e *Entry) knownParams() map[string]bool {
	known := map[string]bool{}
	for k := range e.DefaultParams {
		known[k] = true
	}
	for _, v := range e.Variants {
		for k := range v.DefaultParams {
			known[k] = true
		}
	}
	return known
}
