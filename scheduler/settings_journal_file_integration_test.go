package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func sjCapacity(t *testing.T, mutate func(l *settingsJournalCapacityLimits)) {
	t.Helper()
	prev := settingsJournalCapacity
	next := prev
	next.retry, next.checkpointWait = 10*time.Millisecond, time.Millisecond
	next.growth, next.reserveFloor, next.marginFloor, next.marginPerState = 1<<20, 1<<20, 1<<20, 0
	if mutate != nil {
		mutate(&next)
	}
	settingsJournalCapacity = next
	t.Cleanup(func() { settingsJournalCapacity = prev })
}

func sjFreeSpace(t *testing.T) *atomic.Uint64 {
	t.Helper()
	free := &atomic.Uint64{}
	free.Store(1 << 40)
	prev := settingsJournalReadSpace
	settingsJournalReadSpace = func(string) (stateDiskSpace, error) {
		return stateDiskSpace{Available: free.Load(), TotalBlocks: 1 << 30}, nil
	}
	t.Cleanup(func() { settingsJournalReadSpace = prev })
	return free
}

func sjFault(t *testing.T, fn func(point string, role storageRole) error) {
	t.Helper()
	var mu sync.Mutex
	prev := settingsJournalFault
	settingsJournalFault = func(point string, role storageRole) error {
		mu.Lock()
		defer mu.Unlock()
		return fn(point, role)
	}
	t.Cleanup(func() { settingsJournalFault = prev })
}

type sjPair struct {
	*sjHarness
	db, lab string
}

func sjTwoFiles(t *testing.T) *sjPair {
	t.Helper()
	sjSetSource(t, sjTestCommit)
	sjCoalesce(t, 0)
	dir := t.TempDir()
	p := &sjPair{db: filepath.Join(dir, "state.db"), lab: filepath.Join(dir, "lab.db")}
	cfgPath := filepath.Join(dir, "config.json")
	root := map[string]interface{}{"paper_sources": []map[string]interface{}{{"id": "lab", "db_file": p.lab}}}
	sjWriteConfig(t, cfgPath, dir, root, sjStrategy("hl-ev", 1000, nil), sjStrategy("hl-lab", 800, map[string]interface{}{"paper_source": "lab"}))
	p.sjHarness = sjStart(t, dir, cfgPath)
	return p
}

func (p *sjPair) again(t *testing.T) {
	t.Helper()
	p.sjHarness = sjStart(t, p.dir, p.cfgPath)
}

func (h *sjHarness) trade(id string) {
	lvBook(h, id, Trade{Timestamp: time.Now().UTC(), PositionID: fmt.Sprintf("p%d", h.cycle), Side: "buy", Quantity: 0.01, Price: 60000, Value: 600, ExchangeFee: 0.45})
}

func (h *sjHarness) cycleOK() {
	h.t.Helper()
	for part, err := range h.runCycle() {
		if err != nil {
			h.t.Fatalf("a cycle save must succeed, %s: %v", partitionLabel(part), err)
		}
	}
}

func (h *sjHarness) saveOnly() *settingsJournalCyclePlan {
	h.t.Helper()
	h.cycle++
	plan := h.j.prepareCycle(h.cfg, h.cfg.Strategies, h.state, h.cycle)
	out := h.store.SaveAllCycle(h.state, plan.probe)
	for part, err := range out {
		if err != nil {
			h.t.Fatalf("a cycle save must succeed, %s: %v", partitionLabel(part), err)
		}
	}
	plan.finish(out)
	return plan
}

func (h *sjHarness) fileStatus(role storageRole) settingsJournalFileStatus {
	for _, f := range h.j.status().Files {
		if f.Role == string(role) {
			return f
		}
	}
	h.t.Fatalf("no status for %s", role)
	return settingsJournalFileStatus{}
}

func (h *sjHarness) requireReason(role storageRole, code string) {
	h.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		st := h.fileStatus(role)
		if !st.Available && strings.HasPrefix(st.Reason, code) {
			return
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("the %s journal must report %s, got %+v", role, code, st)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func sjTradeRows(t *testing.T, path, id string) int {
	t.Helper()
	var n int
	if err := sjOpenRaw(t, path).QueryRow(`SELECT COUNT(*) FROM trades WHERE strategy_id = ?`, id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (h *sjHarness) exportBoth(id string) (inProcess, captured ledgerAdoptedEvidence) {
	h.t.Helper()
	read := func(path string) ledgerAdoptedEvidence {
		data, err := os.ReadFile(path)
		if err != nil {
			h.t.Fatal(err)
		}
		var doc struct {
			Adopted ledgerAdoptedEvidence `json:"adopted_evidence"`
			Events  []json.RawMessage     `json:"events"`
		}
		if err := json.Unmarshal(data, &doc); err != nil {
			h.t.Fatal(err)
		}
		if booked := len(h.state.Strategies[id].TradeHistory); len(doc.Events) != booked {
			h.t.Fatalf("an export must carry every booked row, got %d of %d", len(doc.Events), booked)
		}
		return doc.Adopted
	}
	req := lvRequest(h, id, filepath.Join(h.t.TempDir(), "in_process.json"))
	if _, err := exportLedgerInProcess(context.Background(), req); err != nil {
		h.t.Fatalf("in-process export: %v", err)
	}
	inProcess = read(req.OutputPath)
	manifest := ctlCaptureSnapshot(h.t, h, h.cfgPath, nil)
	out := filepath.Join(h.t.TempDir(), "captured.json")
	if rc := runLedgerExport([]string{"--manifest", manifest, "--partition", req.Partition.String(), "--strategy", id, "--output", out}); rc != 0 {
		h.t.Fatalf("capture export exited %d", rc)
	}
	return inProcess, read(out)
}

func (h *sjHarness) requireWithheld(id, reason string) {
	h.t.Helper()
	a, b := h.exportBoth(id)
	for kind, ev := range map[string]ledgerAdoptedEvidence{"in-process": a, "capture": b} {
		if ev.Status != ledgerStatusUnavailable || ev.Reason == nil || *ev.Reason != reason || len(ev.Segments) != 0 {
			h.t.Fatalf("the %s export must withhold the evidence with %s, got %s %v", kind, reason, ev.Status, ledgerText(ev.Reason))
		}
	}
}

func ledgerText(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func sjCopyFile(t *testing.T, src, dst string) {
	t.Helper()
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestSettingsJournalFileSavesCommitWhileTheJournalWriterIsHeld(t *testing.T) {
	p := sjTwoFiles(t)
	defer p.stop()
	p.cycleOK()
	hold := sjHoldJournal(t, p.db)
	p.trade("hl-ev")
	p.saveOnly()
	if n := sjTradeRows(t, p.db, "hl-ev"); n != 1 {
		t.Fatalf("a cycle save must commit while the journal writer is held, %d trades are stored", n)
	}
	p.trade("hl-ev")
	if err := p.store.SavePartition(p.state, defaultPaperPartition); err != nil {
		t.Fatalf("a partition save must commit while the journal writer is held: %v", err)
	}
	p.trade("hl-ev")
	for part, err := range p.store.SaveAll(p.state) {
		if err != nil {
			t.Fatalf("a full save must commit while the journal writer is held, %s: %v", partitionLabel(part), err)
		}
	}
	if n := sjTradeRows(t, p.db, "hl-ev"); n != 3 {
		t.Fatalf("each save must commit before the journal writer is released, %d of 3 trades are stored", n)
	}
	p.settle()
	hold.Rollback()
	if got := sjBoundaries(t, p.lab, "hl-lab"); len(got) != 2 {
		t.Fatalf("the other journal must keep recording, got %d boundaries", len(got))
	}
	p.cycleOK()
	b := sjBoundaries(t, p.db, "hl-ev")
	if last := b[len(b)-1]; last.Extends || last.Anchor.Status != settingsJournalAnchorProven {
		t.Fatalf("recording must resume with a new proven segment, got %+v", last)
	}
	if got := sjGapReasons(t, p.db, "hl-ev"); !sjContains(got, settingsGapAppendFailed) {
		t.Fatalf("the lost boundary must leave a gap, got %v", got)
	}
}

func TestSettingsJournalFileCapacityLimitStopsOnlyTheJournal(t *testing.T) {
	for name, limits := range map[string][2]int64{"soft limit": {400, 90}, "page limit": {95, 400}} {
		t.Run(name, func(t *testing.T) {
			sjCapacity(t, func(l *settingsJournalCapacityLimits) { l.maxPages, l.softPages = limits[0], limits[1] })
			p := sjTwoFiles(t)
			defer p.stop()
			reached := false
			for i := 0; i < 400 && !reached; i++ {
				p.trade("hl-ev")
				p.cycleOK()
				reached = strings.HasPrefix(p.fileStatus(storageRolePrimary).Reason, journalReasonCapacityLimit)
			}
			if !reached {
				t.Fatalf("the journal must reach its limit, got %+v", p.fileStatus(storageRolePrimary))
			}
			for i := 0; i < 100 && name == "soft limit"; i++ {
				if st := p.fileStatus(storageRolePrimary); st.Available || !strings.HasPrefix(st.Reason, journalReasonCapacityLimit) {
					t.Fatalf("check %d: the status must stay at the limit while normal records are refused, got %+v", i, st)
				}
				time.Sleep(2 * time.Millisecond)
			}
			p.trade("hl-ev")
			p.cycleOK()
			if n := sjTradeRows(t, p.db, "hl-ev"); n != int(p.cycle) {
				t.Fatalf("every trade must be saved beside a full journal, got %d of %d", n, p.cycle)
			}
			if size := settingsJournalFileSize(settingsJournalPath(p.db)); size > limits[0]*settingsJournalPageBytes {
				t.Fatalf("the journal file holds %d bytes, its limit is %d pages", size, limits[0])
			}
			if name == "soft limit" && !sjContains(sjGapReasons(t, p.db, "hl-ev"), settingsGapAppendFailed) {
				t.Fatal("a gap row must still fit above the soft limit")
			}
		})
	}
}

func TestSettingsJournalFileUnusableCompanionLeavesTradingAlone(t *testing.T) {
	cases := map[string]struct {
		damage func(t *testing.T, state, journal string)
		reason string
	}{
		"missing": {func(t *testing.T, _, journal string) {
			if err := os.Remove(journal); err != nil {
				t.Fatal(err)
			}
		}, journalReasonMissing},
		"truncated": {func(t *testing.T, _, journal string) {
			if err := os.Truncate(journal, 9000); err != nil {
				t.Fatal(err)
			}
		}, journalReasonDamaged},
		"not a database": {func(t *testing.T, _, journal string) {
			if err := os.WriteFile(journal, bytes.Repeat([]byte("no database "), 1000), 0o600); err != nil {
				t.Fatal(err)
			}
		}, journalReasonDamaged},
		"symbolic link to the state file": {func(t *testing.T, state, journal string) {
			if err := errors.Join(os.Remove(journal), os.Symlink(state, journal)); err != nil {
				t.Fatal(err)
			}
		}, journalReasonPathAlias},
		"hard link to the state file": {func(t *testing.T, state, journal string) {
			if err := errors.Join(os.Remove(journal), os.Link(state, journal)); err != nil {
				t.Fatal(err)
			}
		}, journalReasonPathAlias},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			p := sjTwoFiles(t)
			p.trade("hl-ev")
			p.cycleOK()
			p.cycleOK()
			p.stop()
			journal := settingsJournalPath(p.db)
			c.damage(t, p.db, journal)
			p.again(t)
			defer p.stop()
			p.trade("hl-ev")
			p.cycleOK()
			p.requireReason(storageRolePrimary, c.reason)
			if n := sjTradeRows(t, p.db, "hl-ev"); n != 2 {
				t.Fatalf("trades must stay whole, got %d of 2", n)
			}
			var tables int
			if err := sjOpenRaw(t, p.db).QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name LIKE 'journal_%'`).Scan(&tables); err != nil || tables != 0 {
				t.Fatalf("the journal must write nothing through an alias, %d tables (%v)", tables, err)
			}
			if c.reason == journalReasonMissing {
				if _, err := os.Lstat(journal); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("a lost journal must never be created again (%v)", err)
				}
			}
			if got := sjBoundaries(t, p.lab, "hl-lab"); len(got) != 3 || !p.fileStatus(paperSourceRole("lab")).Available {
				t.Fatalf("the other journal must keep recording, got %d boundaries", len(got))
			}
			if c.reason != journalReasonPathAlias {
				p.requireWithheld("hl-ev", c.reason)
			}
		})
	}
	t.Run("removed while the scheduler runs", func(t *testing.T) {
		p := sjTwoFiles(t)
		defer p.stop()
		p.cycleOK()
		if err := os.Remove(settingsJournalPath(p.db)); err != nil {
			t.Fatal(err)
		}
		p.cycleOK()
		p.requireReason(storageRolePrimary, journalReasonMissing)
		p.trade("hl-ev")
		p.cycleOK()
		if n := sjTradeRows(t, p.db, "hl-ev"); n != 1 {
			t.Fatalf("trades must stay whole, got %d of 1", n)
		}
	})
}

func TestSettingsJournalFileLockHeldElsewhereRecovers(t *testing.T) {
	sjCapacity(t, nil)
	p := sjTwoFiles(t)
	p.cycleOK()
	p.stop()
	lock, err := acquireStateDBLockAs(settingsJournalPath(p.db), "")
	if err != nil {
		t.Fatal(err)
	}
	p.again(t)
	defer p.stop()
	p.requireReason(storageRolePrimary, journalReasonLockHeld)
	p.trade("hl-ev")
	p.cycleOK()
	if n := sjTradeRows(t, p.db, "hl-ev"); n != 1 {
		t.Fatalf("a save must commit while another process owns the journal, got %d trades", n)
	}
	lock.Release()
	p.awaitJournals()
	p.cycleOK()
	b := sjBoundaries(t, p.db, "hl-ev")
	if len(b) != 2 || b[1].Extends || b[1].Anchor.Status != settingsJournalAnchorProven {
		t.Fatalf("recording must resume with a new proven segment, got %+v", b)
	}
	if got := sjGapReasons(t, p.db, "hl-ev"); !sjContains(got, settingsGapOwnerUnavailable) {
		t.Fatalf("the time without a journal must leave a gap, got %v", got)
	}
}

func TestSettingsJournalFileStampFailureNeverFailsASave(t *testing.T) {
	p := sjTwoFiles(t)
	defer p.stop()
	p.cycleOK()
	sdb := p.store.file(storageRolePrimary)
	var pages int
	if err := sdb.db.QueryRow(`PRAGMA page_count`).Scan(&pages); err != nil {
		t.Fatal(err)
	}
	if _, err := sdb.db.Exec(fmt.Sprintf(`PRAGMA max_page_count = %d`, pages+8)); err != nil {
		t.Fatal(err)
	}
	var stampErr error
	stateStampFault = func(role storageRole, tx *sql.Tx) error {
		if role != storageRolePrimary {
			return nil
		}
		_, stampErr = tx.Exec(`INSERT INTO state_commits (slot, commit_seq, commit_id, commit_run_id) VALUES (5000, 5000, hex(zeroblob(200000)), '')`)
		return stampErr
	}
	defer func() { stateStampFault = func(storageRole, *sql.Tx) error { return nil } }()
	p.trade("hl-ev")
	p.cycleOK()
	if sqlitePrimaryCode(stampErr) != 13 {
		t.Fatalf("the stamp must meet a full database, got %v", stampErr)
	}
	p.trade("hl-ev")
	p.cycleOK()
	stateStampFault = func(storageRole, *sql.Tx) error { return nil }
	if n := sjTradeRows(t, p.db, "hl-ev"); n != 2 {
		t.Fatalf("a save without a stamp must store each trade once, got %d of 2", n)
	}
	if got := sjBoundaries(t, p.db, "hl-ev"); len(got) != 1 {
		t.Fatalf("an unstamped save must seal nothing, got %d boundaries", len(got))
	}
	p.cycleOK()
	b := sjBoundaries(t, p.db, "hl-ev")
	if len(b) != 2 || b[1].Extends || b[1].Receipt.CommitID == "" || !sjContains(sjGapReasons(t, p.db, "hl-ev"), settingsGapStampFailed) {
		t.Fatalf("the next stamped save must start a new segment after a named gap, got %+v", b)
	}
	if got := sjBoundaries(t, p.lab, "hl-lab"); len(got) != 4 || !got[3].Extends {
		t.Fatalf("the other file must keep its segment, got %+v", got)
	}
}

func TestSettingsJournalFileReloadAndShutdownStayBoundedWhileBlocked(t *testing.T) {
	p := sjTwoFiles(t)
	p.cycleOK()
	hold := sjHoldJournal(t, p.db)
	defer hold.Rollback()
	began := time.Now()
	if err := p.reload(func(path string) {
		raw, _ := os.ReadFile(path)
		os.WriteFile(path, bytes.Replace(raw, []byte(`"capital": 1000`), []byte(`"capital": 1500`), 1), 0o600)
	}); err != nil {
		t.Fatal(err)
	}
	if p.state.Strategies["hl-ev"].Cash != 1500 {
		t.Fatalf("the reload must apply, cash is %v", p.state.Strategies["hl-ev"].Cash)
	}
	p.saveOnly()
	p.stop()
	if took := time.Since(began); took > 2*settingsJournalFlushTimeout+settingsJournalAppendTimeout {
		t.Fatalf("a blocked journal must not extend a reload and a stop, they took %s", took)
	}
}

func TestSettingsJournalFileBlockedJournalReleasesPinnedViews(t *testing.T) {
	entered, unblock := make(chan struct{}), make(chan struct{})
	var armed atomic.Bool
	var once sync.Once
	prev := settingsJournalFault
	settingsJournalFault = func(point string, _ storageRole) error {
		if point == "append" && armed.Load() {
			once.Do(func() { close(entered); <-unblock })
		}
		return nil
	}
	defer func() { settingsJournalFault = prev }()
	p := sjTwoFiles(t)
	jf := p.j.files[storageRolePrimary]
	released := func(why string) {
		t.Helper()
		deadline := time.Now().Add(settingsJournalReadTimeout)
		for jf.pins.Stats().InUse > 0 {
			if time.Now().After(deadline) {
				t.Fatalf("%s must release the pinned view", why)
			}
			time.Sleep(time.Millisecond)
		}
	}
	hold := sjHoldJournal(t, p.db)
	for i := 0; i < 4; i++ {
		p.saveOnly()
		released("a blocked journal")
	}
	armed.Store(true)
	p.j.noteCash(p.cfg.Strategies[0], "probe", nil, 1)
	p.saveOnly()
	<-entered
	for len(p.j.queue) < cap(p.j.queue) {
		p.j.queue <- settingsJournalInput{kind: settingsInputSync, sync: "none", done: make(chan struct{})}
	}
	dropped := p.j.dropped.Load()
	p.saveOnly()
	if p.j.dropped.Load() == dropped {
		t.Fatal("the full queue must drop the boundary")
	}
	released("a full queue")
	close(unblock)
	hold.Rollback()
	for len(p.j.queue) > 0 {
		time.Sleep(time.Millisecond)
	}
	p.cycleOK()
	p.cycle++
	plan := p.j.prepareCycle(p.cfg, p.cfg.Strategies, p.state, p.cycle)
	p.store.SaveAllCycle(p.state, plan.probe)
	plan.releaseUnused()
	released("an unused plan")
	p.stop()
	if n := jf.pins.Stats().OpenConnections; n != 0 {
		t.Fatalf("a stop must close every pinned view, %d connections remain", n)
	}
}

func TestSettingsJournalFileReserveStopsEveryJournalAndRecovers(t *testing.T) {
	sjCapacity(t, nil)
	free := sjFreeSpace(t)
	p := sjTwoFiles(t)
	defer p.stop()
	p.cycleOK()
	free.Store(1 << 20)
	p.trade("hl-ev")
	p.cycleOK()
	p.requireReason(storageRolePrimary, journalReasonStateReserve)
	p.requireReason(paperSourceRole("lab"), journalReasonStateReserve)
	points := func(path string) (n int) {
		if err := sjOpenJournal(t, path).QueryRow(`SELECT MAX(append_seq) FROM journal_points`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := [2]int{points(p.db), points(p.lab)}
	p.cycleOK()
	if after := [2]int{points(p.db), points(p.lab)}; after != before || sjTradeRows(t, p.db, "hl-ev") != 1 {
		t.Fatalf("no journal may write below the reserve and saves continue, points %v became %v", before, after)
	}
	free.Store(1 << 40)
	p.cycleOK()
	for _, path := range []string{p.db, p.lab} {
		id := map[string]string{p.db: "hl-ev", p.lab: "hl-lab"}[path]
		if b := sjBoundaries(t, path, id); b[len(b)-1].Extends || b[len(b)-1].Anchor.Status != settingsJournalAnchorProven {
			t.Fatalf("recording must resume with a new segment in %s, got %+v", path, b)
		}
	}
	if st := p.fileStatus(storageRolePrimary); !st.Available || st.Pair == "" {
		t.Fatalf("status must show the recovered journal, got %+v", st)
	}
}

func TestSettingsJournalFileAllocationStaysInsideTheLimits(t *testing.T) {
	const maxPages, logMax, growth = 600, 512 << 10, 256 << 10
	sjCapacity(t, func(l *settingsJournalCapacityLimits) {
		l.maxPages, l.softPages, l.logTry, l.logMax, l.batchRows, l.growth, l.checkpointWait = maxPages, maxPages-40, 128<<10, logMax, 20, growth, 2*time.Second
	})
	sjPruneLimits(t, nil)
	a := sjAgedFile(t, 60)
	sjEmbedJournal(t, a.db)
	h := a.start(t)
	defer h.stop()
	h.j.startRetention(30)
	path := settingsJournalPath(a.db)
	check := func() {
		t.Helper()
		main, wal, shm := settingsJournalFileSize(path), settingsJournalFileSize(path+"-wal"), settingsJournalFileSize(path+"-shm")
		if main > maxPages*settingsJournalPageBytes || wal > logMax+growth || shm > 64<<10 {
			t.Fatalf("the journal holds main=%d log=%d shared=%d bytes", main, wal, shm)
		}
	}
	reader := func() *sql.Tx {
		tx, err := sjOpenJournal(t, a.db).Begin()
		if err != nil {
			t.Fatal(err)
		}
		var n int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM settings_journal_boundaries`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return tx
	}
	at := settingsJournalNow()
	step := func(n int) {
		for i := 0; i < n; i++ {
			at = at.Add(time.Minute)
			a.clk.ns.Store(at.UnixNano())
			h.cycleOK()
			check()
		}
	}
	step(5)
	h.awaitJournals()
	tx := reader()
	step(120)
	limited := h.fileStatus(storageRolePrimary)
	tx.Rollback()
	for deadline := time.Now().Add(30 * time.Second); strings.HasPrefix(h.fileStatus(storageRolePrimary).Reason, journalReasonLogLimit) && time.Now().Before(deadline); {
		step(1)
		time.Sleep(50 * time.Millisecond)
	}
	if !strings.HasPrefix(limited.Reason, journalReasonLogLimit) && !strings.HasPrefix(limited.Reason, journalReasonCapacityLimit) {
		t.Fatalf("a reader that holds the log must stop growth with a reason, got %+v", limited)
	}
	if st := h.fileStatus(storageRolePrimary); strings.HasPrefix(st.Reason, journalReasonLogLimit) {
		t.Fatalf("the log must shrink after the reader ends, got %+v", st)
	}
}

type sjSource struct {
	dir, cfgPath string
	rows         map[string]int64
}

func sjEmbeddedSource(t *testing.T) *sjSource {
	t.Helper()
	sjSetSource(t, sjTestCommit)
	sjCoalesce(t, 0)
	s := &sjSource{dir: t.TempDir(), rows: map[string]int64{}}
	s.cfgPath = filepath.Join(s.dir, "config.json")
	sjWriteConfig(t, s.cfgPath, s.dir, nil, sjStrategy("hl-ev", 1000, nil), sjStrategy("hl-b", 1000, nil))
	h := sjStart(t, s.dir, s.cfgPath)
	h.observe = true
	h.trade("hl-ev")
	for i := 0; i < 5; i++ {
		h.cycleOK()
	}
	h.stop()
	db := filepath.Join(s.dir, "state.db")
	sjEmbedJournal(t, db)
	raw := sjOpenRaw(t, db)
	for _, spec := range settingsJournalAllTables() {
		var n int64
		if err := raw.QueryRow(`SELECT COUNT(*) FROM ` + spec.name).Scan(&n); err != nil {
			t.Fatal(err)
		}
		s.rows[spec.name] = n
	}
	raw.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
	raw.Close()
	return s
}

func (s *sjSource) clone(t *testing.T) (dir, cfgPath, db string) {
	t.Helper()
	dir = t.TempDir()
	cfgPath, db = filepath.Join(dir, "config.json"), filepath.Join(dir, "state.db")
	sjWriteConfig(t, cfgPath, dir, nil, sjStrategy("hl-ev", 1000, nil), sjStrategy("hl-b", 1000, nil))
	sjCopyFile(t, filepath.Join(s.dir, "state.db"), db)
	return dir, cfgPath, db
}

func (s *sjSource) requireOnce(t *testing.T, db string) {
	t.Helper()
	state, journal := sjOpenRaw(t, db), sjOpenJournal(t, db)
	for _, spec := range settingsJournalAllTables() {
		same, err := verifySettingsJournalSource(t.Context(), state, journal, spec, nil)
		if err != nil {
			t.Fatal(err)
		}
		var inRange int64
		if err := state.QueryRow(`SELECT COALESCE(MAX(rowid), 0) FROM ` + spec.name).Scan(&inRange); err != nil {
			t.Fatal(err)
		}
		var copied int64
		if err := journal.QueryRow(`SELECT COUNT(*) FROM `+spec.name+` WHERE rowid <= ?`, inRange).Scan(&copied); err != nil {
			t.Fatal(err)
		}
		if same != s.rows[spec.name] || copied != same {
			t.Fatalf("%s: %d source rows, %d verified, %d in the journal file", spec.name, s.rows[spec.name], same, copied)
		}
	}
}

func TestSettingsJournalFileMigrationSurvivesAStopAtEachStep(t *testing.T) {
	sjCapacity(t, func(l *settingsJournalCapacityLimits) { l.batchRows = 4 })
	src := sjEmbeddedSource(t)
	durable := func(point string) bool {
		for _, prefix := range []string{"fence_", "create_", "copy_", "verify_", "phase_"} {
			if strings.HasPrefix(point, prefix) {
				return true
			}
		}
		return false
	}
	var points []string
	func() {
		dir, cfgPath, db := src.clone(t)
		sjFault(t, func(point string, _ storageRole) error {
			if durable(point) && !slices.Contains(points, point) {
				points = append(points, point)
			}
			return nil
		})
		h := sjStart(t, dir, cfgPath)
		h.awaitJournals()
		h.cycleOK()
		h.stop()
		src.requireOnce(t, db)
	}()
	if len(points) < 4+5*len(settingsJournalAllTables()) {
		t.Fatalf("the migration must pass every durable step, got %v", points)
	}
	for _, stop := range points {
		dir, cfgPath, db := src.clone(t)
		stopped := false
		prev := settingsJournalFault
		var mu sync.Mutex
		settingsJournalFault = func(point string, _ storageRole) error {
			mu.Lock()
			defer mu.Unlock()
			if stopped || point == stop {
				stopped = true
				return errors.New("the process stopped at " + stop)
			}
			return nil
		}
		h := sjStart(t, dir, cfgPath)
		for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(time.Millisecond) {
			mu.Lock()
			done := stopped
			mu.Unlock()
			if done {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s was not reached", stop)
			}
		}
		h.trade("hl-ev")
		h.cycleOK()
		h.j.halt()
		h.crash()
		mu.Lock()
		settingsJournalFault = prev
		mu.Unlock()
		h = sjStart(t, dir, cfgPath)
		h.awaitJournals()
		h.cycleOK()
		h.stop()
		src.requireOnce(t, db)
		if n := sjTradeRows(t, db, "hl-ev"); n != 2 {
			t.Fatalf("%s: a stopped migration must leave each trade once, got %d of 2", stop, n)
		}
		if b := sjBoundaries(t, db, "hl-ev"); b[len(b)-1].Extends || b[len(b)-1].Anchor.Status != settingsJournalAnchorProven {
			t.Fatalf("%s: recording must start a new proven segment, got %+v", stop, b[len(b)-1])
		}
	}
}

func TestSettingsJournalFileMigrationStopsOnAConflict(t *testing.T) {
	sjCapacity(t, func(l *settingsJournalCapacityLimits) { l.batchRows = 4 })
	src := sjEmbeddedSource(t)
	dir, cfgPath, db := src.clone(t)
	stop := errors.New("the process stopped")
	var hit atomic.Bool
	sjFault(t, func(point string, _ storageRole) error {
		if hit.Load() || point == "copy_after:settings_journal_boundaries" {
			hit.Store(true)
			return stop
		}
		return nil
	})
	h := sjStart(t, dir, cfgPath)
	for !hit.Load() {
		time.Sleep(time.Millisecond)
	}
	h.crash()
	settingsJournalFault = func(string, storageRole) error { return nil }
	raw := sjOpenJournal(t, db)
	for _, q := range []string{`DROP TRIGGER settings_journal_boundaries_no_update`, `UPDATE settings_journal_boundaries SET book_cash = book_cash + 1 WHERE id = 1`} {
		if _, err := raw.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	raw.Close()
	h = sjStart(t, dir, cfgPath)
	defer h.stop()
	h.requireReason(storageRolePrimary, journalReasonMigrationClash)
	h.cycleOK()
	state := sjOpenRaw(t, db)
	for table, want := range src.rows {
		var n int64
		if err := state.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil || n != want {
			t.Fatalf("a conflict must leave the source whole, %s holds %d of %d (%v)", table, n, want, err)
		}
	}
	if ev, _ := h.exportBoth("hl-ev"); ev.Status != ledgerStatusUnavailable || ledgerText(ev.Reason) != journalReasonMigrationClash {
		t.Fatalf("an export must name the conflict, got %s %q", ev.Status, ledgerText(ev.Reason))
	}
}

func TestSettingsJournalFileMigrationWaitsForSpace(t *testing.T) {
	sjCapacity(t, nil)
	free := sjFreeSpace(t)
	src := sjEmbeddedSource(t)
	dir, cfgPath, db := src.clone(t)
	free.Store(1 << 20)
	h := sjStart(t, dir, cfgPath)
	h.requireReason(storageRolePrimary, journalReasonMigrationSpace)
	h.cycleOK()
	_, captured := h.exportBoth("hl-ev")
	if captured.Status != ledgerStatusAvailable || captured.Pair.Basis != journalBasisEmbedded || len(captured.Segments) == 0 {
		t.Fatalf("the embedded journal must stay readable, got %s %s", captured.Status, captured.Pair.Basis)
	}
	h.stop()
	if _, err := os.Lstat(settingsJournalPath(db)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("no journal file may exist before the fence (%v)", err)
	}
	free.Store(1 << 40)
	h = sjStart(t, dir, cfgPath)
	h.awaitJournals()
	h.cycleOK()
	h.stop()
	src.requireOnce(t, db)
	var version string
	if err := sjOpenRaw(t, db).QueryRow(`SELECT value FROM settings_journal_meta WHERE key = 'schema_version'`).Scan(&version); err != nil || version != settingsJournalFenceVersion {
		t.Fatalf("the embedded journal must be fenced, got %q (%v)", version, err)
	}
	if _, err := sjOpenRaw(t, db).Exec(`UPDATE settings_journal_meta SET value = '1' WHERE key = 'schema_version'`); err == nil {
		t.Fatal("the fence must keep its update guard")
	}
}

func sjEmbeddedPages(t *testing.T, db string) (used, journal int64) {
	t.Helper()
	raw := sjOpenRaw(t, db)
	used, err := settingsJournalUsedPages(t.Context(), raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := raw.QueryRow(`SELECT COUNT(*) FROM dbstat WHERE name IN (SELECT name FROM sqlite_master WHERE tbl_name LIKE 'settings_journal_%')`).Scan(&journal); err != nil {
		t.Fatal(err)
	}
	return used, journal
}

func TestSettingsJournalFileMoveThatCannotFitIsNeverFenced(t *testing.T) {
	src := sjEmbeddedSource(t)
	dir, cfgPath, db := src.clone(t)
	_, pages := sjEmbeddedPages(t, db)
	sjCapacity(t, func(l *settingsJournalCapacityLimits) { l.maxPages, l.softPages = pages+40, pages-1 })
	h := sjStart(t, dir, cfgPath)
	h.requireReason(storageRolePrimary, journalReasonMigrationLarge)
	if st := h.fileStatus(storageRolePrimary); !strings.Contains(st.Reason, "reset --leave-source --apply") {
		t.Fatalf("the reason must name the operator action, got %q", st.Reason)
	}
	h.trade("hl-ev")
	h.cycleOK()
	_, captured := h.exportBoth("hl-ev")
	if captured.Status != ledgerStatusAvailable || captured.Pair.Basis != journalBasisEmbedded || len(captured.Segments) == 0 {
		t.Fatalf("the embedded journal must stay readable, got %s %s", captured.Status, captured.Pair.Basis)
	}
	h.stop()
	if _, err := os.Lstat(settingsJournalPath(db)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("no journal file may exist without the fence (%v)", err)
	}
	var version string
	if err := sjOpenRaw(t, db).QueryRow(`SELECT value FROM settings_journal_meta WHERE key = 'schema_version'`).Scan(&version); err != nil || version != settingsJournalSchemaVersion {
		t.Fatalf("a move that cannot fit must not fence the embedded journal, got %q (%v)", version, err)
	}
	if rc := sjCommand(t, "reset", "--config", cfgPath, "--apply"); rc != 1 {
		t.Fatalf("a reset that copies the old tables must refuse too, exit %d", rc)
	}
	if rc := sjCommand(t, "reset", "--config", cfgPath, "--leave-source", "--apply"); rc != 0 {
		t.Fatalf("the named action must succeed, exit %d", rc)
	}
	settingsJournalCapacity.softPages, settingsJournalCapacity.maxPages = 1<<20-1, 1<<20
	h = sjStart(t, dir, cfgPath)
	defer h.stop()
	h.awaitJournals()
	h.cycleOK()
	if a, _ := h.exportBoth("hl-ev"); a.Status != ledgerStatusAvailable || len(a.Segments) != 1 {
		t.Fatalf("recording must start again in an empty journal, got %s with %d segments", a.Status, len(a.Segments))
	}
	if n := sjTradeRows(t, db, "hl-ev"); n != 2 {
		t.Fatalf("trades must stay whole, got %d of 2", n)
	}
}

func TestSettingsJournalFileMoveRunsBesideALargeStateFile(t *testing.T) {
	src := sjEmbeddedSource(t)
	dir, cfgPath, db := src.clone(t)
	raw := sjOpenRaw(t, db)
	if _, err := raw.Exec(`CREATE TABLE other_records AS SELECT zeroblob(8000000) AS body`); err != nil {
		t.Fatal(err)
	}
	raw.Close()
	used, pages := sjEmbeddedPages(t, db)
	limit := pages + 60
	if used < 4*limit {
		t.Fatalf("the state file must be far above the limit, it uses %d pages of %d", used, limit)
	}
	sjCapacity(t, func(l *settingsJournalCapacityLimits) { l.maxPages, l.softPages = limit+200, limit })
	h := sjStart(t, dir, cfgPath)
	h.awaitJournals()
	h.cycleOK()
	h.stop()
	src.requireOnce(t, db)
}

func TestSettingsJournalFileFencedMoveAtThePageLimitIsFinal(t *testing.T) {
	src := sjEmbeddedSource(t)
	dir, cfgPath, db := src.clone(t)
	_, pages := sjEmbeddedPages(t, db)
	sjCapacity(t, func(l *settingsJournalCapacityLimits) { l.batchRows = 4 })
	var opens atomic.Int64
	sjFault(t, func(point string, _ storageRole) error {
		if point == "copy_before:settings_journal_boundaries" {
			return errors.New("the process stopped")
		}
		return nil
	})
	h := sjStart(t, dir, cfgPath)
	h.requireReason(storageRolePrimary, journalReasonUnavailable)
	h.crash()
	settingsJournalFault = func(point string, _ storageRole) error {
		if point == "open" {
			opens.Add(1)
		}
		return nil
	}
	settingsJournalCapacity.maxPages, settingsJournalCapacity.softPages = pages/2, pages/2-1
	for start := int64(1); start <= 2; start++ {
		h = sjStart(t, dir, cfgPath)
		h.requireReason(storageRolePrimary, journalReasonMigrationLarge)
		h.trade("hl-ev")
		h.cycleOK()
		time.Sleep(30 * settingsJournalCapacity.retry)
		if st := h.fileStatus(storageRolePrimary); !strings.Contains(st.Reason, "reset --leave-source --apply") || opens.Load() != start {
			t.Fatalf("start %d must name the action and never try again, %d opens, status %+v", start, opens.Load(), st)
		}
		h.stop()
	}
	state := sjOpenRaw(t, db)
	for table, want := range src.rows {
		var n int64
		if err := state.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil || n != want {
			t.Fatalf("the old tables must stay whole, %s holds %d of %d (%v)", table, n, want, err)
		}
	}
	state.Close()
	if rc := sjCommand(t, "reset", "--config", cfgPath, "--leave-source", "--apply"); rc != 0 {
		t.Fatalf("the named action must succeed, exit %d", rc)
	}
	settingsJournalCapacity.softPages, settingsJournalCapacity.maxPages = 1<<20-1, 1<<20
	h = sjStart(t, dir, cfgPath)
	defer h.stop()
	h.awaitJournals()
	h.cycleOK()
	if n := sjTradeRows(t, db, "hl-ev"); n != 3 {
		t.Fatalf("trades must stay whole, got %d of 3", n)
	}
}

func TestSettingsJournalFileFullStateEndsWhenRetentionFreesSpace(t *testing.T) {
	sjPruneLimits(t, nil)
	a := sjAgedFile(t, 60)
	used, err := settingsJournalUsedPages(t.Context(), sjOpenJournal(t, a.db))
	if err != nil {
		t.Fatal(err)
	}
	sjCapacity(t, func(l *settingsJournalCapacityLimits) { l.maxPages, l.softPages = used+200, used })
	h := a.start(t)
	defer h.stop()
	h.cycleOK()
	h.requireReason(storageRolePrimary, journalReasonCapacityLimit)
	h.j.startRetention(30)
	for deadline := time.Now().Add(30 * time.Second); !h.fileStatus(storageRolePrimary).Available; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("retention must free the journal, got %+v", h.fileStatus(storageRolePrimary))
		}
	}
	h.cycleOK()
	if n := sjRunRows(t, a.db, "settings_journal_boundaries", "hl-ev", h.j.runID); n != 1 {
		t.Fatalf("a full journal takes no normal record and an available one takes the next, got %d of 1", n)
	}
}

func sjCommand(t *testing.T, args ...string) int {
	t.Helper()
	return runSettingsJournalCommand(args)
}

func TestSettingsJournalFileDropSourceContinuesAfterAStop(t *testing.T) {
	src := sjEmbeddedSource(t)
	dir, cfgPath, db := src.clone(t)
	h := sjStart(t, dir, cfgPath)
	h.awaitJournals()
	h.cycleOK()
	h.cycleOK()
	if rc := sjCommand(t, "drop-source", "--config", cfgPath, "--apply"); rc != 1 {
		t.Fatalf("a running scheduler must refuse the removal, exit %d", rc)
	}
	h.stop()
	tables := func() (n int) {
		if err := sjOpenRaw(t, db).QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name LIKE 'settings_journal_%'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	all := len(settingsJournalAllTables())
	if rc := sjCommand(t, "drop-source", "--config", cfgPath); rc != 0 || tables() != all {
		t.Fatalf("a dry run must change nothing, exit %d with %d tables", rc, tables())
	}
	settingsJournalFault = func(point string, _ storageRole) error {
		if point == "drop:settings_journal_gaps" {
			return errors.New("the process stopped")
		}
		return nil
	}
	rc := sjCommand(t, "drop-source", "--config", cfgPath, "--apply")
	settingsJournalFault = func(string, storageRole) error { return nil }
	if n := tables(); rc != 1 || n == all || n == 1 {
		t.Fatalf("the stop must leave a part of the tables, exit %d with %d tables", rc, n)
	}
	if rc := sjCommand(t, "drop-source", "--config", cfgPath, "--apply"); rc != 0 || tables() != 1 {
		t.Fatalf("the next run must finish and keep the fence, exit %d with %d tables", rc, tables())
	}
	h = sjStart(t, dir, cfgPath)
	defer h.stop()
	h.cycleOK()
	for table, want := range src.rows {
		var n int64
		if err := sjOpenJournal(t, db).QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil || n < want {
			t.Fatalf("%s: the journal file must keep the history, %d of %d (%v)", table, n, want, err)
		}
	}
	if a, b := h.exportBoth("hl-ev"); a.Status != ledgerStatusAvailable || b.Status != ledgerStatusAvailable {
		t.Fatalf("the evidence must stay available, got %s and %s", a.Status, b.Status)
	}
}

func TestSettingsJournalFileRestoreOfOneFileIsDetected(t *testing.T) {
	saveBoth := func(t *testing.T, p *sjPair, label string) (state, journal string) {
		state, journal = filepath.Join(p.dir, label+"-state.keep"), filepath.Join(p.dir, label+"-journal.keep")
		sjCopyFile(t, p.db, state)
		sjCopyFile(t, settingsJournalPath(p.db), journal)
		return state, journal
	}
	run := func(t *testing.T, p *sjPair) {
		p.trade("hl-ev")
		for i := 0; i < 3; i++ {
			p.cycleOK()
		}
		p.stop()
	}
	start := func(t *testing.T) (*sjPair, string, string) {
		p := sjTwoFiles(t)
		run(t, p)
		state, journal := saveBoth(t, p, "old")
		p.again(t)
		run(t, p)
		return p, state, journal
	}
	withheld := func(t *testing.T, p *sjPair, reason string) {
		t.Helper()
		p.again(t)
		defer p.stop()
		p.requireReason(storageRolePrimary, reason)
		p.cycleOK()
		p.requireWithheld("hl-ev", reason)
		if !p.fileStatus(paperSourceRole("lab")).Available {
			t.Fatal("the other journal must stay available")
		}
	}
	t.Run("older state file", func(t *testing.T) {
		p, state, _ := start(t)
		sjCopyFile(t, state, p.db)
		withheld(t, p, journalReasonStateOlder)
	})
	t.Run("older journal file", func(t *testing.T) {
		p, _, journal := start(t)
		sjCopyFile(t, journal, settingsJournalPath(p.db))
		withheld(t, p, journalReasonJournalOlder)
	})
	t.Run("journal of another file", func(t *testing.T) {
		p, _, _ := start(t)
		sjCopyFile(t, settingsJournalPath(p.lab), settingsJournalPath(p.db))
		withheld(t, p, journalReasonForeign)
	})
	t.Run("journal of another branch", func(t *testing.T) {
		p, state, journal := start(t)
		_, branch := saveBoth(t, p, "branch")
		sjCopyFile(t, state, p.db)
		sjCopyFile(t, journal, settingsJournalPath(p.db))
		p.again(t)
		run(t, p)
		sjCopyFile(t, branch, settingsJournalPath(p.db))
		withheld(t, p, journalReasonDiverged)
	})
	t.Run("matched older pair", func(t *testing.T) {
		p, state, journal := start(t)
		sjCopyFile(t, state, p.db)
		sjCopyFile(t, journal, settingsJournalPath(p.db))
		p.again(t)
		defer p.stop()
		p.cycleOK()
		a, b := p.exportBoth("hl-ev")
		for _, ev := range []ledgerAdoptedEvidence{a, b} {
			if ev.Status != ledgerStatusAvailable || len(ev.Segments) != 2 || !ev.CutChecks[0].Match {
				t.Fatalf("a matched restore must keep its proof, got %s with %d segments", ev.Status, len(ev.Segments))
			}
		}
		if got := sjGapReasons(t, p.db, "hl-ev"); sjContains(got, settingsGapUnobservedRun) {
			t.Fatalf("a matched restore has no unobserved run, got %v", got)
		}
	})
	t.Run("run without a journal", func(t *testing.T) {
		p := sjTwoFiles(t)
		run(t, p)
		settingsJournalFault = func(point string, role storageRole) error {
			if point == "open" && role == storageRolePrimary {
				return errors.New("injected open failure")
			}
			return nil
		}
		p.again(t)
		run(t, p)
		settingsJournalFault = func(string, storageRole) error { return nil }
		p.again(t)
		defer p.stop()
		p.cycleOK()
		if got := sjGapReasons(t, p.db, "hl-ev"); !sjContains(got, settingsGapUnobservedRun) {
			t.Fatalf("a run that the journal never saw must leave a gap, got %v", got)
		}
		if got := sjGapReasons(t, p.lab, "hl-lab"); sjContains(got, settingsGapUnobservedRun) {
			t.Fatalf("the other journal saw every run, got %v", got)
		}
		if v := p.j.strategyView("hl-ev"); v.LastGap == nil || v.LastGap.Cause != settingsGapUnobservedRun {
			t.Fatalf("status must name the unobserved run, got %+v", v.LastGap)
		}
	})
}

func TestSettingsJournalFileResetRecoversALostJournal(t *testing.T) {
	p := sjTwoFiles(t)
	p.trade("hl-ev")
	p.cycleOK()
	p.cycleOK()
	first := p.j.files[storageRolePrimary].current().fileID
	p.stop()
	journal := settingsJournalPath(p.db)
	if err := os.Rename(journal, journal+".lost"); err != nil {
		t.Fatal(err)
	}
	p.again(t)
	p.requireReason(storageRolePrimary, journalReasonMissing)
	p.cycleOK()
	args := []string{"reset", "--config", p.cfgPath, "--role", "primary"}
	if rc := sjCommand(t, append(args, "--apply")...); rc != 1 {
		t.Fatalf("a running scheduler must refuse a reset, exit %d", rc)
	}
	p.stop()
	if rc := sjCommand(t, "reset", "--config", p.cfgPath, "--apply"); rc != 1 {
		t.Fatalf("a reset must name one of several state files, exit %d", rc)
	}
	if rc := sjCommand(t, args...); rc != 0 {
		t.Fatalf("a dry run must succeed, exit %d", rc)
	}
	p.again(t)
	p.requireReason(storageRolePrimary, journalReasonMissing)
	p.stop()
	if rc := sjCommand(t, append(args, "--apply")...); rc != 0 {
		t.Fatalf("the reset must succeed, exit %d", rc)
	}
	p.again(t)
	defer p.stop()
	p.awaitJournals()
	p.trade("hl-ev")
	p.cycleOK()
	if next := p.j.files[storageRolePrimary].current().fileID; next == first || next == "" {
		t.Fatalf("a new history needs a new file identity, got %q after %q", next, first)
	}
	a, b := p.exportBoth("hl-ev")
	for _, ev := range []ledgerAdoptedEvidence{a, b} {
		if ev.Status != ledgerStatusAvailable || len(ev.Segments) != 1 || !ev.CutChecks[0].Match {
			t.Fatalf("the new history must be provable from its first anchor, got %s with %d segments", ev.Status, len(ev.Segments))
		}
	}
	if n := sjTradeRows(t, p.db, "hl-ev"); n != 2 {
		t.Fatalf("a reset must keep each trade once, got %d of 2", n)
	}
}

func TestSettingsJournalFileExportProvesAnOlderPinnedView(t *testing.T) {
	p := sjTwoFiles(t)
	defer p.stop()
	p.trade("hl-ev")
	p.cycleOK()
	p.cycleOK()
	hold := lvHoldAt(t, ledgerViewFaultBetweenViews)
	out := filepath.Join(t.TempDir(), "export.json")
	done := lvExportAsync(context.Background(), lvRequest(p.sjHarness, "hl-ev", out))
	hold.wait(t)
	p.trade("hl-ev")
	for i := 0; i < 3; i++ {
		p.cycleOK()
	}
	close(hold.release)
	if res := lvAwait(t, done); res.err != nil {
		t.Fatalf("an export beside saves must succeed: %v", res.err)
	}
	ev := lvReadDoc(t, out).AdoptedEvidence
	if ev.Status != ledgerStatusAvailable || ledgerText(ev.Pair.Relation) != journalRelationPrefix {
		t.Fatalf("an older pinned view must be proven through the journal points, got %s %q", ev.Status, ledgerText(ev.Pair.Relation))
	}
	if last := ev.Segments[len(ev.Segments)-1]; last.MaxBoundarySeq != 2 || !ev.CutChecks[0].Match {
		t.Fatalf("the evidence must come from the pinned view alone, got boundary %d", last.MaxBoundarySeq)
	}
}

func sjDirectoryState(t *testing.T, dir string) string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasSuffix(e.Name(), "-shm") {
			raw = nil
		}
		fmt.Fprintf(&b, "%s %d %x\n", e.Name(), len(raw), sha256.Sum256(raw))
	}
	return b.String()
}

func TestSettingsJournalFileInspectionChangesNothing(t *testing.T) {
	p := sjTwoFiles(t)
	p.trade("hl-ev")
	p.cycleOK()
	p.cycleOK()
	inspect := func(when string) {
		t.Helper()
		before := sjDirectoryState(t, p.dir)
		if rc := runStorageInspect([]string{"--config", p.cfgPath}); rc != 0 {
			t.Fatalf("%s: storage-inspect exited %d", when, rc)
		}
		if rc := sjCommand(t, "inspect", "--config", p.cfgPath, "--json"); rc != 0 {
			t.Fatalf("%s: settings-journal inspect exited %d", when, rc)
		}
		if after := sjDirectoryState(t, p.dir); after != before {
			t.Fatalf("%s: inspection changed the files\nbefore\n%s\nafter\n%s", when, before, after)
		}
	}
	p.settle()
	inspect("running")
	p.stop()
	inspect("stopped")
	cfg := sjLoad(t, p.cfgPath)
	si, err := inspectStorageLayoutForConfig(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	addSettingsJournalInspection(&si, cfg, openStateDBInspect)
	for _, f := range si.Files {
		if sj := f.SettingsJournal; sj == nil || sj.File == nil || !sj.File.Accepted || sj.File.SizeBytes == 0 || sj.RowTotals["settings_journal_boundaries"] != 2 {
			t.Fatalf("inspection must read the journal file of %s, got %+v", f.Role, sj)
		}
	}
	if err := os.Remove(settingsJournalPath(p.db)); err != nil {
		t.Fatal(err)
	}
	if rc := runStorageInspect([]string{"--config", p.cfgPath}); rc != 0 {
		t.Fatalf("a lost journal must not change the ownership verdict, exit %d", rc)
	}
}

func sjPrunedRuns(t *testing.T, path string) (n int) {
	t.Helper()
	if err := sjOpenJournal(t, path).QueryRow(`SELECT COUNT(*) FROM settings_journal_prunes`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestSettingsJournalFileExportsStayValidBesideSavesReloadsAndPrunes(t *testing.T) {
	sjPruneLimits(t, nil)
	a := sjAgedFile(t, 60)
	h := a.start(t)
	defer h.stop()
	h.awaitJournals()
	h.cycleOK()
	stop, done := make(chan struct{}), make(chan error, 1)
	part := partitionFor(h.cfg.Strategies[0])
	var exports atomic.Int64
	go func() {
		for {
			select {
			case <-stop:
				done <- nil
				return
			default:
			}
			cand := h.j.exportCandidate("hl-ev")
			view, err := h.store.ReadLedgerView(t.Context(), ledgerViewRequest{ProcessID: "hl-ev", Partition: part, Kind: ledgerSourceInProcess, Candidate: &cand})
			switch {
			case errors.Is(err, errLedgerViewRace), errors.Is(err, errLedgerViewBusy):
				continue
			case err != nil:
				done <- err
				return
			}
			if ev := view.Journal; ev.Status != ledgerStatusAvailable || ev.RowDigests != ledgerJournalRowDigestsOK {
				done <- fmt.Errorf("evidence %s %s", ev.Status, ledgerText(ev.Reason))
				return
			}
			exports.Add(1)
		}
	}()
	h.j.startRetention(30)
	at := settingsJournalNow()
	for i := 0; i < 40 || exports.Load() < 5 || sjPrunedRuns(t, a.db) == 0; i++ {
		if i > 2000 {
			t.Fatal("no export finished beside the saves")
		}
		at = at.Add(time.Minute)
		a.clk.ns.Store(at.UnixNano())
		h.trade("hl-ev")
		h.cycleOK()
		if i%10 == 5 {
			capital := 1000 + float64(i)
			if err := h.reload(func(p string) {
				sjWriteConfig(t, p, h.dir, nil, sjStrategy("hl-ev", capital, nil), sjStrategy("hl-idle", 1500, nil))
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	close(stop)
	if err := <-done; err != nil {
		t.Fatalf("an export beside saves, reloads and retention must stay valid: %v", err)
	}
}

func TestSettingsJournalFileOldCaptureReadsTheEmbeddedJournal(t *testing.T) {
	src := sjEmbeddedSource(t)
	dir, cfgPath, _ := src.clone(t)
	settingsJournalFault = func(point string, _ storageRole) error {
		if point == "fence_before" {
			return errors.New("the migration waits")
		}
		return nil
	}
	defer func() { settingsJournalFault = func(string, storageRole) error { return nil } }()
	h := sjStart(t, dir, cfgPath)
	defer h.stop()
	manifest := ctlCaptureSnapshot(t, h, cfgPath, nil)
	raw, err := os.ReadFile(manifest)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	doc["manifest_version"] = 1
	for _, f := range doc["files"].([]any) {
		delete(f.(map[string]any), "journal")
	}
	raw, _ = json.Marshal(doc)
	if err := os.WriteFile(manifest, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "export.json")
	if rc := runLedgerExport([]string{"--manifest", manifest, "--partition", partitionFor(h.cfg.Strategies[0]).String(), "--strategy", "hl-ev", "--output", out}); rc != 0 {
		t.Fatalf("a version 1 capture must stay readable, exit %d", rc)
	}
	ev := lvReadDoc(t, out).AdoptedEvidence
	if ev.Status != ledgerStatusAvailable || ev.Pair.Basis != journalBasisEmbedded || len(ev.Segments) != 1 || !ev.CutChecks[0].Match {
		t.Fatalf("a version 1 capture must give its embedded evidence, got %s basis %s with %d segments", ev.Status, ev.Pair.Basis, len(ev.Segments))
	}
}

func TestSettingsJournalFileSameStoredOwnerInTwoFilesStaysApart(t *testing.T) {
	sjSetSource(t, sjTestCommit)
	sjCoalesce(t, 0)
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	root := map[string]interface{}{"paper_sources": []map[string]interface{}{{"id": "lab", "db_file": filepath.Join(dir, "lab.db")}}}
	sjWriteConfig(t, cfgPath, dir, root, sjStrategy("hl-ev", 1000, nil),
		sjStrategy("hl-lab", 800, map[string]interface{}{"paper_source": "lab", "storage_strategy_id": "hl-ev"}))
	h := sjStart(t, dir, cfgPath)
	defer h.stop()
	h.trade("hl-ev")
	h.cycleOK()
	h.trade("hl-lab")
	h.cycleOK()
	seen := map[string]bool{}
	for id, capital := range map[string]float64{"hl-ev": 1000, "hl-lab": 800} {
		a, b := h.exportBoth(id)
		for _, ev := range []ledgerAdoptedEvidence{a, b} {
			if ev.Status != ledgerStatusAvailable || len(ev.Segments) != 1 || !ev.CutChecks[0].Match || ev.Pair.JournalID == nil {
				t.Fatalf("%s: each file must prove its own owner, got %s %s", id, ev.Status, ledgerText(ev.Reason))
			}
			if got := ev.CashEvents[0]["after_cash"]; got != capital {
				t.Fatalf("%s: the evidence must come from its own file, seed cash %v", id, got)
			}
		}
		if *a.Pair.JournalID != *b.Pair.JournalID || seen[*a.Pair.JournalID] {
			t.Fatalf("%s: both exports must name the journal of the owner's own file", id)
		}
		seen[*a.Pair.JournalID] = true
	}
}
