package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

const (
	tradeAttributionColumnsSQL       = "reference_price, COALESCE(reference_source, '') AS reference_source, COALESCE(reference_order_binding, '') AS reference_order_binding, COALESCE(open_strategy, '') AS open_strategy, COALESCE(entry_style, '') AS entry_style"
	tradeAttributionLegacyColumnsSQL = "NULL AS reference_price, '' AS reference_source, '' AS reference_order_binding, '' AS open_strategy, '' AS entry_style"
)

var tradeAttributionColumnNames = []string{"reference_price", "reference_source", "reference_order_binding", "open_strategy", "entry_style"}

func tradeAttributionProjection(q ledgerQueryer) (string, error) {
	rows, err := q.Query("PRAGMA table_info(trades)")
	if err != nil {
		return "", fmt.Errorf("read trades schema: %w", err)
	}
	defer rows.Close()
	have := make(map[string]bool)
	for rows.Next() {
		var cid, notnull, pk int
		var name, ctype string
		var dflt any
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return "", fmt.Errorf("scan trades schema: %w", err)
		}
		have[name] = true
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("iterate trades schema: %w", err)
	}
	present := 0
	for _, c := range tradeAttributionColumnNames {
		if have[c] {
			present++
		}
	}
	switch present {
	case len(tradeAttributionColumnNames):
		return tradeAttributionColumnsSQL, nil
	case 0:
		return tradeAttributionLegacyColumnsSQL, nil
	default:
		return "", fmt.Errorf("trades table has %d of the %d attribution columns; start the daemon once so the migration completes", present, len(tradeAttributionColumnNames))
	}
}

type tradeAttributionScan struct {
	refPrice sql.NullFloat64
	refSrc   string
	binding  string
	openStr  string
	style    string
}

func (a *tradeAttributionScan) dest() []interface{} {
	return []interface{}{&a.refPrice, &a.refSrc, &a.binding, &a.openStr, &a.style}
}

func (a *tradeAttributionScan) apply(t *Trade) {
	t.ReferencePrice = nullFloatPtr(a.refPrice)
	t.ReferenceSource = a.refSrc
	t.ReferenceOrderBinding = a.binding
	t.OpenStrategy = a.openStr
	t.EntryStyle = a.style
}

const tradeAttributionLedgerColumns = "rowid, timestamp, strategy_id, symbol, COALESCE(position_id, '') AS position_id, side, quantity, price, value, trade_type, details, exchange_order_id, exchange_fee, is_close, realized_pnl, COALESCE(regime, '') AS regime, COALESCE(manual, 0) AS manual, COALESCE(pnl_gross, 0) AS pnl_gross, COALESCE(fee_source, '') AS fee_source"

func (sdb *StateDB) scanAttributionTrade(rows *sql.Rows) (Trade, error) {
	var t Trade
	var tsStr string
	var isCloseInt, manualInt, pnlGrossInt int
	var attr tradeAttributionScan
	dest := []interface{}{&t.sourceRowID, &tsStr, &t.StrategyID, &t.Symbol, &t.PositionID, &t.Side, &t.Quantity, &t.Price, &t.Value, &t.TradeType, &t.Details, &t.ExchangeOrderID, &t.ExchangeFee, &isCloseInt, &t.RealizedPnL, &t.Regime, &manualInt, &pnlGrossInt, &t.FeeSource}
	dest = append(dest, attr.dest()...)
	if err := rows.Scan(dest...); err != nil {
		return Trade{}, fmt.Errorf("scan attribution trade: %w", err)
	}
	t.StrategyID = sdb.fromStorageID(t.StrategyID)
	t.sourceRole = sdb.storageRoleOf()
	t.Timestamp = parseTime(tsStr)
	t.IsClose = isCloseInt != 0
	t.Manual = manualInt != 0
	t.PnLGross = pnlGrossInt != 0
	attr.apply(&t)
	t.persisted = true
	return t, nil
}

type attributionFileRead struct {
	Role             storageRole
	Trades           []Trade
	Diagnostics      []TradeDiagnosticsRow
	Book             []attributionBookRow
	DiagnosticsTable bool
}

type attributionBookRow struct {
	StrategyID string
	PositionID string
	Symbol     string
	Quantity   float64
	Side       string
}

const attributionDiagnosticsColumns = `rowid, strategy_id, position_id, symbol, side, timeframe, regime_at_open, close_reason,
			entry_price, exit_price, quantity, realized_pnl, entry_atr, stop_loss_atr_mult,
			opened_at, closed_at, mfe_price, mae_price, favorable_pct, adverse_pct, capture_ratio,
			metrics_status, llm_verdict`

func attributionStorageCondition(storageIDs []string) (string, []interface{}) {
	if storageIDs == nil {
		return "", nil
	}
	placeholders := make([]string, len(storageIDs))
	args := make([]interface{}, len(storageIDs))
	for i, id := range storageIDs {
		placeholders[i] = "?"
		args[i] = id
	}
	return "strategy_id IN (" + strings.Join(placeholders, ",") + ")", args
}

func attributionWhere(conds ...string) string {
	var parts []string
	for _, c := range conds {
		if c != "" {
			parts = append(parts, c)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return " WHERE " + strings.Join(parts, " AND ")
}

func attributionStorageFilter(storageIDs []string) (string, []interface{}) {
	cond, args := attributionStorageCondition(storageIDs)
	return attributionWhere(cond), args
}

func attributionSinceBound(since time.Time) string {
	return since.UTC().Truncate(time.Second).Format("2006-01-02T15:04:05")
}

type attributionReadQueries struct {
	trades    string
	tradeArgs []interface{}
	diags     string
	diagArgs  []interface{}
}

func attributionQueries(projection, stratCond string, stratArgs []interface{}, hasDiag bool, since time.Time) attributionReadQueries {
	var q attributionReadQueries
	tradeCols := "SELECT " + tradeAttributionLedgerColumns + ", " + projection
	if since.IsZero() {
		q.trades = tradeCols + " FROM trades" + attributionWhere(stratCond) + " ORDER BY strategy_id ASC, position_id ASC, timestamp ASC, rowid ASC"
		q.tradeArgs = stratArgs
		q.diags = "SELECT " + attributionDiagnosticsColumns + " FROM trade_diagnostics" + attributionWhere(stratCond) + " ORDER BY rowid ASC"
		q.diagArgs = stratArgs
		return q
	}
	bound := attributionSinceBound(since)
	withArgs := func(extra ...interface{}) []interface{} {
		out := append([]interface{}(nil), stratArgs...)
		return append(out, extra...)
	}
	keys := "SELECT strategy_id, position_id FROM trades" + attributionWhere(stratCond, "position_id IS NOT NULL", "position_id <> ''", "timestamp >= ?")
	keyArgs := withArgs(bound)
	if hasDiag {
		keys += " UNION SELECT strategy_id, position_id FROM trade_diagnostics" + attributionWhere(stratCond, "position_id IS NOT NULL", "position_id <> ''", "closed_at >= ?")
		keyArgs = append(keyArgs, withArgs(bound)...)
	}
	with := "WITH attribution_keys(k_sid, k_pid) AS (" + keys + ") "
	q.trades = with + tradeCols + " FROM trades JOIN attribution_keys ON trades.strategy_id = attribution_keys.k_sid AND trades.position_id = attribution_keys.k_pid" +
		" UNION ALL " + tradeCols + " FROM trades" + attributionWhere(stratCond, "(position_id IS NULL OR position_id = '')", "timestamp >= ?") +
		" ORDER BY strategy_id ASC, position_id ASC, timestamp ASC, rowid ASC"
	q.tradeArgs = append(append([]interface{}(nil), keyArgs...), withArgs(bound)...)
	q.diags = with + "SELECT " + attributionDiagnosticsColumns + " FROM trade_diagnostics JOIN attribution_keys ON trade_diagnostics.strategy_id = attribution_keys.k_sid AND trade_diagnostics.position_id = attribution_keys.k_pid" +
		" UNION ALL SELECT " + attributionDiagnosticsColumns + " FROM trade_diagnostics" + attributionWhere(stratCond, "(position_id IS NULL OR position_id = '')", "closed_at >= ?") +
		" ORDER BY rowid ASC"
	q.diagArgs = append(append([]interface{}(nil), keyArgs...), withArgs(bound)...)
	return q
}

func (sdb *StateDB) attributionStorageIDs(ids []string) ([]string, error) {
	if ids == nil {
		return nil, nil
	}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		sid, err := sdb.toStorageID(id)
		if err != nil {
			return nil, err
		}
		out = append(out, sid)
	}
	return out, nil
}

var errAttributionReadBudget = errors.New("read budget exceeded")

type attributionReadLimits struct {
	Edge    bool
	MaxRows int
}

type attributionRowBudget struct {
	max  int
	used int
}

func (b *attributionRowBudget) limitClause() (string, []interface{}) {
	if b == nil || b.max <= 0 {
		return "", nil
	}
	return " LIMIT ?", []interface{}{b.max - b.used + 1}
}

func (b *attributionRowBudget) take() error {
	if b == nil || b.max <= 0 {
		return nil
	}
	b.used++
	if b.used > b.max {
		return fmt.Errorf("%w: more than %d rows are needed to verify coverage", errAttributionReadBudget, b.max)
	}
	return nil
}

const attributionWellFormedTimestamp = "[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]T[0-9][0-9]:[0-9][0-9]:[0-9][0-9]*Z"

func attributionTimeAtOrAfter(col string) string {
	return "(" + col + " >= ? OR " + col + " IS NULL OR NOT (" + col + " GLOB '" + attributionWellFormedTimestamp + "'))"
}

func edgeSinceQueries(projection, stratCond string, stratArgs []interface{}, hasDiag bool, since time.Time) attributionReadQueries {
	var q attributionReadQueries
	bound := attributionSinceBound(since)
	withArgs := func(extra ...interface{}) []interface{} {
		out := append([]interface{}(nil), stratArgs...)
		return append(out, extra...)
	}
	tradeCols := "SELECT " + tradeAttributionLedgerColumns + ", " + projection
	keys := "SELECT strategy_id, position_id FROM trades" + attributionWhere(stratCond, "position_id IS NOT NULL", "position_id <> ''", attributionTimeAtOrAfter("timestamp"))
	keyArgs := withArgs(bound)
	if hasDiag {
		keys += " UNION SELECT strategy_id, position_id FROM trade_diagnostics" + attributionWhere(stratCond, "position_id IS NOT NULL", "position_id <> ''", attributionTimeAtOrAfter("closed_at"))
		keyArgs = append(keyArgs, withArgs(bound)...)
	}
	with := "WITH attribution_keys(k_sid, k_pid) AS (" + keys + ") "
	q.trades = with + tradeCols + " FROM trades JOIN attribution_keys ON trades.strategy_id = attribution_keys.k_sid AND trades.position_id = attribution_keys.k_pid" +
		" UNION ALL " + tradeCols + " FROM trades" + attributionWhere(stratCond, "(position_id IS NULL OR position_id = '')", attributionTimeAtOrAfter("timestamp")) +
		" ORDER BY strategy_id ASC, position_id ASC, timestamp ASC, rowid ASC"
	q.tradeArgs = append(append([]interface{}(nil), keyArgs...), withArgs(bound)...)
	q.diags = with + "SELECT " + attributionDiagnosticsColumns + " FROM trade_diagnostics JOIN attribution_keys ON trade_diagnostics.strategy_id = attribution_keys.k_sid AND trade_diagnostics.position_id = attribution_keys.k_pid" +
		" UNION ALL SELECT " + attributionDiagnosticsColumns + " FROM trade_diagnostics" + attributionWhere(stratCond, "(position_id IS NULL OR position_id = '')", attributionTimeAtOrAfter("closed_at")) +
		" ORDER BY rowid ASC"
	q.diagArgs = append(append([]interface{}(nil), keyArgs...), withArgs(bound)...)
	return q
}

func edgeSupplementLowerBound(trades []Trade, diags []TradeDiagnosticsRow) (time.Time, bool) {
	opens := map[string]time.Time{}
	keys := map[string]bool{}
	for _, d := range diags {
		if d.PositionID != "" {
			keys[d.StrategyID+"\x00"+d.PositionID] = true
		}
	}
	for _, t := range trades {
		if t.PositionID == "" || t.TradeType == TradeTypeFunding || t.TradeType == quoteFeeAdjustmentType {
			continue
		}
		k := t.StrategyID + "\x00" + t.PositionID
		keys[k] = true
		if t.IsClose || t.Timestamp.IsZero() {
			continue
		}
		if cur, ok := opens[k]; !ok || t.Timestamp.Before(cur) {
			opens[k] = t.Timestamp
		}
	}
	var lower time.Time
	for k := range keys {
		at, ok := opens[k]
		if !ok {
			return time.Time{}, false
		}
		if lower.IsZero() || at.Before(lower) {
			lower = at
		}
	}
	return lower, true
}

func (sdb *StateDB) queryAttributionTrades(ctx context.Context, tx *sql.Tx, budget *attributionRowBudget, query string, args []interface{}, out []Trade) ([]Trade, error) {
	limit, limitArgs := budget.limitClause()
	rows, err := tx.QueryContext(ctx, query+limit, append(append([]interface{}(nil), args...), limitArgs...)...)
	if err != nil {
		return nil, fmt.Errorf("query attribution trades: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		if err := budget.take(); err != nil {
			return nil, err
		}
		t, err := sdb.scanAttributionTrade(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate attribution trades: %w", err)
	}
	return out, nil
}

func (sdb *StateDB) readAttributionFile(ids []string, since time.Time) (*attributionFileRead, error) {
	return sdb.readAttributionFileWith(context.Background(), ids, since, attributionReadLimits{})
}

func (sdb *StateDB) readAttributionFileWith(ctx context.Context, ids []string, since time.Time, limits attributionReadLimits) (*attributionFileRead, error) {
	if sdb == nil || sdb.db == nil {
		return nil, fmt.Errorf("state db unavailable")
	}
	out := &attributionFileRead{Role: sdb.storageRoleOf()}
	if ids != nil && len(ids) == 0 {
		return out, nil
	}
	storageIDs, err := sdb.attributionStorageIDs(ids)
	if err != nil {
		return nil, err
	}
	var budget *attributionRowBudget
	if limits.MaxRows > 0 {
		budget = &attributionRowBudget{max: limits.MaxRows}
	}
	stratCond, args := attributionStorageCondition(storageIDs)
	where := attributionWhere(stratCond)
	tx, err := sdb.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin attribution read: %w", err)
	}
	defer tx.Rollback()

	projection, err := tradeAttributionProjection(tx)
	if err != nil {
		return nil, err
	}
	hasDiag, err := sdb.tableExistsTx(tx, "trade_diagnostics")
	if err != nil {
		return nil, err
	}
	out.DiagnosticsTable = hasDiag
	var queries attributionReadQueries
	if limits.Edge && !since.IsZero() {
		queries = edgeSinceQueries(projection, stratCond, args, hasDiag, since)
	} else {
		queries = attributionQueries(projection, stratCond, args, hasDiag, since)
	}
	trades, err := sdb.queryAttributionTrades(ctx, tx, budget, queries.trades, queries.tradeArgs, nil)
	if err != nil {
		return nil, err
	}
	if hasDiag {
		limit, limitArgs := budget.limitClause()
		diagRows, err := tx.QueryContext(ctx, queries.diags+limit, append(append([]interface{}(nil), queries.diagArgs...), limitArgs...)...)
		if err != nil {
			return nil, fmt.Errorf("query attribution diagnostics: %w", err)
		}
		diags, err := sdb.scanTradeDiagnosticsRows(diagRows)
		diagRows.Close()
		if err != nil {
			return nil, err
		}
		for range diags {
			if err := budget.take(); err != nil {
				return nil, err
			}
		}
		out.Diagnostics = diags
	}

	if limits.Edge && !since.IsZero() {
		seen := make(map[int64]bool, len(trades))
		for _, t := range trades {
			seen[t.sourceRowID] = true
		}
		lower, bounded := edgeSupplementLowerBound(trades, out.Diagnostics)
		conds := []string{stratCond, "(trade_type IN ('" + TradeTypeFunding + "', '" + quoteFeeAdjustmentType + "') OR position_id IS NULL OR position_id = '')"}
		supArgs := append([]interface{}(nil), args...)
		if bounded {
			if lower.IsZero() {
				lower = since
			}
			conds = append(conds, attributionTimeAtOrAfter("timestamp"))
			supArgs = append(supArgs, attributionSinceBound(lower))
		}
		sup, err := sdb.queryAttributionTrades(ctx, tx, budget, "SELECT "+tradeAttributionLedgerColumns+", "+projection+" FROM trades"+attributionWhere(conds...)+" ORDER BY rowid ASC", supArgs, nil)
		if err != nil {
			return nil, err
		}
		for _, t := range sup {
			if !seen[t.sourceRowID] {
				seen[t.sourceRowID] = true
				trades = append(trades, t)
			}
		}
		sortAttributionTrades(trades)
	}
	out.Trades = trades

	limit, limitArgs := budget.limitClause()
	bookRows, err := tx.QueryContext(ctx, "SELECT strategy_id, COALESCE(position_id, ''), symbol, quantity, side FROM positions"+where+" ORDER BY strategy_id, symbol"+limit, append(append([]interface{}(nil), args...), limitArgs...)...)
	if err != nil {
		return nil, fmt.Errorf("query attribution book rows: %w", err)
	}
	for bookRows.Next() {
		if err := budget.take(); err != nil {
			bookRows.Close()
			return nil, err
		}
		var b attributionBookRow
		if err := bookRows.Scan(&b.StrategyID, &b.PositionID, &b.Symbol, &b.Quantity, &b.Side); err != nil {
			bookRows.Close()
			return nil, fmt.Errorf("scan attribution book row: %w", err)
		}
		b.StrategyID = sdb.fromStorageID(b.StrategyID)
		out.Book = append(out.Book, b)
	}
	if err := bookRows.Err(); err != nil {
		bookRows.Close()
		return nil, fmt.Errorf("iterate attribution book rows: %w", err)
	}
	bookRows.Close()
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("finish attribution read: %w", err)
	}
	return out, nil
}

func sortAttributionTrades(trades []Trade) {
	sort.SliceStable(trades, func(i, j int) bool {
		a, b := trades[i], trades[j]
		if a.StrategyID != b.StrategyID {
			return a.StrategyID < b.StrategyID
		}
		if a.PositionID != b.PositionID {
			return a.PositionID < b.PositionID
		}
		if !a.Timestamp.Equal(b.Timestamp) {
			return a.Timestamp.Before(b.Timestamp)
		}
		return a.sourceRowID < b.sourceRowID
	})
}

type diagnosticsLedgerPage struct {
	Rows   []TradeDiagnosticsRow
	Total  int
	Ledger map[attributionKey]attributionLedgerNet
}

func (sdb *StateDB) diagnosticsPageWithLedger(ids []string, limit, offset int) (*diagnosticsLedgerPage, error) {
	if sdb == nil || sdb.db == nil {
		return nil, fmt.Errorf("state db unavailable")
	}
	page := &diagnosticsLedgerPage{Rows: []TradeDiagnosticsRow{}, Ledger: map[attributionKey]attributionLedgerNet{}}
	if ids != nil && len(ids) == 0 {
		return page, nil
	}
	storageIDs, err := sdb.attributionStorageIDs(ids)
	if err != nil {
		return nil, err
	}
	where, args := attributionStorageFilter(storageIDs)
	tx, err := sdb.db.Begin()
	if err != nil {
		return nil, fmt.Errorf("begin diagnostics read: %w", err)
	}
	defer tx.Rollback()
	if err := tx.QueryRow("SELECT COUNT(*) FROM trade_diagnostics"+where, args...).Scan(&page.Total); err != nil {
		return nil, fmt.Errorf("count trade diagnostics: %w", err)
	}
	pageArgs := append(append([]interface{}(nil), args...), limit, offset)
	diagRows, err := tx.Query("SELECT "+attributionDiagnosticsColumns+" FROM trade_diagnostics"+where+" ORDER BY closed_at DESC, rowid DESC LIMIT ? OFFSET ?", pageArgs...)
	if err != nil {
		return nil, fmt.Errorf("query trade diagnostics page: %w", err)
	}
	diags, err := sdb.scanTradeDiagnosticsRows(diagRows)
	diagRows.Close()
	if err != nil {
		return nil, err
	}
	if diags != nil {
		page.Rows = diags
	}
	type storedKey struct{ sid, pid string }
	wanted := make(map[storedKey]bool)
	var keyArgs []interface{}
	var keyClauses []string
	for _, d := range page.Rows {
		if d.PositionID == "" {
			continue
		}
		sid, err := sdb.toStorageID(d.StrategyID)
		if err != nil {
			return nil, err
		}
		k := storedKey{sid, d.PositionID}
		if wanted[k] {
			continue
		}
		wanted[k] = true
		keyClauses = append(keyClauses, "(strategy_id = ? AND position_id = ?)")
		keyArgs = append(keyArgs, sid, d.PositionID)
	}
	if len(keyClauses) > 0 {
		projection, err := tradeAttributionProjection(tx)
		if err != nil {
			return nil, err
		}
		rows, err := tx.Query("SELECT "+tradeAttributionLedgerColumns+", "+projection+" FROM trades WHERE "+strings.Join(keyClauses, " OR ")+" ORDER BY strategy_id ASC, position_id ASC, timestamp ASC, rowid ASC", keyArgs...)
		if err != nil {
			return nil, fmt.Errorf("query diagnostics ledger: %w", err)
		}
		var trades []Trade
		for rows.Next() {
			t, err := sdb.scanAttributionTrade(rows)
			if err != nil {
				rows.Close()
				return nil, err
			}
			trades = append(trades, t)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, fmt.Errorf("iterate diagnostics ledger: %w", err)
		}
		rows.Close()
		page.Ledger = attributionLedgerNets(sdb.storageRoleOf(), trades)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("finish diagnostics read: %w", err)
	}
	return page, nil
}
