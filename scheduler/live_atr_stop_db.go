package main

import (
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"time"
)

const liveATRStopSchemaDDL = `
CREATE TABLE IF NOT EXISTS hl_atr_stop_state (
    strategy_id TEXT NOT NULL,
    symbol TEXT NOT NULL,
    scope TEXT NOT NULL DEFAULT '',
    position_id TEXT NOT NULL DEFAULT '',
    side TEXT NOT NULL CHECK (side IN ('long','short')),
    account_key TEXT NOT NULL DEFAULT '',
    policy TEXT NOT NULL CHECK (policy IN ('tighten_only','bounded_widen')),
    max_widen_ratio REAL NOT NULL DEFAULT 0,
    owner TEXT NOT NULL CHECK (owner IN ('fixed_atr','fixed_atr_regime','trailing_atr','trailing_atr_regime')),
    atr_method TEXT NOT NULL DEFAULT '',
    atr_timeframe TEXT NOT NULL DEFAULT '',
    entry_atr REAL NOT NULL DEFAULT 0,
    frozen_reason TEXT NOT NULL DEFAULT '',
    basis_atr REAL NOT NULL DEFAULT 0,
    initial_trigger_px REAL NOT NULL DEFAULT 0,
    initial_distance REAL NOT NULL DEFAULT 0,
    booked_trigger_px REAL NOT NULL DEFAULT 0,
    booked_oid INTEGER NOT NULL DEFAULT 0,
    no_widen INTEGER NOT NULL DEFAULT 0 CHECK (no_widen IN (0, 1)),
    no_widen_reason TEXT NOT NULL DEFAULT '',
    last_bar_close_ms INTEGER NOT NULL DEFAULT 0,
    last_atr REAL NOT NULL DEFAULT 0,
    last_decision TEXT NOT NULL DEFAULT '',
    hold_reason TEXT NOT NULL DEFAULT '',
    intent_status TEXT NOT NULL DEFAULT '' CHECK (intent_status IN ('','submitting','unknown')),
    intent_kind TEXT NOT NULL DEFAULT '',
    intent_bar_close_ms INTEGER NOT NULL DEFAULT 0,
    intent_old_oid INTEGER NOT NULL DEFAULT 0,
    intent_old_trigger_px REAL NOT NULL DEFAULT 0,
    intent_requested_trigger_px REAL NOT NULL DEFAULT 0,
    intent_qty REAL NOT NULL DEFAULT 0,
    intent_basis_atr REAL NOT NULL DEFAULT 0,
    version INTEGER NOT NULL CHECK (version > 0),
    created_at_ms INTEGER NOT NULL,
    updated_at_ms INTEGER NOT NULL,
    PRIMARY KEY (strategy_id, symbol)
);
`

const liveATRStopColumns = `strategy_id, symbol, scope, position_id, side, account_key, policy, max_widen_ratio, owner,
    atr_method, atr_timeframe, entry_atr, frozen_reason, basis_atr, initial_trigger_px, initial_distance,
    booked_trigger_px, booked_oid, no_widen, no_widen_reason, last_bar_close_ms, last_atr, last_decision, hold_reason,
    intent_status, intent_kind, intent_bar_close_ms, intent_old_oid, intent_old_trigger_px, intent_requested_trigger_px,
    intent_qty, intent_basis_atr, version, created_at_ms, updated_at_ms`

func (sdb *StateDB) migrateLiveATRStopSchema() error {
	if _, err := sdb.db.Exec(liveATRStopSchemaDDL); err != nil {
		return fmt.Errorf("create hl_atr_stop_state table: %w", err)
	}
	return nil
}

func liveATRStopRowArgs(sid, symbol, scope string, st *liveATRStopState) []any {
	return []any{sid, symbol, scope, st.PositionID, st.Side, st.AccountKey, st.Policy, st.MaxWidenRatio, st.Owner,
		st.ATRMethod, st.Timeframe, st.EntryATR, st.FrozenReason, st.BasisATR, st.InitialTriggerPx, st.InitialDistance,
		st.BookedTriggerPx, st.BookedOID, boolToInt(st.NoWiden), st.NoWidenReason, st.LastBarCloseMs, st.LastATR, st.LastDecision, st.HoldReason,
		st.IntentStatus, st.IntentKind, st.IntentBarCloseMs, st.IntentOldOID, st.IntentOldTriggerPx, st.IntentRequestedTriggerPx,
		st.IntentQty, st.IntentBasisATR, st.Version, st.CreatedAtMs, st.UpdatedAtMs}
}

const liveATRStopInsertSQL = `INSERT INTO hl_atr_stop_state (` + liveATRStopColumns + `)
    VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

func liveATRStopPositionBound(pos *Position) bool {
	return pos != nil && pos.Quantity > 0 && pos.LiveATRStop != nil && (pos.Side == "long" || pos.Side == "short")
}

func (sdb *StateDB) writeLiveATRStopTx(tx *sql.Tx, s *StrategyState, scope PortfolioScope) error {
	if s == nil || !s.liveATRStopLoaded {
		return nil
	}
	sid, err := sdb.toStorageID(s.ID)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM hl_atr_stop_state WHERE strategy_id = ?`, sid); err != nil {
		return fmt.Errorf("delete hl_atr_stop_state for %s: %w", s.ID, err)
	}
	syms := make([]string, 0, len(s.Positions))
	for sym := range s.Positions {
		syms = append(syms, sym)
	}
	sort.Strings(syms)
	for _, sym := range syms {
		pos := s.Positions[sym]
		if !liveATRStopPositionBound(pos) {
			continue
		}
		st := *pos.LiveATRStop
		st.PositionID = pos.TradePositionID
		st.Side = pos.Side
		if st.Version <= 0 {
			st.Version = 1
		}
		if _, err := tx.Exec(liveATRStopInsertSQL, liveATRStopRowArgs(sid, sym, string(scope), &st)...); err != nil {
			return fmt.Errorf("insert hl_atr_stop_state %s/%s: %w", s.ID, sym, err)
		}
	}
	return nil
}

func (sdb *StateDB) persistLiveATRStop(s *StrategyState, scope PortfolioScope, symbol string, pos *Position, next *liveATRStopState, expectVersion int64) error {
	if sdb == nil || sdb.db == nil {
		return fmt.Errorf("state db unavailable")
	}
	if sdb.readOnly {
		return fmt.Errorf("%s state file is open read-only", sdb.storageRoleOf())
	}
	if s == nil || pos == nil || next == nil {
		return fmt.Errorf("live_atr_stop persist needs a strategy, a position and a state")
	}
	sid, err := sdb.toStorageID(s.ID)
	if err != nil {
		return err
	}
	row := *next
	row.PositionID = pos.TradePositionID
	row.Side = pos.Side
	tx, err := sdb.db.Begin()
	if err != nil {
		return fmt.Errorf("begin live_atr_stop persist: %w", err)
	}
	defer tx.Rollback()
	var curVersion, curBar int64
	var curPosition string
	err = tx.QueryRow(`SELECT version, last_bar_close_ms, position_id FROM hl_atr_stop_state WHERE strategy_id = ? AND symbol = ?`, sid, symbol).Scan(&curVersion, &curBar, &curPosition)
	switch {
	case err == sql.ErrNoRows:
	case err != nil:
		return fmt.Errorf("read hl_atr_stop_state %s/%s: %w", s.ID, symbol, err)
	default:
		if curPosition == row.PositionID {
			if curVersion != expectVersion {
				return fmt.Errorf("hl_atr_stop_state %s/%s is at version %d, expected %d", s.ID, symbol, curVersion, expectVersion)
			}
			if row.LastBarCloseMs < curBar {
				return fmt.Errorf("hl_atr_stop_state %s/%s last bar would move backwards (%d -> %d)", s.ID, symbol, curBar, row.LastBarCloseMs)
			}
		}
	}
	if _, err := tx.Exec(`DELETE FROM hl_atr_stop_state WHERE strategy_id = ? AND symbol = ?`, sid, symbol); err != nil {
		return fmt.Errorf("replace hl_atr_stop_state %s/%s: %w", s.ID, symbol, err)
	}
	if _, err := tx.Exec(liveATRStopInsertSQL, liveATRStopRowArgs(sid, symbol, string(scope), &row)...); err != nil {
		return fmt.Errorf("insert hl_atr_stop_state %s/%s: %w", s.ID, symbol, err)
	}
	if storeCommitHook != nil {
		if err := storeCommitHook(sdb.storageRoleOf()); err != nil {
			return fmt.Errorf("commit hook (%s): %w", sdb.storageRoleOf(), err)
		}
	}
	return tx.Commit()
}

type liveATRStopStoredRow struct {
	Symbol string
	Scope  string
	State  liveATRStopState
}

func (sdb *StateDB) loadLiveATRStopRows(sid string) ([]liveATRStopStoredRow, error) {
	rows, err := sdb.db.Query(`SELECT symbol, scope, position_id, side, account_key, policy, max_widen_ratio, owner,
		atr_method, atr_timeframe, entry_atr, frozen_reason, basis_atr, initial_trigger_px, initial_distance,
		booked_trigger_px, booked_oid, no_widen, no_widen_reason, last_bar_close_ms, last_atr, last_decision, hold_reason,
		intent_status, intent_kind, intent_bar_close_ms, intent_old_oid, intent_old_trigger_px, intent_requested_trigger_px,
		intent_qty, intent_basis_atr, version, created_at_ms, updated_at_ms
		FROM hl_atr_stop_state WHERE strategy_id = ? ORDER BY symbol`, sid)
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return nil, nil
		}
		return nil, fmt.Errorf("query hl_atr_stop_state: %w", err)
	}
	defer rows.Close()
	var out []liveATRStopStoredRow
	for rows.Next() {
		var r liveATRStopStoredRow
		var noWiden int
		st := &r.State
		if err := rows.Scan(&r.Symbol, &r.Scope, &st.PositionID, &st.Side, &st.AccountKey, &st.Policy, &st.MaxWidenRatio, &st.Owner,
			&st.ATRMethod, &st.Timeframe, &st.EntryATR, &st.FrozenReason, &st.BasisATR, &st.InitialTriggerPx, &st.InitialDistance,
			&st.BookedTriggerPx, &st.BookedOID, &noWiden, &st.NoWidenReason, &st.LastBarCloseMs, &st.LastATR, &st.LastDecision, &st.HoldReason,
			&st.IntentStatus, &st.IntentKind, &st.IntentBarCloseMs, &st.IntentOldOID, &st.IntentOldTriggerPx, &st.IntentRequestedTriggerPx,
			&st.IntentQty, &st.IntentBasisATR, &st.Version, &st.CreatedAtMs, &st.UpdatedAtMs); err != nil {
			return nil, fmt.Errorf("scan hl_atr_stop_state: %w", err)
		}
		st.NoWiden = noWiden == 1
		out = append(out, r)
	}
	return out, rows.Err()
}

func (st *StateStore) LoadLiveATRStops(state *AppState, cfg *Config) ([]string, error) {
	if st == nil || state == nil || cfg == nil {
		return nil, fmt.Errorf("state store unavailable")
	}
	var lines []string
	for _, sc := range cfg.Strategies {
		s := state.Strategies[sc.ID]
		if s == nil {
			continue
		}
		db, err := st.dbForStrategy(sc.ID)
		if err != nil {
			return nil, err
		}
		sid, err := db.toStorageID(sc.ID)
		if err != nil {
			return nil, err
		}
		rows, err := db.loadLiveATRStopRows(sid)
		if err != nil {
			return nil, err
		}
		s.liveATRStopLoaded = !db.readOnly
		for _, r := range rows {
			pos := s.Positions[r.Symbol]
			row := r.State
			if why := liveATRStopBindingMismatch(pos, &row); why != "" {
				lines = append(lines, fmt.Sprintf("[WARN] %s %s: %s state row not attached (%s); the position keeps its confirmed protection and its stop stays frozen until flat (#2216)", sc.ID, r.Symbol, liveATRStopKey, why))
				continue
			}
			attached := row
			attached.Conflict = liveATRStopConfigConflict(sc, cfg, &attached)
			pos.LiveATRStop = &attached
			if attached.Conflict != "" {
				lines = append(lines, fmt.Sprintf("[WARN] %s %s: %s conflict: %s; protection is kept, ATR updates and new exposure hold until the configuration matches again or the position is flat (#2216)", sc.ID, r.Symbol, liveATRStopKey, attached.Conflict))
			}
			if attached.IntentStatus != "" {
				lines = append(lines, fmt.Sprintf("[WARN] %s %s: %s replacement intent %q from bar %s is unresolved; the open orders are reconciled before any new ATR write (#2216)", sc.ID, r.Symbol, liveATRStopKey, attached.IntentStatus, formatClosedBarMs(attached.IntentBarCloseMs)))
			}
		}
	}
	return lines, nil
}

func liveATRStopBindingMismatch(pos *Position, row *liveATRStopState) string {
	switch {
	case pos == nil || pos.Quantity <= 0:
		return "no open position holds the symbol"
	case row.PositionID != pos.TradePositionID:
		return fmt.Sprintf("position id %q does not match the open position %q", row.PositionID, pos.TradePositionID)
	case row.Side != pos.Side:
		return fmt.Sprintf("side %q does not match the open position side %q", row.Side, pos.Side)
	case row.AccountKey != pos.AccountKey:
		return fmt.Sprintf("account %q does not match the open position account %q", row.AccountKey, pos.AccountKey)
	}
	return ""
}

func liveATRStopConfigConflict(sc StrategyConfig, cfg *Config, row *liveATRStopState) string {
	if row.FrozenReason != "" {
		return ""
	}
	policy := liveATRStopPolicy(sc)
	switch {
	case !liveATRStopActive(sc):
		return fmt.Sprintf("the position was admitted under policy %q but the configuration now resolves %q", row.Policy, policy)
	case row.Policy != policy:
		return fmt.Sprintf("the position was admitted under policy %q but the configuration now resolves %q", row.Policy, policy)
	case row.MaxWidenRatio != liveATRStopRatio(sc):
		return fmt.Sprintf("the position was admitted with max_widen_ratio %g but the configuration now has %g", row.MaxWidenRatio, liveATRStopRatio(sc))
	case row.ATRMethod != resolveATRMethod(sc, cfg):
		return fmt.Sprintf("the position was admitted under atr_method %q but the configuration now resolves %q", row.ATRMethod, resolveATRMethod(sc, cfg))
	}
	owner, why := resolveLiveATRStopOwner(sc)
	if why != "" {
		return "the configured stop owner is no longer eligible: " + why
	}
	if owner != row.Owner {
		return fmt.Sprintf("the position was admitted under stop owner %q but the configuration now resolves %q", row.Owner, owner)
	}
	return ""
}

func liveATRStopNowMs() int64 {
	return time.Now().UnixMilli()
}

func liveATRStopStoredConflict(store *StateStore, cfg *Config, sc StrategyConfig) string {
	if store == nil || cfg == nil {
		return ""
	}
	db, err := store.dbForStrategy(sc.ID)
	if err != nil {
		return fmt.Sprintf("%s state could not be read (%v), so a conflicting stop policy cannot be ruled out", liveATRStopKey, err)
	}
	sid, err := db.toStorageID(sc.ID)
	if err != nil {
		return fmt.Sprintf("%s state could not be read (%v), so a conflicting stop policy cannot be ruled out", liveATRStopKey, err)
	}
	rows, err := db.loadLiveATRStopRows(sid)
	if err != nil {
		return fmt.Sprintf("%s state could not be read (%v), so a conflicting stop policy cannot be ruled out", liveATRStopKey, err)
	}
	for _, r := range rows {
		row := r.State
		if why := liveATRStopConfigConflict(sc, cfg, &row); why != "" {
			return fmt.Sprintf("the open %s position holds %s state in conflict with the configuration (%s); new exposure holds until the configuration matches or the position is flat (#2216)", r.Symbol, liveATRStopKey, why)
		}
	}
	return ""
}

func pruneLiveATRStopRowsTx(tx *sql.Tx, keep []string) error {
	if len(keep) == 0 {
		if _, err := tx.Exec(`DELETE FROM hl_atr_stop_state`); err != nil {
			return fmt.Errorf("prune hl_atr_stop_state: %w", err)
		}
		return nil
	}
	marks := make([]string, len(keep))
	args := make([]interface{}, len(keep))
	for i, id := range keep {
		marks[i] = "?"
		args[i] = id
	}
	if _, err := tx.Exec("DELETE FROM hl_atr_stop_state WHERE strategy_id NOT IN ("+strings.Join(marks, ", ")+")", args...); err != nil {
		return fmt.Errorf("prune hl_atr_stop_state: %w", err)
	}
	return nil
}
