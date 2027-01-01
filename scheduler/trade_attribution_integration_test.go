package main

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"testing"
	"time"
)

const attrToken = "attr-token"

var attrBase = time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)

func attrAt(hours float64) time.Time {
	return attrBase.Add(time.Duration(hours * float64(time.Hour)))
}

func attrCatalog(t *testing.T, entries string) *openStrategyCatalog {
	t.Helper()
	cat, err := decodeOpenStrategyCatalog([]byte(`{"schema_version":1,"entries":[` + entries + `]}`))
	if err != nil {
		t.Fatalf("decode catalog: %v", err)
	}
	return cat
}

type attrWarnings struct {
	mu   sync.Mutex
	msgs []string
}

func (w *attrWarnings) add(m string) {
	w.mu.Lock()
	w.msgs = append(w.msgs, m)
	w.mu.Unlock()
}

func (w *attrWarnings) count() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.msgs)
}

func useEntryStylesForTest(t *testing.T, fetch func() (*openStrategyCatalog, error)) (*entryStyleRegistry, *attrWarnings) {
	t.Helper()
	prev := globalEntryStyles
	warns := &attrWarnings{}
	r := &entryStyleRegistry{fetch: fetch, warn: warns.add}
	globalEntryStyles = r
	t.Cleanup(func() { globalEntryStyles = prev })
	return r, warns
}

func commitEntryStylesForTest(t *testing.T, r *entryStyleRegistry) entryStyleCandidate {
	t.Helper()
	candidate := r.prepare()
	if !r.commit(candidate) {
		t.Fatalf("the styles of generation %d were refused", candidate.generation)
	}
	r.reportFailure(candidate)
	return candidate
}

func useTradeRecorderForTest(t *testing.T, store *StateStore) {
	t.Helper()
	prev := tradeRecorder
	tradeRecorder = store.InsertTrade
	t.Cleanup(func() { tradeRecorder = prev })
}

func attrLogger(id string) *StrategyLogger {
	return &StrategyLogger{stratID: id, writer: &bytes.Buffer{}}
}

func attrRequest(t *testing.T, ss *StatusServer, method, path, token string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	ss.handleAPIAttribution(w, req)
	return w
}

type attrResponse struct {
	ContractVersion int                `json:"contract_version"`
	GroupBy         string             `json:"group_by"`
	Blocks          []attributionBlock `json:"blocks"`
}

func attrFetch(t *testing.T, ss *StatusServer, path string) attrResponse {
	t.Helper()
	w := attrRequest(t, ss, http.MethodGet, path, attrToken)
	if w.Code != http.StatusOK {
		t.Fatalf("GET %s = %d: %s", path, w.Code, w.Body.String())
	}
	var out attrResponse
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
	return out
}

func attrVal(c attributionComponent) float64 {
	if c.Value == nil {
		return 0
	}
	return *c.Value
}

func attrTotalVal(c attributionTotal) float64 {
	if c.Value == nil {
		return 0
	}
	return *c.Value
}

func assertPositionIdentity(t *testing.T, p attributionPosition) {
	t.Helper()
	sum := attrVal(p.Entry) + attrVal(p.Exit) - attrVal(p.Slippage) - attrVal(p.Fees) + attrVal(p.Funding) + p.Unsplit
	if math.Abs(sum-p.Net) > 1e-9 {
		t.Fatalf("position %s/%s does not reconcile: parts %.12f, net %.12f (%+v)", p.StrategyID, p.PositionID, sum, p.Net, p)
	}
}

func assertGroupIdentity(t *testing.T, g attributionGroup) {
	t.Helper()
	sum := attrTotalVal(g.Entry) + attrTotalVal(g.Exit) - attrTotalVal(g.Slippage) - attrTotalVal(g.Fees) + attrTotalVal(g.Funding) + g.Unsplit
	if math.Abs(sum-g.Net) > 1e-9 {
		t.Fatalf("group %s does not reconcile: parts %.12f, net %.12f", g.Key, sum, g.Net)
	}
}

func attrNear(t *testing.T, what string, got *float64, want float64) {
	t.Helper()
	if got == nil {
		t.Fatalf("%s is null, want %.10g", what, want)
	}
	if math.Abs(*got-want) > 1e-9 {
		t.Fatalf("%s = %.12g, want %.12g", what, *got, want)
	}
}

func withRef(t Trade, ref float64, source string) Trade {
	t.ReferencePrice = &ref
	t.ReferenceSource = source
	t.ReferenceOrderBinding = tradeReferenceBinding(t)
	return t
}

type attrSeeder struct {
	t     *testing.T
	store *StateStore
}

func (s attrSeeder) trade(id string, tr Trade) {
	s.t.Helper()
	tr.StrategyID = id
	if tr.Value == 0 && tr.TradeType != TradeTypeFunding && tr.TradeType != quoteFeeAdjustmentType {
		tr.Value = tr.Quantity * tr.Price
	}
	if err := s.store.InsertTrade(id, tr); err != nil {
		s.t.Fatalf("insert trade: %v", err)
	}
}

func (s attrSeeder) diag(row TradeDiagnosticsRow) {
	s.t.Helper()
	if row.MetricsStatus == "" {
		row.MetricsStatus = diagMetricsOK
	}
	if err := s.store.InsertTradeDiagnostics(&row); err != nil {
		s.t.Fatalf("insert diagnostics: %v", err)
	}
	if row.MFEPrice == nil {
		return
	}
	db, err := s.store.dbForStrategy(row.StrategyID)
	if err != nil {
		s.t.Fatal(err)
	}
	m := tradeQualityMetrics{MFEPrice: *row.MFEPrice, MAEPrice: *row.MAEPrice}
	if err := s.store.UpdateTradeDiagnosticsMetrics(db.storageRoleOf(), row.RowID, "1h", &m, row.MetricsStatus); err != nil {
		s.t.Fatalf("update diagnostics metrics: %v", err)
	}
}

func attrOpen(sym, pid string, at time.Time, side string, qty, px, fee float64) Trade {
	return Trade{Timestamp: at, Symbol: sym, PositionID: pid, Side: side, Quantity: qty, Price: px, TradeType: "perps", ExchangeFee: fee, PnLGross: true, FeeSource: FeeSourceUserFills}
}

func attrClose(sym, pid string, at time.Time, side string, qty, px, fee, gross float64) Trade {
	return Trade{Timestamp: at, Symbol: sym, PositionID: pid, Side: side, Quantity: qty, Price: px, TradeType: "perps", ExchangeFee: fee, PnLGross: true, IsClose: true, RealizedPnL: gross, FeeSource: FeeSourceUserFills}
}

func attrFunding(sym, pid string, at time.Time, amount float64) Trade {
	return Trade{Timestamp: at, Symbol: sym, PositionID: pid, Side: "funding", TradeType: TradeTypeFunding, RealizedPnL: amount, PnLGross: true}
}

func attrDiag(id, pid, sym, side string, opened, closed time.Time, reason, regime string, mfe float64) TradeDiagnosticsRow {
	m := mfe
	return TradeDiagnosticsRow{StrategyID: id, PositionID: pid, Symbol: sym, Side: side, OpenedAt: opened, ClosedAt: closed, CloseReason: reason, RegimeAtOpen: regime, MFEPrice: &m, MAEPrice: &m}
}

func attrPositions(b attributionBlock) map[string]attributionPosition {
	out := map[string]attributionPosition{}
	for _, p := range b.Positions {
		out[p.StrategyID+"/"+p.PositionID] = p
	}
	return out
}

func attrConfigs() []StrategyConfig {
	return []StrategyConfig{
		{ID: "hl-a", Type: "perps", Platform: "hyperliquid", Symbol: "ETH", Args: []string{"momentum", "ETH", "1h", "--mode=paper"}},
		{ID: "hl-b", Type: "perps", Platform: "hyperliquid", Symbol: "ETH", Args: []string{"momentum", "ETH", "1h", "--mode=paper"}},
		{ID: "ts-fut", Type: "futures", Platform: "topstep", Symbol: "ES", Args: []string{"momentum", "ES", "1h", "--mode=paper"}},
		{ID: "spot-a", Type: "spot", Platform: "binanceus", Symbol: "BTC/USDT", Args: []string{"momentum", "BTC/USDT", "1h", "--mode=paper"}},
		{ID: "okx-a", Type: "perps", Platform: "okx", Symbol: "BTC", Args: []string{"momentum", "BTC", "1h", "--mode=paper"}},
	}
}

func newAttrServer(t *testing.T, store *StateStore, cfgs []StrategyConfig) *StatusServer {
	t.Helper()
	state := NewAppState()
	for _, sc := range cfgs {
		state.Strategies[sc.ID] = NewStrategyState(sc)
	}
	return NewStatusServer(state, &sync.RWMutex{}, attrToken, cfgs, store)
}

func seedAttributionLedger(t *testing.T, store *StateStore) {
	t.Helper()
	s := attrSeeder{t: t, store: store}
	s.trade("hl-a", withRef(attrOpen("ETH", "g1", attrAt(0), "buy", 2, 100, 0.1), 99.9, tradeReferenceSignalMark))
	s.trade("hl-a", attrFunding("ETH", "g1", attrAt(1), 0.5))
	s.trade("hl-a", withRef(attrClose("ETH", "g1", attrAt(2), "sell", 2, 110, 0.11, 20), 110.2, tradeReferenceSignalMark))
	s.trade("hl-a", attrFunding("ETH", "g1", attrAt(10), -0.2))
	s.diag(attrDiag("hl-a", "g1", "ETH", "long", attrAt(0), attrAt(2), "tp_tier", "trending_up", 112))

	legacyOpen := attrOpen("ETH", "g2", attrAt(3), "buy", 1, 100, 0.05)
	legacyOpen.PnLGross = false
	legacyClose := attrClose("ETH", "g2", attrAt(4), "sell", 1, 105, 0.05, 4.9)
	legacyClose.PnLGross = false
	s.trade("hl-a", legacyOpen)
	s.trade("hl-a", legacyClose)
	s.diag(attrDiag("hl-a", "g2", "ETH", "long", attrAt(3), attrAt(4), "signal", "ranging", 106))

	s.trade("hl-a", attrOpen("ETH", "g4", attrAt(5), "buy", 1, 100, 0.1))
	add := attrOpen("ETH", "g4", attrAt(5.5), "buy", 1, 102, 0.1)
	add.TradeType = scaleInTradeType
	s.trade("hl-a", add)
	s.trade("hl-a", attrClose("ETH", "g4", attrAt(6), "sell", 1, 105, 0.1, 4))
	s.trade("hl-a", attrClose("ETH", "g4", attrAt(7), "sell", 1, 106, 0.1, 5))
	s.diag(attrDiag("hl-a", "g4", "ETH", "long", attrAt(5), attrAt(7), "tp_tier", "trending_up", 107))

	rebound := withRef(attrOpen("ETH", "g5", attrAt(8), "buy", 1, 100, 0.1), 99, tradeReferenceSignalMark)
	rebound.Price = 100.5
	rebound.Value = 100.5
	s.trade("hl-a", rebound)
	s.trade("hl-a", withRef(attrClose("ETH", "g5", attrAt(9), "sell", 1, 101, 0.1, 0.5), 101, tradeReferenceSignalMark))
	s.diag(attrDiag("hl-a", "g5", "ETH", "long", attrAt(8), attrAt(9), "signal", "ranging", 102))

	prov := withRef(attrOpen("ETH", "g6", attrAt(11), "buy", 1, 100, 0.1), 100, tradeReferenceSignalMark)
	prov.FeeSource = FeeSourceUserFillsPending
	s.trade("hl-a", prov)
	recon := withRef(attrClose("ETH", "g6", attrAt(12), "sell", 1, 104, 0.1, 4), 104, tradeReferenceSignalMark)
	recon.FeeSource = FeeSourceReconcileAdjustment
	s.trade("hl-a", recon)
	s.diag(attrDiag("hl-a", "g6", "ETH", "long", attrAt(11), attrAt(12), "stop_loss", "ranging", 105))

	s.trade("hl-a", withRef(attrOpen("ETH", "g7", attrAt(13), "sell", 1, 100, 0.1), 100.1, tradeReferencePaperSignal))
	s.trade("hl-a", withRef(attrClose("ETH", "g7", attrAt(14), "buy", 1, 98, 0.1, 2), 97.9, tradeReferencePaperSignal))
	pending := attrDiag("hl-a", "g7", "ETH", "short", attrAt(13), attrAt(14), "signal", "trending_down", 97)
	pending.MetricsStatus = "pending"
	s.diag(pending)

	futOpen := withRef(Trade{Timestamp: attrAt(0), Symbol: "ES", PositionID: "f1", Side: "buy", Quantity: 2, Price: 5000, Value: 2 * 12000, TradeType: "futures", ExchangeFee: 4, PnLGross: true}, 4999, tradeReferenceSignalMark)
	futClose := withRef(Trade{Timestamp: attrAt(1), Symbol: "ES", PositionID: "f1", Side: "sell", Quantity: 2, Price: 5010, Value: 2 * 50 * 5010, TradeType: "futures", ExchangeFee: 4, PnLGross: true, IsClose: true, RealizedPnL: 1000}, 5011, tradeReferenceSignalMark)
	s.trade("ts-fut", futOpen)
	s.trade("ts-fut", futClose)
	s.diag(attrDiag("ts-fut", "f1", "ES", "long", attrAt(0), attrAt(1), "signal", "trending_up", 5020))

	spotOpen := attrOpen("BTC/USDT", "s1", attrAt(0), "buy", 0.5, 1000, 0.5)
	spotOpen.TradeType = "spot"
	spotOpen.Value = 0.5*1000 + 0.5
	spotClose := attrClose("BTC/USDT", "s1", attrAt(1), "sell", 0.5, 1100, 0.5, 50)
	spotClose.TradeType = "spot"
	spotClose.Value = 0.5*1100 - 0.5
	s.trade("spot-a", spotOpen)
	s.trade("spot-a", spotClose)
	s.diag(attrDiag("spot-a", "s1", "BTC/USDT", "long", attrAt(0), attrAt(1), "signal", "", 1200))

	s.trade("okx-a", attrOpen("BTC", "o1", attrAt(0), "buy", 1, 1000, 0.5))
	s.trade("okx-a", attrClose("BTC", "o1", attrAt(1), "sell", 1, 990, 0.5, -10))
	s.diag(attrDiag("okx-a", "o1", "BTC", "long", attrAt(0), attrAt(1), "stop_loss", "ranging", 1001))

	s.trade("hl-a", attrFunding("ETH", "", attrAt(3), 0.07))
	s.trade("hl-a", Trade{Timestamp: attrAt(3), Symbol: "ETH", PositionID: "quote_fee_correction", Side: quoteFeeAdjustmentType, TradeType: quoteFeeAdjustmentType, ExchangeFee: 0.03, PnLGross: true})
}

func TestTradeAttributionIntegration(t *testing.T) {
	t.Run("MigrationIsIdempotentAndLegacyFilesStayReadable", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "legacy.db")
		db, err := OpenStateDB(path)
		if err != nil {
			t.Fatal(err)
		}
		db.Close()
		raw, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		for _, col := range tradeAttributionColumnNames {
			if _, err := raw.Exec("ALTER TABLE trades DROP COLUMN " + col); err != nil {
				t.Fatalf("drop %s: %v", col, err)
			}
		}
		legacyRows := []string{
			`INSERT INTO trades (strategy_id, timestamp, symbol, position_id, side, quantity, price, value, trade_type, details, exchange_fee, is_close, realized_pnl, pnl_gross, manual) VALUES ('hl-a', '2026-11-01T00:00:00Z', 'ETH', 'p1', 'buy', 2, 100, 200, 'perps', 'open', 0.1, 0, 0, 1, 0)`,
			`INSERT INTO trades (strategy_id, timestamp, symbol, position_id, side, quantity, price, value, trade_type, details, exchange_fee, is_close, realized_pnl, pnl_gross, manual) VALUES ('hl-a', '2026-11-01T01:00:00Z', 'ETH', 'p1', 'funding', 0, 0, 0, 'funding', 'funding', 0, 0, 0.25, 1, 0)`,
			`INSERT INTO trades (strategy_id, timestamp, symbol, position_id, side, quantity, price, value, trade_type, details, exchange_fee, is_close, realized_pnl, pnl_gross, manual) VALUES ('hl-a', '2026-11-01T02:00:00Z', 'ETH', 'p1', 'sell', 2, 110, 220, 'perps', 'close', 0.11, 1, 20, 1, 0)`,
			`INSERT INTO trade_diagnostics (strategy_id, position_id, symbol, side, timeframe, regime_at_open, close_reason, entry_price, exit_price, quantity, realized_pnl, entry_atr, opened_at, closed_at, metrics_status) VALUES ('hl-a', 'p1', 'ETH', 'long', '1h', 'ranging', 'signal', 100, 110, 2, 19.89, 0, '2026-11-01T00:00:00Z', '2026-11-01T02:00:00Z', 'ok')`,
		}
		for _, q := range legacyRows {
			if _, err := raw.Exec(q); err != nil {
				t.Fatalf("seed legacy row: %v", err)
			}
		}
		dump := func() string {
			rows, err := raw.Query(`SELECT rowid, strategy_id, timestamp, symbol, position_id, side, quantity, price, value, trade_type, details, exchange_fee, is_close, realized_pnl, pnl_gross FROM trades ORDER BY rowid`)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			var buf bytes.Buffer
			cols, _ := rows.Columns()
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			for rows.Next() {
				if err := rows.Scan(ptrs...); err != nil {
					t.Fatal(err)
				}
				fmt.Fprintf(&buf, "%v\n", vals)
			}
			return buf.String()
		}
		before := dump()
		raw.Close()

		ro, err := openStateDBReadOnly(path)
		if err != nil {
			t.Fatal(err)
		}
		recent, err := ro.RecentTradesForStrategy("hl-a", 10)
		if err != nil || len(recent) != 3 {
			t.Fatalf("legacy read-only recent trades = %d, %v", len(recent), err)
		}
		reads, _, err := ro.ReadAttributionFiles("")
		if err != nil || len(reads[0].Trades) != 3 || reads[0].Trades[0].ReferencePrice != nil {
			t.Fatalf("legacy read-only attribution read: %v", err)
		}
		ev, err := ro.ReadPositionEvidence("hl-a", "p1")
		if err != nil {
			t.Fatal(err)
		}
		fpBefore, err := tradeReviewSourceFingerprint(ev)
		if err != nil {
			t.Fatal(err)
		}
		block := computeTradeAttribution("paper", reads, nil, attributionOptions{})
		if len(block.Positions) != 1 || math.Abs(block.Positions[0].Net-(20-0.21+0.25)) > 1e-9 {
			t.Fatalf("legacy file attribution: %+v", block.Positions)
		}
		ro.Close()

		for i := 0; i < 2; i++ {
			db, err := OpenStateDB(path)
			if err != nil {
				t.Fatalf("migrate open %d: %v", i, err)
			}
			for _, col := range tradeAttributionColumnNames {
				has, err := db.tableHasColumn("trades", col)
				if err != nil || !has {
					t.Fatalf("open %d: column %s missing (%v)", i, col, err)
				}
			}
			ev, err := db.ReadPositionEvidence("hl-a", "p1")
			if err != nil {
				t.Fatal(err)
			}
			fp, err := tradeReviewSourceFingerprint(ev)
			if err != nil || fp != fpBefore {
				t.Fatalf("open %d: trade-review evidence fingerprint changed (%v)", i, err)
			}
			db.Close()
		}
		raw, err = sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		if after := dump(); after != before {
			t.Fatalf("migration changed legacy rows:\nbefore %s\nafter  %s", before, after)
		}
		var nulls int
		if err := raw.QueryRow(`SELECT COUNT(*) FROM trades WHERE reference_price IS NULL AND reference_source = '' AND reference_order_binding = '' AND open_strategy = '' AND entry_style = ''`).Scan(&nulls); err != nil || nulls != 3 {
			t.Fatalf("legacy rows carry %d empty attribution stamps (%v), want 3", nulls, err)
		}
		raw.Close()

		db, err = OpenStateDB(path)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		store := singleFileStore(db)
		stamped := withRef(attrOpen("ETH", "p2", attrAt(5), "buy", 1, 101, 0.1), 100.9, tradeReferenceSignalMark)
		stamped.OpenStrategy, stamped.EntryStyle = "momentum", "trend"
		if err := store.InsertTrade("hl-a", stamped); err != nil {
			t.Fatal(err)
		}
		state := NewAppState()
		s := NewStrategyState(attrConfigs()[0])
		state.Strategies[s.ID] = s
		full := withRef(attrOpen("ETH", "p3", attrAt(6), "buy", 1, 102, 0.1), 101.5, tradeReferencePaperSignal)
		full.OpenStrategy, full.EntryStyle = "momentum", "trend"
		s.TradeHistory = append(s.TradeHistory, full)
		if err := db.SaveState(state); err != nil {
			t.Fatal(err)
		}
		atomic := withRef(attrClose("ETH", "p3", attrAt(7), "sell", 1, 103, 0.1, 1), 103.2, tradeReferencePaperSignal)
		s.TradeHistory = append(s.TradeHistory, atomic)
		for i := 0; i < 2; i++ {
			if err := store.SaveStrategyBook(s); err != nil {
				t.Fatalf("atomic save %d: %v", i, err)
			}
		}
		got, err := db.RecentTradesForStrategy("hl-a", 10)
		if err != nil {
			t.Fatal(err)
		}
		byPos := map[string][]Trade{}
		for _, tr := range got {
			byPos[tr.PositionID] = append(byPos[tr.PositionID], tr)
		}
		if len(byPos["p3"]) != 2 {
			t.Fatalf("atomic save retry duplicated or lost rows: %d", len(byPos["p3"]))
		}
		for _, want := range []Trade{stamped, full, atomic} {
			found := false
			for _, tr := range got {
				if tr.PositionID != want.PositionID || tr.IsClose != want.IsClose {
					continue
				}
				found = true
				if tr.ReferencePrice == nil || *tr.ReferencePrice != *want.ReferencePrice || tr.ReferenceSource != want.ReferenceSource ||
					tr.ReferenceOrderBinding != want.ReferenceOrderBinding || tr.OpenStrategy != want.OpenStrategy || tr.EntryStyle != want.EntryStyle {
					t.Fatalf("stamp lost through save: got %+v want %+v", tr, want)
				}
			}
			if !found {
				t.Fatalf("row %s close=%v missing", want.PositionID, want.IsClose)
			}
		}
	})

	t.Run("PaperDispatchStampsModeledBenchmarkAndStableEntryStyle", func(t *testing.T) {
		store := singleFileStore(openTestDB(t))
		useTradeRecorderForTest(t, store)
		useHLLotMetadataForTest(t, map[string]int{"ETH": 4})
		catalog := attrCatalog(t, `{"id":"momentum","kind":"open","platforms":["spot","futures"],"style":"trend"},{"id":"rsi","kind":"open","platforms":["futures"],"style":"mean_reversion"}`)
		reg, warns := useEntryStylesForTest(t, func() (*openStrategyCatalog, error) { return catalog, nil })
		commitEntryStylesForTest(t, reg)
		sc := StrategyConfig{ID: "hl-p", Type: "perps", Platform: "hyperliquid", Symbol: "ETH", Capital: 1000, Leverage: 1, Direction: DirectionLong,
			Args: []string{"momentum", "ETH", "1h", "--mode=paper"}}
		cfg := &Config{Strategies: []StrategyConfig{sc}}
		s := NewStrategyState(sc)
		decision := 2000.0
		trades, _ := executeHyperliquidResult(sc, s, &HyperliquidResult{Symbol: "ETH", Signal: 1, Price: decision}, nil, "BUY", decision, nil, cfg, HurstGateDecision{}, attrLogger(sc.ID))
		if trades != 1 {
			t.Fatalf("paper open booked %d trades", trades)
		}
		rows, err := store.RecentTradesForStrategy(sc.ID, 10)
		if err != nil || len(rows) != 1 {
			t.Fatalf("persisted rows = %d, %v", len(rows), err)
		}
		open := rows[0]
		if open.ReferencePrice == nil || *open.ReferencePrice != decision || open.ReferenceSource != tradeReferencePaperSignal {
			t.Fatalf("paper open reference = %v %q", open.ReferencePrice, open.ReferenceSource)
		}
		if want := ApplyAdverseSlippage(decision, true); math.Abs(open.Price-want) > 1e-9 || open.Price == decision {
			t.Fatalf("paper fill %.6f, want the modeled %.6f", open.Price, want)
		}
		if open.OpenStrategy != "momentum" || open.EntryStyle != "trend" || open.ReferenceOrderBinding != tradeReferenceBinding(open) {
			t.Fatalf("open stamps = %q %q %q", open.OpenStrategy, open.EntryStyle, open.ReferenceOrderBinding)
		}

		failing := errors.New("catalog subprocess failed")
		reg.fetch = func() (*openStrategyCatalog, error) { return nil, failing }
		failed := commitEntryStylesForTest(t, reg)
		if warns.count() != 1 {
			t.Fatalf("failed refresh logged %d warnings, want 1", warns.count())
		}
		sc2 := sc
		sc2.ID = "hl-q"
		s2 := NewStrategyState(sc2)
		if n, _ := executeHyperliquidResult(sc2, s2, &HyperliquidResult{Symbol: "ETH", Signal: 1, Price: decision}, nil, "BUY", decision, nil, cfg, HurstGateDecision{}, attrLogger(sc2.ID)); n != 1 {
			t.Fatalf("second open booked %d", n)
		}
		rows2, _ := store.RecentTradesForStrategy(sc2.ID, 10)
		if len(rows2) != 1 || rows2[0].EntryStyle != "" || rows2[0].OpenStrategy != "momentum" {
			t.Fatalf("failed-refresh generation stamped %+v", rows2)
		}

		reg.fetch = func() (*openStrategyCatalog, error) {
			return attrCatalog(t, `{"id":"momentum","kind":"open","platforms":["futures"],"style":"other"}`), nil
		}
		older := reg.prepare()
		if older.generation <= failed.generation {
			t.Fatalf("generation did not advance: %d -> %d", failed.generation, older.generation)
		}
		if got := reg.styleFor(sc); got != "" {
			t.Fatalf("a candidate that was not committed changed the active style to %q", got)
		}
		reg.fetch = func() (*openStrategyCatalog, error) { return catalog, nil }
		commitEntryStylesForTest(t, reg)
		if reg.commit(older) {
			t.Fatalf("commit for a superseded generation was accepted")
		}
		if got := reg.styleFor(sc); got != "trend" {
			t.Fatalf("an older candidate replaced the newer snapshot: style %q", got)
		}

		mfe := ApplyAdverseSlippage(decision, true) * 1.05
		s.Positions["ETH"].EntryATR = 20
		if n, _ := executeHyperliquidResult(sc, s, &HyperliquidResult{Symbol: "ETH", Signal: -1, Price: 2100}, nil, "SELL", 2100, nil, cfg, HurstGateDecision{}, attrLogger(sc.ID)); n != 1 {
			t.Fatalf("paper close booked %d", n)
		}
		all, _ := store.RecentTradesForStrategy(sc.ID, 10)
		var closeRow Trade
		for _, tr := range all {
			if tr.IsClose {
				closeRow = tr
			}
		}
		if closeRow.ReferencePrice == nil || *closeRow.ReferencePrice != 2100 || closeRow.Price != ApplyAdverseSlippage(2100, false) {
			t.Fatalf("paper close reference %+v", closeRow)
		}
		d := attrDiag(sc.ID, open.PositionID, "ETH", "long", open.Timestamp, closeRow.Timestamp, "signal", "trending_up", mfe)
		attrSeeder{t: t, store: store}.diag(d)
		ss := newAttrServer(t, store, []StrategyConfig{sc, sc2})
		resp := attrFetch(t, ss, "/api/attribution?partition=paper&group_by=entry_style")
		if len(resp.Blocks) != 1 || len(resp.Blocks[0].Positions) != 1 {
			t.Fatalf("dashboard attribution blocks: %+v", resp.Blocks)
		}
		p := resp.Blocks[0].Positions[0]
		assertPositionIdentity(t, p)
		wantSlip := (open.Price-decision)*open.Quantity + (2100-closeRow.Price)*closeRow.Quantity
		attrNear(t, "modeled slippage", p.Slippage.Value, wantSlip)
		if p.Slippage.Basis != "modeled" || p.EntryStyle != "trend" || p.EntryBenchmark != "open_reference" {
			t.Fatalf("position basis %q style %q bench %q", p.Slippage.Basis, p.EntryStyle, p.EntryBenchmark)
		}
		if len(resp.Blocks[0].Groups) != 1 || resp.Blocks[0].Groups[0].Key != "trend" {
			t.Fatalf("entry-style groups %+v", resp.Blocks[0].Groups)
		}
	})

	t.Run("LiveDispatchUsesDecisionMarkAndVenueFill", func(t *testing.T) {
		store := singleFileStore(openTestDB(t))
		useTradeRecorderForTest(t, store)
		styles := attrCatalog(t, `{"id":"momentum","kind":"open","platforms":["futures"],"style":"trend"}`)
		reg, _ := useEntryStylesForTest(t, func() (*openStrategyCatalog, error) { return styles, nil })
		commitEntryStylesForTest(t, reg)
		sc := StrategyConfig{ID: "hl-live", Type: "perps", Platform: "hyperliquid", Symbol: "ETH", Capital: 1000, Leverage: 1, Direction: DirectionBoth,
			Args: []string{"momentum", "ETH", "1h", "--mode=live"}}
		cfg := &Config{Strategies: []StrategyConfig{sc}}
		s := NewStrategyState(sc)
		fill := func(px, sz float64, oid int64) *HyperliquidExecuteResult {
			return &HyperliquidExecuteResult{OrderOutcome: "filled", Execution: &HyperliquidExecution{Action: "buy", Symbol: "ETH", Size: sz, Fill: &HyperliquidFill{AvgPx: px, TotalSz: sz, OID: oid, Fee: 0.2}}}
		}
		if n, _ := executeHyperliquidResult(sc, s, &HyperliquidResult{Symbol: "ETH", Signal: -1, Price: 2000}, fill(1999, 0.5, 11), "SELL", 2000, nil, cfg, HurstGateDecision{}, attrLogger(sc.ID)); n != 1 {
			t.Fatalf("live short open booked %d", n)
		}
		if n, _ := executeHyperliquidResult(sc, s, &HyperliquidResult{Symbol: "ETH", Signal: 1, Price: 1950}, fill(1951, 1.0, 12), "BUY", 1950, nil, cfg, HurstGateDecision{}, attrLogger(sc.ID)); n != 2 {
			t.Fatalf("live flip booked %d", n)
		}
		rows, _ := store.RecentTradesForStrategy(sc.ID, 10)
		if len(rows) != 3 {
			t.Fatalf("live rows = %d", len(rows))
		}
		for _, tr := range rows {
			if tr.ReferenceSource != tradeReferenceSignalMark || tr.ReferencePrice == nil {
				t.Fatalf("live row without a decision mark: %+v", tr)
			}
			wantRef, wantFill := 1950.0, 1951.0
			if tr.ExchangeOrderID == "11" {
				wantRef, wantFill = 2000, 1999
			}
			if *tr.ReferencePrice != wantRef || tr.Price != wantFill {
				t.Fatalf("row %s ref %.2f fill %.2f, want %.2f %.2f", tr.ExchangeOrderID, *tr.ReferencePrice, tr.Price, wantRef, wantFill)
			}
			if !tr.IsClose && (tr.OpenStrategy != "momentum" || tr.EntryStyle != "trend") {
				t.Fatalf("live open classification %+v", tr)
			}
		}

		before := len(s.TradeHistory)
		if !recordPerpsStopLossClose(s, "ETH", 1900, "stop_loss", attrLogger(sc.ID)) {
			t.Fatalf("protective close was not booked")
		}
		if got := s.TradeHistory[len(s.TradeHistory)-1]; len(s.TradeHistory) != before+1 || got.ReferencePrice != nil || got.ReferenceSource != "" {
			t.Fatalf("a trigger-only protective fill gained a reference: %+v", got)
		}

		s.recoveringEntry = true
		if n, _ := executeHyperliquidResult(sc, s, &HyperliquidResult{Symbol: "ETH", Signal: 1, Price: 1901}, fill(1901, 0.5, 13), "BUY", 1901, nil, cfg, HurstGateDecision{}, attrLogger(sc.ID)); n != 1 {
			t.Fatalf("recovered open booked %d", n)
		}
		s.recoveringEntry = false
		rec := s.TradeHistory[len(s.TradeHistory)-1]
		if rec.ReferencePrice != nil || rec.ReferenceSource != "" || rec.OpenStrategy != "" || rec.EntryStyle != "" {
			t.Fatalf("an unproven recovery borrowed a benchmark or a later config: %+v", rec)
		}
		if s.Positions["ETH"] == nil || s.Positions["ETH"].Quantity != 0.5 {
			t.Fatalf("recovery booking changed the book contract: %+v", s.Positions["ETH"])
		}
	})

	t.Run("ReconcilesPositionsAndGroupsToBookedNet", func(t *testing.T) {
		store := singleFileStore(openTestDB(t))
		seedAttributionLedger(t, store)
		ss := newAttrServer(t, store, attrConfigs())
		resp := attrFetch(t, ss, "/api/attribution?partition=paper")
		if resp.ContractVersion != attributionContractVersion || resp.GroupBy != attributionGroupStrategy || len(resp.Blocks) != 1 {
			t.Fatalf("response envelope %+v", resp)
		}
		b := resp.Blocks[0]
		pos := attrPositions(b)
		for _, p := range b.Positions {
			assertPositionIdentity(t, p)
		}
		for _, g := range append(b.Groups, b.Total) {
			assertGroupIdentity(t, g)
		}

		g1 := pos["hl-a/g1"]
		if math.Abs(g1.Net-(20-0.21+0.5-0.2)) > 1e-9 {
			t.Fatalf("g1 net %.10f", g1.Net)
		}
		attrNear(t, "g1 slippage", g1.Slippage.Value, 0.2+0.4)
		attrNear(t, "g1 fees", g1.Fees.Value, 0.21)
		attrNear(t, "g1 funding", g1.Funding.Value, 0.5)
		attrNear(t, "g1 entry", g1.Entry.Value, 2*(112-99.9))
		attrNear(t, "g1 exit", g1.Exit.Value, 20+0.6-2*(112-99.9))
		if math.Abs(g1.Unsplit-(-0.2)) > 1e-9 || g1.Slippage.Basis != "measured" {
			t.Fatalf("g1 unsplit %.10f basis %q reasons %v", g1.Unsplit, g1.Slippage.Basis, g1.UnsplitReasons)
		}

		g2 := pos["hl-a/g2"]
		if g2.Fees.Value != nil || g2.Slippage.Value != nil || g2.Entry.Value != nil || g2.Exit.Value != nil || g2.Fees.Reason != attributionReasonLegacy {
			t.Fatalf("legacy split fields are not null: %+v", g2)
		}
		if math.Abs(g2.Net-(-0.05+4.9)) > 1e-9 {
			t.Fatalf("legacy net counted %.10f", g2.Net)
		}

		f1 := pos["ts-fut/f1"]
		attrNear(t, "futures slippage", f1.Slippage.Value, 200)
		attrNear(t, "futures entry", f1.Entry.Value, 100*(5020-4999))
		if f1.Funding.Basis != attributionReasonNotApplicable || f1.Funding.Value == nil || *f1.Funding.Value != 0 {
			t.Fatalf("futures funding %+v", f1.Funding)
		}

		g4 := pos["hl-a/g4"]
		if g4.Entry.Reason != attributionReasonExposure || g4.Slippage.Reason != attributionReasonRefMissing || g4.Funding.Reason != attributionReasonNoObservation {
			t.Fatalf("scale-in position reasons %+v", g4)
		}
		if pos["hl-a/g5"].Slippage.Reason != attributionReasonRefRebound {
			t.Fatalf("changed fill kept its slippage: %+v", pos["hl-a/g5"].Slippage)
		}
		g6 := pos["hl-a/g6"]
		if g6.Slippage.Reason != attributionReasonModeledRecon || g6.Fees.Basis != "provisional" {
			t.Fatalf("modeled close or provisional fee not flagged: %+v", g6)
		}
		g7 := pos["hl-a/g7"]
		if g7.Entry.Reason != attributionReasonCandles || g7.Slippage.Basis != "modeled" {
			t.Fatalf("missing candle evidence: %+v", g7)
		}
		attrNear(t, "short modeled slippage", g7.Slippage.Value, (100.1-100)+(98-97.9))
		if pos["spot-a/s1"].Funding.Basis != attributionReasonNotApplicable {
			t.Fatalf("spot funding is not structurally zero: %+v", pos["spot-a/s1"].Funding)
		}
		attrNear(t, "spot entry on fee-inclusive values", pos["spot-a/s1"].Entry.Value, 0.5*(1200-1000))
		if pos["okx-a/o1"].Funding.Reason != attributionReasonNotBooked || pos["okx-a/o1"].Funding.Value != nil {
			t.Fatalf("okx funding %+v", pos["okx-a/o1"].Funding)
		}

		var hlA attributionGroup
		for _, g := range b.Groups {
			if g.Key == "hl-a" {
				hlA = g
			}
		}
		if hlA.Positions != 6 || hlA.Slippage.Value != nil || hlA.Slippage.Reason != attributionReasonCoverage || hlA.Fees.Value != nil || hlA.Funding.Covered != 1 {
			t.Fatalf("mixed coverage group %+v", hlA)
		}
		if !hlA.LowSample || hlA.MinSample != diagDefaultMinTrades || hlA.Wins+hlA.Losses+hlA.BreakEven != hlA.Positions {
			t.Fatalf("sample status %+v", hlA)
		}
		if !b.FundingIncomplete {
			t.Fatalf("booked funding without coverage proof is not marked incomplete")
		}
		var line attributionStrategyLine
		for _, l := range b.StrategyLines {
			if l.StrategyID == "hl-a" {
				line = l
			}
		}
		if math.Abs(line.UnattachedFunding-0.07) > 1e-12 || math.Abs(line.FeeCorrections-(-0.03)) > 1e-12 {
			t.Fatalf("strategy lines %+v", b.StrategyLines)
		}
		for _, choice := range []string{attributionGroupExitReason, attributionGroupRegime, attributionGroupEntryStyle, attributionGroupStrategy} {
			r := attrFetch(t, ss, "/api/attribution?partition=paper&group_by="+choice)
			keys := []string{}
			n := 0
			for _, g := range r.Blocks[0].Groups {
				assertGroupIdentity(t, g)
				keys = append(keys, g.Key)
				n += g.Positions
			}
			if !sort.StringsAreSorted(keys) || n != len(b.Positions) {
				t.Fatalf("group_by=%s keys %v cover %d of %d", choice, keys, n, len(b.Positions))
			}
		}
	})

	t.Run("SpotAndFuturesDispatchSplitWithProducerValues", func(t *testing.T) {
		store := singleFileStore(openTestDB(t))
		useTradeRecorderForTest(t, store)
		styles := attrCatalog(t, `{"id":"momentum","kind":"open","platforms":["spot","futures"],"style":"trend"}`)
		reg, _ := useEntryStylesForTest(t, func() (*openStrategyCatalog, error) { return styles, nil })
		commitEntryStylesForTest(t, reg)
		seeder := attrSeeder{t: t, store: store}

		spot := StrategyConfig{ID: "spot-p", Type: "spot", Platform: "binanceus", Symbol: "BTC/USDT", Capital: 1000,
			Args: []string{"momentum", "BTC/USDT", "1h", "--mode=paper"}}
		fut := StrategyConfig{ID: "ts-p", Type: "futures", Platform: "topstep", Symbol: "ES", Capital: 30000, FuturesConfig: &FuturesConfig{FeePerContract: 2},
			Args: []string{"momentum", "ES", "1h", "--mode=paper"}}
		cfg := &Config{Strategies: []StrategyConfig{spot, fut}}

		ss := NewStrategyState(spot)
		if n, _ := executeSpotResult(spot, ss, nil, &SpotResult{Symbol: "BTC/USDT", Signal: 1, Price: 1000}, "BUY", 1000, nil, cfg, HurstGateDecision{}, attrLogger(spot.ID)); n != 1 {
			t.Fatalf("spot paper open booked %d", n)
		}
		if n, _ := executeSpotResult(spot, ss, nil, &SpotResult{Symbol: "BTC/USDT", Signal: -1, Price: 1100}, "SELL", 1100, nil, cfg, HurstGateDecision{}, attrLogger(spot.ID)); n != 1 {
			t.Fatalf("spot paper close booked %d", n)
		}
		spotRows, _ := store.RecentTradesForStrategy(spot.ID, 10)
		if len(spotRows) != 2 {
			t.Fatalf("spot rows = %d", len(spotRows))
		}
		var spotOpen, spotClose Trade
		for _, tr := range spotRows {
			if tr.IsClose {
				spotClose = tr
			} else {
				spotOpen = tr
			}
		}
		if spotOpen.ExchangeFee <= 0 || spotClose.ExchangeFee <= 0 || attributionClose(spotOpen.Value, spotOpen.Quantity*spotOpen.Price) || attributionClose(spotClose.Value, spotClose.Quantity*spotClose.Price) {
			t.Fatalf("spot producer rows lost their fee-inclusive values: open %+v close %+v", spotOpen, spotClose)
		}
		seeder.diag(attrDiag(spot.ID, spotOpen.PositionID, "BTC/USDT", "long", spotOpen.Timestamp, spotClose.Timestamp, "signal", "trending_up", 1200))

		fs := NewStrategyState(fut)
		spec := ContractSpec{Multiplier: 50, Margin: 12000}
		if n, _ := executeTopStepResult(fut, fs, nil, &TopStepResult{Symbol: "ES", Signal: 1, Price: 5000, ContractSpec: spec}, nil, "BUY", 5000, nil, cfg, HurstGateDecision{}, attrLogger(fut.ID)); n != 1 {
			t.Fatalf("topstep paper open booked %d", n)
		}
		if n, _ := executeTopStepResult(fut, fs, nil, &TopStepResult{StrategyDecisionFields: StrategyDecisionFields{CloseFraction: 1}, Symbol: "ES", Signal: -1, Price: 5010, ContractSpec: spec}, nil, "SELL", 5010, nil, cfg, HurstGateDecision{}, attrLogger(fut.ID)); n != 1 {
			t.Fatalf("topstep paper close booked %d", n)
		}
		futRows, _ := store.RecentTradesForStrategy(fut.ID, 10)
		if len(futRows) != 2 {
			t.Fatalf("futures rows = %d", len(futRows))
		}
		var futOpen, futClose Trade
		for _, tr := range futRows {
			if tr.IsClose {
				futClose = tr
			} else {
				futOpen = tr
			}
		}
		if futOpen.Quantity != 2 || attributionClose(futOpen.Value, futOpen.Quantity*50*futOpen.Price) || !attributionClose(futClose.Value, futClose.Quantity*50*futClose.Price) {
			t.Fatalf("futures producer rows changed shape: open %+v close %+v", futOpen, futClose)
		}
		seeder.diag(attrDiag(fut.ID, futOpen.PositionID, "ES", "long", futOpen.Timestamp, futClose.Timestamp, "signal", "trending_up", 5030))

		mixOpen := withRef(Trade{Timestamp: attrAt(0), Symbol: "ES", PositionID: "f-mix", Side: "buy", Quantity: 2, Price: 5000, Value: 2 * 12000, TradeType: "futures", ExchangeFee: 4, PnLGross: true}, 5000, tradeReferencePaperSignal)
		mixClose1 := withRef(Trade{Timestamp: attrAt(1), Symbol: "ES", PositionID: "f-mix", Side: "sell", Quantity: 1, Price: 5010, Value: 1 * 50 * 5010, TradeType: "futures", ExchangeFee: 2, PnLGross: true, IsClose: true, RealizedPnL: 500}, 5010, tradeReferencePaperSignal)
		mixClose2 := withRef(Trade{Timestamp: attrAt(2), Symbol: "ES", PositionID: "f-mix", Side: "sell", Quantity: 1, Price: 5020, Value: 1 * 20 * 5020, TradeType: "futures", ExchangeFee: 2, PnLGross: true, IsClose: true, RealizedPnL: 1000}, 5020, tradeReferencePaperSignal)
		seeder.trade(fut.ID, mixOpen)
		seeder.trade(fut.ID, mixClose1)
		seeder.trade(fut.ID, mixClose2)
		seeder.diag(attrDiag(fut.ID, "f-mix", "ES", "long", attrAt(0), attrAt(2), "signal", "trending_up", 5030))

		resp := attrFetch(t, newAttrServer(t, store, []StrategyConfig{spot, fut}), "/api/attribution?partition=paper")
		if len(resp.Blocks) != 1 {
			t.Fatalf("blocks %+v", resp.Blocks)
		}
		pos := attrPositions(resp.Blocks[0])
		for _, p := range resp.Blocks[0].Positions {
			assertPositionIdentity(t, p)
		}
		for _, g := range append(resp.Blocks[0].Groups, resp.Blocks[0].Total) {
			assertGroupIdentity(t, g)
		}

		sp := pos[spot.ID+"/"+spotOpen.PositionID]
		if sp.Slippage.Basis != "modeled" || sp.Entry.Value == nil || sp.Exit.Value == nil || sp.EntryBenchmark != "open_reference" {
			t.Fatalf("spot position was not split: %+v", sp)
		}
		q := spotOpen.Quantity
		attrNear(t, "spot slippage", sp.Slippage.Value, (spotOpen.Price-1000)*q+(1100-spotClose.Price)*q)
		attrNear(t, "spot entry", sp.Entry.Value, q*(1200-1000))
		if math.Abs(sp.Net-(tradeLedgerDelta(spotOpen)+tradeLedgerDelta(spotClose))) > 1e-9 {
			t.Fatalf("spot net %.10f does not equal the booked ledger", sp.Net)
		}

		fp := pos[fut.ID+"/"+futOpen.PositionID]
		if fp.Slippage.Basis != "modeled" || fp.Entry.Value == nil || fp.Exit.Value == nil {
			t.Fatalf("futures position was not split: %+v", fp)
		}
		econ := futOpen.Quantity * 50
		attrNear(t, "futures slippage", fp.Slippage.Value, (futOpen.Price-5000)*econ+(5010-futClose.Price)*econ)
		attrNear(t, "futures entry", fp.Entry.Value, econ*(5030-5000))
		if math.Abs(fp.Net-(tradeLedgerDelta(futOpen)+tradeLedgerDelta(futClose))) > 1e-9 {
			t.Fatalf("futures net %.10f does not equal the booked ledger", fp.Net)
		}

		mix := pos[fut.ID+"/f-mix"]
		if mix.Slippage.Reason != attributionReasonUnits || mix.Entry.Reason != attributionReasonUnits || mix.Slippage.Value != nil {
			t.Fatalf("closes with two multipliers were split: %+v", mix)
		}
	})

	t.Run("SinceBoundReadsOnlyWindowPositionsAndMatchesFullRead", func(t *testing.T) {
		store := singleFileStore(openTestDB(t))
		seedAttributionLedger(t, store)
		s := attrSeeder{t: t, store: store}
		s.trade("hl-a", attrOpen("ETH", "", attrAt(9.7), "buy", 1, 100, 0))
		s.diag(TradeDiagnosticsRow{StrategyID: "hl-a", Symbol: "ETH", Side: "long", OpenedAt: attrAt(9.6), ClosedAt: attrAt(9.8), CloseReason: "signal"})
		cfgs := attrConfigs()
		part := RiskPartition{Scope: ScopePaper}
		ids := []string{}
		for _, sc := range strategiesInPartition(cfgs, part) {
			ids = append(ids, sc.ID)
		}
		full, err := store.ReadAttributionPartition(part, ids, time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		writers := attributionFundingWriters(cfgs)
		for _, since := range []time.Time{attrAt(0.5), attrAt(1), attrAt(2).Add(500 * time.Millisecond), attrAt(5.5), attrAt(9.5), attrAt(12), attrAt(100)} {
			bounded, err := store.ReadAttributionPartition(part, ids, since)
			if err != nil {
				t.Fatalf("since %s: %v", since, err)
			}
			opts := attributionOptions{GroupBy: attributionGroupStrategy, Since: since, FundingWriters: writers}
			want, _ := json.Marshal(computeTradeAttribution("paper", []*attributionFileRead{full}, nil, opts))
			got, _ := json.Marshal(computeTradeAttribution("paper", []*attributionFileRead{bounded}, nil, opts))
			if !bytes.Equal(want, got) {
				t.Fatalf("since %s: bounded read changed the result:\nfull    %s\nbounded %s", since, want, got)
			}
			if since.After(attrAt(1)) && len(bounded.Trades) >= len(full.Trades) {
				t.Fatalf("since %s: bounded read loaded %d of %d trade rows", since, len(bounded.Trades), len(full.Trades))
			}
		}
		late, err := store.ReadAttributionPartition(part, ids, attrAt(9.5))
		if err != nil {
			t.Fatal(err)
		}
		loaded := map[string]int{}
		for _, tr := range late.Trades {
			loaded[tr.StrategyID+"/"+tr.PositionID]++
		}
		if loaded["hl-a/g1"] != 4 || loaded["hl-a/g2"] != 0 || loaded["hl-a/g6"] != 2 || loaded["hl-a/g7"] != 2 || loaded["ts-fut/f1"] != 0 || loaded["hl-a/"] != 1 {
			t.Fatalf("since-bounded read loaded %v", loaded)
		}
		emptyDiag := 0
		for _, d := range late.Diagnostics {
			if d.PositionID == "" {
				emptyDiag++
			}
			if d.PositionID == "g2" {
				t.Fatalf("since-bounded read loaded an out-of-window diagnostics row: %+v", d)
			}
		}
		if emptyDiag != 1 {
			t.Fatalf("since-bounded read loaded %d diagnostics rows without a position id, want 1", emptyDiag)
		}
	})

	t.Run("RobinhoodFullSellOfADifferentSizeIsAClosedPosition", func(t *testing.T) {
		store := singleFileStore(openTestDB(t))
		useTradeRecorderForTest(t, store)
		styles := attrCatalog(t, `{"id":"momentum","kind":"open","platforms":["spot"],"style":"trend"}`)
		reg, _ := useEntryStylesForTest(t, func() (*openStrategyCatalog, error) { return styles, nil })
		commitEntryStylesForTest(t, reg)
		seeder := attrSeeder{t: t, store: store}
		mk := func(id string) (StrategyConfig, *StrategyState) {
			sc := StrategyConfig{ID: id, Type: "spot", Platform: "robinhood", Symbol: "BTC", Capital: 100000,
				Args: []string{"momentum", "BTC", "1h", "--mode=live"}}
			return sc, NewStrategyState(sc)
		}
		book := func(sc StrategyConfig, s *StrategyState, signal int, px, fillQty, closeFraction, soldQty float64, oid string) {
			t.Helper()
			exec, err := ExecuteSpotSignalWithFillFeeSoldDeferredOpen(s, signal, "BTC", px, fillQty, 0, oid, closeFraction, 1, soldQty, attrLogger(sc.ID))
			if err != nil || exec.TradesExecuted != 1 {
				t.Fatalf("%s %s booked %d (%v)", sc.ID, oid, exec.TradesExecuted, err)
			}
			if pos, ok := s.Positions["BTC"]; ok {
				recordPositionOpen(s, sc, exec.OpenTrade, pos)
			}
		}
		rows := func(id string) (Trade, Trade) {
			t.Helper()
			got, _ := store.RecentTradesForStrategy(id, 10)
			var open, cls Trade
			for _, tr := range got {
				if tr.IsClose {
					cls = tr
				} else {
					open = tr
				}
			}
			if len(got) != 2 {
				t.Fatalf("%s rows = %d", id, len(got))
			}
			return open, cls
		}

		under, us := mk("rh-under")
		book(under, us, 1, 50000, 0.123456789, 0, 0, "u1")
		book(under, us, -1, 51000, 0.12345678, 0, 0.12345678, "u2")
		if _, open := us.Positions["BTC"]; open {
			t.Fatalf("a full sell left a book row")
		}
		uOpen, uClose := rows(under.ID)
		if uOpen.Quantity != 0.123456789 || uClose.Quantity != 0.12345678 {
			t.Fatalf("producer quantities open %.10g close %.10g", uOpen.Quantity, uClose.Quantity)
		}
		seeder.diag(attrDiag(under.ID, uOpen.PositionID, "BTC", "long", uOpen.Timestamp, uClose.Timestamp, "signal", "", 52000))

		over, ovs := mk("rh-over")
		book(over, ovs, 1, 50000, 0.1, 0, 0, "o1")
		book(over, ovs, -1, 51000, 0.10000002, 0, 0.10000002, "o2")
		oOpen, oClose := rows(over.ID)
		seeder.diag(attrDiag(over.ID, oOpen.PositionID, "BTC", "long", oOpen.Timestamp, oClose.Timestamp, "signal", "", 52000))

		part, ps := mk("rh-part")
		book(part, ps, 1, 50000, 0.123456789, 0, 0, "p1")
		book(part, ps, -1, 51000, 0.05, 0.4, 0, "p2")
		if pos := ps.Positions["BTC"]; pos == nil || math.Abs(pos.Quantity-(0.123456789-0.05)) > 1e-12 {
			t.Fatalf("partial sell book %+v", ps.Positions["BTC"])
		}
		if err := store.SaveStrategyBook(ps); err != nil {
			t.Fatal(err)
		}
		pOpen, pClose := rows(part.ID)
		seeder.diag(attrDiag(part.ID, pOpen.PositionID, "BTC", "long", pOpen.Timestamp, pClose.Timestamp, "signal", "", 52000))

		resp := attrFetch(t, newAttrServer(t, store, []StrategyConfig{under, over, part}), "/api/attribution?partition=live")
		if len(resp.Blocks) != 1 {
			t.Fatalf("blocks %+v", resp.Blocks)
		}
		b := resp.Blocks[0]
		pos := attrPositions(b)
		for _, p := range b.Positions {
			assertPositionIdentity(t, p)
		}
		for _, g := range append(b.Groups, b.Total) {
			assertGroupIdentity(t, g)
		}
		if b.Exclusions[attributionExcludeOpen] != 1 || b.Exclusions[attributionExcludeInvalidFills] != 0 || len(b.Positions) != 2 {
			t.Fatalf("exclusions %v positions %d", b.Exclusions, len(b.Positions))
		}
		if _, ok := pos[part.ID+"/"+pOpen.PositionID]; ok {
			t.Fatalf("a partial sell with a book row was attributed")
		}
		for _, k := range []struct {
			id          string
			open, close Trade
		}{{under.ID, uOpen, uClose}, {over.ID, oOpen, oClose}} {
			p, ok := pos[k.id+"/"+k.open.PositionID]
			if !ok {
				t.Fatalf("%s full sell of a different size was not attributed", k.id)
			}
			if math.Abs(p.Net-(tradeLedgerDelta(k.open)+tradeLedgerDelta(k.close))) > 1e-9 {
				t.Fatalf("%s net %.12f does not equal the booked ledger", k.id, p.Net)
			}
			if p.Entry.Reason != attributionReasonExposure || p.Exit.Reason != attributionReasonExposure {
				t.Fatalf("%s entry/exit %+v %+v", k.id, p.Entry, p.Exit)
			}
			found := false
			for _, f := range p.Flags {
				found = found || f == attributionFlagCloseResidue
			}
			if !found {
				t.Fatalf("%s flags %v", k.id, p.Flags)
			}
		}
	})

	t.Run("ExcludesUnprovenPositionsWithOneReasonEach", func(t *testing.T) {
		store := singleFileStore(openTestDB(t))
		s := attrSeeder{t: t, store: store}
		id := "hl-b"
		s.trade(id, attrOpen("ETH", "syn", attrAt(0), "buy", 1, 100, 0))
		s.trade(id, attrClose("ETH", "syn", attrAt(1), "sell", 1, 101, 0, 1))
		s.diag(attrDiag(id, "syn", "ETH", "long", attrAt(0), attrAt(1), "hl_sync_external", "", 101))
		opt := attrOpen("ETH", "opt", attrAt(0), "buy", 1, 10, 0)
		opt.TradeType = "options"
		s.trade(id, opt)
		s.trade(id, attrClose("ETH", "opt", attrAt(1), "sell", 1, 11, 0, 1))
		s.diag(attrDiag(id, "opt", "ETH", "long", attrAt(0), attrAt(1), "signal", "", 11))
		noID := attrOpen("ETH", "", attrAt(0), "buy", 1, 100, 0)
		s.trade(id, noID)
		s.trade(id, attrOpen("ETH", "open", attrAt(0), "buy", 1, 100, 0))
		s.trade(id, attrOpen("ETH", "part", attrAt(0), "buy", 2, 100, 0))
		s.trade(id, attrClose("ETH", "part", attrAt(1), "sell", 1, 101, 0, 1))
		s.trade(id, attrOpen("ETH", "bad", attrAt(0), "buy", 1, 100, 0))
		s.trade(id, attrClose("ETH", "bad", attrAt(1), "sell", 2, 101, 0, 2))
		s.trade(id, attrClose("ETH", "bad", attrAt(1.5), "sell", 0.5, 101, 0, 0.5))
		s.diag(attrDiag(id, "bad", "ETH", "long", attrAt(0), attrAt(1.5), "signal", "", 101))
		s.trade(id, attrOpen("ETH", "nodiag", attrAt(0), "buy", 1, 100, 0))
		s.trade(id, attrClose("ETH", "nodiag", attrAt(1), "sell", 1, 101, 0, 1))
		s.trade(id, attrOpen("ETH", "dup", attrAt(0), "buy", 1, 100, 0))
		s.trade(id, attrClose("ETH", "dup", attrAt(1), "sell", 1, 101, 0, 1))
		s.diag(attrDiag(id, "dup", "ETH", "long", attrAt(0), attrAt(1), "signal", "", 101))
		s.diag(attrDiag(id, "dup", "ETH", "long", attrAt(0), attrAt(1), "signal", "", 101))
		s.diag(attrDiag(id, "diagonly", "ETH", "long", attrAt(0), attrAt(1), "signal", "", 101))
		s.trade(id, attrOpen("ETH", "ok", attrAt(0), "buy", 1, 100, 0))
		s.trade(id, attrClose("ETH", "ok", attrAt(2), "sell", 1, 102, 0, 2))
		s.diag(attrDiag(id, "ok", "ETH", "long", attrAt(0), attrAt(2), "signal", "", 102))
		s.trade(id, attrOpen("ETH", "reuse", attrAt(0), "buy", 1, 100, 0))
		s.trade(id, attrClose("ETH", "reuse", attrAt(1), "sell", 1, 101, 0, 1))
		s.trade(id, attrOpen("ETH", "reuse", attrAt(1.5), "buy", 1, 100, 0))
		s.trade(id, attrClose("ETH", "reuse", attrAt(1.7), "sell", 1, 101, 0, 1))
		s.diag(attrDiag(id, "reuse", "ETH", "long", attrAt(0), attrAt(1.7), "signal", "", 101))
		ss := newAttrServer(t, store, attrConfigs())
		b := attrFetch(t, ss, "/api/attribution?partition=paper").Blocks[0]
		want := map[string]int{
			attributionExcludeSynthetic:    1,
			attributionExcludeUnsupported:  1,
			attributionExcludeOpen:         2,
			attributionExcludeInvalidFills: 3,
			attributionExcludeNoDiag:       1,
			attributionExcludeDupDiag:      1,
		}
		for k, v := range want {
			if b.Exclusions[k] != v {
				t.Fatalf("exclusion %s = %d, want %d (all %v)", k, b.Exclusions[k], v, b.Exclusions)
			}
		}
		if b.MissingPositionIDRows != 1 || len(b.Positions) != 1 || b.Positions[0].PositionID != "ok" {
			t.Fatalf("missing ids %d, eligible %+v", b.MissingPositionIDRows, b.Positions)
		}
		at := attrAt(2).Format(time.RFC3339Nano)
		equal := attrFetch(t, ss, "/api/attribution?partition=paper&since="+at).Blocks[0]
		if len(equal.Positions) != 1 {
			t.Fatalf("a final close equal to the cutoff was dropped")
		}
		later := attrFetch(t, ss, "/api/attribution?partition=paper&since="+attrAt(2).Add(time.Nanosecond).Format(time.RFC3339Nano)).Blocks[0]
		if len(later.Positions) != 0 || later.Exclusions[attributionExcludeOpen] != 0 {
			t.Fatalf("cutoff after every event kept %+v %v", later.Positions, later.Exclusions)
		}
		mid := attrFetch(t, ss, "/api/attribution?partition=paper&since="+attrAt(0.5).Format(time.RFC3339Nano)).Blocks[0]
		if mid.Exclusions[attributionExcludeOpen] != 1 || mid.Exclusions[attributionExcludeNoDiag] != 1 {
			t.Fatalf("partial close across the cutoff: %v", mid.Exclusions)
		}
	})

	t.Run("KeepsPartitionsAndFilesSeparate", func(t *testing.T) {
		dir := t.TempDir()
		cfg := &Config{
			DBFile:      filepath.Join(dir, "live.db"),
			PaperDBFile: filepath.Join(dir, "paper.db"),
			PaperSources: []PaperSourceConfig{
				{ID: "btc", DBFile: filepath.Join(dir, "btc.db")},
				{ID: "eth", DBFile: filepath.Join(dir, "eth.db")},
			},
			Strategies: []StrategyConfig{
				{ID: "hl-live", Type: "perps", Platform: "hyperliquid", Symbol: "ETH", Args: []string{"momentum", "ETH", "1h", "--mode=live"}, StorageStrategyID: "hl"},
				{ID: "hl-paper", Type: "perps", Platform: "hyperliquid", Symbol: "ETH", Args: []string{"momentum", "ETH", "1h", "--mode=paper"}, StorageStrategyID: "hl"},
				{ID: "hl-btc", Type: "perps", Platform: "hyperliquid", Symbol: "ETH", Args: []string{"momentum", "ETH", "1h", "--mode=paper"}, PaperSource: "btc", StorageStrategyID: "hl"},
				{ID: "hl-eth", Type: "perps", Platform: "hyperliquid", Symbol: "ETH", Args: []string{"momentum", "ETH", "1h", "--mode=paper"}, PaperSource: "eth", StorageStrategyID: "hl"},
			},
		}
		store := openSourceStore(t, cfg)
		s := attrSeeder{t: t, store: store}
		for i, sc := range cfg.Strategies {
			gross := float64(i + 1)
			s.trade(sc.ID, attrOpen("ETH", "p1", attrAt(0), "buy", 1, 100, 0))
			s.trade(sc.ID, attrClose("ETH", "p1", attrAt(1), "sell", 1, 100+gross, 0, gross))
			s.diag(attrDiag(sc.ID, "p1", "ETH", "long", attrAt(0), attrAt(1), "signal", "", 110))
		}
		ss := newAttrServer(t, store, cfg.Strategies)
		all := attrFetch(t, ss, "/api/attribution")
		if len(all.Blocks) != len(activePartitions(cfg.Strategies)) {
			t.Fatalf("blocks %d for %d partitions", len(all.Blocks), len(activePartitions(cfg.Strategies)))
		}
		for i, sc := range cfg.Strategies {
			r := attrFetch(t, ss, "/api/attribution?partition="+partitionFor(sc).String())
			ps := r.Blocks[0].Positions
			if len(ps) != 1 || ps[0].StrategyID != sc.ID || ps[0].Net != float64(i+1) {
				t.Fatalf("partition %s positions %+v", partitionFor(sc), ps)
			}
		}
		empty := attrFetch(t, ss, "/api/attribution?partition=paper:btc&strategy=hl-eth").Blocks[0]
		if len(empty.Positions) != 0 || len(empty.Groups) != 0 {
			t.Fatalf("out-of-partition strategy filter leaked %+v", empty.Positions)
		}
		for path, code := range map[string]int{
			"/api/attribution?group_by=side":             http.StatusBadRequest,
			"/api/attribution?since=2026-11-01":          http.StatusBadRequest,
			"/api/attribution?since=2026-11-01T00:00:00": http.StatusBadRequest,
			"/api/attribution?strategy=":                 http.StatusBadRequest,
			"/api/attribution?strategy=%20hl-btc":        http.StatusBadRequest,
			"/api/attribution?partition=bogus:":          http.StatusBadRequest,
			"/api/attribution?partition=paper:sol":       http.StatusNotFound,
		} {
			if w := attrRequest(t, ss, http.MethodGet, path, attrToken); w.Code != code {
				t.Fatalf("GET %s = %d, want %d: %s", path, w.Code, code, w.Body.String())
			}
		}
		if w := attrRequest(t, ss, http.MethodGet, "/api/attribution", ""); w.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated read = %d", w.Code)
		}
		if w := attrRequest(t, ss, http.MethodPost, "/api/attribution", ""); w.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated POST = %d", w.Code)
		}
		if w := attrRequest(t, ss, http.MethodPost, "/api/attribution", attrToken); w.Code != http.StatusMethodNotAllowed {
			t.Fatalf("authenticated POST = %d", w.Code)
		}
		store.file(store.layout.roleForPartition(partitionFor(cfg.Strategies[3]))).db.Close()
		w := attrRequest(t, ss, http.MethodGet, "/api/attribution", attrToken)
		if w.Code != http.StatusInternalServerError || bytes.Contains(w.Body.Bytes(), []byte(`"blocks"`)) {
			t.Fatalf("failed file returned %d with %s", w.Code, w.Body.String())
		}

		sharedDir := t.TempDir()
		sharedStrategies := append([]StrategyConfig(nil), cfg.Strategies[:2]...)
		sharedStrategies[0].StorageStrategyID = "hl-a-store"
		sharedStrategies[1].StorageStrategyID = ""
		shared := &Config{DBFile: filepath.Join(sharedDir, "state.db"), Strategies: sharedStrategies}
		sharedStore := openSourceStore(t, shared)
		ss2 := attrSeeder{t: t, store: sharedStore}
		for i, sc := range shared.Strategies {
			ss2.trade(sc.ID, attrOpen("ETH", "p1", attrAt(0), "buy", 1, 100, 0))
			ss2.trade(sc.ID, attrClose("ETH", "p1", attrAt(1), "sell", 1, 100+float64(i+1), 0, float64(i+1)))
			ss2.diag(attrDiag(sc.ID, "p1", "ETH", "long", attrAt(0), attrAt(1), "signal", "", 110))
		}
		sharedSrv := newAttrServer(t, sharedStore, shared.Strategies)
		live := attrFetch(t, sharedSrv, "/api/attribution?partition=live").Blocks[0]
		paper := attrFetch(t, sharedSrv, "/api/attribution?partition=paper").Blocks[0]
		if len(live.Positions) != 1 || live.Positions[0].StrategyID != "hl-live" || len(paper.Positions) != 1 || paper.Positions[0].StrategyID != "hl-paper" {
			t.Fatalf("shared primary file leaked across partitions: live %+v paper %+v", live.Positions, paper.Positions)
		}
	})

	t.Run("DiagnosticsAttributionAndCommandAgreeWithoutWrites", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "state.db")
		db, err := openStateDBFromTemplate(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		store := singleFileStore(db)
		seedAttributionLedger(t, store)
		attrSeeder{t: t, store: store}.diag(TradeDiagnosticsRow{StrategyID: "hl-a", PositionID: "old-row", Symbol: "ETH", Side: "long", RealizedPnL: 3.25, OpenedAt: attrAt(20), ClosedAt: attrAt(21), MetricsStatus: diagMetricsOK})
		ss := newAttrServer(t, store, attrConfigs())

		fingerprint := func() string {
			h := sha256.New()
			for _, table := range []string{"trades", "trade_diagnostics", "positions"} {
				rows, err := db.db.Query("SELECT * FROM " + table + " ORDER BY rowid")
				if err != nil {
					t.Fatal(err)
				}
				cols, _ := rows.Columns()
				vals := make([]any, len(cols))
				ptrs := make([]any, len(cols))
				for i := range vals {
					ptrs[i] = &vals[i]
				}
				for rows.Next() {
					rows.Scan(ptrs...)
					fmt.Fprintf(h, "%s %v\n", table, vals)
				}
				rows.Close()
			}
			var version int
			db.db.QueryRow("PRAGMA data_version").Scan(&version)
			wal, _ := os.Stat(path + "-wal")
			size := int64(-1)
			if wal != nil {
				size = wal.Size()
			}
			return hex.EncodeToString(h.Sum(nil)) + fmt.Sprintf(" v%d wal%d", version, size)
		}
		before := fingerprint()

		attr := attrFetch(t, ss, "/api/attribution?partition=paper")
		netByKey := map[string]float64{}
		for _, p := range attr.Blocks[0].Positions {
			netByKey[p.StrategyID+"/"+p.PositionID] = p.Net
		}
		dw := httptest.NewRecorder()
		dreq := httptest.NewRequest(http.MethodGet, "/api/diagnostics?partition=paper&limit=50", nil)
		dreq.Header.Set("Authorization", "Bearer "+attrToken)
		ss.handleAPIDiagnostics(dw, dreq)
		if dw.Code != http.StatusOK {
			t.Fatalf("diagnostics %d: %s", dw.Code, dw.Body.String())
		}
		var diag struct {
			Rows  []uiDiagnosticsRow `json:"rows"`
			Total int                `json:"total"`
		}
		if err := json.Unmarshal(dw.Body.Bytes(), &diag); err != nil {
			t.Fatal(err)
		}
		fallbacks := 0
		for _, r := range diag.Rows {
			k := r.StrategyID + "/" + r.PositionID
			if r.NetBasis == attributionNetBasisDiagFallback {
				fallbacks++
				if r.PositionID != "old-row" || r.NetPnL != 3.25 {
					t.Fatalf("fallback row %+v", r)
				}
				continue
			}
			if want, ok := netByKey[k]; ok && math.Abs(r.NetPnL-want) > 1e-9 {
				t.Fatalf("dashboard diagnostics net %s = %.10f, attribution %.10f", k, r.NetPnL, want)
			}
		}
		if fallbacks != 1 || diag.Total != len(diag.Rows) {
			t.Fatalf("fallback rows %d, total %d rows %d", fallbacks, diag.Total, len(diag.Rows))
		}

		reads, keep, err := store.ReadAttributionFiles("")
		if err != nil {
			t.Fatal(err)
		}
		rows, ledger := diagnosticsEvidence(reads, keep)
		stats := aggregateTradeDiagnostics(rows, ledger)
		wantHLA := 3.25
		for k, v := range netByKey {
			if len(k) > 5 && k[:5] == "hl-a/" {
				wantHLA += v
			}
		}
		if st := stats["hl-a"]; math.Abs(st.NetPnL-wantHLA) > 1e-9 || st.FallbackN != 1 || st.LedgerN != 6 {
			t.Fatalf("command hl-a net %.10f want %.10f (ledger %d fallback %d)", st.NetPnL, wantHLA, st.LedgerN, st.FallbackN)
		}
		if after := fingerprint(); after != before {
			t.Fatalf("read requests changed the state file: %s -> %s", before, after)
		}
	})
}
