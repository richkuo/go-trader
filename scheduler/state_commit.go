package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

const (
	stateCommitWindow   = 1024
	stateCommitRunLimit = 4096

	stateJournalStageCreating = "creating"
	stateJournalStageActive   = "active"

	stateJournalSourceNone     = "none"
	stateJournalSourceEmbedded = "embedded"
	stateJournalSourceLeft     = "left"
	stateJournalSourceDropping = "dropping"
	stateJournalSourceDropped  = "dropped"
)

var stateCommitDDL = []string{
	`CREATE TABLE IF NOT EXISTS state_identity (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    state_id TEXT NOT NULL,
    created_at TEXT NOT NULL
)`,
	`CREATE TABLE IF NOT EXISTS state_commit_head (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    commit_seq INTEGER NOT NULL,
    commit_id TEXT NOT NULL,
    commit_run_id TEXT NOT NULL
)`,
	`CREATE TABLE IF NOT EXISTS state_commit_runs (
    run_ordinal INTEGER PRIMARY KEY,
    commit_run_id TEXT NOT NULL UNIQUE,
    first_seq INTEGER NOT NULL,
    last_seq INTEGER NOT NULL,
    last_commit_id TEXT NOT NULL
)`,
	`CREATE TABLE IF NOT EXISTS state_commits (
    slot INTEGER PRIMARY KEY,
    commit_seq INTEGER NOT NULL,
    commit_id TEXT NOT NULL,
    commit_run_id TEXT NOT NULL
)`,
	`CREATE TABLE IF NOT EXISTS state_journal_pair (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    journal_id TEXT NOT NULL,
    stage TEXT NOT NULL,
    source TEXT NOT NULL,
    created_at TEXT NOT NULL,
    ack_append_seq INTEGER NOT NULL DEFAULT 0,
    ack_head TEXT NOT NULL DEFAULT '',
    ack_commit_seq INTEGER NOT NULL DEFAULT 0,
    ack_commit_run TEXT NOT NULL DEFAULT '',
    ack_commit_id TEXT NOT NULL DEFAULT ''
)`,
}

type stateCommitRef struct {
	StateID string
	RunID   string
	Seq     int64
	ID      string
}

type stateStampError struct{ err error }

func (e *stateStampError) Error() string { return "stamp the state commit: " + e.err.Error() }
func (e *stateStampError) Unwrap() error { return e.err }

func sqlitePrimaryCode(err error) int {
	var se *sqlite.Error
	if errors.As(err, &se) {
		return se.Code() & 0xff
	}
	return 0
}

func stateSaveRetriesUnstamped(err error) bool {
	if err == nil {
		return false
	}
	code := sqlitePrimaryCode(err)
	if code == sqlite3.SQLITE_FULL || code == sqlite3.SQLITE_IOERR {
		return true
	}
	var stamp *stateStampError
	return errors.As(err, &stamp) && code != sqlite3.SQLITE_BUSY && code != sqlite3.SQLITE_LOCKED
}

type stateCommitStamper struct {
	role      storageRole
	committed atomic.Pointer[stateCommitRef]
	ack       atomic.Pointer[settingsJournalPoint]
	written   atomic.Int64

	mu         sync.Mutex
	last       stateCommitRef
	runs       map[string]bool
	pending    stateCommitRef
	pendingAck *settingsJournalPoint
	warned     bool
}

func newStateCommitStamper(role storageRole) *stateCommitStamper {
	return &stateCommitStamper{role: role, runs: make(map[string]bool)}
}

var stateStampFault = func(role storageRole, tx *sql.Tx) error { return nil }

func (s *stateCommitStamper) stamp(tx *sql.Tx) (*stateCommitRef, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pending, s.pendingAck = stateCommitRef{}, nil
	var tables int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name IN ('state_identity', 'state_commit_head', 'state_commit_runs', 'state_commits', 'state_journal_pair')`).Scan(&tables); err != nil {
		return nil, &stateStampError{err}
	}
	if tables != len(stateCommitDDL) {
		return nil, nil
	}
	next := stateCommitRef{ID: randomSettingsJournalID()}
	if err := tx.QueryRow(`SELECT state_id FROM state_identity WHERE id = 1`).Scan(&next.StateID); err != nil {
		return nil, &stateStampError{err}
	}
	var head stateCommitRef
	err := tx.QueryRow(`SELECT commit_seq, commit_id, commit_run_id FROM state_commit_head WHERE id = 1`).Scan(&head.Seq, &head.ID, &head.RunID)
	if err != nil && err != sql.ErrNoRows {
		return nil, &stateStampError{err}
	}
	next.Seq = head.Seq + 1
	continues := s.last.RunID != "" && s.last.StateID == next.StateID && s.last.Seq == head.Seq && s.last.ID == head.ID && s.last.RunID == head.RunID
	stmts := make([]stateStampStmt, 0, 8)
	if continues {
		next.RunID = s.last.RunID
		stmts = append(stmts, stateStampStmt{`UPDATE state_commit_runs SET last_seq = ?, last_commit_id = ? WHERE commit_run_id = ?`, []any{next.Seq, next.ID, next.RunID}, 1})
	} else {
		next.RunID = randomSettingsJournalID()
		stmts = append(stmts,
			stateStampStmt{`INSERT INTO state_commit_runs (run_ordinal, commit_run_id, first_seq, last_seq, last_commit_id) SELECT COALESCE(MAX(run_ordinal), 0) + 1, ?, ?, ?, ? FROM state_commit_runs`, []any{next.RunID, next.Seq, next.Seq, next.ID}, 1},
			stateStampStmt{`DELETE FROM state_commit_runs WHERE run_ordinal <= (SELECT MAX(run_ordinal) FROM state_commit_runs) - ?`, []any{stateCommitRunLimit}, -1})
	}
	stmts = append(stmts,
		stateStampStmt{`INSERT OR REPLACE INTO state_commits (slot, commit_seq, commit_id, commit_run_id) VALUES (?, ?, ?, ?)`, []any{next.Seq % stateCommitWindow, next.Seq, next.ID, next.RunID}, 1},
		stateStampStmt{`INSERT OR REPLACE INTO state_commit_head (id, commit_seq, commit_id, commit_run_id) VALUES (1, ?, ?, ?)`, []any{next.Seq, next.ID, next.RunID}, 1})
	ack := s.ack.Load()
	if ack != nil && ack.Seq > s.written.Load() {
		stmts = append(stmts,
			stateStampStmt{`UPDATE state_journal_pair SET stage = ?, ack_append_seq = ?, ack_head = ?, ack_commit_seq = ?, ack_commit_run = ?, ack_commit_id = ? WHERE id = 1 AND journal_id = ?`,
				[]any{stateJournalStageActive, ack.Seq, ack.Head, ack.CommitSeq, ack.CommitRun, ack.CommitID, ack.JournalID}, 1},
			stateStampStmt{`DELETE FROM state_commit_runs WHERE run_ordinal < (SELECT run_ordinal FROM state_commit_runs WHERE commit_run_id = ?)`, []any{ack.CommitRun}, -1})
	} else {
		ack = nil
	}
	if err := stateStampFault(s.role, tx); err != nil {
		return nil, &stateStampError{err}
	}
	for _, st := range stmts {
		res, err := tx.Exec(st.query, st.args...)
		if err != nil {
			return nil, &stateStampError{err}
		}
		if st.rows >= 0 {
			if n, err := res.RowsAffected(); err != nil || n != st.rows {
				return nil, &stateStampError{fmt.Errorf("%d rows changed, want %d (%v)", n, st.rows, err)}
			}
		}
	}
	s.pending, s.pendingAck = next, ack
	return &next, nil
}

type stateStampStmt struct {
	query string
	args  []any
	rows  int64
}

func (s *stateCommitStamper) confirm() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending.ID == "" {
		return
	}
	ref := s.pending
	s.last = ref
	s.runs[ref.RunID] = true
	s.committed.Store(&ref)
	if s.pendingAck != nil {
		s.written.Store(s.pendingAck.Seq)
	}
	s.pending, s.pendingAck = stateCommitRef{}, nil
}

func (s *stateCommitStamper) abandon(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pending, s.pendingAck = stateCommitRef{}, nil
	if !s.warned {
		s.warned = true
		fmt.Fprintf(os.Stderr, "[state] WARN: the %s state save ran again without its commit stamp (%v); trading data is saved and research evidence shows a gap\n", s.role, err)
	}
}

func (s *stateCommitStamper) ownRuns() map[string]bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]bool, len(s.runs))
	for r := range s.runs {
		out[r] = true
	}
	return out
}

func (st *StateStore) commitStamper(role storageRole) *stateCommitStamper {
	if st == nil {
		return nil
	}
	return st.stampers[role]
}

func (st *StateStore) saveStamped(db *StateDB, state *AppState, req scopeSaveRequest, role storageRole) error {
	stamper := st.commitStamper(role)
	if stamper == nil {
		return db.saveStateSubset(state, req)
	}
	req.Stamp = stamper.stamp
	err := db.saveStateSubset(state, req)
	if stateSaveRetriesUnstamped(err) {
		stamper.abandon(err)
		req.Stamp = nil
		return db.saveStateSubset(state, req)
	}
	if err == nil {
		stamper.confirm()
	}
	return err
}

func borrowStateWriter(ctx context.Context, writer *sql.DB, wait time.Duration) (*sql.Conn, func(), error) {
	waitCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	conn, err := writer.Conn(waitCtx)
	if err != nil {
		return nil, nil, fmt.Errorf("state file connection unavailable: %w", err)
	}
	if _, err := conn.ExecContext(context.Background(), fmt.Sprintf("PRAGMA busy_timeout = %d", settingsJournalBusyMillis)); err != nil {
		discardSettingsJournalWriter(conn)
		return nil, nil, fmt.Errorf("bound the journal busy wait: %w", err)
	}
	release := func() {
		if _, err := conn.ExecContext(context.Background(), fmt.Sprintf("PRAGMA busy_timeout = %d", stateDBBusyTimeoutMillis)); err != nil {
			fmt.Fprintf(os.Stderr, "[settings-journal] WARN: the state file connection's busy timeout was not restored (%v); the connection is replaced\n", err)
			discardSettingsJournalWriter(conn)
			return
		}
		conn.Close()
	}
	return conn, release, nil
}
