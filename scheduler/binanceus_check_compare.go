package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"trading-scheduler/strategyengine"
)

const (
	spotReplayScript    = "shared_scripts/replay_binanceus_checks.py"
	spotReplayChunk     = 40
	spotReplayTimeout   = 3 * time.Minute
	spotReplayStrategy  = "check_strategy"
	spotReplayRegime    = "check_regime"
	compareVerdictEqual = "EQUAL"
	compareVerdictDiff  = "DIFFERENT"
	compareVerdictFail  = "FAILED"
)

type spotReplayCase struct {
	ID     string   `json:"id"`
	Script string   `json:"script"`
	Args   []string `json:"args"`
}

type spotReplayCandles struct {
	Symbol   string `json:"symbol"`
	Interval string `json:"interval"`
	Start    string `json:"start,omitempty"`
	Limit    int    `json:"limit"`
	Body     string `json:"body"`
}

type spotReplayTicker struct {
	Symbol string `json:"symbol"`
	Body   string `json:"body"`
}

type spotReplayFailure struct {
	Path     string `json:"path"`
	Symbol   string `json:"symbol"`
	Interval string `json:"interval"`
	Start    string `json:"start"`
	Status   int    `json:"status"`
	Body     string `json:"body"`
}

type spotReplayReplies struct {
	Markets  string              `json:"markets"`
	Candles  []spotReplayCandles `json:"candles"`
	Tickers  []spotReplayTicker  `json:"tickers,omitempty"`
	Failures []spotReplayFailure `json:"failures,omitempty"`
}

type spotReplayCapture struct {
	Version  int               `json:"version"`
	At       time.Time         `json:"at"`
	CutoffMs int64             `json:"cutoff_ms"`
	Replies  spotReplayReplies `json:"replies"`
}

const spotReplayCaptureVersion = 1

func readSpotReplayCapture(path string) (*spotReplayCapture, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c spotReplayCapture
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, fmt.Errorf("capture %s: %w", path, err)
	}
	if c.Version != spotReplayCaptureVersion || c.At.IsZero() || c.CutoffMs <= 0 || c.Replies.Markets == "" {
		return nil, fmt.Errorf("capture %s is not a complete version %d capture", path, spotReplayCaptureVersion)
	}
	return &c, nil
}

func (c spotReplayCapture) write(path string) error {
	raw, err := json.Marshal(c)
	if err != nil {
		return err
	}
	return os.WriteFile(path, raw, 0o600)
}

func (r *spotReplayReplies) serve(path string, query url.Values) (int, []byte) {
	symbol, interval, start := query.Get("symbol"), query.Get("interval"), query.Get("startTime")
	for _, f := range r.Failures {
		if f.Path == path && f.Symbol == symbol && f.Interval == interval && f.Start == start {
			return f.Status, []byte(f.Body)
		}
	}
	switch {
	case path == binanceUSMarketsPath:
		return http.StatusOK, []byte(r.Markets)
	case interval == "":
		for _, t := range r.Tickers {
			if t.Symbol == symbol {
				return http.StatusOK, []byte(t.Body)
			}
		}
	default:
		limit, _ := strconv.Atoi(query.Get("limit"))
		for _, c := range r.Candles {
			if c.Symbol == symbol && c.Interval == interval && c.Start == start && limit <= c.Limit {
				var rows []json.RawMessage
				if json.Unmarshal([]byte(c.Body), &rows) == nil && start == "" && len(rows) > limit {
					body, _ := json.Marshal(rows[len(rows)-limit:])
					return http.StatusOK, body
				}
				return http.StatusOK, []byte(c.Body)
			}
		}
	}
	return 0, nil
}

type spotReplayResult struct {
	ID     string `json:"id"`
	Stdout string `json:"stdout"`
	Stderr string `json:"stderr"`
	Code   int    `json:"code"`
}

func (r spotReplayResult) failure() string {
	var out struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal([]byte(r.Stdout), &out); err != nil {
		return fmt.Sprintf("exit %d with unreadable output: %.300s", r.Code, strings.TrimSpace(r.Stderr))
	}
	return out.Error
}

func runSpotReplay(cutoffMs int64, replies *spotReplayReplies, cases []spotReplayCase) (map[string]spotReplayResult, error) {
	return runVenueReplay(cutoffMs, replies, cases, nil)
}

func runVenueReplay(cutoffMs int64, replies *spotReplayReplies, cases []spotReplayCase, stdin map[string]string) (map[string]spotReplayResult, error) {
	var (
		mu     sync.Mutex
		errs   []error
		out    = make(map[string]spotReplayResult, len(cases))
		chunks sync.WaitGroup
	)
	for chunk := range slices.Chunk(cases, spotReplayChunk) {
		chunks.Go(func() {
			var got struct {
				Results []spotReplayResult `json:"results"`
			}
			request, err := json.Marshal(map[string]any{"cutoff_ms": cutoffMs, "replies": replies, "cases": chunk, "stdin": stdin})
			if err == nil {
				var stdout, stderr []byte
				if stdout, stderr, err = runPythonWithTimeout(shutdownReadOnlyCtx, spotReplayScript, nil, request, spotReplayTimeout); err != nil {
					err = fmt.Errorf("%w: %.2000s", err, stderr)
				} else {
					err = json.Unmarshal(stdout, &got)
				}
			}
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs = append(errs, err)
				return
			}
			for _, r := range got.Results {
				out[r.ID] = r
			}
		})
	}
	chunks.Wait()
	return out, errors.Join(errs...)
}

type spotReplayRecorder struct {
	mu      sync.Mutex
	replies spotReplayReplies
}

func (r *spotReplayRecorder) received() spotReplayReplies {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.replies
}

func (r *spotReplayRecorder) record(path string, query url.Values, status int, body []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	symbol, interval, start := query.Get("symbol"), query.Get("interval"), query.Get("startTime")
	switch {
	case status != http.StatusOK:
		r.replies.Failures = append(r.replies.Failures, spotReplayFailure{path, symbol, interval, start, status, string(body)})
	case path == binanceUSMarketsPath:
		r.replies.Markets = string(body)
	case interval == "":
		r.replies.Tickers = append(r.replies.Tickers, spotReplayTicker{symbol, string(body)})
	default:
		limit, _ := strconv.Atoi(query.Get("limit"))
		r.replies.Candles = append(r.replies.Candles, spotReplayCandles{symbol, interval, start, limit, string(body)})
	}
}

type spotCheckCase struct {
	id  string
	sc  StrategyConfig
	pos PositionCtx
	atr string
}

func (c spotCheckCase) replay(rc *RegimeConfig) (spotReplayCase, error) {
	args, err := spotCheckScriptArgs(c.sc, c.pos, rc, c.atr)
	return spotReplayCase{ID: c.id, Script: spotReplayStrategy, Args: args}, err
}

type spotCaseVerdict struct {
	verdict     string
	detail      string
	differences []engineFieldDifference
}

func spotFailedVerdict(python string, engine error) spotCaseVerdict {
	if python == "" {
		python = "no failure"
	}
	text := "no failure"
	if engine != nil {
		text = engine.Error()
	}
	return spotCaseVerdict{verdict: compareVerdictFail, detail: fmt.Sprintf("python=%s go=%s", python, text)}
}

func spotDifferencesVerdict(differences []engineFieldDifference, err error) spotCaseVerdict {
	switch {
	case err != nil:
		return spotCaseVerdict{verdict: compareVerdictFail, detail: err.Error()}
	case len(differences) > 0:
		return spotCaseVerdict{verdict: compareVerdictDiff, differences: differences}
	}
	return spotCaseVerdict{verdict: compareVerdictEqual}
}

func (c spotCheckCase) compare(rc *RegimeConfig, feed *marketFeedContext, python spotReplayResult) (spotCaseVerdict, *SpotResult) {
	engine, _, err := runSpotEngineCheck(c.sc, c.pos, rc, c.atr, feed)
	if failure := python.failure(); failure != "" || err != nil {
		return spotFailedVerdict(failure, err), nil
	}
	return spotDifferencesVerdict(compareEngineResults(json.RawMessage(python.Stdout), engine)), engine
}

func compareSpotBundle(req regimeBundleRequest, engine *RegimeBundle, engineErr error, python spotReplayResult, now time.Time) spotCaseVerdict {
	failure := python.failure()
	if failure != "" || engineErr != nil {
		return spotFailedVerdict(failure, engineErr)
	}
	bundle, err := parseRegimeBundleOutput(req.Key, []byte(python.Stdout), now)
	if err != nil {
		return spotFailedVerdict(err.Error(), nil)
	}
	if req.ClosedHistory {
		bundle.History = parseRegimeBundleHistory(req, []byte(python.Stdout), bundle.BarTime, now)
	}
	return spotDifferencesVerdict(engineDocumentDifferences(comparableRegimeBundle(bundle), comparableRegimeBundle(engine)))
}

func spotCompareStrategies(cfg *Config, catalog bool) ([]StrategyConfig, error) {
	var out []StrategyConfig
	var markets []spotCheckArgs
	for _, sc := range cfg.Strategies {
		if !strategyEngineSpot(sc) {
			continue
		}
		sc.StrategyEngine = strategyEngineGo
		out = append(out, sc)
		if args, ok := parseSpotCheckArgs(sc.Args); ok {
			market := spotCheckArgs{symbol: args.symbol, timeframe: args.timeframe}
			if !slices.Contains(markets, market) {
				markets = append(markets, market)
			}
		}
	}
	if !catalog {
		return out, nil
	}
	entries, err := strategyengine.DefaultCatalog()
	if err != nil {
		return nil, err
	}
	for _, market := range markets {
		for _, name := range entries.Names(strategyengine.KindOpen) {
			entry, err := entries.Entry(strategyengine.KindOpen, name)
			if err != nil || !entry.SupportsPlatform(spotEngineMarket.platform) {
				continue
			}
			args := []string{name, market.symbol, market.timeframe}
			if name == pairsSpreadStrategyName {
				if i := slices.IndexFunc(markets, func(m spotCheckArgs) bool { return m.symbol != market.symbol }); i >= 0 {
					args = append(args, markets[i].symbol)
				}
			}
			out = append(out, StrategyConfig{ID: fmt.Sprintf("catalog:%s:%s:%s", name, market.symbol, market.timeframe), Type: "spot", Platform: regimePlatformBinanceUS,
				Script: spotCheckScript, Args: append(args, "--mode=paper"), StrategyEngine: strategyEngineGo, OpenStrategy: StrategyRef{Name: name}})
		}
	}
	return out, nil
}

func syntheticSpotPosition(sc StrategyConfig, rc *RegimeConfig, feed *marketFeedContext) (PositionCtx, bool) {
	frame, err := feed.spot.candleFrame(spotCandleNeeds(sc, rc).signal)
	if err != nil || len(frame.rows) == 0 {
		return PositionCtx{}, false
	}
	last := frame.rows[len(frame.rows)-1][4]
	pos := PositionCtx{Side: "long", AvgCost: last * 0.98, Quantity: 1, InitialQuantity: 1, EntryATR: last * 0.01, RiskAnchorPrice: last * 0.98}
	if rc != nil && rc.Enabled {
		pos.Regime = globalRegimeStore.PayloadForStrategy(sc, rc).PrimaryLabel(rc)
	}
	return pos, true
}

type spotCompareOptions struct {
	catalog bool
	capture string
	replay  string
}

func compareBinanceUSChecks(w io.Writer, cfg *Config, opts spotCompareOptions) int {
	strategies, err := spotCompareStrategies(cfg, opts.catalog)
	if err != nil {
		fmt.Fprintf(w, "error: %v\n", err)
		return 1
	}
	options := optionCompareStrategies(cfg)
	if len(strategies)+len(options) == 0 {
		fmt.Fprintln(w, "error: the config has no Binance US spot strategy and no IBKR options strategy to compare")
		return 2
	}
	rc := cfg.Regime
	counts := map[string]int{}
	report := func(id string, v spotCaseVerdict) {
		counts[v.verdict]++
		fmt.Fprintln(w, strings.TrimSpace(fmt.Sprintf("%-9s %s %s", v.verdict, id, processEgress.redact(v.detail))))
		for _, d := range v.differences {
			fmt.Fprintf(w, "          %s python=%s go=%s\n", d.Field, d.Python, d.Go)
		}
	}
	var checked []StrategyConfig
	var needs []candleNeed
	for _, sc := range strategies {
		if why := strategyEngineSpotUnsupported(sc, rc); why != "" {
			report(sc.ID, spotCaseVerdict{verdict: compareVerdictFail, detail: why})
			continue
		}
		checked = append(checked, sc)
		needs = append(needs, spotCandleNeeds(sc, rc).needs()...)
	}
	client, recorder, at := binanceUSVenue, &spotReplayRecorder{}, time.Now().UTC()
	if opts.replay != "" {
		capture, err := readSpotReplayCapture(opts.replay)
		if err != nil {
			fmt.Fprintf(w, "error: %v\n", err)
			return 2
		}
		at, recorder.replies = capture.At, capture.Replies
		client.budget.now = func() time.Time { return time.UnixMilli(capture.CutoffMs) }
		client.replay = recorder.replies.serve
		defer func() { client.budget.now, client.replay = time.Now, nil }()
	} else {
		client.record = recorder.record
		defer func() { client.record = nil }()
	}
	plan := newOptionReadPlan(at)
	for _, sc := range options {
		args, _ := parseIBKROptionsArgs(sc.Args)
		plan.add(sc, optionCompareLegs(args.underlying, 1, at))
	}
	needs = append(needs, plan.needs()...)
	bundles := collectRegimeBundleRequests(append(slices.Clone(checked), options...), rc)
	runnable := map[regimeBundleKey]bool{}
	for i := range bundles {
		bundles[i].ClosedHistory = true
		runnable[bundles[i].Key] = true
		needs = append(needs, spotBundleNeed(bundles[i]))
	}

	ctx, cancel := context.WithTimeout(shutdownReadOnlyCtx, client.batchTimeout)
	defer cancel()
	if _, err := client.currentMarkets(ctx, venueRequestTrading); err != nil {
		fmt.Fprintf(w, "error: %s\n", processEgress.redact(err.Error()))
		return 1
	}
	feed := &marketFeedContext{}
	feed.readSpotCandles(needs, len(configuredPriceSymbols(cfg.Strategies, laneBinanceUS)))
	candles := feed.spot.candles
	plan.start(shutdownReadOnlyCtx, client, candles)
	feed.options = plan
	candles.finish()
	<-plan.finished
	replies := recorder.received()
	if opts.capture != "" {
		capture := spotReplayCapture{Version: spotReplayCaptureVersion, At: at, CutoffMs: candles.cutoff.UnixMilli(), Replies: replies}
		if err := capture.write(opts.capture); err != nil {
			fmt.Fprintf(w, "error: the capture file was not written: %v\n", err)
			return 1
		}
	}

	now := client.budget.now().UTC()
	cases := make([]spotReplayCase, 0, len(bundles)+2*len(checked))
	engineBundles, engineErrs := make([]*RegimeBundle, len(bundles)), make([]error, len(bundles))
	gen := globalRegimeStore.beginPopulation(now, nil, bundles, runnable)
	for i, req := range bundles {
		if engineBundles[i], engineErrs[i] = runRegimeBundleEngine(req, feed.regimeCycle(req.Key.Platform), now); engineErrs[i] == nil {
			globalRegimeStore.set(engineBundles[i], gen)
		} else {
			globalRegimeStore.set(&RegimeBundle{Key: req.Key, Err: engineErrs[i].Error(), At: now}, gen)
		}
		cases = append(cases, spotReplayCase{ID: "regime:" + req.Key.String(), Script: spotReplayRegime, Args: regimeBundleCheckArgs(req)})
	}
	globalRegimeStore.finish(gen)

	var checks []spotCheckCase
	for _, sc := range checked {
		atr := resolveATRMethod(sc, cfg)
		checks = append(checks, spotCheckCase{sc.ID + ":flat", sc, PositionCtx{}, atr})
		if pos, ok := syntheticSpotPosition(sc, rc, feed); ok {
			checks = append(checks, spotCheckCase{sc.ID + ":long", sc, pos, atr})
		}
	}
	for _, c := range checks {
		replay, err := c.replay(rc)
		if err != nil {
			fmt.Fprintf(w, "error: %s: %v\n", c.id, err)
			return 1
		}
		cases = append(cases, replay)
	}
	optionCases, err := optionCompareCases(options, plan)
	if err != nil {
		fmt.Fprintf(w, "error: %v\n", err)
		return 1
	}
	optionReplays, stdin := make([]spotReplayCase, 0, len(optionCases)), map[string]string{}
	for _, c := range optionCases {
		optionReplays, stdin[c.replay.ID] = append(optionReplays, c.replay), c.stdin
	}
	python, err := runSpotReplay(candles.cutoff.UnixMilli(), &replies, cases)
	pythonOptions, optionErr := runVenueReplay(candles.cutoff.UnixMilli(), &replies, optionReplays, stdin)
	if err = errors.Join(err, optionErr); err != nil {
		fmt.Fprintf(w, "error: the Python replay failed: %s\n", processEgress.redact(err.Error()))
		return 1
	}
	for i, req := range bundles {
		report(cases[i].ID, compareSpotBundle(req, engineBundles[i], engineErrs[i], python[cases[i].ID], now))
	}
	for _, c := range checks {
		verdict, _ := c.compare(rc, feed, python[c.id])
		report(c.id, verdict)
	}
	largest := 0.0
	for _, c := range optionCases {
		verdict, spread := c.compare(plan, pythonOptions[c.replay.ID])
		largest = max(largest, spread)
		report(c.replay.ID, verdict)
	}
	for _, e := range candles.entries {
		if n := len(e.reply); e.err == nil && n > 0 {
			fmt.Fprintf(w, "candles %s %s rows=%d newest_age_seconds=%d\n", e.symbol, e.key.Timeframe, n, (candles.cutoff.UnixMilli()-e.reply[n-1].OpenMs)/1000)
		} else {
			fmt.Fprintf(w, "candles %s %s rows=%d error=%v\n", e.symbol, e.key.Timeframe, n, e.err)
		}
	}
	if len(options) > 0 {
		plan.describe(w)
		fmt.Fprintf(w, "largest_relative_difference=%.1e\n", largest)
	}
	for _, f := range replies.Failures {
		if f.Status == 0 {
			report(strings.TrimSpace(fmt.Sprintf("read %s %s %s %s", f.Path, f.Symbol, f.Interval, f.Start)), spotCaseVerdict{verdict: compareVerdictFail, detail: "the read ended with no reply, so it cannot be replayed"})
		}
	}
	budget := client.budget.view()
	fmt.Fprintf(w, "weight_limit=%d limit_source=%s used_weight=%d\n", budget.Limit, budget.LimitSource, budget.Used)
	fmt.Fprintf(w, "equal=%d different=%d failed=%d\n", counts[compareVerdictEqual], counts[compareVerdictDiff], counts[compareVerdictFail])
	if counts[compareVerdictDiff]+counts[compareVerdictFail] > 0 {
		return 1
	}
	return 0
}
