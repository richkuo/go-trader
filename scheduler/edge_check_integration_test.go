package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

func edgeAt(day int, hour float64) time.Time {
	return attrBase.AddDate(0, 0, day).Add(time.Duration(hour * float64(time.Hour)))
}

func edgeHL(id string) StrategyConfig {
	return StrategyConfig{ID: id, Type: "perps", Platform: "hyperliquid", Symbol: "ETH", Args: []string{"momentum", "ETH", "1h", "--mode=paper"}}
}

func edgeRequest(t *testing.T, ss *StatusServer, method, path, token string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	ss.handleAPIStrategiesEdge(w, req)
	return w
}

type edgeResponse struct {
	Partitions []edgePartitionResult `json:"partitions"`
}

func edgeFetchRaw(t *testing.T, ss *StatusServer, path string) []byte {
	t.Helper()
	w := edgeRequest(t, ss, http.MethodGet, path, attrToken)
	if w.Code != http.StatusOK {
		t.Fatalf("GET %s = %d: %s", path, w.Code, w.Body.String())
	}
	return w.Body.Bytes()
}

func edgeFetch(t *testing.T, ss *StatusServer, path string) edgeResponse {
	t.Helper()
	var out edgeResponse
	if err := json.Unmarshal(edgeFetchRaw(t, ss, path), &out); err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
	return out
}

func edgeOnly(t *testing.T, ss *StatusServer, path string) edgePartitionResult {
	t.Helper()
	resp := edgeFetch(t, ss, path)
	if len(resp.Partitions) != 1 {
		t.Fatalf("GET %s returned %d partitions", path, len(resp.Partitions))
	}
	return resp.Partitions[0]
}

func edgeByID(p edgePartitionResult) map[string]edgeStrategyResult {
	out := map[string]edgeStrategyResult{}
	for _, s := range p.Strategies {
		out[s.StrategyID] = s
	}
	return out
}

func edgeHas(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func edgeNear(t *testing.T, what string, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 1e-9 {
		t.Fatalf("%s = %.12g, want %.12g", what, got, want)
	}
}

type edgeSeeder struct {
	attrSeeder
}

func newEdgeSeeder(t *testing.T, store *StateStore) edgeSeeder {
	return edgeSeeder{attrSeeder{t: t, store: store}}
}

func (s edgeSeeder) diagRow(id, pid, side string, opened, closed time.Time, reason string) {
	s.t.Helper()
	row := TradeDiagnosticsRow{StrategyID: id, PositionID: pid, Symbol: "ETH", Side: side, OpenedAt: opened, ClosedAt: closed, CloseReason: reason, MetricsStatus: diagMetricsOK}
	if err := s.store.InsertTradeDiagnostics(&row); err != nil {
		s.t.Fatalf("insert diagnostics: %v", err)
	}
}

func (s edgeSeeder) trip(id, pid string, opened, closed time.Time, px, gross, openFee, closeFee float64) {
	s.t.Helper()
	s.trade(id, attrOpen("ETH", pid, opened, "buy", 1, px, openFee))
	s.trade(id, attrClose("ETH", pid, closed, "sell", 1, px+gross, closeFee, gross))
	s.diagRow(id, pid, "long", opened, closed, "signal")
}

func (s edgeSeeder) bpsTrips(id string, days int, perDay int, net func(day, i int) float64) {
	s.t.Helper()
	for d := 0; d < days; d++ {
		for i := 0; i < perDay; i++ {
			pid := fmt.Sprintf("%s-%02d-%02d", id, d, i)
			s.trip(id, pid, edgeAt(d, float64(i)), edgeAt(d, float64(i)+0.5), 10000, net(d, i), 0, 0)
		}
	}
}

func paperFundingRow(pid string, at time.Time, amount float64) Trade {
	f := attrFunding("ETH", pid, at, amount)
	f.ExchangeOrderID = paperFundingOrderID("ETH", at.UnixMilli())
	f.Details = "Paper funding payment"
	return f
}

func quoteFundingRow(pid string, at time.Time, amount float64) Trade {
	f := attrFunding("ETH", pid, at, amount)
	f.ExchangeOrderID = fmt.Sprintf("quote-funding-%d", at.UnixMilli())
	f.Details = fmt.Sprintf("Funding payment $%+.4f on ETH (quote owner)", amount)
	return f
}

func sharedWalletFundingRow(pid string, at time.Time, amount float64) Trade {
	f := attrFunding("ETH", pid, at, amount)
	f.ExchangeOrderID = fmt.Sprintf("hl-funding-%d", at.UnixMilli())
	f.Details = fmt.Sprintf("Funding payment $%+.4f on ETH (qty share 1.0000/1.0000)", amount)
	return f
}

func edgeLedgerSum(t *testing.T, store *StateStore, id, cond string, args ...interface{}) float64 {
	t.Helper()
	db, err := store.dbForStrategy(id)
	if err != nil {
		t.Fatal(err)
	}
	sid, err := db.toStorageID(id)
	if err != nil {
		t.Fatal(err)
	}
	var sum float64
	q := "SELECT COALESCE(SUM" + tradeLedgerDeltaSQL + ", 0) FROM trades WHERE strategy_id = ?"
	if cond != "" {
		q += " AND (" + cond + ")"
	}
	if err := db.db.QueryRow(q, append([]interface{}{sid}, args...)...).Scan(&sum); err != nil {
		t.Fatalf("ledger sum: %v", err)
	}
	return sum
}

func edgeStateFingerprint(t *testing.T, store *StateStore) string {
	t.Helper()
	h := sha256.New()
	for _, role := range store.order {
		db := store.file(role)
		for _, table := range []string{"trades", "trade_diagnostics", "positions", "strategies"} {
			has, err := db.tableExistsTx(db.db, table)
			if err != nil || !has {
				continue
			}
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
				fmt.Fprintf(h, "%s %s %v\n", role, table, vals)
			}
			rows.Close()
		}
		var version int
		db.db.QueryRow("PRAGMA data_version").Scan(&version)
		fmt.Fprintf(h, "%s v%d\n", role, version)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func TestEdgeCheckIntegration(t *testing.T) {
	t.Run("SampleFloorsExclusionsAndMembership", func(t *testing.T) {
		store := singleFileStore(openTestDB(t))
		s := newEdgeSeeder(t, store)
		for i := 0; i < 29; i++ {
			s.trip("short29", fmt.Sprintf("p%02d", i), edgeAt(i%15, 1), edgeAt(i%15, 2), 100, 0.1, 0, 0)
		}
		for i := 0; i < 40; i++ {
			s.trip("days6", fmt.Sprintf("p%02d", i), edgeAt(i%6, 1), edgeAt(i%6, 2), 100, 0.1, 0, 0)
		}
		for i := 0; i < 40; i++ {
			s.trip("excl", fmt.Sprintf("p%02d", i), edgeAt(i%12, 1), edgeAt(i%12, 2), 100, 0.1+0.01*float64(i%3), 0, 0)
		}
		for i := 0; i < 5; i++ {
			pid := fmt.Sprintf("nodiag%d", i)
			s.trade("excl", attrOpen("ETH", pid, edgeAt(i, 3), "buy", 1, 100, 0))
			s.trade("excl", attrClose("ETH", pid, edgeAt(i, 4), "sell", 1, 100.1, 0, 0.1))
		}

		for i := 0; i < 30; i++ {
			s.trip("shapes", fmt.Sprintf("p%02d", i), edgeAt(i%10, 1), edgeAt(i%10, 2), 100, 0.1+0.01*float64(i%4), 0, 0)
		}
		s.diagRow("shapes", "diagonly", "long", edgeAt(3, 5), edgeAt(3, 6), "signal")
		s.trade("shapes", attrOpen("ETH", "nodiag", edgeAt(4, 5), "buy", 1, 100, 0))
		s.trade("shapes", attrClose("ETH", "nodiag", edgeAt(4, 6), "sell", 1, 100.1, 0, 0.1))
		s.trip("shapes", "dup", edgeAt(5, 5), edgeAt(5, 6), 100, 0.1, 0, 0)
		s.diagRow("shapes", "dup", "long", edgeAt(5, 5), edgeAt(5, 6), "signal")
		s.trade("shapes", attrClose("ETH", "", edgeAt(6, 6), "sell", 1, 100.2, 0, 0.2))
		s.trade("shapes", attrOpen("ETH", "partial", edgeAt(7, 5), "buy", 2, 100, 0))
		s.trade("shapes", attrClose("ETH", "partial", edgeAt(7, 6), "sell", 1, 100.1, 0, 0.1))

		cfgs := []StrategyConfig{edgeHL("short29"), edgeHL("days6"), edgeHL("excl"), edgeHL("shapes")}
		ss := newAttrServer(t, store, cfgs)
		part := edgeOnly(t, ss, "/api/strategies/edge?partition=paper")
		by := edgeByID(part)

		short := by["short29"]
		if short.Verdict != edgeVerdictNotEnough || len(short.Shortfalls) != 1 || short.Shortfalls[0] != (edgeShortfall{Metric: "eligible_positions", Have: 29, Need: 30}) {
			t.Fatalf("29-position shortfall %+v %+v", short.Verdict, short.Shortfalls)
		}
		days := by["days6"]
		if days.Verdict != edgeVerdictNotEnough || len(days.Shortfalls) != 1 || days.Shortfalls[0] != (edgeShortfall{Metric: "close_days", Have: 6, Need: 10}) || days.Sample.EligiblePositions != 40 {
			t.Fatalf("six-day shortfall %+v %+v", days.Verdict, days.Shortfalls)
		}
		ex := by["excl"]
		if ex.Verdict != edgeVerdictIncomplete || !edgeHas(ex.VerdictReasons, edgeReasonExclusionShare) || ex.Sample.Exclusions[edgeExcludeNoDiag] != 5 {
			t.Fatalf("exclusion share verdict %+v reasons %v sample %+v", ex.Verdict, ex.VerdictReasons, ex.Sample)
		}
		edgeNear(t, "exclusion share", ex.Sample.ExclusionShare, 5.0/45.0)

		sh := by["shapes"]
		want := map[string]int{edgeExcludeMissingClose: 1, edgeExcludeNoDiag: 1, edgeExcludeDupDiag: 1}
		for _, r := range edgeExclusionOrder {
			if sh.Sample.Exclusions[r] != want[r] {
				t.Fatalf("shapes exclusion %s = %d, want %d (%v)", r, sh.Sample.Exclusions[r], want[r], sh.Sample.Exclusions)
			}
		}
		if sh.Sample.EligiblePositions != 30 || sh.Sample.OpenOrPartial != 1 || sh.Sample.UnresolvedCloses.KeylessCloseFills != 1 || sh.Sample.TerminalCandidates != 33 {
			t.Fatalf("shapes sample %+v", sh.Sample)
		}
		edgeNear(t, "shapes exclusion share excludes the open partial", sh.Sample.ExclusionShare, 3.0/33.0)
		if sh.Verdict != edgeVerdictIncomplete || edgeHas(sh.VerdictReasons, edgeReasonExclusionShare) || !edgeHas(sh.VerdictReasons, edgeReasonUnresolvedClose) || !edgeHas(sh.VerdictReasons, edgeReasonUnresolvedBooked) {
			t.Fatalf("shapes verdict %s reasons %v", sh.Verdict, sh.VerdictReasons)
		}
		if !edgeHas(sh.CoverageReasons, edgeCoverageOpen) || !edgeHas(sh.CoverageReasons, edgeCoverageKeylessClose) {
			t.Fatalf("shapes coverage %v", sh.CoverageReasons)
		}
		if sh.Audit.OtherUnreconciledRows != 1 {
			t.Fatalf("keyless close not held as unresolved evidence: %+v", sh.Audit)
		}
		edgeNear(t, "keyless close booked amount", sh.Audit.OtherUnreconciled, 0.2)
		if part.Strategies[0].Verdict != edgeVerdictIncomplete || part.Strategies[len(part.Strategies)-1].Verdict != edgeVerdictNotEnough {
			t.Fatalf("verdict order %v", part.Strategies)
		}
	})

	t.Run("LegacyFileWithoutDiagnosticsTable", func(t *testing.T) {
		db := openTestDB(t)
		store := singleFileStore(db)
		s := newEdgeSeeder(t, store)
		for i := 0; i < 12; i++ {
			pid := fmt.Sprintf("p%02d", i)
			s.trade("legacy", attrOpen("ETH", pid, edgeAt(i, 1), "buy", 1, 100, 0.01))
			s.trade("legacy", attrClose("ETH", pid, edgeAt(i, 2), "sell", 1, 100.1, 0.01, 0.1))
		}
		if _, err := db.db.Exec("DROP TABLE trade_diagnostics"); err != nil {
			t.Fatal(err)
		}
		ss := newAttrServer(t, store, []StrategyConfig{edgeHL("legacy")})
		part := edgeOnly(t, ss, "/api/strategies/edge?partition=paper")
		r := part.Strategies[0]
		if part.DiagnosticsTable || r.Sample.EligiblePositions != 0 || r.Sample.Exclusions[edgeExcludeNoDiag] != 12 || r.Verdict != edgeVerdictNotEnough || !edgeHas(r.CoverageReasons, edgeCoverageNoDiagTable) {
			t.Fatalf("legacy file result table=%v %+v sample %+v", part.DiagnosticsTable, r, r.Sample)
		}
	})

	t.Run("CandidateCapPrecedesExclusionsWithStableTies", func(t *testing.T) {
		store := singleFileStore(openTestDB(t))
		s := newEdgeSeeder(t, store)
		tieClose := edgeAt(0, 12)
		for i := 0; i < 505; i++ {
			pid := fmt.Sprintf("c%03d", i)
			opened := edgeAt(0, 1)
			closed := tieClose
			if i >= 10 {
				closed = edgeAt(1+i%20, float64(i%7)+1).Add(time.Duration(i) * time.Second)
				opened = closed.Add(-time.Hour)
			}
			gross := 0.01 * float64(i+1)
			if i >= 502 {
				s.trade("cap", attrOpen("ETH", pid, opened, "buy", 1, 100, 0))
				s.trade("cap", attrClose("ETH", pid, closed.Add(48*time.Hour), "sell", 1, 100+gross, 0, gross))
				continue
			}
			s.trip("cap", pid, opened, closed, 100, gross, 0, 0)
		}
		ss := newAttrServer(t, store, []StrategyConfig{edgeHL("cap")})
		raw1 := edgeFetchRaw(t, ss, "/api/strategies/edge?partition=paper")
		raw2 := edgeFetchRaw(t, ss, "/api/strategies/edge?partition=paper")
		if !bytes.Equal(raw1, raw2) {
			t.Fatalf("repeated reads differ")
		}
		var resp edgeResponse
		if err := json.Unmarshal(raw1, &resp); err != nil {
			t.Fatal(err)
		}
		r := resp.Partitions[0].Strategies[0]
		sm := r.Sample
		if sm.CandidatesInWindow != 505 || sm.TerminalCandidates != 500 || sm.OmittedOlder != 5 || !sm.Capped || sm.CutoffClose == nil || !sm.CutoffClose.Equal(tieClose) {
			t.Fatalf("cap sample %+v", sm)
		}
		if sm.Exclusions[edgeExcludeNoDiag] != 3 || sm.EligiblePositions != 497 {
			t.Fatalf("cap applied after exclusions: %+v", sm)
		}
		want := 0.0
		for i := 0; i < 502; i++ {
			if i < 10 && i >= 5 {
				continue
			}
			want += 0.01 * float64(i+1)
		}
		edgeNear(t, "retained tie set booked net", r.Booked.NetUSD, want)
		if r.Audit.CloseWindowStart == nil || !r.Audit.CloseWindowStart.Equal(tieClose) || !edgeHas(r.CoverageReasons, edgeCoverageCapped) {
			t.Fatalf("capped close window %+v", r.Audit)
		}
	})

	t.Run("SinceSelectsByCloseAndReadsFullHistories", func(t *testing.T) {
		store := singleFileStore(openTestDB(t))
		s := newEdgeSeeder(t, store)
		s.trip("since", "old", edgeAt(0, 1), edgeAt(1, 1), 100, 1, 0.2, 0.1)
		s.trade("since", attrOpen("ETH", "span", edgeAt(0, 2), "buy", 1, 100, 0.5))
		s.trade("since", paperFundingRow("span", edgeAt(1, 0), -0.25))
		s.trade("since", sharedWalletFundingRow("", edgeAt(2, 0), -0.125))
		s.trade("since", attrClose("ETH", "span", edgeAt(5, 1), "sell", 1, 102, 0.1, 2))
		s.diagRow("since", "span", "long", edgeAt(0, 2), edgeAt(5, 1), "signal")
		ss := newAttrServer(t, store, []StrategyConfig{edgeHL("since")})

		since := edgeAt(3, 0).Format(time.RFC3339)
		r := edgeOnly(t, ss, "/api/strategies/edge?partition=paper&since="+since).Strategies[0]
		if r.Sample.TerminalCandidates != 1 || r.Sample.EligiblePositions != 1 {
			t.Fatalf("since cohort %+v", r.Sample)
		}
		edgeNear(t, "full-history net", r.Booked.NetUSD, 2-0.5-0.1-0.25)
		edgeNear(t, "opening fee before since", r.Booked.OpeningFeesUSD, 0.5)
		edgeNear(t, "bound funding before since", r.Booked.BoundFundingUSD, -0.25)
		if r.Audit.UnboundFundingRows != 1 || r.Audit.FundingLowerBound == nil || !r.Audit.FundingLowerBound.Equal(edgeAt(0, 2)) {
			t.Fatalf("supplemental funding before since missed: %+v", r.Audit)
		}
		edgeNear(t, "unbound funding before since", r.Audit.UnboundFunding, -0.125)
		if r.Sample.FirstClose == nil || !r.Sample.FirstClose.Equal(edgeAt(5, 1)) {
			t.Fatalf("first close %+v", r.Sample.FirstClose)
		}

		full := edgeOnly(t, ss, "/api/strategies/edge?partition=paper").Strategies[0]
		if full.Sample.EligiblePositions != 2 {
			t.Fatalf("whole history cohort %+v", full.Sample)
		}
		read, err := store.ReadEdgePartition(t.Context(), paperSourcePartition(""), []string{"since"}, edgeAt(3, 0), 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, tr := range read.Trades {
			if tr.PositionID == "old" {
				t.Fatalf("since read loaded a position closed before since: %+v", tr)
			}
		}
		s.trip("sincediag", "kept", edgeAt(2, 1), edgeAt(4, 1), 100, 1, 0, 0)
		s.diagRow("sincediag", "diagonly", "long", edgeAt(3, 5), edgeAt(5, 1), "signal")
		s.trade("sincediag", sharedWalletFundingRow("", edgeAt(0, 0.5), -0.3))
		srv := newAttrServer(t, store, []StrategyConfig{edgeHL("sincediag")})
		sd := edgeOnly(t, srv, "/api/strategies/edge?partition=paper&since="+since).Strategies[0]
		if !sd.Audit.FundingLowerBoundOpen || sd.Audit.UnboundFundingRows != 1 || sd.Sample.Exclusions[edgeExcludeMissingClose] != 1 {
			t.Fatalf("a diagnostics-only candidate did not open the funding bound: %+v %+v", sd.Audit, sd.Sample)
		}
		if w := edgeRequest(t, ss, http.MethodGet, "/api/strategies/edge?since=2026-11-04", attrToken); w.Code != http.StatusBadRequest {
			t.Fatalf("since without an offset = %d", w.Code)
		}
	})

	t.Run("OpeningFeesAndBoundFundingDecideTheVerdict", func(t *testing.T) {
		build := func(withCosts bool) (*StateStore, *StatusServer) {
			store := singleFileStore(openTestDB(t))
			s := newEdgeSeeder(t, store)
			for i := 0; i < 60; i++ {
				d := i % 20
				pid := fmt.Sprintf("p%02d", i)
				gross := 0.06 + 0.01*float64(d%5)
				openFee := 0.0
				if withCosts {
					openFee = 0.3
				}
				s.trade("costly", attrOpen("ETH", pid, edgeAt(d, float64(i%3)), "buy", 1, 100, openFee))
				if withCosts {
					s.trade("costly", paperFundingRow(pid, edgeAt(d, float64(i%3)+0.25), -0.05))
				}
				s.trade("costly", attrClose("ETH", pid, edgeAt(d, float64(i%3)+0.5), "sell", 1, 100+gross, 0.01, gross))
				s.diagRow("costly", pid, "long", edgeAt(d, float64(i%3)), edgeAt(d, float64(i%3)+0.5), "signal")
			}
			for i := 0; i < 4; i++ {
				pid := fmt.Sprintf("l%d", i)
				o := attrOpen("ETH", pid, edgeAt(i, 1), "buy", 1, 100, 0.05)
				o.PnLGross = false
				c := attrClose("ETH", pid, edgeAt(i, 2), "sell", 1, 101, 0.05, 0.9)
				c.PnLGross = false
				s.trade("legacy", o)
				s.trade("legacy", c)
				s.diagRow("legacy", pid, "long", edgeAt(i, 1), edgeAt(i, 2), "signal")
			}
			s.trade("scale", attrOpen("ETH", "s1", edgeAt(0, 1), "buy", 1, 100, 0.1))
			add := attrOpen("ETH", "s1", edgeAt(0, 2), "buy", 2, 103, 0.2)
			add.TradeType = scaleInTradeType
			s.trade("scale", add)
			s.trade("scale", attrClose("ETH", "s1", edgeAt(0, 3), "sell", 3, 104, 0.3, 3*104-(100+206)))
			s.diagRow("scale", "s1", "long", edgeAt(0, 1), edgeAt(0, 3), "signal")
			fo := Trade{Timestamp: edgeAt(0, 1), Symbol: "ES", PositionID: "f1", Side: "buy", Quantity: 2, Price: 5000, Value: 2 * 12000, TradeType: "futures", ExchangeFee: 4, PnLGross: true}
			fc := Trade{Timestamp: edgeAt(0, 2), Symbol: "ES", PositionID: "f1", Side: "sell", Quantity: 2, Price: 5010, Value: 2 * 50 * 5010, TradeType: "futures", ExchangeFee: 4, PnLGross: true, IsClose: true, RealizedPnL: 1000}
			s.trade("fut", fo)
			s.trade("fut", fc)
			row := TradeDiagnosticsRow{StrategyID: "fut", PositionID: "f1", Symbol: "ES", Side: "long", OpenedAt: fo.Timestamp, ClosedAt: fc.Timestamp, CloseReason: "signal", MetricsStatus: diagMetricsOK}
			if err := store.InsertTradeDiagnostics(&row); err != nil {
				t.Fatal(err)
			}
			cfgs := []StrategyConfig{edgeHL("costly"), edgeHL("legacy"), edgeHL("scale"), {ID: "fut", Type: "futures", Platform: "topstep", Symbol: "ES", Args: []string{"momentum", "ES", "1h", "--mode=paper"}}}
			return store, newAttrServer(t, store, cfgs)
		}
		store, ss := build(true)
		by := edgeByID(edgeOnly(t, ss, "/api/strategies/edge?partition=paper"))
		c := by["costly"]
		closeRowNet := edgeLedgerSum(t, store, "costly", "is_close = 1")
		if !(closeRowNet > 0) {
			t.Fatalf("fixture close rows are not net positive: %.6f", closeRowNet)
		}
		if c.Verdict != edgeVerdictBelow || c.Stats == nil || !(c.Stats.MeanBps < 0) {
			t.Fatalf("costly verdict %s reasons %v stats %+v audit %+v", c.Verdict, c.VerdictReasons, c.Stats, c.Audit)
		}
		edgeNear(t, "costly booked net vs ledger", c.Booked.NetUSD, edgeLedgerSum(t, store, "costly", ""))
		edgeNear(t, "costly opening fees", c.Booked.OpeningFeesUSD, 60*0.3)
		edgeNear(t, "costly closing fees", c.Booked.ClosingFeesUSD, 60*0.01)
		edgeNear(t, "costly bound funding", c.Booked.BoundFundingUSD, -60*0.05)
		edgeNear(t, "costly opening notional", c.Booked.OpeningNotionalUSD, 60*100)
		if c.Booked.BoundFundingRows != 60 || c.Audit.UnboundFundingRows != 0 {
			t.Fatalf("paper funding binding %+v", c.Audit)
		}

		lg := by["legacy"]
		edgeNear(t, "legacy net vs ledger", lg.Booked.NetUSD, edgeLedgerSum(t, store, "legacy", ""))
		if lg.Booked.FeeSplitUnknown != 4 || !edgeHas(lg.CoverageReasons, edgeCoverageFeeSplit) {
			t.Fatalf("legacy fee split %+v %v", lg.Booked, lg.CoverageReasons)
		}
		sc := by["scale"]
		edgeNear(t, "scale-in notional", sc.Booked.OpeningNotionalUSD, 100+2*103)
		edgeNear(t, "scale-in net vs ledger", sc.Booked.NetUSD, edgeLedgerSum(t, store, "scale", ""))
		if sc.Booked.ScaleInPositions != 1 {
			t.Fatalf("scale-in not counted %+v", sc.Booked)
		}
		edgeNear(t, "scale-in return", *sc.Booked.MeanReturnBps, 10000*sc.Booked.NetUSD/(100+2*103))
		fu := by["fut"]
		edgeNear(t, "futures multiplier notional", fu.Booked.OpeningNotionalUSD, 2*50*5000)
		edgeNear(t, "futures net vs ledger", fu.Booked.NetUSD, 1000-8)
		if edgeHas(fu.CoverageReasons, edgeCoverageFundingUnproven) {
			t.Fatalf("futures flagged for funding coverage %v", fu.CoverageReasons)
		}

		_, free := build(false)
		f := edgeByID(edgeOnly(t, free, "/api/strategies/edge?partition=paper"))["costly"]
		if f.Verdict != edgeVerdictAbove && f.Verdict != edgeVerdictInconclusive {
			t.Fatalf("without opening fees and funding the verdict is %s (%+v)", f.Verdict, f.Stats)
		}
	})

	t.Run("EvidenceShapesAndStableExclusions", func(t *testing.T) {
		store := singleFileStore(openTestDB(t))
		s := newEdgeSeeder(t, store)
		spotOpen := attrOpen("ETH", "sp1", edgeAt(0, 1), "buy", 0.5, 1000, 0.5)
		spotOpen.TradeType = "spot"
		spotOpen.Value = 0.5*1000 + 0.5
		spotClose := attrClose("ETH", "sp1", edgeAt(0, 2), "sell", 0.5, 1100, 0.5, 50)
		spotClose.TradeType = "spot"
		spotClose.Value = 0.5*1100 - 0.5
		s.trade("spot", spotOpen)
		s.trade("spot", spotClose)
		s.diagRow("spot", "sp1", "long", edgeAt(0, 1), edgeAt(0, 2), "signal")

		rhOpen := attrOpen("ETH", "rh1", edgeAt(0, 1), "buy", 1, 100, 0)
		rhOpen.TradeType = "spot"
		rhClose := attrClose("ETH", "rh1", edgeAt(0, 2), "sell", 0.98, 110, 0, 9.8)
		rhClose.TradeType = "spot"
		s.trade("rh", rhOpen)
		s.trade("rh", rhClose)
		s.diagRow("rh", "rh1", "long", edgeAt(0, 1), edgeAt(0, 2), "signal")

		s.trade("okx", attrOpen("ETH", "o1", edgeAt(0, 1), "buy", 1, 1000, 0.5))
		s.trade("okx", attrClose("ETH", "o1", edgeAt(0, 2), "sell", 1, 990, 0.5, -10))
		s.diagRow("okx", "o1", "long", edgeAt(0, 1), edgeAt(0, 2), "stop_loss")

		s.trip("hl", "ok", edgeAt(0, 1), edgeAt(0, 2), 100, 1, 0.1, 0.1)
		s.trade("hl", attrOpen("ETH", "recon", edgeAt(1, 1), "buy", 1, 100, 0.1))
		rc := attrClose("ETH", "recon", edgeAt(1, 2), "sell", 1, 101, 0.1, 1)
		rc.FeeSource = FeeSourceReconcileAdjustment
		s.trade("hl", rc)
		s.diagRow("hl", "recon", "long", edgeAt(1, 1), edgeAt(1, 2), "signal")
		s.trade("hl", attrOpen("ETH", "sync", edgeAt(2, 1), "buy", 1, 100, 0.1))
		s.trade("hl", attrClose("ETH", "sync", edgeAt(2, 2), "sell", 1, 101, 0.1, 1))
		s.diagRow("hl", "sync", "long", edgeAt(2, 1), edgeAt(2, 2), "hl_sync_external")
		mo := attrOpen("ETH", "manual", edgeAt(3, 1), "buy", 1, 100, 0.1)
		mo.Manual = true
		s.trade("hl", mo)
		s.trade("hl", attrClose("ETH", "manual", edgeAt(3, 2), "sell", 1, 101, 0.1, 1))
		s.diagRow("hl", "manual", "long", edgeAt(3, 1), edgeAt(3, 2), "signal")
		s.trade("hl", attrOpen("ETH", "madd", edgeAt(4, 1), "buy", 1, 100, 0.1))
		ma := attrOpen("ETH", "madd", edgeAt(4, 1.5), "buy", 1, 100, 0.1)
		ma.Manual = true
		s.trade("hl", ma)
		s.trade("hl", attrClose("ETH", "madd", edgeAt(4, 2), "sell", 2, 101, 0.1, 2))
		s.diagRow("hl", "madd", "long", edgeAt(4, 1), edgeAt(4, 2), "signal")
		po := attrOpen("ETH", "prov", edgeAt(5, 1), "buy", 1, 100, 0.1)
		po.FeeSource = FeeSourceUserFillsPending
		s.trade("hl", po)
		s.trade("hl", attrClose("ETH", "prov", edgeAt(5, 2), "sell", 1, 101, 0.1, 1))
		s.diagRow("hl", "prov", "long", edgeAt(5, 1), edgeAt(5, 2), "signal")
		s.trip("hl", "hedge", edgeAt(6, 1), edgeAt(6, 2), 100, 1, 0.1, 0.1)
		hedge := attrOpen("ETH", "hedge", edgeAt(6, 1.5), "sell", 1, 100, 0)
		hedge.TradeType = hedgeTradeType
		s.trade("hl", hedge)
		s.trade("hl", attrOpen("ETH", "units", edgeAt(7, 1), "buy", 1, 100, math.Inf(1)))
		s.trade("hl", attrClose("ETH", "units", edgeAt(7, 2), "sell", 1, 101, 0.1, 1))
		s.diagRow("hl", "units", "long", edgeAt(7, 1), edgeAt(7, 2), "signal")

		cfgs := []StrategyConfig{
			{ID: "spot", Type: "spot", Platform: "binanceus", Symbol: "ETH", Args: []string{"momentum", "ETH", "1h", "--mode=paper"}},
			{ID: "rh", Type: "spot", Platform: "robinhood", Symbol: "ETH", Args: []string{"momentum", "ETH", "1h", "--mode=paper"}},
			{ID: "okx", Type: "perps", Platform: "okx", Symbol: "ETH", Args: []string{"momentum", "ETH", "1h", "--mode=paper"}},
			edgeHL("hl"),
			{ID: "opts", Type: "options", Platform: "deribit", Symbol: "ETH", Args: []string{"momentum", "ETH", "1h", "--mode=paper"}},
		}
		ss := newAttrServer(t, store, cfgs)
		by := edgeByID(edgeOnly(t, ss, "/api/strategies/edge?partition=paper"))
		if by["spot"].Sample.EligiblePositions != 1 {
			t.Fatalf("spot producer shape excluded: %+v", by["spot"].Sample)
		}
		edgeNear(t, "spot notional excludes the fee", by["spot"].Booked.OpeningNotionalUSD, 500)
		rh := by["rh"]
		if rh.Sample.EligiblePositions != 1 || rh.Booked.CloseResiduePositions != 1 {
			t.Fatalf("robinhood full-sell residue %+v %+v", rh.Sample, rh.Booked)
		}
		okx := by["okx"]
		if okx.Sample.EligiblePositions != 1 || !edgeHas(okx.CoverageReasons, edgeCoverageFundingNotBooked) {
			t.Fatalf("okx shape %+v %v", okx.Sample, okx.CoverageReasons)
		}
		hl := by["hl"]
		want := map[string]int{edgeExcludeModeledRecon: 1, edgeExcludeSynthetic: 1, edgeExcludeManual: 2, edgeExcludeProvisional: 1, edgeExcludeUnsupported: 1, edgeExcludeUnits: 1}
		for _, r := range edgeExclusionOrder {
			if hl.Sample.Exclusions[r] != want[r] {
				t.Fatalf("hl exclusion %s = %d, want %d (%v)", r, hl.Sample.Exclusions[r], want[r], hl.Sample.Exclusions)
			}
		}
		if hl.Sample.EligiblePositions != 1 || hl.Sample.ExcludedTerminal != 7 || hl.Audit.UnreadableRows != 1 || hl.Audit.AuditedNet != nil {
			t.Fatalf("hl sample %+v audit %+v", hl.Sample, hl.Audit)
		}
		if !edgeHas(hl.CoverageReasons, edgeCoverageFundingUnproven) || hl.RegistryEdgeLabel != edgeStatusNoEdge || !edgeHas(hl.RegistryEdgeRefs, "open=momentum") {
			t.Fatalf("hl labels %v %q %v", hl.CoverageReasons, hl.RegistryEdgeLabel, hl.RegistryEdgeRefs)
		}
		if by["opts"].Verdict != edgeVerdictUnsupported || by["opts"].Sample != nil {
			t.Fatalf("options strategy %+v", by["opts"])
		}
	})

	t.Run("FundingBindingCorrectionsAndDisjointAudit", func(t *testing.T) {
		store := singleFileStore(openTestDB(t))
		s := newEdgeSeeder(t, store)
		var retained []string
		for i := 0; i < 30; i++ {
			pid := fmt.Sprintf("p%02d", i)
			retained = append(retained, pid)
			s.trip("fund", pid, edgeAt(i%10, 1), edgeAt(i%10, 3), 100, 0.2+0.01*float64(i%3), 0.01, 0.01)
		}
		s.trade("fund", paperFundingRow("p00", edgeAt(0, 2), -0.03))
		s.trade("fund", quoteFundingRow("p01", edgeAt(1, 2), -0.07))
		s.trade("fund", sharedWalletFundingRow("p02", edgeAt(2, 2), -0.011))
		s.trade("fund", sharedWalletFundingRow("", edgeAt(3, 2), 0.013))
		s.trade("fund", Trade{Timestamp: edgeAt(4, 2), Symbol: "ETH", PositionID: "quote_fee_correction", Side: quoteFeeAdjustmentType, TradeType: quoteFeeAdjustmentType, ExchangeOrderID: "quote_fee_correction:x1", ExchangeFee: 0.017, PnLGross: true, FeeSource: FeeSourceUserFills})
		s.trade("fund", attrOpen("ETH", "nodiag", edgeAt(5, 1), "buy", 1, 100, 0.02))
		s.trade("fund", paperFundingRow("nodiag", edgeAt(5, 2), -0.019))
		s.trade("fund", attrClose("ETH", "nodiag", edgeAt(5, 3), "sell", 1, 100.3, 0.02, 0.3))
		retained = append(retained, "nodiag")
		s.trade("fund", attrOpen("ETH", "openpos", edgeAt(6, 1), "buy", 2, 100, 0.02))
		s.trade("fund", attrClose("ETH", "openpos", edgeAt(6, 3), "sell", 1, 100.1, 0.02, 0.1))
		s.trade("fund", paperFundingRow("openpos", edgeAt(6, 2), -0.023))
		s.trade("fund", paperFundingRow("openpos", edgeAt(20, 2), -0.5))
		s.trade("fund", sharedWalletFundingRow("", edgeAt(30, 0), 9))

		for i := 0; i < 30; i++ {
			s.trip("offset", fmt.Sprintf("p%02d", i), edgeAt(i%10, 1), edgeAt(i%10, 3), 100, 0.2+0.01*float64(i%3), 0, 0)
		}
		s.trade("offset", sharedWalletFundingRow("", edgeAt(2, 2), 0.2))
		s.trade("offset", sharedWalletFundingRow("", edgeAt(3, 2), -0.2))

		ss := newAttrServer(t, store, []StrategyConfig{edgeHL("fund"), edgeHL("offset")})
		by := edgeByID(edgeOnly(t, ss, "/api/strategies/edge?partition=paper"))
		f := by["fund"]
		a := f.Audit
		edgeNear(t, "bound paper and quote funding", f.Booked.BoundFundingUSD, -0.03-0.07)
		if f.Booked.BoundFundingRows != 2 || a.UnboundFundingRows != 2 || a.FeeCorrectionRows != 1 || a.OutsideSampleRows != 1 {
			t.Fatalf("funding buckets %+v booked %+v", a, f.Booked)
		}
		edgeNear(t, "unbound funding incl. auto-tagged row", a.UnboundFunding, -0.011+0.013)
		edgeNear(t, "fee correction", a.FeeCorrections, -0.017)
		edgeNear(t, "excluded candidate costs", a.ExcludedNet, 0.3-0.02-0.02-0.019)
		edgeNear(t, "open position funding outside sample", a.OutsideSampleNet, -0.023)
		if f.Verdict != edgeVerdictIncomplete || !edgeHas(f.VerdictReasons, edgeReasonUnresolvedBooked) {
			t.Fatalf("fund verdict %s %v", f.Verdict, f.VerdictReasons)
		}
		if a.AuditedNet == nil {
			t.Fatal("audited net is null")
		}
		edgeNear(t, "audit identity", *a.AuditedNet, a.EligibleNet+a.ExcludedNet+a.OutsideSampleNet+a.UnresolvedNet)
		edgeNear(t, "eligible net equals booked net", a.EligibleNet, f.Booked.NetUSD)
		lo, hi := formatTime(*a.FundingLowerBound), formatTime(*a.FundingUpperBound)
		ph := strings.TrimSuffix(strings.Repeat("?,", len(retained)), ",")
		args := []interface{}{}
		for _, p := range retained {
			args = append(args, p)
		}
		cond := "(position_id IN (" + ph + "))" +
			" OR (trade_type = 'funding' AND position_id NOT IN (" + ph + ") AND timestamp >= ? AND timestamp <= ?)" +
			" OR (trade_type = 'fee_adjustment' AND timestamp >= ?)" +
			" OR ((position_id = '' OR position_id IS NULL) AND trade_type NOT IN ('funding', 'fee_adjustment') AND ((timestamp >= ? AND timestamp <= ?) OR is_close = 1))"
		args = append(append(args, args...), lo, hi, lo, lo, hi)
		edgeNear(t, "independent ledger sum over the audited rows", *a.AuditedNet, edgeLedgerSum(t, store, "fund", cond, args...))

		o := by["offset"]
		edgeNear(t, "offsetting unbound costs net to zero", o.Audit.UnboundFunding, 0)
		if o.Verdict != edgeVerdictIncomplete || o.Audit.MaterialUnresolvedRows != 2 {
			t.Fatalf("offsetting rows hid unresolved costs: %s %+v", o.Verdict, o.Audit)
		}
	})

	t.Run("BootstrapTailsDegenerateAndAdjustedFamily", func(t *testing.T) {
		store := singleFileStore(openTestDB(t))
		s := newEdgeSeeder(t, store)
		neg := func(d, i int) float64 { return -20 + float64(d%3) }
		shock := func(d int) float64 { return float64((d%3)-1) * 10 }
		s.bpsTrips("neg", 12, 3, neg)
		s.bpsTrips("tie-a", 12, 3, neg)
		s.bpsTrips("tie-b", 12, 3, neg)
		s.bpsTrips("null-a", 12, 3, func(d, i int) float64 { return shock(d) })
		s.bpsTrips("null-b", 12, 3, func(d, i int) float64 { return shock(d) + float64(i-1) })
		s.bpsTrips("flat", 12, 3, func(d, i int) float64 { return 5 })
		ids := []string{"neg", "tie-a", "tie-b", "null-a", "null-b", "flat"}
		var cfgs []StrategyConfig
		for _, id := range ids {
			cfgs = append(cfgs, edgeHL(id))
		}
		ss := newAttrServer(t, store, cfgs)
		raw := edgeFetchRaw(t, ss, "/api/strategies/edge?partition=paper")
		if again := edgeFetchRaw(t, ss, "/api/strategies/edge?partition=paper"); !bytes.Equal(raw, again) {
			t.Fatal("bootstrap is not reproducible")
		}
		var resp edgeResponse
		if err := json.Unmarshal(raw, &resp); err != nil {
			t.Fatal(err)
		}
		part := resp.Partitions[0]
		by := edgeByID(part)
		if part.TestedStrategyCount != 5 || part.FamilySize != 10 {
			t.Fatalf("family %d tested %d", part.FamilySize, part.TestedStrategyCount)
		}
		if f := by["flat"]; f.Verdict != edgeVerdictInconclusive || !edgeHas(f.VerdictReasons, edgeReasonDegenerate) || f.Stats != nil {
			t.Fatalf("degenerate sample %+v", f)
		}
		b := float64(edgeCheckReplicates)
		for _, id := range []string{"neg", "tie-a", "tie-b"} {
			r := by[id]
			if r.Verdict != edgeVerdictBelow || r.Stats.PBelow != 1/(b+1) || r.Stats.PAbove != 1 {
				t.Fatalf("%s tails %+v verdict %s", id, r.Stats, r.Verdict)
			}
			if !(r.Stats.CILowBps <= r.Stats.MeanBps && r.Stats.MeanBps <= r.Stats.CIHighBps) {
				t.Fatalf("%s interval %+v", id, r.Stats)
			}
		}
		for _, id := range []string{"null-a", "null-b"} {
			r := by[id]
			if r.Verdict != edgeVerdictInconclusive || r.Stats.MeanBps != 0 {
				t.Fatalf("correlated null %s %+v %s", id, r.Stats, r.Verdict)
			}
			if !(r.Stats.PBelow+r.Stats.PAbove > (b+2)/(b+1)) {
				t.Fatalf("%s equality is not in both tails: %+v", id, r.Stats)
			}
		}
		if part.Strategies[0].Verdict != edgeVerdictBelow || part.Strategies[0].StrategyID != "neg" {
			t.Fatalf("cut list is not first: %s", part.Strategies[0].StrategyID)
		}

		type hyp struct {
			p, q float64
		}
		var hs []hyp
		for _, r := range part.Strategies {
			if r.Stats == nil {
				continue
			}
			hs = append(hs, hyp{r.Stats.PBelow, r.Stats.QBelow}, hyp{r.Stats.PAbove, r.Stats.QAbove})
		}
		m := float64(len(hs))
		c := 0.0
		for i := 1; i <= len(hs); i++ {
			c += 1 / float64(i)
		}
		for _, h := range hs {
			ref := 1.0
			for _, k := range hs {
				if k.p < h.p {
					continue
				}
				rank := 0
				for _, j := range hs {
					if j.p <= k.p {
						rank++
					}
				}
				ref = math.Min(ref, m*c*k.p/float64(rank))
			}
			edgeNear(t, fmt.Sprintf("adjusted value for p=%.6g", h.p), h.q, ref)
		}

		shifted := edgeByID(edgeOnly(t, ss, "/api/strategies/edge?partition=paper&min_edge_bps=200"))
		if shifted["null-a"].Verdict != edgeVerdictBelow {
			t.Fatalf("a 200 bps threshold does not cut the null strategy: %+v", shifted["null-a"].Stats)
		}
	})

	t.Run("PartitionsLayoutsErrorsAndNoWrites", func(t *testing.T) {
		dir := t.TempDir()
		cfg := &Config{
			DBFile:      filepath.Join(dir, "live.db"),
			PaperDBFile: filepath.Join(dir, "paper.db"),
			PaperSources: []PaperSourceConfig{
				{ID: "btc", DBFile: filepath.Join(dir, "btc.db")},
			},
			Strategies: []StrategyConfig{
				{ID: "hl-live", Type: "perps", Platform: "hyperliquid", Symbol: "ETH", Args: []string{"momentum", "ETH", "1h", "--mode=live"}, StorageStrategyID: "hl"},
				{ID: "hl-paper", Type: "perps", Platform: "hyperliquid", Symbol: "ETH", Args: []string{"momentum", "ETH", "1h", "--mode=paper"}, StorageStrategyID: "hl", Paused: true},
				{ID: "hl-btc", Type: "perps", Platform: "hyperliquid", Symbol: "ETH", Args: []string{"momentum", "ETH", "1h", "--mode=paper"}, PaperSource: "btc", StorageStrategyID: "hl"},
			},
		}
		store := openSourceStore(t, cfg)
		s := newEdgeSeeder(t, store)
		for i, sc := range cfg.Strategies {
			s.trip(sc.ID, "p1", edgeAt(0, 1), edgeAt(0, 2), 100, float64(i+1), 0, 0)
		}
		ss := newAttrServer(t, store, cfg.Strategies)
		configPath := filepath.Join(dir, "config.json")
		configBytes := []byte(`{"strategies":[]}`)
		if err := os.WriteFile(configPath, configBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		ss.configPath = configPath
		before := edgeStateFingerprint(t, store)

		all := edgeFetch(t, ss, "/api/strategies/edge")
		if len(all.Partitions) != 3 {
			t.Fatalf("all-partition read returned %d partitions", len(all.Partitions))
		}
		var names []string
		for _, p := range all.Partitions {
			names = append(names, p.Partition)
		}
		if strings.Join(names, ",") != "live,paper,paper:btc" {
			t.Fatalf("partition order %v", names)
		}
		for i, sc := range cfg.Strategies {
			p := edgeOnly(t, ss, "/api/strategies/edge?partition="+partitionFor(sc).String())
			if len(p.Strategies) != 1 || p.Strategies[0].StrategyID != sc.ID || p.Strategies[0].Booked.NetUSD != float64(i+1) || p.Strategies[0].Paused != sc.Paused {
				t.Fatalf("partition %s result %+v", partitionFor(sc), p.Strategies)
			}
			if p.Scope != string(partitionFor(sc).Scope) {
				t.Fatalf("partition scope %q", p.Scope)
			}
		}
		raw1 := edgeFetchRaw(t, ss, "/api/strategies/edge")
		raw2 := edgeFetchRaw(t, ss, "/api/strategies/edge")
		if !bytes.Equal(raw1, raw2) {
			t.Fatal("all-partition JSON is not deterministic")
		}

		for path, code := range map[string]int{
			"/api/strategies/edge?min_edge_bps=201":                                      http.StatusBadRequest,
			"/api/strategies/edge?min_edge_bps=-1":                                       http.StatusBadRequest,
			"/api/strategies/edge?min_edge_bps=1.5":                                      http.StatusBadRequest,
			"/api/strategies/edge?min_edge_bps=%2B5":                                     http.StatusBadRequest,
			"/api/strategies/edge?min_edge_bps=":                                         http.StatusBadRequest,
			"/api/strategies/edge?since=2026-11-01T00:00:00":                             http.StatusBadRequest,
			"/api/strategies/edge?partition=bogus:":                                      http.StatusBadRequest,
			"/api/strategies/edge?partition=paper:sol":                                   http.StatusNotFound,
			"/api/strategies/edge?min_edge_bps=200&since=" + edgeQueryTime(edgeAt(0, 0)): http.StatusOK,
		} {
			if w := edgeRequest(t, ss, http.MethodGet, path, attrToken); w.Code != code {
				t.Fatalf("GET %s = %d, want %d: %s", path, w.Code, code, w.Body.String())
			}
		}
		if w := edgeRequest(t, ss, http.MethodGet, "/api/strategies/edge", ""); w.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated read = %d", w.Code)
		}
		if w := edgeRequest(t, ss, http.MethodPost, "/api/strategies/edge", attrToken); w.Code != http.StatusMethodNotAllowed {
			t.Fatalf("authenticated POST = %d", w.Code)
		}
		ss.edgeCheckMaxRows = 4
		if w := edgeRequest(t, ss, http.MethodGet, "/api/strategies/edge", attrToken); w.Code != http.StatusServiceUnavailable || bytes.Contains(w.Body.Bytes(), []byte(`"partitions"`)) {
			t.Fatalf("budget overrun = %d: %s", w.Code, w.Body.String())
		}
		ss.edgeCheckMaxRows = 0
		ss.edgeCheckTimeout = time.Nanosecond
		if w := edgeRequest(t, ss, http.MethodGet, "/api/strategies/edge", attrToken); w.Code != http.StatusServiceUnavailable {
			t.Fatalf("deadline overrun = %d: %s", w.Code, w.Body.String())
		}
		ss.edgeCheckTimeout = 0

		mux := http.NewServeMux()
		mux.HandleFunc("/api/strategies/edge", ss.handleAPIStrategiesEdge)
		mux.HandleFunc("/api/strategies/", ss.handleAPIStrategy)
		req := httptest.NewRequest(http.MethodGet, "/api/strategies/edge?partition=paper", nil)
		req.Header.Set("Authorization", "Bearer "+attrToken)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusOK || !bytes.Contains(w.Body.Bytes(), []byte(`"partitions"`)) {
			t.Fatalf("exact route = %d: %s", w.Code, w.Body.String())
		}

		after := edgeStateFingerprint(t, store)
		if after != before {
			t.Fatalf("edge reads changed state tables")
		}
		if got, _ := os.ReadFile(configPath); !bytes.Equal(got, configBytes) {
			t.Fatalf("edge reads changed the config file")
		}
		for i, sc := range ss.strategies {
			if sc.Paused != cfg.Strategies[i].Paused {
				t.Fatalf("paused value changed for %s", sc.ID)
			}
		}

		if err := os.Remove(store.file(store.layout.roleForPartition(partitionFor(cfg.Strategies[2]))).path); err != nil {
			t.Fatal(err)
		}
		w = edgeRequest(t, ss, http.MethodGet, "/api/strategies/edge", attrToken)
		if w.Code != http.StatusInternalServerError || bytes.Contains(w.Body.Bytes(), []byte(`"partitions"`)) {
			t.Fatalf("failed file returned %d with %s", w.Code, w.Body.String())
		}
		ss.stateDB = nil
		if w := edgeRequest(t, ss, http.MethodGet, "/api/strategies/edge", attrToken); w.Code != http.StatusServiceUnavailable {
			t.Fatalf("missing store = %d", w.Code)
		}

		sharedDir := t.TempDir()
		sharedStrategies := []StrategyConfig{
			{ID: "hl-live", Type: "perps", Platform: "hyperliquid", Symbol: "ETH", Args: []string{"momentum", "ETH", "1h", "--mode=live"}, StorageStrategyID: "hl-a-store"},
			{ID: "hl-paper", Type: "perps", Platform: "hyperliquid", Symbol: "ETH", Args: []string{"momentum", "ETH", "1h", "--mode=paper"}},
		}
		shared := &Config{DBFile: filepath.Join(sharedDir, "state.db"), Strategies: sharedStrategies}
		sharedStore := openSourceStore(t, shared)
		ss2 := newEdgeSeeder(t, sharedStore)
		for i, sc := range shared.Strategies {
			ss2.trip(sc.ID, "p1", edgeAt(0, 1), edgeAt(0, 2), 100, float64(i+1), 0, 0)
		}
		sharedSrv := newAttrServer(t, sharedStore, shared.Strategies)
		live := edgeOnly(t, sharedSrv, "/api/strategies/edge?partition=live")
		paper := edgeOnly(t, sharedSrv, "/api/strategies/edge?partition=paper")
		if len(live.Strategies) != 1 || live.Strategies[0].StrategyID != "hl-live" || live.Strategies[0].Booked.NetUSD != 1 || len(paper.Strategies) != 1 || paper.Strategies[0].Booked.NetUSD != 2 {
			t.Fatalf("shared primary file leaked across partitions: live %+v paper %+v", live.Strategies, paper.Strategies)
		}
		ids := []string{}
		for _, p := range edgeFetch(t, sharedSrv, "/api/strategies/edge").Partitions {
			for _, r := range p.Strategies {
				ids = append(ids, p.Partition+"/"+r.StrategyID)
			}
		}
		sort.Strings(ids)
		if strings.Join(ids, ",") != "live/hl-live,paper/hl-paper" {
			t.Fatalf("shared layout all-partition ids %v", ids)
		}
	})
}

func TestEdgeCheckReadIsolationAndBounds(t *testing.T) {
	t.Run("ReadUsesItsOwnConnectionAndOneSnapshot", func(t *testing.T) {
		store := singleFileStore(openTestDB(t))
		s := newEdgeSeeder(t, store)
		s.trip("conn", "c1", edgeAt(0, 1), edgeAt(0, 2), 100, 1, 0, 0)
		writer, err := store.primary().db.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer writer.Rollback()
		if _, err := writer.Exec("INSERT INTO trades (strategy_id, timestamp, symbol, position_id, side, quantity, price, value, trade_type) VALUES ('conn', ?, 'ETH', 'c2', 'buy', 1, 100, 100, 'perps')", edgeAt(0, 3).Format(time.RFC3339Nano)); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		started := time.Now()
		read, err := store.ReadEdgePartition(ctx, defaultPaperPartition, []string{"conn"}, time.Time{}, 0)
		if err != nil {
			t.Fatalf("edge read waited on the writer connection: %v", err)
		}
		if len(read.Trades) != 2 {
			t.Fatalf("edge read saw %d trades, want the 2 committed rows", len(read.Trades))
		}
		if err := writer.Commit(); err != nil {
			t.Fatalf("writer commit after the edge read: %v", err)
		}
		t.Logf("edge read finished in %v while a write transaction was open", time.Since(started))
		again, err := store.ReadEdgePartition(t.Context(), defaultPaperPartition, []string{"conn"}, time.Time{}, 0)
		if err != nil || len(again.Trades) != 3 {
			t.Fatalf("edge read after commit: %v, %d trades", err, len(again.Trades))
		}
	})

	t.Run("RowBudgetCountsEveryRowRead", func(t *testing.T) {
		store := singleFileStore(openTestDB(t))
		s := newEdgeSeeder(t, store)
		live := StrategyConfig{ID: "bl", Type: "perps", Platform: "hyperliquid", Symbol: "ETH", Args: []string{"momentum", "ETH", "1h", "--mode=live"}}
		s.trip("bl", "l1", edgeAt(0, 1), edgeAt(0, 5), 100, 1, 0, 0)
		for i := 0; i < 5; i++ {
			s.trade("bl", paperFundingRow("l1", edgeAt(0, 2+0.5*float64(i)), -0.01))
		}
		s.trip("bp", "p1", edgeAt(0, 1), edgeAt(0, 2), 100, 1, 0, 0)
		since := edgeAt(0, 0)
		readL, err := store.ReadEdgePartition(t.Context(), livePartition, []string{"bl"}, since, 0)
		if err != nil {
			t.Fatal(err)
		}
		readP, err := store.ReadEdgePartition(t.Context(), defaultPaperPartition, []string{"bp"}, since, 0)
		if err != nil {
			t.Fatal(err)
		}
		uniqueL := len(readL.Trades) + len(readL.Diagnostics) + len(readL.Book)
		if readL.RowsRead <= uniqueL {
			t.Fatalf("fixture has no duplicate supplement rows: read %d, kept %d", readL.RowsRead, uniqueL)
		}
		ss := newAttrServer(t, store, []StrategyConfig{live, edgeHL("bp")})
		path := "/api/strategies/edge?since=" + edgeQueryTime(since)
		for budget, code := range map[int]int{
			readL.RowsRead + readP.RowsRead:     http.StatusOK,
			readL.RowsRead + readP.RowsRead - 1: http.StatusServiceUnavailable,
			uniqueL + readP.RowsRead:            http.StatusServiceUnavailable,
		} {
			ss.edgeCheckMaxRows = budget
			if w := edgeRequest(t, ss, http.MethodGet, path, attrToken); w.Code != code {
				t.Fatalf("budget %d (live read %d, kept %d, paper read %d) = %d, want %d", budget, readL.RowsRead, uniqueL, readP.RowsRead, w.Code, code)
			}
		}
	})

	sameAudit := func(t *testing.T, full, since edgeStrategyResult) {
		t.Helper()
		a, b := *full.Audit, *since.Audit
		a.CloseWindowStart, b.CloseWindowStart = nil, nil
		ja, _ := json.Marshal(a)
		jb, _ := json.Marshal(b)
		if !bytes.Equal(ja, jb) || full.Verdict != since.Verdict {
			t.Fatalf("full read %s %s\nsince read %s %s", full.Verdict, ja, since.Verdict, jb)
		}
	}
	trend := func(d, i int) float64 { return -20 + float64(d%3) }

	t.Run("HedgeLegOpenBoundsTheFundingWindowInBothModes", func(t *testing.T) {
		store := singleFileStore(openTestDB(t))
		s := newEdgeSeeder(t, store)
		s.bpsTrips("hedged", 10, 3, trend)
		t0 := edgeAt(0, -0.5)
		hOpen := attrOpen("ETH", "hedge-1", t0, "sell", 1, 100, 0)
		hOpen.TradeType = hedgeTradeType
		hClose := attrClose("ETH", "hedge-1", edgeAt(1, 6), "buy", 1, 99, 0, 1)
		hClose.TradeType = hedgeTradeType
		s.trade("hedged", hOpen)
		s.trade("hedged", hClose)
		s.diagRow("hedged", "hedge-1", "short", t0, edgeAt(1, 6), "signal")
		s.trade("hedged", attrFunding("ETH", "", edgeAt(-1, 0), -0.5))
		ss := newAttrServer(t, store, []StrategyConfig{edgeHL("hedged")})
		full := edgeOnly(t, ss, "/api/strategies/edge?partition=paper").Strategies[0]
		since := edgeOnly(t, ss, "/api/strategies/edge?partition=paper&since="+edgeQueryTime(edgeAt(0, -0.25))).Strategies[0]
		if full.Sample.Exclusions[edgeExcludeUnsupported] != 1 || full.Audit.FundingLowerBoundOpen || full.Audit.FundingLowerBound == nil || !full.Audit.FundingLowerBound.Equal(t0) {
			t.Fatalf("hedge leg open did not bound the funding window: %+v %+v", full.Sample, full.Audit)
		}
		if full.Audit.UnboundFundingRows != 0 || full.Verdict == edgeVerdictIncomplete {
			t.Fatalf("a keyless row before every open entered the audit: %s %+v", full.Verdict, full.Audit)
		}
		sameAudit(t, full, since)
	})

	t.Run("CloseOnlyCandidateOpensTheFundingWindowInBothModes", func(t *testing.T) {
		store := singleFileStore(openTestDB(t))
		s := newEdgeSeeder(t, store)
		s.bpsTrips("closeonly", 10, 3, trend)
		s.trade("closeonly", attrClose("ETH", "co-1", edgeAt(2, 7), "sell", 1, 101, 0, 1))
		s.diagRow("closeonly", "co-1", "long", edgeAt(2, 6), edgeAt(2, 7), "signal")
		s.trade("closeonly", attrFunding("ETH", "", edgeAt(-1, 0), -0.5))
		ss := newAttrServer(t, store, []StrategyConfig{edgeHL("closeonly")})
		full := edgeOnly(t, ss, "/api/strategies/edge?partition=paper").Strategies[0]
		since := edgeOnly(t, ss, "/api/strategies/edge?partition=paper&since="+edgeQueryTime(edgeAt(0, -0.25))).Strategies[0]
		if !full.Audit.FundingLowerBoundOpen || full.Audit.UnboundFundingRows != 1 {
			t.Fatalf("close-only candidate did not open the funding window: %+v", full.Audit)
		}
		sameAudit(t, full, since)
	})
}

func edgeQueryTime(at time.Time) string {
	return strings.ReplaceAll(at.Format(time.RFC3339), "+", "%2B")
}
