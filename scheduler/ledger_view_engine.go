package main

import (
	"context"
	"fmt"
	"strings"
)

const (
	ledgerEngineReasonTableAbsent = "engine_table_absent"
	ledgerEngineReasonIncomplete  = "engine_table_incomplete"
	ledgerEngineReasonNoRecords   = "no_engine_records"
	ledgerEngineMaxChanges        = 5000
	ledgerEngineRule              = "one engine span is written with each sealed boundary, in the same transaction; it covers the accepted strategy evaluations from covered_from to covered_to (its boundary time), a decision to hold included; changes[] lists the first engine and each later change with its decision time; a chain is valid when its boundaries are consecutive from chain_start_seq, each span is complete and bound to its boundary record digest, and covered_from, engine_from, previous_boundary_digest and changes_total continue the span before it; a save failure, a lost journal entry or a restart starts a new chain; when the owner has more than max_changes spans with a change, changes[] keeps the newest and truncated is true"
)

type ledgerEngineRecord struct {
	Row      ledgerJournalRow `json:"row"`
	Boundary ledgerJournalRow `json:"boundary"`
}

type ledgerEngineChain struct {
	RunID          string             `json:"run_id"`
	ChainStartSeq  int64              `json:"chain_start_seq"`
	Boundaries     int64              `json:"boundaries"`
	MinBoundarySeq int64              `json:"min_boundary_seq"`
	MaxBoundarySeq int64              `json:"max_boundary_seq"`
	Changes        int64              `json:"changes"`
	Valid          bool               `json:"valid"`
	InvalidReason  *string            `json:"invalid_reason"`
	First          ledgerEngineRecord `json:"first"`
	Last           ledgerEngineRecord `json:"last"`
}

type ledgerEngineEvidence struct {
	Status     string               `json:"status"`
	Reason     *string              `json:"reason"`
	Detail     *string              `json:"detail"`
	RowDigests string               `json:"row_digests"`
	OwnerKey   *string              `json:"owner_key"`
	Truncated  bool                 `json:"truncated"`
	MaxChanges int                  `json:"max_changes"`
	Chains     []ledgerEngineChain  `json:"chains"`
	Changes    []ledgerEngineRecord `json:"changes"`
	Rule       string               `json:"rule"`
}

func newLedgerEngineEvidence() *ledgerEngineEvidence {
	return &ledgerEngineEvidence{
		RowDigests: ledgerJournalRowDigestsNA,
		MaxChanges: ledgerEngineMaxChanges,
		Chains:     []ledgerEngineChain{},
		Changes:    []ledgerEngineRecord{},
		Rule:       ledgerEngineRule,
	}
}

func (e *ledgerEngineEvidence) unavailable(reason, detail string) *ledgerEngineEvidence {
	e.Status = ledgerStatusUnavailable
	e.Reason = ledgerReason(reason)
	if detail != "" {
		e.Detail = ledgerReason(detail)
	}
	return e
}

const (
	ledgerEngineCuts = `SELECT run_id, MAX(last_boundary_seq) AS cut, last_boundary_at, last_boundary_digest, next_boundary_seq
	FROM settings_journal_trims WHERE owner_key = ?1 GROUP BY run_id`
	ledgerEngineNoCuts     = `SELECT NULL AS run_id, NULL AS cut, NULL AS last_boundary_at, NULL AS last_boundary_digest, NULL AS next_boundary_seq WHERE ?1 IS NULL`
	ledgerEngineChainQuery = ` ), spans AS (
	SELECT e.id, e.run_id, e.chain_start_seq, e.boundary_seq, e.change_count, e.partition, e.status, c.cut,
		CASE WHEN b.record_digest = e.boundary_digest AND b.boundary_at = e.covered_to THEN 1 ELSE 0 END AS bound,
		CASE WHEN e.boundary_seq = e.chain_start_seq THEN
			CASE WHEN e.previous_boundary_digest = '' AND e.changes_total = e.change_count THEN 1 ELSE 0 END
		WHEN e.chain_start_seq <= c.cut AND e.boundary_seq = c.next_boundary_seq THEN
			CASE WHEN e.covered_from = c.last_boundary_at AND e.previous_boundary_digest = c.last_boundary_digest
				AND e.changes_total >= e.change_count THEN 1 ELSE 0 END
		ELSE
			CASE WHEN e.span_seq = LAG(e.span_seq) OVER chain + 1
				AND e.covered_from = LAG(e.covered_to) OVER chain
				AND e.engine_from = LAG(e.engine_to) OVER chain
				AND e.previous_boundary_digest = LAG(e.boundary_digest) OVER chain
				AND e.changes_total = LAG(e.changes_total) OVER chain + e.change_count THEN 1 ELSE 0 END
		END AS linked
	FROM settings_journal_engine_spans e
	LEFT JOIN settings_journal_boundaries b ON b.owner_key = e.owner_key AND b.run_id = e.run_id AND b.boundary_seq = e.boundary_seq
	LEFT JOIN cuts c ON c.run_id = e.run_id
	WHERE e.owner_key = ?1 AND e.boundary_seq > COALESCE(c.cut, 0)
	WINDOW chain AS (PARTITION BY e.run_id, e.chain_start_seq ORDER BY e.boundary_seq)
)
SELECT run_id, chain_start_seq, COUNT(*), MIN(boundary_seq), MAX(boundary_seq), SUM(change_count), SUM(bound), SUM(linked),
	SUM(CASE WHEN status = '` + engineSpanComplete + `' THEN 1 ELSE 0 END), SUM(CASE WHEN partition = ?2 THEN 1 ELSE 0 END), COALESCE(MAX(cut), 0)
FROM spans GROUP BY run_id, chain_start_seq ORDER BY MIN(id)`
	ledgerEngineKept = ` AND boundary_seq > COALESCE((SELECT MAX(t.last_boundary_seq) FROM settings_journal_trims t
	WHERE t.owner_key = settings_journal_engine_spans.owner_key AND t.run_id = settings_journal_engine_spans.run_id), 0)`
)

func readLedgerEngineEvidence(ctx context.Context, q ledgerCtxQueryer, journal *ledgerAdoptedEvidence, budget *ledgerRowBudget) (*ledgerEngineEvidence, error) {
	ev := newLedgerEngineEvidence()
	present, gaps, err := ledgerJournalTableGaps(ctx, q, settingsJournalEngineTables, settingsJournalEngineTriggerNames())
	if err != nil {
		return nil, err
	}
	if !present {
		return ev.unavailable(ledgerEngineReasonTableAbsent, "the state file holds no engine span table; no scheduler with an engine history has run on this file"), nil
	}
	if len(gaps) > 0 {
		return ev.unavailable(ledgerEngineReasonIncomplete, "missing: "+strings.Join(gaps, ", ")), nil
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
	partition, err := ledgerJournalText(journal.Owner.Row, "partition")
	if err != nil {
		return nil, err
	}
	ev.OwnerKey = ledgerReason(ownerKey)
	if ev.Chains, err = readLedgerEngineChains(ctx, q, budget, ownerKey, partition, len(journal.Trims) > 0); err != nil {
		return nil, err
	}
	kept := ""
	if len(journal.Trims) > 0 {
		kept = ledgerEngineKept
	}
	var total int64
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM settings_journal_engine_spans WHERE owner_key = ? AND change_count > 0`+kept, ownerKey).Scan(&total); err != nil {
		return nil, fmt.Errorf("count engine changes: %w", err)
	}
	ev.Truncated = total > ledgerEngineMaxChanges
	changed, err := readLedgerJournalRows(ctx, q, budget, "settings_journal_engine_spans",
		"owner_key = ? AND change_count > 0"+kept+" AND id > COALESCE((SELECT id FROM settings_journal_engine_spans WHERE owner_key = ? AND change_count > 0"+kept+" ORDER BY id DESC LIMIT 1 OFFSET ?), 0)",
		ownerKey, ownerKey, ledgerEngineMaxChanges)
	if err != nil {
		return nil, err
	}
	for _, r := range changed {
		rec, err := ledgerEngineBind(ctx, q, budget, ownerKey, r)
		if err != nil {
			return nil, err
		}
		ev.Changes = append(ev.Changes, rec)
	}
	ev.RowDigests = ledgerJournalRowDigestsOK
	if len(ev.Chains) == 0 {
		return ev.unavailable(ledgerEngineReasonNoRecords, "the journal holds no engine span for this owner"), nil
	}
	ev.Status = ledgerStatusAvailable
	return ev, nil
}

func ledgerEngineBind(ctx context.Context, q ledgerCtxQueryer, budget *ledgerRowBudget, ownerKey string, row ledgerJournalRow) (ledgerEngineRecord, error) {
	rec := ledgerEngineRecord{Row: row}
	got, err := readLedgerJournalRows(ctx, q, budget, "settings_journal_boundaries", "owner_key = ? AND run_id = ? AND boundary_seq = ?", ownerKey, row["run_id"], row["boundary_seq"])
	if err != nil {
		return rec, err
	}
	if len(got) > 1 {
		return rec, fmt.Errorf("journal boundary %v/%v of owner %q is not unique in the read view", row["run_id"], row["boundary_seq"], ownerKey)
	}
	if len(got) == 1 {
		rec.Boundary = got[0]
	}
	return rec, nil
}

func readLedgerEngineChains(ctx context.Context, q ledgerCtxQueryer, budget *ledgerRowBudget, ownerKey, partition string, trimmed bool) ([]ledgerEngineChain, error) {
	cuts := ledgerEngineNoCuts
	if trimmed {
		cuts = ledgerEngineCuts
	}
	rows, err := q.QueryContext(ctx, "WITH cuts AS ("+cuts+ledgerEngineChainQuery, ownerKey, partition)
	if err != nil {
		return nil, fmt.Errorf("group engine spans: %w", err)
	}
	defer rows.Close()
	chains := []ledgerEngineChain{}
	for rows.Next() {
		if err := budget.take(1); err != nil {
			return nil, err
		}
		var c ledgerEngineChain
		var bound, linked, complete, owned, cut int64
		if err := rows.Scan(&c.RunID, &c.ChainStartSeq, &c.Boundaries, &c.MinBoundarySeq, &c.MaxBoundarySeq, &c.Changes, &bound, &linked, &complete, &owned, &cut); err != nil {
			return nil, fmt.Errorf("scan engine chain: %w", err)
		}
		why := ""
		switch {
		case c.MinBoundarySeq != c.ChainStartSeq && (c.ChainStartSeq > cut || c.MinBoundarySeq != cut+1):
			why = "first_span_is_not_the_chain_start"
		case c.Boundaries != c.MaxBoundarySeq-c.MinBoundarySeq+1:
			why = "engine_span_sequence_not_consecutive"
		case bound != c.Boundaries:
			why = "engine_span_not_bound_to_its_boundary"
		case owned != c.Boundaries:
			why = "engine_span_of_another_partition"
		case linked != c.Boundaries:
			why = "engine_span_chain_broken"
		case complete != c.Boundaries:
			why = "engine_span_incomplete"
		}
		c.Valid = why == ""
		if !c.Valid {
			c.InvalidReason = ledgerReason(why)
		}
		chains = append(chains, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate engine chains: %w", err)
	}
	rows.Close()
	for i := range chains {
		c := &chains[i]
		for _, end := range []struct {
			seq int64
			dst *ledgerEngineRecord
		}{{c.MinBoundarySeq, &c.First}, {c.MaxBoundarySeq, &c.Last}} {
			got, err := readLedgerJournalRows(ctx, q, budget, "settings_journal_engine_spans", "owner_key = ? AND run_id = ? AND boundary_seq = ?", ownerKey, c.RunID, end.seq)
			if err != nil {
				return nil, err
			}
			if len(got) != 1 {
				return nil, fmt.Errorf("engine span %s/%d of owner %q is not unique in the read view", c.RunID, end.seq, ownerKey)
			}
			if *end.dst, err = ledgerEngineBind(ctx, q, budget, ownerKey, got[0]); err != nil {
				return nil, err
			}
		}
	}
	return chains, nil
}
