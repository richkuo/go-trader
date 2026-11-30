package main

import (
	"database/sql"
	"fmt"
)

func (sdb *StateDB) InsertTradeDiagnostics(row *TradeDiagnosticsRow) error {
	if sdb == nil || sdb.db == nil {
		return fmt.Errorf("state db unavailable")
	}
	if row == nil {
		return fmt.Errorf("nil diagnostics row")
	}
	sid, err := sdb.toStorageID(row.StrategyID)
	if err != nil {
		return err
	}
	return insertTradeDiagnosticsRowAs(sdb.db, row, sid)
}

type sqlExecer interface {
	Exec(query string, args ...interface{}) (sql.Result, error)
}

func insertTradeDiagnosticsRow(exec sqlExecer, row *TradeDiagnosticsRow) error {
	if row == nil {
		return fmt.Errorf("nil diagnostics row")
	}
	return insertTradeDiagnosticsRowAs(exec, row, row.StrategyID)
}

func insertTradeDiagnosticsRowAs(exec sqlExecer, row *TradeDiagnosticsRow, storageID string) error {
	if exec == nil {
		return fmt.Errorf("state db unavailable")
	}
	if row == nil {
		return fmt.Errorf("nil diagnostics row")
	}
	res, err := exec.Exec(`INSERT INTO trade_diagnostics
			(strategy_id, position_id, symbol, side, timeframe, regime_at_open, close_reason,
			 entry_price, exit_price, quantity, realized_pnl, entry_atr, stop_loss_atr_mult,
			 opened_at, closed_at, metrics_status, llm_verdict, hurst_at_open, hurst_size_mult)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		storageID, row.PositionID, row.Symbol, row.Side, row.Timeframe, row.RegimeAtOpen, row.CloseReason,
		row.EntryPrice, row.ExitPrice, row.Quantity, row.RealizedPnL, row.EntryATR, nullableFloat64(row.StopLossATRMult),
		formatTime(row.OpenedAt), formatTime(row.ClosedAt), row.MetricsStatus, nullableString(row.LLMVerdict),
		nullableFloat64(row.HurstAtOpen), nullableFloat64(row.HurstSizeMult))
	if err != nil {
		return fmt.Errorf("insert trade diagnostics for %s: %w", row.StrategyID, err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return fmt.Errorf("trade diagnostics rowid for %s: %w", row.StrategyID, err)
	}
	row.RowID = id
	return nil
}

func (sdb *StateDB) UpdateTradeDiagnosticsMetrics(rowID int64, timeframe string, m *tradeQualityMetrics, status string) error {
	if sdb == nil || sdb.db == nil {
		return fmt.Errorf("state db unavailable")
	}
	if sdb.readOnly {
		return fmt.Errorf("%s state file is open read-only", sdb.storageRoleOf())
	}
	if m == nil {
		_, err := sdb.db.Exec(
			`UPDATE trade_diagnostics SET timeframe = ?, metrics_status = ? WHERE rowid = ?`,
			timeframe, status, rowID)
		if err != nil {
			return fmt.Errorf("update trade diagnostics status row %d: %w", rowID, err)
		}
		return nil
	}
	_, err := sdb.db.Exec(
		`UPDATE trade_diagnostics
			SET timeframe = ?, mfe_price = ?, mae_price = ?, favorable_pct = ?, adverse_pct = ?,
			    capture_ratio = ?, metrics_status = ?
			WHERE rowid = ?`,
		timeframe, m.MFEPrice, m.MAEPrice, m.FavorablePct, m.AdversePct,
		nullableFloat64(m.CaptureRatio), status, rowID)
	if err != nil {
		return fmt.Errorf("update trade diagnostics metrics row %d: %w", rowID, err)
	}
	return nil
}

func (sdb *StateDB) scanTradeDiagnosticsRows(rows *sql.Rows) ([]TradeDiagnosticsRow, error) {
	var out []TradeDiagnosticsRow
	for rows.Next() {
		var r TradeDiagnosticsRow
		var slMult, mfe, mae, fav, adv, capture sql.NullFloat64
		var openedAt, closedAt string
		var verdict sql.NullString
		if err := rows.Scan(&r.RowID, &r.StrategyID, &r.PositionID, &r.Symbol, &r.Side, &r.Timeframe,
			&r.RegimeAtOpen, &r.CloseReason, &r.EntryPrice, &r.ExitPrice, &r.Quantity, &r.RealizedPnL,
			&r.EntryATR, &slMult, &openedAt, &closedAt, &mfe, &mae, &fav, &adv, &capture,
			&r.MetricsStatus, &verdict); err != nil {
			return nil, fmt.Errorf("scan trade diagnostics: %w", err)
		}
		r.OpenedAt = parseTime(openedAt)
		r.ClosedAt = parseTime(closedAt)
		r.StopLossATRMult = nullFloatPtr(slMult)
		r.MFEPrice = nullFloatPtr(mfe)
		r.MAEPrice = nullFloatPtr(mae)
		r.FavorablePct = nullFloatPtr(fav)
		r.AdversePct = nullFloatPtr(adv)
		r.CaptureRatio = nullFloatPtr(capture)
		if verdict.Valid {
			v := verdict.String
			r.LLMVerdict = &v
		}
		r.StrategyID = sdb.fromStorageID(r.StrategyID)
		r.SourceRole = sdb.storageRoleOf()
		out = append(out, r)
	}
	return out, rows.Err()
}

func nullFloatPtr(v sql.NullFloat64) *float64 {
	if !v.Valid {
		return nil
	}
	f := v.Float64
	return &f
}
