package main

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

const defaultDirectionalCertPath = "backtest/research/regime_directional_certifications.json"

type DirectionalCertEntry struct {
	Asset       string            `json:"asset"`
	Timeframe   string            `json:"timeframe"`
	Classifier  string            `json:"classifier"`
	GeneratedAt time.Time         `json:"generated_at,omitempty"`
	ExpiresAt   *time.Time        `json:"expires_at,omitempty"`
	States      map[string]string `json:"states"`
	Window      *RegimeWindowSpec `json:"window,omitempty"`
}

type directionalCertCell struct {
	Asset         string
	Timeframe     string
	Classifier    string
	Window        string
	RequireWindow bool
}

func (c directionalCertCell) key() string {
	return certKey(c.Asset, c.Timeframe, c.Classifier)
}

func (c directionalCertCell) String() string {
	cell := fmt.Sprintf("(%s,%s,%s)", c.Asset, c.Timeframe, c.Classifier)
	if c.RequireWindow {
		cell += " window=" + c.Window
	}
	return cell
}

func directionalCertWindowJSON(spec RegimeWindowSpec, rc *RegimeConfig) string {
	if spec.hasSpan() {
		return ""
	}
	resolved := spec.resolvedForEmit(rc)
	if resolved.effectiveClassifier() == regimeClassifierComposite {
		resolved.ADXThreshold = 0
	}
	blob, err := json.Marshal(resolved)
	if err != nil {
		return ""
	}
	return string(blob)
}

type DirectionalCertSet struct {
	SchemaVersion  int                    `json:"schema_version"`
	GeneratedAt    time.Time              `json:"generated_at,omitempty"`
	Generator      string                 `json:"generator,omitempty"`
	SourceEvidence string                 `json:"source_evidence,omitempty"`
	Criteria       map[string]interface{} `json:"criteria,omitempty"`
	DefaultTTLDays int                    `json:"default_ttl_days,omitempty"`
	Entries        []DirectionalCertEntry `json:"certified"`

	byKey map[string][]DirectionalCertEntry
}

type DirectionalCertStatus int

const (
	CertNever DirectionalCertStatus = iota
	CertActive
	CertExpired
)

func (s DirectionalCertStatus) String() string {
	switch s {
	case CertActive:
		return "certified"
	case CertExpired:
		return "expired"
	default:
		return "uncertified"
	}
}

func emptyDirectionalCertSet() *DirectionalCertSet {
	return &DirectionalCertSet{SchemaVersion: 1, byKey: map[string][]DirectionalCertEntry{}}
}

func normalizeCertAsset(symbol string) string {
	s := strings.ToUpper(strings.TrimSpace(symbol))
	if s == "" {
		return ""
	}
	for _, sep := range []string{"/", ":", "-", "_"} {
		if i := strings.Index(s, sep); i > 0 {
			s = s[:i]
			break
		}
	}
	return s
}

func certKey(asset, timeframe, classifier string) string {
	return normalizeCertAsset(asset) + "|" + strings.TrimSpace(timeframe) + "|" + strings.TrimSpace(strings.ToLower(classifier))
}

func (s *DirectionalCertSet) buildIndex() {
	s.byKey = make(map[string][]DirectionalCertEntry, len(s.Entries))
	for _, e := range s.Entries {
		key := certKey(e.Asset, e.Timeframe, e.Classifier)
		s.byKey[key] = append(s.byKey[key], e)
	}
}

type certEntryMatch int

const (
	certMatchNone certEntryMatch = iota
	certMatchExact
	certMatchLegacy
	certMatchOther
)

func (s *DirectionalCertSet) entryMatch(cell directionalCertCell) (DirectionalCertEntry, certEntryMatch) {
	if s == nil {
		return DirectionalCertEntry{}, certMatchNone
	}
	var match, legacy, other *DirectionalCertEntry
	entries := s.byKey[cell.key()]
	for i := range entries {
		e := entries[i]
		if e.Window != nil {
			if cell.Window != "" && directionalCertWindowJSON(*e.Window, nil) == cell.Window {
				match = &e
			} else {
				other = &e
			}
			continue
		}
		legacy = &e
	}
	switch {
	case match != nil:
		return *match, certMatchExact
	case cell.RequireWindow:
		return DirectionalCertEntry{}, certMatchNone
	case legacy != nil:
		return *legacy, certMatchLegacy
	case other != nil:
		return *other, certMatchOther
	}
	return DirectionalCertEntry{}, certMatchNone
}

func (s *DirectionalCertSet) entryFor(cell directionalCertCell) (DirectionalCertEntry, bool) {
	entry, match := s.entryMatch(cell)
	return entry, match != certMatchNone
}

func directionalCertOtherWindowNote(cell directionalCertCell, entry DirectionalCertEntry, match certEntryMatch) string {
	if match != certMatchOther || entry.Window == nil {
		return ""
	}
	recorded := directionalCertWindowJSON(*entry.Window, nil)
	configured := cell.Window
	if recorded == "" || configured == "" || recorded == configured {
		return ""
	}
	return fmt.Sprintf("certified on window %s, configured window %s", recorded, configured)
}

func parseDirectionalCertSet(data []byte) (*DirectionalCertSet, error) {
	var s DirectionalCertSet
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return nil, fmt.Errorf("regime_directional_certifications: %w", err)
	}
	if s.SchemaVersion != 1 {
		return nil, fmt.Errorf("regime_directional_certifications: unsupported schema_version %d (want 1)", s.SchemaVersion)
	}
	for i, e := range s.Entries {
		if normalizeCertAsset(e.Asset) == "" || strings.TrimSpace(e.Timeframe) == "" || strings.TrimSpace(e.Classifier) == "" {
			return nil, fmt.Errorf("regime_directional_certifications: certified[%d] missing asset/timeframe/classifier", i)
		}
		if e.Window != nil {
			if e.Window.hasSpan() || e.Window.Period < 2 {
				return nil, fmt.Errorf("regime_directional_certifications: certified[%d].window must name a resolved period >= 2", i)
			}
			if e.Window.effectiveClassifier() != strings.TrimSpace(strings.ToLower(e.Classifier)) {
				return nil, fmt.Errorf("regime_directional_certifications: certified[%d].window classifier %q does not match classifier %q", i, e.Window.effectiveClassifier(), e.Classifier)
			}
		}
		for label, dir := range e.States {
			switch dir {
			case DirectionLong, DirectionShort:
			default:
				return nil, fmt.Errorf("regime_directional_certifications: certified[%d].states[%q] must be %q or %q (got %q)",
					i, label, DirectionLong, DirectionShort, dir)
			}
		}
	}
	s.buildIndex()
	return &s, nil
}

func LoadDirectionalCertSet(path string) (*DirectionalCertSet, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return emptyDirectionalCertSet(), nil
		}
		return nil, err
	}
	return parseDirectionalCertSet(data)
}

func LoadDirectionalCertSetFailClosed(path string, warnf func(string, ...interface{})) *DirectionalCertSet {
	set, err := LoadDirectionalCertSet(path)
	if err != nil {
		if warnf != nil {
			warnf("[CRITICAL] directional certification artifact %q failed to load (%v) — failing closed: all regime_directional_policy strategies run DEFAULT-OFF (base direction)", path, err)
		}
		return emptyDirectionalCertSet()
	}
	return set
}

func directionalCertPath() string {
	if p := strings.TrimSpace(os.Getenv("GO_TRADER_DIRECTIONAL_CERT_PATH")); p != "" {
		return p
	}
	return defaultDirectionalCertPath
}

func legacyDirectionalCertCell(asset, timeframe, classifier string) directionalCertCell {
	return directionalCertCell{Asset: asset, Timeframe: timeframe, Classifier: classifier}
}

func (s *DirectionalCertSet) Status(asset, timeframe, classifier string, now time.Time) DirectionalCertStatus {
	return s.CellStatus(legacyDirectionalCertCell(asset, timeframe, classifier), now)
}

func (s *DirectionalCertSet) CellStatus(cell directionalCertCell, now time.Time) DirectionalCertStatus {
	if s == nil {
		return CertNever
	}
	entry, ok := s.entryFor(cell)
	if !ok {
		return CertNever
	}
	if entry.ExpiresAt != nil && !now.Before(*entry.ExpiresAt) {
		return CertExpired
	}
	return CertActive
}

func (s *DirectionalCertSet) Certified(asset, timeframe, classifier string, now time.Time) (states map[string]string, ok bool) {
	return s.CellCertified(legacyDirectionalCertCell(asset, timeframe, classifier), now)
}

func (s *DirectionalCertSet) CellCertified(cell directionalCertCell, now time.Time) (states map[string]string, ok bool) {
	if s == nil {
		return nil, false
	}
	entry, found := s.entryFor(cell)
	if !found {
		return nil, false
	}
	if entry.ExpiresAt != nil && !now.Before(*entry.ExpiresAt) {
		return nil, false
	}
	return entry.States, true
}

var (
	directionalCertMu    sync.RWMutex
	directionalCertStore = emptyDirectionalCertSet()
)

func setDirectionalCertStore(s *DirectionalCertSet) {
	if s == nil {
		s = emptyDirectionalCertSet()
	}
	directionalCertMu.Lock()
	directionalCertStore = s
	directionalCertMu.Unlock()
}

func getDirectionalCertStore() *DirectionalCertSet {
	directionalCertMu.RLock()
	defer directionalCertMu.RUnlock()
	return directionalCertStore
}

func directionalCertIdentity(sc StrategyConfig, rc *RegimeConfig) (asset, timeframe, classifier string, ok bool) {
	symbol, tf := strategyRegimeSymbolTimeframe(sc.Args, rc)
	if symbol == "" || tf == "" {
		return "", "", "", false
	}
	window := resolveStrategyRegimeWindow(sc, "directional", rc)
	classifier = regimeClassifierForWindow(rc, window)
	return normalizeCertAsset(symbol), tf, classifier, true
}

func directionalCertCellFor(sc StrategyConfig, rc *RegimeConfig) (directionalCertCell, bool) {
	asset, tf, classifier, ok := directionalCertIdentity(sc, rc)
	if !ok {
		return directionalCertCell{}, false
	}
	cell := directionalCertCell{Asset: asset, Timeframe: tf, Classifier: classifier}
	window := resolveStrategyRegimeWindow(sc, "directional", rc)
	spec, exists := regimeWindowSpec(rc, window)
	if !exists {
		return cell, true
	}
	cell.RequireWindow = spec.hasSpan()
	resolved := regimeConfigForStrategy(sc, rc)
	if rspec, ok := regimeWindowSpec(resolved, window); ok {
		cell.Window = directionalCertWindowJSON(rspec, resolved)
	}
	return cell, true
}

func strategyDirectionalCertified(sc StrategyConfig, rc *RegimeConfig, now time.Time) (states map[string]string, ok bool) {
	cell, idOK := directionalCertCellFor(sc, rc)
	if !idOK {
		return nil, false
	}
	return getDirectionalCertStore().CellCertified(cell, now)
}

func stampDirectionCertifiedAtOpenIfOpened(s *StrategyState, symbol string, opened bool, sc StrategyConfig, rc *RegimeConfig) {
	if s == nil || !opened {
		return
	}
	pos, ok := s.Positions[symbol]
	if !ok || pos == nil {
		return
	}
	if !sc.RegimeDirectionalPolicy.IsConfigured() {
		pos.DirectionCertifiedAtOpen = false
		pos.DirectionCertifiedStatesAtOpen = nil
		return
	}
	states, certified := strategyDirectionalCertified(sc, rc, time.Now().UTC())
	pos.DirectionCertifiedAtOpen = certified
	pos.DirectionCertifiedStatesAtOpen = cloneStringMap(states)
}

func strategyDirectionalCertStatus(sc StrategyConfig, rc *RegimeConfig, now time.Time) DirectionalCertStatus {
	cell, idOK := directionalCertCellFor(sc, rc)
	if !idOK {
		return CertNever
	}
	return getDirectionalCertStore().CellStatus(cell, now)
}

func directionalCertStartupSummary(cfg *Config) []string {
	if cfg == nil {
		return nil
	}
	now := time.Now().UTC()
	store := getDirectionalCertStore()
	var out []string
	for _, sc := range cfg.Strategies {
		if !sc.RegimeDirectionalPolicy.IsConfigured() {
			continue
		}
		certCell, idOK := directionalCertCellFor(sc, cfg.Regime)
		if !idOK {
			out = append(out, fmt.Sprintf("[#1085] %s: regime_directional_policy configured but symbol/timeframe unresolvable — policy inert (base direction)", sc.ID))
			continue
		}
		cell := certCell.String()
		switch store.CellStatus(certCell, now) {
		case CertActive:
			entry, match := store.entryMatch(certCell)
			line := fmt.Sprintf("[#1085] %s: regime_directional_policy CERTIFIED for %s — directional selection ACTIVE", sc.ID, cell)
			if note := directionalCertOtherWindowNote(certCell, entry, match); note != "" {
				line += "; " + note
			}
			if mm := directionalCertSignMismatches(sc, entry.States); len(mm) > 0 {
				line += fmt.Sprintf("; [WARN] config contradicts certified evidence — these states resolve to BASE direction (the configured side is NOT traded): %s", strings.Join(mm, ", "))
			}
			out = append(out, line)
		case CertExpired:
			out = append(out, fmt.Sprintf("[#1085] %s: regime_directional_policy certification EXPIRED for %s — DEFAULT-OFF for new entries (base direction); open positions ride under their open stamp. Re-run regime_1076_certify.py to refresh.", sc.ID, cell))
		default:
			out = append(out, fmt.Sprintf("[#1085] %s: regime_directional_policy DEFAULT-OFF — no certified directional edge for %s (#1076 negative result); resolves to base direction. Use the regime for ATR-scaled SL/TP sizing (#1078); disable from flat.", sc.ID, cell))
		}
	}
	return out
}

func directionalCertInspectStatus(sc StrategyConfig, cfg *Config) (status, cell string) {
	var rc *RegimeConfig
	if cfg != nil {
		rc = cfg.Regime
	}
	certCell, ok := directionalCertCellFor(sc, rc)
	if !ok {
		return "unresolvable (policy inert → base direction)", "(no symbol/timeframe)"
	}
	store := getDirectionalCertStore()
	st := store.CellStatus(certCell, time.Now().UTC())
	cell = certCell.String()
	switch st {
	case CertActive:
		status := "certified — directional selection ACTIVE"
		entry, match := store.entryMatch(certCell)
		if note := directionalCertOtherWindowNote(certCell, entry, match); note != "" {
			status += "; " + note
		}
		return status, cell
	case CertExpired:
		return "expired — DEFAULT-OFF for new entries (base direction); open positions ride their open stamp", cell
	default:
		return "uncertified — DEFAULT-OFF (base direction; #1076 negative result)", cell
	}
}

func directionalCertSignMismatches(sc StrategyConfig, certStates map[string]string) []string {
	if sc.RegimeDirectionalPolicy == nil || len(certStates) == 0 {
		return nil
	}
	var out []string
	for label, certDir := range certStates {
		entry, ok := sc.RegimeDirectionalPolicy.Resolve(label)
		if !ok {
			continue
		}
		if entry.Direction == DirectionBoth {
			continue
		}
		if entry.Direction != certDir {
			out = append(out, fmt.Sprintf("%s: config=%s certified=%s", label, entry.Direction, certDir))
		}
	}
	sort.Strings(out)
	return out
}

func directionalCertStartupLinesNeedingOwnerDM(lines []string) []string {
	var out []string
	for _, line := range lines {
		if strings.Contains(line, "DEFAULT-OFF") ||
			strings.Contains(line, "EXPIRED") ||
			strings.Contains(line, "policy inert") ||
			len(regimeSideStartupLinesNeedingOwnerDM([]string{line})) > 0 {
			out = append(out, line)
		}
	}
	return out
}

func directionalCertOwnerDMSnapshot(lines []string) string {
	filtered := directionalCertStartupLinesNeedingOwnerDM(lines)
	if len(filtered) == 0 {
		return ""
	}
	cp := append([]string(nil), filtered...)
	sort.Strings(cp)
	return strings.Join(cp, "\n")
}

var (
	directionalCertOwnerDMMu       sync.Mutex
	directionalCertOwnerDMLastSnap string
)

func notifyDirectionalCertStartupSummary(notifier *MultiNotifier, lines []string) {
	if notifier == nil || !notifier.HasOwner() {
		return
	}
	filtered := directionalCertStartupLinesNeedingOwnerDM(lines)
	snap := directionalCertOwnerDMSnapshot(lines)
	directionalCertOwnerDMMu.Lock()
	if snap == directionalCertOwnerDMLastSnap {
		directionalCertOwnerDMMu.Unlock()
		return
	}
	prevSnap := directionalCertOwnerDMLastSnap
	directionalCertOwnerDMLastSnap = snap
	directionalCertOwnerDMMu.Unlock()

	if snap == "" {
		return
	}
	toSend := filtered
	if prevSnap != "" {
		prevSet := make(map[string]struct{}, strings.Count(prevSnap, "\n")+1)
		for _, line := range strings.Split(prevSnap, "\n") {
			prevSet[line] = struct{}{}
		}
		toSend = nil
		for _, line := range filtered {
			if _, seen := prevSet[line]; !seen {
				toSend = append(toSend, line)
			}
		}
	}
	for _, line := range toSend {
		notifier.SendOwnerDM("[state] " + line)
	}
}

func directionalCertOperatorNotes(strategies []StrategyConfig, rc *RegimeConfig) string {
	if len(strategies) == 0 {
		return ""
	}
	now := time.Now().UTC()
	cfg := &Config{Regime: rc}
	var parts []string
	for _, sc := range strategies {
		if !sc.RegimeDirectionalPolicy.IsConfigured() {
			continue
		}
		switch strategyDirectionalCertStatus(sc, rc, now) {
		case CertActive:
			continue
		case CertExpired:
			_, cell := directionalCertInspectStatus(sc, cfg)
			parts = append(parts, fmt.Sprintf("%s=EXPIRED %s", sc.ID, cell))
		default:
			_, cell := directionalCertInspectStatus(sc, cfg)
			parts = append(parts, fmt.Sprintf("%s=DEFAULT-OFF %s", sc.ID, cell))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	sort.Strings(parts)
	return " | directional_policy: " + strings.Join(parts, "; ")
}
