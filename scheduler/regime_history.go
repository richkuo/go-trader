package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

const (
	regimeBasisUnverified = "unverified"
	regimeBasisWorker     = "worker_bar"
	regimeBasisClosed     = "closed_bar"

	regimeAlertStatusPending    = "pending"
	regimeAlertStatusSent       = "sent"
	regimeAlertStatusAbsorbed   = "absorbed"
	regimeAlertStatusSuppressed = "suppressed"
	regimeAlertStatusExpired    = "expired"
	regimeAlertStatusBaseline   = "baseline"
	regimeAlertStatusUnknown    = "unknown"

	regimeHistoryDefaultRetentionDays = 30
	regimeHistoryMaxRetentionDays     = 100000
	regimeHistoryWireVersion          = 1
	regimeHistoryClockSkewMs          = int64(60_000)
	regimeHistoryReadTimeout          = 5 * time.Second
	regimeHistoryLegacyScanBudget     = 200000
	regimeHistoryRoute                = "/api/regime/history"

	regimeClosureRuleHyperliquid = "hyperliquid_native_close"
	regimeClosureRuleOpeningTime = "opening_time_fixed_duration"
)

func (rc *RegimeConfig) historyRetentionDays() int {
	if rc != nil && rc.HistoryRetention != nil {
		if *rc.HistoryRetention > 0 {
			return *rc.HistoryRetention
		}
		return regimeHistoryDefaultRetentionDays
	}
	if rc != nil && rc.Transitions != nil && rc.Transitions.RetentionDays > 0 {
		return rc.Transitions.RetentionDays
	}
	return regimeHistoryDefaultRetentionDays
}

func regimeHistoryRetentionRaw(rc *RegimeConfig) string {
	if rc == nil || rc.HistoryRetention == nil {
		return "absent"
	}
	return fmt.Sprintf("%d", *rc.HistoryRetention)
}

func validateRegimeHistoryConfig(cfg *Config) []string {
	if cfg == nil || cfg.Regime == nil || cfg.Regime.HistoryRetention == nil {
		return nil
	}
	if v := *cfg.Regime.HistoryRetention; v < 0 {
		return []string{fmt.Sprintf("regime.history_retention_days must be >= 0 (0 selects %d days), got %d", regimeHistoryDefaultRetentionDays, v)}
	}
	return nil
}

func regimeHistoryPruneCutoff(rc *RegimeConfig, now time.Time) string {
	days := rc.historyRetentionDays()
	if days > regimeHistoryMaxRetentionDays {
		days = regimeHistoryMaxRetentionDays
	}
	return now.UTC().AddDate(0, 0, -days).Format(time.RFC3339)
}

func parseRegimeBarTimeMs(platform, raw string) (int64, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, false
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UnixMilli(), true
	}
	if platform == "binanceus" {
		for _, layout := range []string{"2006-01-02T15:04:05.999999999", "2006-01-02 15:04:05.999999999"} {
			if t, err := time.ParseInLocation(layout, s, time.UTC); err == nil {
				return t.UnixMilli(), true
			}
		}
	}
	return 0, false
}

func regimeInstantText(ms int64) string {
	return time.UnixMilli(ms).UTC().Format(time.RFC3339Nano)
}

type regimeClosedWindow struct {
	Label       string
	Score       *float64
	MetricsJSON string
}

type regimeClosedBar struct {
	Source     string
	Rule       string
	IntervalMs int64
	CutoffMs   int64
	BarOpenMs  int64
	BoundaryMs int64
	Windows    map[string]regimeClosedWindow
}

type regimeBundleHistory struct {
	Source     string
	CutoffMs   int64
	LastOpenMs int64
	Closed     *regimeClosedBar
	Gap        string
}

type regimeHistoryWire struct {
	Version    int    `json:"version"`
	Source     string `json:"source"`
	CutoffMs   int64  `json:"cutoff_ms"`
	LastOpenMs int64  `json:"last_open_ms"`
	LastBarMs  int64  `json:"last_bar_ms"`
	Closed     *struct {
		Rule       string                     `json:"rule"`
		IntervalMs int64                      `json:"interval_ms"`
		CutoffMs   int64                      `json:"cutoff_ms"`
		BarOpenMs  int64                      `json:"bar_open_ms"`
		BoundaryMs int64                      `json:"boundary_ms"`
		Windows    map[string]json.RawMessage `json:"windows"`
	} `json:"closed"`
	Gap string `json:"gap"`
}

func regimeHistoryAllowedSource(req regimeBundleRequest, source string) bool {
	if source == "" {
		return false
	}
	if source == req.Key.Platform {
		return true
	}
	return req.AllowSpotFallback && source == "binanceus"
}

func regimeHistoryRuleForSource(source, assetClass string) string {
	switch source {
	case "hyperliquid":
		return regimeClosureRuleHyperliquid
	case "binanceus", "okx":
		return regimeClosureRuleOpeningTime
	case "robinhood":
		if assetClass == robinhoodAssetClassCrypto {
			return regimeClosureRuleOpeningTime
		}
	}
	return ""
}

func parseRegimeBundleHistory(req regimeBundleRequest, stdout []byte, barTime string, now time.Time) *regimeBundleHistory {
	var outer struct {
		History json.RawMessage `json:"closed_history"`
	}
	if err := json.Unmarshal(stdout, &outer); err != nil || len(outer.History) == 0 || string(outer.History) == "null" {
		return &regimeBundleHistory{Gap: "the regime worker returned no closed-bar history block"}
	}
	var w regimeHistoryWire
	if err := json.Unmarshal(outer.History, &w); err != nil {
		return &regimeBundleHistory{Gap: fmt.Sprintf("the closed-bar history block is unreadable: %v", err)}
	}
	if w.Version != regimeHistoryWireVersion {
		return &regimeBundleHistory{Gap: fmt.Sprintf("closed-bar history version %d is not %d", w.Version, regimeHistoryWireVersion)}
	}
	if !regimeHistoryAllowedSource(req, w.Source) {
		return &regimeBundleHistory{Gap: fmt.Sprintf("closed-bar history source %q does not supply bundle %s", w.Source, req.Key)}
	}
	h := &regimeBundleHistory{Source: w.Source}
	nowMs := now.UnixMilli()
	if w.CutoffMs > 0 && w.CutoffMs <= nowMs+regimeHistoryClockSkewMs {
		h.CutoffMs = w.CutoffMs
	}
	if barMs, ok := parseRegimeBarTimeMs(req.Key.Platform, barTime); ok && h.CutoffMs > 0 &&
		w.LastOpenMs > 0 && w.LastBarMs == barMs && w.LastOpenMs <= w.LastBarMs {
		h.LastOpenMs = w.LastOpenMs
	}
	if w.Closed == nil {
		h.Gap = strings.TrimSpace(w.Gap)
		if h.Gap == "" {
			h.Gap = "the worker proved no closed bar"
		}
		return h
	}
	closed, gap := validateRegimeClosedBar(req, w, h.CutoffMs, nowMs)
	if gap != "" {
		h.Gap = gap
		return h
	}
	h.Closed = closed
	return h
}

func validateRegimeClosedBar(req regimeBundleRequest, w regimeHistoryWire, cutoffMs, nowMs int64) (*regimeClosedBar, string) {
	c := w.Closed
	rule := regimeHistoryRuleForSource(w.Source, req.Key.AssetClass)
	if rule == "" {
		return nil, fmt.Sprintf("source %q has no supported closed-bar rule for %s", w.Source, req.Key)
	}
	if c.Rule != rule {
		return nil, fmt.Sprintf("closure rule %q is not %q for source %q", c.Rule, rule, w.Source)
	}
	interval, ok := closedBarDecisionIntervalsMs[req.Key.Timeframe]
	if !ok {
		return nil, fmt.Sprintf("timeframe %q has no fixed-duration closure rule", req.Key.Timeframe)
	}
	if c.IntervalMs != interval {
		return nil, fmt.Sprintf("closure interval %d ms does not match %s (%d ms)", c.IntervalMs, req.Key.Timeframe, interval)
	}
	if cutoffMs <= 0 || c.CutoffMs != cutoffMs {
		return nil, "the closed bar carries no usable input cutoff"
	}
	if c.BarOpenMs <= 0 || c.BoundaryMs != c.BarOpenMs+interval {
		return nil, fmt.Sprintf("bar opening %d and close boundary %d contradict the %d ms interval", c.BarOpenMs, c.BoundaryMs, interval)
	}
	if c.BoundaryMs > c.CutoffMs {
		return nil, fmt.Sprintf("bar closing at %d had not closed at the cutoff %d", c.BoundaryMs, c.CutoffMs)
	}
	if c.CutoffMs-c.BoundaryMs >= interval {
		return nil, fmt.Sprintf("the newest closed bar ends %d ms before the cutoff; the input is stale", c.CutoffMs-c.BoundaryMs)
	}
	if nowMs-c.CutoffMs > 2*interval {
		return nil, fmt.Sprintf("the input cutoff is %d ms old, more than two %s bars; the input is stale", nowMs-c.CutoffMs, req.Key.Timeframe)
	}
	var specs RegimeWindowsMap
	if err := json.Unmarshal([]byte(req.Key.SpecJSON), &specs); err != nil {
		return nil, fmt.Sprintf("the bundle spec is unreadable: %v", err)
	}
	out := &regimeClosedBar{
		Source: w.Source, Rule: c.Rule, IntervalMs: interval, CutoffMs: c.CutoffMs,
		BarOpenMs: c.BarOpenMs, BoundaryMs: c.BoundaryMs, Windows: map[string]regimeClosedWindow{},
	}
	for _, name := range sortedStringKeys(specs) {
		raw, ok := c.Windows[name]
		if !ok {
			continue
		}
		var snap RegimeSnapshot
		if err := json.Unmarshal(raw, &snap); err != nil {
			continue
		}
		snap = snap.validated(specs[name])
		if !snap.Available || !snap.Ready {
			continue
		}
		var extra struct {
			Score   *float64           `json:"score"`
			Metrics map[string]float64 `json:"metrics"`
		}
		if err := json.Unmarshal(raw, &extra); err != nil {
			return nil, fmt.Sprintf("window %s score or metrics are unreadable: %v", name, err)
		}
		if extra.Score != nil && (math.IsNaN(*extra.Score) || math.IsInf(*extra.Score, 0)) {
			return nil, fmt.Sprintf("window %s carries a non-finite score", name)
		}
		if extra.Metrics == nil {
			extra.Metrics = map[string]float64{}
		}
		for k, v := range extra.Metrics {
			if math.IsNaN(v) || math.IsInf(v, 0) {
				return nil, fmt.Sprintf("window %s metric %s is not finite", name, k)
			}
		}
		metrics, err := json.Marshal(extra.Metrics)
		if err != nil {
			return nil, fmt.Sprintf("window %s metrics: %v", name, err)
		}
		out.Windows[name] = regimeClosedWindow{Label: snap.Regime, Score: extra.Score, MetricsJSON: string(metrics)}
	}
	if len(out.Windows) == 0 {
		return nil, "no configured window was ready on the closed bar"
	}
	return out, ""
}

var regimeHistoryColumns = []struct{ table, column, ddl string }{
	{"regime_window_history", "observation_basis", "ALTER TABLE regime_window_history ADD COLUMN observation_basis TEXT NOT NULL DEFAULT '" + regimeBasisUnverified + "'"},
	{"regime_window_history", "bar_ms", "ALTER TABLE regime_window_history ADD COLUMN bar_ms INTEGER"},
	{"regime_window_history", "score", "ALTER TABLE regime_window_history ADD COLUMN score REAL"},
	{"regime_window_history", "metrics_json", "ALTER TABLE regime_window_history ADD COLUMN metrics_json TEXT NOT NULL DEFAULT '{}'"},
	{"regime_window_history", "data_source", "ALTER TABLE regime_window_history ADD COLUMN data_source TEXT NOT NULL DEFAULT ''"},
	{"regime_window_history", "period_id", "ALTER TABLE regime_window_history ADD COLUMN period_id TEXT NOT NULL DEFAULT ''"},
	{"regime_window_transitions", "alert_status", "ALTER TABLE regime_window_transitions ADD COLUMN alert_status TEXT NOT NULL DEFAULT ''"},
	{"regime_window_transitions", "alert_period", "ALTER TABLE regime_window_transitions ADD COLUMN alert_period TEXT NOT NULL DEFAULT ''"},
	{"regime_window_transitions", "decided_at", "ALTER TABLE regime_window_transitions ADD COLUMN decided_at TEXT NOT NULL DEFAULT ''"},
	{"regime_window_transitions", "bar_ms", "ALTER TABLE regime_window_transitions ADD COLUMN bar_ms INTEGER"},
}

var regimeHistorySchemaDDL = []string{
	`CREATE TABLE IF NOT EXISTS regime_history_cursors (
    platform TEXT NOT NULL,
    asset_class TEXT NOT NULL,
    symbol TEXT NOT NULL,
    timeframe TEXT NOT NULL,
    spec_json TEXT NOT NULL,
    window TEXT NOT NULL,
    observation_basis TEXT NOT NULL,
    last_bar_ms INTEGER NOT NULL,
    last_label TEXT NOT NULL,
    period_id TEXT NOT NULL DEFAULT '',
    updated_at TEXT NOT NULL,
    PRIMARY KEY (platform, asset_class, symbol, timeframe, spec_json, window, observation_basis)
)`,
	`CREATE TABLE IF NOT EXISTS regime_alert_period (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    enabled INTEGER NOT NULL,
    period_id TEXT NOT NULL,
    enabled_at_ms INTEGER NOT NULL,
    updated_at TEXT NOT NULL
)`,
	"CREATE UNIQUE INDEX IF NOT EXISTS idx_regime_hist_stream_bar ON regime_window_history(platform, asset_class, symbol, timeframe, spec_json, window, observation_basis, bar_ms) WHERE bar_ms IS NOT NULL",
	"CREATE INDEX IF NOT EXISTS idx_regime_hist_symbol_bar ON regime_window_history(symbol, bar_ms)",
	"CREATE UNIQUE INDEX IF NOT EXISTS idx_regime_trans_stream_bar ON regime_window_transitions(platform, asset_class, symbol, timeframe, spec_json, window, bar_ms) WHERE bar_ms IS NOT NULL",
	"CREATE INDEX IF NOT EXISTS idx_regime_trans_status ON regime_window_transitions(alert_status, alert_period)",
}

func (sdb *StateDB) migrateRegimeHistorySchema() error {
	tx, err := sdb.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, col := range regimeHistoryColumns {
		has, err := txTableHasColumn(tx, col.table, col.column)
		if err != nil {
			return fmt.Errorf("introspect %s columns: %w", col.table, err)
		}
		if has {
			continue
		}
		if _, err := tx.Exec(col.ddl); err != nil {
			return fmt.Errorf("add %s.%s: %w", col.table, col.column, err)
		}
	}
	for _, stmt := range regimeHistorySchemaDDL {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("migrate the regime history schema: %w", err)
		}
	}
	return tx.Commit()
}

type regimeHistoryCursor struct {
	LastBarMs int64
	LastLabel string
	PeriodID  string
}

func regimeStreamArgs(key regimeBundleKey, window string) []any {
	return []any{key.Platform, key.AssetClass, key.Symbol, key.Timeframe, key.SpecJSON, window}
}

const regimeStreamWhere = "platform = ? AND asset_class = ? AND symbol = ? AND timeframe = ? AND spec_json = ? AND window = ?"

func readRegimeHistoryCursor(tx *sql.Tx, key regimeBundleKey, window, basis string) (regimeHistoryCursor, bool, error) {
	var c regimeHistoryCursor
	args := append(regimeStreamArgs(key, window), basis)
	err := tx.QueryRow(`SELECT last_bar_ms, last_label, period_id FROM regime_history_cursors
		WHERE `+regimeStreamWhere+` AND observation_basis = ?`, args...).Scan(&c.LastBarMs, &c.LastLabel, &c.PeriodID)
	if errors.Is(err, sql.ErrNoRows) {
		return c, false, nil
	}
	if err != nil {
		return c, false, err
	}
	return c, true, nil
}

func seedRegimeCursorFromLegacy(tx *sql.Tx, key regimeBundleKey, window string) (regimeHistoryCursor, bool, error) {
	var label, barTime string
	args := append(regimeStreamArgs(key, window), regimeBasisUnverified)
	err := tx.QueryRow(`SELECT label, bar_time FROM regime_window_history
		WHERE `+regimeStreamWhere+` AND observation_basis = ? ORDER BY id DESC LIMIT 1`, args...).Scan(&label, &barTime)
	if errors.Is(err, sql.ErrNoRows) {
		return regimeHistoryCursor{}, false, nil
	}
	if err != nil {
		return regimeHistoryCursor{}, false, err
	}
	ms, ok := parseRegimeBarTimeMs(key.Platform, barTime)
	if !ok || strings.TrimSpace(label) == "" {
		return regimeHistoryCursor{}, false, nil
	}
	return regimeHistoryCursor{LastBarMs: ms, LastLabel: strings.TrimSpace(label)}, true, nil
}

func writeRegimeHistoryCursor(tx *sql.Tx, key regimeBundleKey, window, basis string, c regimeHistoryCursor, ts string) error {
	args := append(regimeStreamArgs(key, window), basis, c.LastBarMs, c.LastLabel, c.PeriodID, ts)
	_, err := tx.Exec(`INSERT INTO regime_history_cursors
		(platform, asset_class, symbol, timeframe, spec_json, window, observation_basis, last_bar_ms, last_label, period_id, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(platform, asset_class, symbol, timeframe, spec_json, window, observation_basis)
		DO UPDATE SET last_bar_ms = excluded.last_bar_ms, last_label = excluded.last_label,
			period_id = excluded.period_id, updated_at = excluded.updated_at`, args...)
	return err
}

type regimeObservationBatch struct {
	Key               regimeBundleKey
	BarTime           string
	BarMs             int64
	BarUsable         bool
	Labels            map[string]string
	Source            string
	AlertsOn          bool
	PeriodID          string
	InPeriod          bool
	BarProvedInPeriod bool
	Closed            *regimeClosedBar
	TS                string
}

type regimeCommittedObservation struct {
	Window   string
	Label    string
	BarMs    int64
	InPeriod bool
}

type regimeObservationCommit struct {
	Worker     []regimeCommittedObservation
	ClosedRows int
}

func regimeTransitionStatus(b regimeObservationBatch, prior regimeHistoryCursor) string {
	if !b.AlertsOn {
		return regimeAlertStatusSuppressed
	}
	if b.InPeriod && (prior.PeriodID == b.PeriodID || b.BarProvedInPeriod) {
		return regimeAlertStatusPending
	}
	return regimeAlertStatusBaseline
}

func (sdb *StateDB) CommitRegimeObservations(b regimeObservationBatch) (regimeObservationCommit, error) {
	var out regimeObservationCommit
	if sdb == nil || sdb.readOnly {
		return out, fmt.Errorf("regime history needs the writable primary state file")
	}
	tx, err := sdb.db.Begin()
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	if b.BarUsable {
		for _, window := range sortedStringKeys(b.Labels) {
			label := strings.TrimSpace(b.Labels[window])
			if label == "" {
				continue
			}
			prior, ok, err := readRegimeHistoryCursor(tx, b.Key, window, regimeBasisWorker)
			if err != nil {
				return regimeObservationCommit{}, fmt.Errorf("read the %s cursor: %w", window, err)
			}
			if !ok {
				if prior, ok, err = seedRegimeCursorFromLegacy(tx, b.Key, window); err != nil {
					return regimeObservationCommit{}, fmt.Errorf("read the %s legacy history: %w", window, err)
				}
			}
			if ok && b.BarMs <= prior.LastBarMs {
				continue
			}
			periodID := ""
			if b.InPeriod {
				periodID = b.PeriodID
			}
			args := append(regimeStreamArgs(b.Key, window), label, b.BarTime, b.TS, regimeBasisWorker, b.BarMs, b.Source, periodID)
			if _, err := tx.Exec(`INSERT INTO regime_window_history
				(platform, asset_class, symbol, timeframe, spec_json, window, label, bar_time, ts, observation_basis, bar_ms, score, metrics_json, data_source, period_id)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, '{}', ?, ?)`, args...); err != nil {
				return regimeObservationCommit{}, fmt.Errorf("record the %s observation: %w", window, err)
			}
			if ok && prior.LastLabel != "" && prior.LastLabel != label {
				status := regimeTransitionStatus(b, prior)
				alertPeriod, alertedAt, decidedAt := "", b.TS, b.TS
				if status == regimeAlertStatusPending {
					alertPeriod, alertedAt, decidedAt = b.PeriodID, "", ""
				}
				targs := append(regimeStreamArgs(b.Key, window), prior.LastLabel, label, b.BarTime, b.TS, alertedAt, status, alertPeriod, decidedAt, b.BarMs)
				if _, err := tx.Exec(`INSERT INTO regime_window_transitions
					(platform, asset_class, symbol, timeframe, spec_json, window, old_label, new_label, bar_time, ts, alerted_at, alert_status, alert_period, decided_at, bar_ms)
					VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, targs...); err != nil {
					return regimeObservationCommit{}, fmt.Errorf("record the %s transition: %w", window, err)
				}
			}
			if err := writeRegimeHistoryCursor(tx, b.Key, window, regimeBasisWorker, regimeHistoryCursor{LastBarMs: b.BarMs, LastLabel: label, PeriodID: periodID}, b.TS); err != nil {
				return regimeObservationCommit{}, fmt.Errorf("advance the %s cursor: %w", window, err)
			}
			out.Worker = append(out.Worker, regimeCommittedObservation{Window: window, Label: label, BarMs: b.BarMs, InPeriod: b.InPeriod})
		}
	}
	if b.Closed != nil {
		openText := regimeInstantText(b.Closed.BarOpenMs)
		for _, window := range sortedStringKeys(b.Closed.Windows) {
			cw := b.Closed.Windows[window]
			prior, ok, err := readRegimeHistoryCursor(tx, b.Key, window, regimeBasisClosed)
			if err != nil {
				return regimeObservationCommit{}, fmt.Errorf("read the %s closed-bar cursor: %w", window, err)
			}
			if ok && b.Closed.BarOpenMs <= prior.LastBarMs {
				continue
			}
			var score any
			if cw.Score != nil {
				score = *cw.Score
			}
			args := append(regimeStreamArgs(b.Key, window), cw.Label, openText, b.TS, regimeBasisClosed, b.Closed.BarOpenMs, score, cw.MetricsJSON, b.Closed.Source)
			if _, err := tx.Exec(`INSERT INTO regime_window_history
				(platform, asset_class, symbol, timeframe, spec_json, window, label, bar_time, ts, observation_basis, bar_ms, score, metrics_json, data_source, period_id)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '')`, args...); err != nil {
				return regimeObservationCommit{}, fmt.Errorf("record the %s closed bar: %w", window, err)
			}
			if err := writeRegimeHistoryCursor(tx, b.Key, window, regimeBasisClosed, regimeHistoryCursor{LastBarMs: b.Closed.BarOpenMs, LastLabel: cw.Label}, b.TS); err != nil {
				return regimeObservationCommit{}, fmt.Errorf("advance the %s closed-bar cursor: %w", window, err)
			}
			out.ClosedRows++
		}
	}
	if err := tx.Commit(); err != nil {
		return regimeObservationCommit{}, err
	}
	return out, nil
}

func (sdb *StateDB) RegimeWorkerTrailingInPeriod(key regimeBundleKey, window, periodID string, beforeBarMs int64, limit int) ([]string, error) {
	args := append(regimeStreamArgs(key, window), regimeBasisWorker, periodID, beforeBarMs, limit)
	rows, err := sdb.db.Query(`SELECT label FROM regime_window_history
		WHERE `+regimeStreamWhere+` AND observation_basis = ? AND period_id = ? AND bar_ms < ?
		ORDER BY bar_ms DESC LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var label string
		if err := rows.Scan(&label); err != nil {
			return nil, err
		}
		out = append(out, label)
	}
	return out, rows.Err()
}

func (sdb *StateDB) PendingRegimeWindowTransitions(key regimeBundleKey, window, periodID string) ([]RegimeWindowTransitionRow, error) {
	args := append(regimeStreamArgs(key, window), regimeAlertStatusPending, periodID)
	rows, err := sdb.db.Query(`SELECT id, old_label, new_label, bar_time, ts FROM regime_window_transitions
		WHERE `+regimeStreamWhere+` AND alert_status = ? AND alert_period = ?
		ORDER BY id ASC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RegimeWindowTransitionRow
	for rows.Next() {
		r := RegimeWindowTransitionRow{
			Platform: key.Platform, AssetClass: key.AssetClass, Symbol: key.Symbol, Timeframe: key.Timeframe,
			SpecJSON: key.SpecJSON, Window: window, AlertStatus: regimeAlertStatusPending,
		}
		if err := rows.Scan(&r.ID, &r.OldLabel, &r.NewLabel, &r.BarTime, &r.TS); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (sdb *StateDB) DecideRegimeWindowTransitions(ids []int64, status, ts string) error {
	tx, err := sdb.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, id := range ids {
		res, err := tx.Exec(`UPDATE regime_window_transitions SET alert_status = ?, decided_at = ?, alerted_at = ?
			WHERE id = ? AND alert_status = ?`, status, ts, ts, id, regimeAlertStatusPending)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return fmt.Errorf("transition %d is no longer pending", id)
		}
	}
	return tx.Commit()
}

func (sdb *StateDB) ApplyRegimeAlertBoundary(enabled bool, periodID string, enabledAtMs int64, ts string) error {
	tx, err := sdb.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE regime_window_transitions
		SET alert_status = ?, decided_at = ?, alerted_at = CASE WHEN alerted_at = '' THEN ? ELSE alerted_at END
		WHERE alert_status = ? OR (alert_status = '' AND alerted_at = '')`,
		regimeAlertStatusExpired, ts, ts, regimeAlertStatusPending); err != nil {
		return fmt.Errorf("expire pending transitions: %w", err)
	}
	flag := 0
	if enabled {
		flag = 1
	}
	if _, err := tx.Exec(`INSERT INTO regime_alert_period (id, enabled, period_id, enabled_at_ms, updated_at)
		VALUES (1, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET enabled = excluded.enabled, period_id = excluded.period_id,
			enabled_at_ms = excluded.enabled_at_ms, updated_at = excluded.updated_at`,
		flag, periodID, enabledAtMs, ts); err != nil {
		return fmt.Errorf("record the alert period: %w", err)
	}
	return tx.Commit()
}

func (sdb *StateDB) PruneRegimeHistory(cutoffTS string) error {
	tx, err := sdb.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM regime_window_history WHERE ts < ?`, cutoffTS); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM regime_window_transitions WHERE ts < ?`, cutoffTS); err != nil {
		return err
	}
	return tx.Commit()
}

func (st *StateStore) regimeOwnerFile() (*StateDB, error) {
	if st == nil {
		return nil, fmt.Errorf("state store unavailable")
	}
	db := st.primary()
	if db == nil {
		return nil, fmt.Errorf("primary state file unavailable")
	}
	if db.readOnly {
		return nil, fmt.Errorf("the primary state file is open read-only")
	}
	return db, nil
}

type regimeHistoryQuery struct {
	Symbol    string
	Timeframe string
	Window    string
	FromMs    int64
	ToMs      int64
	Limit     int
}

type RegimeHistoryRow struct {
	Source           string          `json:"source"`
	ID               int64           `json:"id"`
	Platform         string          `json:"platform"`
	AssetClass       string          `json:"asset_class"`
	Symbol           string          `json:"symbol"`
	Timeframe        string          `json:"timeframe"`
	SpecJSON         string          `json:"spec_json"`
	Window           string          `json:"window"`
	ObservationBasis string          `json:"observation_basis"`
	Label            string          `json:"label"`
	BarTime          string          `json:"bar_time"`
	BarInstant       string          `json:"bar_instant"`
	BarOpenTime      string          `json:"bar_open_time,omitempty"`
	Score            *float64        `json:"score"`
	Metrics          json.RawMessage `json:"metrics"`
	DataSource       string          `json:"data_source"`
	RecordedAt       string          `json:"recorded_at"`

	barMs     int64
	roleOrder int
}

func regimeHistoryRowLess(a, b RegimeHistoryRow) bool {
	if a.barMs != b.barMs {
		return a.barMs < b.barMs
	}
	if a.roleOrder != b.roleOrder {
		return a.roleOrder < b.roleOrder
	}
	return a.ID < b.ID
}

func txTableColumns(ctx context.Context, tx *sql.Tx, table string) (map[string]bool, error) {
	rows, err := tx.QueryContext(ctx, fmt.Sprintf("PRAGMA table_info(%s)", table))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt any
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return nil, err
		}
		out[name] = true
	}
	return out, rows.Err()
}

func (sdb *StateDB) readRegimeHistory(ctx context.Context, q regimeHistoryQuery, role storageRole, roleOrder int) ([]RegimeHistoryRow, error) {
	ctx, cancel := context.WithTimeout(ctx, regimeHistoryReadTimeout)
	defer cancel()
	tx, err := sdb.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	cols, err := txTableColumns(ctx, tx, "regime_window_history")
	if err != nil {
		return nil, err
	}
	if !cols["label"] {
		return nil, nil
	}
	classCol := "''"
	if cols["asset_class"] {
		classCol = "asset_class"
	}
	hasNew := cols["observation_basis"] && cols["bar_ms"] && cols["score"] && cols["metrics_json"] && cols["data_source"]
	filter := " AND symbol = ?"
	fargs := []any{q.Symbol}
	if q.Timeframe != "" {
		filter += " AND timeframe = ?"
		fargs = append(fargs, q.Timeframe)
	}
	if q.Window != "" {
		filter += " AND window = ?"
		fargs = append(fargs, q.Window)
	}
	var out []RegimeHistoryRow
	if hasNew {
		args := append([]any{q.FromMs, q.ToMs}, fargs...)
		args = append(args, q.Limit+1)
		rows, err := tx.QueryContext(ctx, `SELECT id, platform, `+classCol+`, symbol, timeframe, spec_json, window, observation_basis,
			label, bar_time, ts, bar_ms, score, metrics_json, data_source
			FROM regime_window_history WHERE bar_ms IS NOT NULL AND bar_ms >= ? AND bar_ms < ?`+filter+`
			ORDER BY bar_ms ASC, id ASC LIMIT ?`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var r RegimeHistoryRow
			var score sql.NullFloat64
			var metrics string
			if err := rows.Scan(&r.ID, &r.Platform, &r.AssetClass, &r.Symbol, &r.Timeframe, &r.SpecJSON, &r.Window, &r.ObservationBasis,
				&r.Label, &r.BarTime, &r.RecordedAt, &r.barMs, &score, &metrics, &r.DataSource); err != nil {
				rows.Close()
				return nil, err
			}
			if score.Valid {
				v := score.Float64
				r.Score = &v
			}
			if strings.TrimSpace(metrics) == "" {
				metrics = "{}"
			}
			if !json.Valid([]byte(metrics)) {
				rows.Close()
				return nil, fmt.Errorf("regime history row %d carries unreadable metrics", r.ID)
			}
			r.Metrics = json.RawMessage(metrics)
			if r.ObservationBasis == regimeBasisClosed {
				r.BarOpenTime = regimeInstantText(r.barMs)
			}
			out = append(out, r)
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
	}
	legacyWhere := "1 = 1"
	if hasNew {
		legacyWhere = "bar_ms IS NULL"
	}
	rows, err := tx.QueryContext(ctx, `SELECT id, platform, `+classCol+`, symbol, timeframe, spec_json, window, label, bar_time, ts
		FROM regime_window_history WHERE `+legacyWhere+filter+` ORDER BY id ASC`, fargs...)
	if err != nil {
		return nil, err
	}
	scanned := 0
	for rows.Next() {
		scanned++
		if scanned > regimeHistoryLegacyScanBudget {
			rows.Close()
			return nil, fmt.Errorf("the legacy regime history scan passed its %d-row budget; narrow the request with timeframe or window", regimeHistoryLegacyScanBudget)
		}
		var r RegimeHistoryRow
		if err := rows.Scan(&r.ID, &r.Platform, &r.AssetClass, &r.Symbol, &r.Timeframe, &r.SpecJSON, &r.Window, &r.Label, &r.BarTime, &r.RecordedAt); err != nil {
			rows.Close()
			return nil, err
		}
		ms, ok := parseRegimeBarTimeMs(r.Platform, r.BarTime)
		if !ok || ms < q.FromMs || ms >= q.ToMs {
			continue
		}
		r.barMs = ms
		r.ObservationBasis = regimeBasisUnverified
		r.Metrics = json.RawMessage("{}")
		out = append(out, r)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		out[i].Source = string(role)
		out[i].roleOrder = roleOrder
		out[i].BarInstant = regimeInstantText(out[i].barMs)
	}
	sort.SliceStable(out, func(i, j int) bool { return regimeHistoryRowLess(out[i], out[j]) })
	if len(out) > q.Limit+1 {
		out = out[:q.Limit+1]
	}
	return out, nil
}

func (st *StateStore) ReadRegimeHistory(ctx context.Context, q regimeHistoryQuery) ([]RegimeHistoryRow, bool, error) {
	if st == nil {
		return nil, false, fmt.Errorf("state store unavailable")
	}
	var all []RegimeHistoryRow
	for i, role := range st.order {
		db := st.file(role)
		if db == nil {
			return nil, false, fmt.Errorf("regime history (%s): state file unavailable", role)
		}
		rows, err := db.readRegimeHistory(ctx, q, role, i)
		if err != nil {
			return nil, false, fmt.Errorf("regime history (%s): %w", role, err)
		}
		all = append(all, rows...)
	}
	sort.SliceStable(all, func(i, j int) bool { return regimeHistoryRowLess(all[i], all[j]) })
	truncated := len(all) > q.Limit
	if truncated {
		all = all[:q.Limit]
	}
	if all == nil {
		all = []RegimeHistoryRow{}
	}
	return all, truncated, nil
}
