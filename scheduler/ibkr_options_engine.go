package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"trading-scheduler/optionengine"
	"trading-scheduler/strategyengine"
)

const (
	optionsCheckScript  = "shared_scripts/check_options.py"
	regimePlatformIBKR  = "ibkr"
	optionQuoteFailure  = "Could not fetch spot price"
	optionDailyFailure  = "volatility unavailable: daily history read failed"
	optionMomentumEmpty = "momentum bars unavailable"

	ibkrVolatilityPeriods = 365
)

var ibkrStrikeIntervals = map[string]float64{"BTC": 1000, "ETH": 50}

var ibkrEngineMarket = &engineMarket{
	platform:      spotEngineMarket.platform,
	closureRule:   strategyengine.RuleOpeningTime,
	currentTiming: spotEngineMarket.currentTiming,
	closedFrame: func(selection *strategyengine.ClosedSelection) (*strategyengine.Frame, error) {
		return strategyengine.NewFrame(selection.Rows, nil, strategyengine.Timing{})
	},
	checkTiming:   spotEngineMarket.checkTiming,
	barTime:       pythonISOTime,
	historySource: regimePlatformBinanceUS,
}

func strategyEngineIBKROptions(sc StrategyConfig) bool {
	return sc.Type == "options" && sc.Platform == regimePlatformIBKR
}

type optionsEngineArgs struct{ strategy, underlying string }

func (a optionsEngineArgs) momentum() bool { return optionengine.NeedsMomentum(a.strategy) }

func parseIBKROptionsArgs(args []string) (optionsEngineArgs, string) {
	return parseOptionsEngineArgs(args, regimePlatformIBKR, func(underlying string) string {
		if ibkrStrikeIntervals[underlying] == 0 {
			return fmt.Sprintf("underlying %q is not BTC or ETH", underlying)
		}
		return ""
	})
}

func parseOptionsEngineArgs(args []string, name string, refuse func(underlying string) string) (optionsEngineArgs, string) {
	if len(args) < 2 || strings.HasPrefix(args[0], "-") || strings.HasPrefix(args[1], "-") {
		return optionsEngineArgs{}, "args must start with a strategy and an underlying"
	}
	out := optionsEngineArgs{strategy: args[0], underlying: args[1]}
	if !slices.Contains(optionengine.Strategies(), out.strategy) {
		return out, fmt.Sprintf("strategy %q is not one of %s", out.strategy, strings.Join(optionengine.Strategies(), ", "))
	}
	if why := refuse(out.underlying); why != "" {
		return out, why
	}
	platform, mode := false, false
	for i := 2; i < len(args); i++ {
		switch {
		case args[i] == "--platform="+name && !platform:
			platform = true
		case args[i] == "--mode=paper" && !mode:
			mode = true
		case args[i] == "--mode" && !mode && i+1 < len(args) && args[i+1] == "paper":
			i, mode = i+1, true
		default:
			return out, fmt.Sprintf("argument %q is not supported", args[i])
		}
	}
	if !platform {
		return out, "args must carry --platform=" + name
	}
	return out, ""
}

func strategyEngineIBKROptionsConfigError(sc StrategyConfig, cfg *Config) string {
	mode := normalizeStrategyEngine(sc.StrategyEngine)
	if mode != strategyEngineGo {
		return fmt.Sprintf(`%q is refused for IBKR options; use "python" or "go"`, mode)
	}
	if binanceUSClientReads(cfg) != binanceUSReadsGo {
		return hlHeldText(`"go" needs binanceus_client.reads "go"`, binanceUSClientDefaultHold(cfg))
	}
	if why := strategyEngineIBKROptionsUnsupported(sc); why != "" {
		return `"go" is refused: ` + why
	}
	return ""
}

func strategyEngineIBKROptionsUnsupported(sc StrategyConfig) string {
	if portfolioScopeFor(sc) != ScopePaper {
		return "the Go engine runs paper checks only on IBKR options"
	}
	if strings.TrimSpace(sc.Script) != optionsCheckScript {
		return fmt.Sprintf("script %q is not the built-in check", sc.Script)
	}
	if _, why := parseIBKROptionsArgs(sc.Args); why != "" {
		return why
	}
	if err := optionsConfigPolicyError(sc); err != nil {
		return err.Error()
	}
	return ""
}

func venueOnlyCause(err error) string {
	var failure *binanceUSReadError
	if errors.As(err, &failure) {
		switch failure.kind {
		case "timeout", "transport", "unknown symbol", "price":
			return ""
		}
		if strings.HasPrefix(failure.kind, "status ") {
			return ""
		}
	}
	return err.Error()
}

func venueUpstreamStatus(err error) string {
	var failure *binanceUSReadError
	if !errors.As(err, &failure) {
		return ""
	}
	code, isStatus := strings.CutPrefix(failure.kind, "status ")
	switch {
	case !isStatus:
		return ""
	case code == "418" || code == "429":
		return " (upstream status 429)"
	case len(code) == 3 && code[0] == '5':
		return " (upstream status " + code + ")"
	}
	return ""
}

func withCause(text, cause string) string {
	if cause == "" {
		return text
	}
	return text + ": " + cause
}

func optionReadFailure(text string, err error) string {
	return withCause(text+venueUpstreamStatus(err), venueOnlyCause(err))
}

func settlementReadFailure(err error) string {
	var failure *binanceUSReadError
	if errors.As(err, &failure) {
		name := ""
		switch failure.kind {
		case "timeout", "status 408", "status 504":
			name = "RequestTimeout"
		case "transport":
			name = "NetworkError"
		case "unknown symbol":
			name = "BadSymbol"
		case "status 418", "status 429":
			name = "DDoSProtection"
		case "status 500", "status 501", "status 502", "status 503", "status 520", "status 521", "status 522", "status 525", "status 526", "status 530":
			name = "ExchangeNotAvailable"
		}
		if name != "" {
			return name + venueUpstreamStatus(err)
		}
	}
	return err.Error()
}

type ibkrOptionPlatform struct {
	underlying string
	at         time.Time
}

func (p ibkrOptionPlatform) Name() string { return regimePlatformIBKR }

func civilDate(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

func lastFriday(year int, month time.Month) time.Time {
	day := time.Date(year, month+1, 0, 0, 0, 0, 0, time.UTC)
	return day.AddDate(0, 0, -((int(day.Weekday()) - int(time.Friday) + 7) % 7))
}

func businessDaysBefore(day time.Time, n int) time.Time {
	for n > 0 {
		day = day.AddDate(0, 0, -1)
		if wd := day.Weekday(); wd != time.Saturday && wd != time.Sunday {
			n--
		}
	}
	return day
}

func ibkrCandidateExpiries(at time.Time) (today time.Time, days []time.Time, err error) {
	cutoffOf := func(day time.Time) time.Time {
		cutoff, _, ok, cerr := optionGoExpirySchedule(regimePlatformIBKR, day.Format(time.DateOnly))
		if cerr != nil || !ok {
			err = errors.Join(err, cerr, fmt.Errorf("no expiry cutoff for %s", day.Format(time.DateOnly)))
		}
		return cutoff
	}
	zone, err := time.LoadLocation(optionContractSpecs[regimePlatformIBKR].Cutoff.Zone)
	if err != nil {
		return time.Time{}, nil, err
	}
	live := func(day time.Time) bool { return cutoffOf(day).After(at) }
	today = civilDate(at.In(zone))
	onOrAfter := func(weekday time.Weekday) time.Time {
		return today.AddDate(0, 0, (int(weekday)-int(today.Weekday())+7)%7)
	}
	candidates := map[time.Time]bool{}

	month := time.Date(today.Year(), today.Month(), 1, 0, 0, 0, 0, time.UTC)
	if !live(lastFriday(month.Year(), month.Month())) {
		month = month.AddDate(0, 1, 0)
	}
	var months []time.Time
	for range 6 {
		months, month = append(months, month), month.AddDate(0, 1, 0)
	}
	for ; len(months) < 10; month = month.AddDate(0, 1, 0) {
		if month.Month()%3 == 0 {
			months = append(months, month)
		}
	}
	var decembers []time.Time
	for _, m := range months {
		if m.Month() == time.December {
			decembers = append(decembers, m)
		}
	}
	if len(decembers) == 1 {
		months = append(months, decembers[0].AddDate(1, 0, 0))
	}
	monthly := map[time.Time]bool{}
	for _, m := range months {
		day := lastFriday(m.Year(), m.Month())
		monthly[day], candidates[day] = true, true
	}

	for weekday := time.Monday; weekday <= time.Thursday; weekday++ {
		first := onOrAfter(weekday)
		if !live(first) {
			first = first.AddDate(0, 0, 7)
		}
		candidates[first] = true
		if !today.Before(businessDaysBefore(first, 2)) {
			candidates[first.AddDate(0, 0, 7)] = true
		}
	}

	friday := onOrAfter(time.Friday)
	if !live(friday) {
		friday = friday.AddDate(0, 0, 7)
	}
	var fridays []time.Time
	for ; len(fridays) < 5; friday = friday.AddDate(0, 0, 7) {
		if !monthly[friday] {
			fridays = append(fridays, friday)
		}
	}
	if today.Before(businessDaysBefore(fridays[0], 2)) {
		fridays = fridays[:4]
	}
	for _, day := range fridays {
		candidates[day] = true
	}
	for day := range candidates {
		if live(day) {
			days = append(days, day)
		}
	}
	slices.SortFunc(days, time.Time.Compare)
	return today, days, err
}

func (p ibkrOptionPlatform) Expiry(targetDays int) (string, int, error) {
	today, days, err := ibkrCandidateExpiries(p.at)
	if err != nil {
		return "", 0, fmt.Errorf("expiry calendar unavailable: %w", err)
	}
	if len(days) == 0 {
		return "", 0, errors.New("expiry calendar unavailable: no listed candidate expiry")
	}
	best, bestDays, bestGap := time.Time{}, 0, math.MaxInt
	for _, day := range days {
		dte := int(day.Sub(today).Hours() / 24)
		if gap := max(dte-targetDays, targetDays-dte); gap <= bestGap {
			best, bestDays, bestGap = day, dte, gap
		}
	}
	return best.Format(time.DateOnly), bestDays, nil
}

func (p ibkrOptionPlatform) Strike(_, _ string, target float64) (optionengine.Strike, error) {
	interval := ibkrStrikeIntervals[p.underlying]
	strike := math.RoundToEven(target/interval) * interval
	return optionengine.Strike{Value: strike, Text: strconv.FormatFloat(strike, 'f', 0, 64)}, nil
}

func (p ibkrOptionPlatform) Premium(optionType string, strike optionengine.Strike, _ string, days int, spot, vol float64) (optionengine.Premium, error) {
	return optionengine.ModelPremium(spot, strike.Value, float64(days), vol, optionType)
}

type ibkrOptionMarket struct {
	plan       *optionReadPlan
	underlying string
}

func (m ibkrOptionMarket) spot(failure string) (float64, error) {
	r := m.plan.quotes[m.underlying]
	if r == nil {
		return 0, errors.New(withCause(failure, m.underlying+" quotes are outside the read plan of this cycle"))
	}
	<-r.done
	if !r.ok {
		return 0, errors.New(withCause(failure, r.reason))
	}
	return r.value, nil
}

func (m ibkrOptionMarket) Spot() (float64, error) { return m.spot(optionQuoteFailure) }

func (m ibkrOptionMarket) Volatility() optionengine.Volatility {
	closes, err := m.plan.candles.closes(optionCandleSymbol(m.underlying), optionDailyTF, optionDailyRows)
	if err != nil {
		return optionengine.Volatility{Reason: optionReadFailure(optionDailyFailure, err)}
	}
	return optionengine.MeasuredVolatility(closes, ibkrVolatilityPeriods)
}

func (m ibkrOptionMarket) MomentumCloses() ([]float64, error) {
	closes, err := m.plan.candles.closes(optionCandleSymbol(m.underlying), optionMomentumTF, optionMomentumRows)
	if err != nil {
		return nil, errors.New(optionReadFailure(optionMomentumEmpty, err))
	}
	if len(closes) < optionMomentumMin {
		return nil, errors.New(optionMomentumEmpty)
	}
	for i, v := range closes {
		if !finitePositive(v) {
			return nil, fmt.Errorf("%s: close %d of %d is not a finite positive price", optionMomentumEmpty, i+1, len(closes))
		}
	}
	return closes, nil
}

func optionsRegimeLabel(sc StrategyConfig) string {
	raw, ok := globalRegimeStore.InjectionJSONForStrategy(sc, nil)
	if !ok || raw == "" {
		return ""
	}
	var payload RegimePayload
	if json.Unmarshal([]byte(raw), &payload) != nil {
		return ""
	}
	return payload.PrimaryLabel(nil)
}

func runIBKROptionsEngineCheck(sc StrategyConfig, posJSON string, plan *optionReadPlan) (raw []byte, notes string, err error) {
	defer recoverStrategyEngine(&notes, &err)
	args, why := parseIBKROptionsArgs(sc.Args)
	if why != "" {
		return nil, "", errors.New(why)
	}
	if plan == nil {
		return nil, "", errors.New("no market data was read for this check")
	}
	doc, notes := optionengine.Check(optionengine.Request{Strategy: args.strategy, Underlying: args.underlying, Positions: posJSON, Regime: optionsRegimeLabel(sc),
		Timestamp: plan.at.Format(time.RFC3339Nano)}, ibkrOptionPlatform{args.underlying, plan.at}, ibkrOptionMarket{plan, args.underlying})
	raw, err = json.Marshal(doc)
	return raw, notes, err
}

func runOptionsDecision(sc StrategyConfig, posJSON string, notifier *MultiNotifier, logger *StrategyLogger, feed *marketFeedContext) (*OptionsResult, string, bool) {
	if observeStrategyEngine(sc, nil, feed, logger).Engine != strategyEngineGo {
		return runOptionsCheck(sc, posJSON, notifier, logger)
	}
	result := &OptionsResult{}
	run := func() ([]byte, string, error) { return runIBKROptionsEngineCheck(sc, posJSON, feed.optionPlan()) }
	if strategyEngineRobinhood(sc) {
		run = func() ([]byte, string, error) { return runRobinhoodOptionsEngineCheck(sc, posJSON, feed.stockPlan()) }
	}
	raw, notes, err := run()
	if err == nil {
		err = json.Unmarshal(raw, result)
	}
	if err != nil {
		result = &OptionsResult{Error: engineErrorPrefix + err.Error()}
	}
	if strategyEngineRobinhood(sc) {
		result.EntrySource = feed.stockPlan().entrySource()
	}
	strategyEngineStatus.checked(sc.ID, result.Error != "")
	return finishOptionsCheck(sc, result, notes, notifier, logger, func() {})
}

func (c *marketFeedContext) optionPlan() *optionReadPlan {
	if c == nil {
		return nil
	}
	return c.options
}

type ibkrEnginePricer struct{ plan *optionReadPlan }

func (p ibkrEnginePricer) Name() string { return regimePlatformIBKR }

func (p ibkrEnginePricer) Refresh(reqs []optionLegRequest, refreshAt time.Time) (replies []optionLegReply) {
	defer func() {
		if r := recover(); r != nil {
			replies = failAllOptionLegs(reqs, fmt.Sprintf("strategy engine panic: %v", r))
		}
	}()
	if p.plan == nil {
		return failAllOptionLegs(reqs, "no market data was read for this refresh")
	}
	raw, err := json.Marshal(p.plan.marksDocument(reqs, refreshAt))
	if err == nil {
		replies, err = decodeOptionMarks(regimePlatformIBKR, raw, reqs, ibkrOptionMarkReply)
	}
	if err != nil {
		return failAllOptionLegs(reqs, "ibkr option marks rejected: "+err.Error())
	}
	return replies
}

type ibkrMarksDocument struct {
	Contract    string        `json:"contract"`
	Platform    string        `json:"platform"`
	PremiumUnit string        `json:"premium_unit"`
	Legs        []ibkrMarkLeg `json:"legs"`
}

type ibkrMarkLeg struct {
	ID                 string          `json:"id"`
	Status             string          `json:"status"`
	Reason             string          `json:"reason,omitempty"`
	CutoffUTC          string          `json:"cutoff_utc"`
	SettlementReadyUTC string          `json:"settlement_ready_utc"`
	Mark               *ibkrMark       `json:"mark,omitempty"`
	Settlement         *ibkrSettlement `json:"settlement,omitempty"`
}

type ibkrMark struct {
	ValuePerUnit float64             `json:"value_per_unit"`
	Spot         float64             `json:"spot"`
	Greeks       optionengine.Greeks `json:"greeks"`
	Source       string              `json:"source"`
}

type ibkrSettlement struct {
	Price  float64 `json:"price"`
	Basis  string  `json:"basis"`
	Date   string  `json:"date"`
	Source string  `json:"source"`
}

func (p *optionReadPlan) marksDocument(reqs []optionLegRequest, refreshAt time.Time) ibkrMarksDocument {
	doc := ibkrMarksDocument{Contract: optionMarksContract, Platform: regimePlatformIBKR, PremiumUnit: optionPremiumUnitUnderlying, Legs: []ibkrMarkLeg{}}
	for _, req := range reqs {
		doc.Legs = append(doc.Legs, p.markLeg(req, refreshAt))
	}
	return doc
}

func (p *optionReadPlan) markLeg(req optionLegRequest, refreshAt time.Time) ibkrMarkLeg {
	out := ibkrMarkLeg{ID: req.Key, CutoffUTC: req.KnownCutoff.UTC().Format(time.RFC3339Nano), SettlementReadyUTC: req.KnownReady.UTC().Format(time.RFC3339Nano)}
	underlying := strings.ToUpper(req.Underlying)
	spec := optionContractSpecs[regimePlatformIBKR]
	switch {
	case refreshAt.Before(req.KnownCutoff):
		mark, err := p.mark(req, underlying, refreshAt)
		if err != nil {
			out.Status, out.Reason = "error", err.Error()
			return out
		}
		mark.Source = spec.MarkSource
		out.Status, out.Mark = "mark", mark
	case refreshAt.Before(req.KnownReady):
		out.Status = "pending"
		out.Reason = fmt.Sprintf("settlement window closed at %s; it is read at or after %s", out.CutoffUTC, out.SettlementReadyUTC)
	default:
		price, why := p.settlement(underlying, req.KnownCutoff)
		if why != "" {
			out.Status = "pending"
			out.Reason = fmt.Sprintf("no complete %s window for %s expiry %s: %s", spec.SettlementSource, underlying, req.Expiry, why)
			return out
		}
		out.Status, out.Settlement = "settled", &ibkrSettlement{Price: price, Basis: spec.SettlementBasis, Date: req.Expiry, Source: spec.SettlementSource}
	}
	return out
}

func (p *optionReadPlan) mark(req optionLegRequest, underlying string, refreshAt time.Time) (*ibkrMark, error) {
	market := ibkrOptionMarket{p, underlying}
	spot, err := market.spot(fmt.Sprintf("spot unavailable: %s spot price is not positive", underlying))
	if err != nil {
		return nil, err
	}
	vol := market.Volatility()
	if vol.Annual <= 0 {
		return nil, errors.New(optionengine.ModelNeedsVolatility + ": " + vol.Reason)
	}
	days := float64(req.KnownCutoff.Sub(refreshAt.Truncate(time.Microsecond)).Microseconds()) / 1e6 / 86400
	value, greeks, err := optionengine.ModelMark(spot, req.Strike, days, vol.Annual, req.OptionType)
	if err != nil {
		return nil, err
	}
	return &ibkrMark{ValuePerUnit: value, Spot: spot, Greeks: greeks}, nil
}

func (p *optionReadPlan) settlement(underlying string, cutoff time.Time) (float64, string) {
	r := p.windows[optionWindowFor(underlying, cutoff)]
	if r == nil {
		return 0, "the window is outside the read plan of this cycle"
	}
	<-r.done
	if !r.ok {
		return 0, firstNonEmpty(r.reason, "the read has no result")
	}
	return r.value, ""
}
