package strategyengine

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"math"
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

type Params map[string]any

func (p Params) clone() Params {
	out := make(Params, len(p))
	for k, v := range p {
		out[k] = v
	}
	return out
}

type Variant struct {
	Description   string `json:"description"`
	DefaultParams Params `json:"default_params"`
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
	if v, err := strconv.ParseFloat(m[3], 64); err == nil && !isIdentifierStart(m[3]) {
		c.rhsValue = v
	} else {
		c.rhsName = m[3]
	}
	return c, nil
}

func isIdentifierStart(s string) bool {
	b := s[0]
	return b == '_' || (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z')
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

func (e *Entry) Resolve(platform string, overrides Params) (Params, error) {
	if !e.SupportsPlatform(platform) {
		return nil, fmt.Errorf("%s: not registered for platform %q (registered: %s)", e.ID, platform, strings.Join(e.Platforms, ", "))
	}
	out := e.DefaultParams.clone()
	for k, v := range e.Variants[platform].DefaultParams {
		out[k] = v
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

func pythonFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case float32:
		return float64(x), true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	case string:
		s := strings.TrimSpace(x)
		switch strings.ToLower(strings.TrimLeft(s, "+-")) {
		case "nan":
			return math.NaN(), true
		case "inf", "infinity":
			if strings.HasPrefix(s, "-") {
				return math.Inf(-1), true
			}
			return math.Inf(1), true
		}
		if strings.ContainsAny(s, "xXpP") {
			return 0, false
		}
		f, err := strconv.ParseFloat(s, 64)
		return f, err == nil
	}
	return 0, false
}
