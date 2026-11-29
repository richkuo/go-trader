package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"sort"
	"strings"
)

const (
	userDefaultsCloseProfilesKey = "close_profiles"

	closeProfileFieldTPTiers = "tp_tiers"
	closeProfileFieldTrail   = userCloseDefaultTrailingStopATRMultRegimeKey

	closeProfileSourceExplicit      = "explicit"
	closeProfileSourceProfile       = "close_profile"
	closeProfileSourceUserDefault   = "user_defaults.close"
	closeProfileSourceSystemDefault = "system_default"
	closeProfileSourceNone          = "none"
)

var closeProfileCloseNameSet = map[string]bool{
	"tiered_tp_atr":                  true,
	"tiered_tp_atr_live":             true,
	"tiered_tp_atr_regime":           true,
	"tiered_tp_atr_live_regime":      true,
	trailingTPRatchetCloseName:       true,
	trailingTPRatchetRegimeCloseName: true,
}

func closeProfileCloseNames() []string {
	names := make([]string, 0, len(closeProfileCloseNameSet))
	for name := range closeProfileCloseNameSet {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func closeProfileLegacyRegimeClose(name string) bool {
	return name == "tiered_tp_atr_regime" || name == "tiered_tp_atr_live_regime"
}

func closeProfileScalarTieredClose(name string) bool {
	return name == "tiered_tp_atr" || name == "tiered_tp_atr_live"
}

type closeProfile struct {
	Index      int
	Name       string
	CloseName  string
	Styles     []string
	Timeframes []string
	TPTiers    interface{}
	Trail      map[string]interface{}
}

func (p closeProfile) label() string {
	return fmt.Sprintf("user_defaults.close_profiles[%d](%q)", p.Index, p.Name)
}

func (p closeProfile) matches(closeName, style, timeframe string) bool {
	if p.CloseName != closeName {
		return false
	}
	if p.Styles != nil && !stringInList(p.Styles, style) {
		return false
	}
	if p.Timeframes != nil && !stringInList(p.Timeframes, timeframe) {
		return false
	}
	return true
}

type closeProfileFieldSource struct {
	Source  string `json:"source"`
	Profile string `json:"profile,omitempty"`
}

func (s closeProfileFieldSource) String() string {
	if s.Source == closeProfileSourceProfile {
		return fmt.Sprintf("%s %q", s.Source, s.Profile)
	}
	return s.Source
}

type closeProfileResolution struct {
	Profile           string
	ProfileIndex      int
	OpenStrategy      string
	Style             string
	Timeframe         string
	CloseName         string
	Fields            map[string]closeProfileFieldSource
	explicitTiers     bool
	explicitStopOwner bool
	userDefaultTrail  *RegimeATRBlock
}

func (r *closeProfileResolution) clone() *closeProfileResolution {
	if r == nil {
		return nil
	}
	out := *r
	if r.Fields != nil {
		out.Fields = make(map[string]closeProfileFieldSource, len(r.Fields))
		for k, v := range r.Fields {
			out.Fields[k] = v
		}
	}
	out.userDefaultTrail = cloneRegimeATRBlock(r.userDefaultTrail)
	return &out
}

func (r *closeProfileResolution) suppliedFields() []string {
	if r == nil {
		return nil
	}
	var out []string
	for field, src := range r.Fields {
		if src.Source == closeProfileSourceProfile {
			out = append(out, field)
		}
	}
	sort.Strings(out)
	return out
}

func (r *closeProfileResolution) fieldNames() []string {
	if r == nil {
		return nil
	}
	out := make([]string, 0, len(r.Fields))
	for field := range r.Fields {
		out = append(out, field)
	}
	sort.Strings(out)
	return out
}

type closeProfileMatch struct {
	Profile  int
	Strategy int
	Selected bool
}

func stringInList(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

func cloneJSONValue(v interface{}) interface{} {
	if v == nil {
		return nil
	}
	blob, err := json.Marshal(v)
	if err != nil {
		return v
	}
	var out interface{}
	if err := json.Unmarshal(blob, &out); err != nil {
		return v
	}
	return out
}

func rawJSONIsNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

func closeProfilesRawFromConfigData(data []byte) (json.RawMessage, bool) {
	var envelope struct {
		UserDefaults map[string]json.RawMessage `json:"user_defaults"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil || envelope.UserDefaults == nil {
		return nil, false
	}
	raw, ok := envelope.UserDefaults[userDefaultsCloseProfilesKey]
	return raw, ok
}

func parseCloseProfilesConfigData(data []byte) ([]closeProfile, []string) {
	raw, present := closeProfilesRawFromConfigData(data)
	if !present {
		return nil, nil
	}
	return parseCloseProfilesRaw(raw)
}

func parseCloseProfilesRaw(raw json.RawMessage) ([]closeProfile, []string) {
	const ctx = "user_defaults.close_profiles"
	if rawJSONIsNull(raw) {
		return nil, []string{ctx + ": must be a list of profile objects, got null (omit the field for no profiles)"}
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, []string{ctx + ": must be a list of profile objects"}
	}
	var errs []string
	profiles := make([]closeProfile, 0, len(items))
	seen := map[string]int{}
	for i, item := range items {
		p, perrs := parseCloseProfile(i, item)
		errs = append(errs, perrs...)
		if p.Name != "" {
			if prev, dup := seen[p.Name]; dup {
				errs = append(errs, fmt.Sprintf("%s[%d]: duplicate name %q (also used by %s[%d])", ctx, i, p.Name, ctx, prev))
			} else {
				seen[p.Name] = i
			}
		}
		if len(perrs) == 0 {
			profiles = append(profiles, p)
		}
	}
	if len(errs) > 0 {
		return nil, errs
	}
	return profiles, nil
}

func parseCloseProfile(index int, raw json.RawMessage) (closeProfile, []string) {
	p := closeProfile{Index: index}
	base := fmt.Sprintf("user_defaults.close_profiles[%d]", index)
	if rawJSONIsNull(raw) {
		return p, []string{base + ": must be an object, got null"}
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return p, []string{fmt.Sprintf("%s: must be an object", base)}
	}
	var errs []string
	allowed := map[string]bool{"name": true, "close_name": true, "match": true, "tp_tiers": true, closeProfileFieldTrail: true}
	keys := make([]string, 0, len(fields))
	for k := range fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if !allowed[k] {
			errs = append(errs, fmt.Sprintf("%s: unknown key %q (allowed: close_name, match, name, tp_tiers, trailing_stop_atr_mult_regime)", base, k))
		}
	}

	nameRaw, ok := fields["name"]
	if !ok {
		errs = append(errs, base+": missing name")
	} else {
		var name string
		if rawJSONIsNull(nameRaw) || json.Unmarshal(nameRaw, &name) != nil {
			errs = append(errs, base+".name: must be a string")
		} else if strings.TrimSpace(name) == "" {
			errs = append(errs, base+".name: must not be empty")
		} else if strings.TrimSpace(name) != name {
			errs = append(errs, fmt.Sprintf("%s.name: %q must not have leading or trailing whitespace", base, name))
		} else {
			p.Name = name
		}
	}
	ctx := base
	if p.Name != "" {
		ctx = p.label()
	}

	closeRaw, ok := fields["close_name"]
	if !ok {
		errs = append(errs, ctx+": missing close_name")
	} else {
		var closeName string
		if rawJSONIsNull(closeRaw) || json.Unmarshal(closeRaw, &closeName) != nil {
			errs = append(errs, ctx+".close_name: must be a string")
		} else if !closeProfileCloseNameSet[closeName] {
			errs = append(errs, fmt.Sprintf("%s.close_name: %q is not supported (allowed: %s)", ctx, closeName, strings.Join(closeProfileCloseNames(), ", ")))
		} else {
			p.CloseName = closeName
		}
	}

	if matchRaw, ok := fields["match"]; ok {
		styles, timeframes, merrs := parseCloseProfileMatch(matchRaw, ctx+".match")
		errs = append(errs, merrs...)
		p.Styles = styles
		p.Timeframes = timeframes
	}

	tiersRaw, ok := fields["tp_tiers"]
	if !ok {
		errs = append(errs, ctx+": missing tp_tiers")
	} else if rawJSONIsNull(tiersRaw) {
		errs = append(errs, ctx+".tp_tiers: must not be null")
	} else {
		var tiers interface{}
		if err := json.Unmarshal(tiersRaw, &tiers); err != nil {
			errs = append(errs, fmt.Sprintf("%s.tp_tiers: %v", ctx, err))
		} else {
			p.TPTiers = tiers
			if p.CloseName != "" {
				errs = append(errs, validateCloseProfileTiers(p.CloseName, tiers, ctx+".tp_tiers")...)
			}
		}
	}

	if trailRaw, ok := fields[closeProfileFieldTrail]; ok {
		tctx := ctx + "." + closeProfileFieldTrail
		if p.CloseName != "" && p.CloseName != trailingTPRatchetRegimeCloseName {
			errs = append(errs, fmt.Sprintf("%s: applies only to close_name %s", tctx, trailingTPRatchetRegimeCloseName))
		}
		var trail map[string]interface{}
		if rawJSONIsNull(trailRaw) || json.Unmarshal(trailRaw, &trail) != nil || trail == nil {
			errs = append(errs, tctx+": must be an object")
		} else if len(trail) == 0 {
			errs = append(errs, tctx+": must not be empty")
		} else {
			errs = append(errs, validateCloseProfileTrail(trail, tctx)...)
			p.Trail = trail
		}
	}
	return p, errs
}

func parseCloseProfileMatch(raw json.RawMessage, ctx string) ([]string, []string, []string) {
	if rawJSONIsNull(raw) {
		return nil, nil, []string{ctx + ": must be an object, got null (omit match to match every style and timeframe)"}
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return nil, nil, []string{ctx + ": must be an object"}
	}
	var errs []string
	keys := make([]string, 0, len(fields))
	for k := range fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if k != "styles" && k != "timeframes" {
			errs = append(errs, fmt.Sprintf("%s: unknown key %q (allowed: styles, timeframes)", ctx, k))
		}
	}
	var styles, timeframes []string
	if v, ok := fields["styles"]; ok {
		list, lerrs := parseCloseProfileMatchList(v, ctx+".styles", func(s string) bool { return openStrategyStyles[s] }, strings.Join(openStrategyStyleNames(), ", "))
		errs = append(errs, lerrs...)
		styles = list
	}
	if v, ok := fields["timeframes"]; ok {
		list, lerrs := parseCloseProfileMatchList(v, ctx+".timeframes", func(s string) bool {
			_, known := hlCandleIntervalMs(s)
			return known
		}, strings.Join(hlSupportedCandleIntervals(), ", "))
		errs = append(errs, lerrs...)
		timeframes = list
	}
	return styles, timeframes, errs
}

func parseCloseProfileMatchList(raw json.RawMessage, ctx string, known func(string) bool, allowed string) ([]string, []string) {
	if rawJSONIsNull(raw) {
		return nil, []string{ctx + ": must be a nonempty list, got null (omit the field to match every value)"}
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, []string{ctx + ": must be a nonempty list of strings"}
	}
	if len(items) == 0 {
		return nil, []string{ctx + ": must not be empty (omit the field to match every value)"}
	}
	var errs []string
	out := make([]string, 0, len(items))
	seen := map[string]bool{}
	for i, item := range items {
		var v string
		if rawJSONIsNull(item) || json.Unmarshal(item, &v) != nil {
			errs = append(errs, fmt.Sprintf("%s[%d]: must be a string", ctx, i))
			continue
		}
		if !known(v) {
			errs = append(errs, fmt.Sprintf("%s[%d]: unknown value %q (allowed: %s)", ctx, i, v, allowed))
			continue
		}
		if seen[v] {
			errs = append(errs, fmt.Sprintf("%s[%d]: duplicate value %q", ctx, i, v))
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out, errs
}

func closeProfileNumber(v interface{}) (float64, bool) {
	f, ok := v.(float64)
	if !ok || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return f, true
}

func closeProfileUnknownKeys(m map[string]interface{}, allowed []string, ctx string) []string {
	set := make(map[string]bool, len(allowed))
	for _, k := range allowed {
		set[k] = true
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		if !set[k] {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	var errs []string
	for _, k := range keys {
		errs = append(errs, fmt.Sprintf("%s: unknown key %q (allowed: %s)", ctx, k, strings.Join(allowed, ", ")))
	}
	return errs
}

func validateCloseProfileTiers(closeName string, raw interface{}, ctx string) []string {
	switch {
	case closeProfileScalarTieredClose(closeName):
		return validateCloseProfileScalarTiers(raw, ctx)
	case closeProfileLegacyRegimeClose(closeName):
		return validateCloseProfileRegimeTiers(raw, ctx)
	case closeName == trailingTPRatchetCloseName:
		return validateCloseProfileRatchetTiers(raw, ctx)
	case closeName == trailingTPRatchetRegimeCloseName:
		table, ok := raw.(map[string]interface{})
		if !ok {
			return []string{ctx + ": must be a regime-keyed object of ratchet tier lists"}
		}
		if len(table) == 0 {
			return []string{ctx + ": must not be empty"}
		}
		labels := make([]string, 0, len(table))
		for label := range table {
			labels = append(labels, label)
		}
		sort.Strings(labels)
		var errs []string
		for _, label := range labels {
			if strings.TrimSpace(label) == "" {
				errs = append(errs, ctx+": regime label keys must not be empty")
				continue
			}
			errs = append(errs, validateCloseProfileRatchetTiers(table[label], ctx+"."+label)...)
		}
		return errs
	}
	return nil
}

func validateCloseProfileTierSLAfter(raw interface{}, labels []string, ctx string) []string {
	if raw == nil {
		return []string{ctx + ": must not be null"}
	}
	rule, err := parseSLAfterRuleWithLabels(raw, labels)
	if err != nil {
		return []string{fmt.Sprintf("%s: %v", ctx, err)}
	}
	if err := validateSLAfterRule(rule); err != nil {
		return []string{fmt.Sprintf("%s: %v", ctx, err)}
	}
	return nil
}

func validateCloseProfileAuthoredLadder(tiers []hlProtectionTier, ctx string) []string {
	errs := validateTPTierLadder(tiers, ctx)
	for i := 1; i < len(tiers); i++ {
		if tiers[i].Multiple == tiers[i-1].Multiple {
			errs = append(errs, fmt.Sprintf("%s: tier %d atr_multiple %g repeats tier %d; each tier needs a larger atr_multiple", ctx, i, tiers[i].Multiple, i-1))
		}
	}
	return errs
}

func validateCloseProfileScalarTiers(raw interface{}, ctx string) []string {
	items, ok := raw.([]interface{})
	if !ok {
		return []string{ctx + ": must be a list of tier objects"}
	}
	if len(items) < 2 {
		return []string{fmt.Sprintf("%s: must have at least 2 tiers, got %d", ctx, len(items))}
	}
	var errs []string
	tiers := make([]hlProtectionTier, 0, len(items))
	for i, item := range items {
		tctx := fmt.Sprintf("%s[%d]", ctx, i)
		m, ok := item.(map[string]interface{})
		if !ok {
			errs = append(errs, tctx+": must be an object")
			continue
		}
		errs = append(errs, closeProfileUnknownKeys(m, []string{"atr_multiple", "close_fraction", "sl_after"}, tctx)...)
		mult, ok := closeProfileNumber(m["atr_multiple"])
		if !ok || mult <= 0 {
			errs = append(errs, tctx+".atr_multiple: must be a number > 0")
		}
		frac, fok := closeProfileNumber(m["close_fraction"])
		if !fok || frac <= 0 || frac > 1 {
			errs = append(errs, tctx+".close_fraction: must be a number in (0, 1]")
		}
		if v, has := m["sl_after"]; has {
			errs = append(errs, validateCloseProfileTierSLAfter(v, nil, tctx+".sl_after")...)
		}
		tiers = append(tiers, hlProtectionTier{Multiple: mult, Fraction: frac})
	}
	if len(errs) > 0 {
		return errs
	}
	return validateCloseProfileAuthoredLadder(tiers, ctx)
}

func validateCloseProfileRegimeTiers(raw interface{}, ctx string) []string {
	items, ok := raw.([]interface{})
	if !ok {
		return []string{ctx + ": must be a list of per-regime tier objects"}
	}
	if len(items) < 2 {
		return []string{fmt.Sprintf("%s: must have at least 2 tiers, got %d", ctx, len(items))}
	}
	var errs []string
	labels := regimeLabelsFromTierRaw(raw)
	for i, item := range items {
		tctx := fmt.Sprintf("%s[%d]", ctx, i)
		m, ok := item.(map[string]interface{})
		if !ok {
			errs = append(errs, tctx+": must be an object")
			continue
		}
		errs = append(errs, closeProfileUnknownKeys(m, []string{"close_fraction", "sl_after", regimeClassifierKey}, tctx)...)
		if _, ok := m[regimeClassifierKey].(map[string]interface{}); !ok {
			errs = append(errs, fmt.Sprintf("%s: needs a %s object", tctx, regimeClassifierKey))
		}
		if v, has := m["close_fraction"]; has {
			if frac, ok := closeProfileNumber(v); !ok || frac <= 0 || frac > 1 {
				errs = append(errs, tctx+".close_fraction: must be a number in (0, 1]")
			}
		}
		if v, has := m["sl_after"]; has {
			errs = append(errs, validateCloseProfileTierSLAfter(v, labels, tctx+".sl_after")...)
		}
	}
	if len(errs) > 0 {
		return errs
	}
	if _, perrs := parseRegimeTPTiers(raw, ctx, labels); len(perrs) > 0 {
		return perrs
	}
	for _, label := range labels {
		tiers := resolveRegimeTPTiers(raw, label)
		if len(tiers) < 2 {
			errs = append(errs, fmt.Sprintf("%s: regime %q does not resolve to a ladder of at least 2 tiers", ctx, label))
			continue
		}
		errs = append(errs, validateCloseProfileAuthoredLadder(tiers, fmt.Sprintf("%s[regime %s]", ctx, label))...)
	}
	return errs
}

func validateCloseProfileRatchetTiers(raw interface{}, ctx string) []string {
	items, ok := raw.([]interface{})
	if !ok {
		return []string{ctx + ": must be a list of ratchet tier objects"}
	}
	if len(items) == 0 {
		return []string{ctx + ": must not be empty"}
	}
	var errs []string
	tiers := make([]trailingRatchetTier, 0, len(items))
	for i, item := range items {
		tctx := fmt.Sprintf("%s[%d]", ctx, i)
		m, ok := item.(map[string]interface{})
		if !ok {
			errs = append(errs, tctx+": must be an object")
			continue
		}
		errs = append(errs, closeProfileUnknownKeys(m, []string{"atr_multiple", "close_fraction", "tp_atr_fraction", "trailing_mult_after"}, tctx)...)
		for _, key := range []string{"atr_multiple", "close_fraction", "tp_atr_fraction", "trailing_mult_after"} {
			if v, has := m[key]; has {
				if _, ok := closeProfileNumber(v); !ok {
					errs = append(errs, fmt.Sprintf("%s.%s: must be a number", tctx, key))
				}
			}
		}
		tier, terrs := parseTrailingRatchetTier(m, ctx, i)
		errs = append(errs, terrs...)
		if len(terrs) == 0 {
			tiers = append(tiers, tier)
		}
	}
	if len(errs) > 0 {
		return errs
	}
	for i := 1; i < len(tiers); i++ {
		if tiers[i].ATRMultiple <= tiers[i-1].ATRMultiple {
			errs = append(errs, fmt.Sprintf("%s: tier %d atr_multiple %g must be greater than tier %d atr_multiple %g; list ratchet tiers in increasing atr_multiple order", ctx, i, tiers[i].ATRMultiple, i-1, tiers[i-1].ATRMultiple))
		}
	}
	errs = append(errs, validateTrailingRatchetTierMonotonicity(tiers, ctx)...)
	return errs
}

func validateCloseProfileTrail(block map[string]interface{}, ctx string) []string {
	labels := canonicalTrendRegimeLabels
	if trendMap, ok := block[regimeClassifierKey].(map[string]interface{}); ok && len(trendMap) > 0 {
		labels = make([]string, 0, len(trendMap))
		for label := range trendMap {
			labels = append(labels, label)
		}
		sort.Strings(labels)
	}
	_, errs := parseRegimeATRBlock(block, ctx, regimeSurfaceTrailing, labels)
	return errs
}

func closeProfileEligibleClose(sc StrategyConfig) (string, bool) {
	if sc.Type != "perps" || sc.Platform != "hyperliquid" || sc.CloseStrategy == nil {
		return "", false
	}
	name := strings.ToLower(strings.TrimSpace(sc.CloseStrategy.Name))
	if !closeProfileCloseNameSet[name] {
		return "", false
	}
	if ud, ok := sc.CloseStrategy.Params["use_defaults"].(bool); !ok || !ud {
		return "", false
	}
	if closeProfileLegacyRegimeClose(name) && closeParamsAreUnifiedRegime(sc.CloseStrategy.Params) {
		return "", false
	}
	return name, true
}

func applyCloseProfiles(cfg *Config, fetchStyles func() (map[string]string, error)) []string {
	if cfg == nil || len(cfg.closeProfiles) == 0 {
		return nil
	}
	styles, err := fetchStyles()
	if err != nil {
		return []string{fmt.Sprintf("user_defaults.close_profiles: the strategy catalog that classifies entry styles is unavailable, so the profiles cannot be resolved: %v", err)}
	}
	profiles := cfg.closeProfiles
	var errs []string
	type candidate struct {
		strategy int
		res      *closeProfileResolution
	}
	var cands []candidate
	for i := range cfg.Strategies {
		sc := cfg.Strategies[i]
		closeName, ok := closeProfileEligibleClose(sc)
		if !ok {
			continue
		}
		open := effectiveOpenStrategy(sc)
		style, known := styles[open]
		if !known {
			errs = append(errs, fmt.Sprintf("strategy[%s]: open strategy %q has no futures entry in the strategy catalog, so its entry style for user_defaults.close_profiles is unknown", sc.ID, open))
			continue
		}
		_, timeframe := strategyArgSymbolTimeframe(sc.Args)
		cands = append(cands, candidate{strategy: i, res: &closeProfileResolution{
			ProfileIndex: -1,
			OpenStrategy: open,
			Style:        style,
			Timeframe:    timeframe,
			CloseName:    closeName,
			Fields:       map[string]closeProfileFieldSource{},
		}})
	}
	matchCount := make([]int, len(profiles))
	var matches []closeProfileMatch
	for _, c := range cands {
		selected := -1
		for pi, p := range profiles {
			if !p.matches(c.res.CloseName, c.res.Style, c.res.Timeframe) {
				continue
			}
			matchCount[pi]++
			m := closeProfileMatch{Profile: pi, Strategy: c.strategy}
			if selected < 0 {
				selected = pi
				m.Selected = true
			}
			matches = append(matches, m)
		}
		c.res.ProfileIndex = selected
	}
	for pi, p := range profiles {
		if matchCount[pi] == 0 {
			errs = append(errs, fmt.Sprintf("%s: matches no eligible strategy (needs a Hyperliquid perps strategy with close_strategy %s and params.use_defaults: true%s)", p.label(), p.CloseName, closeProfileMatchSummary(p)))
		}
	}
	if len(errs) > 0 {
		sort.Strings(errs)
		return errs
	}
	userClose := cfg.userDefaultsClose()
	for _, c := range cands {
		sc := &cfg.Strategies[c.strategy]
		res := c.res
		var p *closeProfile
		if res.ProfileIndex >= 0 {
			p = &profiles[res.ProfileIndex]
			res.Profile = p.Name
		}
		if sc.CloseStrategy.Params == nil {
			sc.CloseStrategy.Params = map[string]interface{}{}
		}
		params := sc.CloseStrategy.Params
		_, res.explicitTiers = closeTierListParam(params)
		switch {
		case res.explicitTiers:
			res.Fields[closeProfileFieldTPTiers] = closeProfileFieldSource{Source: closeProfileSourceExplicit}
		case p != nil:
			params["tp_tiers"] = cloneJSONValue(p.TPTiers)
			if closeProfileLegacyRegimeClose(res.CloseName) {
				delete(params, "use_defaults")
			}
			res.Fields[closeProfileFieldTPTiers] = closeProfileFieldSource{Source: closeProfileSourceProfile, Profile: p.Name}
		default:
			if entry, ok := closeDefaultsEntry(userClose, res.CloseName); ok && entry["tp_tiers"] != nil {
				res.Fields[closeProfileFieldTPTiers] = closeProfileFieldSource{Source: closeProfileSourceUserDefault}
			} else {
				res.Fields[closeProfileFieldTPTiers] = closeProfileFieldSource{Source: closeProfileSourceSystemDefault}
			}
		}
		if res.CloseName == trailingTPRatchetRegimeCloseName {
			res.explicitStopOwner = strategyHasExplicitStopOwner(*sc)
			if block, ok := userCloseDefaultTrailingStopATRMultRegime(userClose); ok {
				res.userDefaultTrail = block
			}
			switch {
			case res.explicitStopOwner:
				res.Fields[closeProfileFieldTrail] = closeProfileFieldSource{Source: closeProfileSourceExplicit}
			case p != nil && p.Trail != nil:
				sc.TrailingStopATRMultRegime = &RegimeATRBlock{raw: cloneInterfaceMap(p.Trail)}
				res.Fields[closeProfileFieldTrail] = closeProfileFieldSource{Source: closeProfileSourceProfile, Profile: p.Name}
			case res.userDefaultTrail != nil:
				res.Fields[closeProfileFieldTrail] = closeProfileFieldSource{Source: closeProfileSourceUserDefault}
			default:
				res.Fields[closeProfileFieldTrail] = closeProfileFieldSource{Source: closeProfileSourceNone}
			}
		}
		sc.closeProfile = res
		if p != nil {
			supplied := res.suppliedFields()
			what := "nothing (explicit settings kept)"
			if len(supplied) > 0 {
				what = strings.Join(supplied, ", ")
			}
			fmt.Printf("[INFO] %s: close profile %q (open=%s style=%s timeframe=%s) supplied %s\n", sc.ID, p.Name, res.OpenStrategy, res.Style, res.Timeframe, what)
		} else {
			fmt.Printf("[INFO] %s: no close profile matched (open=%s style=%s timeframe=%s); the existing defaults apply\n", sc.ID, res.OpenStrategy, res.Style, res.Timeframe)
		}
	}
	cfg.closeProfileMatches = matches
	return nil
}

func closeProfileMatchSummary(p closeProfile) string {
	var parts []string
	if p.Styles != nil {
		parts = append(parts, "style in ["+strings.Join(p.Styles, ", ")+"]")
	}
	if p.Timeframes != nil {
		parts = append(parts, "timeframe in ["+strings.Join(p.Timeframes, ", ")+"]")
	}
	if len(parts) == 0 {
		return ""
	}
	return ", " + strings.Join(parts, ", ")
}

func closeProfileHypothetical(cfg *Config, sc StrategyConfig, p closeProfile) StrategyConfig {
	res := sc.closeProfile
	hyp := sc
	hyp.CloseStrategy = &StrategyRef{Name: sc.CloseStrategy.Name, Params: cloneInterfaceMap(sc.CloseStrategy.Params)}
	if hyp.CloseStrategy.Params == nil {
		hyp.CloseStrategy.Params = map[string]interface{}{}
	}
	hyp.StopLossATRMultRegime = cloneRegimeATRBlock(sc.StopLossATRMultRegime)
	hyp.TrailingStopATRMultRegime = cloneRegimeATRBlock(sc.TrailingStopATRMultRegime)
	if !res.explicitTiers {
		hyp.CloseStrategy.Params["tp_tiers"] = cloneJSONValue(p.TPTiers)
		if closeProfileLegacyRegimeClose(res.CloseName) {
			delete(hyp.CloseStrategy.Params, "use_defaults")
		}
	}
	if res.CloseName == trailingTPRatchetRegimeCloseName && !res.explicitStopOwner {
		hyp.StopLossATRMult = nil
		hyp.TrailingStopATRMultRegime = nil
		switch {
		case p.Trail != nil:
			hyp.TrailingStopATRMultRegime = &RegimeATRBlock{raw: cloneInterfaceMap(p.Trail)}
		case res.userDefaultTrail != nil:
			hyp.TrailingStopATRMultRegime = cloneRegimeATRBlock(res.userDefaultTrail)
		}
		if !hyp.TrailingStopATRMultRegime.IsConfigured() && cfg.DefaultStopLossATRMult != nil && *cfg.DefaultStopLossATRMult > 0 {
			mult := *cfg.DefaultStopLossATRMult
			hyp.StopLossATRMult = &mult
		}
	}
	return hyp
}

func validateCloseProfilePairs(cfg *Config) []string {
	if cfg == nil || len(cfg.closeProfileMatches) == 0 {
		return nil
	}
	var errs []string
	for _, m := range cfg.closeProfileMatches {
		if m.Strategy < 0 || m.Strategy >= len(cfg.Strategies) || m.Profile < 0 || m.Profile >= len(cfg.closeProfiles) {
			continue
		}
		sc := cfg.Strategies[m.Strategy]
		if sc.closeProfile == nil || sc.CloseStrategy == nil {
			continue
		}
		p := cfg.closeProfiles[m.Profile]
		hyp := closeProfileHypothetical(cfg, sc, p)
		sub := &Config{Regime: cfg.Regime, Strategies: []StrategyConfig{hyp}, DefaultStopLossATRMult: cfg.DefaultStopLossATRMult}
		var pairErrs []string
		pairErrs = append(pairErrs, validateRegimeATRConfig(sub)...)
		pairErrs = append(pairErrs, validateTPTierLadders(sub)...)
		labels := canonicalTrendRegimeLabels
		if cfg.Regime != nil && cfg.Regime.Enabled {
			labels = regimeLabelsForStrategyWindow(hyp, cfg.Regime, "atr")
		}
		for _, msg := range validatePostTPStopLossRulesWithLabels(hyp, labels) {
			pairErrs = append(pairErrs, fmt.Sprintf("strategy[%s]: %s", sc.ID, msg))
		}
		role := "selected"
		if !m.Selected {
			role = "shadowed by an earlier profile"
		}
		for _, e := range pairErrs {
			errs = append(errs, fmt.Sprintf("%s (%s for strategy[%s]): %s", p.label(), role, sc.ID, e))
		}
	}
	return errs
}

func closeProfileAppliedName(sc StrategyConfig) string {
	if sc.closeProfile == nil {
		return ""
	}
	return sc.closeProfile.Profile
}

func closeProfileExitLabels(sc StrategyConfig, rc *RegimeConfig) []string {
	if rc != nil && rc.Enabled {
		if labels := regimeLabelsForStrategyWindow(sc, rc, "atr"); len(labels) > 0 {
			return labels
		}
	}
	return canonicalTrendRegimeLabels
}

func closeProfileExitDifferences(a, b StrategyConfig, ra, rb *RegimeConfig) []string {
	var diffs []string
	nameA, nameB := "", ""
	if a.CloseStrategy != nil {
		nameA = strings.ToLower(strings.TrimSpace(a.CloseStrategy.Name))
	}
	if b.CloseStrategy != nil {
		nameB = strings.ToLower(strings.TrimSpace(b.CloseStrategy.Name))
	}
	if nameA != nameB {
		diffs = append(diffs, fmt.Sprintf("close_strategy %q -> %q", nameA, nameB))
	}
	labelSet := map[string]bool{"": true}
	labelsA := closeProfileExitLabels(a, ra)
	labelsB := closeProfileExitLabels(b, rb)
	for _, l := range labelsA {
		labelSet[l] = true
	}
	for _, l := range labelsB {
		labelSet[l] = true
	}
	labels := make([]string, 0, len(labelSet))
	for l := range labelSet {
		labels = append(labels, l)
	}
	sort.Strings(labels)
	ladderChanged, ratchetChanged, slAfterChanged := false, false, false
	for _, l := range labels {
		if !reflect.DeepEqual(strategyTPTiersForRegime(a, l), strategyTPTiersForRegime(b, l)) {
			ladderChanged = true
		}
		if !reflect.DeepEqual(trailingRatchetTiersForRegime(a, l), trailingRatchetTiersForRegime(b, l)) {
			ratchetChanged = true
		}
		rulesA, _ := parseStrategyTPSLAfterRulesForRegime(a, labelsA, l)
		rulesB, _ := parseStrategyTPSLAfterRulesForRegime(b, labelsB, l)
		if !rulesA.EqualForReload(rulesB) {
			slAfterChanged = true
		}
	}
	if ladderChanged {
		diffs = append(diffs, "take-profit ladder")
	}
	if ratchetChanged {
		diffs = append(diffs, "ratchet tiers")
	}
	if slAfterChanged {
		diffs = append(diffs, "tier-linked sl_after rules")
	}
	if !a.TrailingStopATRMultRegime.EqualEffectiveForReload(b.TrailingStopATRMultRegime) {
		diffs = append(diffs, "opening trail (trailing_stop_atr_mult_regime)")
	}
	if !floatPtrEqual(a.StopLossPct, b.StopLossPct) || !floatPtrEqual(a.StopLossMarginPct, b.StopLossMarginPct) ||
		!floatPtrEqual(a.TrailingStopPct, b.TrailingStopPct) || !floatPtrEqual(a.TrailingStopATRMult, b.TrailingStopATRMult) ||
		!floatPtrEqual(a.StopLossATRMult, b.StopLossATRMult) || !a.StopLossATRMultRegime.EqualEffectiveForReload(b.StopLossATRMultRegime) {
		diffs = append(diffs, "stop owner or stop values")
	}
	return diffs
}

func closeProfileReloadErrors(sc, ns StrategyConfig, ra, rb *RegimeConfig, open bool) []string {
	if !open || closeProfileAppliedName(sc) == "" && closeProfileAppliedName(ns) == "" {
		return nil
	}
	diffs := closeProfileExitDifferences(sc, ns, ra, rb)
	if len(diffs) == 0 {
		return nil
	}
	return []string{fmt.Sprintf("strategy[%s] user_defaults.close_profiles change alters the effective exit with open positions (profile %q -> %q; changed: %s; flatten first, then reload or restart)",
		sc.ID, closeProfileAppliedName(sc), closeProfileAppliedName(ns), strings.Join(diffs, ", "))}
}

func cloneCloseProfiles(in []closeProfile) []closeProfile {
	if in == nil {
		return nil
	}
	out := make([]closeProfile, len(in))
	for i, p := range in {
		out[i] = p
		out[i].Styles = append([]string(nil), p.Styles...)
		if p.Styles == nil {
			out[i].Styles = nil
		}
		out[i].Timeframes = append([]string(nil), p.Timeframes...)
		if p.Timeframes == nil {
			out[i].Timeframes = nil
		}
		out[i].TPTiers = cloneJSONValue(p.TPTiers)
		out[i].Trail = cloneInterfaceMap(p.Trail)
	}
	return out
}

func closeProfileInspectJSON(sc StrategyConfig) map[string]interface{} {
	res := sc.closeProfile
	if res == nil {
		return nil
	}
	fields := map[string]interface{}{}
	for _, name := range res.fieldNames() {
		fields[name] = res.Fields[name]
	}
	var profile interface{}
	if res.Profile != "" {
		profile = res.Profile
	}
	return map[string]interface{}{
		"profile":       profile,
		"open_strategy": res.OpenStrategy,
		"style":         res.Style,
		"timeframe":     res.Timeframe,
		"close_name":    res.CloseName,
		"fields":        fields,
	}
}

func formatCloseProfileInspectLines(sc StrategyConfig) []string {
	res := sc.closeProfile
	if res == nil {
		return nil
	}
	head := "none matched; the existing defaults apply"
	if res.Profile != "" {
		head = fmt.Sprintf("%q", res.Profile)
	}
	lines := []string{fmt.Sprintf("  close_profile:       %s (open=%s style=%s timeframe=%s)", head, res.OpenStrategy, res.Style, res.Timeframe)}
	for _, name := range res.fieldNames() {
		lines = append(lines, fmt.Sprintf("    %s: %s", name, res.Fields[name]))
	}
	return lines
}
