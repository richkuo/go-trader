package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"reflect"
	"sort"
	"strings"
	"time"
)

const (
	llmEntryAnalysisScript    = "shared_scripts/llm_review.py"
	llmEntryAnalysisAPIKeyEnv = "ANTHROPIC_API_KEY"

	llmEntryAnalysisDefaultModel    = "claude-opus-5-5"
	llmEntryAnalysisDefaultRounds   = 1
	llmEntryAnalysisMaxRounds       = 3
	llmEntryAnalysisDefaultTimeoutS = 120
	llmEntryAnalysisMaxTimeoutS     = 600

	llmEntryAnalysisWordCap = 55

	llmEntryAnalysisQueueCap      = 16
	llmEntryAnalysisMaxConcurrent = 2

	llmEntryAnalysisUsageStderrPrefix = "llm_review_usage "
)

type LLMEntryAnalysisConfig struct {
	Enabled         bool   `json:"enabled,omitempty"`
	Model           string `json:"model,omitempty"`
	MaxDebateRounds *int   `json:"max_debate_rounds,omitempty"`
	TimeoutS        int    `json:"timeout_s,omitempty"`
	NotifyDM        *bool  `json:"notify_dm,omitempty"`
	NotifyChannel   *bool  `json:"notify_channel,omitempty"`
}

func (sc *StrategyConfig) llmNotifyDM() bool {
	if sc == nil || sc.LLMEntryAnalysis == nil || sc.LLMEntryAnalysis.NotifyDM == nil {
		return true
	}
	return *sc.LLMEntryAnalysis.NotifyDM
}

func (sc *StrategyConfig) llmNotifyChannel() bool {
	if sc == nil || sc.LLMEntryAnalysis == nil || sc.LLMEntryAnalysis.NotifyChannel == nil {
		return false
	}
	return *sc.LLMEntryAnalysis.NotifyChannel
}

func (sc *StrategyConfig) LLMEntryAnalysisEnabled() bool {
	return sc != nil && sc.LLMEntryAnalysis != nil && sc.LLMEntryAnalysis.Enabled
}

type llmEntryAnalysisParams struct {
	Model           string
	MaxDebateRounds int
	Timeout         time.Duration
	NotifyDM        bool
	NotifyChannel   bool
}

func resolveLLMEntryAnalysisParams(sc StrategyConfig) llmEntryAnalysisParams {
	p := llmEntryAnalysisParams{
		Model:           llmEntryAnalysisDefaultModel,
		MaxDebateRounds: llmEntryAnalysisDefaultRounds,
		Timeout:         llmEntryAnalysisDefaultTimeoutS * time.Second,
		NotifyDM:        sc.llmNotifyDM(),
		NotifyChannel:   sc.llmNotifyChannel(),
	}
	c := sc.LLMEntryAnalysis
	if c == nil {
		return p
	}
	if strings.TrimSpace(c.Model) != "" {
		p.Model = strings.TrimSpace(c.Model)
	}
	if c.MaxDebateRounds != nil {
		p.MaxDebateRounds = *c.MaxDebateRounds
	}
	if c.TimeoutS > 0 {
		p.Timeout = time.Duration(c.TimeoutS) * time.Second
	}
	return p
}

func validateLLMEntryAnalysis(prefix string, sc StrategyConfig) []string {
	c := sc.LLMEntryAnalysis
	if c == nil {
		return nil
	}
	var errs []string
	if c.TimeoutS < 0 || c.TimeoutS > llmEntryAnalysisMaxTimeoutS {
		errs = append(errs, fmt.Sprintf("%s: llm_entry_analysis.timeout_s must be in [0, %d] (0 = default %ds), got %d",
			prefix, llmEntryAnalysisMaxTimeoutS, llmEntryAnalysisDefaultTimeoutS, c.TimeoutS))
	}
	if c.MaxDebateRounds != nil && (*c.MaxDebateRounds < 0 || *c.MaxDebateRounds > llmEntryAnalysisMaxRounds) {
		errs = append(errs, fmt.Sprintf("%s: llm_entry_analysis.max_debate_rounds must be in [0, %d], got %d",
			prefix, llmEntryAnalysisMaxRounds, *c.MaxDebateRounds))
	}
	return errs
}

func llmEntryAnalysisConfigEqual(a, b *LLMEntryAnalysisConfig) bool {
	return reflect.DeepEqual(a, b)
}

func formatLLMEntryAnalysis(c *LLMEntryAnalysisConfig) string {
	if c == nil || !c.Enabled {
		return "off"
	}
	p := resolveLLMEntryAnalysisParams(StrategyConfig{LLMEntryAnalysis: c})
	return fmt.Sprintf("on(model=%s, rounds=%d, timeout=%s, dm=%t, channel=%t)",
		p.Model, p.MaxDebateRounds, p.Timeout, p.NotifyDM, p.NotifyChannel)
}

type llmEntryAnalysisJob struct {
	StrategyID  string
	Symbol      string
	Platform    string
	StratType   string
	PaperSource string
	PositionID  string
	Side        string
	EntryPrice  float64
	Quantity    float64
	Leverage    float64
	EntryATR    float64
	Timeframe   string
	Regime      string
	IsLive      bool
	Params      llmEntryAnalysisParams
	Engine      string
	Lease       pythonToolLease
	HLReads     hlReadSelection
	Input       []byte
	InputErr    error
}

var llmEntryAnalysisEnqueue func(job llmEntryAnalysisJob) bool

func queueLLMEntryAnalysisIfOpened(sc StrategyConfig, s *StrategyState, symbol string, tradesExecuted int, openTrade *Trade, indicators map[string]interface{}) {
	if llmEntryAnalysisEnqueue == nil || s == nil || !sc.LLMEntryAnalysisEnabled() {
		return
	}
	if openTrade == nil || tradesExecuted != 1 {
		return
	}
	pos, ok := s.Positions[symbol]
	if !ok || pos == nil || pos.LLMAnalysisRequested {
		return
	}
	pos.LLMAnalysisRequested = true
	engine, _ := currentModelCalls().route(sc.Platform)
	var lease pythonToolLease
	if engine != supportJobEngineGo {
		lease = admitPythonTool(pythonToolEntryReview)
		if err := lease.refusal(pythonToolEntryReview); err != nil {
			log.Printf("[WARN] [llm-analysis] %s %s: the %v; this entry gets no review (advisory only, no trade impact)", s.ID, symbol, err)
			return
		}
	}
	job := llmEntryAnalysisJob{
		StrategyID:  s.ID,
		Symbol:      symbol,
		Platform:    sc.Platform,
		StratType:   sc.Type,
		PaperSource: sc.PaperSource,
		PositionID:  ensurePositionTradeID(s.ID, symbol, pos),
		Side:        pos.Side,
		EntryPrice:  pos.AvgCost,
		Quantity:    pos.Quantity,
		Leverage:    pos.Leverage,
		EntryATR:    pos.EntryATR,
		Timeframe:   llmEntryAnalysisTimeframe(sc),
		Regime:      pos.Regime,
		IsLive:      isLiveArgs(sc.Args),
		Params:      resolveLLMEntryAnalysisParams(sc),
		Engine:      engine,
		Lease:       lease,
		HLReads:     currentHLReadSelection(),
	}
	job.Input, job.InputErr = llmEntryAnalysisInput(job, indicators)
	if !llmEntryAnalysisEnqueue(job) {
		log.Printf("[WARN] [llm-analysis] queue full, dropping analysis for %s %s (advisory only, no trade impact)", s.ID, symbol)
	}
}

func llmEntryAnalysisTimeframe(sc StrategyConfig) string {
	if sc.Timeframe != "" {
		return sc.Timeframe
	}
	if len(sc.Args) >= 3 {
		return sc.Args[2]
	}
	return "1h"
}

type LLMEntryAnalysisUsage struct {
	Calls        int `json:"calls"`
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
}

type LLMEntryAnalysisResult struct {
	Verdict    string                 `json:"verdict"`
	Rationale  string                 `json:"rationale"`
	PerAnalyst map[string]string      `json:"per_analyst,omitempty"`
	Model      string                 `json:"model,omitempty"`
	Usage      *LLMEntryAnalysisUsage `json:"usage,omitempty"`
	Error      string                 `json:"error,omitempty"`
}

var llmEntryAnalysisVerdicts = map[string]bool{"bullish": true, "bearish": true, "mixed": true}

func decodeLLMEntryAnalysisUsage(raw []byte) *LLMEntryAnalysisUsage {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	var u LLMEntryAnalysisUsage
	if err := json.Unmarshal([]byte(trimmed), &u); err != nil {
		return nil
	}
	if u.Calls < 0 || u.InputTokens < 0 || u.OutputTokens < 0 {
		return nil
	}
	return &u
}

func llmEntryAnalysisReportedUsage(stdout, stderr []byte) *LLMEntryAnalysisUsage {
	var wire struct {
		Usage json.RawMessage `json:"usage"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(stdout))), &wire); err == nil {
		if u := decodeLLMEntryAnalysisUsage(wire.Usage); u != nil {
			return u
		}
	}
	var last *LLMEntryAnalysisUsage
	for _, line := range strings.Split(string(stderr), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, llmEntryAnalysisUsageStderrPrefix) {
			continue
		}
		if u := decodeLLMEntryAnalysisUsage([]byte(strings.TrimPrefix(line, llmEntryAnalysisUsageStderrPrefix))); u != nil {
			last = u
		}
	}
	return last
}

func llmEntryAnalysisStderrLine(stderr []byte) string {
	var kept []string
	for _, line := range strings.Split(string(stderr), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), llmEntryAnalysisUsageStderrPrefix) {
			continue
		}
		kept = append(kept, line)
	}
	return firstLine([]byte(redactModelCallText(strings.Join(kept, "\n"))))
}

type llmEntryAnalysisFailure struct {
	err   error
	usage *LLMEntryAnalysisUsage
}

func (f *llmEntryAnalysisFailure) Error() string { return f.err.Error() }

func (f *llmEntryAnalysisFailure) Unwrap() error { return f.err }

func llmEntryAnalysisFailureUsage(err error) *LLMEntryAnalysisUsage {
	var f *llmEntryAnalysisFailure
	if errors.As(err, &f) {
		return f.usage
	}
	return nil
}

func formatLLMEntryAnalysisUsage(u *LLMEntryAnalysisUsage) string {
	if u == nil {
		return "usage unavailable"
	}
	return fmt.Sprintf("usage calls=%d input_tokens=%d output_tokens=%d", u.Calls, u.InputTokens, u.OutputTokens)
}

func parseLLMEntryAnalysisOutput(stdout []byte) (*LLMEntryAnalysisResult, error) {
	trimmed := strings.TrimSpace(string(stdout))
	if trimmed == "" {
		return nil, fmt.Errorf("empty output")
	}
	var wire struct {
		LLMEntryAnalysisResult
		Usage json.RawMessage `json:"usage"`
	}
	if err := json.Unmarshal([]byte(trimmed), &wire); err != nil {
		return nil, fmt.Errorf("parse output: %w", err)
	}
	res := wire.LLMEntryAnalysisResult
	res.Usage = decodeLLMEntryAnalysisUsage(wire.Usage)
	if res.Error != "" {
		return nil, fmt.Errorf("pipeline error: %s", res.Error)
	}
	res.Verdict = strings.ToLower(strings.TrimSpace(res.Verdict))
	if !llmEntryAnalysisVerdicts[res.Verdict] {
		return nil, fmt.Errorf("invalid verdict %q (want bullish/bearish/mixed)", res.Verdict)
	}
	res.Rationale = truncateToWordCap(res.Rationale, llmEntryAnalysisWordCap)
	for k, v := range res.PerAnalyst {
		res.PerAnalyst[k] = truncateToWordCap(v, llmEntryAnalysisWordCap)
	}
	return &res, nil
}

func truncateToWordCap(text string, n int) string {
	words := strings.Fields(text)
	if len(words) <= n {
		return strings.Join(words, " ")
	}
	return strings.Join(words[:n], " ") + " …"
}

func formatLLMEntryAnalysisDigest(job llmEntryAnalysisJob, res *LLMEntryAnalysisResult, plainText bool) string {
	mode := "paper"
	if job.IsLive {
		mode = "live"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "🧠 LLM entry analysis — [%s] %s %s @ $%.2f (%s)\n",
		job.StrategyID, strings.ToUpper(job.Side), job.Symbol, job.EntryPrice, mode)
	if plainText {
		fmt.Fprintf(&b, "Verdict: %s — %s", strings.ToUpper(res.Verdict), res.Rationale)
	} else {
		fmt.Fprintf(&b, "**Verdict: %s** — %s", strings.ToUpper(res.Verdict), res.Rationale)
	}
	keys := make([]string, 0, len(res.PerAnalyst))
	for k := range res.PerAnalyst {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(&b, "\n• %s: %s", k, res.PerAnalyst[k])
	}
	return b.String()
}

type llmReviewInput struct {
	StrategyID      string                 `json:"strategy_id"`
	Symbol          string                 `json:"symbol"`
	Platform        string                 `json:"platform"`
	Type            string                 `json:"type"`
	Side            string                 `json:"side"`
	EntryPrice      float64                `json:"entry_price"`
	Quantity        float64                `json:"quantity"`
	Leverage        float64                `json:"leverage,omitempty"`
	EntryATR        float64                `json:"entry_atr,omitempty"`
	Timeframe       string                 `json:"timeframe"`
	Regime          string                 `json:"regime,omitempty"`
	IsLive          bool                   `json:"is_live"`
	Indicators      map[string]interface{} `json:"indicators,omitempty"`
	Model           string                 `json:"model"`
	MaxDebateRounds int                    `json:"max_debate_rounds"`
	WordCap         int                    `json:"word_cap"`
}

func llmEntryAnalysisInput(job llmEntryAnalysisJob, indicators map[string]interface{}) ([]byte, error) {
	input, err := json.Marshal(llmReviewInput{
		StrategyID:      job.StrategyID,
		Symbol:          job.Symbol,
		Platform:        job.Platform,
		Type:            job.StratType,
		Side:            job.Side,
		EntryPrice:      job.EntryPrice,
		Quantity:        job.Quantity,
		Leverage:        job.Leverage,
		EntryATR:        job.EntryATR,
		Timeframe:       job.Timeframe,
		Regime:          job.Regime,
		IsLive:          job.IsLive,
		Indicators:      indicators,
		Model:           job.Params.Model,
		MaxDebateRounds: job.Params.MaxDebateRounds,
		WordCap:         llmEntryAnalysisWordCap,
	})
	if err != nil {
		return nil, fmt.Errorf("marshal input: %w", err)
	}
	return input, nil
}

func runEntryAnalysis(ctx context.Context, job llmEntryAnalysisJob) (*LLMEntryAnalysisResult, error) {
	if job.InputErr != nil {
		return nil, job.InputErr
	}
	if job.Engine == supportJobEngineGo {
		return runGoEntryAnalysis(ctx, job)
	}
	return runLLMEntryAnalysisScript(ctx, job)
}

func runLLMEntryAnalysisScript(ctx context.Context, job llmEntryAnalysisJob) (*LLMEntryAnalysisResult, error) {
	stdout, stderr, runErr := spawnPythonProcess(job.Lease.context(ctx), llmEntryAnalysisScript, nil, job.Input, job.Params.Timeout)
	res, parseErr := parseLLMEntryAnalysisOutput(stdout)
	var failErr error
	switch {
	case parseErr != nil && runErr != nil:
		failErr = fmt.Errorf("%v: %v (stderr: %s)", runErr, parseErr, llmEntryAnalysisStderrLine(stderr))
	case parseErr != nil:
		failErr = parseErr
	case runErr != nil:
		failErr = fmt.Errorf("%v (stderr: %s)", runErr, llmEntryAnalysisStderrLine(stderr))
	}
	if failErr != nil {
		return nil, &llmEntryAnalysisFailure{err: failErr, usage: llmEntryAnalysisReportedUsage(stdout, stderr)}
	}
	return res, nil
}

func firstLine(b []byte) string {
	s := strings.TrimSpace(string(b))
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}

type llmEntryAnalysisWorker struct {
	jobs         chan llmEntryAnalysisJob
	runner       func(ctx context.Context, job llmEntryAnalysisJob) (*LLMEntryAnalysisResult, error)
	stampVerdict func(job llmEntryAnalysisJob, verdict string)
	notify       func(job llmEntryAnalysisJob, res *LLMEntryAnalysisResult)
}

func newLLMEntryAnalysisWorker(
	runner func(ctx context.Context, job llmEntryAnalysisJob) (*LLMEntryAnalysisResult, error),
	stampVerdict func(job llmEntryAnalysisJob, verdict string),
	notify func(job llmEntryAnalysisJob, res *LLMEntryAnalysisResult),
) *llmEntryAnalysisWorker {
	return &llmEntryAnalysisWorker{
		jobs:         make(chan llmEntryAnalysisJob, llmEntryAnalysisQueueCap),
		runner:       runner,
		stampVerdict: stampVerdict,
		notify:       notify,
	}
}

func (w *llmEntryAnalysisWorker) Enqueue(job llmEntryAnalysisJob) bool {
	select {
	case w.jobs <- job:
		return true
	default:
		return false
	}
}

func (w *llmEntryAnalysisWorker) run(ctx context.Context) {
	sem := make(chan struct{}, llmEntryAnalysisMaxConcurrent)
	for {
		select {
		case <-ctx.Done():
			return
		case job := <-w.jobs:
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			go func(job llmEntryAnalysisJob) {
				defer func() { <-sem }()
				w.process(ctx, job)
			}(job)
		}
	}
}

func (w *llmEntryAnalysisWorker) process(ctx context.Context, job llmEntryAnalysisJob) {
	step, known := "analysis", "; "+formatLLMEntryAnalysisUsage(nil)
	defer func() {
		if caught := recover(); caught != nil {
			log.Printf("[llm-analysis] %s %s: %s failed: panic: %s%s; engine=%s", job.StrategyID, job.Symbol, step, modelCallLogText(fmt.Sprint(caught)), known, job.Engine)
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, job.Params.Timeout)
	defer cancel()
	res, err := w.runner(ctx, job)
	if err != nil || res == nil {
		log.Printf("[llm-analysis] %s %s: analysis failed: %s; %s; engine=%s", job.StrategyID, job.Symbol, modelCallLogText(fmt.Sprint(err)), formatLLMEntryAnalysisUsage(llmEntryAnalysisFailureUsage(err)), job.Engine)
		return
	}
	log.Printf("[llm-analysis] %s %s: verdict %s; %s; engine=%s", job.StrategyID, job.Symbol, res.Verdict, formatLLMEntryAnalysisUsage(res.Usage), job.Engine)
	step, known = "digest", ""
	if w.stampVerdict != nil {
		w.stampVerdict(job, res.Verdict)
	}
	if w.notify != nil {
		w.notify(job, res)
	}
}

func anyStrategyUsesLLMEntryAnalysis(cfg *Config) bool {
	if cfg == nil {
		return false
	}
	for i := range cfg.Strategies {
		if cfg.Strategies[i].LLMEntryAnalysisEnabled() {
			return true
		}
	}
	return false
}
