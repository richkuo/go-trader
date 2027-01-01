package main

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"

	"trading-scheduler/strategyengine"
)

const (
	strategyCatalogSchemaVersion = 1

	catalogRoleScalarOpen      = "scalar_open"
	catalogRoleQuoteCapability = "quote_capability"
	catalogRoleNativeClose     = "native_close"
)

type catalogPaperExecution struct {
	Status      string          `json:"status"`
	Route       json.RawMessage `json:"route"`
	Requires    []string        `json:"requires"`
	Reason      string          `json:"reason"`
	TrackingURL string          `json:"tracking_url"`
}

type catalogEntry struct {
	ID                string                 `json:"id"`
	Description       string                 `json:"description"`
	Kind              string                 `json:"kind"`
	Role              string                 `json:"role"`
	Platforms         []string               `json:"platforms"`
	Style             string                 `json:"style"`
	DefaultParams     map[string]interface{} `json:"default_params"`
	EdgeStatus        string                 `json:"edge_status"`
	ProductionRefused bool                   `json:"production_refused"`
	ResearchOnly      bool                   `json:"research_only"`
	OwnerRole         string                 `json:"owner_role"`
	LiveExecution     string                 `json:"live_execution"`
	PaperExecution    catalogPaperExecution  `json:"paper_execution"`
}

type strategyCatalogDoc struct {
	SchemaVersion int            `json:"schema_version"`
	Entries       []catalogEntry `json:"entries"`
	Error         string         `json:"error"`
}

func decodeStrategyCatalog(raw []byte) ([]catalogEntry, error) {
	var doc strategyCatalogDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("strategy catalog: invalid JSON: %w", err)
	}
	if doc.Error != "" {
		return nil, fmt.Errorf("strategy catalog: %s", doc.Error)
	}
	if doc.SchemaVersion != strategyCatalogSchemaVersion {
		return nil, fmt.Errorf("strategy catalog: schema_version %d, want %d", doc.SchemaVersion, strategyCatalogSchemaVersion)
	}
	for _, e := range doc.Entries {
		if strings.TrimSpace(e.ID) == "" || (e.Kind != "open" && e.Kind != "close") {
			return nil, fmt.Errorf("strategy catalog: malformed entry %+v", e)
		}
	}
	return doc.Entries, nil
}

func catalogEntriesOfKind(entries []catalogEntry, kind string) []catalogEntry {
	var out []catalogEntry
	for _, e := range entries {
		if e.Kind == kind {
			out = append(out, e)
		}
	}
	return out
}

func fetchStrategyCatalog(kind string) ([]catalogEntry, error) {
	all, err := decodeStrategyCatalog(strategyengine.CatalogJSON())
	if err != nil {
		return nil, err
	}
	entries := catalogEntriesOfKind(all, kind)
	switch kind {
	case strategyengine.KindOpen:
		if _, err := newOpenStrategyCatalog(entries); err != nil {
			return nil, err
		}
	case strategyengine.KindClose:
		if err := validateCloseCatalogEntries(entries); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("strategy catalog: unknown kind %q", kind)
	}
	return entries, nil
}

func validateCloseCatalogEntries(entries []catalogEntry) error {
	seen := make(map[string]bool, len(entries))
	for i, e := range entries {
		if strings.TrimSpace(e.ID) == "" || strings.TrimSpace(e.ID) != e.ID {
			return fmt.Errorf("strategy catalog: close entry %d has a malformed id %q", i, e.ID)
		}
		if seen[e.ID] {
			return fmt.Errorf("strategy catalog: duplicate close entry %q", e.ID)
		}
		seen[e.ID] = true
		if len(e.Platforms) == 0 {
			return fmt.Errorf("strategy catalog: close entry %q has no platform tags", e.ID)
		}
	}
	return nil
}

func (e catalogEntry) registeredFor(platform string) bool {
	for _, p := range e.Platforms {
		if p == platform {
			return true
		}
	}
	return false
}

func (e catalogEntry) labels() []string {
	var out []string
	if e.EdgeStatus == edgeStatusNoEdge {
		out = append(out, "no_edge")
	}
	if e.ProductionRefused || e.ResearchOnly {
		out = append(out, "research-only")
	}
	if e.LiveExecution == "refused" {
		out = append(out, "live refused")
	}
	if e.OwnerRole == "quote_coordinator" {
		out = append(out, "quote-owned")
	}
	if e.PaperExecution.Status == "held" {
		out = append(out, "engine held")
	}
	if e.PaperExecution.Status == "refused" {
		out = append(out, "paper refused")
	}
	return out
}

func catalogStratDefs(entries []catalogEntry, platform string, keep func(catalogEntry) bool) []stratDef {
	var out []stratDef
	for _, e := range entries {
		if e.Kind != "open" || !e.registeredFor(platform) || !keep(e) {
			continue
		}
		out = append(out, stratDef{ID: e.ID, ShortName: deriveShortName(e.ID)})
	}
	return out
}

func catalogCloseEntries(entries []catalogEntry) []closeRegistryEntry {
	var out []closeRegistryEntry
	for _, e := range entries {
		if e.Kind != "close" {
			continue
		}
		out = append(out, closeRegistryEntry{
			Name:          e.ID,
			Description:   e.Description,
			DefaultParams: e.DefaultParams,
			Platforms:     append([]string(nil), e.Platforms...),
			Role:          e.Role,
			OwnerRole:     e.OwnerRole,
			Labels:        e.labels(),
			HoldReason:    e.PaperExecution.Reason,
			TrackingURL:   e.PaperExecution.TrackingURL,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

var openStrategyStyles = map[string]bool{
	"mean_reversion": true,
	"trend":          true,
	"other":          true,
}

func openStrategyStyleNames() []string {
	names := make([]string, 0, len(openStrategyStyles))
	for name := range openStrategyStyles {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

type openCatalogEntry struct {
	Style   string
	Spot    bool
	Futures bool
}

type openStrategyCatalog struct {
	entries map[string]openCatalogEntry
}

func (c *openStrategyCatalog) futuresStyles() map[string]string {
	out := make(map[string]string, len(c.entries))
	for id, e := range c.entries {
		if e.Futures {
			out[id] = e.Style
		}
	}
	return out
}

func (c *openStrategyCatalog) styleFor(platformTag, id string) (string, bool) {
	if c == nil {
		return "", false
	}
	e, ok := c.entries[id]
	if !ok {
		return "", false
	}
	switch platformTag {
	case "spot":
		return e.Style, e.Spot
	case "futures":
		return e.Style, e.Futures
	}
	return "", false
}

var embeddedOpenStrategyCatalog = sync.OnceValues(func() (*openStrategyCatalog, error) {
	return decodeOpenStrategyCatalog(strategyengine.CatalogJSON())
})

func fetchOpenStrategyCatalog() (*openStrategyCatalog, error) { return embeddedOpenStrategyCatalog() }

func fetchFuturesOpenStyles() (map[string]string, error) {
	cat, err := fetchOpenStrategyCatalog()
	if err != nil {
		return nil, err
	}
	return cat.futuresStyles(), nil
}

func decodeOpenStrategyCatalog(raw []byte) (*openStrategyCatalog, error) {
	entries, err := decodeStrategyCatalog(raw)
	if err != nil {
		return nil, err
	}
	return newOpenStrategyCatalog(catalogEntriesOfKind(entries, strategyengine.KindOpen))
}

func newOpenStrategyCatalog(entries []catalogEntry) (*openStrategyCatalog, error) {
	if len(entries) == 0 {
		return nil, fmt.Errorf("strategy catalog: no open entries")
	}
	out := &openStrategyCatalog{entries: make(map[string]openCatalogEntry, len(entries))}
	for i, e := range entries {
		id := e.ID
		if strings.TrimSpace(id) == "" || strings.TrimSpace(id) != id {
			return nil, fmt.Errorf("strategy catalog: open entry %d has a malformed id %q", i, id)
		}
		if _, dup := out.entries[id]; dup {
			return nil, fmt.Errorf("strategy catalog: duplicate open entry %q", id)
		}
		if len(e.Platforms) == 0 {
			return nil, fmt.Errorf("strategy catalog: open entry %q has no platform tags", id)
		}
		entry := openCatalogEntry{Style: e.Style}
		platformSeen := map[string]bool{}
		for _, p := range e.Platforms {
			if p != "spot" && p != "futures" {
				return nil, fmt.Errorf("strategy catalog: open entry %q has unknown platform tag %q", id, p)
			}
			if platformSeen[p] {
				return nil, fmt.Errorf("strategy catalog: open entry %q repeats platform tag %q", id, p)
			}
			platformSeen[p] = true
			if p == "futures" {
				entry.Futures = true
			} else {
				entry.Spot = true
			}
		}
		if !openStrategyStyles[e.Style] {
			return nil, fmt.Errorf("strategy catalog: open entry %q has style %q (want one of %s)", id, e.Style, strings.Join(openStrategyStyleNames(), ", "))
		}
		out.entries[id] = entry
	}
	return out, nil
}
