package main

import (
	"context"
	"fmt"
	"strings"
)

const (
	ledgerControlReasonTableAbsent = "control_table_absent"
	ledgerControlReasonIncomplete  = "control_table_incomplete"
	ledgerControlReasonNoRecords   = "no_control_records"
	ledgerControlBound             = "bound"
	ledgerControlBoundaryMissing   = "boundary_missing"
	ledgerControlBoundaryMismatch  = "boundary_digest_mismatch"
	ledgerControlMaxRecords        = 5000
	ledgerControlRule              = "each record covers the scheduler passes from covered_from to covered_to (its boundary time) for one owner; it is bound when its boundary row exists in the same file and the boundary record digest equals boundary_digest; records chain inside one run when span_seq is consecutive, previous_span_seq and previous_boundary_seq name the prior record and covered_from equals the prior covered_to"
)

type ledgerControlRecord struct {
	Row      ledgerJournalRow `json:"row"`
	Boundary ledgerJournalRow `json:"boundary"`
	Binding  string           `json:"binding"`
}

type ledgerControlEvidence struct {
	Status     string                `json:"status"`
	Reason     *string               `json:"reason"`
	Detail     *string               `json:"detail"`
	RowDigests string                `json:"row_digests"`
	OwnerKey   *string               `json:"owner_key"`
	Truncated  bool                  `json:"truncated"`
	MaxRecords int                   `json:"max_records"`
	Controls   []string              `json:"controls"`
	Records    []ledgerControlRecord `json:"records"`
	Rule       string                `json:"rule"`
}

func newLedgerControlEvidence() *ledgerControlEvidence {
	return &ledgerControlEvidence{
		RowDigests: ledgerJournalRowDigestsNA,
		MaxRecords: ledgerControlMaxRecords,
		Controls:   append([]string(nil), settingsJournalControls...),
		Records:    []ledgerControlRecord{},
		Rule:       ledgerControlRule,
	}
}

func (e *ledgerControlEvidence) unavailable(reason, detail string) *ledgerControlEvidence {
	e.Status = ledgerStatusUnavailable
	e.Reason = ledgerReason(reason)
	if detail != "" {
		e.Detail = ledgerReason(detail)
	}
	return e
}

func ledgerJournalTableGaps(ctx context.Context, q ledgerCtxQueryer, tables []settingsJournalTableSpec, triggers []string) (bool, []string, error) {
	var missing []string
	present := false
	for _, t := range tables {
		cols, ok, err := ledgerTableColumnsCtx(ctx, q, t.name)
		if err != nil {
			return false, nil, err
		}
		if !ok {
			continue
		}
		present = true
		for _, c := range t.columns {
			if _, has := cols[c]; !has {
				missing = append(missing, t.name+"."+c)
			}
		}
	}
	if !present {
		return false, nil, nil
	}
	rows, err := q.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'trigger' AND name LIKE 'settings_journal_%'`)
	if err != nil {
		return true, nil, fmt.Errorf("inspect journal guards: %w", err)
	}
	have := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return true, nil, fmt.Errorf("inspect journal guards: %w", err)
		}
		have[name] = true
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return true, nil, fmt.Errorf("inspect journal guards: %w", err)
	}
	for _, name := range triggers {
		if !have[name] {
			missing = append(missing, "trigger "+name)
		}
	}
	return true, missing, nil
}

func readLedgerControlEvidence(ctx context.Context, q ledgerCtxQueryer, journal *ledgerAdoptedEvidence, budget *ledgerRowBudget) (*ledgerControlEvidence, error) {
	ev := newLedgerControlEvidence()
	present, gaps, err := ledgerJournalTableGaps(ctx, q, settingsJournalControlTables, settingsJournalControlTriggerNames())
	if err != nil {
		return nil, err
	}
	if !present {
		return ev.unavailable(ledgerControlReasonTableAbsent, "the state file holds no control span table; this capture predates control proof"), nil
	}
	if len(gaps) > 0 {
		return ev.unavailable(ledgerControlReasonIncomplete, "missing: "+strings.Join(gaps, ", ")), nil
	}
	if journal == nil || journal.Owner == nil {
		reason, detail := ledgerJournalReasonOwnerUnbound, "no journal owner is bound for this strategy"
		if journal != nil && journal.Reason != nil {
			reason = *journal.Reason
		}
		if journal != nil && journal.Detail != nil {
			detail = *journal.Detail
		}
		return ev.unavailable(reason, detail), nil
	}
	ownerKey, err := ledgerJournalText(journal.Owner.Row, "owner_key")
	if err != nil {
		return nil, err
	}
	ev.OwnerKey = ledgerReason(ownerKey)
	var total int64
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM settings_journal_control_spans WHERE owner_key = ?`, ownerKey).Scan(&total); err != nil {
		return nil, fmt.Errorf("count control spans: %w", err)
	}
	if err := budget.take(1); err != nil {
		return nil, err
	}
	ev.Truncated = total > ledgerControlMaxRecords
	rows, err := readLedgerJournalRows(ctx, q, budget, "settings_journal_control_spans",
		"owner_key = ? AND id > COALESCE((SELECT id FROM settings_journal_control_spans WHERE owner_key = ? ORDER BY id DESC LIMIT 1 OFFSET ?), 0)",
		ownerKey, ownerKey, ledgerControlMaxRecords)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		runID, err := ledgerJournalText(r, "run_id")
		if err != nil {
			return nil, err
		}
		seq, err := ledgerJournalInt(r, "boundary_seq")
		if err != nil {
			return nil, err
		}
		want, err := ledgerJournalText(r, "boundary_digest")
		if err != nil {
			return nil, err
		}
		rec := ledgerControlRecord{Row: r, Binding: ledgerControlBoundaryMissing}
		got, err := readLedgerJournalRows(ctx, q, budget, "settings_journal_boundaries", "owner_key = ? AND run_id = ? AND boundary_seq = ?", ownerKey, runID, seq)
		if err != nil {
			return nil, err
		}
		if len(got) > 1 {
			return nil, fmt.Errorf("journal boundary %s/%d of owner %q is not unique in the read view", runID, seq, ownerKey)
		}
		if len(got) == 1 {
			rec.Boundary = got[0]
			rec.Binding = ledgerControlBound
			if d, _ := got[0]["record_digest"].(string); d != want {
				rec.Binding = ledgerControlBoundaryMismatch
			}
		}
		ev.Records = append(ev.Records, rec)
	}
	ev.RowDigests = ledgerJournalRowDigestsOK
	if len(ev.Records) == 0 {
		return ev.unavailable(ledgerControlReasonNoRecords, "the journal holds no control span for this owner"), nil
	}
	ev.Status = ledgerStatusAvailable
	return ev, nil
}
