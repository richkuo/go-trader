package main

import (
	"math"
	"strconv"
)

const (
	tradeReferenceSignalMark  = "signal_mark"
	tradeReferencePaperSignal = "paper_signal_model"
	tradeReferencePaperTier   = "paper_tier_model"
	tradeReferenceStopTrigger = "stop_trigger"
	tradeReferenceTPLimit     = "tp_limit"
)

var tradeReferenceModeled = map[string]bool{
	tradeReferencePaperSignal: true,
	tradeReferencePaperTier:   true,
}

var tradeReferenceMeasured = map[string]bool{
	tradeReferenceSignalMark:  true,
	tradeReferenceStopTrigger: true,
	tradeReferenceTPLimit:     true,
}

type tradeExecReference struct {
	Symbol string
	Price  float64
	Source string
}

func tradeReferencePriceUsable(v float64) bool {
	return v > 0 && !math.IsNaN(v) && !math.IsInf(v, 0)
}

func withTradeExecReference(s *StrategyState, ref *tradeExecReference, fn func()) {
	if s == nil || s.recoveringEntry || ref == nil || ref.Symbol == "" || !tradeReferencePriceUsable(ref.Price) ||
		(!tradeReferenceModeled[ref.Source] && !tradeReferenceMeasured[ref.Source]) {
		fn()
		return
	}
	prev := s.execReference
	s.execReference = ref
	defer func() { s.execReference = prev }()
	fn()
}

func applyTradeExecReference(s *StrategyState, t *Trade) {
	if s == nil || t == nil || s.execReference == nil || s.recoveringEntry {
		return
	}
	ref := s.execReference
	if t.ReferencePrice != nil || t.ReferenceSource != "" {
		return
	}
	if t.TradeType == TradeTypeFunding || t.TradeType == quoteFeeAdjustmentType || t.Symbol != ref.Symbol {
		return
	}
	if !tradeReferencePriceUsable(t.Price) || !tradeReferencePriceUsable(t.Quantity) {
		return
	}
	px := ref.Price
	t.ReferencePrice = &px
	t.ReferenceSource = ref.Source
	t.ReferenceOrderBinding = tradeReferenceBinding(*t)
}

func tradeReferenceBinding(t Trade) string {
	return "oid=" + t.ExchangeOrderID + ";qty=" + strconv.FormatFloat(t.Quantity, 'g', -1, 64) + ";px=" + strconv.FormatFloat(t.Price, 'g', -1, 64)
}

func signalTradeReference(symbol string, decisionMark float64, live, confirmedFill bool) *tradeExecReference {
	if live {
		if !confirmedFill {
			return nil
		}
		return &tradeExecReference{Symbol: symbol, Price: decisionMark, Source: tradeReferenceSignalMark}
	}
	if confirmedFill {
		return nil
	}
	return &tradeExecReference{Symbol: symbol, Price: decisionMark, Source: tradeReferencePaperSignal}
}
