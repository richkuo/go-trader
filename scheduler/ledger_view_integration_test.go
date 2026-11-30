package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type lvDoc struct {
	SourceKind string `json:"source_kind"`
	Events     []struct {
		SourceRowID string `json:"source_row_id"`
	} `json:"events"`
	WalletOrphanContext struct {
		Records []struct {
			DedupID string `json:"dedup_id"`
		} `json:"records"`
	} `json:"wallet_orphan_context"`
	AdoptedEvidence ledgerAdoptedEvidence `json:"adopted_evidence"`
}

func lvLiveStrategy(id string) map[string]interface{} {
	return sjStrategy(id, 1000, map[string]interface{}{"args": []interface{}{"momentum", "BTC", "1h", "--mode=live"}, "allow_no_edge": true})
}

func lvStart(t *testing.T, strategies ...map[string]interface{}) (*sjHarness, string) {
	t.Helper()
	sjSetSource(t, sjTestCommit)
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	sjWriteConfig(t, cfgPath, dir, nil, strategies...)
	h := sjStart(t, dir, cfgPath)
	t.Cleanup(h.stop)
	return h, filepath.Join(dir, "state.db")
}

func lvTrade(h *sjHarness, id string, at time.Time, cashDelta float64) {
	RecordTrade(h.state.Strategies[id], Trade{Timestamp: at, StrategyID: id, Symbol: "BTC", Side: "buy", Quantity: 0.01, Price: 100000, Value: 1000, TradeType: "perps", ExchangeFee: -cashDelta, PnLGross: true})
	h.state.Strategies[id].Cash += cashDelta
}

func lvRequest(h *sjHarness, id, out string) ledgerInProcessRequest {
	part := partitionFor(h.cfg.Strategies[0])
	for _, sc := range h.cfg.Strategies {
		if sc.ID == id {
			part = partitionFor(sc)
		}
	}
	return ledgerInProcessRequest{Store: h.store, Journal: h.j, Config: h.cfg, ConfigPath: h.cfgPath, Partition: part, StrategyID: id, OutputPath: out}
}

func lvReadDoc(t *testing.T, path string) lvDoc {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var d lvDoc
	if err := json.Unmarshal(data, &d); err != nil {
		t.Fatal(err)
	}
	return d
}

type lvHold struct {
	reached chan struct{}
	release chan struct{}
}

func lvHoldAt(t *testing.T, point string) *lvHold {
	t.Helper()
	h := &lvHold{reached: make(chan struct{}), release: make(chan struct{})}
	prev := ledgerViewFault
	fired := false
	ledgerViewFault = func(p string) error {
		if p == point && !fired {
			fired = true
			close(h.reached)
			<-h.release
		}
		return nil
	}
	t.Cleanup(func() { ledgerViewFault = prev })
	return h
}

func (lh *lvHold) wait(t *testing.T) {
	t.Helper()
	select {
	case <-lh.reached:
	case <-time.After(10 * time.Second):
		t.Fatal("the ledger read never reached its hold point")
	}
}

type lvResult struct {
	res ledgerInProcessResult
	err error
}

func lvExportAsync(ctx context.Context, req ledgerInProcessRequest) chan lvResult {
	done := make(chan lvResult, 1)
	go func() {
		res, err := exportLedgerInProcess(ctx, req)
		done <- lvResult{res, err}
	}()
	return done
}

func lvAwait(t *testing.T, done chan lvResult) lvResult {
	t.Helper()
	select {
	case r := <-done:
		return r
	case <-time.After(20 * time.Second):
		t.Fatal("the in-process export did not finish")
	}
	return lvResult{}
}

func lvAssertNoArtifact(t *testing.T, out string) {
	t.Helper()
	if _, err := os.Lstat(out); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a failed export must leave no artifact at %s (err %v)", out, err)
	}
	entries, err := os.ReadDir(filepath.Dir(out))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".staging") {
			t.Fatalf("a failed export left the staging file %s", e.Name())
		}
	}
	if n := ledgerViewOpenHandles.Load(); n != 0 {
		t.Fatalf("%d ledger read handles are still open after a failed export", n)
	}
}

func lvAssertCheckpoint(t *testing.T, h *sjHarness) {
	t.Helper()
	var busy, logFrames, checkpointed int
	if err := h.store.primary().db.QueryRow("PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &logFrames, &checkpointed); err != nil {
		t.Fatal(err)
	}
	if busy != 0 {
		t.Fatalf("a released ledger read must not hold back a truncating checkpoint, got busy=%d", busy)
	}
}

func TestLedgerViewSealedJournalRowsAndCutsVerify(t *testing.T) {
	h, _ := lvStart(t, sjStrategy("hl-a", 1000, nil))
	lvTrade(h, "hl-a", time.Now().UTC().Add(-time.Hour), -1)
	h.runCycle()
	h.runCycle()
	if err := h.reload(func(p string) { sjWriteConfig(t, p, h.dir, nil, sjStrategy("hl-a", 1500, nil)) }); err != nil {
		t.Fatal(err)
	}
	h.runCycle()
	lvTrade(h, "hl-a", time.Now().UTC(), -2)
	h.runCycle()
	out := filepath.Join(t.TempDir(), "export.json")
	res, err := exportLedgerInProcess(context.Background(), lvRequest(h, "hl-a", out))
	if err != nil {
		t.Fatal(err)
	}
	doc := lvReadDoc(t, res.Path)
	ev := doc.AdoptedEvidence
	if doc.SourceKind != ledgerSourceInProcess || ev.Status != ledgerStatusAvailable || ev.RowDigests != ledgerJournalRowDigestsOK || ev.Binding != ledgerJournalBindingCandidate {
		t.Fatalf("a sealed journal must export available, digest-verified, candidate-bound evidence, got kind=%s status=%s digests=%s binding=%s", doc.SourceKind, ev.Status, ev.RowDigests, ev.Binding)
	}
	if ev.OwnerBinding == nil || ev.SealBinding == nil || ev.Owner == nil || len(ev.Revisions) != 2 || len(ev.Segments) != 2 {
		t.Fatalf("the evidence must carry the owner, both revisions and both segments, got %+v", ev)
	}
	for _, s := range ev.Segments {
		if !s.Valid {
			t.Fatalf("a writer-sealed segment must be valid, got %+v", s)
		}
	}
	if len(ev.CutChecks) != 2 {
		t.Fatalf("each proven anchor must carry a cut check, got %d", len(ev.CutChecks))
	}
	for _, c := range ev.CutChecks {
		if !c.Match || len(c.LateRows) != 0 {
			t.Fatalf("an untouched ledger must reproduce every anchor cut, got %+v", c)
		}
	}
	if res.Events != 2 || len(doc.Events) != 2 {
		t.Fatalf("both booked rows must export, got %d", res.Events)
	}
}

func TestLedgerViewOneReadViewWhileTradingCommits(t *testing.T) {
	t.Setenv("HYPERLIQUID_SECRET_KEY", "0x"+strings.Repeat("1", 64))
	h, db := lvStart(t, lvLiveStrategy("hl-live"))
	lvTrade(h, "hl-live", time.Now().UTC().Add(-time.Hour), -1)
	h.runCycle()
	raw := sjOpenRaw(t, db)
	if _, err := raw.Exec(`INSERT INTO wallet_transfers (platform, account, time_ms, kind, amount_usd, dedup_id) VALUES ('hyperliquid', '0xa', 1, 'funding_orphan', -0.5, 'before')`); err != nil {
		t.Fatal(err)
	}
	before := len(sjBoundaries(t, db, "hl-live"))
	hold := lvHoldAt(t, ledgerViewFaultAfterFirstPage)
	out := filepath.Join(t.TempDir(), "export.json")
	done := lvExportAsync(context.Background(), lvRequest(h, "hl-live", out))
	hold.wait(t)
	cycleDone := make(chan struct{})
	go func() {
		lvTrade(h, "hl-live", time.Now().UTC(), -3)
		h.runCycle()
		if _, err := raw.Exec(`INSERT INTO wallet_transfers (platform, account, time_ms, kind, amount_usd, dedup_id) VALUES ('hyperliquid', '0xa', 2, 'funding_orphan', -0.7, 'during')`); err != nil {
			t.Error(err)
		}
		close(cycleDone)
	}()
	select {
	case <-cycleDone:
	case <-time.After(15 * time.Second):
		t.Fatal("a trading save and a wallet write must commit while a ledger read is held")
	}
	var trades int
	if err := raw.QueryRow(`SELECT COUNT(*) FROM trades WHERE strategy_id = 'hl-live'`).Scan(&trades); err != nil || trades != 2 {
		t.Fatalf("the concurrent trade must be committed, got %d (%v)", trades, err)
	}
	if after := len(sjBoundaries(t, db, "hl-live")); after != before+1 {
		t.Fatalf("the concurrent cycle must seal a new boundary, got %d then %d", before, after)
	}
	close(hold.release)
	r := lvAwait(t, done)
	if r.err != nil {
		t.Fatalf("the held read must finish from its own view: %v", r.err)
	}
	doc := lvReadDoc(t, r.res.Path)
	if len(doc.Events) != 1 {
		t.Fatalf("the artifact must hold only the trade committed before the read, got %d events", len(doc.Events))
	}
	if len(doc.WalletOrphanContext.Records) != 1 || doc.WalletOrphanContext.Records[0].DedupID != "before" {
		t.Fatalf("the wallet section must come from the same view, got %+v", doc.WalletOrphanContext.Records)
	}
	total := 0
	for _, s := range doc.AdoptedEvidence.Segments {
		total += int(s.Boundaries)
	}
	if total != before {
		t.Fatalf("the journal section must come from the same view: %d boundaries exported, %d existed at read start", total, before)
	}
	lvAssertCheckpoint(t, h)
}

func TestLedgerViewAdoptionRaceRefusesPublication(t *testing.T) {
	h, _ := lvStart(t, sjStrategy("hl-a", 1000, nil))
	h.runCycle()
	hold := lvHoldAt(t, ledgerViewFaultBeforeJournal)
	out := filepath.Join(t.TempDir(), "export.json")
	done := lvExportAsync(context.Background(), lvRequest(h, "hl-a", out))
	hold.wait(t)
	if err := h.reload(func(p string) { sjWriteConfig(t, p, h.dir, nil, sjStrategy("hl-a", 1700, nil)) }); err != nil {
		t.Fatal(err)
	}
	close(hold.release)
	r := lvAwait(t, done)
	if !errors.Is(r.err, errLedgerViewRace) {
		t.Fatalf("an adoption during the read must refuse publication, got %v", r.err)
	}
	lvAssertNoArtifact(t, out)
}

func TestLedgerViewLimitsReleaseTheHandleAndLeaveNoArtifact(t *testing.T) {
	h, _ := lvStart(t, sjStrategy("hl-a", 1000, nil))
	lvTrade(h, "hl-a", time.Now().UTC().Add(-time.Hour), -1)
	lvTrade(h, "hl-a", time.Now().UTC().Add(-30*time.Minute), -1)
	h.runCycle()
	dir := t.TempDir()

	t.Run("row_budget", func(t *testing.T) {
		out := filepath.Join(dir, "budget.json")
		req := lvRequest(h, "hl-a", out)
		req.Limits.MaxRows = 1
		_, err := exportLedgerInProcess(context.Background(), req)
		if !errors.Is(err, errLedgerViewBudget) {
			t.Fatalf("want the row budget error, got %v", err)
		}
		lvAssertNoArtifact(t, out)
		lvAssertCheckpoint(t, h)
	})
	t.Run("artifact_size", func(t *testing.T) {
		out := filepath.Join(dir, "size.json")
		req := lvRequest(h, "hl-a", out)
		req.Limits.MaxArtifactBytes = 64
		_, err := exportLedgerInProcess(context.Background(), req)
		if !errors.Is(err, errLedgerViewArtifactSize) {
			t.Fatalf("want the artifact size error, got %v", err)
		}
		lvAssertNoArtifact(t, out)
		lvAssertCheckpoint(t, h)
	})
	t.Run("transaction_age", func(t *testing.T) {
		out := filepath.Join(dir, "age.json")
		prev := ledgerViewFault
		ledgerViewFault = func(p string) error {
			if p == ledgerViewFaultAfterFirstPage {
				time.Sleep(300 * time.Millisecond)
			}
			return nil
		}
		defer func() { ledgerViewFault = prev }()
		req := lvRequest(h, "hl-a", out)
		req.Limits.TxAge = 50 * time.Millisecond
		_, err := exportLedgerInProcess(context.Background(), req)
		if !errors.Is(err, errLedgerViewDeadline) {
			t.Fatalf("want the transaction age error, got %v", err)
		}
		lvAssertNoArtifact(t, out)
		lvAssertCheckpoint(t, h)
	})
	t.Run("cancellation", func(t *testing.T) {
		out := filepath.Join(dir, "cancel.json")
		hold := lvHoldAt(t, ledgerViewFaultAfterFirstPage)
		ctx, cancel := context.WithCancel(context.Background())
		done := lvExportAsync(ctx, lvRequest(h, "hl-a", out))
		hold.wait(t)
		cancel()
		close(hold.release)
		r := lvAwait(t, done)
		if !errors.Is(r.err, context.Canceled) {
			t.Fatalf("want cancellation, got %v", r.err)
		}
		lvAssertNoArtifact(t, out)
		lvAssertCheckpoint(t, h)
	})
	t.Run("busy_slot", func(t *testing.T) {
		first := filepath.Join(dir, "first.json")
		second := filepath.Join(dir, "second.json")
		hold := lvHoldAt(t, ledgerViewFaultAfterFirstPage)
		done := lvExportAsync(context.Background(), lvRequest(h, "hl-a", first))
		hold.wait(t)
		req := lvRequest(h, "hl-a", second)
		req.Limits.ConnWait = 50 * time.Millisecond
		_, err := exportLedgerInProcess(context.Background(), req)
		if !errors.Is(err, errLedgerViewBusy) {
			t.Fatalf("a second concurrent read must be refused as busy, got %v", err)
		}
		if _, statErr := os.Lstat(second); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("the refused read must leave no artifact")
		}
		close(hold.release)
		if r := lvAwait(t, done); r.err != nil {
			t.Fatalf("the held read must still finish: %v", r.err)
		}
		lvAssertNoArtifact(t, second)
		lvAssertCheckpoint(t, h)
	})
}

func TestLedgerViewOwnershipAndSealBinding(t *testing.T) {
	h, _ := lvStart(t, sjStrategy("hl-a", 1000, nil), sjStrategy("hl-b", 1000, nil))
	h.runCycle()
	ctx := context.Background()
	sc := h.cfg.Strategies[0]

	opened := ledgerViewHandlesOpened.Load()
	_, err := h.store.ReadLedgerView(ctx, ledgerViewRequest{ProcessID: sc.ID, Partition: livePartition, Kind: ledgerSourceInProcess, Candidate: &settingsJournalCandidate{}})
	if !errors.Is(err, errLedgerViewOwnership) || ledgerViewHandlesOpened.Load() != opened {
		t.Fatalf("a wrong partition must be refused before any file opens, got %v (opened %d -> %d)", err, opened, ledgerViewHandlesOpened.Load())
	}
	_, err = exportLedgerInProcess(ctx, ledgerInProcessRequest{Store: h.store, Journal: h.j, Config: h.cfg, Partition: livePartition, StrategyID: sc.ID, OutputPath: filepath.Join(t.TempDir(), "x.json")})
	if !errors.Is(err, errLedgerViewOwnership) {
		t.Fatalf("the export must refuse a wrong partition as ownership, got %v", err)
	}

	cand := h.j.exportCandidate(sc.ID)
	if cand.LastSealed == nil {
		t.Fatal("the harness must have sealed a boundary")
	}
	read := func(c settingsJournalCandidate) error {
		_, err := h.store.ReadLedgerView(ctx, ledgerViewRequest{ProcessID: sc.ID, Partition: partitionFor(sc), Kind: ledgerSourceInProcess, Candidate: &c})
		return err
	}
	if err := read(cand); err != nil {
		t.Fatalf("the published candidate must bind: %v", err)
	}
	stale := cand
	seal := *cand.LastSealed
	seal.RecordDigest = strings.Repeat("0", 64)
	stale.LastSealed = &seal
	if err := read(stale); !errors.Is(err, errLedgerViewStaleSeal) {
		t.Fatalf("an altered seal digest must be refused as stale, got %v", err)
	}
	seal = *cand.LastSealed
	seal.BoundarySeq += 7
	stale.LastSealed = &seal
	if err := read(stale); !errors.Is(err, errLedgerViewStaleSeal) {
		t.Fatalf("a seal the view lacks must be refused as stale, got %v", err)
	}
	other := cand
	other.Token.OwnerKey = h.j.exportCandidate("hl-b").Token.OwnerKey
	if err := read(other); !errors.Is(err, errLedgerViewOwnership) {
		t.Fatalf("another strategy's owner must be refused, got %v", err)
	}
	pending := cand
	pending.Token.AdoptionPending = true
	if err := read(pending); !errors.Is(err, errLedgerViewRace) {
		t.Fatalf("a pending adoption must be refused as a race, got %v", err)
	}
	h.j.retire(sc, "test_retirement")
	h.settle()
	retired := h.j.exportCandidate(sc.ID)
	if err := read(retired); !errors.Is(err, errLedgerViewOwnership) {
		t.Fatalf("a retired owner must be refused, got %v", err)
	}
}

func TestLedgerViewAbsentJournalIsExplicit(t *testing.T) {
	h, _ := lvStart(t, sjStrategy("hl-a", 1000, nil))
	h.runCycle()
	req := lvRequest(h, "hl-a", filepath.Join(t.TempDir(), "nil.json"))
	req.Journal = nil
	res, err := exportLedgerInProcess(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	ev := lvReadDoc(t, res.Path).AdoptedEvidence
	if ev.Status != ledgerStatusUnavailable || ev.Reason == nil || *ev.Reason != ledgerJournalReasonNotRunning {
		t.Fatalf("a missing journal must export unavailable journal_not_running evidence, got %+v", ev)
	}
}

func TestLedgerViewUnknownSourceSealsNoCoverage(t *testing.T) {
	sjSetSource(t, "")
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	sjWriteConfig(t, cfgPath, dir, nil, sjStrategy("hl-a", 1000, nil))
	h := sjStart(t, dir, cfgPath)
	t.Cleanup(h.stop)
	h.runCycle()
	h.runCycle()
	res, err := exportLedgerInProcess(context.Background(), lvRequest(h, "hl-a", filepath.Join(t.TempDir(), "unknown.json")))
	if err != nil {
		t.Fatal(err)
	}
	ev := lvReadDoc(t, res.Path).AdoptedEvidence
	if ev.Status != ledgerStatusUnavailable || ev.Reason == nil || *ev.Reason != ledgerJournalReasonNoSeal || len(ev.Segments) != 0 {
		t.Fatalf("an unstamped build must export no sealed coverage, got %+v", ev)
	}
	found := false
	for _, g := range ev.Gaps {
		if g["reason"] == settingsGapUnknownSource {
			found = true
		}
	}
	if !found {
		t.Fatalf("the evidence must name the unknown_source reason, got gaps %+v", ev.Gaps)
	}
}
