package main

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"time"
)

const settingsJournalCopySlack = 16

type settingsJournalCopySource struct {
	q         ledgerCtxQueryer
	pageBytes int64
	held      int64
	low, high int64
}

func settingsJournalCopySize(n int64) int64 { return n + n/settingsJournalCopySlack }

func (c *settingsJournalCopySource) remaining(pages int64) int64 {
	return max(0, settingsJournalCopySize(pages)*c.pageBytes-c.held)
}

func newSettingsJournalCopySource(ctx context.Context, q ledgerCtxQueryer, held int64) (*settingsJournalCopySource, error) {
	c := &settingsJournalCopySource{q: q, held: held}
	var err error
	if c.high, err = settingsJournalUsedPages(ctx, q); err != nil {
		return nil, fmt.Errorf("measure the state file: %w", err)
	}
	if err := q.QueryRowContext(ctx, `PRAGMA page_size`).Scan(&c.pageBytes); err != nil {
		return nil, fmt.Errorf("measure the state file: %w", err)
	}
	return c, nil
}

func (c *settingsJournalCopySource) measure(ctx context.Context) error {
	rows, err := c.q.QueryContext(ctx, `SELECT name, tbl_name FROM sqlite_master WHERE rootpage > 0`)
	if err != nil {
		return fmt.Errorf("list the tables of the state file: %w", err)
	}
	defer rows.Close()
	others, journal := []string{"sqlite_schema"}, []string(nil)
	tables := settingsJournalAllTables()
	for rows.Next() {
		var name, table string
		if err := rows.Scan(&name, &table); err != nil {
			return fmt.Errorf("list the tables of the state file: %w", err)
		}
		if slices.ContainsFunc(tables, func(t settingsJournalTableSpec) bool { return t.name == table }) {
			journal = append(journal, name)
		} else {
			others = append(others, name)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("list the tables of the state file: %w", err)
	}
	rows.Close()
	tally := func(names []string) (pages int64, complete bool, err error) {
		part, cancel := ctx, context.CancelFunc(func() {})
		if d, ok := ctx.Deadline(); ok {
			part, cancel = context.WithTimeout(ctx, time.Until(d)/3)
		}
		defer cancel()
		for _, name := range names {
			var n int64
			if err := c.q.QueryRowContext(part, `SELECT COUNT(*) FROM dbstat WHERE name = ?`, name).Scan(&n); err != nil {
				if part.Err() != nil {
					return pages, false, nil
				}
				return pages, false, fmt.Errorf("measure %s: %w", name, err)
			}
			pages += n
		}
		return pages, true, nil
	}
	rest, complete, err := tally(others)
	if err != nil {
		return err
	}
	c.high = max(0, c.high-rest)
	if complete {
		c.low = c.high
		return nil
	}
	if c.low, complete, err = tally(journal); err != nil {
		return err
	}
	if complete {
		c.high = c.low
	}
	return nil
}

func settingsJournalPendingCopy(ctx context.Context, s settingsJournalFileSpec, held int64) (*settingsJournalCopySource, func(), error) {
	db, err := openSettingsJournalReaders(s.StatePath, 1)
	if err != nil {
		return nil, nil, err
	}
	release := func() { db.Close() }
	side, err := loadSettingsJournalStateSide(ctx, db, nil)
	if err != nil {
		release()
		return nil, nil, fmt.Errorf("read the journal pair of %s: %w", s.StatePath, err)
	}
	if !side.Present || side.Source != stateJournalSourceEmbedded || settingsJournalCopyFinished(ctx, s.Path) {
		release()
		return nil, nil, nil
	}
	c, err := newSettingsJournalCopySource(ctx, db, held)
	if err != nil {
		release()
		return nil, nil, err
	}
	return c, release, nil
}

func settingsJournalCopyFinished(ctx context.Context, path string) bool {
	db, done, err := openSettingsJournalForInspection(path)
	if err != nil {
		return false
	}
	defer done()
	side, err := loadSettingsJournalJournalSide(ctx, db)
	return err == nil && side.Status == journalStatusAuthoritative
}

func admitEmbeddedSettingsJournal(reader *sql.DB, specs []settingsJournalFileSpec, path string) error {
	ctx, cancel := context.WithTimeout(context.Background(), settingsJournalInitTimeout)
	defer cancel()
	side, err := loadSettingsJournalStateSide(ctx, reader, nil)
	if err != nil || side.Present {
		return err
	}
	meta, err := readEmbeddedSettingsJournalMeta(ctx, reader)
	if err != nil || meta["schema_version"] != settingsJournalSchemaVersion {
		return err
	}
	return admitSettingsJournalMigration(ctx, reader, specs, path)
}

func admitSettingsJournalMigration(ctx context.Context, q ledgerCtxQueryer, specs []settingsJournalFileSpec, path string) error {
	volume, err := readSettingsJournalVolume(specs, path)
	if err != nil {
		return journalUnavailable(journalReasonCapacityUnknown, "%v", err)
	}
	own, err := newSettingsJournalCopySource(ctx, q, 0)
	if err != nil {
		return err
	}
	copies := []*settingsJournalCopySource{own}
	var journals int64
	for _, s := range volume.files {
		if s.Path == path {
			continue
		}
		journals += volume.journals[s.Path]
		c, release, err := settingsJournalPendingCopy(ctx, s, volume.journals[s.Path])
		if err != nil {
			return err
		}
		if c != nil {
			defer release()
			copies = append(copies, c)
		}
	}
	l := settingsJournalCapacity
	limit := l.softPages * settingsJournalPageBytes / own.pageBytes
	need := func(high bool) int64 {
		var grow int64
		for _, c := range copies {
			if high {
				grow += c.remaining(c.high)
			} else {
				grow += c.remaining(c.low)
			}
		}
		return volume.reserve(journals+grow) + grow + l.growth + (l.logMax+l.growth)*int64(len(volume.files)+1)
	}
	fits := func() bool {
		return settingsJournalCopySize(own.high) <= limit && need(true) <= volume.available
	}
	if fits() {
		return nil
	}
	for _, c := range copies {
		if err := c.measure(ctx); err != nil {
			return err
		}
	}
	if settingsJournalCopySize(own.low) > limit {
		return journalUnavailable(journalReasonMigrationLarge, "the embedded journal holds at least %d bytes and a journal file takes %d; the old tables stay readable for captures; %s", own.low*own.pageBytes, limit*own.pageBytes, settingsJournalStartEmpty)
	}
	if fits() {
		return nil
	}
	const measured = "stop the scheduler and run go-trader settings-journal reset --apply " + settingsJournalAccountRule + ", which measures it without a time limit"
	switch least, most := need(false), need(true); {
	case least > volume.available:
		return journalUnavailable(journalReasonMigrationSpace, "%d bytes are free, and the move of the embedded journal needs at least %d until it ends; the embedded journal stays complete and the next start tries again", volume.available, least)
	case most > volume.available:
		return journalUnavailable(journalReasonMigrationSpace, "%d bytes are free, and the move of the embedded journal can need %d until it ends; its size was not measured in time; the embedded journal stays complete and the next start tries again; to move it with less, %s", volume.available, most, measured)
	}
	return journalUnavailable(journalReasonMigrationUnsized, "the embedded journal can hold up to %d bytes and its size was not measured in time; the old tables stay readable for captures; %s", own.high*own.pageBytes, measured)
}
