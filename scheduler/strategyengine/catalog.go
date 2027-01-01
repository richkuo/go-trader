package strategyengine

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
)

const CatalogSchemaVersion = 1

const (
	KindOpen  = "open"
	KindClose = "close"
)

//go:embed catalog.json
var catalogJSON []byte

// CatalogJSON is the strategy catalog that this build carries. The caller must not change it.
func CatalogJSON() []byte { return catalogJSON }

// ExtraColumns names the frame columns, apart from the candles, that a strategy can read.
func ExtraColumns() []string { return []string{"close_b", "funding_rate"} }

type Params map[string]any

func (p Params) clone() Params {
	out := make(Params, len(p))
	for k, v := range p {
		out[k] = v
	}
	return out
}

type Variant struct {
	Description   *string `json:"description"`
	DefaultParams Params  `json:"default_params"`
}

type Entry struct {
	ID                string             `json:"id"`
	Kind              string             `json:"kind"`
	Description       string             `json:"description"`
	Platforms         []string           `json:"platforms"`
	DefaultParams     Params             `json:"default_params"`
	Constraints       []string           `json:"constraints"`
	Variants          map[string]Variant `json:"variants"`
	ShortEntries      *bool              `json:"short_entries"`
	Style             string             `json:"style"`
	EdgeStatus        string             `json:"edge_status"`
	ProductionRefused bool               `json:"production_refused"`
	ResearchOnly      bool               `json:"research_only"`
	OwnerRole         string             `json:"owner_role"`

	parsed []constraint
}

type constraint struct {
	expr, lhs, op, rhsName string
	rhsValue               float64
}

type Catalog struct {
	entries map[string]*Entry
}

var constraintRE = regexp.MustCompile(`^\s*([A-Za-z_][A-Za-z0-9_]*)\s*(<=|>=|<|>)\s*([A-Za-z_][A-Za-z0-9_]*|[-+]?\d+(?:\.\d+)?)\s*$`)

func parseConstraint(expr string) (constraint, error) {
	m := constraintRE.FindStringSubmatch(expr)
	if m == nil {
		return constraint{}, fmt.Errorf("unparseable parameter constraint %q", expr)
	}
	c := constraint{expr: expr, lhs: m[1], op: m[2]}
	if v, ok := pythonFloat(m[3]); ok {
		c.rhsValue = v
	} else {
		c.rhsName = m[3]
	}
	return c, nil
}

func parseCatalog(raw []byte) (*Catalog, error) {
	var doc struct {
		SchemaVersion int     `json:"schema_version"`
		Entries       []Entry `json:"entries"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("strategy catalog: invalid JSON: %w", err)
	}
	if doc.SchemaVersion != CatalogSchemaVersion {
		return nil, fmt.Errorf("strategy catalog: schema_version %d, want %d", doc.SchemaVersion, CatalogSchemaVersion)
	}
	c := &Catalog{entries: make(map[string]*Entry, len(doc.Entries))}
	for i := range doc.Entries {
		e := &doc.Entries[i]
		if e.ID == "" || (e.Kind != KindOpen && e.Kind != KindClose) {
			return nil, fmt.Errorf("strategy catalog: malformed entry %d (id %q, kind %q)", i, e.ID, e.Kind)
		}
		key := e.Kind + "/" + e.ID
		if c.entries[key] != nil {
			return nil, fmt.Errorf("strategy catalog: duplicate %s strategy %q", e.Kind, e.ID)
		}
		for _, expr := range e.Constraints {
			p, err := parseConstraint(expr)
			if err != nil {
				return nil, fmt.Errorf("strategy catalog: %s: %w", e.ID, err)
			}
			e.parsed = append(e.parsed, p)
		}
		c.entries[key] = e
	}
	return c, nil
}

var defaultCatalog = sync.OnceValues(func() (*Catalog, error) { return parseCatalog(catalogJSON) })

func DefaultCatalog() (*Catalog, error) { return defaultCatalog() }

func (c *Catalog) Names(kind string) []string {
	var out []string
	for _, e := range c.entries {
		if e.Kind == kind {
			out = append(out, e.ID)
		}
	}
	sort.Strings(out)
	return out
}

func (c *Catalog) Entry(kind, name string) (*Entry, error) {
	if e := c.entries[kind+"/"+name]; e != nil {
		return e, nil
	}
	return nil, fmt.Errorf("unknown %s strategy %q", kind, name)
}

func (e *Entry) SupportsPlatform(platform string) bool {
	for _, p := range e.Platforms {
		if p == platform {
			return true
		}
	}
	return false
}

func (e *Entry) Metadata(platform string) (string, Params, error) {
	if !e.SupportsPlatform(platform) {
		return "", nil, fmt.Errorf("%s: not registered for platform %q (registered: %s)", e.ID, platform, strings.Join(e.Platforms, ", "))
	}
	description, defaults := e.Description, e.DefaultParams.clone()
	variant := e.Variants[platform]
	if variant.Description != nil {
		description = *variant.Description
	}
	for k, v := range variant.DefaultParams {
		defaults[k] = v
	}
	return description, defaults, nil
}

// Resolve merges defaults, the platform variant and overrides, then checks the registry constraints only.
// The registry param_validator callbacks are Python code and are not in the catalog.
func (e *Entry) Resolve(platform string, overrides Params) (Params, error) {
	_, out, err := e.Metadata(platform)
	if err != nil {
		return nil, err
	}
	for k, v := range overrides {
		out[k] = v
	}
	if err := e.checkConstraints(out); err != nil {
		return nil, err
	}
	return out, nil
}

func (e *Entry) checkConstraints(p Params) error {
	for _, c := range e.parsed {
		a, ok := p[c.lhs]
		if !ok || a == nil {
			continue
		}
		var b any = c.rhsValue
		if c.rhsName != "" {
			if b = p[c.rhsName]; b == nil {
				continue
			}
		}
		x, okX := pythonFloat(a)
		y, okY := pythonFloat(b)
		detail := fmt.Sprintf("(%s=%v)", c.lhs, a)
		if c.rhsName != "" {
			detail = fmt.Sprintf("(%s=%v, %s=%v)", c.lhs, a, c.rhsName, b)
		}
		if !okX || !okY {
			return fmt.Errorf("%s: invalid parameters: constraint %q needs numeric values %s", e.ID, c.expr, detail)
		}
		if !compare(c.op, x, y) {
			return fmt.Errorf("%s: invalid parameters: constraint %q violated %s", e.ID, c.expr, detail)
		}
	}
	return nil
}

func compare(op string, a, b float64) bool {
	switch op {
	case "<":
		return a < b
	case "<=":
		return a <= b
	case ">":
		return a > b
	default:
		return a >= b
	}
}

var digitSeparatorRE = regexp.MustCompile(`(\d)_(\d)`)

// PythonFloat reads a value as Python float() does: numbers, booleans and numeric text.
func PythonFloat(v any) (float64, bool) { return pythonFloat(v) }

func pythonFloat(v any) (float64, bool) {
	if s, ok := v.(string); ok {
		return pythonFloatText(s)
	}
	switch r := reflect.ValueOf(v); r.Kind() {
	case reflect.Bool:
		if r.Bool() {
			return 1, true
		}
		return 0, true
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return float64(r.Int()), true
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return float64(r.Uint()), true
	case reflect.Float32, reflect.Float64:
		return r.Float(), true
	case reflect.String:
		return pythonFloatText(r.String())
	}
	return 0, false
}

func pythonFloatText(s string) (float64, bool) {
	s = strings.TrimSpace(s)
	if strings.ContainsAny(s, "xXpP") {
		return 0, false
	}
	for digitSeparatorRE.MatchString(s) {
		s = digitSeparatorRE.ReplaceAllString(s, "$1$2")
	}
	if strings.Contains(s, "_") {
		return 0, false
	}
	f, err := strconv.ParseFloat(s, 64)
	return f, err == nil || errors.Is(err, strconv.ErrRange)
}
