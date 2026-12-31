package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"reflect"
	"regexp"
	"strings"
)

const (
	engineComparisonTolerance = 1e-9
	engineValueTextLimit      = 200
)

type engineRawOutput struct {
	Stdout  []byte
	SlotID  string
	Regimes map[string]json.RawMessage
}

type engineRegimeText struct{ json.RawMessage }

func (o engineRawOutput) document() (json.RawMessage, error) {
	if len(o.Stdout) == 0 {
		return nil, errors.New("the raw output of the Python check was not kept")
	}
	if o.SlotID == "" {
		return json.RawMessage(o.Stdout), nil
	}
	var envelope struct {
		Results []json.RawMessage `json:"results"`
	}
	if err := json.Unmarshal(o.Stdout, &envelope); err != nil {
		return nil, err
	}
	for _, slot := range envelope.Results {
		var owner struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(slot, &owner) == nil && strings.TrimSpace(owner.ID) == o.SlotID {
			return slot, nil
		}
	}
	return nil, fmt.Errorf("the batch output holds no slot for %s", o.SlotID)
}

type engineFieldDifference struct {
	Field  string `json:"field"`
	Python string `json:"python"`
	Go     string `json:"go"`
}

type engineUndecodedValue struct{}

func engineValueText(v any) string {
	if _, lost := v.(engineUndecodedValue); lost {
		return "not decoded"
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	if len(raw) > engineValueTextLimit {
		raw = append(raw[:engineValueTextLimit:engineValueTextLimit], "..."...)
	}
	return string(raw)
}

var (
	engineRegimePayloadType  = reflect.TypeFor[RegimePayload]()
	engineRegimeTextType     = reflect.TypeFor[engineRegimeText]()
	engineRegimeSnapshotType = reflect.TypeFor[RegimeSnapshot]()
	engineRegimeWindowsType  = reflect.TypeFor[map[string]RegimeSnapshot]()
	engineRawMessageType     = reflect.TypeFor[json.RawMessage]()
	engineRestingFillType    = reflect.TypeFor[restingEvidence]()
	engineNumberType         = reflect.TypeFor[json.Number]()
)

func engineWireType(t reflect.Type, value any) reflect.Type {
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch t {
	case engineRawMessageType:
		return engineRestingFillType
	case engineRegimePayloadType, engineRegimeTextType:
		if fields, ok := value.(map[string]any); ok {
			if _, single := fields["regime"].(string); single {
				return engineRegimeSnapshotType
			}
		}
		return engineRegimeWindowsType
	}
	return t
}

func engineMemberType(t reflect.Type, name string) reflect.Type {
	if t == nil {
		return nil
	}
	switch t.Kind() {
	case reflect.Pointer:
		return engineMemberType(t.Elem(), name)
	case reflect.Map, reflect.Slice, reflect.Array:
		return t.Elem()
	case reflect.Struct:
		for i := range t.NumField() {
			field := t.Field(i)
			tag, _, _ := strings.Cut(field.Tag.Get("json"), ",")
			if field.Anonymous && tag == "" {
				if member := engineMemberType(field.Type, name); member != nil {
					return member
				}
				continue
			}
			if tag == name || tag == "" && field.Name == name {
				return field.Type
			}
		}
	}
	return nil
}

func engineIntegerType(t reflect.Type) bool {
	return t != nil && t != engineNumberType && t.Kind() >= reflect.Int && t.Kind() <= reflect.Uint64
}

func engineSameNumber(t reflect.Type, python, engine json.Number) bool {
	if python == engine {
		return true
	}
	if engineIntegerType(t) {
		p, pok := new(big.Rat).SetString(python.String())
		g, gok := new(big.Rat).SetString(engine.String())
		return pok && gok && p.Cmp(g) == 0
	}
	p, perr := python.Float64()
	g, gerr := engine.Float64()
	return perr == nil && gerr == nil && (p == g || math.Abs(p-g) <= engineComparisonTolerance*math.Max(math.Abs(p), math.Abs(g)))
}

func walkEngineDifferences(path string, t reflect.Type, python, engine any, add func(field string, python, engine any)) {
	typed := python
	if typed == nil {
		typed = engine
	}
	t = engineWireType(t, typed)
	switch p := python.(type) {
	case map[string]any:
		if g, ok := engine.(map[string]any); ok {
			keys := make(map[string]bool, len(p))
			for k := range p {
				keys[k] = true
			}
			for k := range g {
				keys[k] = true
			}
			for _, k := range sortedStringKeys(keys) {
				walkEngineDifferences(strings.TrimPrefix(path+"."+k, "."), engineMemberType(t, k), p[k], g[k], add)
			}
			return
		}
	case []any:
		if g, ok := engine.([]any); ok && len(g) == len(p) {
			for i := range p {
				walkEngineDifferences(fmt.Sprintf("%s[%d]", path, i), engineMemberType(t, ""), p[i], g[i], add)
			}
			return
		}
	case json.Number:
		if g, ok := engine.(json.Number); ok && engineSameNumber(t, p, g) {
			return
		}
	}
	if !reflect.DeepEqual(python, engine) {
		add(path, python, engine)
	}
}

func engineEmptyValue(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case bool:
		return !x
	case string:
		return x == ""
	case json.Number:
		f, err := x.Float64()
		return err == nil && f == 0
	case []any:
		return len(x) == 0
	case map[string]any:
		return len(x) == 0
	}
	return false
}

func walkUndecodedValues(path string, raw, kept, engine any, add func(field string, python, engine any)) {
	lost := func() {
		switch {
		case engineEmptyValue(raw) || reflect.DeepEqual(raw, engine):
		case engine == nil:
			add(path, raw, engineUndecodedValue{})
		default:
			add(path, raw, engine)
		}
	}
	switch r := raw.(type) {
	case map[string]any:
		k, ok := kept.(map[string]any)
		if !ok {
			lost()
			return
		}
		g, _ := engine.(map[string]any)
		for _, name := range sortedStringKeys(r) {
			walkUndecodedValues(strings.TrimPrefix(path+"."+name, "."), r[name], k[name], g[name], add)
		}
	case []any:
		k, ok := kept.([]any)
		if !ok || len(k) != len(r) {
			lost()
			return
		}
		for i := range r {
			walkUndecodedValues(fmt.Sprintf("%s[%d]", path, i), r[i], k[i], nil, add)
		}
	case json.Number:
		k, ok := kept.(json.Number)
		want, wantErr := r.Float64()
		got, gotErr := k.Float64()
		if !ok || wantErr != nil || gotErr != nil || want != got {
			lost()
		}
	default:
		if !reflect.DeepEqual(raw, kept) {
			lost()
		}
	}
}

func decodeEngineDocument(raw []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var out map[string]any
	return out, dec.Decode(&out)
}

func engineDocument(v any) (map[string]any, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return decodeEngineDocument(raw)
}

func engineDocumentDifferences(python, engine any) ([]engineFieldDifference, error) {
	p, err := engineDocument(python)
	if err != nil {
		return nil, err
	}
	g, err := engineDocument(engine)
	if err != nil {
		return nil, err
	}
	var out []engineFieldDifference
	walkEngineDifferences("", reflect.TypeOf(python), p, g, appendEngineDifference(&out))
	return out, nil
}

func appendEngineDifference(out *[]engineFieldDifference) func(field string, python, engine any) {
	return func(field string, python, engine any) {
		*out = append(*out, engineFieldDifference{Field: field, Python: engineValueText(python), Go: engineValueText(engine)})
	}
}

func stripEngineEnvelope(doc map[string]any) {
	for _, field := range []string{"timestamp", "id", "close_gate_input"} {
		delete(doc, field)
	}
}

type engineResult interface{ engineRaw() engineRawOutput }

func (r *HyperliquidResult) engineRaw() engineRawOutput { return r.raw }

func (r *SpotResult) engineRaw() engineRawOutput { return r.raw }

func compareEngineResults(raw json.RawMessage, engine engineResult) ([]engineFieldDifference, error) {
	resultType := reflect.TypeOf(engine).Elem()
	python := reflect.New(resultType).Interface()
	if err := json.Unmarshal(raw, python); err != nil {
		return nil, err
	}
	received, err := decodeEngineDocument(raw)
	if err != nil {
		return nil, err
	}
	kept, err := engineDocument(python)
	if err != nil {
		return nil, err
	}
	decided, err := engineDocument(engine)
	if err != nil {
		return nil, err
	}
	stripEngineEnvelope(received)
	stripEngineEnvelope(kept)
	stripEngineEnvelope(decided)
	var out []engineFieldDifference
	add := appendEngineDifference(&out)
	walkEngineDifferences("", resultType, kept, decided, add)
	regimes, err := engineDocument(engine.engineRaw().Regimes)
	if err != nil {
		return nil, err
	}
	walkUndecodedValues("", received, kept, regimes, add)
	return out, nil
}

type regimeBundleComparison struct {
	Regime  engineRegimeText
	Views   map[string]RegimeBundleViews
	BarTime string
	History *regimeBundleHistory
}

var regimeInputAge = regexp.MustCompile(`cutoff is \d+ ms old`)

func comparableRegimeBundle(b *RegimeBundle) regimeBundleComparison {
	history := b.History
	if history != nil {
		h := *history
		h.Gap = regimeInputAge.ReplaceAllString(h.Gap, "cutoff is old")
		history = &h
	}
	return regimeBundleComparison{engineRegimeText{json.RawMessage(b.RawRegimeJSON)}, b.Views, b.BarTime, history}
}
