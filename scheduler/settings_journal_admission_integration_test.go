package main

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type sjDisk struct {
	dir    string
	total  atomic.Int64
	lowest atomic.Int64
}

func (d *sjDisk) used() (n int64) {
	entries, _ := os.ReadDir(d.dir)
	for _, e := range entries {
		if info, err := e.Info(); err == nil && info.Mode().IsRegular() {
			n += info.Size()
		}
	}
	return n
}

func (d *sjDisk) setFree(free int64) {
	d.total.Store(d.used() + free)
	d.lowest.Store(free)
}

func sjFallingSpace(t *testing.T, dir string) *sjDisk {
	t.Helper()
	d := &sjDisk{dir: dir}
	d.setFree(1 << 40)
	prev := settingsJournalReadSpace
	settingsJournalReadSpace = func(string) (stateDiskSpace, error) {
		free := max(0, d.total.Load()-d.used())
		if free < d.lowest.Load() {
			d.lowest.Store(free)
		}
		return stateDiskSpace{Available: uint64(free), TotalBlocks: 1 << 30}, nil
	}
	t.Cleanup(func() { settingsJournalReadSpace = prev })
	return d
}

func sjSmallLog(l *settingsJournalCapacityLimits) {
	l.logTry, l.logMax = 1<<20, 2<<20
}

func sjInflate(t *testing.T, path string, size int) {
	t.Helper()
	db := sjOpenRaw(t, path)
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	body := strings.Repeat("g", 3400)
	for i := 0; i*len(body) < size; i++ {
		if _, err := tx.Exec(`INSERT INTO settings_journal_gaps (owner_key, run_id, gap_seq, at, reason, last_boundary_seq, detail, record_digest) VALUES ('old|paper|binanceus|1', 'old', ?, '2026-01-01T00:00:00Z', 'old', 0, ?, 'd')`, i, body); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		t.Fatal(err)
	}
}

func (s *sjSource) inflate(t *testing.T, size int) {
	t.Helper()
	path := filepath.Join(s.dir, "state.db")
	sjInflate(t, path, size)
	var n int64
	if err := sjOpenRaw(t, path).QueryRow(`SELECT COUNT(*) FROM settings_journal_gaps`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	s.rows["settings_journal_gaps"] = n
}

func sjCopyBytes(t *testing.T, path string) int64 {
	t.Helper()
	_, pages := sjEmbeddedPages(t, path)
	return (pages + pages/16) * 4096
}

func sjMoveNeeds(states, journals, copies int64, files int64) int64 {
	l := settingsJournalCapacity
	return states + journals + copies + l.marginFloor + copies + l.growth + (files+1)*(l.logMax+l.growth)
}

func sjFenced(t *testing.T, path string) bool {
	t.Helper()
	var version string
	if err := sjOpenRaw(t, path).QueryRow(`SELECT value FROM settings_journal_meta WHERE key = 'schema_version'`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	return version == settingsJournalFenceVersion
}

func TestSettingsJournalMoveIsFencedOnlyWhenItCanFinish(t *testing.T) {
	sjCapacity(t, sjSmallLog)
	src := sjEmbeddedSource(t)
	src.inflate(t, 12<<20)
	size, copied := settingsJournalFileSize(filepath.Join(src.dir, "state.db")), sjCopyBytes(t, filepath.Join(src.dir, "state.db"))
	need := sjMoveNeeds(size, 0, copied, 1)
	once := sjMoveNeeds(size, 0, 0, 1) + copied
	for name, free := range map[string]int64{"room for one count of the copy": once, "just below the limit": need - 4096} {
		t.Run(name, func(t *testing.T) {
			dir, cfgPath, db := src.clone(t)
			sjFallingSpace(t, dir).setFree(free)
			if rc := sjCommand(t, "reset", "--config", cfgPath, "--apply"); rc != 1 || sjFenced(t, db) {
				t.Fatalf("a reset must use the same limit, exit %d", rc)
			}
			h := sjStart(t, dir, cfgPath)
			h.requireReason(storageRolePrimary, journalReasonMigrationSpace)
			h.trade("hl-ev")
			h.cycleOK()
			if _, captured := h.exportBoth("hl-ev"); captured.Status != ledgerStatusAvailable || captured.Pair.Basis != journalBasisEmbedded || len(captured.Segments) == 0 {
				t.Fatalf("the old evidence must stay readable, got %s %s", captured.Status, captured.Pair.Basis)
			}
			h.stop()
			if _, err := os.Lstat(settingsJournalPath(db)); !errors.Is(err, os.ErrNotExist) || sjFenced(t, db) {
				t.Fatalf("a move that cannot finish must not be fenced (%v)", err)
			}
		})
	}
	t.Run("just above the limit", func(t *testing.T) {
		dir, cfgPath, db := src.clone(t)
		disk := sjFallingSpace(t, dir)
		disk.setFree(need + 256<<10)
		h := sjStart(t, dir, cfgPath)
		h.awaitJournals()
		h.cycleOK()
		if st := h.fileStatus(storageRolePrimary); !st.Available {
			t.Fatalf("the journal must stay available after its first normal record, got %+v", st)
		}
		if n := sjRunRows(t, db, "settings_journal_boundaries", "hl-ev", h.j.runID); n != 1 {
			t.Fatalf("the first normal record must be stored, got %d", n)
		}
		h.stop()
		if low := disk.lowest.Load(); low > need-12<<20 {
			t.Fatalf("the reading must fall with the copy, it went from %d to %d", need, low)
		}
		src.requireOnce(t, db)
		if _, err := sjOpenRaw(t, db).Exec(`UPDATE settings_journal_meta SET value = '1' WHERE key = 'schema_version'`); err == nil || !sjFenced(t, db) {
			t.Fatalf("the finished move must keep the fence and its update guard (%v)", err)
		}
	})
}

func TestSettingsJournalMovesOnOneVolumeAreCountedTogether(t *testing.T) {
	sjCapacity(t, sjSmallLog)
	p := sjTwoFiles(t)
	p.observe = true
	p.trade("hl-ev")
	p.trade("hl-lab")
	p.cycleOK()
	p.stop()
	lab := storageRole("paper:lab")
	paths := map[storageRole]string{storageRolePrimary: p.db, lab: p.lab}
	var states, copies int64
	for _, path := range paths {
		sjEmbedJournal(t, path)
		sjInflate(t, path, 12<<20)
		states += settingsJournalFileSize(path)
		copies += sjCopyBytes(t, path)
	}
	disk := sjFallingSpace(t, p.dir)
	disk.setFree(sjMoveNeeds(states, 0, copies, 2) - 4096)

	var stopCopy atomic.Bool
	stopCopy.Store(true)
	sjFault(t, func(point string, role storageRole) error {
		if stopCopy.Load() && point == "copy_before:settings_journal_cash_events" {
			return errors.New("the process stopped")
		}
		return nil
	})
	p.again(t)
	p.requireReason(lab, journalReasonMigrationSpace)
	p.requireReason(storageRolePrimary, journalReasonUnavailable)
	p.crash()
	if !sjFenced(t, p.db) || sjFenced(t, p.lab) {
		t.Fatal("exactly one of two moves that do not fit together may be fenced")
	}
	stopCopy.Store(false)
	p.again(t)
	p.awaitFile(storageRolePrimary)
	p.requireReason(lab, journalReasonMigrationSpace)
	p.trade("hl-lab")
	p.cycleOK()
	p.stop()
	if sjFenced(t, p.lab) {
		t.Fatal("the second move must wait until it can finish")
	}

	disk.setFree(1 << 40)
	p.again(t)
	p.awaitJournals()
	p.cycleOK()
	p.stop()
	if n := sjTradeRows(t, p.lab, "hl-lab"); n != 2 {
		t.Fatalf("trades must stay whole, got %d of 2", n)
	}
}

func TestSettingsJournalMoveChargesAPartialCopyOnce(t *testing.T) {
	sjCapacity(t, sjSmallLog)
	p := sjTwoFiles(t)
	p.observe = true
	p.trade("hl-ev")
	p.cycleOK()
	p.stop()
	for _, path := range []string{p.db, p.lab} {
		sjEmbedJournal(t, path)
		sjInflate(t, path, 12<<20)
	}
	disk := sjFallingSpace(t, p.dir)
	var stopCopy atomic.Bool
	stopCopy.Store(true)
	sjFault(t, func(point string, role storageRole) error {
		switch {
		case role == storageRole("paper:lab") && point == "fence_before" && stopCopy.Load():
			return journalUnavailable(journalReasonMigrationClash, "stopped before the fence")
		case role == storageRolePrimary && point == "copy_before:settings_journal_cash_events" && stopCopy.Load():
			return errors.New("the process stopped")
		}
		return nil
	})
	p.again(t)
	p.requireReason(storageRolePrimary, journalReasonUnavailable)
	p.crash()
	for _, path := range []string{p.db, p.lab} {
		if _, err := sjOpenRaw(t, path).Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
			t.Fatal(err)
		}
	}
	held := settingsJournalFileSize(settingsJournalPath(p.db))
	if held < 12<<20 {
		t.Fatalf("the first copy must be mostly done, it holds %d bytes", held)
	}
	left := sjCopyBytes(t, p.db) - held + sjCopyBytes(t, p.lab)
	disk.setFree(sjMoveNeeds(settingsJournalFileSize(p.db)+settingsJournalFileSize(p.lab), held, left, 2) + 64<<10)
	stopCopy.Store(false)
	p.again(t)
	p.awaitJournals()
	p.cycleOK()
	p.stop()
}

func (h *sjHarness) awaitFile(role storageRole) {
	h.t.Helper()
	for deadline := time.Now().Add(30 * time.Second); !h.j.files[role].isAvailable(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(deadline) {
			h.t.Fatalf("the %s journal did not become available: %s", role, h.j.files[role].unavailableReason())
		}
	}
}

func sjBusyError(t *testing.T) error {
	t.Helper()
	path := filepath.Join(t.TempDir(), "busy.db")
	holder, waiter := sjOpenRaw(t, path), sjOpenRaw(t, path)
	if _, err := waiter.Exec("PRAGMA busy_timeout=0"); err != nil {
		t.Fatal(err)
	}
	tx, err := holder.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec("CREATE TABLE held (id INTEGER)"); err != nil {
		t.Fatal(err)
	}
	if _, err = waiter.Exec("CREATE TABLE wanted (id INTEGER)"); err == nil {
		t.Fatal("the second writer must meet a busy file")
	}
	return err
}

func TestSettingsJournalOpenKeepsTemporaryFailuresRetryable(t *testing.T) {
	for name, failure := range map[string]func(t *testing.T) error{
		"the deadline ends inside the schema check": func(*testing.T) error {
			time.Sleep(settingsJournalReadTimeout + 100*time.Millisecond)
			return nil
		},
		"the first read is busy": sjBusyError,
	} {
		t.Run(name, func(t *testing.T) {
			sjCapacity(t, nil)
			p := sjTwoFiles(t)
			p.cycleOK()
			p.stop()
			var tries atomic.Int64
			sjFault(t, func(point string, role storageRole) error {
				if point != "pair_schema" || role != storageRolePrimary || tries.Add(1) != 1 {
					return nil
				}
				return failure(t)
			})
			prevRetry := settingsJournalCapacity.retry
			settingsJournalCapacity.retry = 300 * time.Millisecond
			defer func() { settingsJournalCapacity.retry = prevRetry }()
			p.again(t)
			p.requireReason(storageRolePrimary, journalReasonBusy)
			p.awaitFile(storageRolePrimary)
			before := len(sjBoundaries(t, p.db, "hl-ev"))
			p.cycleOK()
			if after := len(sjBoundaries(t, p.db, "hl-ev")); after != before+1 || tries.Load() != 2 {
				t.Fatalf("recording must start at the next try, %d boundaries became %d after %d tries", before, after, tries.Load())
			}
			p.stop()
		})
	}
}

func TestSettingsJournalOpenKeepsRealDamageFinal(t *testing.T) {
	for name, damage := range map[string]string{
		"a missing column": `ALTER TABLE settings_journal_prunes RENAME COLUMN cutoff TO lost`,
		"a missing guard":  `DROP TRIGGER settings_journal_gaps_no_delete`,
	} {
		t.Run(name, func(t *testing.T) {
			sjCapacity(t, nil)
			p := sjTwoFiles(t)
			p.cycleOK()
			p.stop()
			if _, err := sjOpenJournal(t, p.db).Exec(damage); err != nil {
				t.Fatal(err)
			}
			var opens atomic.Int64
			sjFault(t, func(point string, role storageRole) error {
				if point == "open" && role == storageRolePrimary {
					opens.Add(1)
				}
				return nil
			})
			p.again(t)
			p.requireReason(storageRolePrimary, journalReasonDamaged)
			p.trade("hl-ev")
			p.cycleOK()
			time.Sleep(30 * settingsJournalCapacity.retry)
			if st := p.fileStatus(storageRolePrimary); !strings.HasPrefix(st.Reason, journalReasonDamaged) || opens.Load() != 1 {
				t.Fatalf("damage must stay final, %d opens, status %+v", opens.Load(), st)
			}
			p.stop()
		})
	}
}

func TestSettingsJournalMoveStopsForGoodOnADamagedCopy(t *testing.T) {
	src := sjEmbeddedSource(t)
	dir, cfgPath, db := src.clone(t)
	sjCapacity(t, nil)
	var opens atomic.Int64
	sjFault(t, func(point string, role storageRole) error {
		if point == "open" {
			opens.Add(1)
		}
		if point == "phase_before:"+journalStatusAuthoritative {
			if _, err := sjOpenJournal(t, db).Exec(`DROP TRIGGER settings_journal_gaps_no_delete`); err != nil {
				return err
			}
		}
		return nil
	})
	h := sjStart(t, dir, cfgPath)
	h.requireReason(storageRolePrimary, journalReasonDamaged)
	time.Sleep(30 * settingsJournalCapacity.retry)
	if opens.Load() != 1 {
		t.Fatalf("an incomplete copy must not be tried again, %d opens", opens.Load())
	}
	h.cycleOK()
	h.stop()
}

func TestSettingsJournalPreparationRecoversWithoutARestart(t *testing.T) {
	src := sjEmbeddedSource(t)
	t.Run("the state file is busy", func(t *testing.T) {
		sjCapacity(t, nil)
		settingsJournalCapacity.retry = 300 * time.Millisecond
		dir, cfgPath, db := src.clone(t)
		var other *sql.Tx
		var tries int
		sjFault(t, func(point string, _ storageRole) error {
			switch point {
			case "init":
				if other != nil {
					other.Rollback()
					other = nil
				}
			case "init_tx":
				if tries++; tries == 1 {
					tx, err := sjOpenRaw(t, db).Begin()
					if err != nil {
						return err
					}
					if _, err := tx.Exec(`CREATE TABLE other_writer (id INTEGER)`); err != nil {
						return err
					}
					other = tx
				}
			}
			return nil
		})
		h := sjStart(t, dir, cfgPath)
		h.requireReason(storageRolePrimary, journalReasonBusy)
		h.awaitJournals()
		h.cycleOK()
		h.stop()
		src.requireOnce(t, db)
	})
	t.Run("the free space cannot be read", func(t *testing.T) {
		sjCapacity(t, nil)
		settingsJournalCapacity.retry = 300 * time.Millisecond
		dir, cfgPath, db := src.clone(t)
		free := sjFreeSpace(t)
		read := settingsJournalReadSpace
		var fail atomic.Bool
		fail.Store(true)
		settingsJournalReadSpace = func(p string) (stateDiskSpace, error) {
			if fail.Load() {
				return stateDiskSpace{}, errors.New("statfs failed")
			}
			return read(p)
		}
		free.Store(1 << 40)
		h := sjStart(t, dir, cfgPath)
		h.requireReason(storageRolePrimary, journalReasonCapacityUnknown)
		h.cycleOK()
		if sjFenced(t, db) {
			t.Fatal("an unknown free space must not fence the embedded journal")
		}
		fail.Store(false)
		h.awaitJournals()
		h.cycleOK()
		h.stop()
		src.requireOnce(t, db)
	})
}

func TestSettingsJournalLeftTablesCanBeRemoved(t *testing.T) {
	sjCapacity(t, nil)
	src := sjEmbeddedSource(t)
	oldTables := func(db string) (n int) {
		t.Helper()
		if err := sjOpenRaw(t, db).QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name LIKE 'settings_journal_%' AND name <> 'settings_journal_meta'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	sourceOf := func(db string) (s string) {
		t.Helper()
		if err := sjOpenRaw(t, db).QueryRow(`SELECT source FROM state_journal_pair WHERE id = 1`).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	all := len(settingsJournalAllTables()) - 1
	stopAt := func(t *testing.T, stop string) *atomic.Bool {
		var on atomic.Bool
		on.Store(true)
		sjFault(t, func(point string, _ storageRole) error {
			if on.Load() && point == stop {
				return errors.New("the process stopped")
			}
			return nil
		})
		return &on
	}
	remove := func(t *testing.T, cfgPath, db string) {
		t.Helper()
		before := oldTables(db)
		if rc := sjCommand(t, "drop-source", "--config", cfgPath); rc != 0 || oldTables(db) != before {
			t.Fatalf("the dry run must change nothing, exit %d", rc)
		}
		if rc := sjCommand(t, "drop-source", "--config", cfgPath, "--apply"); rc != 1 || oldTables(db) != before {
			t.Fatalf("a removal without the confirmation must refuse, exit %d, %d tables", rc, oldTables(db))
		}
		on := stopAt(t, "drop:settings_journal_gaps")
		if rc := sjCommand(t, "drop-source", "--config", cfgPath, "--discard-history", "--apply"); rc != 1 || oldTables(db) == 0 {
			t.Fatalf("the stop must leave a part, exit %d, %d tables", rc, oldTables(db))
		}
		on.Store(false)
		if rc := sjCommand(t, "drop-source", "--config", cfgPath, "--discard-history", "--apply"); rc != 0 || oldTables(db) != 0 || sourceOf(db) != stateJournalSourceDropped {
			t.Fatalf("the next run must finish, exit %d, %d tables, source %s", rc, oldTables(db), sourceOf(db))
		}
	}
	record := func(t *testing.T, dir, cfgPath, db string) {
		t.Helper()
		h := sjStart(t, dir, cfgPath)
		h.awaitJournals()
		h.trade("hl-ev")
		h.cycleOK()
		if a, _ := h.exportBoth("hl-ev"); a.Status != ledgerStatusAvailable {
			t.Fatalf("the new journal must record, got %s", a.Status)
		}
		h.stop()
	}
	t.Run("before the new journal exists", func(t *testing.T) {
		dir, cfgPath, db := src.clone(t)
		if rc := sjCommand(t, "reset", "--config", cfgPath, "--leave-source", "--apply"); rc != 0 || oldTables(db) != all {
			t.Fatalf("reset --leave-source exited %d with %d tables", rc, oldTables(db))
		}
		remove(t, cfgPath, db)
		record(t, dir, cfgPath, db)
	})
	t.Run("beside a new journal", func(t *testing.T) {
		dir, cfgPath, db := src.clone(t)
		if rc := sjCommand(t, "reset", "--config", cfgPath, "--leave-source", "--apply"); rc != 0 {
			t.Fatalf("reset --leave-source exited %d", rc)
		}
		record(t, dir, cfgPath, db)
		remove(t, cfgPath, db)
		record(t, dir, cfgPath, db)
		if n := sjTradeRows(t, db, "hl-ev"); n != 3 {
			t.Fatalf("trades must stay whole, got %d of 3", n)
		}
	})
	t.Run("a reset after a stopped removal", func(t *testing.T) {
		dir, cfgPath, db := src.clone(t)
		record(t, dir, cfgPath, db)
		if rc := sjCommand(t, "drop-source", "--config", cfgPath, "--discard-history", "--apply"); rc != 1 || oldTables(db) != all {
			t.Fatalf("copied tables need no confirmation flag, exit %d", rc)
		}
		on := stopAt(t, "drop:settings_journal_gaps")
		if rc := sjCommand(t, "drop-source", "--config", cfgPath, "--apply"); rc != 1 || sourceOf(db) != stateJournalSourceDropping {
			t.Fatalf("the stop must leave the source %s, exit %d", sourceOf(db), rc)
		}
		on.Store(false)
		if rc := sjCommand(t, "reset", "--config", cfgPath, "--apply"); rc != 0 || sourceOf(db) != stateJournalSourceLeft {
			t.Fatalf("the rest of the old tables must stay removable, exit %d, source %s", rc, sourceOf(db))
		}
		remove(t, cfgPath, db)
		record(t, dir, cfgPath, db)
	})
	t.Run("on a volume with little space", func(t *testing.T) {
		_, cfgPath, db := src.clone(t)
		free := sjFreeSpace(t)
		if rc := sjCommand(t, "reset", "--config", cfgPath, "--leave-source", "--apply"); rc != 0 {
			t.Fatalf("reset --leave-source exited %d", rc)
		}
		free.Store(uint64(settingsJournalCapacity.growth) / 2)
		if rc := sjCommand(t, "drop-source", "--config", cfgPath, "--discard-history", "--apply"); rc != 1 || oldTables(db) != all {
			t.Fatalf("a removal without room for its log must refuse, exit %d", rc)
		}
		free.Store(uint64(settingsJournalCapacity.growth) + 1<<20)
		if rc := sjCommand(t, "drop-source", "--config", cfgPath, "--discard-history", "--apply"); rc != 0 || oldTables(db) != 0 {
			t.Fatalf("a removal needs room for its log only, exit %d, %d tables", rc, oldTables(db))
		}
	})
}
