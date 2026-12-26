package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

const lvAdoptedFixtureCommand = "GO_TRADER_REGENERATE_LEDGER_EXPORT_FIXTURE=1 go -C scheduler test -run '^TestLedgerInProcessAdoptedFixtures$' -count=1 ."

var lvAdoptedDir = filepath.Join(ledgerFixtureDir, "v5", "adopted")

type lvClock struct{ ns atomic.Int64 }

func (c *lvClock) set(at string) {
	ts, err := time.Parse(time.RFC3339, at)
	if err != nil {
		panic(err)
	}
	c.ns.Store(ts.UnixNano())
}

func lvUseClock(t *testing.T, at string) *lvClock {
	t.Helper()
	c := &lvClock{}
	c.set(at)
	prev := settingsJournalNow
	settingsJournalNow = func() time.Time { return time.Unix(0, c.ns.Load()).UTC() }
	t.Cleanup(func() { settingsJournalNow = prev })
	return c
}

func lvAt(at string) time.Time {
	ts, err := time.Parse(time.RFC3339, at)
	if err != nil {
		panic(err)
	}
	return ts.UTC()
}

func lvBook(h *sjHarness, id string, tr Trade) {
	tr.StrategyID = id
	if tr.Symbol == "" {
		tr.Symbol = "BTC"
	}
	if tr.TradeType == "" {
		tr.TradeType = "perps"
	}
	tr.PnLGross = true
	RecordTrade(h.state.Strategies[id], tr)
	h.state.Strategies[id].Cash += tradeLedgerDelta(tr)
}

func lvOpen(h *sjHarness, at, pos string, px float64) {
	lvBook(h, "hl-ev", Trade{Timestamp: lvAt(at), PositionID: pos, Side: "buy", Quantity: 0.01, Price: px, Value: 0.01 * px, ExchangeFee: 0.45})
}

func lvClose(h *sjHarness, at, pos string, px, pnl float64) {
	lvBook(h, "hl-ev", Trade{Timestamp: lvAt(at), PositionID: pos, Side: "sell", Quantity: 0.01, Price: px, Value: 0.01 * px, ExchangeFee: 0.45, IsClose: true, RealizedPnL: pnl})
}

func lvCycle(h *sjHarness, clk *lvClock, at string) map[RiskPartition]error {
	clk.set(at)
	return h.runCycle()
}

type lvScenario struct {
	name  string
	pre   func(t *testing.T)
	run   func(t *testing.T, h *sjHarness, clk *lvClock, db string)
	check func(t *testing.T, ev ledgerAdoptedEvidence)
}

func lvBaseline(h *sjHarness, clk *lvClock, mid func(), keepOpen bool) {
	lvOpen(h, "2026-01-04T01:00:41Z", "p1", 60000)
	lvClose(h, "2026-01-04T02:00:41Z", "p1", 60500, 5)
	lvCycle(h, clk, "2026-01-04T03:00:00Z")
	if mid != nil {
		mid()
	}
	lvOpen(h, "2026-01-04T20:00:41Z", "p2", 61000)
	if !keepOpen {
		lvClose(h, "2026-01-04T21:00:41Z", "p2", 60900, -1)
	}
	lvCycle(h, clk, "2026-01-04T22:00:00Z")
}

func lvFinish(h *sjHarness, clk *lvClock, keepOpen bool) {
	if keepOpen {
		lvClose(h, "2026-01-05T03:00:41Z", "p2", 61100, 1)
	}
	lvOpen(h, "2026-01-05T05:00:41Z", "p3", 61500)
	lvClose(h, "2026-01-05T09:00:41Z", "p3", 61800, 3)
	lvCycle(h, clk, "2026-01-05T10:00:00Z")
	lvCycle(h, clk, "2026-01-06T21:00:00Z")
}

func lvCheckCut(want bool) func(t *testing.T, ev ledgerAdoptedEvidence) {
	return func(t *testing.T, ev ledgerAdoptedEvidence) {
		if len(ev.CutChecks) == 0 {
			t.Fatal("the scenario must carry a cut check")
		}
		if ev.CutChecks[0].Match != want {
			t.Fatalf("cut check match is %t, want %t", ev.CutChecks[0].Match, want)
		}
	}
}

func lvScenarios() []lvScenario {
	return []lvScenario{
		{name: "clean", run: func(t *testing.T, h *sjHarness, clk *lvClock, db string) {
			lvBaseline(h, clk, nil, false)
			lvFinish(h, clk, false)
		}, check: func(t *testing.T, ev ledgerAdoptedEvidence) {
			lvCheckCut(true)(t, ev)
			if len(ev.Segments) != 1 || !ev.Segments[0].Valid {
				t.Fatalf("clean coverage must be one valid segment, got %+v", ev.Segments)
			}
		}},
		{name: "journal_gap", run: func(t *testing.T, h *sjHarness, clk *lvClock, db string) {
			lvBaseline(h, clk, nil, false)
			storeCommitHook = func(storageRole) error { return errors.New("injected commit failure") }
			lvCycle(h, clk, "2026-01-05T02:00:00Z")
			storeCommitHook = nil
			lvFinish(h, clk, false)
		}, check: func(t *testing.T, ev ledgerAdoptedEvidence) {
			if len(ev.Segments) != 2 {
				t.Fatalf("a failed save must split coverage into two segments, got %d", len(ev.Segments))
			}
		}},
		{name: "revision_change", run: func(t *testing.T, h *sjHarness, clk *lvClock, db string) {
			lvBaseline(h, clk, nil, false)
			lvOpen(h, "2026-01-05T05:00:41Z", "p3", 61500)
			lvClose(h, "2026-01-05T09:00:41Z", "p3", 61800, 3)
			lvCycle(h, clk, "2026-01-05T10:00:00Z")
			clk.set("2026-01-05T12:00:00Z")
			if err := h.reload(func(p string) { sjWriteConfig(t, p, h.dir, nil, sjStrategy("hl-ev", 1500, nil)) }); err != nil {
				t.Fatal(err)
			}
			lvCycle(h, clk, "2026-01-05T13:00:00Z")
			lvCycle(h, clk, "2026-01-06T21:00:00Z")
		}, check: func(t *testing.T, ev ledgerAdoptedEvidence) {
			if len(ev.Revisions) != 2 || len(ev.Segments) != 2 || ev.Segments[0].ProjectionDigest == ev.Segments[1].ProjectionDigest {
				t.Fatalf("an in-window reload must leave two segments with different projections, got %+v", ev.Segments)
			}
		}},
		{name: "cash_event_anchor", run: func(t *testing.T, h *sjHarness, clk *lvClock, db string) {
			lvBaseline(h, clk, func() {
				clk.set("2026-01-04T10:00:00Z")
				if err := h.reload(func(p string) { sjWriteConfig(t, p, h.dir, nil, sjStrategy("hl-ev", 1200, nil)) }); err != nil {
					t.Fatal(err)
				}
				lvCycle(h, clk, "2026-01-04T12:00:00Z")
			}, false)
			lvFinish(h, clk, false)
		}, check: func(t *testing.T, ev ledgerAdoptedEvidence) {
			found := false
			for _, c := range ev.CashEvents {
				if c["reason"] == "fixed_capital_reload" && c["proven"] == float64(1) {
					found = true
				}
			}
			if !found {
				t.Fatalf("the reload cash change must be proven and bound to the next anchor, got %+v", ev.CashEvents)
			}
		}},
		{name: "changed_row", run: func(t *testing.T, h *sjHarness, clk *lvClock, db string) {
			lvBaseline(h, clk, nil, false)
			lvFinish(h, clk, false)
			if _, err := sjOpenRaw(t, db).Exec(`UPDATE trades SET realized_pnl = realized_pnl + 1 WHERE rowid = (SELECT MIN(rowid) + 1 FROM trades WHERE strategy_id = 'hl-ev')`); err != nil {
				t.Fatal(err)
			}
		}, check: lvCheckCut(false)},
		{name: "late_backdated", run: func(t *testing.T, h *sjHarness, clk *lvClock, db string) {
			lvBaseline(h, clk, nil, false)
			lvFinish(h, clk, false)
			if _, err := sjOpenRaw(t, db).Exec(`INSERT INTO trades (strategy_id, timestamp, symbol, side, quantity, price, value, trade_type, position_id, exchange_fee, pnl_gross, realized_pnl, is_close) VALUES ('hl-ev', '2026-01-04T02:30:00Z', 'BTC', 'funding', 0, 0, 0, 'funding', 'p1', 0, 1, -0.25, 0)`); err != nil {
				t.Fatal(err)
			}
		}, check: func(t *testing.T, ev ledgerAdoptedEvidence) {
			lvCheckCut(true)(t, ev)
			if len(ev.CutChecks[0].LateRows) != 1 {
				t.Fatalf("the backdated row must be listed late, got %+v", ev.CutChecks[0].LateRows)
			}
		}},
		{name: "unknown_anchor", pre: func(t *testing.T) {
			var fired atomic.Bool
			prev := settingsJournalFault
			settingsJournalFault = func(point string, role storageRole) error {
				if point == "pin" && fired.CompareAndSwap(false, true) {
					return errors.New("injected pin failure")
				}
				return nil
			}
			t.Cleanup(func() { settingsJournalFault = prev })
		}, run: func(t *testing.T, h *sjHarness, clk *lvClock, db string) {
			lvBaseline(h, clk, nil, false)
			lvFinish(h, clk, false)
		}, check: func(t *testing.T, ev ledgerAdoptedEvidence) {
			if len(ev.CutChecks) != 0 {
				t.Fatalf("an unknown anchor carries no cut check, got %+v", ev.CutChecks)
			}
		}},
		{name: "control_acted", run: func(t *testing.T, h *sjHarness, clk *lvClock, db string) {
			lvBaseline(h, clk, nil, false)
			prs := h.state.partitionRisk(partitionFor(h.cfg.Strategies[0]))
			prs.KillSwitchActive = true
			prs.KillSwitchAt = lvAt("2026-01-05T09:30:00Z")
			lvFinish(h, clk, false)
		}, check: lvCheckCut(true)},
		{name: "engine_go", run: func(t *testing.T, h *sjHarness, clk *lvClock, db string) {
			h.engine = strategyEngineGo
			lvBaseline(h, clk, nil, false)
			lvFinish(h, clk, false)
		}, check: lvCheckCut(true)},
		{name: "engine_switch", run: func(t *testing.T, h *sjHarness, clk *lvClock, db string) {
			h.engine = strategyEngineGo
			lvBaseline(h, clk, nil, false)
			h.engine = strategyEnginePython
			lvCycle(h, clk, "2026-01-05T02:00:00Z")
			h.engine = strategyEngineGo
			lvFinish(h, clk, false)
		}, check: lvCheckCut(true)},
		{name: "non_flat_start", run: func(t *testing.T, h *sjHarness, clk *lvClock, db string) {
			lvBaseline(h, clk, nil, true)
			lvFinish(h, clk, true)
		}, check: lvCheckCut(true)},
	}
}

func TestLedgerInProcessAdoptedFixtures(t *testing.T) {
	regenerate := os.Getenv(ledgerFixtureRegenerateEnv) == "1"
	if regenerate {
		if err := os.MkdirAll(lvAdoptedDir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, sc := range lvScenarios() {
		t.Run(sc.name, func(t *testing.T) {
			sjSetSource(t, sjTestCommit)
			if sc.pre != nil {
				sc.pre(t)
			}
			clk := lvUseClock(t, "2026-01-04T00:00:00Z")
			dir := t.TempDir()
			cfgPath := filepath.Join(dir, "config.json")
			sjWriteConfig(t, cfgPath, dir, nil, sjStrategy("hl-ev", 1000, nil))
			h := sjStart(t, dir, cfgPath)
			defer h.stop()
			h.observe = true
			db := filepath.Join(dir, "state.db")
			sc.run(t, h, clk, db)
			out := filepath.Join(t.TempDir(), sc.name+".json")
			res, err := exportLedgerInProcess(context.Background(), ledgerInProcessRequest{
				Store: h.store, Journal: h.j, Config: h.cfg, ConfigPath: cfgPath, Partition: partitionFor(h.cfg.Strategies[0]),
				StrategyID: "hl-ev", OutputPath: out, Clock: func() time.Time { return lvAt("2026-01-07T00:00:00Z") },
			})
			if err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(res.Path)
			if err != nil {
				t.Fatal(err)
			}
			var doc struct {
				AdoptedEvidence ledgerAdoptedEvidence `json:"adopted_evidence"`
			}
			if err := json.Unmarshal(data, &doc); err != nil {
				t.Fatal(err)
			}
			if doc.AdoptedEvidence.Status != ledgerStatusAvailable || doc.AdoptedEvidence.RowDigests != ledgerJournalRowDigestsOK {
				t.Fatalf("every scenario must export available, digest-verified evidence, got %s/%s", doc.AdoptedEvidence.Status, doc.AdoptedEvidence.RowDigests)
			}
			sc.check(t, doc.AdoptedEvidence)
			if regenerate {
				dst := filepath.Join(lvAdoptedDir, sc.name+".json")
				if err := os.WriteFile(dst, data, 0o644); err != nil {
					t.Fatal(err)
				}
				t.Logf("regenerated %s", dst)
			} else if _, err := os.Stat(filepath.Join(lvAdoptedDir, sc.name+".json")); err != nil {
				t.Fatalf("committed adopted fixture %s.json is missing (%v); write it with %s", sc.name, err, lvAdoptedFixtureCommand)
			}
		})
	}
}

func TestLedgerInProcessPaperPerpsCashMovesByLedgerDelta(t *testing.T) {
	sc := StrategyConfig{ID: "hl-cash", Type: "perps", Platform: "hyperliquid", Capital: 1000, Args: []string{"momentum", "BTC", "1h", "--mode=paper"}}
	s := NewStrategyState(sc)
	steps := []struct {
		signal int
		px     float64
		qty    float64
		fee    float64
	}{{1, 60000, 0.01, 0.27}, {-1, 60600, 0.01, 0.2727}, {-1, 61000, 0.005, 0.14}, {1, 60500, 0.005, 0.13}}
	for i, st := range steps {
		before := s.Cash
		rows := len(s.TradeHistory)
		if n, err := ExecutePerpsSignalWithLeverage(s, st.signal, "BTC", st.px, PerpsSizing{SizingLeverage: 1, ExchangeLeverage: 1}, st.qty, "", st.fee, DirectionBoth, 0, silentStrategyLogger(s.ID)); err != nil || n == 0 {
			t.Fatalf("step %d: n=%d err=%v", i, n, err)
		}
		delta := 0.0
		for _, tr := range s.TradeHistory[rows:] {
			delta += tradeLedgerDelta(tr)
		}
		if len(s.TradeHistory) == rows || !approxEq(s.Cash-before, delta) {
			t.Fatalf("step %d: paper perps cash moved by %v, the booked rows' ledger deltas sum to %v over %d rows", i, s.Cash-before, delta, len(s.TradeHistory)-rows)
		}
	}
}
