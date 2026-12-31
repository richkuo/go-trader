package main

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	regimeTransitionDefaultDebounceCycles = 2
	regimeTransitionStatusNoteLimit       = 5
	regimeTransitionStatusNoteWindow      = 24 * time.Hour
	regimeTransitionAPIDefaultLimit       = 50
	regimeTransitionAPIMaxLimit           = 500
)

var regimeTransitionPruneInterval = time.Hour

type RegimeTransitionAlertsConfig struct {
	Enabled             bool `json:"enabled"`
	DebounceCycles      int  `json:"debounce_cycles,omitempty"`
	RetentionDays       int  `json:"retention_days,omitempty"`
	ReversalMinOpposing int  `json:"reversal_min_opposing,omitempty"`
}

func (c *RegimeTransitionAlertsConfig) enabled() bool {
	return c != nil && c.Enabled
}

func (c *RegimeTransitionAlertsConfig) debounceCycles() int {
	if c == nil || c.DebounceCycles <= 0 {
		return regimeTransitionDefaultDebounceCycles
	}
	return c.DebounceCycles
}

func (c *RegimeTransitionAlertsConfig) reversalMinOpposing() int {
	if c == nil || c.ReversalMinOpposing < 0 {
		return 0
	}
	return c.ReversalMinOpposing
}

func validateRegimeTransitionsConfig(cfg *Config) []string {
	errs := validateRegimeHistoryConfig(cfg)
	if cfg.Regime == nil || cfg.Regime.Transitions == nil {
		return errs
	}
	t := cfg.Regime.Transitions
	if t.DebounceCycles < 0 {
		errs = append(errs, fmt.Sprintf("regime.transitions.debounce_cycles must be >= 0, got %d", t.DebounceCycles))
	}
	if t.RetentionDays < 0 {
		errs = append(errs, fmt.Sprintf("regime.transitions.retention_days must be >= 0, got %d", t.RetentionDays))
	}
	if t.ReversalMinOpposing < 0 {
		errs = append(errs, fmt.Sprintf("regime.transitions.reversal_min_opposing must be >= 0, got %d", t.ReversalMinOpposing))
	}
	return errs
}

type RegimeWindowTransitionRow struct {
	ID          int64  `json:"id"`
	Platform    string `json:"platform"`
	AssetClass  string `json:"asset_class"`
	Symbol      string `json:"symbol"`
	Timeframe   string `json:"timeframe"`
	SpecJSON    string `json:"-"`
	Window      string `json:"window"`
	OldLabel    string `json:"old_label"`
	NewLabel    string `json:"new_label"`
	BarTime     string `json:"bar_time,omitempty"`
	TS          string `json:"ts"`
	AlertedAt   string `json:"alerted_at,omitempty"`
	AlertStatus string `json:"alert_status"`

	SourceRole storageRole `json:"-"`
}

func regimeTransitionStatusLabel(status string) string {
	switch status {
	case regimeAlertStatusPending:
		return "pending"
	case regimeAlertStatusSent:
		return "alert sent"
	case regimeAlertStatusAbsorbed:
		return "no net change, not sent"
	case regimeAlertStatusSuppressed:
		return "alerts off, not sent"
	case regimeAlertStatusExpired:
		return "expired, not sent"
	case regimeAlertStatusBaseline:
		return "baseline, not sent"
	}
	return "delivery unknown"
}

func (sdb *StateDB) RecentRegimeWindowTransitions(limit int) ([]RegimeWindowTransitionRow, error) {
	hasClass, err := sdb.tableHasColumn("regime_window_transitions", "asset_class")
	if err != nil {
		return nil, err
	}
	hasStatus, err := sdb.tableHasColumn("regime_window_transitions", "alert_status")
	if err != nil {
		return nil, err
	}
	classColumn := "''"
	if hasClass {
		classColumn = "asset_class"
	}
	statusColumn := "''"
	if hasStatus {
		statusColumn = "alert_status"
	}
	rows, err := sdb.db.Query(`SELECT id, platform, `+classColumn+`, symbol, timeframe, spec_json, window, old_label, new_label, bar_time, ts, alerted_at, `+statusColumn+`
		FROM regime_window_transitions ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RegimeWindowTransitionRow
	for rows.Next() {
		var r RegimeWindowTransitionRow
		if err := rows.Scan(&r.ID, &r.Platform, &r.AssetClass, &r.Symbol, &r.Timeframe, &r.SpecJSON, &r.Window,
			&r.OldLabel, &r.NewLabel, &r.BarTime, &r.TS, &r.AlertedAt, &r.AlertStatus); err != nil {
			return nil, err
		}
		if strings.TrimSpace(r.AlertStatus) == "" {
			r.AlertStatus = regimeAlertStatusUnknown
		}
		r.SourceRole = sdb.storageRoleOf()
		out = append(out, r)
	}
	return out, rows.Err()
}

func (sdb *StateDB) RegimeReversalSignature(key regimeBundleKey) (string, error) {
	var sig string
	err := sdb.db.QueryRow(`SELECT signature FROM regime_reversal_alerts
		WHERE platform = ? AND asset_class = ? AND symbol = ? AND timeframe = ? AND spec_json = ?`,
		key.Platform, key.AssetClass, key.Symbol, key.Timeframe, key.SpecJSON).Scan(&sig)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return sig, err
}

func (sdb *StateDB) SetRegimeReversalSignature(key regimeBundleKey, sig, ts string) error {
	_, err := sdb.db.Exec(`INSERT INTO regime_reversal_alerts (platform, asset_class, symbol, timeframe, spec_json, signature, alerted_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(platform, asset_class, symbol, timeframe, spec_json) DO UPDATE SET signature = excluded.signature, alerted_at = excluded.alerted_at`,
		key.Platform, key.AssetClass, key.Symbol, key.Timeframe, key.SpecJSON, sig, ts)
	return err
}

func (sdb *StateDB) ClearRegimeReversalSignature(key regimeBundleKey) error {
	_, err := sdb.db.Exec(`DELETE FROM regime_reversal_alerts
		WHERE platform = ? AND asset_class = ? AND symbol = ? AND timeframe = ? AND spec_json = ?`,
		key.Platform, key.AssetClass, key.Symbol, key.Timeframe, key.SpecJSON)
	return err
}

func regimeTransitionConfirmed(currentLabel string, trailing []string, debounce int) bool {
	if debounce < 1 {
		debounce = 1
	}
	run := 1
	for _, l := range trailing {
		if l != currentLabel {
			break
		}
		run++
	}
	return run >= debounce
}

func netRegimeTransition(pending []RegimeWindowTransitionRow, confirmedLabel string) (oldLabel string, alert bool) {
	if len(pending) == 0 {
		return "", false
	}
	oldLabel = pending[0].OldLabel
	return oldLabel, oldLabel != confirmedLabel
}

type regimeReversalResult struct {
	LongestWindow string
	LongestLabel  string
	Opposing      map[string]string
}

func classifyRegimeReversal(snaps map[string]RegimeSnapshot, periods map[string]int, minOpposing int) (regimeReversalResult, bool) {
	if len(snaps) < 2 || len(periods) < 2 {
		return regimeReversalResult{}, false
	}
	longest := ""
	longestPeriod := 0
	for _, name := range sortedStringKeys(periods) {
		if p := periods[name]; p > longestPeriod {
			longestPeriod = p
			longest = name
		}
	}
	if longest == "" {
		return regimeReversalResult{}, false
	}
	longestSnap := snaps[longest]
	if longestSnap.Regime == "" {
		return regimeReversalResult{}, false
	}
	longestBias := regimeLabelBias(longestSnap.Regime, snapshotReturnEff(longestSnap))
	if longestBias == biasNeutral {
		return regimeReversalResult{}, false
	}
	opposing := make(map[string]string)
	shorter := 0
	for _, name := range sortedStringKeys(periods) {
		if name == longest || periods[name] >= longestPeriod {
			continue
		}
		snap, ok := snaps[name]
		if !ok || strings.TrimSpace(snap.Regime) == "" {
			continue
		}
		shorter++
		if regimeLabelBias(snap.Regime, snapshotReturnEff(snap)) == -longestBias {
			opposing[name] = strings.TrimSpace(snap.Regime)
		}
	}
	if shorter == 0 {
		return regimeReversalResult{}, false
	}
	need := minOpposing
	if need <= 0 {
		need = shorter
	}
	if len(opposing) < need {
		return regimeReversalResult{}, false
	}
	return regimeReversalResult{
		LongestWindow: longest,
		LongestLabel:  strings.TrimSpace(longestSnap.Regime),
		Opposing:      opposing,
	}, true
}

func snapshotReturnEff(s RegimeSnapshot) float64 {
	if s.Metrics == nil {
		return 0
	}
	return s.Metrics["return_eff"]
}

func regimeReversalSignatureString(r regimeReversalResult) string {
	parts := make([]string, 0, len(r.Opposing))
	for _, w := range sortedStringKeys(r.Opposing) {
		parts = append(parts, w+"="+r.Opposing[w])
	}
	return r.LongestWindow + "=" + r.LongestLabel + "|" + strings.Join(parts, ",")
}

func sortedStringKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func formatRegimeTransitionDM(key regimeBundleKey, window, oldLabel, newLabel, barTime string) string {
	msg := fmt.Sprintf("📊 Regime transition — %s window %s: %s → %s", key.String(), window, oldLabel, newLabel)
	if barTime != "" {
		msg += fmt.Sprintf(" (bar %s)", barTime)
	}
	return msg
}

func formatRegimeReversalDM(key regimeBundleKey, r regimeReversalResult) string {
	parts := make([]string, 0, len(r.Opposing))
	for _, w := range sortedStringKeys(r.Opposing) {
		parts = append(parts, fmt.Sprintf("%s=%s", w, r.Opposing[w]))
	}
	return fmt.Sprintf("🔄 Regime reversal pattern — %s: longest window %s=%s, opposing shorter windows: %s",
		key.String(), r.LongestWindow, r.LongestLabel, strings.Join(parts, ", "))
}

var regimeAlertSendFn = func(notifier *MultiNotifier, msg string) {
	if notifier != nil {
		notifier.SendOwnerDM(msg)
	}
}

type regimeReversalPending struct {
	sig          string
	count        int
	inactive     int
	lastBarTime  string
	needBaseline bool
	baselineSig  string
}

var regimeReversalPendingState = map[regimeBundleKey]*regimeReversalPending{}

var regimeReversalSeen = map[regimeBundleKey]bool{}

type regimeAlertPeriodState struct {
	Established bool
	Enabled     bool
	ID          string
	EnabledAtMs int64
}

var regimeAlertPeriodCurrent regimeAlertPeriodState

var regimeAlertPeriodNewID = func(now time.Time) string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("p%d", now.UnixNano())
	}
	return fmt.Sprintf("p%d-%s", now.UnixMilli(), hex.EncodeToString(b[:]))
}

var lastRegimeTransitionPrune time.Time

func regimeAlertsWanted(rc *RegimeConfig) bool {
	return rc != nil && rc.Transitions.enabled()
}

func regimeObservationsWanted(rc *RegimeConfig) bool {
	return rc != nil && (rc.Enabled || rc.Transitions.enabled())
}

func resetRegimeReversalState() {
	regimeReversalPendingState = map[regimeBundleKey]*regimeReversalPending{}
	regimeReversalSeen = map[regimeBundleKey]bool{}
}

func syncRegimeAlertPeriod(st *StateStore, rc *RegimeConfig, now time.Time) regimeAlertPeriodState {
	desired := regimeAlertsWanted(rc)
	cur := regimeAlertPeriodCurrent
	if cur.Established && cur.Enabled == desired {
		return cur
	}
	resetRegimeReversalState()
	db, err := st.regimeOwnerFile()
	if err != nil {
		if cur.Established || cur.Enabled != desired {
			fmt.Printf("[WARN] regime alerts: no writable state file for the alert period (%v); alert evaluation stays off\n", err)
		}
		regimeAlertPeriodCurrent = regimeAlertPeriodState{Enabled: desired}
		return regimeAlertPeriodCurrent
	}
	id := ""
	if desired {
		id = regimeAlertPeriodNewID(now)
	}
	ts := now.UTC().Format(time.RFC3339)
	if err := db.ApplyRegimeAlertBoundary(desired, id, now.UnixMilli(), ts); err != nil {
		fmt.Printf("[WARN] regime alerts: the alert period boundary failed (%v); alert evaluation stays off until it is recorded\n", err)
		regimeAlertPeriodCurrent = regimeAlertPeriodState{Enabled: desired}
		return regimeAlertPeriodCurrent
	}
	regimeAlertPeriodCurrent = regimeAlertPeriodState{Established: true, Enabled: desired, ID: id, EnabledAtMs: now.UnixMilli()}
	if desired {
		fmt.Printf("[INFO] regime alerts: alert period %s starts at %s; earlier pending transitions expired and reversal patterns restart from a baseline\n", id, ts)
	} else {
		fmt.Printf("[INFO] regime alerts: transition alerts are off at %s; pending transitions expired and later label changes are stored as suppressed\n", ts)
	}
	return regimeAlertPeriodCurrent
}

func maybePruneRegimeHistory(st *StateStore, rc *RegimeConfig, now time.Time) {
	if !regimeObservationsWanted(rc) {
		return
	}
	if now.Sub(lastRegimeTransitionPrune) < regimeTransitionPruneInterval {
		return
	}
	lastRegimeTransitionPrune = now
	db, err := st.regimeOwnerFile()
	if err != nil {
		fmt.Printf("[ERROR] regime history: retention prune skipped: %v\n", err)
		return
	}
	cutoff := regimeHistoryPruneCutoff(rc, now)
	if err := db.PruneRegimeHistory(cutoff); err != nil {
		fmt.Printf("[ERROR] regime history: retention prune before %s failed: %v; retrying at the next prune pass\n", cutoff, err)
	}
}

func regimeObservationBatchFor(b *RegimeBundle, rc *RegimeConfig, period regimeAlertPeriodState, alertsOn bool, ts string) regimeObservationBatch {
	batch := regimeObservationBatch{
		Key:      b.Key,
		BarTime:  b.BarTime,
		Labels:   map[string]string{},
		AlertsOn: alertsOn,
		PeriodID: period.ID,
		TS:       ts,
	}
	batch.BarMs, batch.BarUsable = parseRegimeBarTimeMs(b.Key.Platform, b.BarTime)
	for window, label := range b.Payload.WindowLabels() {
		if label = strings.TrimSpace(label); label != "" {
			batch.Labels[window] = label
		}
	}
	h := b.History
	if h != nil {
		batch.Source = h.Source
		if alertsOn && h.CutoffMs > 0 && h.CutoffMs >= period.EnabledAtMs {
			batch.InPeriod = true
			batch.BarProvedInPeriod = h.LastOpenMs > 0 && h.LastOpenMs >= period.EnabledAtMs
		}
		if rc != nil && rc.Enabled {
			batch.Closed = h.Closed
		}
	}
	return batch
}

func logRegimeHistoryGap(b *RegimeBundle, rc *RegimeConfig) {
	if rc == nil || !rc.Enabled {
		return
	}
	reason := ""
	switch {
	case b.History == nil:
		reason = "the regime worker was not asked for closed-bar history"
	case b.History.Closed == nil:
		reason = b.History.Gap
	}
	if logChanges.changed("regime-history\x00"+b.Key.String()+"\x00"+b.Key.SpecJSON, reason) && reason != "" {
		fmt.Printf("[INFO] regime history %s: no closed-bar row this cycle: %s\n", b.Key, reason)
	}
}

func processRegimeTransitionAlerts(st *StateStore, store *RegimeStore, rc *RegimeConfig, notifier *MultiNotifier, now time.Time) {
	processRegimeTransitions(st, store, rc, notifier, now, nil, false)
}

func processRegimeTransitions(st *StateStore, store *RegimeStore, rc *RegimeConfig, notifier *MultiNotifier, now time.Time, deferred map[regimeBundleKey]chan struct{}, late bool) {
	if st == nil || store == nil || rc == nil {
		return
	}
	period := syncRegimeAlertPeriod(st, rc, now)
	if !regimeObservationsWanted(rc) {
		return
	}
	db, err := st.regimeOwnerFile()
	if err != nil {
		fmt.Printf("[WARN] regime history: observations not recorded: %v\n", err)
		return
	}
	alertsOn := period.Established && period.Enabled && rc.Transitions.enabled()
	debounce := rc.Transitions.debounceCycles()
	ts := now.UTC().Format(time.RFC3339)
	bundles, _ := store.Snapshot()
	liveKeys := make(map[regimeBundleKey]bool, len(bundles))

	for _, b := range bundles {
		if b != nil && (deferred[b.Key] != nil) != late {
			liveKeys[b.Key] = true
			continue
		}
		if b == nil || b.Err != "" {
			continue
		}
		liveKeys[b.Key] = true
		logRegimeHistoryGap(b, rc)
		batch := regimeObservationBatchFor(b, rc, period, alertsOn, ts)
		commit, err := db.CommitRegimeObservations(batch)
		if err != nil {
			fmt.Printf("[WARN] regime history %s: observation not recorded (%v); no alert uses this evidence and trading continues\n", b.Key, err)
			continue
		}
		if !alertsOn {
			continue
		}
		advanced := false
		for _, obs := range commit.Worker {
			if !obs.InPeriod {
				continue
			}
			advanced = true
			evaluateRegimeWindowTransition(db, b, obs, period.ID, debounce, notifier, ts)
		}
		if advanced {
			processRegimeReversal(db, b, rc, notifier, debounce, ts)
		}
	}

	for key := range regimeReversalPendingState {
		if !liveKeys[key] {
			delete(regimeReversalPendingState, key)
		}
	}
}

func evaluateRegimeWindowTransition(db *StateDB, b *RegimeBundle, obs regimeCommittedObservation, periodID string, debounce int, notifier *MultiNotifier, ts string) {
	trailing, err := db.RegimeWorkerTrailingInPeriod(b.Key, obs.Window, periodID, obs.BarMs, debounce)
	if err != nil {
		fmt.Printf("[WARN] regime transitions %s/%s: history read failed: %v\n", b.Key, obs.Window, err)
		return
	}
	if !regimeTransitionConfirmed(obs.Label, trailing, debounce) {
		return
	}
	pending, err := db.PendingRegimeWindowTransitions(b.Key, obs.Window, periodID)
	if err != nil {
		fmt.Printf("[WARN] regime transitions %s/%s: pending read failed: %v\n", b.Key, obs.Window, err)
		return
	}
	if len(pending) == 0 || pending[len(pending)-1].NewLabel != obs.Label {
		return
	}
	oldLabel, alert := netRegimeTransition(pending, obs.Label)
	ids := make([]int64, len(pending))
	for i, p := range pending {
		ids[i] = p.ID
	}
	status := regimeAlertStatusAbsorbed
	if alert {
		status = regimeAlertStatusSent
	}
	if err := db.DecideRegimeWindowTransitions(ids, status, ts); err != nil {
		fmt.Printf("[WARN] regime transitions %s/%s: alert decision not recorded (%v); no message sent\n", b.Key, obs.Window, err)
		return
	}
	if alert {
		regimeAlertSendFn(notifier, formatRegimeTransitionDM(b.Key, obs.Window, oldLabel, obs.Label, b.BarTime))
	}
}

func processRegimeReversal(sdb *StateDB, b *RegimeBundle, rc *RegimeConfig, notifier *MultiNotifier, debounce int, ts string) {
	if !b.Payload.MultiMode {
		return
	}
	resolved, err := regimeConfigForTimeframe(rc, b.Key.Timeframe)
	if err != nil || b.Key.SpecJSON != regimeWindowsSpecJSON(resolved) {
		return
	}
	rc = resolved
	periods := make(map[string]int, len(rc.Windows))
	for name, spec := range rc.Windows {
		if spec.Period > 0 {
			periods[normalizeRegimeWindowKey(name)] = spec.Period
		}
	}
	result, active := classifyRegimeReversal(b.Payload.Windows, periods, rc.Transitions.reversalMinOpposing())
	pending := regimeReversalPendingState[b.Key]
	if pending == nil {
		pending = &regimeReversalPending{needBaseline: !regimeReversalSeen[b.Key]}
		regimeReversalPendingState[b.Key] = pending
		regimeReversalSeen[b.Key] = true
	}
	if b.BarTime != "" && pending.lastBarTime == b.BarTime {
		return
	}
	pending.lastBarTime = b.BarTime
	if pending.needBaseline {
		pending.needBaseline = false
		if active {
			pending.baselineSig = regimeReversalSignatureString(result)
			return
		}
	}
	if !active {
		pending.baselineSig = ""
		pending.sig = ""
		pending.count = 0
		pending.inactive++
		if pending.inactive == debounce {
			if err := sdb.ClearRegimeReversalSignature(b.Key); err != nil {
				fmt.Printf("[WARN] regime reversal %s: signature clear failed: %v\n", b.Key, err)
			}
		}
		return
	}
	pending.inactive = 0
	sig := regimeReversalSignatureString(result)
	if pending.baselineSig != "" {
		if sig == pending.baselineSig {
			return
		}
		pending.baselineSig = ""
	}
	if pending.sig == sig {
		pending.count++
	} else {
		pending.sig = sig
		pending.count = 1
	}
	if pending.count < debounce {
		return
	}
	stored, err := sdb.RegimeReversalSignature(b.Key)
	if err != nil {
		fmt.Printf("[WARN] regime reversal %s: signature read failed: %v\n", b.Key, err)
		return
	}
	if stored == sig {
		return
	}
	if err := sdb.SetRegimeReversalSignature(b.Key, sig, ts); err != nil {
		fmt.Printf("[WARN] regime reversal %s: signature write failed: %v\n", b.Key, err)
		return
	}
	regimeAlertSendFn(notifier, formatRegimeReversalDM(b.Key, result))
}

func recentRegimeTransitionsNote(sdb *StateStore, rc *RegimeConfig, now time.Time) string {
	if sdb == nil {
		return ""
	}
	rows, err := sdb.RecentRegimeWindowTransitions(regimeTransitionStatusNoteLimit)
	if err != nil {
		return ""
	}
	cutoff := now.UTC().Add(-regimeTransitionStatusNoteWindow).Format(time.RFC3339)
	var lines []string
	for _, r := range rows {
		if r.TS < cutoff {
			continue
		}
		line := fmt.Sprintf("  %s/%s/%s %s: %s → %s", regimeIdentityLabel(r.Platform, r.AssetClass), r.Symbol, r.Timeframe, r.Window, r.OldLabel, r.NewLabel)
		if r.BarTime != "" {
			line += " @ " + r.BarTime
		}
		line += " [" + regimeTransitionStatusLabel(r.AlertStatus) + "]"
		lines = append(lines, line)
	}
	if len(lines) == 0 {
		return ""
	}
	return "\n📊 Regime transitions (24h):\n" + strings.Join(lines, "\n")
}

func (ss *StatusServer) handleAPIRegimeTransitions(w http.ResponseWriter, r *http.Request) {
	if ss.rejectIfDraining(w) {
		return
	}
	if !ss.requireAPIAuth(w, r) {
		return
	}
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	limit := regimeTransitionAPIDefaultLimit
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= regimeTransitionAPIMaxLimit {
			limit = n
		}
	}
	if ss.stateDB == nil {
		writeJSON(w, map[string]interface{}{"transitions": []RegimeWindowTransitionRow{}})
		return
	}
	rows, err := ss.stateDB.RecentRegimeWindowTransitions(limit)
	if err != nil {
		http.Error(w, "query failed", http.StatusInternalServerError)
		return
	}
	if rows == nil {
		rows = []RegimeWindowTransitionRow{}
	}
	writeJSON(w, map[string]interface{}{"transitions": rows})
}

func writeRegimeHistoryError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func ceilMillis(t time.Time) int64 {
	ms := t.UnixMilli()
	if t.Sub(time.UnixMilli(ms)) > 0 {
		ms++
	}
	return ms
}

func parseRegimeHistoryQuery(v url.Values) (regimeHistoryQuery, error) {
	q := regimeHistoryQuery{
		Symbol:    strings.TrimSpace(v.Get("symbol")),
		Timeframe: strings.TrimSpace(v.Get("timeframe")),
		Window:    strings.TrimSpace(v.Get("window")),
		Limit:     regimeTransitionAPIDefaultLimit,
	}
	if q.Symbol == "" {
		return q, fmt.Errorf("symbol is required")
	}
	rawFrom, rawTo := strings.TrimSpace(v.Get("from")), strings.TrimSpace(v.Get("to"))
	if rawFrom == "" || rawTo == "" {
		return q, fmt.Errorf("from and to are required RFC 3339 times with an explicit offset")
	}
	from, err := time.Parse(time.RFC3339Nano, rawFrom)
	if err != nil {
		return q, fmt.Errorf("from %q is not an RFC 3339 time with an explicit offset", rawFrom)
	}
	to, err := time.Parse(time.RFC3339Nano, rawTo)
	if err != nil {
		return q, fmt.Errorf("to %q is not an RFC 3339 time with an explicit offset", rawTo)
	}
	if !from.Before(to) {
		return q, fmt.Errorf("from must be before to")
	}
	q.FromMs, q.ToMs = ceilMillis(from), ceilMillis(to)
	if raw := strings.TrimSpace(v.Get("limit")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > regimeTransitionAPIMaxLimit {
			return q, fmt.Errorf("limit must be an integer from 1 to %d", regimeTransitionAPIMaxLimit)
		}
		q.Limit = n
	}
	return q, nil
}

func (ss *StatusServer) handleAPIRegimeHistory(w http.ResponseWriter, r *http.Request) {
	if ss.rejectIfDraining(w) {
		return
	}
	if strings.TrimSpace(ss.statusToken) == "" {
		writeRegimeHistoryError(w, http.StatusForbidden, "the regime history route needs status_token; none is configured")
		return
	}
	if !ss.requireAPIAuth(w, r) {
		return
	}
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	q, err := parseRegimeHistoryQuery(r.URL.Query())
	if err != nil {
		writeRegimeHistoryError(w, http.StatusBadRequest, err.Error())
		return
	}
	if ss.stateDB == nil {
		writeRegimeHistoryError(w, http.StatusServiceUnavailable, "state store unavailable")
		return
	}
	rows, truncated, err := ss.stateDB.ReadRegimeHistory(r.Context(), q)
	if err != nil {
		fmt.Printf("[WARN] %s read failed: %v\n", regimeHistoryRoute, err)
		writeRegimeHistoryError(w, http.StatusInternalServerError, "regime history read failed")
		return
	}
	writeJSON(w, map[string]interface{}{
		"rows":      rows,
		"truncated": truncated,
		"limit":     q.Limit,
		"from":      regimeInstantText(q.FromMs),
		"to":        regimeInstantText(q.ToMs),
	})
}
