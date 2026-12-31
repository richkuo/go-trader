package main

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

const (
	markFreshLimit = 5 * time.Minute
	markClockSkew  = time.Minute

	priceReasonLimit = 300
)

type mark struct {
	Price      float64
	Source     string
	Fallback   bool
	Degraded   bool
	AsOf       time.Time
	ReceivedAt time.Time
	Reason     string

	splits  []yahooEvent
	session yahooSpan
	logged  bool
}

func failedMark(source, format string, args ...any) mark {
	return mark{Source: source, Reason: fmt.Sprintf(format, args...)}
}

func priceReason(text string) string {
	text = maskHLKeyLike(rhRedact(strings.Join(strings.Fields(text), " ")))
	if short := truncateRunes(text, priceReasonLimit); short != text {
		return short + "..."
	}
	return text
}

func (m mark) unusable() string {
	switch {
	case m.Reason != "":
		return m.Reason
	case !finitePositive(m.Price):
		return "the price is not a finite positive number"
	case m.Degraded:
		return "the price came from the degraded " + m.Source + " fallback"
	}
	return ""
}

func (m mark) splitSince(symbol string, opened time.Time) string {
	if opened.IsZero() {
		return ""
	}
	for _, event := range m.splits {
		if event.At <= opened.Unix() {
			continue
		}
		changes, err := event.changesBasis()
		if err != nil {
			return err.Error()
		}
		if changes {
			return fmt.Sprintf("%s split %g on %s changes the price basis, and the book keeps the old share quantity", symbol, event.Ratio, time.Unix(event.At, 0).UTC().Format(time.DateOnly))
		}
	}
	return ""
}

func (m mark) label() string {
	if m.Fallback {
		return m.Source + " (fallback)"
	}
	return m.Source
}

func markTimeProblem(m mark, now time.Time) string {
	asOf := m.AsOf
	switch age := now.Sub(asOf); {
	case asOf.IsZero():
		return "the quote carries no time"
	case age > markFreshLimit:
		return fmt.Sprintf("the quote is stale: its time is %s, older than %s", asOf.UTC().Format(time.RFC3339), markFreshLimit)
	case age < -markClockSkew:
		return fmt.Sprintf("the quote time %s is in the future", asOf.UTC().Format(time.RFC3339))
	}
	return ""
}

type strategyMarks interface {
	view(id string) map[string]float64
	why(id, key string) string
}

func marksFor(m strategyMarks, id string) map[string]float64 {
	if m == nil {
		return nil
	}
	return m.view(id)
}

func missingMarkReason(m strategyMarks, id, key string) string {
	if m == nil {
		return "no price was read"
	}
	return m.why(id, key)
}

type markBook struct {
	plan    *pricePlan
	marks   map[markInstrument]mark
	pending map[markLane]bool
}

func (b *markBook) markFor(id, key string) (markInstrument, mark, string) {
	if b == nil || b.plan == nil {
		return markInstrument{}, mark{}, "no price was read"
	}
	binding, ok := b.plan.bindings[id][key]
	switch {
	case !ok:
		return markInstrument{}, mark{}, "the price plan of this cycle does not cover it"
	case binding.reason != "":
		return markInstrument{}, mark{}, binding.reason
	}
	i := binding.instrument
	m, ok := b.marks[i]
	switch {
	case ok:
		return i, m, firstNonEmpty(m.unusable(), m.splitSince(i.Symbol, binding.opened))
	case b.pending[i.lane()]:
		return i, mark{}, "the price read has not ended"
	}
	return i, mark{}, "the source returned no price"
}

func (b *markBook) view(id string) map[string]float64 {
	out := map[string]float64{}
	if b == nil || b.plan == nil {
		return out
	}
	for key := range b.plan.bindings[id] {
		if _, m, why := b.markFor(id, key); why == "" {
			out[key] = m.Price
		}
	}
	return out
}

func (b *markBook) why(id, key string) string {
	i, _, why := b.markFor(id, key)
	if why == "" || i == (markInstrument{}) {
		return why
	}
	return i.String() + ": " + why
}

func (b *markBook) lanePrices(lane markLane) map[string]float64 {
	out := map[string]float64{}
	if b == nil {
		return out
	}
	for i, m := range b.marks {
		if i.lane() == lane && m.unusable() == "" {
			out[i.Symbol] = m.Price
		}
	}
	return out
}

func (b *markBook) instrumentsFor(ids map[string]bool) []markInstrument {
	if b == nil || b.plan == nil {
		return nil
	}
	if ids == nil {
		return b.plan.instruments
	}
	used := map[markInstrument]bool{}
	for id := range ids {
		for _, binding := range b.plan.bindings[id] {
			used[binding.instrument] = binding.reason == ""
		}
	}
	var out []markInstrument
	for _, i := range b.plan.instruments {
		if used[i] {
			out = append(out, i)
		}
	}
	return out
}

func (b *markBook) shownPrices(ids map[string]bool) map[string]float64 {
	instruments := b.instrumentsFor(ids)
	owners := map[string]int{}
	for _, i := range instruments {
		owners[i.Symbol]++
	}
	out := map[string]float64{}
	for _, i := range instruments {
		m := b.marks[i]
		if m.Reason != "" || !finitePositive(m.Price) {
			continue
		}
		key := i.Symbol
		if owners[key] > 1 {
			key = i.String()
		}
		out[key] = m.Price
	}
	return out
}

func priceKeyBase(key string) string {
	name := key[strings.LastIndex(key, " ")+1:]
	if name != key {
		name, _, _ = strings.Cut(name, "-")
	}
	name, _, _ = strings.Cut(name, "/")
	return strings.ToUpper(name)
}

func (b *markBook) shownFor(strategies []StrategyConfig, asset string) map[string]float64 {
	if asset == "" {
		return b.shownPrices(nil)
	}
	ids := make(map[string]bool, len(strategies))
	for _, sc := range strategies {
		ids[sc.ID] = true
	}
	for _, prices := range []map[string]float64{b.shownPrices(ids), b.shownPrices(nil)} {
		out := map[string]float64{}
		for key, price := range prices {
			if priceKeyBase(key) == asset {
				out[key] = price
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	return nil
}

func (b *markBook) legacyPrices() map[string]float64 {
	out := b.shownPrices(nil)
	for _, i := range b.instrumentsFor(nil) {
		delete(out, i.String())
	}
	return out
}

type markStatusView struct {
	Venue      string   `json:"venue"`
	Market     string   `json:"market"`
	Instrument string   `json:"instrument"`
	Quote      string   `json:"quote,omitempty"`
	Price      *float64 `json:"price,omitempty"`
	Source     string   `json:"source,omitempty"`
	Fallback   bool     `json:"fallback,omitempty"`
	Degraded   bool     `json:"degraded,omitempty"`
	AsOf       string   `json:"as_of,omitempty"`
	ReceivedAt string   `json:"received_at,omitempty"`
	Reason     string   `json:"reason,omitempty"`
}

func (b *markBook) statusViews() []markStatusView {
	out := []markStatusView{}
	for _, i := range b.instrumentsFor(nil) {
		m, ok := b.marks[i]
		if !ok {
			m = failedMark("", "the price read did not end")
		}
		v := markStatusView{Venue: i.Venue, Market: i.Market, Instrument: i.name(), Quote: i.Quote, Source: m.Source, Fallback: m.Fallback, Degraded: m.Degraded, Reason: m.unusable()}
		if m.Reason == "" && finitePositive(m.Price) {
			v.Price = &m.Price
		}
		if !m.AsOf.IsZero() {
			v.AsOf = m.AsOf.UTC().Format(time.RFC3339)
		}
		if !m.ReceivedAt.IsZero() {
			v.ReceivedAt = m.ReceivedAt.UTC().Format(time.RFC3339)
		}
		out = append(out, v)
	}
	return out
}

type marksWithout struct {
	strategyMarks
	drop []string
}

func (m marksWithout) view(id string) map[string]float64 {
	return pricesWithoutSymbols(marksFor(m.strategyMarks, id), m.drop)
}

func strategyPriceGaps(id string, s *StrategyState, marks strategyMarks) []string {
	if s == nil || len(s.Positions) == 0 {
		return nil
	}
	return positionPriceGaps(id, s, marksFor(marks, id), func(key string) string { return missingMarkReason(marks, id, key) })
}

func positionPriceGaps(id string, s *StrategyState, prices map[string]float64, why func(key string) string) []string {
	var gaps []string
	for _, key := range sortedPositionKeys(s.Positions) {
		if pos := s.Positions[key]; pos != nil && pos.Quantity != 0 && !finitePositive(prices[key]) {
			gaps = append(gaps, fmt.Sprintf("%s %s has no current mark (%s)", id, key, why(key)))
		}
	}
	return gaps
}

func optionPriceGaps(sc StrategyConfig, s *StrategyState, intervalSeconds int, now time.Time) []string {
	if s == nil || len(s.OptionPositions) == 0 {
		return nil
	}
	var gaps []string
	clock := newOptionHarvestClock(sc, intervalSeconds, now)
	for _, key := range sortedOptionLegKeys(s.OptionPositions) {
		leg := s.OptionPositions[key]
		if leg == nil || optionLegAwaitingSettlement(s.Platform, leg, now) {
			continue
		}
		if reason := optionValueGap(leg, clock); reason != "" {
			gaps = append(gaps, fmt.Sprintf("%s option %s: %s", sc.ID, key, reason))
		}
	}
	return gaps
}

func displayGaps(s *StrategyState, marks strategyMarks) string {
	if s == nil || s.SharedWalletValueSet || marks == nil {
		return ""
	}
	return strings.Join(strategyPriceGaps(s.ID, s, marks), "; ")
}

func stateMarkGaps(ids []string, states map[string]*StrategyState, marks strategyMarks) []string {
	ids = append([]string(nil), ids...)
	sort.Strings(ids)
	var gaps []string
	for _, id := range ids {
		gaps = append(gaps, strategyPriceGaps(id, states[id], marks)...)
	}
	return gaps
}
