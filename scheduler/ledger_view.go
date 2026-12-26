package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"sync/atomic"
	"time"
)

const (
	ledgerViewDefaultConnWait         = 2 * time.Second
	ledgerViewDefaultTxAge            = 20 * time.Second
	ledgerViewDefaultMaxRows          = 400000
	ledgerViewDefaultMaxArtifactBytes = 64 << 20
	ledgerViewBusyMillis              = 250

	ledgerViewFaultAfterFirstPage = "after_first_trade_page"
	ledgerViewFaultBeforeJournal  = "before_journal"

	ledgerSourceCapture   = "capture_snapshot"
	ledgerSourceInProcess = "in_process_read"
)

var (
	errLedgerViewBusy         = errors.New("ledger view: another ledger read holds the read slot or the connection wait expired")
	errLedgerViewBudget       = errors.New("ledger view: row budget exhausted")
	errLedgerViewDeadline     = errors.New("ledger view: transaction age limit reached")
	errLedgerViewOwnership    = errors.New("ledger view: ownership check failed")
	errLedgerViewStaleSeal    = errors.New("ledger view: the journal seal is not in the read view")
	errLedgerViewRace         = errors.New("ledger view: journal adoption or publication changed during the read")
	errLedgerViewArtifactSize = errors.New("ledger view: artifact size limit reached")
)

var ledgerViewFault = func(point string) error { return nil }

var (
	ledgerViewOpenHandles   atomic.Int64
	ledgerViewHandlesOpened atomic.Int64
)

type ledgerViewLimits struct {
	ConnWait         time.Duration
	TxAge            time.Duration
	MaxRows          int
	MaxArtifactBytes int
}

func (l ledgerViewLimits) withDefaults() ledgerViewLimits {
	if l.ConnWait <= 0 {
		l.ConnWait = ledgerViewDefaultConnWait
	}
	if l.TxAge <= 0 {
		l.TxAge = ledgerViewDefaultTxAge
	}
	if l.MaxRows <= 0 {
		l.MaxRows = ledgerViewDefaultMaxRows
	}
	if l.MaxArtifactBytes <= 0 {
		l.MaxArtifactBytes = ledgerViewDefaultMaxArtifactBytes
	}
	return l
}

type ledgerViewRequest struct {
	ProcessID string
	Partition RiskPartition
	PageSize  int
	Limits    ledgerViewLimits
	Kind      string
	Candidate *settingsJournalCandidate
	Clock     func() time.Time
}

type ledgerView struct {
	Ident           storageIdentity
	Trades          *ledgerFileRead
	Wallet          *ledgerWalletRead
	Journal         *ledgerAdoptedEvidence
	Controls        *ledgerControlEvidence
	Engines         *ledgerEngineEvidence
	DataVersion     int64
	ReadStartedAt   time.Time
	ReadCompletedAt time.Time
	RowsRead        int
}

func (req ledgerViewRequest) now() time.Time {
	if req.Clock != nil {
		return req.Clock().UTC()
	}
	return time.Now().UTC()
}

func (st *StateStore) acquireLedgerReadSlot(ctx context.Context, wait time.Duration) (func(), error) {
	release := func() { <-st.ledgerSlot }
	select {
	case st.ledgerSlot <- struct{}{}:
		return release, nil
	default:
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case st.ledgerSlot <- struct{}{}:
		return release, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		return nil, errLedgerViewBusy
	}
}

func (sdb *StateDB) ledgerViewHandle() (*sql.DB, func(), error) {
	if sdb == nil || sdb.db == nil {
		return nil, nil, fmt.Errorf("state db unavailable")
	}
	if sdb.readOnly {
		return sdb.db, func() {}, nil
	}
	if isInMemoryDBPath(sdb.path) {
		return nil, nil, fmt.Errorf("an in-process ledger read needs a state file on disk; an in-memory state file has only the writer connection")
	}
	abs, err := filepath.Abs(sdb.path)
	if err != nil {
		return nil, nil, fmt.Errorf("resolve state file %q: %w", sdb.path, err)
	}
	q := url.Values{}
	q.Add("mode", "ro")
	q.Add("_pragma", fmt.Sprintf("busy_timeout(%d)", ledgerViewBusyMillis))
	q.Add("_pragma", "query_only(1)")
	dsn := (&url.URL{Scheme: "file", Path: abs, RawQuery: q.Encode()}).String()
	db, err := sql.Open("sqlite", dsn)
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

func ledgerViewMapError(parent, txCtx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if perr := parent.Err(); perr != nil {
		return fmt.Errorf("ledger read cancelled: %w", perr)
	}
	if errors.Is(txCtx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("%w: %v", errLedgerViewDeadline, err)
	}
	return err
}

func (st *StateStore) ReadLedgerView(ctx context.Context, req ledgerViewRequest) (*ledgerView, error) {
	if st == nil {
		return nil, fmt.Errorf("state store unavailable")
	}
	if req.PageSize <= 0 {
		req.PageSize = ledgerExportPageSize
	}
	limits := req.Limits.withDefaults()
	db, ident, err := st.ledgerDBForStrategy(req.ProcessID)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errLedgerViewOwnership, err)
	}
	if ident.Partition != req.Partition {
		return nil, fmt.Errorf("%w: strategy %q is stored in partition %s, not %s", errLedgerViewOwnership, req.ProcessID, ident.Partition.String(), req.Partition.String())
	}
	if req.Partition.IsLive() && ident.Role != storageRolePrimary {
		return nil, fmt.Errorf("%w: live strategy %q is stored in the %s file, not the primary file that holds the live wallet", errLedgerViewOwnership, req.ProcessID, ident.Role)
	}
	storageID, err := db.toStorageID(req.ProcessID)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errLedgerViewOwnership, err)
	}
	if storageID != ident.StorageID {
		return nil, fmt.Errorf("%w: strategy %q translated to %q in the %s state file, want %q", errLedgerViewOwnership, req.ProcessID, storageID, ident.Role, ident.StorageID)
	}
	release, err := st.acquireLedgerReadSlot(ctx, limits.ConnWait)
	if err != nil {
		return nil, err
	}
	defer release()
	handle, closeHandle, err := db.ledgerViewHandle()
	if err != nil {
		return nil, err
	}
	defer closeHandle()
	connCtx, cancelConn := context.WithTimeout(ctx, limits.ConnWait)
	conn, err := handle.Conn(connCtx)
	cancelConn()
	if err != nil {
		if perr := ctx.Err(); perr != nil {
			return nil, fmt.Errorf("ledger read cancelled: %w", perr)
		}
		return nil, fmt.Errorf("%w: %v", errLedgerViewBusy, err)
	}
	defer conn.Close()
	txCtx, cancelTx := context.WithTimeout(ctx, limits.TxAge)
	defer cancelTx()
	started := req.now()
	tx, err := conn.BeginTx(txCtx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, ledgerViewMapError(ctx, txCtx, fmt.Errorf("begin ledger read: %w", err))
	}
	budget := &ledgerRowBudget{max: limits.MaxRows}
	view, err := readLedgerView(txCtx, tx, db.storageRoleOf(), ident, req, budget)
	rbErr := tx.Rollback()
	if err != nil {
		return nil, ledgerViewMapError(ctx, txCtx, err)
	}
	if rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
		return nil, fmt.Errorf("end ledger read: %w", rbErr)
	}
	view.ReadStartedAt = started
	view.ReadCompletedAt = req.now()
	view.RowsRead = budget.used
	return view, nil
}

func readLedgerView(ctx context.Context, q ledgerCtxQueryer, role storageRole, ident storageIdentity, req ledgerViewRequest, budget *ledgerRowBudget) (*ledgerView, error) {
	if role != ident.Role {
		return nil, fmt.Errorf("%w: the %s state file handle is bound to role %s", errLedgerViewOwnership, ident.Role, role)
	}
	if err := readLedgerStoredStrategy(ctx, q, role, ident.StorageID, req.ProcessID); err != nil {
		return nil, err
	}
	view := &ledgerView{Ident: ident}
	if err := q.QueryRowContext(ctx, "PRAGMA data_version").Scan(&view.DataVersion); err != nil {
		return nil, fmt.Errorf("read the data version: %w", err)
	}
	trades, err := readLedgerTradesTx(ctx, q, role, ident.StorageID, req.PageSize, budget)
	if err != nil {
		return nil, err
	}
	view.Trades = trades
	if req.Partition.IsLive() {
		wallet, err := readLedgerWalletOrphansTx(ctx, q, role, req.PageSize, budget)
		if err != nil {
			return nil, err
		}
		view.Wallet = wallet
	}
	if err := ledgerViewFault(ledgerViewFaultBeforeJournal); err != nil {
		return nil, err
	}
	journal, err := readLedgerJournalEvidence(ctx, q, role, ident, req, budget)
	if err != nil {
		return nil, err
	}
	view.Journal = journal
	controls, err := readLedgerControlEvidence(ctx, q, journal, budget)
	if err != nil {
		return nil, err
	}
	view.Controls = controls
	engines, err := readLedgerEngineEvidence(ctx, q, journal, budget)
	if err != nil {
		return nil, err
	}
	view.Engines = engines
	return view, nil
}
