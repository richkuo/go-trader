//go:build linux

package main

import (
	"errors"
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

	holdTails()
	want := p.j.strategyView("hl-lab").PendingTail.CoveredTo
	got := ask(journalSyncConfirmed, "", "")
	if len(got.Owners) != 2 || got.Owners[1].StorageID != "hl-lab" || got.Owners[1].BoundaryAt != want {
		t.Fatalf("the confirmation must name the newest cycle %s of both files, got %+v", want, got.Owners)
	}

	holdTails()
	hold.Store(true)
	p.j.queue <- settingsJournalInput{kind: settingsInputSync, sync: "hl-ev", done: make(chan struct{})}
	<-entered
	for len(p.j.queue) < cap(p.j.queue) {
		p.j.queue <- settingsJournalInput{kind: settingsInputSync, sync: "none", done: make(chan struct{})}
	}
	ask(journalSyncUnconfirmed, journalSyncQueueFull, "")
	p.cycle++
	plan := p.j.prepareCycle(p.cfg, p.cfg.Strategies, p.state, p.cycle)
	saved := p.store.SaveAllCycle(p.state, plan.probe)
	for part, err := range saved {
		if err != nil {
			t.Fatalf("the %s save must not wait for the journal: %v", part, err)
		}
	}
	plan.finish(saved)
	close(release)
	for len(p.j.queue) > 0 {
		time.Sleep(time.Millisecond)
	}
	ask(journalSyncUnconfirmed, journalSyncOwnerIncomplete, journalSyncInputMissing)

	holdTails()
	fail.Store(true)
	ask(journalSyncUnconfirmed, journalSyncOwnerIncomplete, settingsGapAppendFailed)
	fail.Store(false)
	p.cycleOK()
	ask(journalSyncConfirmed, "", "")
}
