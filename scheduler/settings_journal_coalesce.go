package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"
)

var settingsJournalCoalesceInterval = time.Hour

const (
	settingsJournalFlushBatchOwners = 64
	settingsJournalSyncTimeout      = 5 * time.Second
)

var errSettingsJournalSync = errors.New("the settings journal did not write its pending boundary")

type settingsJournalLinks struct {
	controlSpan     int64
	controlInput    int64
	controlBoundary int64
	controlHash     string
	engine          settingsJournalEngineTail
}

type settingsJournalHeld struct {
	at          time.Time
	cycle       int64
	generation  int64
	bookCash    float64
	starts      bool
	receipt     settingsJournalSaveReceipt
	anchor      settingsJournalCashAnchor
	control     *settingsJournalControlSpan
	controlLast int64
	engine      *settingsJournalEngineSpan
	engineLast  int64
	boundaries  int64
}

type settingsJournalWritten struct {
	held    *settingsJournalHeld
	rows    []settingsJournalRow
	seal    settingsJournalSealView
	links   settingsJournalLinks
	control *settingsJournalControlView
}

type settingsJournalPendingTailView struct {
	CoveredFrom string `json:"covered_from"`
	CoveredTo   string `json:"covered_to"`
	Boundaries  int64  `json:"boundaries"`
	Passes      int    `json:"passes"`
}

func newSettingsJournalHeld(o *settingsJournalOwnerState, bo settingsJournalBoundaryOwner, in *settingsJournalBoundaryInput) *settingsJournalHeld {
	h := &settingsJournalHeld{at: in.At, cycle: in.Cycle, generation: in.Generation, bookCash: bo.BookCash, engine: bo.Engine, boundaries: 1}
	if bo.Control != nil {
		h.control = settledControlSpan(bo.Control, o.ref.Partition, in.Generation)
		h.controlLast = bo.Control.SpanSeq
	}
	if bo.Engine != nil {
		h.engineLast = bo.Engine.SpanSeq
	}
	return h
}

func (h *settingsJournalHeld) accepts(next *settingsJournalHeld, merging bool) bool {
	if h == nil || next == nil || next.starts || !next.at.After(h.at) || next.generation != h.generation {
		return false
	}
	if h.control == nil || next.control == nil || next.control.SpanSeq != h.controlLast+1 || !next.control.CoveredFrom.Equal(h.at) {
		return false
	}
	if !controlSpansAlike(h.control, next.control, merging) {
		return false
	}
	if h.engine == nil || next.engine == nil {
		return h.engine == nil && next.engine == nil
	}
	return next.engine.SpanSeq == h.engineLast+1 && next.engine.CoveredFrom.Equal(h.at) &&
		len(next.engine.Changes) == 0 && !next.engine.Overflow && !h.engine.Overflow &&
		next.engine.EngineFrom == next.engine.EngineTo && next.engine.EngineFrom == h.engine.EngineTo
}

func (h *settingsJournalHeld) merge(next *settingsJournalHeld) *settingsJournalHeld {
	out := *next
	out.boundaries = h.boundaries + next.boundaries
	out.control = mergeControlSpans(h.control, next.control)
	if h.engine != nil {
		e := *h.engine
		e.EngineTo = next.engine.EngineTo
		e.Evaluations += next.engine.Evaluations
		out.engine = &e
	}
	return &out
}

func settledControlSpan(c *settingsJournalControlSpan, partition string, generation int64) *settingsJournalControlSpan {
	out := *c
	out.Breaks = append([]string(nil), c.Breaks...)
	if c.Partition != partition && !sjContainsString(out.Breaks, controlBreakPartition) {
		out.Breaks = append(out.Breaks, controlBreakPartition)
	}
	if c.Generation != generation && !sjContainsString(out.Breaks, controlBreakGeneration) {
		out.Breaks = append(out.Breaks, controlBreakGeneration)
	}
	slices.Sort(out.Breaks)
	return &out
}

func controlStatusClass(status string) string {
	switch status {
	case controlOutcomeClear, controlOutcomeNoOpportunity, controlOutcomeDisabled:
		return controlOutcomeClear
	}
	return status
}

func controlSpansAlike(prev, next *settingsJournalControlSpan, merging bool) bool {
	if next.RunStart || next.Passes == 0 || prev.Partition != next.Partition || prev.Generation != next.Generation || !slices.Equal(prev.Breaks, next.Breaks) {
		return false
	}
	for _, b := range next.Breaks {
		if !strings.HasPrefix(b, controlBreakLanePrefix) {
			return false
		}
	}
	if merging && prev.Passes+next.Passes > controlSpanMaxPass {
		return false
	}
	for _, name := range settingsJournalControls {
		a, b := prev.Controls[name], next.Controls[name]
		if a == nil || b == nil || controlStatusClass(a.Status) != controlStatusClass(b.Status) || !slices.Equal(a.Reasons, b.Reasons) {
			return false
		}
		if (len(a.Actions) > 0) != (len(b.Actions) > 0) {
			return false
		}
		if merging && len(a.Actions)+len(b.Actions) > controlSpanMaxActs {
			return false
		}
	}
	return true
}

func mergeControlSpans(first, last *settingsJournalControlSpan) *settingsJournalControlSpan {
	out := *first
	out.Passes += last.Passes
	out.Controls = make(map[string]*controlAgg, len(first.Controls))
	for _, name := range settingsJournalControls {
		a, b := first.Controls[name], last.Controls[name]
		agg := &controlAgg{Status: a.Status, Reasons: a.Reasons, Counts: make(map[string]int, len(a.Counts))}
		if controlOutcomeRank(b.Status) > controlOutcomeRank(a.Status) {
			agg.Status = b.Status
		}
		for k, n := range a.Counts {
			agg.Counts[k] += n
		}
		for k, n := range b.Counts {
			agg.Counts[k] += n
		}
		agg.Actions = append(append([]controlAction(nil), a.Actions...), b.Actions...)
		out.Controls[name] = agg
	}
	return &out
}

func (w *settingsJournalWorker) buildHeld(o *settingsJournalOwnerState, h *settingsJournalHeld, links settingsJournalLinks, startSeq int64) settingsJournalWritten {
	o.boundaryCtr++
	seq := o.boundaryCtr
	at := formatTime(h.at)
	anchorJSON := ""
	if h.starts {
		startSeq = seq
		anchorJSON = settingsJournalJSON(h.anchor)
	}
	boundary := newSettingsJournalRow("settings_journal_boundaries", map[string]interface{}{
		"owner_key": o.ownerKey, "run_id": w.j.runID, "boundary_seq": seq, "generation": h.generation,
		"cycle": h.cycle, "boundary_at": at, "revision_seq": o.revSeq, "projection_digest": o.revDigest,
		"source_commit": w.j.source, "segment_start_seq": startSeq, "extends_previous": boolToInt(!h.starts),
		"book_cash": h.bookCash, "save_receipt": settingsJournalJSON(h.receipt), "cash_anchor": anchorJSON,
	})
	digest := boundary.values["record_digest"].(string)
	out := settingsJournalWritten{held: h, rows: []settingsJournalRow{boundary}, links: links,
		seal: settingsJournalSealView{RunID: w.j.runID, BoundarySeq: seq, BoundaryAt: at, SegmentStartSeq: startSeq, Generation: h.generation, RecordDigest: digest}}
	if c := h.control; c != nil {
		span := links.controlSpan + c.SpanSeq - links.controlInput
		out.rows = append(out.rows, newSettingsJournalRow("settings_journal_control_spans", map[string]interface{}{
			"owner_key": o.ownerKey, "run_id": w.j.runID, "boundary_seq": seq, "span_seq": span,
			"partition": o.ref.Partition, "generation": h.generation, "revision_seq": o.revSeq,
			"projection_digest": o.revDigest, "from_cycle": c.FromCycle, "to_cycle": h.cycle,
			"covered_from": formatTime(c.CoveredFrom), "covered_to": at, "run_start": boolToInt(c.RunStart),
			"passes": c.Passes, "status": c.status(), "breaks": c.breaksJSON(), "controls": c.controlsJSON(),
			"boundary_digest": digest, "previous_span_seq": links.controlSpan, "previous_boundary_seq": links.controlBoundary,
			"previous_boundary_digest": links.controlHash,
		}))
		out.links.controlSpan, out.links.controlInput, out.links.controlBoundary, out.links.controlHash = span, h.controlLast, seq, digest
		out.control = &settingsJournalControlView{SpanSeq: span, BoundarySeq: seq, CoveredFrom: formatTime(c.CoveredFrom),
			CoveredTo: at, Passes: c.Passes, Status: c.status(), Acted: c.acted(), Breaks: append([]string(nil), c.Breaks...)}
	}
	out.links.engine = settingsJournalEngineTail{}
	if h.engine != nil {
		row, tail := w.engineRow(o, h, links.engine, seq, at, digest)
		out.rows = append(out.rows, row)
		out.links.engine = tail
	}
	return out
}

func (w *settingsJournalWorker) commitWritten(o *settingsJournalOwnerState, wr settingsJournalWritten) {
	if wr.held.starts {
		o.segStartSeq = wr.seal.BoundarySeq
		o.segStartAt = wr.seal.BoundaryAt
		o.segAnchor = wr.held.anchor.Status
		o.segAnchorWhy = wr.held.anchor.Reason
	}
	seal := wr.seal
	o.lastSeal = &seal
	o.lastRow = wr.held
	o.links = wr.links
	if wr.control != nil {
		o.ctlLast = wr.control
	}
}

func (w *settingsJournalWorker) loseHeld(o *settingsJournalOwnerState, h *settingsJournalHeld, reason string) {
	if h == nil || h.control == nil {
		return
	}
	o.ctlLost += h.controlLast - h.control.SpanSeq + 1
	o.ctlLastLoss = reason
}

func (w *settingsJournalWorker) writeTail(o *settingsJournalOwnerState) error {
	h := o.tail
	if h == nil {
		return nil
	}
	o.tail = nil
	wr := w.buildHeld(o, h, o.links, o.segStartSeq)
	if err := o.file.append(wr.rows); err != nil {
		w.loseHeld(o, h, settingsGapAppendFailed)
		return fmt.Errorf("pending boundary: %w", err)
	}
	w.commitWritten(o, wr)
	return nil
}

func (w *settingsJournalWorker) flushTail(o *settingsJournalOwnerState) {
	if err := w.writeTail(o); err != nil {
		w.openGap(o, settingsGapAppendFailed, err.Error(), nil)
	}
}

func (w *settingsJournalWorker) dropTail(o *settingsJournalOwnerState) {
	h := o.tail
	o.tail = nil
	w.loseHeld(o, h, settingsGapAppendFailed)
}

func (o *settingsJournalOwnerState) pendingTailView() *settingsJournalPendingTailView {
	h := o.tail
	if h == nil || h.control == nil {
		return nil
	}
	return &settingsJournalPendingTailView{CoveredFrom: formatTime(h.control.CoveredFrom), CoveredTo: formatTime(h.at), Boundaries: h.boundaries, Passes: h.control.Passes}
}

type settingsJournalFlushItem struct {
	o       *settingsJournalOwnerState
	written *settingsJournalWritten
	rows    []settingsJournalRow
}

func (w *settingsJournalWorker) flushItemDone(it settingsJournalFlushItem, err error) {
	if err != nil {
		if it.written != nil {
			w.loseHeld(it.o, it.written.held, settingsGapAppendFailed)
		}
		return
	}
	if it.written != nil {
		w.commitWritten(it.o, *it.written)
	}
	if it.o.pendingGap != nil {
		if it.o.lastGap != nil {
			it.o.lastGap.Persisted = true
		}
		it.o.pendingGap = nil
	}
}

func (w *settingsJournalWorker) handleFlush() {
	byRole := make(map[storageRole][]settingsJournalFlushItem)
	for _, id := range w.ownerIDs() {
		o := w.owners[id]
		if !o.bound {
			continue
		}
		it := settingsJournalFlushItem{o: o}
		if h := o.tail; h != nil {
			o.tail = nil
			wr := w.buildHeld(o, h, o.links, o.segStartSeq)
			it.written = &wr
			it.rows = append(it.rows, wr.rows...)
		}
		if o.segOpen {
			w.openGap(o, settingsJournalCauseShutdown, "clean shutdown", it.written)
		}
		if o.pendingGap != nil {
			it.rows = append(it.rows, w.gapRow(o))
		}
		byRole[o.ref.Role] = append(byRole[o.ref.Role], it)
	}
	for _, role := range w.j.order {
		for items := range slices.Chunk(byRole[role], settingsJournalFlushBatchOwners) {
			var rows []settingsJournalRow
			for _, it := range items {
				rows = append(rows, it.rows...)
			}
			err := w.j.files[role].append(rows)
			for _, it := range items {
				itemErr := err
				if err != nil && len(it.rows) > 0 {
					itemErr = w.j.files[role].append(it.rows)
				}
				w.flushItemDone(it, itemErr)
				w.publish(it.o)
			}
		}
		w.recordCommitRun(w.j.files[role])
	}
}

func (w *settingsJournalWorker) recordCommitRun(jf *settingsJournalFile) {
	if !jf.isAvailable() {
		return
	}
	if c := jf.stamper.committed.Load(); c == nil || c.RunID == jf.newest.CommitRun {
		return
	}
	if err := jf.appendPoint("shutdown"); err != nil {
		fmt.Fprintf(os.Stderr, "[settings-journal] WARN: %s journal could not record the last state commit (%v); the next start reports an unobserved run\n", jf.role, err)
	}
}

func (w *settingsJournalWorker) handleSync(id string) {
	if o := w.owners[id]; o != nil && o.tail != nil {
		w.flushTail(o)
		w.flushGap(o)
		w.publish(o)
	}
}

func (j *settingsJournal) writePending(ctx context.Context, id string) error {
	if !j.active() {
		return nil
	}
	done := make(chan struct{})
	select {
	case j.queue <- settingsJournalInput{kind: settingsInputSync, sync: id, done: done}:
	default:
		return errSettingsJournalSync
	}
	timer := time.NewTimer(settingsJournalSyncTimeout)
	defer timer.Stop()
	select {
	case <-done:
		return nil
	case <-j.stopped:
	case <-timer.C:
	case <-ctx.Done():
	}
	return errSettingsJournalSync
}
