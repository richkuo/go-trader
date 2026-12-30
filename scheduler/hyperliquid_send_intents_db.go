package main

import (
	"database/sql"
	"fmt"
	"strings"
)

const (
	hlIntentSignal = "signal"
	hlIntentManual = "manual"
	hlIntentHedge  = "hedge"
	hlIntentLimit  = "limit"
	hlIntentClose  = "close"

	hlIntentSubmitting = "submitting"
	hlIntentUnknown    = "unknown"
	hlIntentSettling   = "settling"
	hlIntentSettled    = "settled"
	hlIntentNoFill     = "no_fill"
	hlIntentCleared    = "cleared"
)

const hlUnresolvedIntentSQL = `('submitting','unknown','settling')`

const hlSendIntentSchemaDDL = `
CREATE TABLE IF NOT EXISTS hl_send_intents (
    intent_id TEXT PRIMARY KEY,
    strategy_id TEXT NOT NULL CHECK (strategy_id != ''),
    account_key TEXT NOT NULL CHECK (account_key != ''),
    coin TEXT NOT NULL CHECK (coin != ''),
    kind TEXT NOT NULL CHECK (kind IN ('signal','manual','hedge','limit','close')),
    side TEXT NOT NULL CHECK (side IN ('buy','sell')),
    cloid TEXT NOT NULL CHECK (cloid != ''),
    stop_cloid TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL CHECK (status IN ('submitting','unknown','settling','settled','no_fill','cleared')),
    venue_order_id TEXT NOT NULL DEFAULT '',
    expires_after_ms INTEGER NOT NULL DEFAULT 0,
    stop_expires_after_ms INTEGER NOT NULL DEFAULT 0,
    request_json TEXT NOT NULL CHECK (request_json != ''),
    evidence_json TEXT NOT NULL DEFAULT '',
    hold_reason TEXT NOT NULL DEFAULT '',
    confirmed_qty REAL NOT NULL DEFAULT 0,
    confirmed_px REAL NOT NULL DEFAULT 0,
    confirmed_fee REAL NOT NULL DEFAULT 0,
    created_at_ms INTEGER NOT NULL,
    updated_at_ms INTEGER NOT NULL
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_hl_send_intents_cloid
    ON hl_send_intents(account_key, cloid);
CREATE UNIQUE INDEX IF NOT EXISTS idx_hl_send_intents_one_unresolved
    ON hl_send_intents(account_key, strategy_id, coin)
    WHERE kind != 'close' AND status IN ('submitting','unknown','settling');
`

const hlSendIntentColumns = `intent_id, strategy_id, account_key, coin, kind, side, cloid, stop_cloid, status, venue_order_id,
    expires_after_ms, stop_expires_after_ms, request_json, evidence_json, hold_reason,
    confirmed_qty, confirmed_px, confirmed_fee, created_at_ms, updated_at_ms`

func (sdb *StateDB) migrateHLSendIntentSchema() error {
	if _, err := sdb.db.Exec(hlSendIntentSchemaDDL); err != nil {
		return fmt.Errorf("create Hyperliquid send intent table: %w", err)
	}
	return nil
}

func (sdb *StateDB) hlSendIntentOwner(procID string) (string, error) {
	if strings.TrimSpace(procID) == "" {
		return "", fmt.Errorf("a Hyperliquid send intent needs a strategy")
	}
	if sdb.ident != nil {
		if owned, ok := sdb.ident.procPartition[procID]; ok && owned != livePartition {
			return "", fmt.Errorf("strategy %q is owned by the %s partition; Hyperliquid send intents are live-only", procID, partitionLabel(owned))
		}
	}
	return sdb.toStorageID(procID)
}

func (sdb *StateDB) loadHLSendIntents(where string, args ...any) ([]*hlSendIntent, error) {
	exists, err := tableExists(sdb, "hl_send_intents")
	if err != nil || !exists {
		return nil, err
	}
	rows, err := sdb.db.Query(`SELECT `+hlSendIntentColumns+` FROM hl_send_intents WHERE `+where+` ORDER BY created_at_ms, intent_id`, args...)
	if err != nil {
		return nil, fmt.Errorf("read Hyperliquid send intents: %w", err)
	}
	defer rows.Close()
	var out []*hlSendIntent
	for rows.Next() {
		in := &hlSendIntent{}
		if err := rows.Scan(&in.ID, &in.StrategyID, &in.AccountKey, &in.Coin, &in.Kind, &in.Side, &in.Cloid, &in.StopCloid, &in.Status, &in.VenueOrderID,
			&in.ExpiresAfterMs, &in.StopExpiresAfterMs, &in.RequestJSON, &in.EvidenceJSON, &in.HoldReason,
			&in.ConfirmedQty, &in.ConfirmedPx, &in.ConfirmedFee, &in.CreatedAtMs, &in.UpdatedAtMs); err != nil {
			return nil, fmt.Errorf("scan a Hyperliquid send intent: %w", err)
		}
		if procID, mapped := sdb.mapStoredStrategyID(in.StrategyID); mapped {
			in.StrategyID = procID
		} else {
			in.unmapped = true
		}
		out = append(out, in)
	}
	return out, rows.Err()
}

func (sdb *StateDB) hlSendIntentTx(run func(tx *sql.Tx) (sql.Result, error)) (int64, error) {
	if sdb == nil || sdb.db == nil {
		return 0, fmt.Errorf("state db unavailable")
	}
	if sdb.readOnly {
		return 0, fmt.Errorf("%s state file is open read-only", sdb.storageRoleOf())
	}
	tx, err := sdb.db.Begin()
	if err != nil {
		return 0, fmt.Errorf("begin Hyperliquid send intent write: %w", err)
	}
	defer tx.Rollback()
	res, err := run(tx)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return 0, err
	}
	if storeCommitHook != nil {
		if err := storeCommitHook(sdb.storageRoleOf()); err != nil {
			return 0, fmt.Errorf("commit hook (%s): %w", sdb.storageRoleOf(), err)
		}
	}
	return n, tx.Commit()
}

func (sdb *StateDB) reserveHLSendIntent(in *hlSendIntent) error {
	sid, err := sdb.hlSendIntentOwner(in.StrategyID)
	if err != nil {
		return err
	}
	_, err = sdb.hlSendIntentTx(func(tx *sql.Tx) (sql.Result, error) {
		return tx.Exec(`INSERT INTO hl_send_intents (`+hlSendIntentColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			in.ID, sid, in.AccountKey, in.Coin, in.Kind, in.Side, in.Cloid, in.StopCloid, in.Status, in.VenueOrderID,
			in.ExpiresAfterMs, in.StopExpiresAfterMs, in.RequestJSON, in.EvidenceJSON, in.HoldReason,
			in.ConfirmedQty, in.ConfirmedPx, in.ConfirmedFee, in.CreatedAtMs, in.UpdatedAtMs)
	})
	if err != nil {
		return fmt.Errorf("save the send intent of %s %s: %w", in.StrategyID, in.Coin, err)
	}
	return nil
}

func (sdb *StateDB) updateHLSendIntent(in *hlSendIntent, from string) error {
	n, err := sdb.hlSendIntentTx(func(tx *sql.Tx) (sql.Result, error) {
		return tx.Exec(`UPDATE hl_send_intents SET status = ?, venue_order_id = CASE WHEN ? != '' THEN ? ELSE venue_order_id END,
			evidence_json = ?, hold_reason = ?, confirmed_qty = ?, confirmed_px = ?, confirmed_fee = ?, updated_at_ms = ?
			WHERE intent_id = ? AND cloid = ? AND status = ?`,
			in.Status, in.VenueOrderID, in.VenueOrderID, in.EvidenceJSON, in.HoldReason, in.ConfirmedQty, in.ConfirmedPx, in.ConfirmedFee, in.UpdatedAtMs,
			in.ID, in.Cloid, from)
	})
	if err != nil {
		return fmt.Errorf("save send intent %s as %s: %w", in.ID, in.Status, err)
	}
	if n != 1 {
		return fmt.Errorf("send intent %s is no longer %s", in.ID, from)
	}
	return nil
}

func (sdb *StateDB) settleBookedHLSendIntent(in *hlSendIntent, orderID string, nowMs int64) (bool, error) {
	if orderID == "" {
		return false, nil
	}
	sid, err := sdb.hlSendIntentOwner(in.StrategyID)
	if err != nil {
		return false, err
	}
	n, err := sdb.hlSendIntentTx(func(tx *sql.Tx) (sql.Result, error) {
		return tx.Exec(`UPDATE hl_send_intents SET status = 'settled', venue_order_id = ?, hold_reason = '', updated_at_ms = ?
			WHERE intent_id = ? AND strategy_id = ? AND status IN `+hlUnresolvedIntentSQL+` AND (
			    EXISTS (SELECT 1 FROM trades WHERE strategy_id = ? AND exchange_order_id = ?)
			 OR EXISTS (SELECT 1 FROM pending_manual_actions WHERE strategy_id = ? AND exchange_order_id = ?)
			 OR EXISTS (SELECT 1 FROM pending_limit_orders WHERE strategy_id = ? AND CAST(order_oid AS TEXT) = ?))`,
			orderID, nowMs, in.ID, sid, sid, orderID, sid, orderID, sid, orderID)
	})
	return n == 1, err
}

func (st *StateStore) unresolvedHLSendIntents() ([]*hlSendIntent, error) {
	db, err := st.liveFile()
	if err != nil {
		return nil, err
	}
	return db.loadHLSendIntents(`status IN ` + hlUnresolvedIntentSQL)
}

func (st *StateStore) readHLSendIntent(id string) (*hlSendIntent, error) {
	db, err := st.liveFile()
	if err != nil {
		return nil, err
	}
	rows, err := db.loadHLSendIntents(`intent_id = ?`, id)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("no Hyperliquid send intent %s", id)
	}
	return rows[0], nil
}
