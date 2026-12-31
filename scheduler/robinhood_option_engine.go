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
	robinhoodVolatilityPeriods = 252

	robinhoodMarkSourceQuote  = "robinhood_quote"
	robinhoodMarkSourceModel  = "robinhood_black_scholes"
	robinhoodSettlementSource = "yahoo_daily_raw_close"

	optionVenueReadFailure  = "option quote unavailable"
	optionSplitReadFailure  = "split check unavailable: daily history read failed"
	optionSettleReadFailure = "settlement close unavailable: daily history read failed"
)

func parseRobinhoodOptionsArgs(args []string) (optionsEngineArgs, string) {
	out, why := parseOptionsEngineArgs(args, regimePlatformRobinhood, robinhoodStockUnderlyingError)
	out.underlying = strings.ToUpper(out.underlying)
	return out, why
}

func strategyEngineRobinhoodOptionsUnsupported(sc StrategyConfig) string {
	if portfolioScopeFor(sc) != ScopePaper {
		return "the Go engine runs paper checks only on Robinhood options"
	}
	if strings.TrimSpace(sc.Script) != optionsCheckScript {
		return fmt.Sprintf("script %q is not the built-in check", sc.Script)
	}
	_, why := parseRobinhoodOptionsArgs(sc.Args)
	return why
}

type stockOptionPlatform struct {
	view       stockOptionView
	underlying string
}

func (p stockOptionPlatform) Name() string { return regimePlatformRobinhood }

func (p stockOptionPlatform) Expiry(targetDays int) (string, int, error) {
	today := civilDate(p.view.plan.at)
	target := today.AddDate(0, 0, targetDays)
	day, days := target, targetDays
	if p.view.quoted() {
		if dates, err := p.view.expiries(p.underlying); err == nil {
			day = nearestOptionExpiry(dates, target)
			days = max(int(day.Sub(today).Hours()/24), 1)
		}
	}
	expiry := day.Format(time.DateOnly)
	session, err := resolveRobinhoodSession(expiry)
	if err != nil {
		return "", 0, err
	}
	if !session.Cutoff.After(p.view.plan.at) {
		return "", 0, fmt.Errorf("option expiry unavailable: the cutoff of %s was %s", expiry, session.Cutoff.Format(time.RFC3339))
	}
	return expiry, days, nil
}

func robinhoodStrikeStep(target float64) float64 {
	switch {
	case target < 100:
		return 1
	case target < 500:
		return 5
	}
	return 10
}

func (p stockOptionPlatform) Strike(expiry, optionType string, target float64) (optionengine.Strike, error) {
	if p.view.quoted() {
		if strikes, err := p.view.strikes(p.underlying, optionType, expiry); err == nil {
			strike := nearestOptionStrike(strikes, target)
			return optionengine.Strike{Value: strike, Text: strategyengine.PythonRepr(strike)}, nil
		}
	}
	step := robinhoodStrikeStep(target)
	strike := math.RoundToEven(target/step) * step
	return optionengine.Strike{Value: strike, Text: strconv.FormatFloat(strike, 'f', 0, 64)}, nil
}

func venueQuoteFailure(err error) error {
	for _, known := range []error{errOptionMalformed, errOptionNoMarketData, errOptionNoContract, errOptionWrongContract} {
		if errors.Is(err, known) {
			return fmt.Errorf("%s: %w", optionVenueReadFailure, err)
		}
	}
	return errors.New(withCause(optionVenueReadFailure+": robinhood option read failed"+upstreamStatusText(err), err.Error()))
}

func (v stockOptionView) redacted(err error) error {
	if err == nil || v.plan.venue == nil {
		return err
	}
	return errors.New(v.plan.venue.session.redact(err.Error()))
}

func (p stockOptionPlatform) Premium(optionType string, strike optionengine.Strike, expiry string, days int, spot, vol float64) (optionengine.Premium, error) {
	if !p.view.quoted() {
		return optionengine.ExactModelPremium(spot, strike.Value, float64(days), vol, optionType)
	}
	q, err := p.view.quote(rhOptionContract{p.underlying, optionType, expiry, strike.Value})
	if err != nil {
		return optionengine.Premium{}, p.view.redacted(venueQuoteFailure(err))
	}
	if !finitePositive(q.mark) {
		return optionengine.Premium{}, fmt.Errorf("%s: robinhood mark is not positive", optionVenueReadFailure)
	}
	return optionengine.Premium{Share: strategyengine.RoundDigits(q.mark/spot, 6), USD: q.mark, Greeks: q.greeks}, nil
}

type stockOptionMarket struct {
	view       stockOptionView
	underlying string
}

func (m stockOptionMarket) spot(failure string) (float64, error) {
	if m.view.quoted() {
		if price, err := m.view.venuePrice(m.underlying); err == nil {
			return price, nil
		}
	}
	closes, err := m.view.closes(m.underlying, optionDailyTF, robinhoodStockDailyRows)
	if err != nil {
		return 0, errors.New(withCause(failure+upstreamStatusText(err), err.Error()))
	}
	for _, price := range slices.Backward(closes) {
		if finitePositive(price) {
			return price, nil
		}
	}
	return 0, errors.New(failure)
}

func (m stockOptionMarket) Spot() (float64, error) { return m.spot(optionQuoteFailure) }

func (m stockOptionMarket) Volatility() optionengine.Volatility {
	closes, err := m.view.closes(m.underlying, optionDailyTF, robinhoodStockDailyRows)
	if err != nil {
		return optionengine.Volatility{Reason: withCause(optionDailyFailure+upstreamStatusText(err), err.Error())}
	}
	return optionengine.MeasuredVolatility(closes, robinhoodVolatilityPeriods)
}

func (m stockOptionMarket) MomentumCloses() ([]float64, error) {
	closes, err := m.view.closes(m.underlying, optionMomentumTF, optionMomentumRows)
	if err != nil {
		return nil, errors.New(withCause(optionMomentumEmpty+upstreamStatusText(err), err.Error()))
	}
	if len(closes) < optionMomentumMin {
		return nil, errors.New(optionMomentumEmpty)
	}
	if i := slices.IndexFunc(closes, func(v float64) bool { return !finitePositive(v) }); i >= 0 {
		return nil, fmt.Errorf("%s: close %d of %d is not a finite positive price", optionMomentumEmpty, i+1, len(closes))
	}
	return closes, nil
}

func (c *marketFeedContext) stockPlan() *stockOptionPlan {
	if c == nil {
		return nil
	}
	return c.stocks
}

func runRobinhoodOptionsEngineCheck(sc StrategyConfig, posJSON string, plan *stockOptionPlan) (raw []byte, notes string, err error) {
	defer recoverStrategyEngine(&notes, &err)
	if why := strategyEngineRobinhoodOptionsUnsupported(sc); why != "" {
		return nil, "", errors.New(why)
	}
	r := plan.reader(sc.ID)
	if r == nil {
		return nil, "", errors.New("no market data was read for this check")
	}
	<-r.done
	args, _ := parseRobinhoodOptionsArgs(sc.Args)
	view := stockOptionView{plan: plan}
	doc, notes := optionengine.Check(optionengine.Request{Strategy: args.strategy, Underlying: args.underlying, Positions: posJSON, Regime: optionsRegimeLabel(sc),
		Timestamp: plan.at.Format(time.RFC3339Nano)}, stockOptionPlatform{view, args.underlying}, stockOptionMarket{view, args.underlying})
	raw, err = json.Marshal(doc)
	return raw, notes, err
}

type robinhoodEnginePricer struct {
	plan *stockOptionPlan
	id   string
}

func (p robinhoodEnginePricer) Name() string { return regimePlatformRobinhood }

func (p robinhoodEnginePricer) Refresh(reqs []optionLegRequest, refreshAt time.Time) (replies []optionLegReply) {
	defer func() {
		if r := recover(); r != nil {
			replies = failAllOptionLegs(reqs, fmt.Sprintf("strategy engine panic: %v", r))
		}
	}()
	reader := p.plan.reader(p.id)
	if reader == nil {
		return failAllOptionLegs(reqs, "no market data was read for this refresh")
	}
	<-reader.done
	doc := rhMarksDocument{Contract: optionMarksContract, Platform: regimePlatformRobinhood, PremiumUnit: optionPremiumUnitUnderlying, Legs: []rhMarkLeg{}}
	for _, req := range reqs {
		doc.Legs = append(doc.Legs, reader.legView(stockOptionView{plan: p.plan}, req).markLeg(req, refreshAt))
	}
	raw, err := json.Marshal(doc)
	if err == nil {
		replies, err = decodeRobinhoodOptionMarks(raw, reqs)
	}
	if err != nil {
		return failAllOptionLegs(reqs, "robinhood option marks rejected: "+err.Error())
	}
	return replies
}

type rhMarksDocument struct {
	Contract    string      `json:"contract"`
	Platform    string      `json:"platform"`
	PremiumUnit string      `json:"premium_unit"`
	Legs        []rhMarkLeg `json:"legs"`
}

type rhMarkLeg struct {
	ID                 string          `json:"id"`
	SessionDate        string          `json:"session_date,omitempty"`
	CutoffUTC          string          `json:"cutoff_utc,omitempty"`
	SettlementReadyUTC string          `json:"settlement_ready_utc,omitempty"`
	Calendar           string          `json:"calendar,omitempty"`
	NonSessionMapped   bool            `json:"non_session_mapped"`
	Status             string          `json:"status"`
	Reason             string          `json:"reason,omitempty"`
	Mark               *ibkrMark       `json:"mark,omitempty"`
	Settlement         *ibkrSettlement `json:"settlement,omitempty"`
}

func robinhoodLegSession(req optionLegRequest) (session optionSession, held string, err error) {
	if session, err = resolveRobinhoodSession(req.Expiry); err == nil || req.KnownCutoff.IsZero() {
		return session, "", err
	}
	return optionSession{Cutoff: req.KnownCutoff, Ready: req.KnownReady}, err.Error(), nil
}

func (v stockOptionView) markLeg(req optionLegRequest, refreshAt time.Time) rhMarkLeg {
	out := rhMarkLeg{ID: req.Key}
	fail := func(reason string) rhMarkLeg {
		out.Status, out.Reason = "error", reason
		return out
	}
	session, held, err := robinhoodLegSession(req)
	if err != nil {
		return fail(err.Error())
	}
	out.CutoffUTC, out.SettlementReadyUTC = session.Cutoff.UTC().Format(time.RFC3339), session.Ready.UTC().Format(time.RFC3339)
	if held == "" {
		out.SessionDate, out.Calendar, out.NonSessionMapped = session.Day.Format(time.DateOnly), "XNYS", session.Mapped
	}
	underlying := strings.ToUpper(strings.TrimSpace(req.Underlying))
	if why := robinhoodStockUnderlyingError(underlying); why != "" {
		return fail("unsupported basis: " + why)
	}
	switch {
	case refreshAt.Before(session.Cutoff):
		mark, err := v.mark(req, underlying, session.Cutoff, refreshAt)
		if err != nil {
			return fail(err.Error())
		}
		out.Status, out.Mark = "mark", mark
	case refreshAt.Before(session.Ready):
		out.Status, out.Reason = "pending", fmt.Sprintf("settlement close not final before %s (session close + 60 minute read boundary)", out.SettlementReadyUTC)
	case held != "":
		out.Status, out.Reason = "pending", held
	default:
		price, pending, err := v.settlement(underlying, session.Day, req.OpenedAt)
		switch {
		case err != nil:
			return fail(withCause(optionSettleReadFailure+upstreamStatusText(err), err.Error()))
		case pending != "":
			out.Status, out.Reason = "pending", pending
		default:
			out.Status, out.Settlement = "settled", &ibkrSettlement{Price: price, Basis: optionSettlementBasisRawClose, Date: out.SessionDate, Source: robinhoodSettlementSource}
		}
	}
	return out
}

func (v stockOptionView) mark(req optionLegRequest, underlying string, cutoff, refreshAt time.Time) (*ibkrMark, error) {
	if req.MarkSource == robinhoodMarkSourceQuote && !v.quoted() {
		return nil, errOptionQuoteBasisGone
	}
	market := stockOptionMarket{v, underlying}
	spot, err := market.spot(fmt.Sprintf("spot unavailable: %s spot price is not positive", underlying))
	if err != nil {
		return nil, v.redacted(err)
	}
	split, err := v.entrySplit(underlying, req.OpenedAt, cutoff)
	if err != nil {
		return nil, errors.New(withCause(optionSplitReadFailure+upstreamStatusText(err), err.Error()))
	}
	if split != "" {
		return nil, errors.New(split)
	}
	if v.quoted() {
		q, err := v.quote(rhOptionContract{underlying, req.OptionType, req.Expiry, req.Strike})
		switch {
		case err != nil:
			return nil, v.redacted(venueQuoteFailure(err))
		case q.blank:
			return nil, fmt.Errorf("%s: %w", optionVenueReadFailure, errOptionMarkBlank)
		case !finiteAmount(q.mark) || q.mark < 0:
			return nil, fmt.Errorf("%s: robinhood mark is not a finite non-negative price", optionVenueReadFailure)
		}
		return &ibkrMark{ValuePerUnit: q.mark, Spot: spot, Greeks: q.greeks, Source: robinhoodMarkSourceQuote}, nil
	}
	vol := market.Volatility()
	if vol.Annual <= 0 {
		return nil, errors.New(optionengine.ModelNeedsVolatility + ": " + vol.Reason)
	}
	days := float64(cutoff.Sub(refreshAt.Truncate(time.Microsecond)).Microseconds()) / 1e6 / 86400
	value, greeks, err := optionengine.ModelMark(spot, req.Strike, days, vol.Annual, req.OptionType)
	if err != nil {
		return nil, err
	}
	if value <= 0 {
		return nil, errors.New("option model unavailable: black-scholes price is not positive")
	}
	return &ibkrMark{ValuePerUnit: value, Spot: spot, Greeks: greeks, Source: robinhoodMarkSourceModel}, nil
}
