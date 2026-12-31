package main

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math"
	"reflect"
	"slices"
	"strings"
	"time"

	"trading-scheduler/optionengine"
)

const (
	optionReplayCheck   = "check_options"
	optionReplayMarks   = "fetch_option_marks"
	optionCompareSpread = 1e-12
)

var optionUnroundedFields = []string{"value_per_unit", "price"}

type optionCompareCase struct {
	sc     StrategyConfig
	stdin  string
	legs   []optionLegRequest
	replay spotReplayCase
}

func optionCompareStrategies(cfg *Config) []StrategyConfig {
	var out []StrategyConfig
	var underlyings []string
	for _, sc := range cfg.Strategies {
		args, why := parseIBKROptionsArgs(sc.Args)
		if !strategyEngineIBKROptions(sc) || why != "" || strings.TrimSpace(sc.Script) != optionsCheckScript {
			continue
		}
		sc.StrategyEngine = strategyEngineGo
		out = append(out, sc)
		if !slices.Contains(underlyings, args.underlying) {
			underlyings = append(underlyings, args.underlying)
		}
	}
	for _, underlying := range underlyings {
		for _, name := range optionengine.Strategies() {
			out = append(out, StrategyConfig{ID: "all:" + name + ":" + underlying, Type: "options", Platform: regimePlatformIBKR, Script: optionsCheckScript,
				Args: []string{name, underlying, "--platform=ibkr", "--mode=paper"}, StrategyEngine: strategyEngineGo})
		}
	}
	return out
}

func optionCompareLegs(underlying string, spot float64, at time.Time) []optionLegRequest {
	state := &StrategyState{ID: "compare", Type: "options", Platform: regimePlatformIBKR, OptionPositions: map[string]*OptionPosition{}}
	leg := func(name, optionType, expiry string, strike float64) {
		state.OptionPositions[name] = &OptionPosition{ID: name, TradePositionID: name, Underlying: underlying, OptionType: optionType, Strike: strike, Expiry: expiry,
			Action: "sell", Quantity: 1, ContractMultiplier: 0.1}
	}
	platform := ibkrOptionPlatform{underlying, at}
	for _, days := range []int{1, 30, 90} {
		if expiry, _, err := platform.Expiry(days); err == nil {
			leg(fmt.Sprintf("mark-call-%d", days), "call", expiry, spot*1.05)
			leg(fmt.Sprintf("mark-put-%d", days), "put", expiry, spot*0.95)
		}
	}
	day := civilDate(at)
	for settled := 0; settled < 2; day = day.AddDate(0, 0, -1) {
		expiry := day.Format(time.DateOnly)
		_, ready, ok, err := optionGoExpirySchedule(regimePlatformIBKR, expiry)
		if err != nil || !ok {
			break
		}
		if weekday := day.Weekday(); weekday == time.Saturday || weekday == time.Sunday || at.Before(ready) {
			continue
		}
		leg("settle-"+expiry, "call", expiry, spot)
		settled++
	}
	return collectOptionLegRequests(state, regimePlatformIBKR, at)
}

func optionCompareBooks(underlying string, spot float64, at time.Time) map[string]string {
	near, _, _ := ibkrOptionPlatform{underlying, at}.Expiry(37)
	far, _, _ := ibkrOptionPlatform{underlying, at}.Expiry(90)
	leg := func(name, optionType, action, expiry string, share, delta float64) *OptionPosition {
		return &OptionPosition{ID: name, TradePositionID: name, Underlying: underlying, OptionType: optionType, Action: action, Strike: spot * share, Expiry: expiry, Quantity: 1,
			ContractMultiplier: 0.1, EntryPremiumUSD: spot * 0.001, Greeks: OptGreeks{Delta: delta}}
	}
	legs := map[string]*OptionPosition{"a": leg("a", "put", "sell", near, 0.80, -0.21), "b": leg("b", "call", "buy", far, 1.15, 0.34), "c": leg("c", "put", "buy", far, 0.7, -0.05), "d": leg("d", "call", "sell", near, 1.3, 0.12)}
	holdings := map[string]*Position{underlying: {Symbol: underlying, Side: "long", Quantity: 0.1, AvgCost: spot}}
	out := map[string]string{}
	for name, book := range map[string]struct {
		legs []string
		spot map[string]*Position
	}{"empty": {}, "holding": {legs: []string{"a", "b"}}, "full": {legs: []string{"a", "b", "c", "d"}}, "spot": {spot: holdings}} {
		held := map[string]*OptionPosition{}
		for _, key := range book.legs {
			held[key] = legs[key]
		}
		out[name], _ = EncodeAllPositionsJSON(regimePlatformIBKR, held, book.spot)
	}
	return out
}

func optionCheckReplay(id string, sc StrategyConfig, at time.Time) (spotReplayCase, error) {
	args, err := optionsCheckScriptArgs(sc, at)
	return spotReplayCase{ID: id, Script: optionReplayCheck, Args: args}, err
}

func newOptionMarksCase(id string, sc StrategyConfig, legs []optionLegRequest, at time.Time) (optionCompareCase, error) {
	stdin, err := optionMarksRequest(regimePlatformIBKR, legs, at, true)
	return optionCompareCase{sc: sc, stdin: string(stdin), legs: legs, replay: spotReplayCase{ID: id, Script: optionReplayMarks, Args: []string{"--platform=" + regimePlatformIBKR}}}, err
}

func optionCompareCases(strategies []StrategyConfig, plan *optionReadPlan) ([]optionCompareCase, error) {
	var out []optionCompareCase
	marked := map[string]bool{}
	for _, sc := range strategies {
		args, _ := parseIBKROptionsArgs(sc.Args)
		spot := 1.0
		if r := plan.quotes[args.underlying]; r.ok {
			spot = r.value
		}
		books := optionCompareBooks(args.underlying, spot, plan.at)
		for _, name := range sortedStringKeys(books) {
			replay, err := optionCheckReplay(sc.ID+":"+name, sc, plan.at)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", sc.ID, err)
			}
			out = append(out, optionCompareCase{sc: sc, stdin: books[name], replay: replay})
		}
		if marked[args.underlying] {
			continue
		}
		marked[args.underlying] = true
		legs := optionCompareLegs(args.underlying, spot, plan.at)
		marks, err := newOptionMarksCase("marks:"+args.underlying, sc, legs, plan.at)
		if err != nil {
			return nil, err
		}
		out = append(out, marks)
	}
	return out, nil
}

func (c optionCompareCase) document(plan *optionReadPlan) ([]byte, error) {
	if c.legs != nil {
		return json.Marshal(plan.marksDocument(c.legs, plan.at))
	}
	raw, _, err := runIBKROptionsEngineCheck(c.sc, c.stdin, plan)
	return raw, err
}

func (c optionCompareCase) compare(plan *optionReadPlan, python spotReplayResult) (spotCaseVerdict, float64) {
	raw, err := c.document(plan)
	if err != nil {
		return spotFailedVerdict(python.failure(), err), 0
	}
	differences, spread, err := optionDocumentDifferences([]byte(python.Stdout), raw)
	verdict := spotDifferencesVerdict(differences, err)
	if verdict.verdict == compareVerdictEqual {
		if failure := optionDocumentFailure(raw); failure != "" {
			return spotCaseVerdict{verdict: compareVerdictFail, detail: "both engines refuse: " + failure}, spread
		}
	}
	return verdict, spread
}

func optionDocumentFailure(raw []byte) string {
	var doc struct {
		Error string `json:"error"`
		Legs  []struct{ ID, Status, Reason string }
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return err.Error()
	}
	for _, leg := range doc.Legs {
		if leg.Status == "error" {
			return leg.ID + ": " + leg.Reason
		}
	}
	return doc.Error
}

func optionDocumentDifferences(python, engine []byte) ([]engineFieldDifference, float64, error) {
	p, err := decodeEngineDocument(python)
	if err != nil {
		return nil, 0, fmt.Errorf("unreadable Python output: %w", err)
	}
	g, err := decodeEngineDocument(engine)
	if err != nil {
		return nil, 0, err
	}
	for _, doc := range []map[string]any{p, g} {
		delete(doc, "timestamp")
		delete(doc, "refresh_at")
	}
	var out []engineFieldDifference
	add, spread := appendEngineDifference(&out), 0.0
	var walk func(path, field string, scale float64, p, g any)
	walk = func(path, field string, scale float64, p, g any) {
		switch a := p.(type) {
		case map[string]any:
			if b, ok := g.(map[string]any); ok {
				if spot, ok := a["spot"].(json.Number); ok {
					scale, _ = spot.Float64()
				}
				keys := maps.Clone(a)
				maps.Copy(keys, b)
				for _, key := range sortedStringKeys(keys) {
					walk(strings.TrimPrefix(path+"."+key, "."), key, scale, a[key], b[key])
				}
				return
			}
		case []any:
			if b, ok := g.([]any); ok && len(a) == len(b) {
				for i := range a {
					walk(fmt.Sprintf("%s[%d]", path, i), field, scale, a[i], b[i])
				}
				return
			}
		case json.Number:
			if b, ok := g.(json.Number); ok {
				x, xerr := a.Float64()
				y, yerr := b.Float64()
				if xerr == nil && yerr == nil && x == y {
					return
				}
				if xerr == nil && yerr == nil && slices.Contains(optionUnroundedFields, field) {
					gap := math.Abs(x-y) / math.Max(scale, math.Max(math.Abs(x), math.Abs(y)))
					if spread = math.Max(spread, gap); gap <= optionCompareSpread {
						return
					}
				}
			}
		}
		if !reflect.DeepEqual(p, g) {
			add(path, p, g)
		}
	}
	walk("", "", 0, p, g)
	return out, spread, nil
}

func (p *optionReadPlan) describe(w io.Writer) {
	for _, underlying := range sortedStringKeys(p.quotes) {
		if r := p.quotes[underlying]; r.ok {
			fmt.Fprintf(w, "quote %s price=%v\n", underlying, r.value)
		} else {
			fmt.Fprintf(w, "quote %s error=%s\n", underlying, firstNonEmpty(r.reason, "both quote markets failed"))
		}
	}
	lines := make([]string, 0, len(p.windows))
	for key, r := range p.windows {
		text := fmt.Sprintf("window %s %s", key.underlying, candleTimeText(key.startMs))
		if r.ok {
			lines = append(lines, fmt.Sprintf("%s price=%v\n", text, r.value))
		} else {
			lines = append(lines, fmt.Sprintf("%s error=%s\n", text, r.reason))
		}
	}
	slices.Sort(lines)
	fmt.Fprint(w, strings.Join(lines, ""))
}
