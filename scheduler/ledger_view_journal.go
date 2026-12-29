package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
)

const (
	ledgerJournalBindingNone      = "none"
	ledgerJournalBindingPersisted = "persisted_only"
	ledgerJournalBindingCandidate = "candidate_bound"
	ledgerJournalRowDigestsOK     = "verified"
	ledgerJournalRowDigestsNA     = "not_applicable"
)

type ledgerJournalRow map[string]any

type ledgerJournalOwner struct {
	Row     ledgerJournalRow   `json:"row"`
	Retired bool               `json:"retired"`
	Events  []ledgerJournalRow `json:"events"`
}

type ledgerJournalSegment struct {
	RunID            string           `json:"run_id"`
	SegmentStartSeq  int64            `json:"segment_start_seq"`
	Boundaries       int64            `json:"boundaries"`
	MinBoundarySeq   int64            `json:"min_boundary_seq"`
	MaxBoundarySeq   int64            `json:"max_boundary_seq"`
	RevisionSeq      int64            `json:"revision_seq"`
	ProjectionDigest string           `json:"projection_digest"`
	SourceCommit     string           `json:"source_commit"`
	Valid            bool             `json:"valid"`
	InvalidReason    *string          `json:"invalid_reason"`
	First            ledgerJournalRow `json:"first"`
	Last             ledgerJournalRow `json:"last"`
}

type ledgerJournalCutDigest struct {
	Rows   int64  `json:"rows"`
	Digest string `json:"digest"`
}

type ledgerJournalCutCheck struct {
	OwnerKey             string                   `json:"owner_key"`
	RunID                string                   `json:"run_id"`
	BoundarySeq          int64                    `json:"boundary_seq"`
	BoundaryRecordDigest string                   `json:"boundary_record_digest"`
	AnchorCash           float64                  `json:"anchor_cash"`
	AnchorCut            settingsJournalLedgerCut `json:"anchor_cut"`
	Recomputed           *ledgerJournalCutDigest  `json:"recomputed"`
	Match                bool                     `json:"match"`
	Reason               string                   `json:"reason,omitempty"`
	LateRows             []string                 `json:"late_rows"`
	Rule                 string                   `json:"rule"`
}

type ledgerJournalSealBinding struct {
	RunID           string `json:"run_id"`
	BoundarySeq     int64  `json:"boundary_seq"`
	BoundaryAt      string `json:"boundary_at"`
	SegmentStartSeq int64  `json:"segment_start_seq"`
	Generation      int64  `json:"generation"`
	RecordDigest    string `json:"record_digest"`
}

type ledgerJournalOwnerBinding struct {
	JournalRunID    string `json:"journal_run_id"`
	Generation      int64  `json:"generation"`
	AdoptionPending bool   `json:"adoption_pending"`
	OwnerKey        string `json:"owner_key"`
	FileID          string `json:"file_id"`
}

type ledgerAdoptedEvidence struct {
	Status        string                     `json:"status"`
	Reason        *string                    `json:"reason"`
	Detail        *string                    `json:"detail"`
	Binding       string                     `json:"binding"`
	RowDigests    string                     `json:"row_digests"`
	FileID        *string                    `json:"file_id"`
	Pair          ledgerJournalPair          `json:"pair"`
	OwnerBinding  *ledgerJournalOwnerBinding `json:"owner_binding"`
	SealBinding   *ledgerJournalSealBinding  `json:"seal_binding"`
	Owner         *ledgerJournalOwner        `json:"owner"`
	Revisions     []ledgerJournalRow         `json:"revisions"`
	Segments      []ledgerJournalSegment     `json:"segments"`
	Gaps          []ledgerJournalRow         `json:"gaps"`
	CashEvents    []ledgerJournalRow         `json:"cash_events"`
	CutChecks     []ledgerJournalCutCheck    `json:"cut_checks"`
	Trims         []ledgerJournalRow         `json:"trims,omitempty"`
	SegmentRule   string                     `json:"segment_rule"`
	ProjectionKey string                     `json:"projection_rule"`
}

const (
	ledgerJournalSegmentRule = "a segment is valid when its boundaries are consecutive from segment_start_seq, the first has extends_previous=0 and the rest 1, and every boundary names one revision, projection digest and non-empty source commit"
	ledgerJournalTrimRule    = ledgerJournalSegmentRule + "; trims[] lists the ranges that retention removed: boundaries counts the retained rows only, a segment keeps its first boundary for the cash anchor and is covered from next_boundary_seq of its last range, and its ranges must be contiguous from segment_start_seq + 1; an engine chain that a range cuts starts at the first retained span, which names last_boundary_digest"
	ledgerJournalProjection  = "revisions[].projection_json is the stored allowlisted settings projection; projection_digest = sha256(\"go-trader/settings-projection/v<projection_version>\\n\" + projection_json)"
	ledgerJournalCutRule     = "recomputed is the trades-v1 digest of this owner's rows with rowid <= anchor_cut.max_row_id in the export transaction; late_rows are rows with rowid > max_row_id whose parsed timestamp precedes the parsed effective_cutoff"
)

func newLedgerAdoptedEvidence(binding string) *ledgerAdoptedEvidence {
	return &ledgerAdoptedEvidence{
		Binding:       binding,
		RowDigests:    ledgerJournalRowDigestsNA,
		Revisions:     []ledgerJournalRow{},
		Segments:      []ledgerJournalSegment{},
		Gaps:          []ledgerJournalRow{},
		CashEvents:    []ledgerJournalRow{},
		CutChecks:     []ledgerJournalCutCheck{},
		SegmentRule:   ledgerJournalSegmentRule,
		ProjectionKey: ledgerJournalProjection,
	}
}

func (e *ledgerAdoptedEvidence) unavailable(reason, detail string) *ledgerAdoptedEvidence {
	e.Status = ledgerStatusUnavailable
	e.Reason = ledgerReason(reason)
	if detail != "" {
		e.Detail = ledgerReason(detail)
	}
	return e
}

func ledgerJournalSchemaGaps(ctx context.Context, q ledgerCtxQueryer) ([]string, error) {
	var missing []string
	for _, t := range settingsJournalTables {
		cols, ok, err := ledgerTableColumnsCtx(ctx, q, t.name)
		if err != nil {
			return nil, err
		}
		if !ok {
			missing = append(missing, t.name)
			continue
		}
		for _, c := range t.columns {
			if _, has := cols[c]; !has {
				missing = append(missing, t.name+"."+c)
			}
		}
	}
	rows, err := q.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'trigger' AND name LIKE 'settings_journal_%'`)
	if err != nil {
		return nil, fmt.Errorf("inspect journal guards: %w", err)
	}
	have := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return nil, fmt.Errorf("inspect journal guards: %w", err)
		}
		have[name] = true
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, fmt.Errorf("inspect journal guards: %w", err)
	}
	for _, name := range settingsJournalTriggerNames() {
		if !have[name] {
			missing = append(missing, "trigger "+name)
		}
	}
	return missing, nil
}

func ledgerJournalValue(v any) any {
	if b, ok := v.([]byte); ok {
		return string(b)
	}
	return v
}

func readLedgerJournalRows(ctx context.Context, q ledgerCtxQueryer, budget *ledgerRowBudget, table, where string, args ...any) ([]ledgerJournalRow, error) {
	spec, ok := settingsJournalTable(table)
	if !ok {
		return nil, fmt.Errorf("unknown journal table %q", table)
	}
	query := "SELECT " + strings.Join(spec.columns, ", ") + " FROM " + spec.name
	if where != "" {
		query += " WHERE " + where
	}
	query += " ORDER BY rowid"
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", table, err)
	}
	defer rows.Close()
	out := []ledgerJournalRow{}
	for rows.Next() {
		if err := budget.take(1); err != nil {
			return nil, err
		}
		vals := make([]any, len(spec.columns))
		ptrs := make([]any, len(spec.columns))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, fmt.Errorf("scan %s: %w", table, err)
		}
		row := make(ledgerJournalRow, len(spec.columns))
		hashed := make(map[string]interface{}, len(spec.columns))
		for i, c := range spec.columns {
			v := ledgerJournalValue(vals[i])
			row[c] = v
			hashed[c] = v
		}
		stored, _ := row["record_digest"].(string)
		if got := settingsJournalRecordDigest(table, hashed); got != stored {
			return nil, fmt.Errorf("%s row %v holds record digest %q, the stored columns hash to %q; the journal row was altered", table, ledgerJournalRowKey(spec, row), stored, got)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate %s: %w", table, err)
	}
	return out, nil
}

func ledgerJournalRowKey(spec settingsJournalTableSpec, row ledgerJournalRow) string {
	parts := make([]string, 0, len(spec.key))
	for _, k := range spec.key {
		parts = append(parts, fmt.Sprintf("%s=%v", k, row[k]))
	}
	return strings.Join(parts, ",")
}

func ledgerJournalInt(row ledgerJournalRow, key string) (int64, error) {
	v, ok := row[key].(int64)
	if !ok {
		return 0, fmt.Errorf("journal column %s holds %T, want an integer", key, row[key])
	}
	return v, nil
}

func ledgerJournalText(row ledgerJournalRow, key string) (string, error) {
	v, ok := row[key].(string)
	if !ok {
		return "", fmt.Errorf("journal column %s holds %T, want text", key, row[key])
	}
	return v, nil
}

func readLedgerJournalEvidence(ctx context.Context, state ledgerCtxQueryer, src *ledgerJournalSource, role storageRole, ident storageIdentity, req ledgerViewRequest, budget *ledgerRowBudget) (*ledgerAdoptedEvidence, error) {
	inProcess := req.Kind == ledgerSourceInProcess
	cand := req.Candidate
	if inProcess && cand == nil {
		return nil, fmt.Errorf("an in-process ledger read needs a journal candidate")
	}
	binding := ledgerJournalBindingPersisted
	if inProcess {
		binding = ledgerJournalBindingCandidate
	}
	ev := newLedgerAdoptedEvidence(binding)
	ev.Pair = src.pair
	if inProcess {
		if !cand.Token.Running {
			ev.Binding = ledgerJournalBindingNone
			return ev.unavailable(ledgerJournalReasonNotRunning, "no settings journal runs in this process"), nil
		}
		if cand.Token.AdoptionPending {
			return nil, fmt.Errorf("%w: a configuration adoption is pending", errLedgerViewRace)
		}
		if cand.Role != "" && cand.Role != string(role) {
			return nil, fmt.Errorf("%w: the journal binds strategy %q to the %s file, the read uses %s", errLedgerViewOwnership, req.ProcessID, cand.Role, role)
		}
	}
	if inProcess && !cand.FileAvailable && cand.FileCode != "" {
		return ev.unavailable(cand.FileCode, "the running journal cannot use the "+string(role)+" file: "+cand.FileReason), nil
	}
	if src.reason != "" {
		return ev.unavailable(src.reason, src.detail), nil
	}
	q := src.q
	_, present, err := ledgerTableColumnsCtx(ctx, q, "settings_journal_meta")
	if err != nil {
		return nil, err
	}
	if !present {
		if inProcess && cand.FileAvailable {
			return nil, fmt.Errorf("%w: the running journal reports the %s file available, the read view has no journal", errLedgerViewOwnership, role)
		}
		return ev.unavailable(ledgerJournalReasonAbsent, "the state file holds no settings journal"), nil
	}
	gaps, err := ledgerJournalSchemaGaps(ctx, q)
	if err != nil {
		return nil, err
	}
	if len(gaps) > 0 {
		if inProcess && cand.FileAvailable {
			return nil, fmt.Errorf("%w: the running journal reports the %s file available, the read view lacks %s", errLedgerViewOwnership, role, strings.Join(gaps, ", "))
		}
		return ev.unavailable(ledgerJournalReasonIncomplete, "missing: "+strings.Join(gaps, ", ")), nil
	}
	var fileID string
	switch err := q.QueryRowContext(ctx, `SELECT value FROM settings_journal_meta WHERE key = 'file_id'`).Scan(&fileID); {
	case err == sql.ErrNoRows:
		return ev.unavailable(ledgerJournalReasonIncomplete, "the journal records no file identity"), nil
	case err != nil:
		return nil, fmt.Errorf("read the journal file identity: %w", err)
	}
	if err := budget.take(1); err != nil {
		return nil, err
	}
	ev.FileID = ledgerReason(fileID)
	if inProcess {
		if !cand.FileAvailable {
			return ev.unavailable(ledgerJournalReasonNotRunning, "the running journal cannot use the "+string(role)+" file: "+cand.FileReason), nil
		}
		if cand.FileID != fileID {
			return nil, fmt.Errorf("%w: the running journal binds file %q, the read view holds %q", errLedgerViewOwnership, cand.FileID, fileID)
		}
	}
	owners, err := readLedgerJournalRows(ctx, q, budget, "settings_journal_owners", "file_id = ? AND storage_strategy_id = ?", fileID, ident.StorageID)
	if err != nil {
		return nil, err
	}
	var owner ledgerJournalRow
	var ownerInc int64
	for _, o := range owners {
		inc, err := ledgerJournalInt(o, "incarnation")
		if err != nil {
			return nil, err
		}
		if owner == nil || inc > ownerInc {
			owner, ownerInc = o, inc
		}
	}
	if inProcess && cand.Unavailable == ledgerJournalReasonOwnerUnbound {
		return ev.unavailable(ledgerJournalReasonOwnerUnbound, "the running journal has not bound an owner for this strategy"), nil
	}
	if owner == nil {
		if inProcess {
			return nil, fmt.Errorf("%w: the running journal binds owner %q, the read view has no owner for %q", errLedgerViewOwnership, cand.Token.OwnerKey, ident.StorageID)
		}
		return ev.unavailable(ledgerJournalReasonOwnerUnbound, "no journal owner exists for this stored strategy"), nil
	}
	ownerKey, err := ledgerJournalText(owner, "owner_key")
	if err != nil {
		return nil, err
	}
	ownerPart, err := ledgerJournalText(owner, "partition")
	if err != nil {
		return nil, err
	}
	events, err := readLedgerJournalRows(ctx, q, budget, "settings_journal_owner_events", "owner_key = ?", ownerKey)
	if err != nil {
		return nil, err
	}
	retired := false
	for _, e := range events {
		if e["event"] == "retired" {
			retired = true
		}
	}
	if inProcess {
		switch {
		case ownerKey != cand.Token.OwnerKey:
			return nil, fmt.Errorf("%w: the running journal binds owner %q, the latest incarnation in the read view is %q", errLedgerViewOwnership, cand.Token.OwnerKey, ownerKey)
		case ownerPart != req.Partition.String():
			return nil, fmt.Errorf("%w: journal owner %q belongs to partition %s, not %s", errLedgerViewOwnership, ownerKey, ownerPart, req.Partition.String())
		case retired:
			return nil, fmt.Errorf("%w: journal owner %q is retired in the read view", errLedgerViewOwnership, ownerKey)
		}
		ev.OwnerBinding = &ledgerJournalOwnerBinding{JournalRunID: cand.Token.RunID, Generation: cand.Token.Generation, AdoptionPending: cand.Token.AdoptionPending, OwnerKey: ownerKey, FileID: fileID}
	} else if ownerPart != req.Partition.String() {
		return ev.unavailable(ledgerJournalReasonOwnerUnbound, fmt.Sprintf("the latest journal owner %q belongs to partition %s", ownerKey, ownerPart)), nil
	}
	ev.Owner = &ledgerJournalOwner{Row: owner, Retired: retired, Events: events}
	if inProcess && cand.LastSealed != nil {
		seal := cand.LastSealed
		rows, err := readLedgerJournalRows(ctx, q, budget, "settings_journal_boundaries", "owner_key = ? AND run_id = ? AND boundary_seq = ?", ownerKey, seal.RunID, seal.BoundarySeq)
		if err != nil {
			return nil, err
		}
		if len(rows) != 1 {
			return nil, fmt.Errorf("%w: boundary %s/%d of owner %q is not in the read view", errLedgerViewStaleSeal, seal.RunID, seal.BoundarySeq, ownerKey)
		}
		b := rows[0]
		gen, _ := b["generation"].(int64)
		start, _ := b["segment_start_seq"].(int64)
		at, _ := b["boundary_at"].(string)
		digest, _ := b["record_digest"].(string)
		if gen != seal.Generation || start != seal.SegmentStartSeq || at != seal.BoundaryAt || digest != seal.RecordDigest {
			return nil, fmt.Errorf("%w: boundary %s/%d of owner %q differs from the seal the running journal published", errLedgerViewStaleSeal, seal.RunID, seal.BoundarySeq, ownerKey)
		}
		ev.SealBinding = &ledgerJournalSealBinding{RunID: seal.RunID, BoundarySeq: seal.BoundarySeq, BoundaryAt: seal.BoundaryAt, SegmentStartSeq: seal.SegmentStartSeq, Generation: seal.Generation, RecordDigest: seal.RecordDigest}
	}
	if ev.Revisions, err = readLedgerJournalRows(ctx, q, budget, "settings_journal_revisions", "owner_key = ?", ownerKey); err != nil {
		return nil, err
	}
	if ev.Gaps, err = readLedgerJournalRows(ctx, q, budget, "settings_journal_gaps", "owner_key = ?", ownerKey); err != nil {
		return nil, err
	}
	if ev.CashEvents, err = readLedgerJournalRows(ctx, q, budget, "settings_journal_cash_events", "owner_key = ?", ownerKey); err != nil {
		return nil, err
	}
	trimmed, gaps, err := ledgerJournalTableGaps(ctx, q, settingsJournalTrimTables, settingsJournalTrimTriggerNames())
	if err != nil {
		return nil, err
	}
	if len(gaps) > 0 {
		return ev.unavailable(ledgerJournalReasonIncomplete, "missing: "+strings.Join(gaps, ", ")), nil
	}
	if trimmed {
		if ev.Trims, err = readLedgerJournalRows(ctx, q, budget, "settings_journal_trims", "owner_key = ?", ownerKey); err != nil {
			return nil, err
		}
	}
	if len(ev.Trims) > 0 {
		ev.SegmentRule = ledgerJournalTrimRule
	}
	if ev.Segments, err = readLedgerJournalSegments(ctx, q, budget, ownerKey, ev.Trims); err != nil {
		return nil, err
	}
	if ev.CutChecks, err = readLedgerJournalCutChecks(ctx, state, budget, role, ident.StorageID, ownerKey, ev.Segments, req.Kind == ledgerSourceCapture); err != nil {
		return nil, err
	}
	ev.RowDigests = ledgerJournalRowDigestsOK
	if inProcess && cand.LastSealed == nil && len(ev.Segments) > 0 {
		return nil, fmt.Errorf("%w: the running journal published no seal for owner %q, the read view holds %d sealed segments", errLedgerViewStaleSeal, ownerKey, len(ev.Segments))
	}
	if len(ev.Segments) == 0 {
		return ev.unavailable(ledgerJournalReasonNoSeal, "the journal holds no sealed boundary for this owner"), nil
	}
	ev.Status = ledgerStatusAvailable
	return ev, nil
}

const ledgerJournalTrimmed = ` AND NOT EXISTS (SELECT 1 FROM settings_journal_trims t WHERE t.owner_key = b.owner_key AND t.run_id = b.run_id AND t.last_boundary_seq >= b.boundary_seq AND t.first_boundary_seq <= b.boundary_seq)`

func ledgerJournalRemovedRange(ctx context.Context, q ledgerCtxQueryer, budget *ledgerRowBudget, ownerKey string, s ledgerJournalSegment, trims []ledgerJournalRow) (string, error) {
	const hole, unproven = "boundary_sequence_not_consecutive", "removed_range_not_proven"
	removed := s.SegmentStartSeq
	var newest ledgerJournalRow
	for _, t := range trims {
		first, _ := t["first_boundary_seq"].(int64)
		if t["run_id"] != s.RunID || t["segment_start_seq"] != s.SegmentStartSeq || first == s.SegmentStartSeq {
			continue
		}
		if first != removed+1 {
			return hole, nil
		}
		removed, _ = t["last_boundary_seq"].(int64)
		newest = t
	}
	if newest == nil {
		if s.Boundaries != s.MaxBoundarySeq-s.MinBoundarySeq+1 {
			return hole, nil
		}
		return "", nil
	}
	if s.MaxBoundarySeq == s.SegmentStartSeq {
		return "", nil
	}
	next, err := readLedgerJournalRows(ctx, q, budget, "settings_journal_boundaries", "owner_key = ? AND run_id = ? AND boundary_seq = ?", ownerKey, s.RunID, removed+1)
	if err != nil {
		return "", err
	}
	if len(next) != 1 || newest["next_boundary_seq"] != removed+1 || next[0]["segment_start_seq"] != s.SegmentStartSeq ||
		next[0]["boundary_at"] != newest["next_boundary_at"] || next[0]["record_digest"] != newest["next_boundary_digest"] {
		return unproven, nil
	}
	if s.Boundaries != s.MaxBoundarySeq-removed+1 {
		return hole, nil
	}
	return "", nil
}

func readLedgerJournalSegments(ctx context.Context, q ledgerCtxQueryer, budget *ledgerRowBudget, ownerKey string, trims []ledgerJournalRow) ([]ledgerJournalSegment, error) {
	kept := ""
	if len(trims) > 0 {
		kept = ledgerJournalTrimmed
	}
	rows, err := q.QueryContext(ctx, `SELECT run_id, segment_start_seq, COUNT(*), MIN(boundary_seq), MAX(boundary_seq),
		MIN(revision_seq), MAX(revision_seq), MIN(projection_digest), MAX(projection_digest), MIN(source_commit), MAX(source_commit),
		SUM(CASE WHEN boundary_seq = segment_start_seq AND extends_previous = 0 THEN 1 ELSE 0 END),
		SUM(CASE WHEN boundary_seq <> segment_start_seq AND extends_previous = 1 THEN 1 ELSE 0 END),
		MIN(id)
		FROM settings_journal_boundaries b WHERE owner_key = ?`+kept+` GROUP BY run_id, segment_start_seq ORDER BY MIN(id)`, ownerKey)
	if err != nil {
		return nil, fmt.Errorf("group journal boundaries: %w", err)
	}
	segs := []ledgerJournalSegment{}
	for rows.Next() {
		if err := budget.take(1); err != nil {
			rows.Close()
			return nil, err
		}
		var s ledgerJournalSegment
		var minRev, maxRev, starts, conts, firstID int64
		var minDigest, maxDigest, minSource, maxSource string
		if err := rows.Scan(&s.RunID, &s.SegmentStartSeq, &s.Boundaries, &s.MinBoundarySeq, &s.MaxBoundarySeq, &minRev, &maxRev,
			&minDigest, &maxDigest, &minSource, &maxSource, &starts, &conts, &firstID); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan journal segment: %w", err)
		}
		s.RevisionSeq, s.ProjectionDigest, s.SourceCommit = minRev, minDigest, minSource
		var why string
		switch {
		case len(trims) == 0 && s.Boundaries != s.MaxBoundarySeq-s.MinBoundarySeq+1:
			why = "boundary_sequence_not_consecutive"
		case s.MinBoundarySeq != s.SegmentStartSeq:
			why = "first_boundary_is_not_the_segment_start"
		case starts != 1 || conts != s.Boundaries-1:
			why = "extends_previous_flags_inconsistent"
		case minRev != maxRev:
			why = "revision_changes_inside_segment"
		case minDigest != maxDigest:
			why = "projection_digest_changes_inside_segment"
		case minSource != maxSource || minSource == "":
			why = "source_commit_unknown_or_changing"
		}
		s.Valid = why == ""
		if !s.Valid {
			s.InvalidReason = ledgerReason(why)
		}
		segs = append(segs, s)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, fmt.Errorf("iterate journal segments: %w", err)
	}
	for i := range segs {
		s := &segs[i]
		if s.Valid && len(trims) > 0 {
			why, err := ledgerJournalRemovedRange(ctx, q, budget, ownerKey, *s, trims)
			if err != nil {
				return nil, err
			}
			if why != "" {
				s.Valid, s.InvalidReason = false, ledgerReason(why)
			}
		}
		for _, end := range []struct {
			seq int64
			dst *ledgerJournalRow
		}{{s.MinBoundarySeq, &s.First}, {s.MaxBoundarySeq, &s.Last}} {
			got, err := readLedgerJournalRows(ctx, q, budget, "settings_journal_boundaries", "owner_key = ? AND run_id = ? AND boundary_seq = ?", ownerKey, s.RunID, end.seq)
			if err != nil {
				return nil, err
			}
			if len(got) != 1 {
				return nil, fmt.Errorf("journal boundary %s/%d of owner %q is not unique in the read view", s.RunID, end.seq, ownerKey)
			}
			*end.dst = got[0]
		}
	}
	return segs, nil
}

type ledgerJournalAnchorRef struct {
	seg    *ledgerJournalSegment
	anchor settingsJournalCashAnchor
	cutoff int64
}

func readLedgerJournalCutChecks(ctx context.Context, q ledgerCtxQueryer, budget *ledgerRowBudget, role storageRole, storageID, ownerKey string, segs []ledgerJournalSegment, capture bool) ([]ledgerJournalCutCheck, error) {
	var refs []ledgerJournalAnchorRef
	for i := range segs {
		s := &segs[i]
		if !s.Valid {
			continue
		}
		raw, err := ledgerJournalText(s.First, "cash_anchor")
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(raw) == "" {
			continue
		}
		var a settingsJournalCashAnchor
		if err := json.Unmarshal([]byte(raw), &a); err != nil {
			return nil, fmt.Errorf("journal boundary %s/%d holds an unreadable cash anchor: %v", s.RunID, s.MinBoundarySeq, err)
		}
		if a.Status != settingsJournalAnchorProven || a.Cash == nil || a.Ledger == nil {
			continue
		}
		cutoff, err := parseLedgerTimestamp(a.Ledger.EffectiveCutoff)
		if err != nil {
			return nil, fmt.Errorf("journal boundary %s/%d anchor cutoff %q: %v", s.RunID, s.MinBoundarySeq, a.Ledger.EffectiveCutoff, err)
		}
		refs = append(refs, ledgerJournalAnchorRef{seg: s, anchor: a, cutoff: cutoff.UnixNano()})
	}
	out := []ledgerJournalCutCheck{}
	if len(refs) == 0 {
		return out, nil
	}
	stopSet := map[int64]bool{}
	for _, r := range refs {
		stopSet[r.anchor.Ledger.MaxRowID] = true
	}
	stops := make([]int64, 0, len(stopSet))
	for s := range stopSet {
		stops = append(stops, s)
	}
	sort.Slice(stops, func(i, j int) bool { return stops[i] < stops[j] })
	late := make([][]string, len(refs))
	scan, err := settingsJournalScanLedger(ctx, q, storageID, stops, func(id int64, ts string) error {
		if err := budget.take(1); err != nil {
			return err
		}
		t, err := parseLedgerTimestamp(ts)
		if err != nil {
			return fmt.Errorf("trades row %d has an invalid timestamp %q: %v", id, ts, err)
		}
		for i, r := range refs {
			if id > r.anchor.Ledger.MaxRowID && t.UnixNano() < r.cutoff {
				late[i] = append(late[i], string(role)+"/trades/"+ledgerRowIDText(id))
			}
		}
		return nil
	})
	if err != nil && !(capture && errors.Is(err, errSettingsJournalLedgerTooLarge)) {
		return nil, &settingsJournalStateReadError{fmt.Errorf("recompute journal ledger cuts: %w", err)}
	}
	points := make(map[int64]settingsJournalCutPoint, len(stops))
	if scan != nil {
		for _, p := range scan.Points {
			points[p.StopRowID] = p
		}
	}
	for i, r := range refs {
		digest, _ := r.seg.First["record_digest"].(string)
		check := ledgerJournalCutCheck{
			OwnerKey: ownerKey, RunID: r.seg.RunID, BoundarySeq: r.seg.MinBoundarySeq, BoundaryRecordDigest: digest,
			AnchorCash: *r.anchor.Cash, AnchorCut: *r.anchor.Ledger, LateRows: []string{}, Rule: ledgerJournalCutRule,
		}
		if err != nil {
			check.Reason = "ledger_too_large"
		} else {
			p := points[r.anchor.Ledger.MaxRowID]
			check.Recomputed = &ledgerJournalCutDigest{Rows: p.Rows, Digest: p.Digest}
			check.Match = p.Digest == r.anchor.Ledger.Digest && p.Rows == r.anchor.Ledger.Rows
			if late[i] != nil {
				check.LateRows = late[i]
			}
		}
		out = append(out, check)
	}
	return out, nil
}
