package main

import (
	"context"
	"fmt"
	"math"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestHedgeTargetDecision(t *testing.T) {
	defaultMarks := [][2]float64{{testPrimaryPx, testHedgePx}}
	cases := []struct {
		name          string
		ratio         float64
		noHedgeConfig bool
		snap          hedgeSnapshot
		marks         [][2]float64
		wantKind      hedgeActionKind
		wantBlocked   bool
		wantHedgeSide string
		wantOrderSide string
		wantQty       *float64
		wantBasis     *float64
		wantReason    string
	}{
		{
			name:          "long primary opens an inverse leg sized off notional",
			snap:          hedgeSnapshot{PrimarySymbol: "ETH", PrimaryQty: 10, PrimarySide: "long", HedgeSymbol: "BTC"},
			wantKind:      hedgeActionOpen,
			wantHedgeSide: "short",
			wantOrderSide: "sell",
			wantQty:       f64p(0.4),
			wantBasis:     f64p(10),
		},
		{
			name:          "short primary hedges long via a buy",
			snap:          hedgeSnapshot{PrimarySymbol: "ETH", PrimaryQty: 5, PrimarySide: "short", HedgeSymbol: "BTC"},
			wantKind:      hedgeActionOpen,
			wantHedgeSide: "long",
			wantOrderSide: "buy",
		},
		{
			name:     "ratio scales the opened size",
			ratio:    0.5,
			snap:     hedgeSnapshot{PrimarySymbol: "ETH", PrimaryQty: 10, PrimarySide: "long", HedgeSymbol: "BTC"},
			wantKind: hedgeActionOpen,
			wantQty:  f64p(0.2),
		},
		{
			name:     "sub-minimum open is deferred, never submitted",
			snap:     hedgeSnapshot{PrimarySymbol: "ETH", PrimaryQty: 0.0045, PrimarySide: "long", HedgeSymbol: "BTC"},
			wantKind: hedgeActionNone,
		},
		{
			name:      "deferred open fires once the primary grows past the floor",
			snap:      hedgeSnapshot{PrimarySymbol: "ETH", PrimaryQty: 0.02, PrimarySide: "long", HedgeSymbol: "BTC"},
			wantKind:  hedgeActionOpen,
			wantBasis: f64p(0.02),
		},
		{
			name: "mark drift alone never re-trades the hedge",
			snap: hedgeSnapshot{
				PrimarySymbol: "ETH", PrimaryQty: 10, PrimarySide: "long",
				HedgeSymbol: "BTC", HedgeHeld: true, HedgeQty: 0.4, HedgeSide: "short", HedgeBasis: 10,
			},
			marks:    [][2]float64{{2000, 50000}, {2600, 41000}, {1500, 63000}},
			wantKind: hedgeActionNone,
		},
		{
			name: "primary growth adds to the leg",
			snap: hedgeSnapshot{
				PrimarySymbol: "ETH", PrimaryQty: 15, PrimarySide: "long",
				HedgeSymbol: "BTC", HedgeHeld: true, HedgeQty: 0.4, HedgeSide: "short", HedgeBasis: 10,
			},
			wantKind:  hedgeActionAdd,
			wantQty:   f64p(0.2),
			wantBasis: f64p(15),
		},
		{
			name: "partial primary close reduces proportionally and stays immune to marks",
			snap: hedgeSnapshot{
				PrimarySymbol: "ETH", PrimaryQty: 5, PrimarySide: "long",
				HedgeSymbol: "BTC", HedgeHeld: true, HedgeQty: 0.4, HedgeSide: "short", HedgeBasis: 10,
			},
			marks:     [][2]float64{{testPrimaryPx, testHedgePx}, {testPrimaryPx * 1.4, testHedgePx * 0.6}},
			wantKind:  hedgeActionReduce,
			wantQty:   f64p(0.2),
			wantBasis: f64p(5),
		},
		{
			name: "flat primary flattens the hedge in full, with or without marks",
			snap: hedgeSnapshot{
				PrimarySymbol: "ETH", PrimaryQty: 0,
				HedgeSymbol: "BTC", HedgeHeld: true, HedgeQty: 0.4, HedgeSide: "short", HedgeBasis: 10,
			},
			marks:     [][2]float64{{testPrimaryPx, testHedgePx}, {0, 0}},
			wantKind:  hedgeActionCloseFull,
			wantQty:   f64p(0.4),
			wantBasis: f64p(0),
		},
		{
			name:        "unusable marks fail closed instead of sizing off a stale price",
			snap:        hedgeSnapshot{PrimarySymbol: "ETH", PrimaryQty: 10, PrimarySide: "long", HedgeSymbol: "BTC"},
			marks:       [][2]float64{{0, testHedgePx}, {testPrimaryPx, 0}, {-1, -1}},
			wantKind:    hedgeActionNone,
			wantBlocked: true,
		},
		{
			name:        "unknown primary side blocks",
			snap:        hedgeSnapshot{PrimarySymbol: "ETH", PrimaryQty: 10, PrimarySide: "sideways", HedgeSymbol: "BTC"},
			wantBlocked: true,
		},
		{
			name: "wrong-side leg is flattened",
			snap: hedgeSnapshot{
				PrimarySymbol: "ETH", PrimaryQty: 10, PrimarySide: "long",
				HedgeSymbol: "BTC", HedgeHeld: true, HedgeQty: 0.4, HedgeSide: "long", HedgeBasis: 10,
			},
			wantKind:   hedgeActionCloseFull,
			wantReason: "doubles exposure",
		},
		{
			name: "corrupt leg is cleared with the absolute qty",
			snap: hedgeSnapshot{
				PrimarySymbol: "ETH", PrimaryQty: 10, PrimarySide: "long",
				HedgeSymbol: "BTC", HedgeHeld: true, HedgeQty: -0.4, HedgeSide: "short", HedgeBasis: 10,
			},
			wantKind: hedgeActionCloseFull,
			wantQty:  f64p(0.4),
		},
		{
			name: "dust add is deferred without advancing the basis",
			snap: hedgeSnapshot{
				PrimarySymbol: "ETH", PrimaryQty: 10.001, PrimarySide: "long",
				HedgeSymbol: "BTC", HedgeHeld: true, HedgeQty: 0.4, HedgeSide: "short", HedgeBasis: 10,
			},
			wantKind:  hedgeActionNone,
			wantBasis: f64p(0),
		},
		{
			name: "near-total reduce collapses into a full close",
			snap: hedgeSnapshot{
				PrimarySymbol: "ETH", PrimaryQty: 0.001, PrimarySide: "long",
				HedgeSymbol: "BTC", HedgeHeld: true, HedgeQty: 0.4, HedgeSide: "short", HedgeBasis: 10,
			},
			wantKind: hedgeActionCloseFull,
		},
		{
			name: "missing basis re-anchors without trading",
			snap: hedgeSnapshot{
				PrimarySymbol: "ETH", PrimaryQty: 10, PrimarySide: "long",
				HedgeSymbol: "BTC", HedgeHeld: true, HedgeQty: 0.4, HedgeSide: "short", HedgeBasis: 0,
			},
			wantKind:  hedgeActionNone,
			wantBasis: f64p(10),
		},
		{
			name:          "no hedge config produces no action",
			noHedgeConfig: true,
			snap:          hedgeSnapshot{PrimarySymbol: "ETH", PrimaryQty: 10, PrimarySide: "long"},
			wantKind:      hedgeActionNone,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sc := hedgeTestConfig()
			if tc.noHedgeConfig {
				sc = hedgePerpsStrategy("eth-long", "ETH")
			} else if tc.ratio != 0 {
				sc.Hedge.Ratio = tc.ratio
			}
			marks := tc.marks
			if len(marks) == 0 {
				marks = defaultMarks
			}
			for _, mk := range marks {
				act := hedgeTargetDecision(sc, tc.snap, mk[0], mk[1])
				if act.Kind != tc.wantKind {
					t.Fatalf("marks %v: kind = %v, want %v (%s)", mk, act.Kind, tc.wantKind, act.Reason)
				}
				if act.Blocked != tc.wantBlocked {
					t.Fatalf("marks %v: blocked = %v, want %v (%s)", mk, act.Blocked, tc.wantBlocked, act.Reason)
				}
				if tc.wantHedgeSide != "" && act.HedgeSide != tc.wantHedgeSide {
					t.Fatalf("marks %v: hedge side = %q, want %q", mk, act.HedgeSide, tc.wantHedgeSide)
				}
				if tc.wantOrderSide != "" && act.Side != tc.wantOrderSide {
					t.Fatalf("marks %v: order side = %q, want %q", mk, act.Side, tc.wantOrderSide)
				}
				if tc.wantQty != nil && math.Abs(act.Qty-*tc.wantQty) > 1e-12 {
					t.Fatalf("marks %v: qty = %v, want %v", mk, act.Qty, *tc.wantQty)
				}
				if tc.wantBasis != nil && act.NewBasis != *tc.wantBasis {
					t.Fatalf("marks %v: basis = %v, want %v", mk, act.NewBasis, *tc.wantBasis)
				}
				if tc.wantReason != "" && !strings.Contains(act.Reason, tc.wantReason) {
					t.Fatalf("marks %v: reason = %q, want it to explain %q", mk, act.Reason, tc.wantReason)
				}
			}
		})
	}
}

func f64p(v float64) *float64 { return &v }
func TestHedgeOrderSkipReasonBlocksStaleDecisions(t *testing.T) {
	sc := hedgeTestConfig()
	open := hedgeAction{Kind: hedgeActionOpen, Qty: 0.4, Side: "sell", HedgeSide: "short", NewBasis: 10}

	cases := []struct {
		name   string
		action hedgeAction
		snap   hedgeSnapshot
		needle string
	}{
		{
			"primary closed between snapshot and spawn",
			open,
			hedgeSnapshot{HedgeSymbol: "BTC", PrimaryQty: 0, PrimarySide: "long"},
			"primary position is flat",
		},
		{
			"hedge already opened by a racing path",
			open,
			hedgeSnapshot{HedgeSymbol: "BTC", PrimaryQty: 10, PrimarySide: "long", HedgeHeld: true, HedgeQty: 0.4},
			"already exists",
		},
		{
			"primary flipped side",
			open,
			hedgeSnapshot{HedgeSymbol: "BTC", PrimaryQty: 10, PrimarySide: "short"},
			"primary side changed",
		},
		{
			"stale add after the primary shrank back",
			hedgeAction{Kind: hedgeActionAdd, Qty: 0.2, Side: "sell", HedgeSide: "short", NewBasis: 15},
			hedgeSnapshot{HedgeSymbol: "BTC", PrimaryQty: 10, PrimarySide: "long", HedgeHeld: true, HedgeQty: 0.4, HedgeBasis: 10},
			"add is stale",
		},
		{
			"add with the hedge leg gone",
			hedgeAction{Kind: hedgeActionAdd, Qty: 0.2, Side: "sell", HedgeSide: "short", NewBasis: 15},
			hedgeSnapshot{HedgeSymbol: "BTC", PrimaryQty: 15, PrimarySide: "long"},
			"hedge leg vanished",
		},
		{
			"reduce with the hedge already flat",
			hedgeAction{Kind: hedgeActionReduce, Qty: 0.2},
			hedgeSnapshot{HedgeSymbol: "BTC", PrimaryQty: 5, PrimarySide: "long"},
			"already flat",
		},
		{
			"non-positive quantity",
			hedgeAction{Kind: hedgeActionOpen, Qty: 0, Side: "sell", HedgeSide: "short"},
			hedgeSnapshot{HedgeSymbol: "BTC", PrimaryQty: 10, PrimarySide: "long"},
			"not positive",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := hedgeOrderSkipReason(sc, tc.action, tc.snap)
			if !strings.Contains(got, tc.needle) {
				t.Fatalf("skip reason = %q, want it to contain %q", got, tc.needle)
			}
		})
	}
}

func TestApplyHedgeFill(t *testing.T) {
	t.Run("OpensPositionWithOwnershipMetadata", func(t *testing.T) {
		prev := tradeRecorder
		tradeRecorder = nil
		t.Cleanup(func() { tradeRecorder = prev })

		sc := hedgeTestConfig()
		s := hedgeTestState("eth-long")
		s.Positions["ETH"] = primaryPos(10, "long")
		act := hedgeAction{Kind: hedgeActionOpen, Qty: 0.4, Side: "sell", HedgeSide: "short", NewBasis: 10}

		applyHedgeFill(sc, s, "ETH", act, act.Qty, testHedgePx, 12, true, "999", silentStrategyLogger("eth-long"))

		pos := s.Positions["BTC"]
		if pos == nil {
			t.Fatal("hedge position was not created")
		}
		if pos.HedgeFor != "ETH" {
			t.Fatalf("HedgeFor = %q, want ETH", pos.HedgeFor)
		}
		if pos.HedgePrimaryQtyBasis != 10 {
			t.Fatalf("basis = %v, want 10", pos.HedgePrimaryQtyBasis)
		}
		if pos.Side != "short" || pos.Quantity != 0.4 {
			t.Fatalf("leg = %s %v, want short 0.4", pos.Side, pos.Quantity)
		}
		if pos.Multiplier != 1 {
			t.Fatalf("Multiplier = %v, want the canonical perps value 1", pos.Multiplier)
		}
		if pos.OwnerStrategyID != "eth-long" {
			t.Fatalf("OwnerStrategyID = %q, want eth-long", pos.OwnerStrategyID)
		}
		if pos.Leverage != 3 {
			t.Fatalf("Leverage = %v, want the hedge block's own 3", pos.Leverage)
		}

		if len(s.TradeHistory) != 1 {
			t.Fatalf("trade rows = %d, want 1", len(s.TradeHistory))
		}
		tr := s.TradeHistory[0]
		if tr.TradeType != hedgeTradeType {
			t.Fatalf("trade_type = %q, want %q — lifetime stats key on it", tr.TradeType, hedgeTradeType)
		}
		if !strings.HasPrefix(tr.Details, "hedge(ETH)") {
			t.Fatalf("details = %q, want a hedge(<primary>) prefix", tr.Details)
		}
		if tr.ExchangeFee != 12 {
			t.Fatalf("ExchangeFee = %v, want the real fill fee 12", tr.ExchangeFee)
		}
		if math.Abs(s.Cash-(10000-12)) > 1e-9 {
			t.Fatalf("cash = %v, want 9988 (open fee deducted)", s.Cash)
		}
	})
	t.Run("AdvancesBasisProportionallyOnPartialAdd", func(t *testing.T) {
		prev := tradeRecorder
		tradeRecorder = nil
		t.Cleanup(func() { tradeRecorder = prev })

		sc := hedgeTestConfig()
		s := hedgeTestState("eth-long")
		s.Positions["ETH"] = primaryPos(15, "long")
		s.Positions["BTC"] = hedgePos(0.4, "short", 10)

		act := hedgeAction{Kind: hedgeActionAdd, Qty: 0.2, Side: "sell", HedgeSide: "short", NewBasis: 15}
		act.Qty = 0.2
		applyHedgeFillPartial(t, sc, s, act, 0.1)

		pos := s.Positions["BTC"]
		if math.Abs(pos.HedgePrimaryQtyBasis-12.5) > 1e-9 {
			t.Fatalf("basis = %v, want 12.5 (half of the 10→15 delta)", pos.HedgePrimaryQtyBasis)
		}
		if math.Abs(pos.Quantity-0.5) > 1e-9 {
			t.Fatalf("hedge qty = %v, want 0.5", pos.Quantity)
		}
	})
	t.Run("BlendsAddIntoExistingLeg", func(t *testing.T) {
		prev := tradeRecorder
		tradeRecorder = nil
		t.Cleanup(func() { tradeRecorder = prev })

		sc := hedgeTestConfig()
		s := hedgeTestState("eth-long")
		s.Positions["ETH"] = primaryPos(15, "long")
		s.Positions["BTC"] = hedgePos(0.4, "short", 10)

		act := hedgeAction{Kind: hedgeActionAdd, Qty: 0.2, Side: "sell", HedgeSide: "short", NewBasis: 15}
		applyHedgeFill(sc, s, "ETH", act, act.Qty, 60000, 5, true, "1001", silentStrategyLogger("eth-long"))

		pos := s.Positions["BTC"]
		if math.Abs(pos.Quantity-0.6) > 1e-9 {
			t.Fatalf("qty = %v, want 0.6", pos.Quantity)
		}
		wantAvg := (testHedgePx*0.4 + 60000*0.2) / 0.6
		if math.Abs(pos.AvgCost-wantAvg) > 1e-6 {
			t.Fatalf("avg cost = %v, want %v", pos.AvgCost, wantAvg)
		}
		if pos.HedgePrimaryQtyBasis != 15 {
			t.Fatalf("basis = %v, want 15", pos.HedgePrimaryQtyBasis)
		}
	})
	t.Run("BooksActualFillNotRequestedSize", func(t *testing.T) {
		prev := tradeRecorder
		tradeRecorder = nil
		t.Cleanup(func() { tradeRecorder = prev })

		t.Run("partial open anchors the basis to the covered share", func(t *testing.T) {
			sc := hedgeTestConfig()
			s := hedgeTestState("eth-long")
			s.Positions["ETH"] = primaryPos(10, "long")
			act := hedgeAction{Kind: hedgeActionOpen, Qty: 0.4, Side: "sell", HedgeSide: "short", NewBasis: 10}

			applyHedgeFill(sc, s, "ETH", act, 0.1, testHedgePx, 3, true, "1", silentStrategyLogger("eth-long"))

			pos := s.Positions["BTC"]
			if math.Abs(pos.Quantity-0.1) > 1e-9 {
				t.Fatalf("qty = %v, want the filled 0.1, not the requested 0.4", pos.Quantity)
			}
			if math.Abs(pos.HedgePrimaryQtyBasis-2.5) > 1e-9 {
				t.Fatalf("basis = %v, want 2.5 — a quarter fill hedges a quarter of the primary", pos.HedgePrimaryQtyBasis)
			}
			if s.TradeHistory[0].Quantity != 0.1 {
				t.Fatalf("trade qty = %v, want 0.1", s.TradeHistory[0].Quantity)
			}
			snap := hedgeSnapshot{
				PrimarySymbol: "ETH", PrimaryQty: 10, PrimarySide: "long",
				HedgeSymbol: "BTC", HedgeHeld: true, HedgeQty: 0.1, HedgeSide: "short", HedgeBasis: 2.5,
			}
			if act := hedgeTargetDecision(sc, snap, testPrimaryPx, testHedgePx); act.Kind != hedgeActionAdd {
				t.Fatalf("follow-up = %v, want add to cover the shortfall (%s)", act.Kind, act.Reason)
			}
		})

		t.Run("partial full-close books a partial, not a full close", func(t *testing.T) {
			sc := hedgeTestConfig()
			s := hedgeTestState("eth-long")
			s.Positions["BTC"] = hedgePos(0.4, "short", 10)
			act := hedgeAction{Kind: hedgeActionCloseFull, Qty: 0.4, NewBasis: 0}

			applyHedgeFill(sc, s, "ETH", act, 0.15, 51000, 3, true, "2", silentStrategyLogger("eth-long"))

			pos := s.Positions["BTC"]
			if pos == nil {
				t.Fatal("a short-filled close must NOT mark the leg flat — real exposure remains on-chain")
			}
			if math.Abs(pos.Quantity-0.25) > 1e-9 {
				t.Fatalf("remaining = %v, want 0.25", pos.Quantity)
			}
		})

		t.Run("over-report is clamped to the requested size", func(t *testing.T) {
			sc := hedgeTestConfig()
			s := hedgeTestState("eth-long")
			s.Positions["ETH"] = primaryPos(10, "long")
			act := hedgeAction{Kind: hedgeActionOpen, Qty: 0.4, Side: "sell", HedgeSide: "short", NewBasis: 10}

			applyHedgeFill(sc, s, "ETH", act, 5, testHedgePx, 3, true, "3", silentStrategyLogger("eth-long"))

			if got := s.Positions["BTC"].Quantity; math.Abs(got-0.4) > 1e-9 {
				t.Fatalf("qty = %v, want the requested 0.4 (an over-report must be clamped)", got)
			}
		})

		t.Run("zero fill books nothing", func(t *testing.T) {
			sc := hedgeTestConfig()
			s := hedgeTestState("eth-long")
			s.Positions["ETH"] = primaryPos(10, "long")
			act := hedgeAction{Kind: hedgeActionOpen, Qty: 0.4, Side: "sell", HedgeSide: "short", NewBasis: 10}

			applyHedgeFill(sc, s, "ETH", act, 0, testHedgePx, 3, true, "4", silentStrategyLogger("eth-long"))

			if _, ok := s.Positions["BTC"]; ok {
				t.Fatal("a zero fill must not create a position")
			}
			if len(s.TradeHistory) != 0 {
				t.Fatalf("a zero fill must not record a trade, got %d rows", len(s.TradeHistory))
			}
		})
	})
	t.Run("PartialHedgeReduceLeavesDeltaForTheNextCycle", func(t *testing.T) {
		prev := tradeRecorder
		tradeRecorder = nil
		t.Cleanup(func() { tradeRecorder = prev })

		sc := hedgeTestConfig()
		log := silentStrategyLogger("eth-long")

		newState := func() *StrategyState {
			s := hedgeTestState("eth-long")
			s.Positions["ETH"] = primaryPos(5, "long")
			s.Positions["BTC"] = hedgePos(0.4, "short", 10)
			return s
		}

		t.Run("half-filled reduce still shows a delta next cycle", func(t *testing.T) {
			s := newState()
			act := hedgeAction{Kind: hedgeActionReduce, Qty: 0.2, NewBasis: 5}
			applyHedgeFill(sc, s, "ETH", act, 0.1, 51000, 2, true, "r1", log)

			pos := s.Positions["BTC"]
			if math.Abs(pos.Quantity-0.3) > 1e-9 {
				t.Fatalf("hedge qty = %v, want 0.3 (only half the reduce filled)", pos.Quantity)
			}
			if math.Abs(pos.HedgePrimaryQtyBasis-7.5) > 1e-9 {
				t.Fatalf("basis = %v, want 7.5 — a half-filled reduce must advance the watermark half way", pos.HedgePrimaryQtyBasis)
			}

			snap := hedgeSnapshotFromState(sc, s)
			next := hedgeTargetDecision(sc, snap, testPrimaryPx, testHedgePx)
			if next.Kind != hedgeActionReduce {
				t.Fatalf("follow-up = %v, want reduce — the surplus must not be abandoned (%s)", next.Kind, next.Reason)
			}
			if math.Abs(next.Qty-0.1) > 1e-9 {
				t.Fatalf("follow-up reduce qty = %v, want 0.1 (0.3 held − 0.2 target)", next.Qty)
			}
		})

		t.Run("two consecutive partials converge without compounding", func(t *testing.T) {
			s := newState()
			applyHedgeFill(sc, s, "ETH", hedgeAction{Kind: hedgeActionReduce, Qty: 0.2, NewBasis: 5}, 0.1, 51000, 2, true, "r1", log)

			snap := hedgeSnapshotFromState(sc, s)
			act2 := hedgeTargetDecision(sc, snap, testPrimaryPx, testHedgePx)
			applyHedgeFill(sc, s, "ETH", act2, act2.Qty/2, 51000, 1, true, "r2", log)

			pos := s.Positions["BTC"]
			if math.Abs(pos.Quantity-0.25) > 1e-9 {
				t.Fatalf("hedge qty = %v, want 0.25", pos.Quantity)
			}
			act3 := hedgeTargetDecision(sc, hedgeSnapshotFromState(sc, s), testPrimaryPx, testHedgePx)
			if act3.Kind != hedgeActionReduce {
				t.Fatalf("third-cycle action = %v, want reduce (%s)", act3.Kind, act3.Reason)
			}
			if math.Abs(act3.Qty-0.05) > 1e-9 {
				t.Fatalf("third-cycle reduce qty = %v, want 0.05", act3.Qty)
			}
		})

		t.Run("fully-filled reduce still lands exactly on the target basis", func(t *testing.T) {
			s := newState()
			act := hedgeAction{Kind: hedgeActionReduce, Qty: 0.2, NewBasis: 5}
			applyHedgeFill(sc, s, "ETH", act, 0.2, 51000, 2, true, "r1", log)

			pos := s.Positions["BTC"]
			if pos.HedgePrimaryQtyBasis != 5 {
				t.Fatalf("basis = %v, want exactly 5 on a full fill", pos.HedgePrimaryQtyBasis)
			}
			if next := hedgeTargetDecision(sc, hedgeSnapshotFromState(sc, s), testPrimaryPx, testHedgePx); next.Kind != hedgeActionNone {
				t.Fatalf("follow-up = %v, want none — a full fill is in sync (%s)", next.Kind, next.Reason)
			}
		})

		t.Run("short-filled residual full-close keeps a delta", func(t *testing.T) {
			s := hedgeTestState("eth-long")
			s.Positions["ETH"] = primaryPos(0.001, "long")
			s.Positions["BTC"] = hedgePos(0.4, "short", 10)

			act := hedgeTargetDecision(sc, hedgeSnapshotFromState(sc, s), testPrimaryPx, testHedgePx)
			if act.Kind != hedgeActionCloseFull {
				t.Fatalf("setup: expected the residual-below-minimum full close, got %v (%s)", act.Kind, act.Reason)
			}
			applyHedgeFill(sc, s, "ETH", act, 0.2, 51000, 2, true, "c1", log)

			pos := s.Positions["BTC"]
			if pos == nil {
				t.Fatal("a short-filled close must leave the remaining leg")
			}
			if math.Abs(pos.Quantity-0.2) > 1e-9 {
				t.Fatalf("hedge qty = %v, want 0.2", pos.Quantity)
			}
			next := hedgeTargetDecision(sc, hedgeSnapshotFromState(sc, s), testPrimaryPx, testHedgePx)
			if next.Kind == hedgeActionNone {
				t.Fatalf("follow-up = none — the surplus was abandoned (basis=%v, %s)", pos.HedgePrimaryQtyBasis, next.Reason)
			}
		})

		t.Run("primary-flat close self-heals regardless of fill", func(t *testing.T) {
			s := hedgeTestState("eth-long")
			s.Positions["BTC"] = hedgePos(0.4, "short", 10)
			act := hedgeAction{Kind: hedgeActionCloseFull, Qty: 0.4, NewBasis: 0}
			applyHedgeFill(sc, s, "ETH", act, 0.15, 51000, 2, true, "c2", log)

			next := hedgeTargetDecision(sc, hedgeSnapshotFromState(sc, s), testPrimaryPx, testHedgePx)
			if next.Kind != hedgeActionCloseFull {
				t.Fatalf("follow-up = %v, want closeFull — a flat primary must keep flattening (%s)", next.Kind, next.Reason)
			}
		})
	})
}

func applyHedgeFillPartial(t *testing.T, sc StrategyConfig, s *StrategyState, act hedgeAction, filled float64) {
	t.Helper()
	requested := act.Qty
	pos := s.Positions[hedgeCoin(sc)]
	prevBasis := pos.HedgePrimaryQtyBasis
	_ = prevBasis
	applyHedgeFill(sc, s, "ETH", act, filled, testHedgePx, 3, true, "1000", silentStrategyLogger(s.ID))
	_ = requested
}

func TestHedgeLegPnLStaysOutOfTheLossStreak(t *testing.T) {
	t.Run("RecordHedgeTradeResultKeepsDailyPnLButNotTheLossStreak", func(t *testing.T) {
		r := &RiskState{}
		RecordTradeResult(r, -100)
		RecordTradeResult(r, -100)
		if r.ConsecutiveLosses != 2 {
			t.Fatalf("setup: streak = %d, want 2", r.ConsecutiveLosses)
		}

		RecordHedgeTradeResult(r, 150)
		if r.ConsecutiveLosses != 2 {
			t.Fatalf("streak = %d — a hedge win must not reset a genuine losing streak", r.ConsecutiveLosses)
		}
		RecordHedgeTradeResult(r, -50)
		if r.ConsecutiveLosses != 2 {
			t.Fatalf("streak = %d — a hedge loss must not extend the streak", r.ConsecutiveLosses)
		}
		if math.Abs(r.DailyPnL-(-100-100+150-50)) > 1e-9 {
			t.Fatalf("daily PnL = %v, want -100 (hedge PnL is real cash and must count)", r.DailyPnL)
		}
	})
	t.Run("BookPerpsCloseRoutesHedgeLegAwayFromLossStreak", func(t *testing.T) {
		prev := tradeRecorder
		tradeRecorder = nil
		t.Cleanup(func() { tradeRecorder = prev })

		s := hedgeTestState("eth-long")
		s.Positions["BTC"] = hedgePos(0.4, "short", 10)
		if !bookPerpsCloseWithFillFee(s, "BTC", 55000, 5, true, "77", hedgeCloseCloseReason, "hedge(ETH) close", "hedge", silentStrategyLogger("eth-long")) {
			t.Fatal("close was not booked")
		}
		if s.RiskState.ConsecutiveLosses != 0 {
			t.Fatalf("streak = %d — a hedge close must never reach the loss streak", s.RiskState.ConsecutiveLosses)
		}
		if s.RiskState.DailyPnL >= 0 {
			t.Fatalf("daily PnL = %v, want the hedge loss counted", s.RiskState.DailyPnL)
		}
	})
}

type fakeHedgeExec struct {
	openCalls      []string
	reduceCalls    []string
	unwindCalls    []string
	openErr        error
	openResult     *HyperliquidExecuteResult
	reduceResult   *HyperliquidCloseResult
	unwindResult   *HyperliquidCloseResult
	unwindErr      error
	lastSetMargin  bool
	lastUnwindQty  float64
	lastUnwindOIDs []int64
	lastUnwindReq  hlSizedCloseRequest
	refetch        func() (hlOnChainCoinView, error)
}

func (f *fakeHedgeExec) executor() hedgeExecutor {
	return hedgeExecutor{
		Open: func(sc StrategyConfig, coin, side string, qty float64, setMargin bool) (*HyperliquidExecuteResult, error) {
			f.openCalls = append(f.openCalls, fmt.Sprintf("%s %s %.8f", side, coin, qty))
			f.lastSetMargin = setMargin
			return f.openResult, f.openErr
		},
		Reduce: func(sc StrategyConfig, req hlSizedCloseRequest) (*HyperliquidCloseResult, error) {
			f.reduceCalls = append(f.reduceCalls, fmt.Sprintf("%s %.8f", req.Symbol, req.Size))
			return f.reduceResult, nil
		},
		UnwindPrimary: func(sc StrategyConfig, req hlSizedCloseRequest) (*HyperliquidCloseResult, error) {
			f.unwindCalls = append(f.unwindCalls, fmt.Sprintf("%s %.8f", req.Symbol, req.Size))
			f.lastUnwindQty = req.Size
			f.lastUnwindOIDs = req.CancelOIDs
			f.lastUnwindReq = req
			return f.unwindResult, f.unwindErr
		},
		Refetch: f.refetch,
	}
}

func closeFill(px, sz, fee float64) *HyperliquidCloseResult {
	return &HyperliquidCloseResult{OrderOutcome: "filled", Close: &HyperliquidClose{Fill: &HyperliquidCloseFill{AvgPx: px, TotalSz: sz, Fee: fee, OID: 43}}}
}

func TestRunHedgeSync(t *testing.T) {
	t.Run("UnwindsPrimaryWhenFreshOpenHedgeFails", func(t *testing.T) {
		prev := tradeRecorder
		tradeRecorder = nil
		t.Cleanup(func() { tradeRecorder = prev })

		sc := hedgeTestConfig()
		s := hedgeTestState("eth-long")
		pos := primaryPos(10, "long")
		pos.StopLossOID = 555
		s.Positions["ETH"] = pos
		var mu sync.RWMutex
		f := &fakeHedgeExec{
			openResult:   &HyperliquidExecuteResult{Error: "insufficient margin"},
			unwindResult: closeFill(testPrimaryPx, 10, 8),
		}

		runHedgeSync(sc, s, &mu, f.executor(), hedgeSyncInputs{
			PrimaryPx: testPrimaryPx, HedgePx: testHedgePx, FreshExposureQty: 10,
			PrimaryCancelOIDs: []int64{555}, PrimaryPeers: hedgePrimaryPeers{Known: true, Side: "long"}, Live: true,
		}, nil, silentStrategyLogger("eth-long"))

		if len(f.unwindCalls) != 1 {
			t.Fatalf("unwind calls = %v, want exactly one", f.unwindCalls)
		}
		if f.lastUnwindQty != 10 {
			t.Fatalf("unwind qty = %v, want the full 10 (the whole fresh open)", f.lastUnwindQty)
		}
		if len(f.lastUnwindOIDs) != 1 || f.lastUnwindOIDs[0] != 555 {
			t.Fatalf("a FULL unwind must cancel the resting SL, got %v", f.lastUnwindOIDs)
		}
		if _, ok := s.Positions["ETH"]; ok {
			t.Fatal("the primary must not survive a failed fresh-open hedge")
		}
		if _, ok := s.Positions["BTC"]; ok {
			t.Fatal("no hedge leg should exist after a failed open")
		}
	})
	t.Run("UnwindsOnlyTheIncrementWhenAddHedgeFails", func(t *testing.T) {
		prev := tradeRecorder
		tradeRecorder = nil
		t.Cleanup(func() { tradeRecorder = prev })

		sc := hedgeTestConfig()
		s := hedgeTestState("eth-long")
		pos := primaryPos(15, "long")
		pos.StopLossOID = 777
		s.Positions["ETH"] = pos
		s.Positions["BTC"] = hedgePos(0.4, "short", 10)
		var mu sync.RWMutex
		f := &fakeHedgeExec{
			openResult:   &HyperliquidExecuteResult{Error: "order rejected"},
			unwindResult: closeFill(testPrimaryPx, 5, 4),
		}

		runHedgeSync(sc, s, &mu, f.executor(), hedgeSyncInputs{
			PrimaryPx: testPrimaryPx, HedgePx: testHedgePx, FreshExposureQty: 5,
			PrimaryCancelOIDs: []int64{777}, PrimaryPeers: hedgePrimaryPeers{Known: true, Side: "long"}, Live: true,
		}, nil, silentStrategyLogger("eth-long"))

		if f.lastUnwindQty != 5 {
			t.Fatalf("unwind qty = %v, want only the 5-unit increment", f.lastUnwindQty)
		}
		if len(f.lastUnwindOIDs) != 0 {
			t.Fatalf("a PARTIAL unwind must NOT cancel protection (the position survives), got %v", f.lastUnwindOIDs)
		}
		remaining := s.Positions["ETH"]
		if remaining == nil || math.Abs(remaining.Quantity-10) > 1e-9 {
			t.Fatalf("primary = %v, want the pre-add 10 to survive", remaining)
		}
		if s.Positions["BTC"] == nil {
			t.Fatal("the pre-add hedge leg must survive")
		}
	})
	t.Run("DoesNotUnwindAgedPositionOnHedgeFailure", func(t *testing.T) {
		prev := tradeRecorder
		tradeRecorder = nil
		t.Cleanup(func() { tradeRecorder = prev })

		sc := hedgeTestConfig()
		s := hedgeTestState("eth-long")
		s.Positions["ETH"] = primaryPos(10, "long")
		var mu sync.RWMutex
		f := &fakeHedgeExec{openResult: &HyperliquidExecuteResult{Error: "rate limited"}}

		runHedgeSync(sc, s, &mu, f.executor(), hedgeSyncInputs{
			PrimaryPx: testPrimaryPx, HedgePx: testHedgePx, FreshExposureQty: 0, Live: true,
		}, nil, silentStrategyLogger("eth-long"))

		if len(f.unwindCalls) != 0 {
			t.Fatalf("an aged position must not be unwound, got %v", f.unwindCalls)
		}
		if s.Positions["ETH"] == nil {
			t.Fatal("primary must survive")
		}
	})
	t.Run("NoOpWhenPrimaryOpenFailed", func(t *testing.T) {
		sc := hedgeTestConfig()
		s := hedgeTestState("eth-long")
		var mu sync.RWMutex
		f := &fakeHedgeExec{}

		kind := runHedgeSync(sc, s, &mu, f.executor(), hedgeSyncInputs{
			PrimaryPx: testPrimaryPx, HedgePx: testHedgePx, Live: true,
		}, nil, silentStrategyLogger("eth-long"))

		if kind != hedgeActionNone {
			t.Fatalf("kind = %v, want none", kind)
		}
		if len(f.openCalls) != 0 || len(f.reduceCalls) != 0 {
			t.Fatalf("no orders expected, got open=%v reduce=%v", f.openCalls, f.reduceCalls)
		}
	})
	t.Run("PaperBooksWithoutOrders", func(t *testing.T) {
		prev := tradeRecorder
		tradeRecorder = nil
		t.Cleanup(func() { tradeRecorder = prev })

		sc := hedgeTestConfig()
		s := hedgeTestState("eth-long")
		s.Positions["ETH"] = primaryPos(10, "long")
		var mu sync.RWMutex
		f := &fakeHedgeExec{}

		if kind := runHedgeSync(sc, s, &mu, f.executor(), hedgeSyncInputs{
			PrimaryPx: testPrimaryPx, HedgePx: testHedgePx, Live: false,
		}, nil, silentStrategyLogger("eth-long")); kind != hedgeActionOpen {
			t.Fatalf("kind = %v, want open", kind)
		}
		if len(f.openCalls) != 0 {
			t.Fatalf("paper must place no orders, got %v", f.openCalls)
		}
		pos := s.Positions["BTC"]
		if pos == nil || pos.Side != "short" {
			t.Fatal("paper hedge leg was not booked")
		}
		if s.TradeHistory[0].FeeSource != FeeSourceModeled {
			t.Fatalf("paper fee source = %q, want modeled", s.TradeHistory[0].FeeSource)
		}
	})
}

func TestReconcileHyperliquidHedgeLeg(t *testing.T) {
	t.Run("DoesNotAdoptForeignPosition", func(t *testing.T) {
		sc := hedgeTestConfig()
		s := hedgeTestState("eth-long")
		s.Positions["ETH"] = primaryPos(10, "long")

		var alerts []string
		reconcileHyperliquidHedgeLeg(sc, s, []HLPosition{{Coin: "BTC", Size: 2.5, EntryPrice: testHedgePx}},
			noFillFeeResolver, silentStrategyLogger("eth-long"), nil, &alerts)

		if _, ok := s.Positions["BTC"]; ok {
			t.Fatal("a foreign on-chain position must never be adopted as our hedge leg")
		}
		if len(alerts) != 1 || !strings.Contains(alerts[0], "Foreign position on hedge coin") {
			t.Fatalf("alerts = %v, want a foreign-position notice", alerts)
		}
	})
	t.Run("PreservesBasisOnRestart", func(t *testing.T) {
		sc := hedgeTestConfig()
		s := hedgeTestState("eth-long")
		s.Positions["ETH"] = primaryPos(10, "long")
		s.Positions["BTC"] = hedgePos(0.4, "short", 10)

		var alerts []string
		reconcileHyperliquidHedgeLeg(sc, s, []HLPosition{{Coin: "BTC", Size: -0.4, EntryPrice: testHedgePx}},
			noFillFeeResolver, silentStrategyLogger("eth-long"), nil, &alerts)

		pos := s.Positions["BTC"]
		if pos == nil {
			t.Fatal("hedge leg must survive a matching reconcile")
		}
		if pos.HedgePrimaryQtyBasis != 10 {
			t.Fatalf("basis = %v, want the persisted 10 — ownership must come from state, not inference", pos.HedgePrimaryQtyBasis)
		}
		if len(alerts) != 0 {
			t.Fatalf("a matching reconcile must be silent, got %v", alerts)
		}
	})
	t.Run("ExternallyReducedHedgeIsRegrown", func(t *testing.T) {
		prev := tradeRecorder
		tradeRecorder = nil
		t.Cleanup(func() { tradeRecorder = prev })

		sc := hedgeTestConfig()
		s := hedgeTestState("eth-long")
		s.Positions["ETH"] = primaryPos(10, "long")
		s.Positions["BTC"] = hedgePos(0.4, "short", 10)

		var alerts []string
		reconcileHyperliquidHedgeLeg(sc, s, []HLPosition{{Coin: "BTC", Size: -0.2, EntryPrice: testHedgePx}},
			noFillFeeResolver, silentStrategyLogger("eth-long"), nil, &alerts)

		pos := s.Positions["BTC"]
		if pos == nil || math.Abs(pos.Quantity-0.2) > 1e-9 {
			t.Fatalf("leg = %v, want resynced to 0.2", pos)
		}
		if math.Abs(pos.HedgePrimaryQtyBasis-5) > 1e-9 {
			t.Fatalf("basis = %v, want 5 — it must shrink with the leg so the shortfall is visible", pos.HedgePrimaryQtyBasis)
		}
		act := hedgeTargetDecision(sc, hedgeSnapshotFromState(sc, s), testPrimaryPx, testHedgePx)
		if act.Kind != hedgeActionAdd {
			t.Fatalf("follow-up = %v, want add — the lost hedge must be rebuilt (%s)", act.Kind, act.Reason)
		}
		if math.Abs(act.Qty-0.2) > 1e-9 {
			t.Fatalf("re-grow qty = %v, want 0.2 (back to the full 0.4)", act.Qty)
		}
		if len(alerts) != 1 || !strings.Contains(alerts[0], "RE-GROW") {
			t.Fatalf("alerts = %v, want the re-grow notice", alerts)
		}
	})
	t.Run("ExternallyINCREASEDHedgeIsLeftAlone", func(t *testing.T) {
		prev := tradeRecorder
		tradeRecorder = nil
		t.Cleanup(func() { tradeRecorder = prev })

		sc := hedgeTestConfig()
		s := hedgeTestState("eth-long")
		s.Positions["ETH"] = primaryPos(10, "long")
		s.Positions["BTC"] = hedgePos(0.4, "short", 10)

		var alerts []string
		reconcileHyperliquidHedgeLeg(sc, s, []HLPosition{{Coin: "BTC", Size: -0.9, EntryPrice: testHedgePx}},
			noFillFeeResolver, silentStrategyLogger("eth-long"), nil, &alerts)

		pos := s.Positions["BTC"]
		if pos.HedgePrimaryQtyBasis != 10 {
			t.Fatalf("basis = %v, want the original 10 — an upward resync must not move it", pos.HedgePrimaryQtyBasis)
		}
		if act := hedgeTargetDecision(sc, hedgeSnapshotFromState(sc, s), testPrimaryPx, testHedgePx); act.Kind != hedgeActionNone {
			t.Fatalf("follow-up = %v, want none — surplus we never opened is not ours to trade (%s)", act.Kind, act.Reason)
		}
		if len(alerts) != 1 || !strings.Contains(alerts[0], "EXCEEDS") {
			t.Fatalf("alerts = %v, want the surplus notice", alerts)
		}
	})
}

func TestHedgeLegJoinsForceCloseKillSwitchCircuitBreakerAndMarkScopes(t *testing.T) {
	t.Run("ForceCloseHyperliquidLiveIncludesHeldHedgeCoins", func(t *testing.T) {
		closed := map[string]bool{}
		closer := func(_ hlWriteAuth, symbol string, partialSz *float64, oids []int64) (*HyperliquidCloseResult, error) {
			closed[symbol] = true
			return closeFill(testHedgePx, 0.4, 3), nil
		}
		positions := []HLPosition{{Coin: "ETH", Size: 10}, {Coin: "BTC", Size: -0.4}}
		report := forceCloseHyperliquidLive(t.Context(), positions,
			[]StrategyConfig{hedgeTestConfig()}, map[string]bool{"BTC": true}, closer, nil)

		if !closed["ETH"] || !closed["BTC"] {
			t.Fatalf("kill switch must flatten both legs, closed = %v", closed)
		}
		if len(report.Errors) != 0 {
			t.Fatalf("unexpected errors: %v", report.Errors)
		}
	})
	t.Run("ForceCloseHyperliquidLiveSkipsUnheldHedgeCoin", func(t *testing.T) {
		closed := map[string]bool{}
		closer := func(_ hlWriteAuth, symbol string, partialSz *float64, oids []int64) (*HyperliquidCloseResult, error) {
			closed[symbol] = true
			return closeFill(testHedgePx, 1, 3), nil
		}
		positions := []HLPosition{{Coin: "ETH", Size: 10}, {Coin: "BTC", Size: 2}}
		forceCloseHyperliquidLive(t.Context(), positions,
			[]StrategyConfig{hedgeTestConfig()}, nil, closer, nil)

		if closed["BTC"] {
			t.Fatal("a foreign position on a declared-but-flat hedge coin must NOT be liquidated")
		}
		if !closed["ETH"] {
			t.Fatal("the primary must still be closed")
		}
	})
	t.Run("ApplyHyperliquidKillSwitchHedgeFillBooksAgainstOwnerOnceByOID", func(t *testing.T) {
		prev := tradeRecorder
		tradeRecorder = nil
		t.Cleanup(func() { tradeRecorder = prev })

		sc := hedgeTestConfig()
		s := hedgeTestState("eth-long")
		s.Positions["BTC"] = hedgePos(0.4, "short", 10)
		fills := map[string]HyperliquidCloseFill{"BTC": {AvgPx: 48000, TotalSz: 0.4, Fee: 5, OID: 91}}

		if !applyHyperliquidKillSwitchHedgeFill(s, sc, fills) {
			t.Fatal("books against owner: hedge fill was not booked")
		}
		if _, ok := s.Positions["BTC"]; ok {
			t.Fatal("books against owner: hedge leg must be closed by the kill-switch fill")
		}
		if s.RiskState.ConsecutiveLosses != 0 {
			t.Fatalf("books against owner: streak = %d — a kill-switch hedge close must not touch it", s.RiskState.ConsecutiveLosses)
		}

		rowsAfterFirst := len(s.TradeHistory)
		s.Positions["BTC"] = hedgePos(0.4, "short", 10)
		applyHyperliquidKillSwitchHedgeFill(s, sc, fills)

		if len(s.TradeHistory) != rowsAfterFirst {
			t.Fatalf("idempotent on OID: trade rows = %d, want %d — the same fill OID must book once", len(s.TradeHistory), rowsAfterFirst)
		}
	})
	t.Run("SetHyperliquidCircuitBreakerPendingIncludesHedgeLeg", func(t *testing.T) {
		sc := hedgeTestConfig()
		s := hedgeTestState("eth-long")
		s.Positions["ETH"] = primaryPos(10, "long")
		s.Positions["BTC"] = hedgePos(0.4, "short", 10)

		assist := &PlatformRiskAssist{
			HLPositions: []HLPosition{{Coin: "ETH", Size: 10}, {Coin: "BTC", Size: -0.4}},
			HLLiveAll:   []StrategyConfig{sc},
		}
		setHyperliquidCircuitBreakerPending(&sc, s, assist)

		p := s.RiskState.getPendingCircuitClose(PlatformPendingCloseHyperliquid)
		if p == nil {
			t.Fatal("no pending circuit close was set")
		}
		if len(p.Symbols) != 2 {
			t.Fatalf("pending symbols = %v, want both the primary and the hedge — flattening only the primary leaves naked INVERSE exposure", p.Symbols)
		}
		got := map[string]float64{}
		for _, sym := range p.Symbols {
			got[sym.Symbol] = sym.Size
		}
		if got["ETH"] != 10 || got["BTC"] != 0.4 {
			t.Fatalf("pending sizes = %v, want ETH 10 / BTC 0.4", got)
		}
	})
	t.Run("CollectPerpsMarkSymbolsIncludesHedgeCoins", func(t *testing.T) {
		hl := configuredPriceSymbols([]StrategyConfig{hedgeTestConfig()}, laneHyperliquid)
		found := map[string]bool{}
		for _, c := range hl {
			found[c] = true
		}
		if !found["ETH"] || !found["BTC"] {
			t.Fatalf("hl mark coins = %v, want both ETH and BTC — without a hedge mark the leg has no value and its loss is invisible", hl)
		}
	})
}

func TestHedgeCircuitBreakerCloses(t *testing.T) {
	t.Run("FireWithFailedFetchThenRecoveryClosesBothLegs", func(t *testing.T) {
		prev := tradeRecorder
		tradeRecorder = nil
		t.Cleanup(func() { tradeRecorder = prev })

		sc := hedgeTestConfig()
		s := hedgeTestState("eth-long")
		s.Positions["ETH"] = primaryPos(10, "long")
		s.Positions["BTC"] = hedgePos(0.4, "short", 10)

		assist := &PlatformRiskAssist{HLPositions: nil, HLLiveAll: []StrategyConfig{sc}}
		setHyperliquidCircuitBreakerPending(&sc, s, assist)
		if s.RiskState.getPendingCircuitClose(PlatformPendingCloseHyperliquid) != nil {
			t.Fatal("setup: no pending should be set when the on-chain snapshot is empty")
		}
		if !shouldForceCloseAllPositionsOnCircuitBreaker(&sc, assist) {
			t.Fatal("setup: a sole-owner strategy still force-closes virtually")
		}
		forceCloseAllPositions(s, nil, map[string]float64{"ETH": testPrimaryPx, "BTC": testHedgePx}, silentStrategyLogger("eth-long"))
		if len(s.Positions) != 0 {
			t.Fatalf("setup: the sweep must clear both virtual legs, got %d", len(s.Positions))
		}

		positions := []HLPosition{{Coin: "ETH", Size: 10}, {Coin: "BTC", Size: -0.4}}
		if hCoin := heldHedgeCoin(sc, s); hCoin != "" {
			t.Fatal("precondition: virtual state cannot name the hedge here — that is the whole bug")
		}
		hQty, hok := computeHyperliquidCircuitCloseQty(hedgeCoin(sc), sc.ID, positions, []StrategyConfig{sc})
		if !hok || math.Abs(hQty-0.4) > 1e-9 {
			t.Fatalf("config-derived hedge close qty = %v (ok=%v), want 0.4", hQty, hok)
		}
		if !hedgeIsInverseOfPrimaryOnChain("ETH", hedgeCoin(sc), positions) {
			t.Fatal("the live inverse hedge must pass the discriminator")
		}

		foreign := []HLPosition{{Coin: "ETH", Size: 10}, {Coin: "BTC", Size: 2}}
		if hedgeIsInverseOfPrimaryOnChain("ETH", hedgeCoin(sc), foreign) {
			t.Fatal("a same-side position on the hedge coin must never be closed as a hedge")
		}
	})
	t.Run("StuckCBClosesOrphanedHedgeWhenPrimaryWentFlatDuringTheOutage", func(t *testing.T) {
		state := &AppState{Strategies: map[string]*StrategyState{
			"eth-long": {ID: "eth-long", RiskState: RiskState{
				CircuitBreaker:       true,
				CircuitBreakerUntil:  time.Now().Add(24 * time.Hour),
				PendingCircuitCloses: nil,
			}},
		}}
		cfg := []StrategyConfig{hedgeTestConfig()}
		var mu sync.RWMutex
		var calls []string
		var dms []string
		closer := func(_ hlWriteAuth, sym string, partialSz *float64, _ []int64) (*HyperliquidCloseResult, error) {
			sz := 0.0
			if partialSz != nil {
				sz = *partialSz
			}
			calls = append(calls, fmt.Sprintf("%s:%g", sym, sz))
			return &HyperliquidCloseResult{
				Close:    &HyperliquidClose{Symbol: sym, Fill: &HyperliquidCloseFill{TotalSz: sz, AvgPx: 1}},
				Platform: "hyperliquid",
			}, nil
		}

		runPendingHyperliquidCircuitCloses(
			context.Background(), state, cfg, "0xabc",
			[]HLPosition{{Coin: "BTC", Size: -0.4, EntryPrice: testHedgePx}},
			true, nil, closer, 30*time.Second, &mu,
			func(msg string) { dms = append(dms, msg) },
		)

		if len(calls) != 1 || calls[0] != "BTC:0.4" {
			t.Fatalf("closer calls = %v, want [BTC:0.4] — the orphaned hedge must still be flattened", calls)
		}
		if len(dms) != 1 || !strings.Contains(dms[0], "orphaned hedge leg closed") {
			t.Fatalf("owner DMs = %v, want the orphaned-hedge CRITICAL alert", dms)
		}
		if !strings.Contains(dms[0], "re-open it and remove") {
			t.Fatalf("the DM must tell the operator what to do if the position was theirs: %q", dms[0])
		}
	})
	t.Run("StuckCBRefusesSameSideHedgeCoinPositionButStillClosesPrimary", func(t *testing.T) {
		state := &AppState{Strategies: map[string]*StrategyState{
			"eth-long": {ID: "eth-long", RiskState: RiskState{
				CircuitBreaker: true, CircuitBreakerUntil: time.Now().Add(24 * time.Hour),
			}},
		}}
		var mu sync.RWMutex
		var calls []string
		var dms []string
		closer := func(_ hlWriteAuth, sym string, partialSz *float64, _ []int64) (*HyperliquidCloseResult, error) {
			sz := 0.0
			if partialSz != nil {
				sz = *partialSz
			}
			calls = append(calls, fmt.Sprintf("%s:%g", sym, sz))
			return &HyperliquidCloseResult{
				Close:    &HyperliquidClose{Symbol: sym, Fill: &HyperliquidCloseFill{TotalSz: sz, AvgPx: 1}},
				Platform: "hyperliquid",
			}, nil
		}
		runPendingHyperliquidCircuitCloses(
			context.Background(), state, []StrategyConfig{hedgeTestConfig()}, "0xabc",
			[]HLPosition{{Coin: "ETH", Size: 10, EntryPrice: testPrimaryPx}, {Coin: "BTC", Size: 0.4, EntryPrice: testHedgePx}},
			true, nil, closer, 30*time.Second, &mu,
			func(msg string) { dms = append(dms, msg) },
		)
		if len(calls) != 1 || calls[0] != "ETH:10" {
			t.Fatalf("closer calls = %v, want only the primary — a same-side position must not be liquidated as a hedge", calls)
		}
		if len(dms) != 1 || !strings.Contains(dms[0], "hedge coin conflict") {
			t.Fatalf("owner DMs = %v, want the conflict alert", dms)
		}
	})
}

func TestManualHedgeCloseKeepsBasisAndTracking(t *testing.T) {
	t.Run("ManualDrainReAnchorsHedgeBasisProportionally", func(t *testing.T) {
		prev := tradeRecorder
		tradeRecorder = nil
		t.Cleanup(func() { tradeRecorder = prev })

		sc := hedgeTestConfig()
		scByID := map[string]StrategyConfig{"eth-long": sc}

		newState := func() *AppState {
			s := hedgeTestState("eth-long")
			s.Positions["ETH"] = primaryPos(6, "long")
			s.Positions["BTC"] = hedgePos(0.4, "short", 10)
			return &AppState{Strategies: map[string]*StrategyState{"eth-long": s}}
		}
		drainHedgeClose := func(st *AppState, filled float64, full bool) error {
			return applyManualAction(st, nil, scByID, PendingManualAction{
				StrategyID:  "eth-long",
				Action:      "close",
				Symbol:      "BTC",
				Side:        "buy",
				Quantity:    filled,
				FillPrice:   51000,
				FillFee:     1,
				RealizedPnL: -5,
				IsFullClose: full,
				CreatedAt:   time.Now().UTC(),
			})
		}

		t.Run("short fill leaves a delta for the next cycle", func(t *testing.T) {
			st := newState()
			if err := drainHedgeClose(st, 0.08, false); err != nil {
				t.Fatalf("drain: %v", err)
			}
			pos := st.Strategies["eth-long"].Positions["BTC"]
			if math.Abs(pos.Quantity-0.32) > 1e-9 {
				t.Fatalf("hedge qty = %v, want 0.32", pos.Quantity)
			}
			if math.Abs(pos.HedgePrimaryQtyBasis-8) > 1e-9 {
				t.Fatalf("basis = %v, want 8 — a short fill must not claim alignment with the primary's 6", pos.HedgePrimaryQtyBasis)
			}
			act := hedgeTargetDecision(sc, hedgeSnapshotFromState(sc, st.Strategies["eth-long"]), testPrimaryPx, testHedgePx)
			if act.Kind != hedgeActionReduce {
				t.Fatalf("follow-up = %v, want reduce — the surplus must be trimmed (%s)", act.Kind, act.Reason)
			}
		})

		t.Run("full fill lands exactly on the primary quantity", func(t *testing.T) {
			st := newState()
			if err := drainHedgeClose(st, 0.16, false); err != nil {
				t.Fatalf("drain: %v", err)
			}
			pos := st.Strategies["eth-long"].Positions["BTC"]
			if math.Abs(pos.HedgePrimaryQtyBasis-6) > 1e-9 {
				t.Fatalf("basis = %v, want 6 (the primary's post-reduce qty)", pos.HedgePrimaryQtyBasis)
			}
			if act := hedgeTargetDecision(sc, hedgeSnapshotFromState(sc, st.Strategies["eth-long"]), testPrimaryPx, testHedgePx); act.Kind != hedgeActionNone {
				t.Fatalf("follow-up = %v, want none — a full fill is in sync (%s)", act.Kind, act.Reason)
			}
		})

		t.Run("two consecutive short fills re-base off the true remaining size", func(t *testing.T) {
			st := newState()
			if err := drainHedgeClose(st, 0.08, false); err != nil {
				t.Fatalf("drain 1: %v", err)
			}
			if err := drainHedgeClose(st, 0.08, false); err != nil {
				t.Fatalf("drain 2: %v", err)
			}
			pos := st.Strategies["eth-long"].Positions["BTC"]
			if math.Abs(pos.Quantity-0.24) > 1e-9 {
				t.Fatalf("hedge qty = %v, want 0.24", pos.Quantity)
			}
			if math.Abs(pos.HedgePrimaryQtyBasis-6) > 1e-9 {
				t.Fatalf("basis = %v, want 6 — consecutive partials must converge, not compound", pos.HedgePrimaryQtyBasis)
			}
		})
	})
	t.Run("ShortFilledCoupledHedgeCloseStaysTracked", func(t *testing.T) {
		prev := tradeRecorder
		tradeRecorder = nil
		t.Cleanup(func() { tradeRecorder = prev })

		sc := hedgeTestConfig()
		scByID := map[string]StrategyConfig{"eth-long": sc}

		newState := func() *AppState {
			s := hedgeTestState("eth-long")
			s.Positions["BTC"] = hedgePos(0.4, "short", 10)
			return &AppState{Strategies: map[string]*StrategyState{"eth-long": s}}
		}

		t.Run("60% fill keeps the residue tracked and re-closable", func(t *testing.T) {
			st := newState()
			full := forceCloseCoupledHedgeQueuedFullFlag(t, 0.4, 0.24, true)
			if full {
				t.Fatal("a 60% hedge fill must NOT be queued as a full close, even when the operator fully closed the primary")
			}
			if err := applyManualAction(st, nil, scByID, PendingManualAction{
				StrategyID: "eth-long", Action: "close", Symbol: "BTC", Side: "buy",
				Quantity: 0.24, FillPrice: 51000, FillFee: 1, RealizedPnL: -5,
				IsFullClose: full, CreatedAt: time.Now().UTC(),
			}); err != nil {
				t.Fatalf("drain: %v", err)
			}
			pos := st.Strategies["eth-long"].Positions["BTC"]
			if pos == nil {
				t.Fatal("the residue must stay tracked — deleting it strands on-chain exposure")
			}
			if math.Abs(pos.Quantity-0.16) > 1e-9 {
				t.Fatalf("residue = %v, want 0.16", pos.Quantity)
			}
			if pos.HedgeFor != "ETH" {
				t.Fatalf("HedgeFor = %q — the stamp must survive or reconcile refuses to adopt the leg", pos.HedgeFor)
			}
			act := hedgeTargetDecision(sc, hedgeSnapshotFromState(sc, st.Strategies["eth-long"]), testPrimaryPx, testHedgePx)
			if act.Kind != hedgeActionCloseFull {
				t.Fatalf("follow-up = %v, want closeFull (%s)", act.Kind, act.Reason)
			}
		})

		t.Run("100% fill still books as a full close", func(t *testing.T) {
			st := newState()
			full := forceCloseCoupledHedgeQueuedFullFlag(t, 0.4, 0.4, true)
			if !full {
				t.Fatal("a complete hedge fill must be queued as a full close")
			}
			if err := applyManualAction(st, nil, scByID, PendingManualAction{
				StrategyID: "eth-long", Action: "close", Symbol: "BTC", Side: "buy",
				Quantity: 0.4, FillPrice: 51000, FillFee: 1, RealizedPnL: -8,
				IsFullClose: full, CreatedAt: time.Now().UTC(),
			}); err != nil {
				t.Fatalf("drain: %v", err)
			}
			if _, ok := st.Strategies["eth-long"].Positions["BTC"]; ok {
				t.Fatal("a complete fill must delete the leg")
			}
		})
	})
}

func forceCloseCoupledHedgeQueuedFullFlag(t *testing.T, heldQty, filled float64, primaryFullClose bool) bool {
	t.Helper()
	db := openTestDB(t)
	sc := hedgeTestConfig()

	deps := manualCoreDeps{
		cfg:     &Config{Strategies: []StrategyConfig{sc}},
		stateDB: openTestStore(t, db),
		loadState: func(strategyID, symbol string) (manualStateView, error) {
			if symbol != "BTC" {
				return manualStateView{HasStrategy: true}, nil
			}
			return manualStateView{HasStrategy: true, Pos: hedgePos(heldQty, "short", 10)}, nil
		},
		sizedCloser: func(req hlSizedCloseRequest) (*HyperliquidCloseResult, error) {
			if req.Side != "buy" || req.Mode != hlCloseModeReduceOnly || len(req.CancelOIDs) != 0 {
				t.Fatalf("hedge leg close = %+v, want a reduce-only buy with no protection cancel", req)
			}
			return &HyperliquidCloseResult{OrderOutcome: "filled", Close: &HyperliquidClose{
				Fill: &HyperliquidCloseFill{AvgPx: 51000, TotalSz: filled, Fee: 1, OID: 7},
			}}, nil
		},
	}
	res := &manualCoreResult{}
	forceCloseCoupledHedgeLeg(deps, sc, res, "eth-long", "ETH", 10, 10, primaryFullClose)

	actions, err := db.LoadPendingManualActions()
	if err != nil {
		t.Fatalf("LoadPendingManualActions: %v", err)
	}
	for _, a := range actions {
		if a.Symbol == "BTC" && a.Action == "close" {
			if math.Abs(a.Quantity-filled) > 1e-9 {
				t.Fatalf("queued hedge close qty = %v, want the actual fill %v", a.Quantity, filled)
			}
			return a.IsFullClose
		}
	}
	t.Fatal("no hedge close action was queued")
	return false
}
