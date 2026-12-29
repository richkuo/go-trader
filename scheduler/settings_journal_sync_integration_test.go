package main

import (
	"errors"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"
)

func TestSettingsJournalSyncNeverConfirmsLostEvidence(t *testing.T) {
	t.Setenv("TMPDIR", "/tmp")
	var hold, fail atomic.Bool
	entered, release := make(chan struct{}), make(chan struct{})
	prev := settingsJournalFault
	settingsJournalFault = func(point string, _ storageRole) error {
		if point == "append" && hold.CompareAndSwap(true, false) {
			close(entered)
			<-release
		}
		if point == "append_row:settings_journal_boundaries" && fail.Load() {
			return errors.New("injected append failure")
		}
		return nil
	}
	t.Cleanup(func() { settingsJournalFault = prev })
	p := sjTwoFiles(t)
	p.stop()
	sjCoalesce(t, time.Hour)
	p.again(t)
	defer func() { p.stop() }()
	p.observe = true
	p.awaitJournals()
	p.j.serveCaptureSync()

	ask := func(status, reason, ownerReason string) captureJournalSync {
		t.Helper()
		if runtime.GOOS != "linux" {
			return captureJournalSync{}
		}
		layout := p.store.Layout()
		var sources []captureSourceFile
		for _, spec := range layout.Files {
			src, err := inspectCaptureSource(spec)
			if err != nil {
				t.Fatal(err)
			}
			sources = append(sources, src)
		}
		var got captureJournalSync
		journals := got.request(layout, sources)
		snap, err := loadVerifiedLedgerSnapshot(ctlCaptureSnapshot(t, p.sjHarness, p.cfgPath, nil))
		if err != nil {
			t.Fatal(err)
		}
		got.confirm(snap.Dir, p.store.ident, snap.Manifest.Files, journals)
		if got.Status != status || got.Reason != reason {
			t.Fatalf("got %s (%s), want %s (%s): %+v", got.Status, got.Reason, status, reason, got.Owners)
		}
		for _, o := range got.Owners {
			if o.Reason != ownerReason {
				t.Fatalf("owner %s/%s has reason %q, want %q", o.Role, o.StorageID, o.Reason, ownerReason)
			}
		}
		return got
	}
	holdTails := func() {
		t.Helper()
		for range 3 {
			p.cycleOK()
		}
		for _, id := range []string{"hl-ev", "hl-lab"} {
			if p.j.strategyView(id).PendingTail == nil {
				t.Fatalf("%s must hold a record in memory", id)
			}
		}
	}

	fillQueue := func(blocker settingsJournalInput) {
		p.j.queue <- blocker
		for len(p.j.queue) > 0 {
			time.Sleep(time.Millisecond)
		}
		for len(p.j.queue) < cap(p.j.queue) {
			p.j.queue <- settingsJournalInput{kind: settingsInputSync, sync: "none", done: make(chan struct{})}
		}
	}
	dropCycle := func(release func()) {
		t.Helper()
		dropped := p.j.dropped.Load()
		p.saveOnly()
		if p.j.dropped.Load() != dropped+1 {
			t.Fatal("the full queue must drop the boundary")
		}
		release()
		for len(p.j.queue) > 0 {
			time.Sleep(time.Millisecond)
		}
	}
	laterInputs := func() {
		t.Helper()
		cash := p.state.Strategies["hl-ev"].Cash
		p.j.noteCash(p.cfg.Strategies[0], "startup_other_adjustment", &cash, cash)
		p.cfg.Strategies[1].Capital++
		if p.j.captureRuntime(p.cfg, "runtime_change") != 1 {
			t.Fatal("the fixture must send one later revision")
		}
		p.settle()
	}

	blocker := &settingsJournalCaptureInput{reply: make(chan journalSyncReply)}
	fillQueue(settingsJournalInput{kind: settingsInputCapture, capture: blocker})
	dropCycle(func() { <-blocker.reply })
	laterInputs()
	ask(journalSyncUnconfirmed, journalSyncOwnerIncomplete, journalSyncInputMissing)
	p.cycleOK()
	ask(journalSyncConfirmed, "", "")

	holdTails()
	want := p.j.strategyView("hl-lab").PendingTail.CoveredTo
	got := ask(journalSyncConfirmed, "", "")
	if runtime.GOOS == "linux" && (len(got.Owners) != 2 || got.Owners[1].StorageID != "hl-lab" || got.Owners[1].BoundaryAt != want) {
		t.Fatalf("the confirmation must name the newest cycle %s of both files, got %+v", want, got.Owners)
	}

	holdTails()
	hold.Store(true)
	view := p.j.strategyView("hl-ev")
	written, held := view.LastSealed.BoundaryAt, view.PendingTail.CoveredTo
	fillQueue(settingsJournalInput{kind: settingsInputSync, sync: "hl-ev", done: make(chan struct{})})
	<-entered
	ask(journalSyncUnconfirmed, journalSyncQueueFull, "")
	out := filepath.Join(t.TempDir(), "full.json")
	if _, err := exportLedgerInProcess(t.Context(), lvRequest(p.sjHarness, "hl-ev", out)); err != nil {
		t.Fatalf("an export must succeed while the queue is full: %v", err)
	}
	segs := lvReadDoc(t, out).AdoptedEvidence.Segments
	if len(segs) != 1 || written == held || segs[0].Last["boundary_at"] != written {
		t.Fatalf("the export must carry the older written coverage %s without the held %s, got %+v", written, held, segs)
	}
	dropCycle(func() { close(release) })
	ask(journalSyncUnconfirmed, journalSyncOwnerIncomplete, journalSyncInputMissing)
	laterInputs()
	ask(journalSyncUnconfirmed, journalSyncOwnerIncomplete, journalSyncInputMissing)

	holdTails()
	fail.Store(true)
	ask(journalSyncUnconfirmed, journalSyncOwnerIncomplete, settingsGapAppendFailed)
	fail.Store(false)
	p.cycleOK()
	ask(journalSyncConfirmed, "", "")
}
