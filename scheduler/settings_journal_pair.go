package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
)

const (
	journalReasonStateOlder       = "state_older_than_journal"
	journalReasonJournalOlder     = "journal_older_than_state"
	journalReasonDiverged         = "journal_diverged"
	journalReasonForeign          = "journal_foreign"
	journalReasonMissing          = "journal_missing"
	journalReasonAncestryUnknown  = "journal_ancestry_unknown"
	journalReasonPathAlias        = "journal_path_alias"
	journalReasonLockHeld         = "journal_lock_held"
	journalReasonBusy             = "journal_busy"
	journalReasonDamaged          = "journal_damaged"
	journalReasonReplaced         = "journal_replaced"
	journalReasonUnavailable      = "journal_unavailable"
	journalReasonOpening          = "journal_opening"
	journalReasonNotLive          = "journal_not_live"
	journalReasonMoved            = "journal_moved"
	journalReasonMigrationPending = "migration_pending"
	journalReasonMigrationSpace   = "migration_waiting_space"
	journalReasonMigrationLarge   = "migration_too_large"
	journalReasonMigrationUnsized = "migration_size_unknown"
	journalReasonMigrationClash   = "migration_conflict"
	journalReasonCapacityLimit    = "capacity_limit"
	journalReasonCapacityUnknown  = "capacity_unknown"
	journalReasonLogLimit         = "log_limit"
	journalReasonStateReserve     = "state_reserve"
	journalReasonBatchLimit       = "batch_limit"

	journalRelationCurrent        = "acknowledged"
	journalRelationAhead          = "ahead_of_acknowledgement"
	journalRelationUnacknowledged = "not_acknowledged_yet"
	journalRelationPrefix         = "proven_prefix"

	journalStatusCopying       = "copying"
	journalStatusVerifying     = "verifying"
	journalStatusAuthoritative = "authoritative"

	journalBasisCompanion = "companion"
	journalBasisEmbedded  = "embedded"
	journalBasisNone      = "none"
)

type settingsJournalUnavailable struct {
	Code   string
	Detail string
	cause  error
}

func (e *settingsJournalUnavailable) Unwrap() error { return e.cause }

func (e *settingsJournalUnavailable) Error() string {
	if e.Detail == "" {
		return e.Code
	}
	return e.Code + ": " + e.Detail
}

func journalUnavailable(code, format string, args ...any) *settingsJournalUnavailable {
	return &settingsJournalUnavailable{Code: code, Detail: fmt.Sprintf(format, args...)}
}

func journalUnavailableCode(err error) (string, bool) {
	var u *settingsJournalUnavailable
	if errors.As(err, &u) {
		return u.Code, true
	}
	return "", false
}

type settingsJournalPoint struct {
	JournalID  string `json:"journal_id"`
	Seq        int64  `json:"append_seq"`
	Prev       string `json:"previous_head"`
	Rows       int64  `json:"rows"`
	RowsDigest string `json:"rows_digest"`
	CommitSeq  int64  `json:"commit_seq"`
	CommitRun  string `json:"commit_run_id"`
	CommitID   string `json:"commit_id"`
	At         string `json:"at"`
	Head       string `json:"head"`
}

func (p settingsJournalPoint) digest() string {
	h := sha256.New()
	fmt.Fprintf(h, "go-trader/settings-journal/point/v1\n%s\n%d\n%s\n%d\n%s\n%d\n%s\n%s\n%s\n", p.JournalID, p.Seq, p.Prev, p.Rows, p.RowsDigest, p.CommitSeq, p.CommitRun, p.CommitID, p.At)
	return hex.EncodeToString(h.Sum(nil))
}

func settingsJournalPointFollows(prev settingsJournalPoint, next settingsJournalPoint) bool {
	return next.JournalID == prev.JournalID && next.Seq == prev.Seq+1 && next.Prev == prev.Head && next.Head == next.digest()
}

type settingsJournalStateSide struct {
	Present     bool
	StateID     string
	JournalID   string
	Stage       string
	Source      string
	Ack         *settingsJournalPoint
	Run         *stateCommitRun
	WindowRun   string
	WindowID    string
	RunsTrimmed bool
	EmbeddedID  string
}

type stateCommitRun struct {
	Ordinal  int64
	RunID    string
	FirstSeq int64
	LastSeq  int64
	LastID   string
}

type settingsJournalJournalSide struct {
	Present   bool
	JournalID string
	StateID   string
	FileID    string
	Status    string
	Newest    *settingsJournalPoint
	AckPoint  *settingsJournalPoint
	AckLinked bool
	LinkError string
}

type settingsJournalPairResult struct {
	Accepted bool
	Relation string
	Reason   string
	Detail   string
}

func refusePair(reason, format string, args ...any) settingsJournalPairResult {
	return settingsJournalPairResult{Reason: reason, Detail: fmt.Sprintf(format, args...)}
}

func decideSettingsJournalPair(s settingsJournalStateSide, j settingsJournalJournalSide) settingsJournalPairResult {
	switch {
	case !s.Present && !j.Present:
		return refusePair(ledgerJournalReasonAbsent, "neither file records a settings journal")
	case !s.Present && s.EmbeddedID != "" && s.EmbeddedID == j.FileID:
		return refusePair(journalReasonStateOlder, "the state file still holds the embedded journal %s that journal file %s took over", s.EmbeddedID, j.JournalID)
	case !s.Present:
		return refusePair(journalReasonForeign, "the state file names no journal; it is older than the journal file or belongs to another history")
	case !j.Present && s.Stage == stateJournalStageCreating:
		return refusePair(journalReasonMigrationPending, "the scheduler has not created the journal file yet")
	case !j.Present:
		return refusePair(journalReasonMissing, "the state file acknowledged journal %s, and that file is missing", s.JournalID)
	case j.StateID != s.StateID || j.JournalID != s.JournalID:
		return refusePair(journalReasonForeign, "the journal file holds journal %s of state %s, the state file %s expects journal %s", j.JournalID, j.StateID, s.StateID, s.JournalID)
	case j.Status != journalStatusAuthoritative:
		return refusePair(journalReasonMigrationPending, "the journal file is %s", j.Status)
	case j.Newest == nil:
		return refusePair(journalReasonDamaged, "the journal file holds no journal point")
	}
	relation := journalRelationUnacknowledged
	if ack := s.Ack; ack != nil {
		switch {
		case j.Newest.Seq < ack.Seq && j.AckLinked:
			relation = journalRelationPrefix
		case j.Newest.Seq < ack.Seq && j.LinkError != "":
			return refusePair(journalReasonAncestryUnknown, "the state file acknowledged point %d, the read holds point %d, and the points between them are not provable: %s", ack.Seq, j.Newest.Seq, j.LinkError)
		case j.Newest.Seq < ack.Seq:
			return refusePair(journalReasonJournalOlder, "the state file acknowledged point %d, the journal ends at point %d", ack.Seq, j.Newest.Seq)
		case j.AckPoint == nil:
			return refusePair(journalReasonAncestryUnknown, "the acknowledged point %d is outside the kept journal points", ack.Seq)
		case j.AckPoint.Head != ack.Head:
			return refusePair(journalReasonDiverged, "point %d has head %s in the journal and %s in the state file", ack.Seq, j.AckPoint.Head, ack.Head)
		case j.Newest.Seq == ack.Seq:
			relation = journalRelationCurrent
		default:
			relation = journalRelationAhead
		}
	}
	if n := j.Newest; n.CommitRun != "" {
		switch {
		case s.Run == nil && s.RunsTrimmed:
			return refusePair(journalReasonAncestryUnknown, "the state file no longer keeps commit run %s", n.CommitRun)
		case s.Run == nil:
			return refusePair(journalReasonStateOlder, "the journal holds state commit %d of run %s, which the state file does not know", n.CommitSeq, n.CommitRun)
		case n.CommitSeq > s.Run.LastSeq:
			return refusePair(journalReasonStateOlder, "the journal holds state commit %d, run %s ends at commit %d in the state file", n.CommitSeq, n.CommitRun, s.Run.LastSeq)
		case n.CommitSeq < s.Run.FirstSeq:
			return refusePair(journalReasonDiverged, "state commit %d is before the first commit %d of run %s", n.CommitSeq, s.Run.FirstSeq, n.CommitRun)
		case n.CommitSeq == s.Run.LastSeq && n.CommitID != s.Run.LastID:
			return refusePair(journalReasonDiverged, "state commit %d of run %s has two identifiers", n.CommitSeq, n.CommitRun)
		case s.WindowRun != "" && (s.WindowRun != n.CommitRun || s.WindowID != n.CommitID):
			return refusePair(journalReasonDiverged, "state commit %d has two identifiers", n.CommitSeq)
		}
	}
	return settingsJournalPairResult{Accepted: true, Relation: relation}
}

func loadSettingsJournalStateSide(ctx context.Context, q ledgerCtxQueryer, newest *settingsJournalPoint) (settingsJournalStateSide, error) {
	var s settingsJournalStateSide
	var tables int
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name IN ('state_identity', 'state_commit_head', 'state_commit_runs', 'state_commits', 'state_journal_pair')`).Scan(&tables); err != nil {
		return s, fmt.Errorf("probe the state commit tables: %w", err)
	}
	if tables != len(stateCommitDDL) {
		meta, err := readEmbeddedSettingsJournalMeta(ctx, q)
		s.EmbeddedID = meta["file_id"]
		return s, err
	}
	ack := settingsJournalPoint{}
	err := q.QueryRowContext(ctx, `SELECT i.state_id, p.journal_id, p.stage, p.source, p.ack_append_seq, p.ack_head, p.ack_commit_seq, p.ack_commit_run, p.ack_commit_id
		FROM state_identity i JOIN state_journal_pair p ON p.id = i.id WHERE i.id = 1`).Scan(&s.StateID, &s.JournalID, &s.Stage, &s.Source, &ack.Seq, &ack.Head, &ack.CommitSeq, &ack.CommitRun, &ack.CommitID)
	if err == sql.ErrNoRows {
		meta, err := readEmbeddedSettingsJournalMeta(ctx, q)
		s.EmbeddedID = meta["file_id"]
		return s, err
	}
	if err != nil {
		return s, fmt.Errorf("read the journal pair of the state file: %w", err)
	}
	s.Present = true
	if ack.Seq > 0 {
		ack.JournalID = s.JournalID
		s.Ack = &ack
	}
	var oldest sql.NullInt64
	if err := q.QueryRowContext(ctx, `SELECT MIN(run_ordinal) FROM state_commit_runs`).Scan(&oldest); err != nil {
		return s, fmt.Errorf("read the state commit runs: %w", err)
	}
	s.RunsTrimmed = oldest.Valid && oldest.Int64 > 1
	if s.RunsTrimmed && s.Ack != nil && s.Ack.CommitRun != "" {
		var kept int
		if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM state_commit_runs WHERE commit_run_id = ?`, s.Ack.CommitRun).Scan(&kept); err != nil {
			return s, fmt.Errorf("read the acknowledged commit run: %w", err)
		}
		s.RunsTrimmed = kept == 0
	}
	if newest == nil || newest.CommitRun == "" {
		return s, nil
	}
	run := stateCommitRun{RunID: newest.CommitRun}
	switch err := q.QueryRowContext(ctx, `SELECT run_ordinal, first_seq, last_seq, last_commit_id FROM state_commit_runs WHERE commit_run_id = ?`, run.RunID).Scan(&run.Ordinal, &run.FirstSeq, &run.LastSeq, &run.LastID); {
	case err == nil:
		s.Run = &run
	case err != sql.ErrNoRows:
		return s, fmt.Errorf("read commit run %s: %w", run.RunID, err)
	}
	err = q.QueryRowContext(ctx, `SELECT commit_run_id, commit_id FROM state_commits WHERE slot = ? AND commit_seq = ?`, newest.CommitSeq%stateCommitWindow, newest.CommitSeq).Scan(&s.WindowRun, &s.WindowID)
	if err != nil && err != sql.ErrNoRows {
		return s, fmt.Errorf("read state commit %d: %w", newest.CommitSeq, err)
	}
	return s, nil
}

func readEmbeddedSettingsJournalMeta(ctx context.Context, q ledgerCtxQueryer) (map[string]string, error) {
	out := map[string]string{}
	var tables int
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'settings_journal_meta'`).Scan(&tables); err != nil {
		return out, fmt.Errorf("probe the embedded journal: %w", err)
	}
	if tables == 0 {
		return out, nil
	}
	rows, err := q.QueryContext(ctx, `SELECT key, value FROM settings_journal_meta`)
	if err != nil {
		return out, fmt.Errorf("read the embedded journal identity: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return out, fmt.Errorf("read the embedded journal identity: %w", err)
		}
		out[k] = v
	}
	return out, rows.Err()
}

const settingsJournalPointColumns = `p.append_seq, p.previous_head, p.rows, p.rows_digest, p.commit_seq, p.commit_run_id, p.commit_id, p.at, p.head, (SELECT journal_id FROM journal_pair WHERE id = 1)`

func scanSettingsJournalPoint(scan func(...any) error) (settingsJournalPoint, error) {
	var p settingsJournalPoint
	err := scan(&p.Seq, &p.Prev, &p.Rows, &p.RowsDigest, &p.CommitSeq, &p.CommitRun, &p.CommitID, &p.At, &p.Head, &p.JournalID)
	return p, err
}

func newestSettingsJournalPoint(ctx context.Context, q ledgerCtxQueryer) (*settingsJournalPoint, error) {
	p, err := scanSettingsJournalPoint(q.QueryRowContext(ctx, `SELECT `+settingsJournalPointColumns+` FROM journal_points p ORDER BY p.append_seq DESC LIMIT 1`).Scan)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the newest journal point: %w", err)
	}
	if p.Head != p.digest() {
		return nil, journalUnavailable(journalReasonDamaged, "journal point %d does not match its head", p.Seq)
	}
	return &p, nil
}

func loadSettingsJournalJournalSide(ctx context.Context, q ledgerCtxQueryer) (settingsJournalJournalSide, error) {
	var j settingsJournalJournalSide
	var tables int
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name IN ('journal_pair', 'journal_points')`).Scan(&tables); err != nil {
		return j, fmt.Errorf("probe the journal file: %w", err)
	}
	if tables != 2 {
		return j, journalUnavailable(journalReasonDamaged, "the file holds no journal identity")
	}
	if err := q.QueryRowContext(ctx, `SELECT journal_id, state_id, status, file_id FROM journal_pair WHERE id = 1`).Scan(&j.JournalID, &j.StateID, &j.Status, &j.FileID); err != nil {
		if err == sql.ErrNoRows {
			return j, journalUnavailable(journalReasonDamaged, "the file holds no journal identity")
		}
		return j, fmt.Errorf("read the journal identity: %w", err)
	}
	j.Present = true
	newest, err := newestSettingsJournalPoint(ctx, q)
	j.Newest = newest
	return j, err
}

func (j *settingsJournalJournalSide) findAck(ctx context.Context, q ledgerCtxQueryer, ack *settingsJournalPoint) error {
	if ack == nil || !j.Present || j.Newest == nil || j.Newest.Seq < ack.Seq {
		return nil
	}
	p, err := scanSettingsJournalPoint(q.QueryRowContext(ctx, `SELECT `+settingsJournalPointColumns+` FROM journal_points p WHERE p.append_seq = ?`, ack.Seq).Scan)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read journal point %d: %w", ack.Seq, err)
	}
	j.AckPoint = &p
	return nil
}

func readSettingsJournalPoints(ctx context.Context, q ledgerCtxQueryer, after, through int64) ([]settingsJournalPoint, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+settingsJournalPointColumns+` FROM journal_points p WHERE p.append_seq > ? AND p.append_seq <= ? ORDER BY p.append_seq`, after, through)
	if err != nil {
		return nil, fmt.Errorf("read journal points: %w", err)
	}
	defer rows.Close()
	var out []settingsJournalPoint
	for rows.Next() {
		p, err := scanSettingsJournalPoint(rows.Scan)
		if err != nil {
			return nil, fmt.Errorf("scan journal points: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func settingsJournalLinkProves(from settingsJournalPoint, ack settingsJournalPoint, link []settingsJournalPoint) error {
	cur := from
	for _, p := range link {
		if !settingsJournalPointFollows(cur, p) {
			return fmt.Errorf("point %d does not follow point %d", p.Seq, cur.Seq)
		}
		cur = p
		if cur.Seq == ack.Seq {
			break
		}
	}
	if cur.Seq != ack.Seq || cur.Head != ack.Head {
		return fmt.Errorf("the points end at %d without the acknowledged point %d", cur.Seq, ack.Seq)
	}
	return nil
}

type settingsJournalLinkSource func(ctx context.Context, after, through int64) ([]settingsJournalPoint, error)

type settingsJournalPairView struct {
	State   settingsJournalStateSide
	Journal settingsJournalJournalSide
	Result  settingsJournalPairResult
}

func resolveSettingsJournalPair(ctx context.Context, state, journal ledgerCtxQueryer, link settingsJournalLinkSource) (settingsJournalPairView, error) {
	var out settingsJournalPairView
	if journal != nil {
		side, err := loadSettingsJournalJournalSide(ctx, journal)
		if err != nil {
			return out, err
		}
		out.Journal = side
	}
	side, err := loadSettingsJournalStateSide(ctx, state, out.Journal.Newest)
	if err != nil {
		return out, &settingsJournalStateReadError{err}
	}
	out.State = side
	if journal != nil && side.Present {
		if err := out.Journal.findAck(ctx, journal, side.Ack); err != nil {
			return out, err
		}
		if n := out.Journal.Newest; link != nil && side.Ack != nil && n != nil && n.Seq < side.Ack.Seq {
			points, err := link(ctx, n.Seq, side.Ack.Seq)
			reaches := len(points) > 0 && points[len(points)-1].Seq >= side.Ack.Seq
			if err == nil && reaches {
				err = settingsJournalLinkProves(*n, *side.Ack, points)
			}
			switch {
			case err != nil:
				out.Journal.LinkError = err.Error()
			case reaches:
				out.Journal.AckLinked = true
			}
		}
	}
	out.Result = decideSettingsJournalPair(out.State, out.Journal)
	return out, nil
}
