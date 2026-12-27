package main

import (
	"context"
	"fmt"
	"strings"
)

type settingsJournalInspectOwner struct {
	OwnerKey          string `json:"owner_key"`
	Partition         string `json:"partition"`
	StorageID         string `json:"storage_strategy_id"`
	ProcessID         string `json:"process_strategy_id,omitempty"`
	Incarnation       int64  `json:"incarnation"`
	Retired           bool   `json:"retired"`
	Revisions         int64  `json:"revisions"`
	Boundaries        int64  `json:"boundaries"`
	Gaps              int64  `json:"gaps"`
	CashEvents        int64  `json:"cash_events"`
	ControlSpans      int64  `json:"control_spans"`
	LastControlStatus string `json:"last_control_status,omitempty"`
	LastControlBreaks string `json:"last_control_breaks,omitempty"`
	EngineSpans       int64  `json:"engine_spans"`
	LastEngine        string `json:"last_engine,omitempty"`
}

type settingsJournalInspectPruned struct {
	OwnerRuns    int64  `json:"owner_runs"`
	Boundaries   int64  `json:"boundaries"`
	ControlSpans int64  `json:"control_spans"`
	EngineSpans  int64  `json:"engine_spans"`
	LastAt       string `json:"last_pruned_at,omitempty"`
}

type settingsJournalInspection struct {
	Present   bool                          `json:"present"`
	Complete  bool                          `json:"complete"`
	Error     string                        `json:"error,omitempty"`
	FileID    string                        `json:"file_id,omitempty"`
	RowTotals map[string]int64              `json:"row_totals,omitempty"`
	Controls  string                        `json:"control_proof,omitempty"`
	Engines   string                        `json:"engine_history,omitempty"`
	Retention string                        `json:"retention,omitempty"`
	Pruned    *settingsJournalInspectPruned `json:"pruned,omitempty"`
	Owners    []settingsJournalInspectOwner `json:"owners,omitempty"`
}

func inspectSettingsJournal(db *StateDB, fi *fileIdentity) settingsJournalInspection {
	out := settingsJournalInspection{}
	if err := settingsJournalFault("inspect", db.storageRoleOf()); err != nil {
		out.Error = "unavailable: " + err.Error()
		return out
	}
	present, err := tableExists(db, "settings_journal_meta")
	if err != nil {
		out.Error = "unavailable: " + err.Error()
		return out
	}
	if !present {
		return out
	}
	out.Present = true
	ctx, cancel := context.WithTimeout(context.Background(), settingsJournalReadTimeout*5)
	defer cancel()
	if err := validateSettingsJournalSchemaTx(ctx, db.db); err != nil {
		out.Error = "incomplete: " + err.Error()
		return out
	}
	out.Complete = true
	if err := db.db.QueryRowContext(ctx, `SELECT value FROM settings_journal_meta WHERE key = 'file_id'`).Scan(&out.FileID); err != nil {
		out.Error = "unavailable: file identity: " + err.Error()
		return out
	}
	out.Controls = "absent"
	controls := false
	if present, err := tableExists(db, "settings_journal_control_spans"); err != nil {
		out.Controls = "unavailable: " + err.Error()
	} else if present {
		if err := validateSettingsJournalControlSchemaTx(ctx, db.db); err != nil {
			out.Controls = "incomplete: " + err.Error()
		} else {
			out.Controls = "present"
			controls = true
		}
	}
	out.Engines = "absent"
	engines := false
	if present, err := tableExists(db, "settings_journal_engine_spans"); err != nil {
		out.Engines = "unavailable: " + err.Error()
	} else if present {
		if err := validateSettingsJournalEngineSchemaTx(ctx, db.db); err != nil {
			out.Engines = "incomplete: " + err.Error()
		} else {
			out.Engines = "present"
			engines = true
		}
	}
	out.Retention = "absent"
	if present, err := tableExists(db, "settings_journal_prunes"); err != nil {
		out.Retention = "unavailable: " + err.Error()
	} else if present {
		var p settingsJournalInspectPruned
		if err := validateSettingsJournalPruneSchemaTx(ctx, db.db); err != nil {
			out.Retention = "incomplete: " + err.Error()
		} else if err := db.db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(boundaries), 0), COALESCE(SUM(control_spans), 0), COALESCE(SUM(engine_spans), 0),
			COALESCE((SELECT pruned_at FROM settings_journal_prunes ORDER BY id DESC LIMIT 1), '') FROM settings_journal_prunes`).Scan(&p.OwnerRuns, &p.Boundaries, &p.ControlSpans, &p.EngineSpans, &p.LastAt); err != nil {
			out.Retention = "unavailable: " + err.Error()
		} else {
			out.Retention = "present"
			out.Pruned = &p
		}
	}
	tables := append([]settingsJournalTableSpec(nil), settingsJournalTables...)
	if controls {
		tables = append(tables, settingsJournalControlTables...)
	}
	if engines {
		tables = append(tables, settingsJournalEngineTables...)
	}
	out.RowTotals = make(map[string]int64)
	for _, t := range tables {
		var n int64
		if err := db.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+t.name).Scan(&n); err != nil {
			out.Error = "unavailable: count " + t.name + ": " + err.Error()
			return out
		}
		out.RowTotals[t.name] = n
	}
	rows, err := db.db.QueryContext(ctx, `SELECT o.owner_key, o.partition, o.storage_strategy_id, o.incarnation,
		EXISTS (SELECT 1 FROM settings_journal_owner_events e WHERE e.owner_key = o.owner_key AND e.event = 'retired'),
		(SELECT COUNT(*) FROM settings_journal_revisions r WHERE r.owner_key = o.owner_key),
		(SELECT COUNT(*) FROM settings_journal_boundaries b WHERE b.owner_key = o.owner_key),
		(SELECT COUNT(*) FROM settings_journal_gaps g WHERE g.owner_key = o.owner_key),
		(SELECT COUNT(*) FROM settings_journal_cash_events c WHERE c.owner_key = o.owner_key)
		FROM settings_journal_owners o ORDER BY o.storage_strategy_id, o.incarnation LIMIT ?`, settingsJournalMaxReadRows*20)
	if err != nil {
		out.Error = "unavailable: owners: " + err.Error()
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var o settingsJournalInspectOwner
		var retired int
		if err := rows.Scan(&o.OwnerKey, &o.Partition, &o.StorageID, &o.Incarnation, &retired, &o.Revisions, &o.Boundaries, &o.Gaps, &o.CashEvents); err != nil {
			out.Error = "unavailable: owners: " + err.Error()
			return out
		}
		o.Retired = retired != 0
		if fi != nil {
			o.ProcessID = fi.storeToProc[o.StorageID]
		}
		out.Owners = append(out.Owners, o)
	}
	if err := rows.Err(); err != nil {
		out.Error = "unavailable: owners: " + err.Error()
		return out
	}
	rows.Close()
	if engines {
		for i := range out.Owners {
			o := &out.Owners[i]
			if err := db.db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE((SELECT engine_to FROM settings_journal_engine_spans WHERE owner_key = ? ORDER BY id DESC LIMIT 1), '')
				FROM settings_journal_engine_spans WHERE owner_key = ?`, o.OwnerKey, o.OwnerKey).Scan(&o.EngineSpans, &o.LastEngine); err != nil {
				out.Engines = "unavailable: " + err.Error()
				break
			}
		}
	}
	if !controls {
		return out
	}
	for i := range out.Owners {
		o := &out.Owners[i]
		if err := db.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM settings_journal_control_spans WHERE owner_key = ?`, o.OwnerKey).Scan(&o.ControlSpans); err != nil {
			out.Controls = "unavailable: " + err.Error()
			return out
		}
		if o.ControlSpans == 0 {
			continue
		}
		if err := db.db.QueryRowContext(ctx, `SELECT status, breaks FROM settings_journal_control_spans WHERE owner_key = ? ORDER BY id DESC LIMIT 1`, o.OwnerKey).Scan(&o.LastControlStatus, &o.LastControlBreaks); err != nil {
			out.Controls = "unavailable: " + err.Error()
			return out
		}
	}
	return out
}

func addSettingsJournalInspection(si *storageInspection, cfg *Config, open func(string) (*StateDB, error)) {
	if si == nil || cfg == nil {
		return
	}
	layout, err := resolveStorageLayout(cfg)
	if err != nil {
		return
	}
	ident, err := buildStorageIdentityMap(cfg, layout)
	if err != nil {
		return
	}
	for i := range si.Files {
		fi := &si.Files[i]
		if !fi.Present {
			continue
		}
		db, err := open(fi.Canonical)
		if err != nil {
			fi.SettingsJournal = &settingsJournalInspection{Error: "unavailable: " + err.Error()}
			continue
		}
		res := inspectSettingsJournal(db, ident.fileIdentity(fi.Role))
		db.Close()
		fi.SettingsJournal = &res
	}
}

func formatSettingsJournalInspection(sj *settingsJournalInspection) []string {
	if sj == nil {
		return nil
	}
	if sj.Error != "" {
		return []string{fmt.Sprintf("  settings journal: %s (ownership verdict unaffected)", sj.Error)}
	}
	if !sj.Present {
		return []string{"  settings journal: absent (valid on a file the daemon has not opened since the journal shipped)"}
	}
	totals := make([]string, 0, len(settingsJournalAllTables()))
	for _, t := range settingsJournalAllTables() {
		if n, ok := sj.RowTotals[t.name]; ok {
			totals = append(totals, fmt.Sprintf("%s=%d", strings.TrimPrefix(t.name, "settings_journal_"), n))
		}
	}
	lines := []string{fmt.Sprintf("  settings journal: file %s, rows %s, control proof %s, engine history %s, retention %s", sj.FileID, strings.Join(totals, " "), sj.Controls, sj.Engines, sj.Retention)}
	if p := sj.Pruned; p != nil && p.OwnerRuns > 0 {
		lines = append(lines, fmt.Sprintf("    retention removed: owner_runs=%d boundaries=%d control_spans=%d engine_spans=%d last=%s", p.OwnerRuns, p.Boundaries, p.ControlSpans, p.EngineSpans, p.LastAt))
	}
	for _, o := range sj.Owners {
		state := "active"
		if o.Retired {
			state = "retired"
		}
		proc := o.ProcessID
		if proc == "" {
			proc = "(not in roster)"
		}
		line := fmt.Sprintf("    %s#%d [%s] -> %s %s: revisions=%d boundaries=%d gaps=%d cash_events=%d control_spans=%d engine_spans=%d", o.StorageID, o.Incarnation, o.Partition, proc, state, o.Revisions, o.Boundaries, o.Gaps, o.CashEvents, o.ControlSpans, o.EngineSpans)
		if o.LastControlStatus != "" {
			line += fmt.Sprintf(" last_control=%s %s", o.LastControlStatus, o.LastControlBreaks)
		}
		if o.LastEngine != "" {
			line += " last_engine=" + o.LastEngine
		}
		lines = append(lines, line)
	}
	return lines
}
