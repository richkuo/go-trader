package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type pythonToolState int

const (
	pythonToolPending pythonToolState = iota
	pythonToolAvailable
	pythonToolDisabled
	pythonToolInterpreterAbsent
)

func (s pythonToolState) String() string {
	switch s {
	case pythonToolAvailable:
		return "available"
	case pythonToolDisabled:
		return "disabled"
	case pythonToolInterpreterAbsent:
		return "interpreter_absent"
	}
	return "pending"
}

const (
	pythonToolPreview             = "preview"
	pythonToolTunerMetadata       = "tuner_metadata"
	pythonToolImprovementMetadata = "improvement_metadata"
	pythonToolTuning              = "tuning"
	pythonToolBacktest            = "backtest"
	pythonToolDrift               = "drift"
	pythonToolTradeMarkAnalysis   = "trade_mark_analysis"
	pythonToolImprovementAnalysis = "improvement_analysis"
	pythonToolEntryReview         = "entry_review"
	pythonToolMomentum            = "momentum"
	pythonToolOptionCandles       = "options_candles"

	pythonToolReasonPending  = "the check of this tool has not finished"
	pythonToolReasonUnused   = "no configured route uses this tool in Python"
	pythonToolReasonOnce     = "not checked in a --once run"
	pythonToolReasonAbsent   = pythonInterpreterPath + " is not installed"
	pythonToolReasonUnusable = pythonInterpreterPath + " is present but is not a usable executable"

	pythonToolReasonSize   = 300
	pythonToolProbeWorkers = 2
	pythonContractSendWait = 5 * time.Second
	pythonToolPollEvery    = 200 * time.Millisecond
	pythonToolCheckWait    = time.Minute
)

var pythonToolLabels = map[string]string{
	pythonToolPreview:             "strategy preview",
	pythonToolTunerMetadata:       "strategy parameter data",
	pythonToolImprovementMetadata: "strategy improvement parameter data",
	pythonToolTuning:              "tuning",
	pythonToolBacktest:            "backtest",
	pythonToolDrift:               "backtest drift",
	pythonToolTradeMarkAnalysis:   "trade mark analysis",
	pythonToolImprovementAnalysis: "strategy improvement analysis",
	pythonToolEntryReview:         "entry review",
	pythonToolMomentum:            "momentum calculation",
	pythonToolOptionCandles:       "option candle read",
}

type pythonToolStatus struct {
	State     pythonToolState
	Reason    string
	CheckedAt time.Time
}

type pythonToolUnavailableError struct {
	Tool   string
	State  pythonToolState
	Reason string
}

func (e *pythonToolUnavailableError) Error() string {
	return firstNonEmpty(pythonToolLabels[e.Tool], e.Tool) + " is unavailable: " + e.Reason
}

func pythonToolUnavailable(err error) bool {
	var refused *pythonToolUnavailableError
	return errors.As(err, &refused)
}

func pythonToolUnchecked(err error) bool {
	var refused *pythonToolUnavailableError
	return errors.As(err, &refused) && refused.State == pythonToolPending
}

type pythonContractGeneration struct {
	Number      int64
	Set         pythonContractSet
	Known       map[pythonContractKey][]string
	Interpreter pythonInterpreterState
	Once        bool
	Tools       map[string]pythonToolStatus
	Required    []pythonRequirementView
}

func newPythonContractGeneration(set pythonContractSet, once bool) *pythonContractGeneration {
	gen := &pythonContractGeneration{Set: set, Known: map[pythonContractKey][]string{}, Interpreter: currentPythonInterpreter(), Once: once, Tools: map[string]pythonToolStatus{}}
	for key, c := range set {
		gen.Known[key] = c.Families
	}
	for _, c := range set.list(pythonContractOptional) {
		gen.Tools[c.Key.Operation] = gen.unchecked()
	}
	for _, c := range set.list(pythonContractRequired) {
		gen.Required = append(gen.Required, c.requirement("passed"))
	}
	return gen
}

func (gen *pythonContractGeneration) unchecked() pythonToolStatus {
	switch {
	case gen.Interpreter == pythonInterpreterAbsent:
		return pythonToolStatus{State: pythonToolInterpreterAbsent, Reason: pythonToolReasonAbsent}
	case gen.Interpreter == pythonInterpreterUnusable:
		return pythonToolStatus{State: pythonToolDisabled, Reason: pythonToolReasonUnusable}
	case gen.Once:
		return pythonToolStatus{Reason: pythonToolReasonOnce}
	}
	return pythonToolStatus{Reason: pythonToolReasonPending}
}

func (gen *pythonContractGeneration) tool(name string) pythonToolStatus {
	if gen == nil {
		return pythonToolStatus{Reason: pythonToolReasonPending}
	}
	if st, ok := gen.Tools[name]; ok {
		return st
	}
	st := gen.unchecked()
	if st.State == pythonToolPending {
		st.Reason = pythonToolReasonUnused
	}
	return st
}

type pythonContractGuard struct {
	active   atomic.Pointer[pythonContractGeneration]
	reported sync.Map
	notify   atomic.Pointer[func(string)]
	sending  sync.WaitGroup

	toolsMu  sync.Mutex
	stopPass context.CancelFunc
	failing  map[string]string
}

var pythonContracts pythonContractGuard

func (g *pythonContractGuard) bind(notify func(string)) { g.notify.Store(&notify) }

func (g *pythonContractGuard) send(msg string) {
	if notify := g.notify.Load(); notify != nil {
		g.sending.Go(func() { (*notify)(msg) })
	}
}

func (g *pythonContractGuard) waitSent(limit time.Duration) {
	done := make(chan struct{})
	go func() {
		g.sending.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(limit):
	}
}

func (g *pythonContractGuard) current() pythonContractSet {
	if gen := g.active.Load(); gen != nil {
		return gen.Set
	}
	return pythonContractSet{}
}

func (g *pythonContractGuard) publish(next *pythonContractGeneration) {
	g.toolsMu.Lock()
	defer g.toolsMu.Unlock()
	if g.stopPass != nil {
		g.stopPass()
		g.stopPass = nil
	}
	next.Number = 1
	if prev := g.active.Load(); prev != nil {
		next.Number = prev.Number + 1
		for key, families := range prev.Known {
			if _, listed := next.Known[key]; !listed {
				next.Known[key] = families
			}
		}
	}
	g.active.Store(next)
}

func (g *pythonContractGuard) storeTool(number int64, name string, st pythonToolStatus) bool {
	g.toolsMu.Lock()
	defer g.toolsMu.Unlock()
	cur := g.active.Load()
	if cur == nil || cur.Number != number {
		return false
	}
	next := *cur
	next.Tools = maps.Clone(cur.Tools)
	next.Tools[name] = st
	g.active.Store(&next)
	return true
}

type pythonToolLease struct {
	tool    string
	refused error
	sent    bool
}

func admitPythonTool(name string) pythonToolLease {
	return pythonToolLease{tool: name, refused: pythonContracts.toolRefusal(name, true)}
}

func (l pythonToolLease) refusal(name string) error {
	switch {
	case l.tool != name:
		return pythonContracts.toolRefusal(name, true)
	case l.refused != nil:
		return l.refused
	case l.sent:
		return nil
	}
	return pythonContracts.toolRefusal(name, false)
}

func paidPythonToolLease(name string) pythonToolLease {
	return pythonToolLease{tool: name, sent: true}
}

type pythonToolLeaseKey struct{}

func (l pythonToolLease) context(ctx context.Context) context.Context {
	return context.WithValue(ctx, pythonToolLeaseKey{}, l)
}

func (g *pythonContractGuard) toolRefusal(name string, admission bool) error {
	st := g.active.Load().tool(name)
	if st.State == pythonToolAvailable || st.State == pythonToolPending && !admission {
		return nil
	}
	return &pythonToolUnavailableError{Tool: name, State: st.State, Reason: st.Reason}
}

func (g *pythonContractGuard) toolPending(name string) bool {
	gen := g.active.Load()
	return gen != nil && !gen.Once && gen.tool(name).State == pythonToolPending
}

func (g *pythonContractGuard) awaitTool(ctx context.Context, name string, limit time.Duration) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	for g.toolPending(name) && ctx.Err() == nil {
		select {
		case <-ctx.Done():
		case <-time.After(pythonToolPollEvery):
		}
	}
}

func admitPythonLaunch(ctx context.Context, script string, args []string) error {
	gen := pythonContracts.active.Load()
	if gen == nil {
		return nil
	}
	key := pythonStrategyKey(script, args)
	families, known := gen.Known[key]
	if !known {
		var use pythonContractUse
		if key, use = pythonContractKeyFor(script, args); use == pythonContractOptional {
			lease, _ := ctx.Value(pythonToolLeaseKey{}).(pythonToolLease)
			return lease.refusal(key.Operation)
		}
		families, known = gen.Known[key]
	}
	if gen.Set == nil {
		return nil
	}
	if !known {
		families = pythonLaunchFamilies(script, args)
	}
	err := pythonFamilies.approveLaunch(ctx, key, families)
	if !known {
		pythonContracts.reportMissed(key, err)
	}
	if err != nil {
		return &venueWriteRefusedError{script: script, detail: err.Error(), read: !venueArgvDispatchesWrite(script, args)}
	}
	return nil
}

func (g *pythonContractGuard) reportMissed(key pythonContractKey, refused error) {
	if _, seen := g.reported.LoadOrStore(key, true); seen {
		return
	}
	result := "The launch continues through its usual safeguards and nothing is sent again."
	if refused != nil {
		result = "The launch is refused, because the proxy check of its client library failed. Nothing was sent, and nothing connects directly."
	}
	msg := fmt.Sprintf("%s was started, but the startup and reload checks did not list it, so its Python contract was never checked. %s Report this message as a defect.", key, result)
	fmt.Printf("[python-contracts] CRITICAL: %s\n", msg)
	g.send("**Python contract missed** " + msg)
}

func (g *pythonContractGuard) startToolPass(parent context.Context) {
	ctx, cancel := context.WithCancel(parent)
	g.toolsMu.Lock()
	gen := g.active.Load()
	if g.stopPass != nil {
		g.stopPass()
	}
	g.stopPass = cancel
	g.toolsMu.Unlock()
	g.sending.Go(func() {
		defer cancel()
		g.runToolPass(ctx, gen)
	})
}

func (g *pythonContractGuard) logWithoutInterpreter() {
	gen := g.active.Load()
	if gen == nil || gen.Interpreter == pythonInterpreterPresent {
		return
	}
	fmt.Printf("[python-contracts] WARN: %s\n", gen.withoutInterpreter(slices.Sorted(maps.Keys(gen.Tools))))
}

func (gen *pythonContractGeneration) withoutInterpreter(tools []string) string {
	return fmt.Sprintf("%s; these optional tools are disabled and trading continues: %s", gen.unchecked().Reason, strings.Join(tools, ", "))
}

type pythonToolFailure struct {
	Name string
	Kind string
	Text string
}

func (g *pythonContractGuard) runToolPass(ctx context.Context, gen *pythonContractGeneration) {
	contracts := gen.Set.list(pythonContractOptional)
	first := []string{pythonToolEntryReview, pythonToolMomentum}
	slices.SortStableFunc(contracts, func(a, b pythonContract) int {
		return cmp.Compare(slices.Index(first, b.Key.Operation), slices.Index(first, a.Key.Operation))
	})
	failures := make([]*pythonToolFailure, len(contracts))
	if gen.Interpreter != pythonInterpreterPresent {
		for i, c := range contracts {
			failures[i] = &pythonToolFailure{Name: c.Key.Operation, Kind: gen.unchecked().Reason}
		}
		g.reportTools(ctx, gen, contracts, failures)
		return
	}
	started := time.Now()
	refused := pythonFamilies.approveEach(ctx, pythonContractFamilies(contracts))
	var next atomic.Int64
	var wg sync.WaitGroup
	for range pythonToolProbeWorkers {
		wg.Go(func() {
			for ctx.Err() == nil {
				i := int(next.Add(1)) - 1
				if i >= len(contracts) {
					return
				}
				c := contracts[i]
				err := refused.of(c.Families)
				for _, p := range c.Probes {
					if err == nil {
						err = runPythonProbe(ctx, c.Key.Script, p)
					}
				}
				if ctx.Err() != nil {
					return
				}
				st := pythonToolStatus{State: pythonToolAvailable, CheckedAt: time.Now().UTC()}
				if err != nil {
					text := cleanPythonDetail(err.Error())
					failures[i] = &pythonToolFailure{Name: c.Key.Operation, Kind: "failed", Text: c.Key.String() + ": " + text}
					st.State, st.Reason = pythonToolDisabled, "its check failed: "+truncateUTF8(strings.Join(strings.Fields(text), " "), pythonToolReasonSize)
				}
				g.storeTool(gen.Number, c.Key.Operation, st)
			}
		})
	}
	wg.Wait()
	if g.reportTools(ctx, gen, contracts, failures) {
		fmt.Printf("[python-contracts] checked %d optional tools in the background in %s\n", len(contracts), time.Since(started).Round(time.Millisecond))
	}
}

func (g *pythonContractGuard) reportTools(ctx context.Context, gen *pythonContractGeneration, contracts []pythonContract, failures []*pythonToolFailure) bool {
	g.toolsMu.Lock()
	if cur := g.active.Load(); cur.Number != gen.Number || ctx.Err() != nil {
		g.toolsMu.Unlock()
		return false
	}
	if g.failing == nil {
		g.failing = map[string]string{}
	}
	var fresh []pythonToolFailure
	var recovered []string
	for i, c := range contracts {
		was := g.failing[c.Key.Operation]
		switch f := failures[i]; {
		case f == nil && was != "":
			delete(g.failing, c.Key.Operation)
			recovered = append(recovered, c.Key.String())
		case f != nil && f.Kind != was:
			g.failing[f.Name] = f.Kind
			fresh = append(fresh, *f)
		}
	}
	g.toolsMu.Unlock()
	for _, key := range recovered {
		fmt.Printf("[python-contracts] optional tool works again: %s\n", key)
	}
	if len(fresh) == 0 {
		return true
	}
	if gen.Interpreter != pythonInterpreterPresent {
		names := make([]string, len(fresh))
		for i, f := range fresh {
			names[i] = f.Name
		}
		slices.Sort(names)
		text := gen.withoutInterpreter(names)
		fmt.Printf("[python-contracts] WARN: %s\n", text)
		g.send("**Optional Python tools disabled** " + text)
		return true
	}
	texts := make([]string, len(fresh))
	for i, f := range fresh {
		texts[i] = f.Text
		fmt.Printf("[python-contracts] WARN: an optional tool failed its check; it is disabled and trading continues: %s\n", strings.Join(strings.Fields(f.Text), " "))
	}
	g.send(fmt.Sprintf("**Optional Python tool check failed** — trading continues, but these tools are disabled. Fix the deploy (`bash scripts/update.sh --restart`), or send a reload after a repair:\n```\n%s\n```", clipPythonFailure(strings.Join(texts, "\n"))))
	return true
}

const (
	pythonSecretRedacted  = "[redacted]"
	pythonSecretMinLength = 4
)

var pythonAccountEnvVars = []string{"HYPERLIQUID_ACCOUNT_ADDRESS", "ROBINHOOD_USERNAME", "TOPSTEP_ACCOUNT_ID"}

func cleanPythonDetail(text string) string {
	token := ""
	if held := pythonStatusToken.Load(); held != nil {
		token = *held
	}
	text = processEgress.redact(tradeFeedbackRedact(redactModelCallText(text), token))
	names := slices.Clone(pythonAccountEnvVars)
	for _, v := range agentInfoEnvVars {
		if v.Secret {
			names = append(names, v.Name)
		}
	}
	for _, name := range names {
		if value := strings.TrimSpace(os.Getenv(name)); len(value) >= pythonSecretMinLength {
			text = regexp.MustCompile("(?i)"+regexp.QuoteMeta(value)).ReplaceAllLiteralString(text, pythonSecretRedacted)
		}
	}
	return maskHLKeyLike(text)
}

var pythonStatusToken atomic.Pointer[string]

func holdPythonStatusToken(cfg *Config) {
	token := cfg.StatusToken
	pythonStatusToken.Store(&token)
}
