package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"runtime/debug"
	"sync"
	"time"
)

const (
	engineShadowQueueSize     = 256
	engineShadowDeadline      = 45 * time.Second
	engineShadowDrainPoll     = 20 * time.Millisecond
	engineShadowLoggedFields  = 10
	engineSessionCollecting   = "collecting"
	engineSessionUnsupported  = "unsupported"
	engineSessionEnded        = "ended"
	engineOutcomeMatched      = "matched"
	engineOutcomeDiffering    = "differing"
	engineOutcomeInput        = "input_mismatch"
	engineOutcomePythonFailed = "python_failed"
	engineOutcomeDegraded     = "degraded"
	engineOutcomeUnsupported  = "unsupported"
	engineOutcomeSaturated    = "saturated"
	engineOutcomeTimedOut     = "timed_out"
	engineOutcomeNoEvidence   = "no_evidence"
)

type engineComparisonDifference struct {
	At  time.Time `json:"at"`
	Bar string    `json:"bar"`
	engineFieldDifference
}

type engineInputMismatch struct {
	At  time.Time `json:"at"`
	Bar string    `json:"bar"`
	engineFieldDifference
	DecisionChanges bool `json:"decision_changes"`
}

type engineComparisonCounts struct {
	Checks            int64                       `json:"checks"`
	Compared          int64                       `json:"compared"`
	Matched           int64                       `json:"matched"`
	Differing         int64                       `json:"differing"`
	GoErrors          int64                       `json:"go_errors"`
	InputMismatch     int64                       `json:"input_mismatch"`
	NotCompared       map[string]int64            `json:"not_compared,omitempty"`
	Pending           int64                       `json:"pending"`
	Complete          bool                        `json:"complete"`
	LastDifference    *engineComparisonDifference `json:"last_difference,omitempty"`
	LastInputMismatch *engineInputMismatch        `json:"last_input_mismatch,omitempty"`
}

func (c engineComparisonCounts) incomplete() int64 {
	total := c.Pending
	for _, n := range c.NotCompared {
		total += n
	}
	return total
}

func (c engineComparisonCounts) snapshot() engineComparisonCounts {
	missing := c.NotCompared
	c.NotCompared = nil
	for reason, n := range missing {
		if c.NotCompared == nil {
			c.NotCompared = make(map[string]int64, len(missing))
		}
		c.NotCompared[reason] = n
	}
	c.Complete = c.Checks > 0 && c.incomplete() == 0
	return c
}

type engineComparisonCoverage struct {
	Flat         int64 `json:"flat"`
	Long         int64 `json:"long"`
	Short        int64 `json:"short"`
	PartialClose int64 `json:"partial_close"`
	GatedClose   int64 `json:"gated_close"`
	FullClose    int64 `json:"full_close"`
	KnownLot     int64 `json:"known_lot"`
}

func (c *engineComparisonCoverage) add(o engineComparisonCoverage) {
	c.Flat += o.Flat
	c.Long += o.Long
	c.Short += o.Short
	c.PartialClose += o.PartialClose
	c.GatedClose += o.GatedClose
	c.FullClose += o.FullClose
	c.KnownLot += o.KnownLot
}

type engineComparisonView struct {
	Status       string     `json:"status"`
	Reason       string     `json:"reason,omitempty"`
	Session      int64      `json:"session"`
	InputsDigest string     `json:"inputs_digest"`
	StartedAt    time.Time  `json:"started_at"`
	EndedAt      *time.Time `json:"ended_at,omitempty"`
	engineComparisonCounts
	Coverage engineComparisonCoverage `json:"coverage"`
	Regime   engineComparisonCounts   `json:"regime"`
}

type engineShadowReader struct {
	ID      string
	Session int64
}

type engineComparison struct {
	Outcome     string
	GoFailed    bool
	Differences []engineFieldDifference
	Inputs      []engineInputMismatch
	Coverage    engineComparisonCoverage
}

type engineShadowJob struct {
	readers  []engineShadowReader
	regime   bool
	bar      string
	snapshot *marketSnapshot
	compare  func(*engineCycle) engineComparison
	timer    *time.Timer
	settled  bool
}

type engineShadow struct {
	mu       sync.Mutex
	sessions map[string]*engineComparisonView
	next     int64
	pending  int64
	queue    chan *engineShadowJob
	deadline time.Duration
}

var strategyEngineShadows = newEngineShadow(engineShadowQueueSize, engineShadowDeadline)

func newEngineShadow(queue int, deadline time.Duration) *engineShadow {
	return &engineShadow{sessions: map[string]*engineComparisonView{}, queue: make(chan *engineShadowJob, queue), deadline: deadline}
}

func strategyEngineInputsDigest(sc StrategyConfig, cfg *Config) string {
	rc := regimeConfigOf(cfg)
	inputs := sc
	inputs.StrategyEngine = ""
	inputs.Capital, inputs.CapitalPct, inputs.InitialCapital = 0, 0, 0
	inputs.Leverage, inputs.SizingLeverage, inputs.MarginPerTradeUSD, inputs.RiskPerTradePct, inputs.MarginMode = 0, 0, nil, nil, ""
	inputs.MaxDrawdownPct, inputs.CircuitBreaker, inputs.CBDrawdownCooldownMinutes = 0, nil, nil
	inputs.CBLossStreakThreshold, inputs.CBLossStreakCooldownMinutes = nil, nil
	inputs.Paused, inputs.IntervalSeconds, inputs.NotifyRatchetTriggers, inputs.LLMEntryAnalysis, inputs.DIMomentumAlert = false, 0, nil, nil, nil
	document := map[string]any{"strategy": inputs, "atr_method": resolveATRMethod(sc, cfg), "market_feed": cfg.marketFeedMode()}
	if rc != nil {
		resolved := regimeConfigForStrategy(sc, rc)
		document["regime"] = map[string]any{"enabled": resolved.Enabled, "period": resolved.Period, "adx_threshold": resolved.ADXThreshold,
			"timeframe": normalizeRegimeTimeframe(resolved.Timeframe), "windows": resolved.Windows}
	}
	return settingsDigestOf(document)
}

func (s *engineShadow) sync(cfg *Config) {
	type wanted struct {
		digest, reason string
		compares       bool
	}
	shadowed := map[string]wanted{}
	for _, sc := range cfg.Strategies {
		if plan := strategyEngineByConfig(sc, cfg); plan.Own.shadow() {
			shadowed[sc.ID] = wanted{strategyEngineInputsDigest(sc, cfg), plan.Reason, plan.compares()}
		}
	}
	now := time.Now().UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, session := range s.sessions {
		if _, on := shadowed[id]; !on && session.Status != engineSessionEnded {
			session.Status, session.EndedAt = engineSessionEnded, &now
			fmt.Printf("[engine-shadow] %s session=%d ended\n", id, session.Session)
		}
	}
	for _, id := range sortedStringKeys(shadowed) {
		want := shadowed[id]
		status := engineSessionCollecting
		if !want.compares {
			status = engineSessionUnsupported
		}
		if session := s.sessions[id]; session != nil && session.Status != engineSessionEnded && want.digest != "" && session.InputsDigest == want.digest {
			session.Status, session.Reason = status, want.reason
			continue
		}
		s.next++
		s.sessions[id] = &engineComparisonView{Status: status, Reason: want.reason, Session: s.next, InputsDigest: want.digest, StartedAt: now}
		fmt.Printf("[engine-shadow] %s session=%d started inputs=%.12s status=%s %s\n", id, s.next, want.digest, status, want.reason)
	}
}

func (s *engineShadow) view(id string) *engineComparisonView {
	s.mu.Lock()
	defer s.mu.Unlock()
	session := s.sessions[id]
	if session == nil {
		return nil
	}
	out := *session
	out.engineComparisonCounts = session.engineComparisonCounts.snapshot()
	out.Regime = session.Regime.snapshot()
	return &out
}

func (s *engineShadow) reader(id string) engineShadowReader {
	s.mu.Lock()
	defer s.mu.Unlock()
	if session := s.sessions[id]; session != nil && session.Status != engineSessionEnded {
		return engineShadowReader{id, session.Session}
	}
	return engineShadowReader{ID: id}
}

func (s *engineShadow) countsLocked(reader engineShadowReader, regime bool) (*engineComparisonView, *engineComparisonCounts) {
	session := s.sessions[reader.ID]
	if session == nil || session.Session != reader.Session || session.Status == engineSessionEnded {
		return nil, nil
	}
	if regime {
		return session, &session.Regime
	}
	return session, &session.engineComparisonCounts
}

func (s *engineShadow) skip(readers []engineShadowReader, regime bool, reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, reader := range readers {
		if _, counts := s.countsLocked(reader, regime); counts != nil {
			counts.Checks++
			counts.miss(reason)
		}
	}
}

func (c *engineComparisonCounts) miss(reason string) {
	if c.NotCompared == nil {
		c.NotCompared = map[string]int64{}
	}
	c.NotCompared[reason]++
}

func (s *engineShadow) submit(job *engineShadowJob) {
	s.mu.Lock()
	defer s.mu.Unlock()
	current := job.readers[:0:0]
	for _, reader := range job.readers {
		if _, counts := s.countsLocked(reader, job.regime); counts != nil {
			counts.Checks++
			counts.Pending++
			current = append(current, reader)
		}
	}
	if len(current) == 0 {
		return
	}
	job.readers = current
	s.pending++
	select {
	case s.queue <- job:
		job.timer = time.AfterFunc(s.deadline, func() { s.settle(job, engineComparison{Outcome: engineOutcomeTimedOut}) })
	default:
		s.settleLocked(job, engineComparison{Outcome: engineOutcomeSaturated})
	}
}

func (s *engineShadow) settle(job *engineShadowJob, result engineComparison) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settleLocked(job, result)
}

func (s *engineShadow) settleLocked(job *engineShadowJob, result engineComparison) {
	if job.settled {
		return
	}
	job.settled, job.compare, job.snapshot = true, nil, nil
	if job.timer != nil {
		job.timer.Stop()
	}
	s.pending--
	now := time.Now().UTC()
	for _, reader := range job.readers {
		session, counts := s.countsLocked(reader, job.regime)
		if counts == nil {
			continue
		}
		counts.Pending--
		if result.GoFailed {
			counts.GoErrors++
		}
		switch result.Outcome {
		case engineOutcomeMatched, engineOutcomeDiffering, engineOutcomeInput:
			counts.Compared++
			if result.Outcome == engineOutcomeMatched {
				counts.Matched++
			}
			if !job.regime {
				session.Coverage.add(result.Coverage)
			}
		default:
			counts.miss(result.Outcome)
		}
		if result.Outcome == engineOutcomeDiffering {
			counts.Differing++
		}
		if len(result.Differences) > 0 {
			counts.LastDifference = &engineComparisonDifference{now, job.bar, result.Differences[0]}
		}
		if len(result.Inputs) > 0 {
			counts.InputMismatch++
			last := result.Inputs[0]
			last.At, last.Bar = now, job.bar
			counts.LastInputMismatch = &last
		}
		logEngineComparison(reader, job, result)
	}
}

func logEngineComparison(reader engineShadowReader, job *engineShadowJob, result engineComparison) {
	kind := "check"
	if job.regime {
		kind = "regime"
	}
	prefix := fmt.Sprintf("[engine-shadow] %s session=%d %s bar=%s", reader.ID, reader.Session, kind, job.bar)
	for i, d := range result.Differences {
		if i == engineShadowLoggedFields {
			fmt.Printf("%s and %d more fields differ\n", prefix, len(result.Differences)-i)
			break
		}
		fmt.Printf("%s field=%s python=%s go=%s\n", prefix, d.Field, d.Python, d.Go)
	}
	for _, d := range result.Inputs {
		fmt.Printf("%s input=%s python=%s go=%s decision_changes=%t\n", prefix, d.Field, d.Python, d.Go, d.DecisionChanges)
	}
	switch result.Outcome {
	case engineOutcomeMatched, engineOutcomeDiffering, engineOutcomeInput:
	default:
		fmt.Printf("%s not compared: %s\n", prefix, result.Outcome)
	}
}

func (s *engineShadow) take(job *engineShadowJob) (func(*engineCycle) engineComparison, *marketSnapshot) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return job.compare, job.snapshot
}

func (s *engineShadow) run(ctx context.Context) {
	var cycle *engineCycle
	for {
		select {
		case <-ctx.Done():
			return
		case job := <-s.queue:
			if compare, snapshot := s.take(job); compare != nil {
				if cycle == nil || cycle.snapshot != snapshot {
					cycle = newEngineCycle(snapshot)
				}
				s.settle(job, guardEngineComparison(compare, cycle))
			}
			if len(s.queue) == 0 {
				cycle = nil
			}
		}
	}
}

func guardEngineComparison(compare func(*engineCycle) engineComparison, cycle *engineCycle) (result engineComparison) {
	defer func() {
		if r := recover(); r != nil {
			fmt.Printf("[engine-shadow] comparison panic: %v\n%s\n", r, debug.Stack())
			result = engineGoFailure(fmt.Errorf("comparison panic: %v", r))
		}
	}()
	return compare(cycle)
}

func (s *engineShadow) drain() {
	limit := time.Now().Add(s.deadline)
	for time.Now().Before(limit) {
		s.mu.Lock()
		pending := s.pending
		s.mu.Unlock()
		if pending == 0 {
			break
		}
		time.Sleep(engineShadowDrainPoll)
	}
	s.mu.Lock()
	ids := sortedStringKeys(s.sessions)
	s.mu.Unlock()
	for _, id := range ids {
		v := s.view(id)
		fmt.Printf("[engine-shadow] %s session=%d summary: checks=%d compared=%d matched=%d differing=%d input_mismatch=%d not_compared=%v complete=%t; regime checks=%d compared=%d matched=%d differing=%d not_compared=%v\n",
			id, v.Session, v.Checks, v.Compared, v.Matched, v.Differing, v.InputMismatch, v.NotCompared, v.Complete,
			v.Regime.Checks, v.Regime.Compared, v.Regime.Matched, v.Regime.Differing, v.Regime.NotCompared)
	}
}

func engineGoFailure(err error) engineComparison {
	return engineComparison{Outcome: engineOutcomeDiffering, GoFailed: true, Differences: []engineFieldDifference{{Field: "error", Python: `""`, Go: engineValueText(err.Error())}}}
}

type engineCheckCapture struct {
	reader engineShadowReader
	input  *engineCheckInput
	err    error
	bar    string
	lot    hlLotLookup
	books  *engineBooks
}

func engineSignalBar(entry feedStrategyRequirement, snapshot *marketSnapshot) string {
	if snapshot != nil {
		if key := snapshot.keys[entry.Signal]; key != nil && len(key.Bars) > 0 {
			return entry.Signal.PayloadID() + "@" + time.UnixMilli(key.Bars[len(key.Bars)-1].OpenMs).UTC().Format(time.RFC3339)
		}
	}
	return entry.Signal.PayloadID()
}

func captureEngineCheck(sc StrategyConfig, posCtx PositionCtx, rc *RegimeConfig, atrMethod string, mark float64, side regimeSideResolution, feed *marketFeedContext, market *marketPayload) (out *engineCheckCapture) {
	out = &engineCheckCapture{reader: strategyEngineShadows.reader(sc.ID)}
	if out.reader.Session == 0 {
		return nil
	}
	defer func() {
		if r := recover(); r != nil {
			fmt.Printf("[engine-shadow] %s capture panic: %v\n%s\n", sc.ID, r, debug.Stack())
			out.err = fmt.Errorf("capture panic: %v", r)
		}
	}()
	entry, _ := feed.entryFor(sc.ID)
	out.bar = engineSignalBar(entry, feed.Snapshot)
	out.lot = feed.lotReading(hyperliquidSymbol(sc.Args))
	if needs := entry.bookNeeds(); len(needs) > 0 && market != nil {
		out.books = &engineBooks{Refused: market.L2BooksRefused, Sections: make(map[string]marketL2BookPayload, len(needs))}
		for key := range needs {
			if section, ok := market.L2Books[key.PayloadID()]; ok {
				out.books.Sections[key.PayloadID()] = section
			}
		}
	}
	out.input, _, out.err = prepareEngineCheck(sc, posCtx, rc, atrMethod, mark, side, feed)
	return out
}

type enginePythonCheck struct {
	Raw     engineRawOutput
	Err     string
	Crashed bool
}

func submitEngineComparison(choice strategyEngineChoice, id string, capture *engineCheckCapture, python enginePythonCheck) {
	switch {
	case capture != nil:
		capture.submit(python)
	case choice.Compare:
		skipEngineComparison(choice, id, engineOutcomeNoEvidence)
	default:
		skipEngineComparison(choice, id, engineOutcomeUnsupported)
	}
}

func (c *engineCheckCapture) submit(python enginePythonCheck) {
	job := &engineShadowJob{readers: []engineShadowReader{c.reader}, bar: c.bar}
	if c.input != nil {
		job.snapshot = c.input.snapshot
	}
	job.compare = func(cycle *engineCycle) engineComparison { return c.compare(python, cycle) }
	strategyEngineShadows.submit(job)
}

func skipEngineComparison(choice strategyEngineChoice, id, reason string) {
	if choice.shadow() {
		strategyEngineShadows.skip([]engineShadowReader{strategyEngineShadows.reader(id)}, false, reason)
	}
}

func (c *engineCheckCapture) compare(python enginePythonCheck, cycle *engineCycle) engineComparison {
	if python.Crashed {
		return engineComparison{Outcome: engineOutcomePythonFailed}
	}
	if python.Err != "" {
		if c.err == nil {
			if _, _, err := c.input.decide(cycle, c.lot, c.books); err == nil {
				return engineComparison{Outcome: engineOutcomeDiffering, Differences: []engineFieldDifference{{Field: "error", Python: engineValueText(python.Err), Go: `""`}}}
			}
		}
		return engineComparison{Outcome: engineOutcomePythonFailed}
	}
	raw, err := python.Raw.document()
	var received HyperliquidResult
	if err == nil {
		err = json.Unmarshal(raw, &received)
	}
	if err != nil {
		return engineComparison{Outcome: engineOutcomeNoEvidence}
	}
	partial := received.CloseFraction > 0 && received.CloseFraction < 1 || received.CloseGate != ""
	if partial && received.Mode == string(ScopeLive) && received.CloseGateInput == nil {
		return engineComparison{Outcome: engineOutcomeNoEvidence}
	}
	if c.err != nil {
		return engineGoFailure(c.err)
	}
	coverage := c.coverage(&received)
	used, inputs := c.lot, []engineInputMismatch(nil)
	if gate := received.CloseGateInput; gate != nil {
		used = hlLotLookup{Known: gate.LotDecimals != nil, Coin: c.input.symbol, Kind: hlLotCold, Reason: "Python resolved no lot size"}
		if used.Known {
			used.SzDecimals = *gate.LotDecimals
		}
		if used.Known != c.lot.Known || used.Known && used.SzDecimals != c.lot.SzDecimals {
			inputs = append(inputs, engineInputMismatch{engineFieldDifference: engineFieldDifference{Field: "lot_decimals", Python: engineLotText(used), Go: engineLotText(c.lot)}})
		}
	}
	mismatch, err := c.bookMismatch(cycle)
	if err != nil {
		return engineGoFailure(err).covering(coverage)
	}
	inputs = append(inputs, mismatch...)
	decided, _, err := c.input.decide(cycle, used, c.books)
	if err != nil {
		result := engineGoFailure(err).covering(coverage)
		result.Inputs = inputs
		return result
	}
	differences, err := compareEngineResults(raw, decided)
	if err != nil {
		return engineComparison{Outcome: engineOutcomeNoEvidence}
	}
	result := engineComparison{Outcome: engineOutcomeMatched, Differences: differences, Inputs: inputs, Coverage: coverage}
	if len(inputs) > 0 {
		result.Outcome = engineOutcomeInput
		changes := c.decisionChanges(cycle, decided)
		for i := range inputs {
			inputs[i].DecisionChanges = changes
		}
	}
	if len(differences) > 0 {
		result.Outcome = engineOutcomeDiffering
	}
	return result
}

func (r engineComparison) covering(c engineComparisonCoverage) engineComparison {
	r.Coverage = c
	return r
}

func engineLotText(lot hlLotLookup) string {
	if lot.Known {
		return fmt.Sprint(lot.SzDecimals)
	}
	return "unknown: " + lot.Reason
}

func (c *engineCheckCapture) decisionChanges(cycle *engineCycle, decided *HyperliquidResult) bool {
	own, _, err := c.input.decide(cycle, c.lot, nil)
	if err != nil {
		return true
	}
	raw, err := json.Marshal(own)
	if err != nil {
		return true
	}
	differences, err := compareEngineResults(raw, decided)
	return err != nil || len(differences) > 0
}

func (c *engineCheckCapture) bookMismatch(cycle *engineCycle) ([]engineInputMismatch, error) {
	if c.books == nil {
		return nil, nil
	}
	own, err := cycle.sealedSections(c.input.entry)
	if err != nil {
		return nil, err
	}
	received, err := decodeEngineBooks(*c.books)
	if err != nil {
		return nil, err
	}
	var out []engineInputMismatch
	for _, field := range []string{engineBookGroup, "l2_books_refused"} {
		if !reflect.DeepEqual(own[field], received[field]) {
			out = append(out, engineInputMismatch{engineFieldDifference: engineFieldDifference{Field: field, Python: engineValueText(received[field]), Go: engineValueText(own[field])}})
		}
	}
	return out, nil
}

func (c *engineCheckCapture) coverage(python *HyperliquidResult) engineComparisonCoverage {
	var out engineComparisonCoverage
	switch {
	case c.input.pos.Quantity <= 0:
		out.Flat = 1
	case c.input.pos.Side == "short":
		out.Short = 1
	default:
		out.Long = 1
	}
	if python.CloseGateInput != nil {
		out.PartialClose = 1
	}
	if python.CloseGate != "" {
		out.GatedClose = 1
	}
	if python.CloseFraction >= 1 {
		out.FullClose = 1
	}
	if c.lot.Known {
		out.KnownLot = 1
	}
	return out
}

func engineRegimeReaders(ids []string) []engineShadowReader {
	readers := make([]engineShadowReader, 0, len(ids))
	for _, id := range ids {
		if reader := strategyEngineShadows.reader(id); reader.Session != 0 {
			readers = append(readers, reader)
		}
	}
	return readers
}

func submitRegimeComparison(readers []engineShadowReader, req regimeBundleRequest, snapshot *marketSnapshot, python *RegimeBundle, pythonErr error) {
	if len(readers) == 0 {
		return
	}
	bar := req.Key.Symbol + "|" + req.Key.Timeframe
	if python != nil && python.BarTime != "" {
		bar += "@" + python.BarTime
	}
	if pythonErr == nil && python == nil {
		pythonErr = errors.New("no bundle")
	}
	strategyEngineShadows.submit(&engineShadowJob{readers: readers, regime: true, bar: bar, snapshot: snapshot, compare: func(cycle *engineCycle) engineComparison {
		if pythonErr != nil {
			return engineComparison{Outcome: engineOutcomePythonFailed}
		}
		engine, err := runRegimeBundleEngine(req, cycle, python.At)
		if err != nil {
			return engineGoFailure(err)
		}
		differences, err := engineDocumentDifferences(comparableRegimeBundle(python), comparableRegimeBundle(engine))
		if err != nil {
			return engineGoFailure(err)
		}
		if len(differences) > 0 {
			return engineComparison{Outcome: engineOutcomeDiffering, Differences: differences}
		}
		return engineComparison{Outcome: engineOutcomeMatched}
	}})
}
