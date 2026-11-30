package main

import (
	"math"
	"sort"
	"strings"
	"time"
)

const (
	attributionContractVersion = 1
	attributionIdentity        = "net = entry + exit - slippage - fees + funding + unsplit"

	attributionGroupExitReason = "exit_reason"
	attributionGroupRegime     = "regime"
	attributionGroupEntryStyle = "entry_style"
	attributionGroupStrategy   = "strategy"

	attributionExcludeSynthetic    = "synthetic_close"
	attributionExcludeUnsupported  = "unsupported_instrument"
	attributionExcludeOpen         = "open_or_partial"
	attributionExcludeInvalidFills = "invalid_fill_evidence"
	attributionExcludeNoDiag       = "missing_diagnostics"
	attributionExcludeDupDiag      = "duplicate_diagnostics"

	attributionReasonLegacy            = "legacy_basis"
	attributionReasonModeledRecon      = "modeled_reconciliation_close"
	attributionReasonUnits             = "units_unverified"
	attributionReasonRefMissing        = "reference_missing"
	attributionReasonRefRebound        = "reference_binding_changed"
	attributionReasonNotApplicable     = "not_applicable"
	attributionReasonNotBooked         = "not_booked"
	attributionReasonNoObservation     = "no_booked_observation"
	attributionReasonInstrumentUnknown = "instrument_unknown"
	attributionReasonExposure          = "exposure_not_constant"
	attributionReasonCandles           = "candle_metrics_unavailable"
	attributionReasonGrossMismatch     = "gross_not_price_result"
	attributionReasonCoverage          = "incomplete_coverage"

	attributionUnsplitPriceResult    = "price_result_unsplit"
	attributionUnsplitLegacy         = "legacy_basis_unsplit"
	attributionUnsplitFundingOutside = "funding_outside_holding_window"

	attributionFlagLegacy           = "legacy_basis"
	attributionFlagProvisionalFees  = "provisional_fees"
	attributionFlagModeledRecon     = "modeled_reconciliation"
	attributionFlagFundingOutside   = "funding_outside_holding_window"
	attributionFlagFundingUnproven  = "funding_coverage_unproven"
	attributionFlagCloseResidue     = "final_close_quantity_differs"
	attributionNetBasisLedger       = "position_ledger"
	attributionNetBasisDiagFallback = "diagnostics_row_fallback"

	attributionFundingWriterHyperliquid = "hyperliquid"
	attributionFundingWriterNone        = "none"
	attributionFundingWriterUnknown     = "unknown"

	attributionUnknownLabel = "unknown"
	attributionTolerance    = 1e-9
)

var attributionGroupChoices = map[string]bool{
	attributionGroupExitReason: true,
	attributionGroupRegime:     true,
	attributionGroupEntryStyle: true,
	attributionGroupStrategy:   true,
}

var attributionExclusionOrder = []string{
	attributionExcludeSynthetic,
	attributionExcludeUnsupported,
	attributionExcludeOpen,
	attributionExcludeInvalidFills,
	attributionExcludeNoDiag,
	attributionExcludeDupDiag,
}

type attributionKey struct {
	Role       storageRole
	StrategyID string
	PositionID string
}

type attributionLedgerNet struct {
	Net      float64
	FillRows int
}

func attributionFillRole(t Trade) string {
	return tradeReviewRole(t)
}

func attributionLedgerNets(role storageRole, trades []Trade) map[attributionKey]attributionLedgerNet {
	out := make(map[attributionKey]attributionLedgerNet)
	for _, t := range trades {
		if t.PositionID == "" || t.TradeType == quoteFeeAdjustmentType {
			continue
		}
		k := attributionKey{Role: role, StrategyID: t.StrategyID, PositionID: t.PositionID}
		v := out[k]
		v.Net += tradeLedgerDelta(t)
		if t.TradeType != TradeTypeFunding {
			v.FillRows++
		}
		out[k] = v
	}
	return out
}

func diagnosticsNetFor(r TradeDiagnosticsRow, ledger map[attributionKey]attributionLedgerNet) (float64, string) {
	if r.PositionID != "" {
		if v, ok := ledger[attributionKey{Role: r.SourceRole, StrategyID: r.StrategyID, PositionID: r.PositionID}]; ok && v.FillRows > 0 {
			return v.Net, attributionNetBasisLedger
		}
	}
	return r.RealizedPnL, attributionNetBasisDiagFallback
}

type attributionComponent struct {
	Value  *float64 `json:"value"`
	Reason string   `json:"reason,omitempty"`
	Basis  string   `json:"basis,omitempty"`
}

type attributionTotal struct {
	Value        *float64       `json:"value"`
	Reason       string         `json:"reason,omitempty"`
	Basis        string         `json:"basis,omitempty"`
	Applicable   int            `json:"applicable"`
	Covered      int            `json:"covered"`
	Inapplicable int            `json:"inapplicable"`
	NullReasons  map[string]int `json:"null_reasons,omitempty"`
}

type attributionSlippageCoverage struct {
	Fills      int `json:"fills"`
	Referenced int `json:"referenced"`
}

type attributionPosition struct {
	StrategyID       string                      `json:"strategy_id"`
	PositionID       string                      `json:"position_id"`
	SourceRole       string                      `json:"source_role"`
	Symbol           string                      `json:"symbol"`
	Side             string                      `json:"side"`
	Instrument       string                      `json:"instrument"`
	OpenedAt         time.Time                   `json:"opened_at"`
	ClosedAt         time.Time                   `json:"closed_at"`
	ExitReason       string                      `json:"exit_reason"`
	Regime           string                      `json:"regime"`
	EntryStyle       string                      `json:"entry_style"`
	OpenStrategy     string                      `json:"open_strategy"`
	Net              float64                     `json:"net"`
	GrossPriceResult *float64                    `json:"gross_price_result"`
	Entry            attributionComponent        `json:"entry_quality"`
	Exit             attributionComponent        `json:"exit_quality"`
	Slippage         attributionComponent        `json:"slippage"`
	Fees             attributionComponent        `json:"fees"`
	Funding          attributionComponent        `json:"funding"`
	Unsplit          float64                     `json:"unsplit"`
	UnsplitReasons   []string                    `json:"unsplit_reasons"`
	Flags            []string                    `json:"flags"`
	FundingWriter    string                      `json:"funding_writer"`
	SlippageCoverage attributionSlippageCoverage `json:"slippage_coverage"`
	EntryBenchmark   string                      `json:"entry_benchmark,omitempty"`
}

type attributionGroup struct {
	Key        string           `json:"key"`
	Positions  int              `json:"positions"`
	Wins       int              `json:"wins"`
	Losses     int              `json:"losses"`
	BreakEven  int              `json:"break_even"`
	Net        float64          `json:"net"`
	Expectancy float64          `json:"expectancy"`
	Entry      attributionTotal `json:"entry_quality"`
	Exit       attributionTotal `json:"exit_quality"`
	Slippage   attributionTotal `json:"slippage"`
	Fees       attributionTotal `json:"fees"`
	Funding    attributionTotal `json:"funding"`
	Unsplit    float64          `json:"unsplit"`
	LowSample  bool             `json:"low_sample"`
	MinSample  int              `json:"min_sample"`
}

type attributionStrategyLine struct {
	StrategyID          string  `json:"strategy_id"`
	SourceRole          string  `json:"source_role"`
	UnattachedFunding   float64 `json:"unattached_funding"`
	UnattachedRows      int     `json:"unattached_funding_rows"`
	FeeCorrections      float64 `json:"fee_corrections"`
	FeeCorrectionRows   int     `json:"fee_correction_rows"`
	MissingPositionRows int     `json:"missing_position_id_rows"`
}

type attributionBlock struct {
	Partition             string                    `json:"partition"`
	ContractVersion       int                       `json:"contract_version"`
	Identity              string                    `json:"identity"`
	GroupBy               string                    `json:"group_by"`
	Since                 *time.Time                `json:"since"`
	Strategy              string                    `json:"strategy,omitempty"`
	Groups                []attributionGroup        `json:"groups"`
	Total                 attributionGroup          `json:"total"`
	Positions             []attributionPosition     `json:"positions"`
	Exclusions            map[string]int            `json:"exclusions"`
	MissingPositionIDRows int                       `json:"missing_position_id_rows"`
	StrategyLines         []attributionStrategyLine `json:"strategy_lines"`
	FundingIncomplete     bool                      `json:"funding_incomplete"`
	Notes                 []string                  `json:"notes"`
}

type attributionOptions struct {
	GroupBy        string
	Since          time.Time
	Strategy       string
	FundingWriters map[string]string
}

var attributionNotes = []string{
	"fees are a cost; a recorded rebate is a negative fee",
	"slippage is a cost: buys use fill minus reference, sells use reference minus fill, times executed economic quantity",
	"entry and exit quality are retrospective candle estimates; the candle window can include movement before entry and after exit within its boundary bars, and no post-exit excursion is computed",
	"funding is a booked observation; an absent row is unknown unless the instrument has no funding",
	"unsplit is booked net minus the visible components, so every position and group reconciles to booked net",
}

func fundingWriterFor(sc StrategyConfig) string {
	if sc.Type != "perps" {
		return attributionFundingWriterNone
	}
	switch sc.Platform {
	case "hyperliquid":
		return attributionFundingWriterHyperliquid
	case "okx":
		return attributionFundingWriterNone
	}
	return attributionFundingWriterUnknown
}

func attributionFundingWriters(cfgs []StrategyConfig) map[string]string {
	out := make(map[string]string, len(cfgs))
	for _, sc := range cfgs {
		out[sc.ID] = fundingWriterFor(sc)
	}
	return out
}

func attributionLess(a, b Trade) bool {
	if !a.Timestamp.Equal(b.Timestamp) {
		return a.Timestamp.Before(b.Timestamp)
	}
	return a.sourceRowID < b.sourceRowID
}

func attributionFinite(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0)
}

func attributionClose(a, b float64) bool {
	return math.Abs(a-b) <= attributionTolerance*math.Max(1, math.Max(math.Abs(a), math.Abs(b)))
}

func ptrFloat(v float64) *float64 {
	return &v
}

type attributionCandidate struct {
	key         attributionKey
	fills       []Trade
	funding     []Trade
	unsupported []Trade
	diags       []TradeDiagnosticsRow
	book        []attributionBookRow
}

type attributionAccumulator struct {
	opts          attributionOptions
	positions     []attributionPosition
	exclusions    map[string]int
	missingIDRows int
	lines         map[attributionKey]*attributionStrategyLine
}

func newAttributionAccumulator(opts attributionOptions) *attributionAccumulator {
	ex := make(map[string]int, len(attributionExclusionOrder))
	for _, r := range attributionExclusionOrder {
		ex[r] = 0
	}
	return &attributionAccumulator{opts: opts, exclusions: ex, lines: map[attributionKey]*attributionStrategyLine{}}
}

func (acc *attributionAccumulator) inWindow(t time.Time) bool {
	return acc.opts.Since.IsZero() || !t.Before(acc.opts.Since)
}

func (acc *attributionAccumulator) line(role storageRole, strategyID string) *attributionStrategyLine {
	k := attributionKey{Role: role, StrategyID: strategyID}
	l := acc.lines[k]
	if l == nil {
		l = &attributionStrategyLine{StrategyID: strategyID, SourceRole: string(role)}
		acc.lines[k] = l
	}
	return l
}

func (acc *attributionAccumulator) addFile(read *attributionFileRead, keep func(strategyID string) bool) {
	if read == nil {
		return
	}
	role := read.Role
	cands := make(map[attributionKey]*attributionCandidate)
	cand := func(k attributionKey) *attributionCandidate {
		c := cands[k]
		if c == nil {
			c = &attributionCandidate{key: k}
			cands[k] = c
		}
		return c
	}
	for _, t := range read.Trades {
		if !keep(t.StrategyID) {
			continue
		}
		switch {
		case t.TradeType == quoteFeeAdjustmentType:
			if acc.inWindow(t.Timestamp) {
				l := acc.line(role, t.StrategyID)
				l.FeeCorrections += tradeLedgerDelta(t)
				l.FeeCorrectionRows++
			}
			continue
		case t.PositionID == "" && t.TradeType == TradeTypeFunding:
			if acc.inWindow(t.Timestamp) {
				l := acc.line(role, t.StrategyID)
				l.UnattachedFunding += tradeLedgerDelta(t)
				l.UnattachedRows++
			}
			continue
		case t.PositionID == "":
			if acc.inWindow(t.Timestamp) {
				acc.missingIDRows++
				acc.line(role, t.StrategyID).MissingPositionRows++
			}
			continue
		}
		c := cand(attributionKey{Role: role, StrategyID: t.StrategyID, PositionID: t.PositionID})
		switch attributionFillRole(t) {
		case "funding":
			c.funding = append(c.funding, t)
		case "unsupported":
			c.unsupported = append(c.unsupported, t)
		default:
			c.fills = append(c.fills, t)
		}
	}
	for _, d := range read.Diagnostics {
		if !keep(d.StrategyID) {
			continue
		}
		if d.PositionID == "" {
			if acc.inWindow(d.ClosedAt) {
				acc.missingIDRows++
				acc.line(role, d.StrategyID).MissingPositionRows++
			}
			continue
		}
		c := cand(attributionKey{Role: role, StrategyID: d.StrategyID, PositionID: d.PositionID})
		c.diags = append(c.diags, d)
	}
	for _, b := range read.Book {
		if b.PositionID == "" || !keep(b.StrategyID) || b.Quantity == 0 {
			continue
		}
		k := attributionKey{Role: role, StrategyID: b.StrategyID, PositionID: b.PositionID}
		if c := cands[k]; c != nil {
			c.book = append(c.book, b)
		}
	}
	keys := make([]attributionKey, 0, len(cands))
	for k := range cands {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].StrategyID != keys[j].StrategyID {
			return keys[i].StrategyID < keys[j].StrategyID
		}
		return keys[i].PositionID < keys[j].PositionID
	})
	for _, k := range keys {
		acc.addCandidate(cands[k])
	}
}

func (c *attributionCandidate) latestEvent() time.Time {
	var latest time.Time
	for _, group := range [][]Trade{c.fills, c.funding, c.unsupported} {
		for _, t := range group {
			if t.Timestamp.After(latest) {
				latest = t.Timestamp
			}
		}
	}
	for _, d := range c.diags {
		if d.ClosedAt.After(latest) {
			latest = d.ClosedAt
		}
	}
	return latest
}

func (acc *attributionAccumulator) exclude(c *attributionCandidate, reason string) {
	if acc.inWindow(c.latestEvent()) {
		acc.exclusions[reason]++
	}
}

func (acc *attributionAccumulator) addCandidate(c *attributionCandidate) {
	sort.SliceStable(c.fills, func(i, j int) bool { return attributionLess(c.fills[i], c.fills[j]) })
	sort.SliceStable(c.funding, func(i, j int) bool { return attributionLess(c.funding[i], c.funding[j]) })
	if len(c.fills) == 0 && len(c.unsupported) == 0 && len(c.diags) == 0 {
		for _, f := range c.funding {
			if acc.inWindow(f.Timestamp) {
				l := acc.line(c.key.Role, c.key.StrategyID)
				l.UnattachedFunding += tradeLedgerDelta(f)
				l.UnattachedRows++
			}
		}
		return
	}
	for _, d := range c.diags {
		if diagExcludedReason(d.CloseReason) {
			acc.exclude(c, attributionExcludeSynthetic)
			return
		}
	}
	if len(c.unsupported) > 0 {
		acc.exclude(c, attributionExcludeUnsupported)
		return
	}
	fv := analyzeAttributionFills(c.fills)
	residueClose := len(c.book) == 0 && len(c.diags) == 1 && fv.problem == "" && fv.finalIsClose && (fv.remaining > fv.tol || fv.finalOverClose)
	if len(c.book) > 0 || (len(c.fills) > 0 && (fv.closes == 0 || fv.remaining > fv.tol) && !residueClose) {
		acc.exclude(c, attributionExcludeOpen)
		return
	}
	if len(c.fills) == 0 || fv.problem != "" || (fv.finalOverClose && !residueClose) {
		acc.exclude(c, attributionExcludeInvalidFills)
		return
	}
	fv.residueClose = residueClose
	if len(c.diags) == 1 {
		d := c.diags[0]
		if d.Symbol != fv.symbol || d.Side != fv.side {
			acc.exclude(c, attributionExcludeInvalidFills)
			return
		}
	}
	switch len(c.diags) {
	case 0:
		acc.exclude(c, attributionExcludeNoDiag)
		return
	case 1:
	default:
		acc.exclude(c, attributionExcludeDupDiag)
		return
	}
	finalClose := fv.lastClose
	if !acc.inWindow(finalClose) {
		return
	}
	acc.positions = append(acc.positions, acc.computePosition(c, fv, c.diags[0]))
}

type attributionFillView struct {
	symbol         string
	side           string
	opens          []Trade
	closes         int
	closeRows      []Trade
	remaining      float64
	tol            float64
	firstOpen      time.Time
	lastClose      time.Time
	problem        string
	finalIsClose   bool
	finalOverClose bool
	residueClose   bool
}

func analyzeAttributionFills(fills []Trade) attributionFillView {
	var v attributionFillView
	if len(fills) == 0 {
		v.problem = "no fills"
		return v
	}
	openSide := ""
	var openQty float64
	for _, t := range fills {
		if t.Timestamp.IsZero() || !attributionFinite(t.Quantity) || !attributionFinite(t.Price) || t.Quantity <= 0 || t.Price <= 0 {
			v.problem = "non-finite or non-positive fill"
			continue
		}
		if v.symbol == "" {
			v.symbol = t.Symbol
		} else if t.Symbol != v.symbol {
			v.problem = "fills name two symbols"
		}
		side := strings.ToLower(strings.TrimSpace(t.Side))
		if !t.IsClose {
			if side != "buy" && side != "sell" {
				v.problem = "opening fill has no buy or sell side"
			} else if openSide == "" {
				openSide = side
			} else if side != openSide {
				v.problem = "opening fills have both sides"
			}
			v.opens = append(v.opens, t)
			openQty += t.Quantity
		} else {
			v.closeRows = append(v.closeRows, t)
		}
	}
	switch openSide {
	case "buy":
		v.side = "long"
	case "sell":
		v.side = "short"
	}
	v.tol = math.Max(1e-12, 1e-9*openQty)
	running := 0.0
	closedOut := false
	for i, t := range fills {
		if t.IsClose {
			if running <= v.tol && v.problem == "" {
				v.problem = "closing fill before an opening fill"
			}
			if v.side != "" && !strings.EqualFold(strings.TrimSpace(t.Side), closeTradeSide(v.side)) {
				v.problem = "closing fill side does not reduce the position"
			}
			running -= t.Quantity
			if running < -v.tol {
				if i == len(fills)-1 {
					v.finalOverClose = true
				} else {
					v.problem = "closing fills exceed the opened quantity"
				}
			}
			if math.Abs(running) <= v.tol {
				closedOut = true
			}
			v.closes++
			v.lastClose = t.Timestamp
		} else {
			if closedOut {
				v.problem = "the position id is reused after the position closed"
			}
			running += t.Quantity
		}
	}
	if len(v.opens) == 0 && v.problem == "" {
		v.problem = "no opening fill"
	}
	v.finalIsClose = len(fills) > 0 && fills[len(fills)-1].IsClose
	if len(v.opens) > 0 {
		v.firstOpen = v.opens[0].Timestamp
	}
	v.remaining = running
	return v
}

func attributionInstrument(opens []Trade) string {
	class := ""
	for _, t := range opens {
		c := ""
		switch t.TradeType {
		case "spot":
			c = "spot"
		case "futures":
			c = "futures"
		case "perps", scaleInTradeType:
			c = "perps"
		default:
			return attributionUnknownLabel
		}
		if class == "" {
			class = c
		} else if class != c {
			return attributionUnknownLabel
		}
	}
	if class == "" {
		return attributionUnknownLabel
	}
	return class
}

func attributionSpotValueMatches(t Trade) bool {
	notional := t.Quantity * t.Price
	if attributionClose(t.Value, notional) {
		return true
	}
	if !attributionFinite(t.ExchangeFee) {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(t.Side)) {
	case "buy":
		return attributionClose(t.Value, notional+t.ExchangeFee)
	case "sell":
		return attributionClose(t.Value, notional-t.ExchangeFee)
	}
	return false
}

func attributionFuturesMultiplier(fills []Trade) (float64, bool) {
	var mult float64
	closes := 0
	for _, t := range fills {
		if !t.IsClose {
			continue
		}
		notional := t.Quantity * t.Price
		if !(notional > 0) || !attributionFinite(t.Value) || t.Value <= 0 {
			return 0, false
		}
		m := t.Value / notional
		if closes == 0 {
			mult = m
		} else if !attributionClose(m, mult) {
			return 0, false
		}
		closes++
	}
	if closes == 0 || !attributionFinite(mult) || mult <= 0 {
		return 0, false
	}
	return mult, true
}

func attributionEconomicQuantities(instrument string, fills []Trade) ([]float64, bool) {
	out := make([]float64, len(fills))
	switch instrument {
	case "perps":
		for i, t := range fills {
			if !attributionClose(t.Value, t.Quantity*t.Price) {
				return nil, false
			}
			out[i] = t.Quantity
		}
	case "spot":
		for i, t := range fills {
			if !attributionSpotValueMatches(t) {
				return nil, false
			}
			out[i] = t.Quantity
		}
	case "futures":
		mult, ok := attributionFuturesMultiplier(fills)
		if !ok {
			return nil, false
		}
		for i, t := range fills {
			out[i] = t.Quantity * mult
		}
	default:
		return nil, false
	}
	return out, true
}

func attributionFirstOpen(opens []Trade) Trade {
	return opens[0]
}

func (acc *attributionAccumulator) computePosition(c *attributionCandidate, fv attributionFillView, diag TradeDiagnosticsRow) attributionPosition {
	first := attributionFirstOpen(fv.opens)
	p := attributionPosition{
		StrategyID:     c.key.StrategyID,
		PositionID:     c.key.PositionID,
		SourceRole:     string(c.key.Role),
		Symbol:         fv.symbol,
		Side:           fv.side,
		Instrument:     attributionInstrument(fv.opens),
		OpenedAt:       fv.firstOpen,
		ClosedAt:       fv.lastClose,
		ExitReason:     diag.CloseReason,
		Regime:         diag.RegimeAtOpen,
		EntryStyle:     first.EntryStyle,
		OpenStrategy:   first.OpenStrategy,
		UnsplitReasons: []string{},
		Flags:          []string{},
		FundingWriter:  attributionFundingWriterUnknown,
	}
	if p.ExitReason == "" {
		p.ExitReason = attributionUnknownLabel
	}
	if p.Regime == "" {
		p.Regime = attributionUnknownLabel
	}
	if p.EntryStyle == "" {
		p.EntryStyle = attributionUnknownLabel
	}
	if p.OpenStrategy == "" {
		p.OpenStrategy = attributionUnknownLabel
	}
	if w, ok := acc.opts.FundingWriters[c.key.StrategyID]; ok {
		p.FundingWriter = w
	}
	flag := func(f string) {
		for _, x := range p.Flags {
			if x == f {
				return
			}
		}
		p.Flags = append(p.Flags, f)
	}

	legacy := false
	provisional := false
	modeledRecon := false
	var gross, fees float64
	for _, t := range c.fills {
		p.Net += tradeLedgerDelta(t)
		if t.IsClose {
			if !t.PnLGross {
				legacy = true
			}
			gross += t.RealizedPnL
		}
		fees += t.ExchangeFee
		if t.FeeSource == FeeSourceUserFillsPending {
			provisional = true
		}
		if t.FeeSource == FeeSourceReconcileAdjustment {
			modeledRecon = true
		}
	}
	var fundingIn, fundingOut float64
	inRows, outRows := 0, 0
	for _, f := range c.funding {
		d := tradeLedgerDelta(f)
		p.Net += d
		if f.Timestamp.Before(fv.firstOpen) || f.Timestamp.After(fv.lastClose) {
			fundingOut += d
			outRows++
		} else {
			fundingIn += d
			inRows++
		}
	}
	if legacy {
		flag(attributionFlagLegacy)
	}
	if provisional {
		flag(attributionFlagProvisionalFees)
	}
	if modeledRecon {
		flag(attributionFlagModeledRecon)
	}
	if outRows > 0 {
		flag(attributionFlagFundingOutside)
	}
	if fv.residueClose {
		flag(attributionFlagCloseResidue)
	}

	econ, unitsOK := attributionEconomicQuantities(p.Instrument, c.fills)

	if legacy {
		p.Fees = attributionComponent{Reason: attributionReasonLegacy}
	} else {
		p.Fees = attributionComponent{Value: ptrFloat(fees)}
		if provisional {
			p.Fees.Basis = "provisional"
		} else {
			p.Fees.Basis = "booked"
		}
		p.GrossPriceResult = ptrFloat(gross)
	}

	p.SlippageCoverage.Fills = len(c.fills)
	measured, modeled := 0, 0
	rebound := false
	var slip float64
	for i, t := range c.fills {
		if t.ReferencePrice == nil || !tradeReferencePriceUsable(*t.ReferencePrice) {
			continue
		}
		if !tradeReferenceMeasured[t.ReferenceSource] && !tradeReferenceModeled[t.ReferenceSource] {
			continue
		}
		p.SlippageCoverage.Referenced++
		if t.ReferenceOrderBinding != tradeReferenceBinding(t) {
			rebound = true
			continue
		}
		if tradeReferenceModeled[t.ReferenceSource] {
			modeled++
		} else {
			measured++
		}
		if unitsOK {
			ref := *t.ReferencePrice
			if strings.EqualFold(strings.TrimSpace(t.Side), "buy") {
				slip += (t.Price - ref) * econ[i]
			} else {
				slip += (ref - t.Price) * econ[i]
			}
		}
	}
	switch {
	case legacy:
		p.Slippage = attributionComponent{Reason: attributionReasonLegacy}
	case modeledRecon:
		p.Slippage = attributionComponent{Reason: attributionReasonModeledRecon}
	case !unitsOK:
		p.Slippage = attributionComponent{Reason: attributionReasonUnits}
	case rebound:
		p.Slippage = attributionComponent{Reason: attributionReasonRefRebound}
	case measured+modeled < len(c.fills):
		p.Slippage = attributionComponent{Reason: attributionReasonRefMissing}
	default:
		basis := "measured"
		if modeled > 0 && measured > 0 {
			basis = "mixed"
		} else if modeled > 0 {
			basis = "modeled"
		}
		p.Slippage = attributionComponent{Value: ptrFloat(slip), Basis: basis}
	}

	switch p.Instrument {
	case "spot", "futures":
		p.Funding = attributionComponent{Value: ptrFloat(0), Basis: attributionReasonNotApplicable}
	case "perps":
		switch {
		case inRows > 0:
			p.Funding = attributionComponent{Value: ptrFloat(fundingIn), Basis: "booked_observation"}
			flag(attributionFlagFundingUnproven)
		case p.FundingWriter == attributionFundingWriterNone:
			p.Funding = attributionComponent{Reason: attributionReasonNotBooked}
		default:
			p.Funding = attributionComponent{Reason: attributionReasonNoObservation}
		}
	default:
		p.Funding = attributionComponent{Reason: attributionReasonInstrumentUnknown}
	}

	qualityReason := ""
	switch {
	case legacy:
		qualityReason = attributionReasonLegacy
	case !unitsOK:
		qualityReason = attributionReasonUnits
	case len(fv.opens) != 1 || len(fv.closeRows) != 1 || !attributionClose(fv.opens[0].Quantity, fv.closeRows[0].Quantity):
		qualityReason = attributionReasonExposure
	case diag.MetricsStatus != diagMetricsOK || diag.MFEPrice == nil || !tradeReferencePriceUsable(*diag.MFEPrice) || diag.Side != fv.side:
		qualityReason = attributionReasonCandles
	}
	if qualityReason == "" {
		openIdx, closeIdx := -1, -1
		for i, t := range c.fills {
			if t.IsClose {
				closeIdx = i
			} else {
				openIdx = i
			}
		}
		q := econ[openIdx]
		open, cls := c.fills[openIdx], c.fills[closeIdx]
		priceResult := q * (cls.Price - open.Price)
		if fv.side == "short" {
			priceResult = -priceResult
		}
		if !attributionClose(priceResult, gross) {
			qualityReason = attributionReasonGrossMismatch
		} else {
			bench := open.Price
			p.EntryBenchmark = "booked_open_price"
			slipAvail := 0.0
			if p.Slippage.Value != nil {
				bench = *open.ReferencePrice
				p.EntryBenchmark = "open_reference"
				slipAvail = *p.Slippage.Value
			}
			entry := q * (*diag.MFEPrice - bench)
			if fv.side == "short" {
				entry = q * (bench - *diag.MFEPrice)
			}
			p.Entry = attributionComponent{Value: ptrFloat(entry), Basis: "candle_estimate"}
			p.Exit = attributionComponent{Value: ptrFloat(gross + slipAvail - entry), Basis: "candle_estimate"}
		}
	}
	if qualityReason != "" {
		p.Entry = attributionComponent{Reason: qualityReason}
		p.Exit = attributionComponent{Reason: qualityReason}
	}

	visible := 0.0
	if p.Entry.Value != nil {
		visible += *p.Entry.Value
	}
	if p.Exit.Value != nil {
		visible += *p.Exit.Value
	}
	if p.Slippage.Value != nil {
		visible -= *p.Slippage.Value
	}
	if p.Fees.Value != nil {
		visible -= *p.Fees.Value
	}
	if p.Funding.Value != nil {
		visible += *p.Funding.Value
	}
	p.Unsplit = p.Net - visible
	if legacy {
		p.UnsplitReasons = append(p.UnsplitReasons, attributionUnsplitLegacy)
	} else if p.Entry.Value == nil {
		p.UnsplitReasons = append(p.UnsplitReasons, attributionUnsplitPriceResult)
	}
	if outRows > 0 {
		p.UnsplitReasons = append(p.UnsplitReasons, attributionUnsplitFundingOutside)
	}
	return p
}

func attributionGroupKey(p attributionPosition, groupBy string) string {
	switch groupBy {
	case attributionGroupExitReason:
		return p.ExitReason
	case attributionGroupRegime:
		return p.Regime
	case attributionGroupEntryStyle:
		return p.EntryStyle
	default:
		return p.StrategyID
	}
}

type attributionTotalBuilder struct {
	sum          float64
	applicable   int
	covered      int
	inapplicable int
	reasons      map[string]int
	bases        map[string]bool
}

func (b *attributionTotalBuilder) add(c attributionComponent) {
	if c.Basis == attributionReasonNotApplicable {
		b.inapplicable++
		return
	}
	b.applicable++
	if c.Value != nil {
		b.covered++
		b.sum += *c.Value
		if c.Basis != "" {
			if b.bases == nil {
				b.bases = map[string]bool{}
			}
			b.bases[c.Basis] = true
		}
		return
	}
	if b.reasons == nil {
		b.reasons = map[string]int{}
	}
	b.reasons[c.Reason]++
}

func (b *attributionTotalBuilder) total() attributionTotal {
	t := attributionTotal{Applicable: b.applicable, Covered: b.covered, Inapplicable: b.inapplicable, NullReasons: b.reasons}
	switch {
	case b.applicable == 0 && b.inapplicable > 0:
		t.Value = ptrFloat(0)
		t.Basis = attributionReasonNotApplicable
	case b.applicable == 0:
		t.Value = ptrFloat(0)
	case b.covered == b.applicable:
		t.Value = ptrFloat(b.sum)
		bases := make([]string, 0, len(b.bases))
		for k := range b.bases {
			bases = append(bases, k)
		}
		sort.Strings(bases)
		if len(bases) == 1 {
			t.Basis = bases[0]
		} else if len(bases) > 1 {
			t.Basis = "mixed"
		}
	default:
		t.Reason = attributionReasonCoverage
	}
	return t
}

func buildAttributionGroup(key string, positions []attributionPosition) attributionGroup {
	g := attributionGroup{Key: key, MinSample: diagDefaultMinTrades}
	var entry, exit, slip, fees, funding attributionTotalBuilder
	for _, p := range positions {
		g.Positions++
		g.Net += p.Net
		switch {
		case p.Net > 0:
			g.Wins++
		case p.Net < 0:
			g.Losses++
		default:
			g.BreakEven++
		}
		entry.add(p.Entry)
		exit.add(p.Exit)
		slip.add(p.Slippage)
		fees.add(p.Fees)
		funding.add(p.Funding)
	}
	g.Entry, g.Exit, g.Slippage, g.Fees, g.Funding = entry.total(), exit.total(), slip.total(), fees.total(), funding.total()
	if g.Positions > 0 {
		g.Expectancy = g.Net / float64(g.Positions)
	}
	visible := 0.0
	if g.Entry.Value != nil {
		visible += *g.Entry.Value
	}
	if g.Exit.Value != nil {
		visible += *g.Exit.Value
	}
	if g.Slippage.Value != nil {
		visible -= *g.Slippage.Value
	}
	if g.Fees.Value != nil {
		visible -= *g.Fees.Value
	}
	if g.Funding.Value != nil {
		visible += *g.Funding.Value
	}
	g.Unsplit = g.Net - visible
	g.LowSample = g.Positions < g.MinSample
	return g
}

func (acc *attributionAccumulator) block(partition string) attributionBlock {
	b := attributionBlock{
		Partition:             partition,
		ContractVersion:       attributionContractVersion,
		Identity:              attributionIdentity,
		GroupBy:               acc.opts.GroupBy,
		Strategy:              acc.opts.Strategy,
		Groups:                []attributionGroup{},
		Positions:             acc.positions,
		Exclusions:            acc.exclusions,
		MissingPositionIDRows: acc.missingIDRows,
		StrategyLines:         []attributionStrategyLine{},
		Notes:                 attributionNotes,
	}
	if !acc.opts.Since.IsZero() {
		s := acc.opts.Since
		b.Since = &s
	}
	if b.Positions == nil {
		b.Positions = []attributionPosition{}
	}
	sort.SliceStable(b.Positions, func(i, j int) bool {
		if !b.Positions[i].ClosedAt.Equal(b.Positions[j].ClosedAt) {
			return b.Positions[i].ClosedAt.After(b.Positions[j].ClosedAt)
		}
		if b.Positions[i].StrategyID != b.Positions[j].StrategyID {
			return b.Positions[i].StrategyID < b.Positions[j].StrategyID
		}
		return b.Positions[i].PositionID < b.Positions[j].PositionID
	})
	byKey := map[string][]attributionPosition{}
	for _, p := range b.Positions {
		k := attributionGroupKey(p, acc.opts.GroupBy)
		byKey[k] = append(byKey[k], p)
		for _, f := range p.Flags {
			if f == attributionFlagFundingUnproven {
				b.FundingIncomplete = true
			}
		}
	}
	keys := make([]string, 0, len(byKey))
	for k := range byKey {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		b.Groups = append(b.Groups, buildAttributionGroup(k, byKey[k]))
	}
	b.Total = buildAttributionGroup("total", b.Positions)
	lineKeys := make([]attributionKey, 0, len(acc.lines))
	for k := range acc.lines {
		lineKeys = append(lineKeys, k)
	}
	sort.Slice(lineKeys, func(i, j int) bool {
		if lineKeys[i].StrategyID != lineKeys[j].StrategyID {
			return lineKeys[i].StrategyID < lineKeys[j].StrategyID
		}
		return lineKeys[i].Role < lineKeys[j].Role
	})
	for _, k := range lineKeys {
		b.StrategyLines = append(b.StrategyLines, *acc.lines[k])
	}
	return b
}

func computeTradeAttribution(partition string, reads []*attributionFileRead, keep func(storageRole, string) bool, opts attributionOptions) attributionBlock {
	if opts.GroupBy == "" {
		opts.GroupBy = attributionGroupStrategy
	}
	if keep == nil {
		keep = func(storageRole, string) bool { return true }
	}
	acc := newAttributionAccumulator(opts)
	for _, r := range reads {
		if r == nil {
			continue
		}
		role := r.Role
		acc.addFile(r, func(id string) bool {
			if opts.Strategy != "" && id != opts.Strategy {
				return false
			}
			return keep(role, id)
		})
	}
	return acc.block(partition)
}
