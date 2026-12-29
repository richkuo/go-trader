package main

import (
	"encoding/json"
	"net/http"
	"strconv"
)

type settingsJournalSegmentRecord struct {
	RunID        string `json:"run_id"`
	StartSeq     int64  `json:"start_boundary_seq"`
	StartAt      string `json:"start_at"`
	EndSeq       int64  `json:"last_boundary_seq"`
	EndAt        string `json:"end_at_exclusive"`
	Boundaries   int    `json:"boundaries"`
	RevisionSeq  int64  `json:"revision_seq"`
	Anchor       string `json:"cash_anchor"`
	AnchorReason string `json:"cash_anchor_reason,omitempty"`
	Partial      bool   `json:"partial,omitempty"`
}

type settingsJournalDerivedGap struct {
	AfterRunID       string `json:"after_run_id"`
	AfterBoundarySeq int64  `json:"after_boundary_seq"`
	AfterAt          string `json:"after_at"`
	BeforeRunID      string `json:"before_run_id,omitempty"`
	BeforeAt         string `json:"before_at,omitempty"`
	Reason           string `json:"reason"`
	Cause            string `json:"cause,omitempty"`
}

type settingsJournalHistory struct {
	StrategyID string                         `json:"strategy_id"`
	OwnerKey   string                         `json:"owner_key"`
	StateFile  string                         `json:"state_file"`
	Segments   []settingsJournalSegmentRecord `json:"segments"`
	Gaps       []settingsJournalDerivedGap    `json:"gaps"`
	GapRows    []settingsJournalGapRow        `json:"gap_rows"`
	Truncated  bool                           `json:"truncated"`
	Pruned     string                         `json:"pruned_through,omitempty"`
}

func settingsAnchorStatus(raw string) (string, string) {
	if raw == "" {
		return settingsJournalAnchorUnknown, "anchor row missing"
	}
	var a settingsJournalCashAnchor
	if err := json.Unmarshal([]byte(raw), &a); err != nil {
		return settingsJournalAnchorUnknown, "anchor unreadable"
	}
	return a.Status, a.Reason
}

func deriveSettingsJournalHistory(newestFirst []settingsJournalBoundaryRow, gapRows []settingsJournalGapRow, cuts map[[2]string]bool) ([]settingsJournalSegmentRecord, []settingsJournalDerivedGap) {
	var segs []settingsJournalSegmentRecord
	for i := len(newestFirst) - 1; i >= 0; i-- {
		b := newestFirst[i]
		if len(segs) == 0 || !b.Extends || segs[len(segs)-1].RunID != b.RunID || segs[len(segs)-1].EndSeq+1 != b.BoundarySeq {
			seg := settingsJournalSegmentRecord{RunID: b.RunID, StartSeq: b.SegmentStartSeq, StartAt: b.BoundaryAt, EndSeq: b.BoundarySeq, EndAt: b.BoundaryAt, Boundaries: 1, RevisionSeq: b.RevisionSeq}
			if b.Extends {
				seg.Partial = true
				seg.Anchor = settingsJournalAnchorUnknown
				seg.AnchorReason = "segment start is older than this read"
			} else {
				seg.Anchor, seg.AnchorReason = settingsAnchorStatus(b.CashAnchor)
			}
			segs = append(segs, seg)
			continue
		}
		last := &segs[len(segs)-1]
		last.EndSeq = b.BoundarySeq
		last.EndAt = b.BoundaryAt
		last.Boundaries++
	}
	var gaps []settingsJournalDerivedGap
	for i := 0; i+1 < len(segs); i++ {
		cur, next := segs[i], segs[i+1]
		g := settingsJournalDerivedGap{AfterRunID: cur.RunID, AfterBoundarySeq: cur.EndSeq, AfterAt: cur.EndAt, BeforeRunID: next.RunID, BeforeAt: next.StartAt}
		for j := len(gapRows) - 1; j >= 0; j-- {
			if gapRows[j].RunID == cur.RunID && gapRows[j].LastBoundarySeq == cur.EndSeq {
				g.Reason = gapRows[j].Reason
				break
			}
		}
		if cur.RunID != next.RunID {
			if g.Reason == "" {
				g.Cause = settingsJournalCauseUnknown
			} else {
				g.Cause = g.Reason
			}
			g.Reason = settingsJournalGapRestart
		} else if g.Reason == "" && cuts[[2]string{next.RunID, next.StartAt}] {
			g.Reason = settingsGapRetentionPruned
		} else if g.Reason == "" {
			g.Reason = settingsJournalCauseUnknown
		}
		gaps = append(gaps, g)
	}
	return segs, gaps
}

func (j *settingsJournal) history(id string, limit int) (*settingsJournalHistory, int, string) {
	if j == nil {
		return nil, http.StatusNotFound, "settings journal is not running"
	}
	v := j.strategyView(id)
	if v == nil || v.OwnerKey == "" {
		reason := "strategy has no bound journal owner"
		if v != nil && v.Unavailable != "" {
			reason = v.Unavailable
		}
		return nil, http.StatusConflict, reason
	}
	jf := j.files[storageRole(v.Role)]
	if !jf.isAvailable() {
		return nil, http.StatusServiceUnavailable, jf.unavailableReason()
	}
	rows, err := jf.recentBoundaries(v.OwnerKey, limit)
	if err != nil {
		return nil, http.StatusServiceUnavailable, "journal read failed: " + err.Error()
	}
	gapRows, err := jf.recentGaps(v.OwnerKey, limit)
	if err != nil {
		return nil, http.StatusServiceUnavailable, "journal read failed: " + err.Error()
	}
	pruned, err := jf.prunedThrough(v.OwnerKey)
	if err != nil {
		return nil, http.StatusServiceUnavailable, "journal read failed: " + err.Error()
	}
	cuts, err := jf.trimCuts(v.OwnerKey)
	if err != nil {
		return nil, http.StatusServiceUnavailable, "journal read failed: " + err.Error()
	}
	segs, gaps := deriveSettingsJournalHistory(rows, gapRows, cuts)
	out := &settingsJournalHistory{StrategyID: id, OwnerKey: v.OwnerKey, StateFile: v.Role, Segments: segs, Gaps: gaps, GapRows: gapRows, Truncated: len(rows) >= limit, Pruned: pruned}
	if out.Segments == nil {
		out.Segments = []settingsJournalSegmentRecord{}
	}
	if out.Gaps == nil {
		out.Gaps = []settingsJournalDerivedGap{}
	}
	if out.GapRows == nil {
		out.GapRows = []settingsJournalGapRow{}
	}
	return out, http.StatusOK, ""
}

func (ss *StatusServer) handleSettingsJournal(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if !statusBearerAuthorized(r, ss.statusToken) {
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte(`{"error":"unauthorized"}`))
		return
	}
	id := r.URL.Query().Get("strategy")
	if id == "" {
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"strategy is required"}`))
		return
	}
	limit := 50
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"error":"limit must be a positive integer"}`))
			return
		}
		if n > settingsJournalMaxReadRows {
			n = settingsJournalMaxReadRows
		}
		limit = n
	}
	if _, ok := ss.strategyConfig(id); !ok {
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte(`{"error":"unknown strategy"}`))
		return
	}
	hist, code, reason := ss.settingsJournal.history(id, limit)
	if hist == nil {
		w.WriteHeader(code)
		json.NewEncoder(w).Encode(map[string]string{"error": reason})
		return
	}
	json.NewEncoder(w).Encode(hist)
}
