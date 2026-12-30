package strategyengine

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
)

const (
	ClassifierADX       = "adx"
	ClassifierComposite = "composite"

	regimePrimaryWindow     = "medium"
	regimeDefaultWindow     = "default"
	regimeReservedWindow    = "regime"
	compositeADXPeriodCap   = 14
	defaultRegimePeriod     = 14
	defaultADXThreshold     = 20.0
	defaultReturnEfficiency = 0.05
	defaultRangeEfficiency  = 0.03
	defaultCompositeADX     = 25.0
	defaultEfficiency       = 0.5
)

var regimeLabels = map[string][]string{
	ClassifierADX: {"trending_up", "trending_down", "ranging"},
	ClassifierComposite: {"trending_up_clean", "trending_up_choppy", "trending_down_clean", "trending_down_choppy", "ranging_quiet",
		"ranging_volatile", "ranging_directional", "ranging_directional_up", "ranging_directional_down"},
}

type CompositeThresholds struct{ ReturnEff, RangeEff, ADX, Efficiency float64 }

type RegimeSpec struct {
	Classifier   string
	Period       int
	ADXThreshold float64
	Thresholds   CompositeThresholds
}

func (s RegimeSpec) need() int {
	if s.Classifier == ClassifierComposite {
		return max(s.Period, 2*min(s.Period, compositeADXPeriodCap)+1)
	}
	return 2*s.Period + 1
}

// ParseRegimeWindows reads the window specification that the scheduler sends to the Python checks.
func ParseRegimeWindows(raw string) (map[string]RegimeSpec, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var parsed map[string]any
	if err := decodeNumbers([]byte(raw), &parsed); err != nil || len(parsed) == 0 {
		return nil, errors.Join(errors.New("regime windows spec JSON must be a non-empty object"), err)
	}
	out := make(map[string]RegimeSpec, len(parsed))
	for name, value := range parsed {
		key := strings.TrimSpace(name)
		if key == "" {
			return nil, errors.New("regime window names must be non-empty")
		}
		if strings.ToLower(key) == regimeReservedWindow {
			return nil, errors.New("regime window name 'regime' is reserved")
		}
		if _, repeated := out[key]; repeated {
			return nil, fmt.Errorf("regime window %q is given twice", key)
		}
		fields, ok := value.(map[string]any)
		if !ok {
			fields = map[string]any{"period": value}
		}
		spec, err := parseRegimeSpec(fields)
		if err != nil {
			return nil, fmt.Errorf("regime window %q: %w", key, err)
		}
		out[key] = spec
	}
	return out, nil
}

func parseRegimeSpec(fields map[string]any) (RegimeSpec, error) {
	spec := RegimeSpec{Classifier: ClassifierADX, ADXThreshold: defaultADXThreshold,
		Thresholds: CompositeThresholds{defaultReturnEfficiency, defaultRangeEfficiency, defaultCompositeADX, defaultEfficiency}}
	if _, ok := fields["span"]; ok {
		return spec, errors.New("span windows must be resolved to a bar period before this point")
	}
	if v := fields["classifier"]; v != nil && v != "" {
		name, _ := v.(string)
		spec.Classifier = strings.ToLower(strings.TrimSpace(name))
	}
	if regimeLabels[spec.Classifier] == nil {
		return spec, fmt.Errorf("unsupported classifier %q", spec.Classifier)
	}
	period, ok := jsonInt(fields["period"])
	if !ok || period < 2 || period > math.MaxInt32 {
		return spec, fmt.Errorf("period must be an int >= 2, got %v", fields["period"])
	}
	spec.Period = int(period)
	if spec.Classifier == ClassifierADX {
		if v := fields["adx_threshold"]; v != nil {
			threshold, ok := pythonFloat(v)
			if !ok {
				return spec, fmt.Errorf("adx_threshold must be a number, got %v", v)
			}
			if threshold != 0 {
				spec.ADXThreshold = threshold
			}
		}
		return spec, nil
	}
	if fields["thresholds"] == nil {
		return spec, nil
	}
	given, ok := fields["thresholds"].(map[string]any)
	if !ok {
		return spec, fmt.Errorf("thresholds must be an object, got %v", fields["thresholds"])
	}
	left := make(map[string]any, len(given))
	for k, v := range given {
		left[k] = v
	}
	for _, t := range []struct {
		target      *float64
		name, alias string
	}{{&spec.Thresholds.ReturnEff, "return_eff", "return_pct"}, {&spec.Thresholds.RangeEff, "range_eff", "range_pct"},
		{&spec.Thresholds.ADX, "adx", ""}, {&spec.Thresholds.Efficiency, "efficiency", ""}} {
		v, ok := left[t.name]
		if !ok && t.alias != "" {
			v, ok = left[t.alias]
		}
		delete(left, t.name)
		delete(left, t.alias)
		if !ok {
			continue
		}
		if *t.target, ok = pythonFloat(v); !ok {
			return spec, fmt.Errorf("threshold %s must be a number, got %v", t.name, v)
		}
	}
	if len(left) > 0 {
		return spec, fmt.Errorf("unknown composite threshold key(s): %s", strings.Join(sortedKeys(left), ", "))
	}
	return spec, nil
}

func decodeNumbers(raw []byte, out any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(out); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("more than one JSON value")
	}
	return nil
}

func jsonInt(v any) (int64, bool) {
	number, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	i, err := strconv.ParseInt(number.String(), 10, 64)
	return i, err == nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// RegimeSnapshot is one classified window. Readiness is absent when no measurement is available.
type RegimeSnapshot struct {
	Regime     string
	Score      float64
	Metrics    map[string]float64
	Classifier string
	Ready      bool
	Bars, Need int
	state      regimeState
}

type regimeState int

const (
	regimeUnusable regimeState = iota
	regimeDisabled
	regimeMeasured
)

func coldMetrics() map[string]float64 {
	return map[string]float64{"adx": 0, "plus_di": 0, "minus_di": 0, "atr_pct": 0}
}

func disabledRegime() RegimeSnapshot {
	return RegimeSnapshot{Metrics: coldMetrics(), state: regimeDisabled}
}

func (s RegimeSnapshot) MarshalJSON() ([]byte, error) {
	out := map[string]any{"regime": s.Regime}
	if s.state != regimeUnusable {
		out["score"] = s.Score
		if s.Metrics != nil {
			out["metrics"] = s.Metrics
		}
	}
	if s.state == regimeMeasured {
		out["ready"], out["bars"], out["need"] = s.Ready, s.Bars, s.Need
		if s.Classifier != "" {
			out["classifier"] = s.Classifier
		}
	}
	return json.Marshal(out)
}

func (s RegimeSnapshot) finite() bool {
	if !isFinite(s.Score) {
		return false
	}
	for _, v := range s.Metrics {
		if !isFinite(v) {
			return false
		}
	}
	return true
}

// RegimePayload is one snapshot, one snapshot per window, or empty.
type RegimePayload struct {
	Single  *RegimeSnapshot
	Windows map[string]RegimeSnapshot
}

func (p RegimePayload) MarshalJSON() ([]byte, error) {
	switch {
	case p.Single != nil:
		return json.Marshal(p.Single)
	case len(p.Windows) > 0:
		return json.Marshal(p.Windows)
	}
	return []byte(`""`), nil
}

type RegimeRequest struct {
	Enabled      bool
	Period       int
	ADXThreshold float64
	Windows      map[string]RegimeSpec
	ATRWindow    string
	// Injected is the payload the scheduler already measured. Nil means that the frame is measured here.
	Injected *string
}

type RegimeView struct {
	Payload  RegimePayload
	LiveATR  string
	Strategy RegimeSnapshot
}

func (r RegimeRequest) single() RegimeSpec {
	spec := RegimeSpec{Classifier: ClassifierADX, Period: r.Period, ADXThreshold: r.ADXThreshold}
	if spec.Period == 0 {
		spec.Period = defaultRegimePeriod
	}
	if spec.ADXThreshold == 0 {
		spec.ADXThreshold = defaultADXThreshold
	}
	return spec
}

// PrepareRegime returns the regime values of one check: the payload, the label that selects stop distances and the strategy input.
func PrepareRegime(f *Frame, r RegimeRequest) (RegimeView, error) {
	if !r.Enabled {
		return RegimeView{Strategy: disabledRegime()}, nil
	}
	if r.Injected != nil {
		return injectedRegime(*r.Injected, r), nil
	}
	if len(r.Windows) == 0 {
		spec := r.single()
		if spec.Period < 2 {
			return RegimeView{}, fmt.Errorf("period must be an int >= 2, got %d", spec.Period)
		}
		return singleRegime(classifyWindow(f, spec)).checked()
	}
	windows := make(map[string]RegimeSnapshot, len(r.Windows))
	for name, spec := range r.Windows {
		windows[name] = classifyWindow(f, spec)
	}
	return windowedRegime(windows, r.ATRWindow).checked()
}

func (v RegimeView) checked() (RegimeView, error) {
	for name, snap := range v.Payload.Windows {
		if !snap.finite() {
			return RegimeView{}, fmt.Errorf("regime window %s: a metric is not finite", name)
		}
	}
	if v.Payload.Single != nil && !v.Payload.Single.finite() {
		return RegimeView{}, errors.New("regime: a metric is not finite")
	}
	return v, nil
}

func singleRegime(s RegimeSnapshot) RegimeView {
	return RegimeView{Payload: RegimePayload{Single: &s}, LiveATR: s.Regime, Strategy: s}
}

func windowKeys(windows map[string]RegimeSnapshot, atrWindow string) (primary, atr string) {
	primary = regimePrimaryWindow
	if _, ok := windows[primary]; !ok {
		primary = sortedKeys(windows)[0]
	}
	if atr = strings.TrimSpace(atrWindow); atr == "" {
		atr = primary
	}
	return primary, atr
}

func windowedRegime(windows map[string]RegimeSnapshot, atrWindow string) RegimeView {
	primary, atr := windowKeys(windows, atrWindow)
	return RegimeView{Payload: RegimePayload{Windows: windows}, LiveATR: windows[atr].Regime, Strategy: windows[primary]}
}

func injectedRegime(raw string, r RegimeRequest) RegimeView {
	var payload map[string]any
	if err := decodeNumbers([]byte(raw), &payload); err != nil || len(payload) == 0 {
		return RegimeView{Strategy: disabledRegime()}
	}
	expected := r.Windows
	if len(expected) == 0 {
		expected = map[string]RegimeSpec{regimeDefaultWindow: r.single()}
	}
	if _, ok := payload[regimeReservedWindow]; ok && len(expected) == 1 {
		return singleRegime(usableSnapshot(payload, expected[sortedKeys(expected)[0]]))
	}
	windows := make(map[string]RegimeSnapshot, len(expected))
	for name, spec := range expected {
		entry, _ := payload[name].(map[string]any)
		windows[name] = usableSnapshot(entry, spec)
	}
	return windowedRegime(windows, r.ATRWindow)
}

func usableSnapshot(entry map[string]any, spec RegimeSpec) RegimeSnapshot {
	ready, readyOK := entry["ready"].(bool)
	bars, barsOK := jsonInt(entry["bars"])
	need, needOK := jsonInt(entry["need"])
	label, labelOK := entry["regime"].(string)
	if !readyOK || !barsOK || !needOK || !labelOK || bars < 0 || need != int64(spec.need()) || ready != (bars >= need) ||
		(label != "") != ready || (ready && !slices.Contains(regimeLabels[spec.Classifier], label)) {
		return RegimeSnapshot{}
	}
	s := RegimeSnapshot{Regime: label, Ready: ready, Bars: int(bars), Need: int(need), state: regimeMeasured}
	s.Classifier, _ = entry["classifier"].(string)
	s.Score = jsonNumber(entry["score"])
	if metrics, ok := entry["metrics"].(map[string]any); ok {
		s.Metrics = make(map[string]float64, len(metrics))
		for k, v := range metrics {
			s.Metrics[k] = jsonNumber(v)
		}
	}
	return s
}

func jsonNumber(v any) float64 {
	number, _ := v.(json.Number)
	f, _ := number.Float64()
	return f
}

type RegimeOverride struct {
	Revision int64    `json:"revision"`
	Label    string   `json:"label"`
	Windows  []string `json:"windows"`
}

type RegimeOverrideEcho struct {
	Revision        int64             `json:"revision"`
	Label           string            `json:"label"`
	Applied         map[string]string `json:"applied"`
	DecisionApplied map[string]string `json:"decision_applied,omitempty"`
}

// ApplyRegimeOverride puts the operator label on each ready window that the override names. The measured payload does not change.
func ApplyRegimeOverride(v RegimeView, o *RegimeOverride, atrWindow string) (RegimeView, *RegimeOverrideEcho) {
	if o == nil {
		return v, nil
	}
	echo := &RegimeOverrideEcho{Revision: o.Revision, Label: o.Label, Applied: map[string]string{}}
	if v.Payload.Single != nil {
		if s := *v.Payload.Single; s.Ready && slices.Contains(o.Windows, regimeDefaultWindow) {
			echo.Applied[regimeDefaultWindow] = s.Regime
			v.LiveATR, v.Strategy.Regime = o.Label, o.Label
		}
		return v, echo
	}
	if len(v.Payload.Windows) == 0 {
		return v, echo
	}
	for _, key := range o.Windows {
		if s := v.Payload.Windows[key]; s.Ready {
			echo.Applied[key] = s.Regime
		}
	}
	primary, atr := windowKeys(v.Payload.Windows, atrWindow)
	if _, ok := echo.Applied[primary]; ok {
		v.Strategy.Regime = o.Label
	}
	if _, ok := echo.Applied[atr]; ok {
		v.LiveATR = o.Label
	}
	return v, echo
}

// MeasureRegime classifies one window. A metric that is not finite is an error, because the scheduler cannot store it.
func MeasureRegime(f *Frame, spec RegimeSpec) (RegimeSnapshot, error) {
	s := classifyWindow(f, spec)
	if !s.finite() {
		return s, errors.New("a regime metric is not finite")
	}
	return s, nil
}

func classifyWindow(f *Frame, spec RegimeSpec) RegimeSnapshot {
	n, need := f.Len(), spec.need()
	s := RegimeSnapshot{Metrics: coldMetrics(), Classifier: spec.Classifier, Ready: n >= need, Bars: n, Need: need, state: regimeMeasured}
	if !s.Ready {
		return s
	}
	atr := positiveLast(atrSeries(f, spec.Period, atrOptions{}))
	last := f.Close[n-1]
	if spec.Classifier == ClassifierADX {
		c := computeADX(f, spec.Period)
		adx, plus, minus := c.adx[n-1], c.plusDI[n-1], c.minusDI[n-1]
		atrPct := 0.0
		if last != 0 {
			atrPct = atr / last * 100
		}
		s.Regime, s.Score = adxLabel(adx, plus, minus, spec.ADXThreshold), adxScore(adx)
		s.Metrics = map[string]float64{"adx": adx, "plus_di": plus, "minus_di": minus, "atr_pct": roundDigits(atrPct, 4)}
		return s
	}
	if atr <= 0 {
		s.Regime = "ranging_quiet"
		return s
	}
	from := n - spec.Period
	returnEff, rangeEff, efficiency := compositeEfficiency(f, from, atr*float64(spec.Period))
	adx := computeADX(f, min(spec.Period, compositeADXPeriodCap)).adx[n-1]
	s.Regime, s.Score = compositeLabel(returnEff, adx, rangeEff, efficiency, spec.Thresholds), adxScore(adx)
	atrPct := 0.0
	if last != 0 {
		atrPct = roundDigits(atr/last*100, 4)
	}
	s.Metrics = map[string]float64{"adx": adx, "return_eff": roundDigits(returnEff, 4), "range_eff": roundDigits(rangeEff, 4),
		"efficiency": roundDigits(efficiency, 4), "atr_pct": atrPct}
	if h := hurstExponent(f.Close); !isNaN(h) {
		s.Metrics["hurst"] = roundDigits(h, 4)
	}
	return s
}

func compositeEfficiency(f *Frame, from int, denom float64) (returnEff, rangeEff, efficiency float64) {
	closes := f.Close[from:]
	net := closes[len(closes)-1] - closes[0]
	steps := make([]float64, len(closes))
	for i := 1; i < len(closes); i++ {
		steps[i] = math.Abs(closes[i] - closes[i-1])
	}
	if denom > 0 {
		returnEff, rangeEff = net/denom, (slices.Max(f.High[from:])-slices.Min(f.Low[from:]))/denom
	}
	if path := pairwiseSum(steps); path > 0 {
		efficiency = math.Abs(net) / path
	}
	return returnEff, rangeEff, efficiency
}

func adxScore(adx float64) float64 {
	if 1 < adx/100 {
		return 1
	}
	return adx / 100
}

func adxLabel(adx, plus, minus, threshold float64) string {
	switch {
	case adx < threshold:
		return "ranging"
	case plus > minus:
		return "trending_up"
	case minus > plus:
		return "trending_down"
	}
	return "ranging"
}

func compositeLabel(returnEff, adx, rangeEff, efficiency float64, th CompositeThresholds) string {
	strong := adx >= th.ADX
	if math.Abs(returnEff) >= th.ReturnEff {
		side, quality := "down", "choppy"
		if returnEff > 0 {
			side = "up"
		}
		if efficiency >= th.Efficiency && strong {
			quality = "clean"
		}
		return "trending_" + side + "_" + quality
	}
	switch {
	case strong && returnEff > 0:
		return "ranging_directional_up"
	case strong && returnEff < 0:
		return "ranging_directional_down"
	case strong:
		return "ranging_directional"
	case rangeEff >= th.RangeEff:
		return "ranging_volatile"
	}
	return "ranging_quiet"
}

// LatestATR is the ATR indicator of the newest bar, or 0 when the frame has no positive value.
func LatestATR(f *Frame, method string) float64 {
	return LatestATRPeriod(f, 14, method)
}

func LatestATRPeriod(f *Frame, period int, method string) float64 {
	return positiveLast(atrSeries(f, period, atrOptions{method: method}))
}

// LastATR is the newest value of the ATR column, which is NaN before the first full window.
func LastATR(f *Frame, method string) float64 {
	s := atrSeries(f, 14, atrOptions{method: method})
	return s[len(s)-1]
}

func positiveLast(s []float64) float64 {
	if v := s[len(s)-1]; v > 0 {
		return v
	}
	return 0
}

func isFinite(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }

// RoundDigits rounds as Python round(v, digits) does.
func RoundDigits(v float64, digits int) float64 { return roundDigits(v, digits) }

func roundDigits(v float64, digits int) float64 {
	if !isFinite(v) {
		return v
	}
	out, _ := strconv.ParseFloat(strconv.FormatFloat(v, 'f', digits, 64), 64)
	return out
}
