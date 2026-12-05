package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"time"
)

const (
	regimeOverrideStateActive  = "active"
	regimeOverrideStateCleared = "cleared"
	regimeOverrideStateExpired = "expired"

	regimeOverrideViewActive     = "active"
	regimeOverrideViewUnverified = "unverified"

	regimeOverrideActionSet    = "set"
	regimeOverrideActionClear  = "clear"
	regimeOverrideActionExpire = "expire"

	regimeOverrideSourceMeasured = "measured"
	regimeOverrideSourceOverride = "override"

	regimeOverrideMaxReasonLen = 500
	regimeOverrideMaxActorLen  = 120
	regimeOverrideMaxDuration  = 30 * 24 * time.Hour
	regimeOverrideMinDuration  = time.Minute
)

type regimeOverrideConsumer struct {
	Name   string
	Window string
}

var regimeOverrideSupportedScripts = map[string]bool{
	"check_strategy.py":    true,
	"check_hyperliquid.py": true,
	"check_okx.py":         true,
}

func regimeOverrideWindowKey(raw string, rc *RegimeConfig) string {
	key := normalizeRegimeWindowKey(raw)
	if key == "" || key == regimeWindowDefaultKey {
		if regimeMultiWindowEnabled(rc) {
			return primaryRegimeWindowKey(rc)
		}
		return regimeWindowDefaultKey
	}
	return key
}

func strategyUsesRegimeTieredTP(sc StrategyConfig) bool {
	for _, ref := range sc.closeRefs() {
		switch strings.ToLower(strings.TrimSpace(ref.Name)) {
		case "tiered_tp_atr_regime", "tiered_tp_atr_live_regime", dynamicCloseStrategyName:
			return true
		}
	}
	return false
}

func strategyUsesRegimeRatchet(sc StrategyConfig) bool {
	for _, ref := range sc.closeRefs() {
		if strings.ToLower(strings.TrimSpace(ref.Name)) == trailingTPRatchetRegimeCloseName {
			return true
		}
	}
	return false
}

func regimeOverrideProtectionConsumer(sc StrategyConfig) bool {
	return strategyRegimeStopDependent(sc) || strategyUsesDynamicRegimeClose(sc) || strategyUsesRegimeTieredTP(sc) || strategyUsesRegimeRatchet(sc)
}

func regimeOverrideConsumers(sc StrategyConfig, rc *RegimeConfig) []regimeOverrideConsumer {
	if rc == nil || !rc.Enabled {
		return nil
	}
	rc = regimeConfigForStrategy(sc, rc)
	var out []regimeOverrideConsumer
	if len(sc.AllowedRegimes) > 0 {
		out = append(out, regimeOverrideConsumer{"entry gate", resolveStrategyRegimeWindow(sc, "gate", rc)})
	}
	if sc.RegimeDirectionalPolicy.IsConfigured() {
		out = append(out, regimeOverrideConsumer{"directional policy", resolveStrategyRegimeWindow(sc, "directional", rc)})
	}
	if sc.RegimeSide {
		out = append(out, regimeOverrideConsumer{"regime side", resolveStrategyRegimeWindow(sc, "directional", rc)})
	}
	if sc.RegimeProfileAllocation.IsConfigured() {
		out = append(out, regimeOverrideConsumer{"profile allocation", regimeOverrideWindowKey(sc.RegimeProfileAllocation.Window, rc)})
	}
	if regimeOverrideProtectionConsumer(sc) {
		out = append(out, regimeOverrideConsumer{"stop and take-profit selection", resolveStrategyRegimeWindow(sc, "atr", rc)})
	}
	return out
}

func regimeOverrideWindows(sc StrategyConfig, rc *RegimeConfig) []string {
	seen := map[string]bool{}
	var out []string
	for _, c := range regimeOverrideConsumers(sc, rc) {
		if c.Window != "" && !seen[c.Window] {
			seen[c.Window] = true
			out = append(out, c.Window)
		}
	}
	sort.Strings(out)
	return out
}

func regimeOverrideWindowClassifier(rc *RegimeConfig, key string) string {
	if key == regimeWindowDefaultKey && !regimeMultiWindowEnabled(rc) {
		return regimeClassifierADX
	}
	return regimeClassifierForWindow(rc, key)
}

func regimeOverrideVocabulary(sc StrategyConfig, rc *RegimeConfig) []string {
	windows := regimeOverrideWindows(sc, rc)
	if len(windows) == 0 {
		return nil
	}
	resolved := regimeConfigForStrategy(sc, rc)
	counts := map[string]int{}
	for _, key := range windows {
		for _, label := range regimeLabelsForClassifier(regimeOverrideWindowClassifier(resolved, key)) {
			counts[label]++
		}
	}
	var out []string
	for label, n := range counts {
		if n == len(windows) {
			out = append(out, label)
		}
	}
	sort.Strings(out)
	return out
}

func regimeOverridePathRefusal(sc StrategyConfig) string {
	switch {
	case sc.Type == "options":
		return "options strategies show regime output for display only, so no decision reads an override"
	case len(strategyQuoteReferences(sc)) > 0:
		return "quote-owned strategies run only through the quote coordinator, which carries no override"
	case replaySharingSourceEnabled(sc):
		return "a replay source's decisions are copied to mirrors, and the replay contract carries no override lifecycle"
	case replayMirrorSourceID(sc) != "":
		return "a replay mirror copies its source's decisions, and the replay contract carries no override lifecycle"
	case sc.RegimeWindowDivergence.IsConfigured():
		return "a window-divergence decision needs two different measured labels, and one override label removes that difference"
	case sc.Platform == "robinhood" || sc.Platform == "topstep" || sc.Platform == "deribit" || sc.Platform == "ibkr":
		return fmt.Sprintf("platform %s has no override check contract", sc.Platform)
	}
	switch sc.Type {
	case "spot", "perps", "manual":
	default:
		return fmt.Sprintf("strategy type %s has no override check contract", sc.Type)
	}
	if sc.Type == "manual" && sc.Platform != "hyperliquid" {
		return "only Hyperliquid manual strategies support an override"
	}
	if sc.Type == "perps" && sc.Platform != "hyperliquid" && sc.Platform != "okx" {
		return fmt.Sprintf("perps on platform %s have no override check contract", sc.Platform)
	}
	if script := filepath.Base(strings.TrimSpace(sc.Script)); script != "" && !regimeOverrideSupportedScripts[script] {
		return fmt.Sprintf("check script %s has no override check contract", script)
	}
	if sc.Type != "manual" && !sendsStrategyRefs(sc) {
		return "the check receives no strategy references, which carry the override to the check script"
	}
	return ""
}

func regimeOverrideEligibilityErrors(sc StrategyConfig, rc *RegimeConfig) []string {
	prefix := fmt.Sprintf("strategy[%s]: regime_override_allowed", sc.ID)
	if rc == nil || !rc.Enabled {
		return []string{prefix + " needs top-level regime.enabled=true"}
	}
	if why := regimeOverridePathRefusal(sc); why != "" {
		return []string{prefix + " is not supported: " + why}
	}
	consumers := regimeOverrideConsumers(sc, rc)
	if len(consumers) == 0 {
		return []string{prefix + " needs a label-driven decision (allowed_regimes, regime_directional_policy, regime_side, regime_profile_allocation, or a regime-keyed stop, trail, take-profit or ratchet)"}
	}
	resolved := regimeConfigForStrategy(sc, rc)
	var errs []string
	for _, c := range consumers {
		if c.Window == regimeWindowDefaultKey && !regimeMultiWindowEnabled(resolved) {
			continue
		}
		if !regimeWindowExists(resolved, c.Window) {
			errs = append(errs, fmt.Sprintf("%s: the %s window %q is not in regime.windows", prefix, c.Name, c.Window))
		}
	}
	if len(errs) > 0 {
		return errs
	}
	if len(regimeOverrideVocabulary(sc, rc)) == 0 {
		parts := make([]string, 0, len(consumers))
		for _, key := range regimeOverrideWindows(sc, rc) {
			parts = append(parts, fmt.Sprintf("%s=%s", key, regimeOverrideWindowClassifier(resolved, key)))
		}
		errs = append(errs, fmt.Sprintf("%s: the decision windows use classifiers with no shared label (%s), so one override label cannot be valid for every window", prefix, strings.Join(parts, ", ")))
	}
	return errs
}

func validateRegimeOverrideConfig(cfg *Config) []string {
	if cfg == nil {
		return nil
	}
	var errs []string
	for _, sc := range cfg.Strategies {
		if !sc.RegimeOverrideAllowed {
			continue
		}
		errs = append(errs, regimeOverrideEligibilityErrors(sc, cfg.Regime)...)
	}
	return errs
}

func regimeOverrideRowErrors(sc StrategyConfig, label string) []string {
	var errs []string
	if sc.RegimeDirectionalPolicy.IsConfigured() {
		if _, ok := sc.RegimeDirectionalPolicy.Resolve(label); !ok {
			errs = append(errs, fmt.Sprintf("regime_directional_policy has no row for %q", label))
		}
	}
	if sc.RegimeProfileAllocation.IsConfigured() {
		p := sc.RegimeProfileAllocation.Profiles[label]
		if p == "" && regimeDirectionalSubs[label] {
			p = sc.RegimeProfileAllocation.Profiles[regimeDirectionalBare]
		}
		if p == "" {
			errs = append(errs, fmt.Sprintf("regime_profile_allocation has no profile for %q", label))
		}
	}
	if sc.StopLossATRMultRegime != nil && sc.StopLossATRMultRegime.IsConfigured() {
		if _, ok := resolveRegimeATR(*sc.StopLossATRMultRegime, label); !ok {
			errs = append(errs, fmt.Sprintf("stop_loss_atr_mult_regime has no row for %q", label))
		}
	}
	if sc.TrailingStopATRMultRegime != nil && sc.TrailingStopATRMultRegime.IsConfigured() {
		if _, ok := resolveRegimeATR(*sc.TrailingStopATRMultRegime, label); !ok {
			errs = append(errs, fmt.Sprintf("trailing_stop_atr_mult_regime has no row for %q", label))
		}
	}
	if strategyUsesUnifiedRegimeClose(sc) {
		if _, ok := unifiedCloseStopLossATR(sc, label); !ok {
			errs = append(errs, fmt.Sprintf("the unified regime close has no stop row for %q", label))
		}
	}
	if strategyUsesRegimeTieredTP(sc) && len(strategyTPTiersForRegime(sc, label)) == 0 {
		errs = append(errs, fmt.Sprintf("the regime take-profit close has no tier row for %q", label))
	}
	if strategyUsesRegimeRatchet(sc) && len(trailingRatchetTiersForRegime(sc, label)) == 0 {
		errs = append(errs, fmt.Sprintf("%s has no tier row for %q", trailingTPRatchetRegimeCloseName, label))
	}
	return errs
}

func regimeOverrideLabelErrors(sc StrategyConfig, rc *RegimeConfig, label string) []string {
	label = strings.TrimSpace(label)
	if label == "" {
		return []string{"the label is empty"}
	}
	if errs := regimeOverrideEligibilityErrors(sc, rc); len(errs) > 0 {
		return errs
	}
	resolved := regimeConfigForStrategy(sc, rc)
	var errs []string
	for _, key := range regimeOverrideWindows(sc, rc) {
		classifier := regimeOverrideWindowClassifier(resolved, key)
		valid := false
		for _, l := range regimeLabelsForClassifier(classifier) {
			if l == label {
				valid = true
				break
			}
		}
		if !valid {
			errs = append(errs, fmt.Sprintf("%q is not a %s label, which window %q uses", label, classifier, key))
		}
	}
	if len(errs) > 0 {
		return errs
	}
	return regimeOverrideRowErrors(sc, label)
}

func regimeOverrideFingerprint(sc StrategyConfig) string {
	parts := []string{strings.TrimSpace(sc.Platform), strings.TrimSpace(sc.Type), filepath.Base(strings.TrimSpace(sc.Script))}
	for i := 0; i < 2 && i < len(sc.Args); i++ {
		parts = append(parts, strings.TrimSpace(sc.Args[i]))
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:16])
}

type regimeOverrideView struct {
	StrategyID   string     `json:"strategy_id"`
	Status       string     `json:"status"`
	Label        string     `json:"label,omitempty"`
	VerifiedFrom string     `json:"verified_label,omitempty"`
	Revision     int64      `json:"revision"`
	Actor        string     `json:"actor,omitempty"`
	Reason       string     `json:"reason,omitempty"`
	SetAt        time.Time  `json:"set_at,omitempty"`
	ExpiresAt    *time.Time `json:"expires_at,omitempty"`
	Windows      []string   `json:"windows,omitempty"`
	Detail       string     `json:"detail,omitempty"`
}

func (v regimeOverrideView) effectiveLabel() string {
	switch v.Status {
	case regimeOverrideViewActive:
		return v.Label
	case regimeOverrideViewUnverified:
		return v.VerifiedFrom
	}
	return ""
}

func (v regimeOverrideView) holdsExposure() bool {
	return v.Status == regimeOverrideViewUnverified
}

type regimeOverrideViewSet struct {
	views       map[string]regimeOverrideView
	generation  uint64
	publishedAt time.Time
}

type regimeOverrideRegistry struct {
	cur atomic.Pointer[regimeOverrideViewSet]
	gen atomic.Uint64
}

var globalRegimeOverrides = &regimeOverrideRegistry{}

func (r *regimeOverrideRegistry) view(id string) (regimeOverrideView, bool) {
	if r == nil {
		return regimeOverrideView{}, false
	}
	set := r.cur.Load()
	if set == nil {
		return regimeOverrideView{}, false
	}
	v, ok := set.views[id]
	return v, ok
}

func (r *regimeOverrideRegistry) snapshot() map[string]regimeOverrideView {
	out := map[string]regimeOverrideView{}
	if r == nil {
		return out
	}
	if set := r.cur.Load(); set != nil {
		for id, v := range set.views {
			out[id] = v
		}
	}
	return out
}

func (r *regimeOverrideRegistry) publishedAt() (time.Time, uint64) {
	if r == nil {
		return time.Time{}, 0
	}
	if set := r.cur.Load(); set != nil {
		return set.publishedAt, set.generation
	}
	return time.Time{}, 0
}

func (r *regimeOverrideRegistry) publish(views map[string]regimeOverrideView, at time.Time) {
	if r == nil {
		return
	}
	cp := make(map[string]regimeOverrideView, len(views))
	for id, v := range views {
		v.Windows = append([]string(nil), v.Windows...)
		cp[id] = v
	}
	r.cur.Store(&regimeOverrideViewSet{views: cp, generation: r.gen.Add(1), publishedAt: at})
}

type regimeOverrideApplied struct {
	Revision int64             `json:"revision"`
	Label    string            `json:"label"`
	Status   string            `json:"status"`
	Measured map[string]string `json:"measured,omitempty"`
}

func cloneRegimeOverrideApplied(a *regimeOverrideApplied) *regimeOverrideApplied {
	if a == nil {
		return nil
	}
	out := *a
	out.Measured = cloneStringMap(a.Measured)
	return &out
}

func regimeOverrideReadySnapshot(snap RegimeSnapshot, key string, rc *RegimeConfig) bool {
	if !snap.Available || !snap.Ready || strings.TrimSpace(snap.Regime) == "" {
		return false
	}
	spec, ok := regimeWindowSpec(rc, key)
	if ok {
		spec = spec.resolvedForEmit(rc)
	} else {
		period := 14
		if rc != nil && rc.Period > 0 {
			period = rc.Period
		}
		spec = RegimeWindowSpec{Period: period, Classifier: regimeClassifierADX}
	}
	return snap.validated(spec).Ready
}

func applyRegimeOverrideToPayload(p RegimePayload, v regimeOverrideView, rc *RegimeConfig) RegimePayload {
	label := v.effectiveLabel()
	if label == "" || len(v.Windows) == 0 || p.IsEmpty() || p.Override != nil {
		return p
	}
	applied := map[string]string{}
	out := p
	if p.MultiMode {
		windows := make(map[string]RegimeSnapshot, len(p.Windows))
		for key, snap := range p.Windows {
			windows[key] = snap
		}
		for _, key := range v.Windows {
			snap, ok := windows[key]
			if !ok || !regimeOverrideReadySnapshot(snap, key, rc) {
				continue
			}
			applied[key] = snap.Regime
			snap.Regime = label
			windows[key] = snap
		}
		out.Windows = windows
	} else if p.Snapshot != nil {
		for _, key := range v.Windows {
			if key != regimeWindowDefaultKey {
				continue
			}
			snap := *p.Snapshot
			if !regimeOverrideReadySnapshot(snap, key, rc) {
				break
			}
			applied[key] = snap.Regime
			snap.Regime = label
			out.Snapshot = &snap
			out.Legacy = label
		}
	}
	if len(applied) == 0 {
		return p
	}
	out.Override = &regimeOverrideApplied{Revision: v.Revision, Label: label, Status: v.Status, Measured: applied}
	return out
}

func (p RegimePayload) measured() RegimePayload {
	if p.Override == nil {
		return p
	}
	out := p
	out.Override = nil
	if p.MultiMode {
		windows := make(map[string]RegimeSnapshot, len(p.Windows))
		for key, snap := range p.Windows {
			if label, ok := p.Override.Measured[key]; ok {
				snap.Regime = label
			}
			windows[key] = snap
		}
		out.Windows = windows
	} else if p.Snapshot != nil {
		if label, ok := p.Override.Measured[regimeWindowDefaultKey]; ok {
			snap := *p.Snapshot
			snap.Regime = label
			out.Snapshot = &snap
			out.Legacy = label
		}
	}
	return out
}

func regimeOverrideEffectivePayload(sc StrategyConfig, p RegimePayload, rc *RegimeConfig) RegimePayload {
	if !sc.RegimeOverrideAllowed {
		return p
	}
	v, ok := globalRegimeOverrides.view(sc.ID)
	if !ok {
		return p
	}
	return applyRegimeOverrideToPayload(p, v, regimeConfigForStrategy(sc, rc))
}

func regimeOverrideHold(sc StrategyConfig) string {
	v, ok := globalRegimeOverrides.view(sc.ID)
	if !ok || !v.holdsExposure() {
		return ""
	}
	detail := v.Detail
	if detail == "" {
		detail = "the durable override record could not be verified"
	}
	return fmt.Sprintf("regime override for %s is unverified (%s); new exposure is held until an operator clears or re-sets it", sc.ID, detail)
}

func regimeOverrideProtectionLabel(sc StrategyConfig) (string, int64, bool) {
	if !sc.RegimeOverrideAllowed {
		return "", 0, false
	}
	v, ok := globalRegimeOverrides.view(sc.ID)
	if !ok {
		return "", 0, false
	}
	label := v.effectiveLabel()
	if label == "" {
		return "", 0, false
	}
	return label, v.Revision, true
}

type regimeOverrideCheckRequest struct {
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

func regimeOverrideCheckRequestFor(sc StrategyConfig, rc *RegimeConfig) *regimeOverrideCheckRequest {
	if !sc.RegimeOverrideAllowed || !sendsStrategyRefs(sc) {
		return nil
	}
	v, ok := globalRegimeOverrides.view(sc.ID)
	if !ok {
		return nil
	}
	label := v.effectiveLabel()
	if label == "" || len(v.Windows) == 0 {
		return nil
	}
	return &regimeOverrideCheckRequest{Revision: v.Revision, Label: label, Windows: append([]string(nil), v.Windows...)}
}

func regimeOverrideContractError(sc StrategyConfig, rc *RegimeConfig, fields StrategyDecisionFields) string {
	want := regimeOverrideCheckRequestFor(sc, rc)
	got := fields.RegimeOverride
	switch {
	case want == nil && got == nil:
		return ""
	case want == nil:
		return fmt.Sprintf("regime override contract mismatch: no override was sent but the check echoed revision %d; holding this signal (redeploy with scripts/update.sh so Go and Python match)", got.Revision)
	case got == nil:
		return fmt.Sprintf("regime override contract mismatch: sent override revision %d (%s) but the check returned no regime_override echo; holding this signal because the check may have decided on the measured label (redeploy with scripts/update.sh so Go and Python match)", want.Revision, want.Label)
	case got.Revision != want.Revision || got.Label != want.Label:
		return fmt.Sprintf("regime override contract mismatch: sent revision %d (%s) but the check echoed revision %d (%s); holding this signal", want.Revision, want.Label, got.Revision, got.Label)
	}
	allowed := map[string]bool{}
	for _, w := range want.Windows {
		allowed[w] = true
	}
	for key := range got.Applied {
		if !allowed[key] {
			return fmt.Sprintf("regime override contract mismatch: the check applied revision %d to window %q, which is not a decision window of this strategy; holding this signal", want.Revision, key)
		}
	}
	for key := range got.DecisionApplied {
		if !allowed[key] {
			return fmt.Sprintf("regime override contract mismatch: the check applied revision %d to closed-bar window %q, which is not a decision window of this strategy; holding this signal", want.Revision, key)
		}
	}
	return ""
}

func regimeOverrideStrategyRefsValue(sc StrategyConfig, rc *RegimeConfig) map[string]any {
	req := regimeOverrideCheckRequestFor(sc, rc)
	if req == nil {
		return nil
	}
	return map[string]any{"revision": req.Revision, "label": req.Label, "windows": req.Windows}
}

func regimeOverrideStatusText(v regimeOverrideView, now time.Time) string {
	switch v.Status {
	case regimeOverrideViewActive:
		s := fmt.Sprintf("override %s (revision %d", v.Label, v.Revision)
		if v.ExpiresAt != nil {
			s += fmt.Sprintf(", expires in %s", v.ExpiresAt.Sub(now).Round(time.Minute))
		}
		return s + ")"
	case regimeOverrideViewUnverified:
		return fmt.Sprintf("override UNVERIFIED (revision %d): %s", v.Revision, v.Detail)
	}
	return ""
}

func regimeOverrideFrozenProtectionLabel(sc StrategyConfig, pos *Position) (string, bool) {
	if strategyUsesDynamicRegimeClose(sc) || !regimeOverrideProtectionConsumer(sc) {
		return "", false
	}
	if strategyUsesRegimeTieredTP(sc) {
		if pos != nil && pos.RegimeOverrideAtOpen != nil {
			if label := strings.TrimSpace(pos.RegimeOverrideAtOpen.Label); label != "" {
				return label, true
			}
		}
		return "", false
	}
	label, _, ok := regimeOverrideProtectionLabel(sc)
	return label, ok
}

func regimeOverrideTighterOnlyStop(sc StrategyConfig, pos *Position) bool {
	return sc.RegimeOverrideAllowed && pos != nil && !pos.SLAfterMoved && pos.StopLossOID > 0 && finitePositive(pos.StopLossTriggerPx) &&
		regimeOverrideInfluencesPosition(sc, pos)
}

func regimeOverrideInfluencesPosition(sc StrategyConfig, pos *Position) bool {
	if pos == nil {
		return false
	}
	if _, ok := globalRegimeOverrides.view(sc.ID); ok {
		return true
	}
	if pos.RegimeOverrideAtOpen != nil {
		return true
	}
	return globalRegimeOverrideOperator.rowChangedDuring(sc, pos)
}

func marshalRegimeOverrideApplied(a *regimeOverrideApplied) string {
	if a == nil {
		return ""
	}
	blob, err := json.Marshal(a)
	if err != nil {
		return ""
	}
	return string(blob)
}

func parseRegimeOverrideApplied(raw string) *regimeOverrideApplied {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var a regimeOverrideApplied
	if err := json.Unmarshal([]byte(raw), &a); err != nil || a.Revision <= 0 {
		return nil
	}
	return &a
}

func regimeOverrideReloadErrors(cfg, next *Config) []string {
	if cfg == nil || next == nil {
		return nil
	}
	var errs []string
	for id, v := range globalRegimeOverrides.snapshot() {
		sc, ok := findStrategyConfig(cfg, id)
		if !ok {
			continue
		}
		prefix := fmt.Sprintf("strategy[%s] has an active regime override (revision %d)", id, v.Revision)
		ns, ok := findStrategyConfig(next, id)
		if !ok {
			errs = append(errs, prefix+"; clear it before removing the strategy")
			continue
		}
		if !ns.RegimeOverrideAllowed {
			errs = append(errs, prefix+"; clear it before turning regime_override_allowed off")
			continue
		}
		if regimeOverrideFingerprint(sc) != regimeOverrideFingerprint(ns) || partitionFor(sc) != partitionFor(ns) {
			errs = append(errs, prefix+"; clear it before changing the strategy's platform, type, script, check strategy, symbol or partition")
			continue
		}
		if strings.Join(regimeOverrideWindows(sc, cfg.Regime), ",") != strings.Join(regimeOverrideWindows(ns, next.Regime), ",") {
			errs = append(errs, prefix+"; clear it before changing which regime windows its decisions read")
			continue
		}
		if label := v.effectiveLabel(); label != "" {
			if bad := regimeOverrideLabelErrors(ns, next.Regime, label); len(bad) > 0 {
				errs = append(errs, fmt.Sprintf("%s; label %q would not be valid after this change (%s); clear it first", prefix, label, strings.Join(bad, "; ")))
			}
		}
	}
	sort.Strings(errs)
	return errs
}

func stampTradeRegimeProvenance(s *StrategyState, trade *Trade) {
	if s == nil || trade == nil || trade.RegimeSource != "" {
		return
	}
	switch {
	case s.RegimeSource == regimeOverrideSourceOverride:
		trade.RegimeSource, trade.RegimeOverrideRevision, trade.RegimeMeasured = regimeOverrideSourceOverride, s.RegimeOverrideRevision, s.RegimeMeasured
	case s.RegimeSource == regimeOverrideSourceMeasured && trade.Regime != "":
		trade.RegimeSource = regimeOverrideSourceMeasured
	}
	if pos := s.Positions[trade.Symbol]; pos != nil && pos.RegimeOverrideAtOpen != nil && trade.RegimeSource != regimeOverrideSourceOverride {
		trade.RegimeSource, trade.RegimeOverrideRevision = regimeOverrideSourceOverride+"_at_open", pos.RegimeOverrideAtOpen.Revision
	}
}

func regimeOverrideTradeAlertSuffix(t Trade) string {
	switch t.RegimeSource {
	case regimeOverrideSourceOverride:
		return fmt.Sprintf("\nRegime: operator override revision %d (measured %s)", t.RegimeOverrideRevision, orDash(t.RegimeMeasured))
	case regimeOverrideSourceOverride + "_at_open":
		return fmt.Sprintf("\nRegime: position opened under operator override revision %d", t.RegimeOverrideRevision)
	}
	return ""
}

func regimeOverrideViewPtr(id string) *regimeOverrideView {
	v, ok := globalRegimeOverrides.view(id)
	if !ok {
		return nil
	}
	return &v
}

func manualRegimeOverrideGate(store *StateStore, cfg *Config, sc StrategyConfig, now time.Time) (regimeOverrideView, bool, string) {
	if store == nil || cfg == nil {
		if sc.RegimeOverrideAllowed {
			return regimeOverrideView{}, false, "no state store to read the durable regime override record"
		}
		return regimeOverrideView{}, false, ""
	}
	db, err := store.dbForStrategy(sc.ID)
	if err == nil {
		var row *regimeOverrideRow
		row, err = db.loadRegimeOverrideRow(sc.ID, partitionFor(sc))
		if err == nil {
			if row == nil || row.State != regimeOverrideStateActive {
				return regimeOverrideView{}, false, ""
			}
			v := regimeOverrideViewForRow(sc, cfg, *row, now)
			if v.Status != regimeOverrideViewActive {
				return v, false, fmt.Sprintf("regime override for %s is unverified (%s); new exposure is held until an operator clears or re-sets it", sc.ID, v.Detail)
			}
			return v, true, ""
		}
	}
	if sc.RegimeOverrideAllowed {
		return regimeOverrideView{}, false, fmt.Sprintf("the durable regime override record of %s cannot be read (%v)", sc.ID, err)
	}
	return regimeOverrideView{}, false, ""
}

func regimeOverrideTuningRefusal(db *StateDB, cfg *Config, sid string) string {
	if v, ok := globalRegimeOverrides.view(sid); ok {
		return fmt.Sprintf("strategy %q has a regime override in force (revision %d, %s); clear it before activating a tuning candidate, because live evidence under an override does not show the measured regime behavior", sid, v.Revision, v.Status)
	}
	sc, ok := findStrategyConfig(cfg, sid)
	if !ok || db == nil {
		return ""
	}
	row, err := db.loadRegimeOverrideRow(sid, partitionFor(sc))
	if err != nil {
		return fmt.Sprintf("the regime override record of %q is unreadable (%v); cannot prove no override is in force", sid, err)
	}
	if row != nil && row.State == regimeOverrideStateActive {
		return fmt.Sprintf("strategy %q has an active regime override (revision %d); clear it before activating a tuning candidate", sid, row.Revision)
	}
	return ""
}
