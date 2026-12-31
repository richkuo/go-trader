package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const regimeCheckScript = "shared_scripts/check_regime.py"

const regimeBundleMinBars = 1

const (
	optionsRegimeTimeframe       = "4h"
	optionsRegimeOhlcvLimit      = 100
	optionsRegimeMinBars         = 30
	optionsRegimeWindowsSpecJSON = `{"default":{"classifier":"adx","period":14,"adx_threshold":20}}`
)

type regimeBundleKey struct {
	Platform   string
	AssetClass string
	Symbol     string
	Timeframe  string
	SpecJSON   string
}

func (k regimeBundleKey) String() string {
	return regimeIdentityLabel(k.Platform, k.AssetClass) + "/" + k.Symbol + "/" + k.Timeframe
}

func regimeIdentityLabel(platform, assetClass string) string {
	if assetClass != "" {
		return platform + ":" + assetClass
	}
	if platform == "robinhood" {
		return platform + ":unclassified"
	}
	return platform
}

func regimeBundleKeyLess(a, b regimeBundleKey) bool {
	if a.Platform != b.Platform {
		return a.Platform < b.Platform
	}
	if a.AssetClass != b.AssetClass {
		return a.AssetClass < b.AssetClass
	}
	if a.Symbol != b.Symbol {
		return a.Symbol < b.Symbol
	}
	if a.Timeframe != b.Timeframe {
		return a.Timeframe < b.Timeframe
	}
	return a.SpecJSON < b.SpecJSON
}

func strategyRegimeAssetClass(sc StrategyConfig, platform string) string {
	if platform != "robinhood" {
		return ""
	}
	if sc.Type == "options" {
		return robinhoodAssetClassStock
	}
	return robinhoodAssetClassCrypto
}

type regimeBundleRequest struct {
	Key               regimeBundleKey
	OhlcvLimit        int
	MinBars           int
	AllowSpotFallback bool
	ClosedHistory     bool
}

const regimeClosedHistoryFlag = "--closed-history"

type RegimeBundleViews struct {
	ADX3       RegimeSnapshot `json:"adx3"`
	Composite7 RegimeSnapshot `json:"composite7"`
}

type RegimeBundle struct {
	Key           regimeBundleKey
	Payload       RegimePayload
	RawRegimeJSON string
	Views         map[string]RegimeBundleViews
	BarTime       string
	History       *regimeBundleHistory
	Err           string
	At            time.Time
}

type regimeBundleOutput struct {
	Platform   string                       `json:"platform"`
	AssetClass string                       `json:"asset_class"`
	Symbol     string                       `json:"symbol"`
	Timeframe  string                       `json:"timeframe"`
	BarTime    string                       `json:"bar_time"`
	Regime     json.RawMessage              `json:"regime"`
	Views      map[string]RegimeBundleViews `json:"views"`
	Error      string                       `json:"error"`
}

var regimeStorePhaseBudget = scriptTimeout + 15*time.Second

type RegimeStore struct {
	mu      sync.RWMutex
	entries map[regimeBundleKey]*RegimeBundle
	exports map[string]manualRegimeExport
	carried map[string]manualRegimeCarry
	active  map[regimeBundleKey]bool
	builtAt time.Time
	sealed  bool
	gen     uint64
}

type manualRegimeCarry struct {
	Export manualRegimeExport
	Gen    uint64
	Bundle *RegimeBundle
}

type manualRegimeExport struct {
	Fingerprint string
	Key         regimeBundleKey
}

type manualRegimeExportView struct {
	Gen           uint64
	ContractFound bool
	Contract      manualRegimeExport
	Found         bool
	Pending       bool
	Err           string
	At            time.Time
	PayloadJSON   string
}

var globalRegimeStore = &RegimeStore{}

func (s *RegimeStore) resetForCycle(now time.Time) uint64 {
	return s.reset(now, nil, false)
}

func (s *RegimeStore) resetForCycleWithExports(now time.Time, exports map[string]manualRegimeExport) uint64 {
	return s.reset(now, exports, true)
}

func (s *RegimeStore) reset(now time.Time, exports map[string]manualRegimeExport, carry bool) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.resetLocked(now, exports, carry)
}

func (s *RegimeStore) resetLocked(now time.Time, exports map[string]manualRegimeExport, carry bool) uint64 {
	carried := make(map[string]manualRegimeCarry)
	if carry {
		for id, export := range s.exports {
			if _, due := exports[id]; due {
				continue
			}
			carried[id] = manualRegimeCarry{Export: export, Gen: s.gen, Bundle: s.entries[export.Key]}
		}
		for id, prev := range s.carried {
			if _, due := exports[id]; due {
				continue
			}
			if _, newer := carried[id]; newer {
				continue
			}
			carried[id] = prev
		}
	}
	s.carried = carried
	s.entries = make(map[regimeBundleKey]*RegimeBundle)
	s.exports = make(map[string]manualRegimeExport, len(exports))
	for id, export := range exports {
		s.exports[id] = export
	}
	s.active = nil
	s.builtAt = now
	s.sealed = false
	s.gen++
	return s.gen
}

func (s *RegimeStore) beginPopulation(now time.Time, exports map[string]manualRegimeExport, reqs []regimeBundleRequest, runnable map[regimeBundleKey]bool) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	gen := s.resetLocked(now, exports, true)
	s.active = make(map[regimeBundleKey]bool, len(reqs))
	for _, req := range reqs {
		s.entries[req.Key] = &RegimeBundle{Key: req.Key, Err: regimeBundlePendingErr, At: now}
		if runnable[req.Key] {
			s.active[req.Key] = true
		}
	}
	return gen
}

func (s *RegimeStore) set(b *RegimeBundle, gen uint64) bool {
	if b == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sealed || gen != s.gen {
		return false
	}
	if s.entries == nil {
		s.entries = make(map[regimeBundleKey]*RegimeBundle)
	}
	s.entries[b.Key] = b
	delete(s.active, b.Key)
	return true
}

func (s *RegimeStore) retire(key regimeBundleKey, gen uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if gen == s.gen {
		delete(s.active, key)
	}
}

func (s *RegimeStore) finish(gen uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if gen == s.gen {
		s.active = nil
	}
}

func (s *RegimeStore) seal(gen uint64) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if gen != s.gen {
		return 0
	}
	s.sealed = true
	s.active = nil
	ready := 0
	for _, bundle := range s.entries {
		if bundle != nil && bundle.Err == "" {
			ready++
		}
	}
	return ready
}

func (s *RegimeStore) get(key regimeBundleKey) (*RegimeBundle, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	b, ok := s.entries[key]
	return b, ok
}

func (s *RegimeStore) manualExport(key regimeBundleKey, strategyID string) manualRegimeExportView {
	s.mu.RLock()
	defer s.mu.RUnlock()
	view := manualRegimeExportView{Gen: s.gen}
	view.Contract, view.ContractFound = s.exports[strategyID]
	b, ok := s.entries[key]
	if view.ContractFound {
		view.Pending = !s.sealed && s.active[key] && view.Contract.Key == key && ok && b != nil && b.Err == regimeBundlePendingErr
	} else {
		if c, carried := s.carried[strategyID]; carried {
			view.Gen, view.Contract, view.ContractFound = c.Gen, c.Export, true
			b, ok = c.Bundle, c.Bundle != nil && c.Bundle.Key == key
		}
	}
	if ok && b != nil {
		view.Found = true
		view.Err = b.Err
		view.At = b.At
		view.PayloadJSON = b.RawRegimeJSON
	}
	return view
}

func (s *RegimeStore) manualBundle(key regimeBundleKey, strategyID string) (*RegimeBundle, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if _, due := s.exports[strategyID]; !due {
		if c, ok := s.carried[strategyID]; ok && c.Bundle != nil && c.Bundle.Key == key {
			return c.Bundle, true
		}
	}
	if b, ok := s.entries[key]; ok && b != nil {
		return b, true
	}
	return nil, false
}

func (s *RegimeStore) Snapshot() ([]*RegimeBundle, time.Time) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*RegimeBundle, 0, len(s.entries))
	for _, b := range s.entries {
		out = append(out, b)
	}
	sort.Slice(out, func(i, j int) bool { return regimeBundleKeyLess(out[i].Key, out[j].Key) })
	return out, s.builtAt
}

func strategyRegimeDataPlatform(sc StrategyConfig) string {
	switch sc.Type {
	case "spot":
		switch sc.Platform {
		case "okx":
			return "okx"
		case "robinhood":
			return "robinhood"
		default:
			return "binanceus"
		}
	case "perps":
		if sc.Platform == "okx" {
			return "okx"
		}
		return "hyperliquid"
	case "futures":
		return "topstep"
	case "manual":
		return "hyperliquid"
	case "options":
		return strings.TrimSpace(sc.Platform)
	}
	return ""
}

func strategyArgSymbolTimeframe(args []string) (string, string) {
	if len(args) < 3 {
		return "", ""
	}
	symbol := strings.TrimSpace(args[1])
	timeframe := strings.TrimSpace(args[2])
	if symbol == "" || timeframe == "" || strings.HasPrefix(symbol, "-") || strings.HasPrefix(timeframe, "-") {
		return "", ""
	}
	return symbol, timeframe
}

func strategyRegimeSymbolTimeframe(args []string, rc *RegimeConfig) (string, string) {
	symbol, timeframe := strategyArgSymbolTimeframe(args)
	if symbol == "" || timeframe == "" {
		return "", ""
	}
	if rc != nil {
		if tf := normalizeRegimeTimeframe(rc.Timeframe); tf != "" {
			timeframe = tf
		}
	}
	return symbol, timeframe
}

func strategyRegimeBundleRequest(sc StrategyConfig, rc *RegimeConfig) (regimeBundleRequest, bool) {
	if sc.Type == "options" {
		platform := strategyRegimeDataPlatform(sc)
		if platform == "" || len(sc.Args) < 2 {
			return regimeBundleRequest{}, false
		}
		underlying := strings.TrimSpace(sc.Args[1])
		if underlying == "" || strings.HasPrefix(underlying, "-") {
			return regimeBundleRequest{}, false
		}
		assetClass := strategyRegimeAssetClass(sc, platform)
		return regimeBundleRequest{
			Key: regimeBundleKey{
				Platform:   platform,
				AssetClass: assetClass,
				Symbol:     strings.ToUpper(underlying),
				Timeframe:  optionsRegimeTimeframe,
				SpecJSON:   optionsRegimeWindowsSpecJSON,
			},
			OhlcvLimit:        optionsRegimeOhlcvLimit,
			MinBars:           optionsRegimeMinBars,
			AllowSpotFallback: assetClass == "",
		}, true
	}
	if rc == nil || !rc.Enabled {
		return regimeBundleRequest{}, false
	}
	rc = regimeConfigForStrategy(sc, rc)
	specJSON := regimeWindowsSpecJSON(rc)
	if specJSON == "" {
		return regimeBundleRequest{}, false
	}
	platform := strategyRegimeDataPlatform(sc)
	if platform == "" {
		return regimeBundleRequest{}, false
	}
	symbol, timeframe := strategyRegimeSymbolTimeframe(sc.Args, rc)
	if symbol == "" || timeframe == "" {
		return regimeBundleRequest{}, false
	}
	return regimeBundleRequest{
		Key: regimeBundleKey{
			Platform:   platform,
			AssetClass: strategyRegimeAssetClass(sc, platform),
			Symbol:     symbol,
			Timeframe:  timeframe,
			SpecJSON:   specJSON,
		},
		OhlcvLimit: regimeRequiredOhlcvLimit(rc),
		MinBars:    regimeBundleMinBars,
	}, true
}

func collectRegimeBundleRequests(due []StrategyConfig, rc *RegimeConfig) []regimeBundleRequest {
	seen := make(map[regimeBundleKey]bool)
	out := make([]regimeBundleRequest, 0, len(due))
	for _, sc := range due {
		req, ok := strategyRegimeBundleRequest(sc, rc)
		if !ok || seen[req.Key] {
			continue
		}
		seen[req.Key] = true
		out = append(out, req)
	}
	sort.Slice(out, func(i, j int) bool { return regimeBundleKeyLess(out[i].Key, out[j].Key) })
	return out
}

func regimeBundleCheckArgs(req regimeBundleRequest) []string {
	args := []string{
		"--platform", req.Key.Platform,
		"--symbol", req.Key.Symbol,
		"--timeframe", req.Key.Timeframe,
		"--regime-windows-spec-json", req.Key.SpecJSON,
		"--ohlcv-limit", strconv.Itoa(req.OhlcvLimit),
		"--min-bars", strconv.Itoa(req.MinBars),
	}
	if req.Key.AssetClass != "" {
		args = append(args, "--asset-class", req.Key.AssetClass)
	}
	if req.AllowSpotFallback {
		args = append(args, "--allow-spot-fallback")
	}
	if req.ClosedHistory {
		args = append(args, regimeClosedHistoryFlag)
	}
	return args
}

func parseRegimeBundleOutput(key regimeBundleKey, data []byte, now time.Time) (*RegimeBundle, error) {
	var out regimeBundleOutput
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("regime bundle %s: bad JSON: %w", key, err)
	}
	if out.Error != "" {
		return nil, fmt.Errorf("regime bundle %s: %s", key, out.Error)
	}
	if out.AssetClass != key.AssetClass {
		return nil, fmt.Errorf("regime bundle %s: worker reported asset class %q, want %q (binary/Python version mismatch; sync Python with scripts/update.sh)", key, out.AssetClass, key.AssetClass)
	}
	if len(out.Regime) == 0 || string(out.Regime) == "null" {
		return nil, fmt.Errorf("regime bundle %s: missing regime payload", key)
	}
	var payload RegimePayload
	if err := json.Unmarshal(out.Regime, &payload); err != nil {
		payload = RegimePayload{Snapshot: &RegimeSnapshot{}}
	}
	var specs RegimeWindowsMap
	if err := json.Unmarshal([]byte(key.SpecJSON), &specs); err != nil {
		return nil, fmt.Errorf("regime bundle: invalid configured spec: %w", err)
	}
	normalized, malformed := normalizedRegimeWindows(specs, payload)
	views := make(map[string]RegimeBundleViews, len(specs))
	for name, spec := range specs {
		view := out.Views[name]
		adxSpec, compositeSpec := spec, spec
		adxSpec.Classifier, compositeSpec.Classifier = "adx", "composite"
		views[name] = RegimeBundleViews{ADX3: view.ADX3.validated(adxSpec), Composite7: view.Composite7.validated(compositeSpec)}
	}
	if malformed {
		fmt.Printf("[WARN] regime bundle %s: unavailable readiness metadata\n", key)
	}
	payload = normalized
	normalizedJSON, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return &RegimeBundle{
		Key:           key,
		Payload:       payload,
		RawRegimeJSON: string(normalizedJSON),
		Views:         views,
		BarTime:       out.BarTime,
		At:            now,
	}, nil
}

func normalizedRegimeWindows(specs RegimeWindowsMap, payload RegimePayload) (RegimePayload, bool) {
	malformed := false
	normalized := RegimePayload{MultiMode: true, Windows: make(map[string]RegimeSnapshot, len(specs))}
	for name, spec := range specs {
		snap := payload.WindowSnapshot(name, &RegimeConfig{Windows: specs, Enabled: true})
		if !payload.MultiMode && len(specs) > 1 {
			snap = RegimeSnapshot{}
		}
		snap = snap.validated(spec)
		normalized.Windows[name] = snap
		malformed = malformed || !snap.Available
	}
	return normalized, malformed
}

var runRegimeBundleCheckFn = runRegimeBundleCheck

func runRegimeBundleCheck(ctx context.Context, req regimeBundleRequest, marketStdin []byte) (*RegimeBundle, error) {
	args := regimeBundleCheckArgs(req)
	if marketStdin != nil {
		args = append(args, marketStdinFlag)
	}
	stdout, stderr, err := runPython(ctx, regimeCheckScript, args, marketStdin)
	now := time.Now().UTC()
	if bundle, perr := parseRegimeBundleOutput(req.Key, stdout, now); perr == nil {
		if req.ClosedHistory {
			bundle.History = parseRegimeBundleHistory(req, stdout, bundle.BarTime, now)
		}
		return bundle, nil
	} else if err == nil {
		return nil, perr
	}
	detail := strings.TrimSpace(string(stderr))
	if msg := regimeBundleErrorMessage(stdout); msg != "" {
		detail = msg
	}
	if detail == "" {
		detail = err.Error()
	}
	return nil, fmt.Errorf("regime bundle %s: %s", req.Key, detail)
}

func regimeBundleErrorMessage(stdout []byte) string {
	var out regimeBundleOutput
	if err := json.Unmarshal(stdout, &out); err != nil {
		return ""
	}
	return strings.TrimSpace(out.Error)
}

func regimeBundleAlertConfig(key regimeBundleKey) StrategyConfig {
	return StrategyConfig{
		ID:       "regime[" + key.String() + "]",
		Platform: key.Platform,
		Script:   regimeCheckScript,
	}
}

func regimeGateOutagePolicyNote(key regimeBundleKey, due []StrategyConfig, rc *RegimeConfig) string {
	var closed, open []string
	for _, sc := range due {
		if len(sc.AllowedRegimes) == 0 {
			continue
		}
		req, ok := strategyRegimeBundleRequest(sc, rc)
		if !ok || req.Key != key {
			continue
		}
		if resolveRegimeGateOnFailure(sc, rc) == RegimeGateOnFailureClosed {
			closed = append(closed, sc.ID)
		} else {
			open = append(open, sc.ID)
		}
	}
	if len(closed) == 0 && len(open) == 0 {
		return ""
	}
	sort.Strings(closed)
	sort.Strings(open)
	var parts []string
	if len(closed) > 0 {
		parts = append(parts, "fail-closed (opens held): "+strings.Join(closed, ", "))
	}
	if len(open) > 0 {
		parts = append(parts, "fail-open (entries ungated): "+strings.Join(open, ", "))
	}
	return "; entry gates — " + strings.Join(parts, "; ")
}

func startRegimeStorePopulation(store *RegimeStore, due []StrategyConfig, rc *RegimeConfig, notifier *MultiNotifier, feed *marketFeedContext) func() {
	return startRegimeStorePopulationWithExports(store, due, rc, notifier, feed, nil)
}

func startRegimeStorePopulationWithExports(store *RegimeStore, due []StrategyConfig, rc *RegimeConfig, notifier *MultiNotifier, feed *marketFeedContext, exports map[string]manualRegimeExport) func() {
	reqs := collectRegimeBundleRequests(due, rc)
	if regimeObservationsWanted(rc) {
		for i := range reqs {
			reqs[i].ClosedHistory = true
		}
	}
	errs := make([]error, len(reqs))
	inputs := make([][]byte, len(reqs))
	engines := make([]string, len(reqs))
	shadows := make([][]engineShadowReader, len(reqs))
	runnable := make(map[regimeBundleKey]bool, len(reqs))
	for i, req := range reqs {
		if feed.ownsRegimeBundle(req) {
			engines[i] = regimeBundleEngine(req, due, rc, feed)
			shadows[i] = engineRegimeReaders(regimeBundleShadowReaders(req, due, rc, feed))
			var blob []byte
			var perr error
			if engines[i] == strategyEngineGo && feed.SharedKey == 0 {
				_, perr = feed.engineCycle().frame(regimeBundleFrameSpec(req))
			} else {
				blob, perr = feed.regimeBundlePayload(req)
			}
			if perr != nil {
				errs[i] = fmt.Errorf("regime bundle %s: sealed market frame unavailable: %w", req.Key, perr)
				strategyEngineShadows.skip(shadows[i], true, engineOutcomeDegraded)
				continue
			}
			inputs[i] = blob
		} else if venueRegimePlatform(req.Key.Platform) {
			engines[i] = regimeBundleEngine(req, due, rc, feed)
		}
		runnable[req.Key] = true
	}
	gen := store.beginPopulation(time.Now().UTC(), exports, reqs, runnable)
	if len(reqs) == 0 {
		return func() {}
	}
	popCtx, popCancel := context.WithCancel(shutdownReadOnlyCtx)
	deferred := feed.deferredRegimes()
	var first, later []int
	for i, req := range reqs {
		if deferred != nil && req.Key.Platform == regimePlatformIBKR && engines[i] == strategyEngineGo {
			deferred[req.Key] = make(chan struct{})
			later = append(later, i)
		} else {
			first = append(first, i)
		}
	}
	var running atomic.Int32
	populate := func(ctx context.Context, members []int, done chan struct{}) {
		defer close(done)
		defer func() {
			if running.Add(-1) == 0 {
				store.finish(gen)
			}
		}()
		var wg sync.WaitGroup
		for _, i := range members {
			req := reqs[i]
			if errs[i] != nil {
				continue
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				if ready := deferred[req.Key]; ready != nil {
					defer close(ready)
				}
				defer store.retire(req.Key, gen)
				bundle, err := runRegimeBundle(ctx, req, inputs[i], engines[i], feed)
				if err != nil {
					errs[i] = err
					store.set(&RegimeBundle{Key: req.Key, Err: err.Error(), At: time.Now().UTC()}, gen)
				} else if !store.set(bundle, gen) {
					err = errors.New("the bundle arrived after the store was sealed")
				}
				if len(shadows[i]) > 0 {
					submitRegimeComparison(shadows[i], req, feed.Snapshot, bundle, err)
				}
			}()
		}
		wg.Wait()
		for _, i := range members {
			req := reqs[i]
			if errs[i] != nil {
				msg := errs[i].Error()
				if errors.Is(errs[i], context.Canceled) {
					msg = fmt.Sprintf("cancelled at phase-budget seal (%s); signature unavailable this cycle", regimeStorePhaseBudget)
				}
				msg += regimeGateOutagePolicyNote(req.Key, due, rc)
				fmt.Printf("[WARN] regime store %s: %s\n", req.Key, msg)
				notifyScriptFailure(notifier, regimeBundleAlertConfig(req.Key), scriptFailureError, msg)
			} else {
				clearScriptFailure(notifier, regimeBundleAlertConfig(req.Key))
			}
		}
	}
	done := make(chan struct{})
	running.Store(1)
	if len(later) > 0 {
		running.Store(2)
		ready := make(chan struct{})
		feed.options.regimesReady = ready
		go populate(shutdownReadOnlyCtx, later, ready)
	}
	go populate(popCtx, first, done)
	return func() {
		select {
		case <-done:
			popCancel()
		case <-time.After(regimeStorePhaseBudget):
			kept := store.seal(gen)
			popCancel()
			fmt.Printf("[WARN] regime store: phase budget %s exceeded; sealed with %d/%d bundles — missing signatures resolve per regime_gate_on_failure this cycle (default fail-open)\n",
				regimeStorePhaseBudget, kept, len(reqs))
		}
		printRegimeStoreLine(store, deferred, false)
	}
}

func printRegimeStoreLine(store *RegimeStore, deferred map[regimeBundleKey]chan struct{}, late bool) {
	if line := regimeStoreLogLine(store, deferred, late); line != "" {
		fmt.Println(line)
	}
}

func populateRegimeStore(store *RegimeStore, due []StrategyConfig, rc *RegimeConfig, notifier *MultiNotifier, feed *marketFeedContext) {
	startRegimeStorePopulation(store, due, rc, notifier, feed)()
}

func regimeStoreLogLine(store *RegimeStore, deferred map[regimeBundleKey]chan struct{}, late bool) string {
	all, changed := regimeStoreSummaryParts(store, deferred, late)
	if debugLogging() {
		changed = all
	}
	if len(changed) == 0 {
		return ""
	}
	return "Regime: " + strings.Join(changed, "; ")
}

func regimeStoreSummaryParts(store *RegimeStore, deferred map[regimeBundleKey]chan struct{}, late bool) ([]string, []string) {
	bundles, _ := store.Snapshot()
	all := make([]string, 0, len(bundles))
	var changed []string
	for _, b := range bundles {
		if (deferred[b.Key] != nil) != late {
			continue
		}
		parts := []string{}
		for _, key := range sortedRegimeWindowNames(b.Payload.Snapshots()) {
			parts = append(parts, key+"="+b.Payload.Snapshots()[key].Display())
		}
		label := strings.Join(parts, ", ")
		if b.Err != "" {
			label = "unavailable"
		}
		part := b.Key.String() + "=" + label
		all = append(all, part)
		if logChanges.changed("regime\x00"+b.Key.String(), label) {
			changed = append(changed, part)
		}
	}
	return all, changed
}

func (s *RegimeStore) PayloadForStrategy(sc StrategyConfig, rc *RegimeConfig) RegimePayload {
	return regimeOverrideEffectivePayload(sc, s.MeasuredPayloadForStrategy(sc, rc), rc)
}

func (s *RegimeStore) MeasuredPayloadForStrategy(sc StrategyConfig, rc *RegimeConfig) RegimePayload {
	req, ok := strategyRegimeBundleRequest(sc, rc)
	if !ok {
		return RegimePayload{}
	}
	b, found := s.get(req.Key)
	if !found || b == nil || b.Err != "" {
		return RegimePayload{}
	}
	return b.Payload
}

func (s *RegimeStore) BarTimeForStrategy(sc StrategyConfig, rc *RegimeConfig) string {
	req, ok := strategyRegimeBundleRequest(sc, rc)
	if !ok {
		return ""
	}
	b, found := s.get(req.Key)
	if !found || b == nil {
		return ""
	}
	return b.BarTime
}

func (s *RegimeStore) InjectionJSONForStrategy(sc StrategyConfig, rc *RegimeConfig) (string, bool) {
	req, ok := strategyRegimeBundleRequest(sc, rc)
	if !ok {
		return "", false
	}
	b, found := s.get(req.Key)
	if !found || b == nil || b.Err != "" {
		return "", true
	}
	return b.RawRegimeJSON, true
}
