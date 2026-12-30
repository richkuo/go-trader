package main

import (
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"sort"
	"strings"
)

// Read-only ownership inspection. It opens every file with no schema DDL and no
// migration, tolerates a pre-#1509 schema, and never moves or deletes a row.
// Startup runs the same check before the first migrating open.

type storageStrategyRow struct {
	StorageID     string `json:"storage_strategy_id"`
	ProcessID     string `json:"process_strategy_id,omitempty"`
	Mapped        bool   `json:"mapped"`
	PositionCount int    `json:"position_count"`
}

type storageRiskRow struct {
	Scope   PortfolioScope `json:"scope"`
	Latched bool           `json:"kill_switch_active"`
}

type storageFileInspection struct {
	Role            storageRole                `json:"role"`
	Path            string                     `json:"path"`
	Canonical       string                     `json:"canonical_path"`
	Present         bool                       `json:"present"`
	LockHeld        bool                       `json:"lock_held"`
	LockHolderPID   int                        `json:"lock_holder_pid,omitempty"`
	ScopesOwned     []PortfolioScope           `json:"scopes_owned"`
	PartitionsOwned []string                   `json:"partitions_owned"`
	Strategies      []storageStrategyRow       `json:"strategies"`
	Orphans         []storageStrategyRow       `json:"orphans"`
	PendingActions  int                        `json:"pending_manual_actions"`
	RiskRows        []storageRiskRow           `json:"portfolio_risk_rows"`
	LegacyUnscoped  bool                       `json:"legacy_unscoped_risk_row"`
	EntryDecisions  int                        `json:"entry_decision_rows"`
	EntryUnmapped   int                        `json:"entry_unmapped_rows"`
	EntryHeld       []string                   `json:"unresolved_entry_intents"`
	RobinhoodRows   int                        `json:"robinhood_order_attempt_rows"`
	RobinhoodHeld   []string                   `json:"unresolved_robinhood_order_attempts"`
	RobinhoodBooks  []string                   `json:"robinhood_account_bindings"`
	HLSendHeld      []string                   `json:"unresolved_hl_send_intents"`
	OKXStopRows     int                        `json:"okx_protection_rows"`
	LiveATRStopRows int                        `json:"hl_atr_stop_state_rows"`
	OKXStopHeld     []string                   `json:"unresolved_okx_stops"`
	QuoteReplayRuns []string                   `json:"quote_replay_runs,omitempty"`
	QuoteOwners     int                        `json:"quote_owner_contracts"`
	QuotePending    []string                   `json:"pending_quote_recovery"`
	EngineHeld      []string                   `json:"engine_held_strategies,omitempty"`
	SettingsJournal *settingsJournalInspection `json:"settings_journal,omitempty"`

	ImprovementEvents *improvementInspection `json:"strategy_improvement_events,omitempty"`
	DIMomentum        *diMomentumInspection  `json:"di_momentum,omitempty"`
}

type storageInspection struct {
	Split      bool                    `json:"split"`
	Layout     string                  `json:"layout"`
	Files      []storageFileInspection `json:"files"`
	Rejections []string                `json:"rejections"`
}

func (si storageInspection) OK() bool { return len(si.Rejections) == 0 }

func inspectStorageOwnership(layout storageLayout, ident storageIdentityMap, cfg *Config, requireIdle bool) (storageInspection, error) {
	return inspectStorageOwnershipWith(layout, ident, cfg, requireIdle, openStateDBInspect)
}

func inspectStorageOwnershipWith(layout storageLayout, ident storageIdentityMap, cfg *Config, requireIdle bool, open func(string) (*StateDB, error)) (storageInspection, error) {
	out := storageInspection{Split: layout.Split, Layout: layout.describe()}
	hasLive := cfg != nil && HasLiveStrategy(cfg.Strategies)
	liveRH := map[string]bool{}
	liveRHCoin := map[string]string{}
	admittedQuote := map[string]bool{}
	okxStops := map[string]bool{}
	if cfg != nil && cfg.quoteLoad != nil {
		admittedQuote[cfg.quoteLoad.ownerID] = true
	}
	held, heldRejections := engineHeldStorageIdentities(cfg, ident, admittedQuote)
	out.Rejections = append(out.Rejections, heldRejections...)
	if cfg != nil {
		for _, sc := range cfg.Strategies {
			if isRobinhoodLiveSpot(sc) {
				liveRH[sc.ID] = true
				liveRHCoin[sc.ID] = robinhoodSymbol(sc.Args)
			}
			if okxPerpsStrategy(sc) && okxIsLive(sc.Args) && okxStopWanted(sc) {
				okxStops[effectiveStorageStrategyID(sc)] = true
			}
		}
	}

	for _, spec := range layout.Files {
		fi := storageFileInspection{
			Role:            spec.Role,
			Path:            spec.Path,
			Canonical:       spec.Canonical,
			ScopesOwned:     layout.scopesForRole(spec.Role),
			PartitionsOwned: partitionTextList(layout.partitionsForRole(spec.Role)),
		}
		if pid, held := probeStateDBLockHolder(spec.Path); held {
			fi.LockHeld = true
			fi.LockHolderPID = pid
			if requireIdle {
				out.Rejections = append(out.Rejections,
					fmt.Sprintf("%s state file %q is owned by pid %d; stop the scheduler before inspecting for idleness", spec.Role, spec.Path, pid))
			}
		}
		if _, err := os.Stat(spec.Canonical); err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				return storageInspection{}, fmt.Errorf("stat %s state file %q: %w", spec.Role, spec.Path, err)
			}
			out.Files = append(out.Files, fi)
			continue
		}
		fi.Present = true
		db, err := open(spec.Canonical)
		if err != nil {
			return storageInspection{}, fmt.Errorf("read-only open of the %s state file %q: %w", spec.Role, spec.Path, err)
		}
		rejections, err := inspectOneStorageFile(db, &fi, layout, ident, hasLive, liveRH, admittedQuote, okxStops)
		if err == nil {
			var heldRej []string
			heldRej, err = inspectEngineHeldRows(db, &fi, held)
			rejections = append(rejections, heldRej...)
		}
		if err == nil {
			err = inspectRobinhoodAccountBindings(db, &fi, ident, liveRHCoin)
		}
		db.Close()
		if err != nil {
			return storageInspection{}, err
		}
		out.Rejections = append(out.Rejections, rejections...)
		out.Files = append(out.Files, fi)
	}
	sort.Strings(out.Rejections)
	return out, nil
}

func inspectOneStorageFile(db *StateDB, fi *storageFileInspection, layout storageLayout, ident storageIdentityMap, hasLive bool, liveRH map[string]bool, admittedQuote map[string]bool, okxStops map[string]bool) ([]string, error) {
	var rejections []string
	owned := make(map[PortfolioScope]bool, len(fi.ScopesOwned))
	for _, scope := range fi.ScopesOwned {
		owned[scope] = true
	}

	positionCounts := make(map[string]int)
	if ok, err := tableExists(db, "positions"); err != nil {
		return nil, err
	} else if ok {
		rows, err := db.db.Query("SELECT strategy_id, COUNT(*) FROM positions GROUP BY strategy_id")
		if err != nil {
			return nil, fmt.Errorf("count positions in the %s state file: %w", fi.Role, err)
		}
		for rows.Next() {
			var id string
			var n int
			if err := rows.Scan(&id, &n); err != nil {
				rows.Close()
				return nil, fmt.Errorf("scan position count in the %s state file: %w", fi.Role, err)
			}
			positionCounts[id] = n
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("iterate position counts in the %s state file: %w", fi.Role, err)
		}
	}
	if ok, err := tableExists(db, "option_positions"); err != nil {
		return nil, err
	} else if ok {
		rows, err := db.db.Query("SELECT strategy_id, COUNT(*) FROM option_positions GROUP BY strategy_id")
		if err != nil {
			return nil, fmt.Errorf("count option positions in the %s state file: %w", fi.Role, err)
		}
		for rows.Next() {
			var id string
			var n int
			if err := rows.Scan(&id, &n); err != nil {
				rows.Close()
				return nil, fmt.Errorf("scan option position count in the %s state file: %w", fi.Role, err)
			}
			positionCounts[id] += n
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("iterate option position counts in the %s state file: %w", fi.Role, err)
		}
	}

	if ok, err := tableExists(db, "strategies"); err != nil {
		return nil, err
	} else if ok {
		rows, err := db.db.Query("SELECT id FROM strategies ORDER BY id")
		if err != nil {
			return nil, fmt.Errorf("read strategies in the %s state file: %w", fi.Role, err)
		}
		seen := make(map[string]bool)
		for rows.Next() {
			var storageID string
			if err := rows.Scan(&storageID); err != nil {
				rows.Close()
				return nil, fmt.Errorf("scan strategy row in the %s state file: %w", fi.Role, err)
			}
			if seen[storageID] {
				rejections = append(rejections,
					fmt.Sprintf("%s state file: duplicate stored strategy id %q", fi.Role, storageID))
				continue
			}
			seen[storageID] = true
			row := storageStrategyRow{StorageID: storageID, PositionCount: positionCounts[storageID]}
			if procID, ok := ident.processFor(fi.Role, storageID); ok {
				row.Mapped = true
				row.ProcessID = procID
				fi.Strategies = append(fi.Strategies, row)
			} else {
				if other, ok := foreignRoleForStorageID(ident, layout, fi.Role, storageID); ok {
					rejections = append(rejections,
						fmt.Sprintf("%s state file: stored strategy %q is mapped to the %s state file; move or re-map it by hand", fi.Role, storageID, other))
				}
				fi.Orphans = append(fi.Orphans, row)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("iterate strategies in the %s state file: %w", fi.Role, err)
		}
	}

	if ok, err := tableExists(db, "pending_manual_actions"); err != nil {
		return nil, err
	} else if ok {
		if err := db.db.QueryRow("SELECT COUNT(*) FROM pending_manual_actions").Scan(&fi.PendingActions); err != nil {
			return nil, fmt.Errorf("count pending manual actions in the %s state file: %w", fi.Role, err)
		}
	}

	scopedTables := []string{"portfolio_risk", "kill_switch_events", "correlation_snapshot"}
	for _, table := range scopedTables {
		exists, err := tableExists(db, table)
		if err != nil {
			return nil, err
		}
		if !exists {
			continue
		}
		hasScope, err := db.tableHasColumn(table, "scope")
		if err != nil {
			return nil, fmt.Errorf("read %s schema in the %s state file: %w", table, fi.Role, err)
		}
		if !hasScope {
			// Pre-#1509 schema: every row is legacy and unscoped.
			var n int
			if err := db.db.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&n); err != nil {
				return nil, fmt.Errorf("count %s in the %s state file: %w", table, fi.Role, err)
			}
			if n > 0 && table == "portfolio_risk" {
				fi.LegacyUnscoped = true
			}
			continue
		}
		query := "SELECT COALESCE(scope, '') AS scope, COUNT(*) FROM " + table + " GROUP BY scope"
		if table == "portfolio_risk" {
			query = "SELECT COALESCE(scope, '') AS scope, MAX(kill_switch_active) FROM portfolio_risk GROUP BY scope"
		}
		rows, err := db.db.Query(query)
		if err != nil {
			return nil, fmt.Errorf("read %s in the %s state file: %w", table, fi.Role, err)
		}
		for rows.Next() {
			var scopeStr string
			var v sql.NullInt64
			if err := rows.Scan(&scopeStr, &v); err != nil {
				rows.Close()
				return nil, fmt.Errorf("scan %s in the %s state file: %w", table, fi.Role, err)
			}
			scope := PortfolioScope(scopeStr)
			if table == "portfolio_risk" {
				fi.RiskRows = append(fi.RiskRows, storageRiskRow{Scope: scope, Latched: v.Int64 != 0})
			}
			if scope == scopeUnassigned {
				if table == "portfolio_risk" {
					fi.LegacyUnscoped = true
				}
				continue
			}
			if !owned[scope] {
				rejections = append(rejections,
					fmt.Sprintf("%s state file: %s holds a %s-scope row but the file owns %s", fi.Role, table, scopeLabel(scope), scopeListLabel(fi.ScopesOwned)))
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("iterate %s in the %s state file: %w", table, fi.Role, err)
		}
	}

	entryRejections, err := inspectEntryDecisionRows(db, fi, layout, ident, owned)
	if err != nil {
		return nil, err
	}
	rejections = append(rejections, entryRejections...)
	okxRejections, err := inspectOKXProtectionRows(db, fi, okxStops)
	if err != nil {
		return nil, err
	}
	rejections = append(rejections, okxRejections...)
	latrRejections, err := inspectLiveATRStopRows(db, fi, owned)
	if err != nil {
		return nil, err
	}
	rejections = append(rejections, latrRejections...)

	rhRejections, err := inspectRobinhoodOrderRows(db, fi, ident, owned, liveRH)
	if err != nil {
		return nil, err
	}
	rejections = append(rejections, rhRejections...)

	sends, err := db.loadHLSendIntents(`status IN ` + hlUnresolvedIntentSQL)
	if err != nil {
		return nil, err
	}
	for _, in := range sends {
		fi.HLSendHeld = append(fi.HLSendHeld, in.StrategyID+": "+in.summary())
		if !owned[ScopeLive] {
			rejections = append(rejections, fmt.Sprintf("%s state file: unresolved Hyperliquid order %s is held here but the file does not own the live partition; resolve the venue order and move it by hand", fi.Role, in.ID))
		}
	}

	retiredRejections, err := inspectRetiredReplayState(db, fi)
	if err != nil {
		return nil, err
	}
	rejections = append(rejections, retiredRejections...)

	quoteReplayRejections, err := inspectQuoteReplayRows(db, fi)
	if err != nil {
		return nil, err
	}
	rejections = append(rejections, quoteReplayRejections...)

	quoteRejections, err := inspectQuoteRows(db, fi, ident, admittedQuote)
	if err != nil {
		return nil, err
	}
	rejections = append(rejections, quoteRejections...)

	if fi.LegacyUnscoped && layout.Split && fi.Role == storageRolePrimary && !hasLive {
		rejections = append(rejections,
			fmt.Sprintf("%s state file: an unscoped legacy portfolio_risk row cannot be placed — the split layout has no live strategy, so the row's historic mode is unknown; resolve it by hand", fi.Role))
	}
	return rejections, nil
}

func formatStorageAliasLines(ident storageIdentityMap, layout storageLayout) []string {
	var out []string
	for _, role := range layout.roles() {
		fi := ident.fileIdentity(role)
		procIDs := make([]string, 0, len(fi.procToStore))
		for procID := range fi.procToStore {
			procIDs = append(procIDs, procID)
		}
		sort.Strings(procIDs)
		for _, procID := range procIDs {
			storageID := fi.procToStore[procID]
			if storageID == procID {
				continue
			}
			out = append(out, fmt.Sprintf("[storage]   alias %s: %s -> %s", role, procID, storageID))
		}
	}
	return out
}

func foreignRoleForStorageID(ident storageIdentityMap, layout storageLayout, role storageRole, storageID string) (storageRole, bool) {
	for _, other := range layout.roles() {
		if other == role {
			continue
		}
		if _, ok := ident.processFor(other, storageID); ok {
			return other, true
		}
	}
	return "", false
}

func inspectRetiredReplayState(db *StateDB, fi *storageFileInspection) ([]string, error) {
	ok, err := tableExists(db, "basket_replay_runs")
	if err != nil || !ok {
		return nil, err
	}
	return []string{fmt.Sprintf("%s state file: it holds a basket_replay_runs table, which is retired offline research replay state; the basket and pair research feature was removed in issue 1955 and its code is kept in git tag %s; the scheduler never runs on replay state", fi.Role, retiredResearchArchiveTag)}, nil
}

func tableExists(db *StateDB, table string) (bool, error) {
	var name string
	err := db.db.QueryRow("SELECT name FROM sqlite_master WHERE type = 'table' AND name = ?", table).Scan(&name)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("probe table %q: %w", table, err)
	}
	return true, nil
}

func scopeListLabel(scopes []PortfolioScope) string {
	if len(scopes) == 0 {
		return "no scope"
	}
	out := make([]string, 0, len(scopes))
	for _, scope := range scopes {
		out = append(out, scopeLabel(scope))
	}
	return strings.Join(out, "+")
}

func formatStorageInspection(si storageInspection) string {
	var b strings.Builder
	fmt.Fprintf(&b, "storage layout: %s\n", si.Layout)
	for _, fi := range si.Files {
		fmt.Fprintf(&b, "\n[%s] %s\n", fi.Role, fi.Path)
		fmt.Fprintf(&b, "  canonical: %s\n", fi.Canonical)
		fmt.Fprintf(&b, "  present: %v\n", fi.Present)
		fmt.Fprintf(&b, "  owns scopes: %s\n", scopeListLabel(fi.ScopesOwned))
		fmt.Fprintf(&b, "  owns partitions: %s\n", strings.Join(fi.PartitionsOwned, ", "))
		if fi.LockHeld {
			fmt.Fprintf(&b, "  lock: held by pid %d\n", fi.LockHolderPID)
		} else {
			fmt.Fprintf(&b, "  lock: free\n")
		}
		if !fi.Present {
			continue
		}
		fmt.Fprintf(&b, "  strategies: %d mapped, %d orphan\n", len(fi.Strategies), len(fi.Orphans))
		for _, row := range fi.Strategies {
			fmt.Fprintf(&b, "    %s -> %s (%d position(s))\n", row.StorageID, row.ProcessID, row.PositionCount)
		}
		for _, row := range fi.Orphans {
			marker := ""
			if row.PositionCount > 0 {
				marker = "  ** holds positions **"
			}
			fmt.Fprintf(&b, "    ORPHAN %s (%d position(s))%s\n", row.StorageID, row.PositionCount, marker)
		}
		fmt.Fprintf(&b, "  pending manual actions: %d\n", fi.PendingActions)
		for _, row := range fi.RiskRows {
			fmt.Fprintf(&b, "  portfolio_risk[%s]: latched=%v\n", scopeLabel(row.Scope), row.Latched)
		}
		if fi.LegacyUnscoped {
			fmt.Fprintf(&b, "  legacy unscoped portfolio_risk row present\n")
		}
		fmt.Fprintf(&b, "  closed-bar entry records: %d (%d unmapped)\n", fi.EntryDecisions, fi.EntryUnmapped)
		for _, line := range fi.EntryHeld {
			fmt.Fprintf(&b, "    UNRESOLVED ENTRY %s\n", line)
		}
		fmt.Fprintf(&b, "  robinhood order attempts: %d\n", fi.RobinhoodRows)
		for _, line := range fi.RobinhoodHeld {
			fmt.Fprintf(&b, "    UNRESOLVED ROBINHOOD ORDER %s\n", line)
		}
		for _, line := range fi.HLSendHeld {
			fmt.Fprintf(&b, "    UNRESOLVED HYPERLIQUID ORDER %s\n", line)
		}
		for _, line := range fi.RobinhoodBooks {
			fmt.Fprintf(&b, "    ROBINHOOD BOOK %s\n", line)
		}
		fmt.Fprintf(&b, "  okx protection rows: %d\n", fi.OKXStopRows)
		fmt.Fprintf(&b, "  live_atr_stop rows: %d\n", fi.LiveATRStopRows)
		for _, line := range fi.OKXStopHeld {
			fmt.Fprintf(&b, "    UNRESOLVED OKX STOP %s\n", line)
		}
		fmt.Fprintf(&b, "  quote owner contracts: %d\n", fi.QuoteOwners)
		for _, line := range fi.QuotePending {
			fmt.Fprintf(&b, "    PENDING QUOTE RECOVERY %s\n", line)
		}
		for _, line := range fi.QuoteReplayRuns {
			fmt.Fprintf(&b, "  OFFLINE QUOTE REPLAY RUN %s\n", line)
		}
		for _, line := range formatSettingsJournalInspection(fi.SettingsJournal) {
			b.WriteString(line + "\n")
		}
		if ie := fi.ImprovementEvents; ie != nil {
			fmt.Fprintf(&b, "  strategy improvement events: %d rows, %d in a partition this file does not own%s\n", ie.Rows, len(ie.WrongFile), ie.errorSuffix())
		}
		for _, line := range formatDIMomentumInspection(fi.DIMomentum) {
			b.WriteString(line + "\n")
		}
	}
	if len(si.Rejections) == 0 {
		b.WriteString("\nownership: OK\n")
		return b.String()
	}
	b.WriteString("\nownership REJECTED:\n")
	for _, r := range si.Rejections {
		fmt.Fprintf(&b, "  - %s\n", r)
	}
	return b.String()
}

// partitionTextList renders a file's owned partitions for the inspection view,
// so an operator can see which folded source each state file holds.
func partitionTextList(parts []RiskPartition) []string {
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		out = append(out, p.String())
	}
	return out
}

func inspectOKXProtectionRows(db *StateDB, fi *storageFileInspection, owners map[string]bool) ([]string, error) {
	ok, err := tableExists(db, "okx_protection")
	if err != nil || !ok {
		return nil, err
	}
	if err := db.db.QueryRow("SELECT COUNT(*) FROM okx_protection").Scan(&fi.OKXStopRows); err != nil {
		return nil, fmt.Errorf("count OKX protection rows in the %s state file: %w", fi.Role, err)
	}
	rows, err := db.db.Query(`SELECT scope, strategy_id, symbol, status, algo_client_id FROM okx_protection
		WHERE status != 'retired' ORDER BY strategy_id, algo_client_id`)
	if err != nil {
		return nil, fmt.Errorf("read OKX protection rows in the %s state file: %w", fi.Role, err)
	}
	defer rows.Close()
	var rejections []string
	for rows.Next() {
		var scope, sid, symbol, status, algo string
		if err := rows.Scan(&scope, &sid, &symbol, &status, &algo); err != nil {
			return nil, err
		}
		fi.OKXStopHeld = append(fi.OKXStopHeld, sid+": "+symbol+" "+status+" "+algo)
		if scope != "live" || !owners[sid] {
			rejections = append(rejections, fmt.Sprintf("%s state file: unresolved OKX stop %s for stored strategy %q is not owned by a configured live OKX perps stop", fi.Role, algo, sid))
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return rejections, nil
}

func inspectEntryDecisionRows(db *StateDB, fi *storageFileInspection, layout storageLayout, ident storageIdentityMap, owned map[PortfolioScope]bool) ([]string, error) {
	var rejections []string
	ownedParts := make(map[string]bool, len(fi.PartitionsOwned))
	for _, p := range fi.PartitionsOwned {
		ownedParts[p] = true
	}
	check := func(table, scope, source, storageID string, unresolved bool) {
		part := RiskPartition{Scope: PortfolioScope(scope), Source: source}
		if !owned[part.Scope] || (len(ownedParts) > 0 && !ownedParts[part.String()]) {
			rejections = append(rejections, fmt.Sprintf("%s state file: %s holds a %s row but the file owns %s", fi.Role, table, partitionLabel(part), strings.Join(fi.PartitionsOwned, ", ")))
		}
		if _, ok := ident.processFor(fi.Role, storageID); ok {
			return
		}
		if other, ok := foreignRoleForStorageID(ident, layout, fi.Role, storageID); ok && unresolved {
			rejections = append(rejections, fmt.Sprintf("%s state file: an unresolved live entry for stored strategy %q is held here but the strategy is mapped to the %s state file; resolve the venue order and move or re-map it by hand", fi.Role, storageID, other))
		}
		fi.EntryUnmapped++
	}
	if ok, err := tableExists(db, "entry_decision_state"); err != nil {
		return nil, err
	} else if ok {
		rows, err := db.db.Query("SELECT scope, source, strategy_id FROM entry_decision_state ORDER BY scope, source, strategy_id, symbol, interval_ms, target_side")
		if err != nil {
			return nil, fmt.Errorf("read entry decisions in the %s state file: %w", fi.Role, err)
		}
		for rows.Next() {
			var scope, source, sid string
			if err := rows.Scan(&scope, &source, &sid); err != nil {
				rows.Close()
				return nil, fmt.Errorf("scan entry decision in the %s state file: %w", fi.Role, err)
			}
			fi.EntryDecisions++
			check("entry_decision_state", scope, source, sid, false)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("iterate entry decisions in the %s state file: %w", fi.Role, err)
		}
	}
	if ok, err := tableExists(db, "entry_order_intents"); err != nil {
		return nil, err
	} else if ok {
		cols, err := db.entryIntentSelect()
		if err != nil {
			return nil, err
		}
		rows, err := db.db.Query(`SELECT ` + cols + ` FROM entry_order_intents
			WHERE status IN ('reserved','submitting','settling') ORDER BY created_at_ms, intent_id`)
		if err != nil {
			return nil, fmt.Errorf("read entry intents in the %s state file: %w", fi.Role, err)
		}
		for rows.Next() {
			in, sid, err := scanEntryIntent(rows.Scan)
			if err != nil {
				rows.Close()
				return nil, fmt.Errorf("scan entry intent in the %s state file: %w", fi.Role, err)
			}
			check("entry_order_intents", string(in.Partition.Scope), in.Partition.Source, sid, true)
			owner := sid
			if procID, ok := ident.processFor(fi.Role, sid); ok {
				owner = procID
			}
			fi.EntryHeld = append(fi.EntryHeld, owner+": "+entryIntentSummary(in))
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("iterate entry intents in the %s state file: %w", fi.Role, err)
		}
	}
	return rejections, nil
}

func inspectRobinhoodOrderRows(db *StateDB, fi *storageFileInspection, ident storageIdentityMap, owned map[PortfolioScope]bool, liveRH map[string]bool) ([]string, error) {
	ok, err := tableExists(db, "robinhood_order_attempts")
	if err != nil || !ok {
		return nil, err
	}
	if err := db.db.QueryRow("SELECT COUNT(*) FROM robinhood_order_attempts").Scan(&fi.RobinhoodRows); err != nil {
		return nil, fmt.Errorf("count robinhood order attempts in the %s state file: %w", fi.Role, err)
	}
	attempts, sids, err := db.loadUnresolvedRobinhoodAttempts()
	if err != nil {
		return nil, err
	}
	var rejections []string
	for i, a := range attempts {
		owner := sids[i]
		procID, mapped := ident.processFor(fi.Role, sids[i])
		if mapped {
			owner = procID
		}
		fi.RobinhoodHeld = append(fi.RobinhoodHeld, owner+": "+robinhoodAttemptSummary(a))
		if !owned[ScopeLive] {
			rejections = append(rejections, fmt.Sprintf("%s state file: unresolved Robinhood order attempt %s is held here but the file does not own the live partition; resolve the venue order and move it by hand", fi.Role, a.AttemptID))
			continue
		}
		if !mapped || !liveRH[procID] {
			rejections = append(rejections, fmt.Sprintf("%s state file: unresolved Robinhood order attempt %s (%s %s) belongs to stored strategy %q, which is not a configured live Robinhood spot strategy; restore the strategy or resolve the venue order by hand", fi.Role, a.AttemptID, a.Side, a.Symbol, sids[i]))
		}
	}
	return rejections, nil
}

func inspectRobinhoodAccountBindings(db *StateDB, fi *storageFileInspection, ident storageIdentityMap, liveRHCoin map[string]string) error {
	if len(liveRHCoin) == 0 {
		return nil
	}
	ok, err := tableExists(db, "positions")
	if err != nil || !ok {
		return err
	}
	cols := map[string]bool{}
	for _, c := range []string{"position_id", "account_key", "venue_account_id", "account_binding_source"} {
		has, err := db.tableHasColumn("positions", c)
		if err != nil {
			return fmt.Errorf("read the positions schema in the %s state file: %w", fi.Role, err)
		}
		cols[c] = has
	}
	pick := func(c string) string {
		if cols[c] {
			return c
		}
		return "''"
	}
	rows, err := db.db.Query("SELECT strategy_id, symbol, side, quantity, " + pick("position_id") + ", " + pick("account_key") + ", " + pick("venue_account_id") + ", " + pick("account_binding_source") + " FROM positions ORDER BY strategy_id, symbol")
	if err != nil {
		return fmt.Errorf("read positions in the %s state file: %w", fi.Role, err)
	}
	defer rows.Close()
	currentKey := robinhoodAccountKey()
	for rows.Next() {
		var sid, symbol, side string
		var qty float64
		var pos Position
		if err := rows.Scan(&sid, &symbol, &side, &qty, &pos.TradePositionID, &pos.AccountKey, &pos.VenueAccountID, &pos.AccountBindingSource); err != nil {
			return fmt.Errorf("scan a position in the %s state file: %w", fi.Role, err)
		}
		procID, mapped := ident.processFor(fi.Role, sid)
		coin, live := liveRHCoin[procID]
		if !mapped || !live || canonicalRobinhoodCoin(symbol) != coin || !(qty > 0) {
			continue
		}
		state := string(robinhoodBookAccountState(&pos, currentKey, ""))
		if !cols["account_key"] {
			state = "missing evidence (no binding columns; this state file predates the account binding)"
		}
		source := pos.AccountBindingSource
		if source == "" {
			source = "none"
		}
		fi.RobinhoodBooks = append(fi.RobinhoodBooks, fmt.Sprintf("%s %s %s qty=%.10g position=%s bound_key=%s bound_venue=%s source=%s configured_key=%s local_state=%s (no venue read; the logged-in account is not checked)",
			procID, symbol, side, qty, pos.TradePositionID, robinhoodKeyFingerprint(pos.AccountKey), robinhoodVenueFingerprint(pos.VenueAccountID), source, robinhoodKeyFingerprint(currentKey), state))
	}
	return rows.Err()
}

func inspectLiveATRStopRows(db *StateDB, fi *storageFileInspection, owned map[PortfolioScope]bool) ([]string, error) {
	ok, err := tableExists(db, "hl_atr_stop_state")
	if err != nil || !ok {
		return nil, err
	}
	rows, err := db.db.Query("SELECT scope, strategy_id, symbol FROM hl_atr_stop_state ORDER BY strategy_id, symbol")
	if err != nil {
		return nil, fmt.Errorf("read hl_atr_stop_state in the %s state file: %w", fi.Role, err)
	}
	defer rows.Close()
	var rejections []string
	for rows.Next() {
		var scope, sid, symbol string
		if err := rows.Scan(&scope, &sid, &symbol); err != nil {
			return nil, fmt.Errorf("scan hl_atr_stop_state in the %s state file: %w", fi.Role, err)
		}
		fi.LiveATRStopRows++
		if scope != "" && !owned[PortfolioScope(scope)] {
			rejections = append(rejections, fmt.Sprintf("%s state file: hl_atr_stop_state holds a %s row for %s/%s but the file does not own that scope", fi.Role, scope, sid, symbol))
		}
	}
	return rejections, rows.Err()
}
