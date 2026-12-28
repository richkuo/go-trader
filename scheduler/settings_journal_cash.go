package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"
)

const (
	settingsJournalPinTimeout    = 200 * time.Millisecond
	settingsJournalPinMaxAge     = 60 * time.Second
	settingsJournalLedgerRowCap  = 1000000
	settingsJournalLedgerVersion = "trades-v1"
	settingsJournalAnchorProven  = "proven"
	settingsJournalAnchorUnknown = "unknown"
)

type settingsJournalPinnedView struct {
	role        storageRole
	conn        *sql.Conn
	tx          *sql.Tx
	cancel      context.CancelFunc
	pinnedAt    time.Time
	dataVersion int64
	once        sync.Once
}

func (v *settingsJournalPinnedView) release() {
	if v == nil {
		return
	}
	v.once.Do(func() {
		if v.tx != nil {
			v.tx.Rollback()
		}
		if v.conn != nil {
			v.conn.Close()
		}
		if v.cancel != nil {
			v.cancel()
		}
	})
}

type settingsJournalSaveReceipt struct {
	Role        string `json:"role"`
	FileID      string `json:"file_id,omitempty"`
	RunID       string `json:"run_id"`
	Generation  int64  `json:"generation"`
	Cycle       int64  `json:"cycle"`
	Committed   bool   `json:"committed"`
	SaveError   string `json:"save_error,omitempty"`
	ReadView    string `json:"read_view"`
	DataVersion int64  `json:"data_version,omitempty"`
	StateID     string `json:"state_id,omitempty"`
	CommitRunID string `json:"commit_run_id,omitempty"`
	CommitSeq   int64  `json:"commit_seq,omitempty"`
	CommitID    string `json:"commit_id,omitempty"`
}

type settingsJournalLedgerCut struct {
	Version         string `json:"version"`
	MaxRowID        int64  `json:"max_row_id"`
	Rows            int64  `json:"rows"`
	Digest          string `json:"digest"`
	MaxTimestamp    string `json:"max_timestamp,omitempty"`
	EffectiveCutoff string `json:"effective_cutoff"`
}

type settingsJournalCashAnchor struct {
	Status  string                     `json:"status"`
	Reason  string                     `json:"reason,omitempty"`
	Cash    *float64                   `json:"cash,omitempty"`
	Ledger  *settingsJournalLedgerCut  `json:"ledger,omitempty"`
	Receipt settingsJournalSaveReceipt `json:"receipt"`
}

func (jf *settingsJournalFile) pinAfterCommit(w *sql.Conn, preCommit int64, preErr error) (*settingsJournalPinnedView, string) {
	if !jf.isAvailable() {
		return nil, journalReasonUnavailable
	}
	if preErr != nil {
		return nil, "data_version_unreadable"
	}
	if err := settingsJournalFault("pin", jf.role); err != nil {
		return nil, "pin_failed"
	}
	ctx, cancel := context.WithTimeout(context.Background(), settingsJournalPinTimeout)
	defer cancel()
	conn, err := jf.pins.Conn(ctx)
	if err != nil {
		return nil, "reader_unavailable"
	}
	life, lifeCancel := context.WithTimeout(context.Background(), settingsJournalPinMaxAge)
	view := &settingsJournalPinnedView{role: jf.role, conn: conn, cancel: lifeCancel, pinnedAt: time.Now()}
	tx, err := conn.BeginTx(life, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		view.release()
		return nil, "reader_unavailable"
	}
	view.tx = tx
	var n int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM strategies").Scan(&n); err != nil {
		view.release()
		return nil, "read_view_failed"
	}
	var after int64
	if err := w.QueryRowContext(ctx, "PRAGMA data_version").Scan(&after); err != nil {
		view.release()
		return nil, "data_version_unreadable"
	}
	if after != preCommit {
		view.release()
		return nil, "intervening_commit"
	}
	view.dataVersion = after
	return view, ""
}

func settingsJournalFloat(v float64) string {
	return strconv.FormatFloat(v, 'g', -1, 64)
}

func anchorFromView(parent context.Context, view *settingsJournalPinnedView, storageID string, cutoff string) (*float64, *settingsJournalLedgerCut, string) {
	if view == nil || view.tx == nil {
		return nil, nil, "no_pinned_view"
	}
	if time.Since(view.pinnedAt) > settingsJournalPinMaxAge-5*time.Second {
		return nil, nil, "pinned_view_expired"
	}
	ctx, cancel := context.WithTimeout(parent, settingsJournalReadTimeout*5)
	defer cancel()
	var cash float64
	if err := view.tx.QueryRowContext(ctx, "SELECT cash FROM strategies WHERE id = ?", storageID).Scan(&cash); err != nil {
		if err == sql.ErrNoRows {
			return nil, nil, "book_row_absent"
		}
		return nil, nil, "cash_read_failed"
	}
	scan, err := settingsJournalScanLedger(ctx, view.tx, storageID, nil, nil)
	if err != nil {
		if errors.Is(err, errSettingsJournalLedgerTooLarge) {
			return nil, nil, "ledger_too_large"
		}
		return nil, nil, "ledger_read_failed"
	}
	cut := &settingsJournalLedgerCut{Version: settingsJournalLedgerVersion, EffectiveCutoff: cutoff,
		MaxRowID: scan.MaxRowID, Rows: scan.Rows, MaxTimestamp: scan.MaxTimestamp, Digest: scan.Digest}
	return &cash, cut, ""
}

var errSettingsJournalLedgerTooLarge = errors.New("ledger exceeds the cut row cap")

type settingsJournalCutPoint struct {
	StopRowID int64
	Rows      int64
	Digest    string
}

type settingsJournalLedgerScan struct {
	Rows         int64
	MaxRowID     int64
	MaxTimestamp string
	Digest       string
	Points       []settingsJournalCutPoint
}

func settingsJournalScanLedger(ctx context.Context, q settingsJournalQueryer, storageID string, stops []int64, onRow func(id int64, ts string) error) (*settingsJournalLedgerScan, error) {
	rows, err := q.QueryContext(ctx, `SELECT rowid, timestamp, symbol, position_id, side, quantity, price, value, trade_type, is_close, realized_pnl, exchange_fee, pnl_gross
		FROM trades WHERE strategy_id = ? ORDER BY rowid`, storageID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	h := sha256.New()
	fmt.Fprintf(h, "go-trader/settings-journal/ledger/%s\n", settingsJournalLedgerVersion)
	out := &settingsJournalLedgerScan{}
	next := 0
	emit := func() {
		out.Points = append(out.Points, settingsJournalCutPoint{StopRowID: stops[next], Rows: out.Rows, Digest: hex.EncodeToString(h.Sum(nil))})
		next++
	}
	for rows.Next() {
		var id, isClose, pnlGross int64
		var ts, sym, posID, side, typ string
		var qty, px, val, pnl, fee float64
		if err := rows.Scan(&id, &ts, &sym, &posID, &side, &qty, &px, &val, &typ, &isClose, &pnl, &fee, &pnlGross); err != nil {
			return nil, err
		}
		for next < len(stops) && id > stops[next] {
			emit()
		}
		out.Rows++
		if out.Rows > settingsJournalLedgerRowCap {
			return nil, errSettingsJournalLedgerTooLarge
		}
		if onRow != nil {
			if err := onRow(id, ts); err != nil {
				return nil, err
			}
		}
		out.MaxRowID = id
		if ts > out.MaxTimestamp {
			out.MaxTimestamp = ts
		}
		fmt.Fprintf(h, "%d|%q|%q|%q|%q|%s|%s|%s|%q|%d|%s|%s|%d\n", id, ts, sym, posID, side,
			settingsJournalFloat(qty), settingsJournalFloat(px), settingsJournalFloat(val), typ, isClose,
			settingsJournalFloat(pnl), settingsJournalFloat(fee), pnlGross)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for next < len(stops) {
		emit()
	}
	out.Digest = hex.EncodeToString(h.Sum(nil))
	return out, nil
}
