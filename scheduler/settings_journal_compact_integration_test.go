package main

import (
	"bytes"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
)

func TestSettingsJournalFileCompactKeepsBookAndEvidence(t *testing.T) {
	free := sjFreeSpace(t)
	digest := func(path string) string { return missingOrFileDigest(t, path) }
	usable := func(dir, cfgPath, db string) {
		t.Helper()
		points := func() (n int) {
			if err := sjOpenJournal(t, db).QueryRow(`SELECT MAX(append_seq) FROM journal_points`).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}
		trades, recorded := sjTradeRows(t, db, "hl-ev"), points()
		h := sjStart(t, dir, cfgPath)
		defer h.stop()
		h.trade("hl-ev")
		h.cycleOK()
		h.cycleOK()
		if a, b := h.exportBoth("hl-ev"); a.Status != ledgerStatusAvailable || b.Status != ledgerStatusAvailable {
			t.Fatalf("the evidence must stay available, got %s %s and %s %s", a.Status, ledgerText(a.Reason), b.Status, ledgerText(b.Reason))
		}
		if n := sjTradeRows(t, db, "hl-ev"); n != trades+1 {
			t.Fatalf("a restart must keep %d trades and book one more, got %d", trades, n)
		}
		if n := points(); n <= recorded {
			t.Fatalf("the journal must record again, points %d then %d", recorded, n)
		}
	}
	compact := func(dir, cfgPath, kind, target, partner string) {
		t.Helper()
		before, other := settingsJournalFileSize(target), digest(partner)
		state := sjDirectoryState(t, dir)
		if rc := sjCommand(t, "compact", "--kind", kind, "--config", cfgPath); rc != 0 || sjDirectoryState(t, dir) != state {
			t.Fatalf("a dry run must change nothing, exit %d", rc)
		}
		if rc := sjCommand(t, "compact", "--kind", kind, "--config", cfgPath, "--apply"); rc != 0 || settingsJournalFileSize(target) >= before {
			t.Fatalf("the %s file must shrink, exit %d, %d then %d bytes", kind, rc, before, settingsJournalFileSize(target))
		}
		if digest(partner) != other {
			t.Fatalf("%s must not change", partner)
		}
		done := digest(target)
		if rc := sjCommand(t, "compact", "--kind", kind, "--config", cfgPath, "--apply"); rc != 0 || digest(target) != done {
			t.Fatalf("a second run must change nothing, exit %d", rc)
		}
	}

	src := sjEmbeddedSource(t)
	dir, cfgPath, db := src.clone(t)
	h := sjStart(t, dir, cfgPath)
	h.awaitJournals()
	h.cycleOK()
	h.cycleOK()
	args := []string{"compact", "--kind", "state", "--config", cfgPath, "--apply"}
	if rc := sjCommand(t, args...); rc != 1 {
		t.Fatalf("a running scheduler must refuse the run, exit %d", rc)
	}
	h.stop()
	if rc := sjCommand(t, "drop-source", "--config", cfgPath, "--apply"); rc != 0 {
		t.Fatalf("drop-source exited %d", rc)
	}
	refused := func(why string) {
		t.Helper()
		state := digest(db) + digest(settingsJournalPath(db))
		if rc := sjCommand(t, args...); rc != 1 || digest(db)+digest(settingsJournalPath(db)) != state {
			t.Fatalf("%s must refuse the run and change no file, exit %d", why, rc)
		}
		if _, err := os.Lstat(db + settingsJournalCompactSuffix); !os.IsNotExist(err) {
			t.Fatalf("%s must leave no copy (%v)", why, err)
		}
	}
	sjFault(t, func(point string, _ storageRole) error {
		if point != "compact:copied" {
			return nil
		}
		copied, err := sql.Open("sqlite", db+settingsJournalCompactSuffix)
		if err != nil {
			return err
		}
		defer copied.Close()
		_, err = copied.Exec(`UPDATE trades SET price = price + 1`)
		return err
	})
	refused("a copy with one changed value")
	settingsJournalFault = func(string, storageRole) error { return nil }
	free.Store(1 << 20)
	refused("a full disk")
	free.Store(1 << 40)
	held := sjOpenRaw(t, db)
	if _, err := held.Exec(`SELECT COUNT(*) FROM trades`); err != nil {
		t.Fatal(err)
	}
	refused("an open handle")
	held.Close()
	compact(dir, cfgPath, "state", db, settingsJournalPath(db))
	for suffix, raw := range map[string][]byte{"-wal": bytes.Repeat([]byte{1}, 32), "-shm": nil} {
		if err := os.WriteFile(db+suffix, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if rc := runStorageInspect([]string{"--config", cfgPath}); rc != 0 {
		t.Fatalf("a log with only its header, as a stopped run can leave it, must not block the start check, exit %d", rc)
	}
	usable(dir, cfgPath, db)

	sjPruneLimits(t, nil)
	aged := sjAgedFile(t, 30)
	h = aged.start(t)
	h.runCycle("hl-ev")
	if got := sjPrune(t, h, 30)[storageRolePrimary]; got.Error != "" || got.OwnerRuns == 0 {
		t.Fatalf("retention must remove the old run, got %+v", got)
	}
	h.stop()
	dir = t.TempDir()
	cfgPath, db = filepath.Join(dir, "config.json"), filepath.Join(dir, "state.db")
	sjWriteConfig(t, cfgPath, dir, nil, sjStrategy("hl-ev", 1500, nil), sjStrategy("hl-idle", 1500, nil))
	for from, to := range map[string]string{aged.db: db, settingsJournalPath(aged.db): settingsJournalPath(db)} {
		if _, err := sjOpenRaw(t, from).Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
			t.Fatal(err)
		}
		sjCopyFile(t, from, to)
	}
	compact(dir, cfgPath, "journal", settingsJournalPath(db), db)
	usable(dir, cfgPath, db)
}
