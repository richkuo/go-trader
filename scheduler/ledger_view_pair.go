package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"

	sqlite3 "modernc.org/sqlite/lib"
)

const ledgerViewFaultBetweenViews = "between_journal_and_state_view"

type settingsJournalStateReadError struct{ err error }

func (e *settingsJournalStateReadError) Error() string { return "state file read: " + e.err.Error() }
func (e *settingsJournalStateReadError) Unwrap() error { return e.err }

type ledgerJournalPair struct {
	Basis       string  `json:"basis"`
	Relation    *string `json:"relation"`
	StateID     *string `json:"state_id"`
	JournalID   *string `json:"journal_id"`
	AppendSeq   *int64  `json:"append_seq"`
	AppendHead  *string `json:"append_head"`
	CommitRunID *string `json:"commit_run_id"`
	CommitSeq   *int64  `json:"commit_seq"`
	CommitID    *string `json:"commit_id"`
}

type ledgerJournalCopy struct {
	Path   string
	Status string
	Reason string
	Detail string
	Link   []settingsJournalPoint
}

type ledgerJournalRead struct {
	path    string
	present bool
	tx      *sql.Tx
	fault   error
	link    settingsJournalLinkSource
	uncopy  bool
	closers []func()
}

func (r *ledgerJournalRead) close() {
	for i := len(r.closers) - 1; i >= 0; i-- {
		r.closers[i]()
	}
	r.closers = nil
}

func (r *ledgerJournalRead) query() ledgerCtxQueryer {
	if r.tx == nil {
		return nil
	}
	return r.tx
}

func openLedgerReadHandle(path string) (*sql.DB, func(), error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, nil, fmt.Errorf("resolve %q: %w", path, err)
	}
	q := url.Values{}
	q.Add("mode", "ro")
	q.Add("_pragma", fmt.Sprintf("busy_timeout(%d)", ledgerViewBusyMillis))
	q.Add("_pragma", "query_only(1)")
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: abs, RawQuery: q.Encode()}).String())
	if err != nil {
		return nil, nil, fmt.Errorf("open the ledger read handle: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	ledgerViewOpenHandles.Add(1)
	ledgerViewHandlesOpened.Add(1)
	return db, func() {
		db.Close()
		ledgerViewOpenHandles.Add(-1)
	}, nil
}

func (st *StateStore) openLedgerJournal(ctx, txCtx context.Context, role storageRole, kind string, limits ledgerViewLimits) *ledgerJournalRead {
	r := &ledgerJournalRead{}
	if kind == ledgerSourceCapture {
		c, ok := st.journalCopies[role]
		switch {
		case !ok:
			r.uncopy = true
			return r
		case c.Status == captureJournalUnavailable:
			r.present = true
			r.fault = &settingsJournalUnavailable{Code: c.Reason, Detail: c.Detail}
			return r
		case c.Status != captureJournalCaptured:
			return r
		}
		r.path, r.present = c.Path, true
		r.link = func(_ context.Context, after, through int64) ([]settingsJournalPoint, error) {
			return c.Link, nil
		}
	} else {
		specs := st.JournalLayout()
		for _, s := range specs {
			if s.Role == role {
				r.path = s.Path
			}
		}
		if r.path == "" {
			return r
		}
		exists, _, err := checkSettingsJournalPath(specs, role)
		if err != nil {
			r.present, r.fault = true, err
			return r
		}
		if !exists {
			return r
		}
		r.present = true
		r.link = func(ctx context.Context, after, through int64) ([]settingsJournalPoint, error) {
			db, done, err := openLedgerReadHandle(r.path)
			if err != nil {
				return nil, err
			}
			defer done()
			return readSettingsJournalPoints(ctx, db, after, through)
		}
	}
	db, done, err := openLedgerReadHandle(r.path)
	if err != nil {
		r.fault = err
		return r
	}
	r.closers = append(r.closers, done)
	connCtx, cancel := context.WithTimeout(ctx, limits.ConnWait)
	conn, err := db.Conn(connCtx)
	cancel()
	if err != nil {
		r.fault = err
		return r
	}
	r.closers = append(r.closers, func() { conn.Close() })
	tx, err := conn.BeginTx(txCtx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		r.fault = err
		return r
	}
	r.closers = append(r.closers, func() { tx.Rollback() })
	var objects int
	if err := tx.QueryRowContext(txCtx, `SELECT COUNT(*) FROM sqlite_master`).Scan(&objects); err != nil {
		r.fault = err
		return r
	}
	r.tx = tx
	return r
}

type ledgerJournalSource struct {
	q      ledgerCtxQueryer
	pair   ledgerJournalPair
	reason string
	detail string
}

func (s *ledgerJournalSource) withhold(err error) {
	err = classifySettingsJournalError(err)
	var u *settingsJournalUnavailable
	errors.As(err, &u)
	s.q, s.reason, s.detail = nil, u.Code, u.Detail
}

func ledgerJournalFault(err error) bool {
	var state *settingsJournalStateReadError
	if errors.As(err, &state) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if _, ok := journalUnavailableCode(err); ok {
		return true
	}
	switch sqlitePrimaryCode(err) {
	case sqlite3.SQLITE_CORRUPT, sqlite3.SQLITE_NOTADB, sqlite3.SQLITE_BUSY, sqlite3.SQLITE_LOCKED, sqlite3.SQLITE_IOERR, sqlite3.SQLITE_CANTOPEN:
		return true
	}
	return false
}

func resolveLedgerJournal(ctx context.Context, state ledgerCtxQueryer, r *ledgerJournalRead) (*ledgerJournalSource, error) {
	src := &ledgerJournalSource{pair: ledgerJournalPair{Basis: journalBasisNone}}
	if r.fault != nil {
		if ctx.Err() != nil {
			return nil, r.fault
		}
		src.withhold(r.fault)
		return src, nil
	}
	if r.present {
		src.pair.Basis = journalBasisCompanion
		view, err := resolveSettingsJournalPair(ctx, state, r.query(), r.link)
		if err != nil {
			if !ledgerJournalFault(err) {
				return nil, err
			}
			src.withhold(err)
			return src, nil
		}
		src.pair.describe(view)
		if !view.Result.Accepted {
			src.reason, src.detail = view.Result.Reason, view.Result.Detail
			return src, nil
		}
		src.q = r.query()
		return src, nil
	}
	side, err := loadSettingsJournalStateSide(ctx, state, nil)
	if err != nil {
		return nil, err
	}
	if side.Present {
		src.pair.StateID, src.pair.JournalID = ledgerReason(side.StateID), ledgerReason(side.JournalID)
		if r.uncopy {
			src.reason, src.detail = journalReasonMoved, "the capture holds the state file only; its settings journal moved to a separate file"
			return src, nil
		}
		res := decideSettingsJournalPair(side, settingsJournalJournalSide{})
		src.reason, src.detail = res.Reason, res.Detail
		return src, nil
	}
	meta, err := readEmbeddedSettingsJournalMeta(ctx, state)
	if err != nil {
		return nil, err
	}
	switch version, present := meta["schema_version"]; {
	case !present && len(meta) == 0:
	case version == settingsJournalFenceVersion:
		src.reason, src.detail = journalReasonMoved, "the embedded journal is fenced and the state file names no journal file"
		return src, nil
	default:
		src.pair.Basis = journalBasisEmbedded
	}
	src.q = state
	return src, nil
}

func (p *ledgerJournalPair) describe(v settingsJournalPairView) {
	if v.State.Present {
		p.StateID = ledgerReason(v.State.StateID)
	}
	if v.Journal.Present {
		p.JournalID = ledgerReason(v.Journal.JournalID)
	}
	if !v.Result.Accepted {
		return
	}
	p.Relation = ledgerReason(v.Result.Relation)
	if n := v.Journal.Newest; n != nil {
		seq := n.Seq
		p.AppendSeq, p.AppendHead = &seq, ledgerReason(n.Head)
		if n.CommitRun != "" {
			commit := n.CommitSeq
			p.CommitSeq, p.CommitRunID, p.CommitID = &commit, ledgerReason(n.CommitRun), ledgerReason(n.CommitID)
		}
	}
}

func readLedgerJournalSet(ctx context.Context, state ledgerCtxQueryer, src *ledgerJournalSource, role storageRole, ident storageIdentity, req ledgerViewRequest, budget *ledgerRowBudget) (*ledgerAdoptedEvidence, *ledgerControlEvidence, *ledgerEngineEvidence, error) {
	journal, err := readLedgerJournalEvidence(ctx, state, src, role, ident, req, budget)
	if err != nil {
		return nil, nil, nil, err
	}
	if src.q == nil {
		reason, detail := ledgerJournalReasonOwnerUnbound, ""
		if journal.Reason != nil {
			reason = *journal.Reason
		}
		if journal.Detail != nil {
			detail = *journal.Detail
		}
		return journal, newLedgerControlEvidence().unavailable(reason, detail), newLedgerEngineEvidence().unavailable(reason, detail), nil
	}
	controls, err := readLedgerControlEvidence(ctx, src.q, journal, budget)
	if err != nil {
		return nil, nil, nil, err
	}
	engines, err := readLedgerEngineEvidence(ctx, src.q, journal, budget)
	if err != nil {
		return nil, nil, nil, err
	}
	return journal, controls, engines, nil
}
