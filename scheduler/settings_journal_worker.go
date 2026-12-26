package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"sync"
)

type settingsJournalPendingGap struct {
	seq             int64
	reason          string
	at              string
	lastBoundarySeq int64
	detail          string
}

type settingsJournalOwnerState struct {
	ref          settingsJournalOwnerRef
	file         *settingsJournalFile
	bound        bool
	unavailable  string
	ownerKey     string
	binding      string
	lastSeq      int64
	revSeq       int64
	revDigest    string
	revSource    string
	revKnown     bool
	revCause     string
	revAt        string
	retryRev     *settingsJournalRevisionInput
	boundaryCtr  int64
	gapCtr       int64
	cashCtr      int64
	segOpen      bool
	segStartSeq  int64
	segStartAt   string
	segAnchor    string
	segAnchorWhy string
	lastSeal     *settingsJournalSealView
	lastGap      *settingsJournalGapView
	pendingGap   *settingsJournalPendingGap
	pendingCash  []settingsJournalPendingCash
	retired      bool
	bookLoaded   bool
	bindTried    bool
	createdKey   string
	resync       bool
	gen          int64
	gapOpen      bool
	ctlSeen      int64
	ctlPrevSpan  int64
	ctlPrevSeq   int64
	ctlPrevHash  string
	ctlLast      *settingsJournalControlView
	ctlLost      int64
	ctlLastLoss  string
	engTail      settingsJournalEngineTail
}

type settingsJournalPendingCash struct {
	seq int64
	ev  settingsJournalCashInput
}

type settingsJournalWorker struct {
	j      *settingsJournal
	owners map[string]*settingsJournalOwnerState

	amu       sync.Mutex
	anchor    map[string]bool
	processed map[string]int64
}

func newSettingsJournalWorker(j *settingsJournal) *settingsJournalWorker {
	return &settingsJournalWorker{
		j:         j,
		owners:    make(map[string]*settingsJournalOwnerState),
		anchor:    make(map[string]bool),
		processed: make(map[string]int64),
	}
}

func (w *settingsJournalWorker) wantsAnchor(id string, sent int64) bool {
	if w == nil {
		return false
	}
	w.amu.Lock()
	defer w.amu.Unlock()
	need, ok := w.anchor[id]
	if !ok {
		return true
	}
	return need || w.processed[id] < sent
}

func (w *settingsJournalWorker) noteProgress(id string, seq int64, needAnchor bool) {
	w.amu.Lock()
	if seq > w.processed[id] {
		w.processed[id] = seq
	}
	w.anchor[id] = needAnchor
	w.amu.Unlock()
}

func (w *settingsJournalWorker) run() {
	defer close(w.j.stopped)
	for in := range w.j.queue {
		w.handle(in)
		if in.kind == settingsInputFlush {
			return
		}
	}
}

func (w *settingsJournalWorker) handle(in settingsJournalInput) {
	defer in.release()
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintf(os.Stderr, "[settings-journal] WARN: worker recovered from %v; affected evidence shows a gap\n", r)
			for _, o := range w.owners {
				w.breakSegment(o, settingsGapAppendFailed, fmt.Sprintf("worker panic: %v", r))
				w.publish(o)
			}
		}
	}()
	switch in.kind {
	case settingsInputRoster:
		w.handleRoster(in.roster)
	case settingsInputRevision:
		w.handleRevision(in.revision)
	case settingsInputBoundary:
		w.handleBoundary(in.boundary)
	case settingsInputCash:
		w.handleCash(in.cash)
	case settingsInputRetire:
		w.handleRetire(in.retire)
	case settingsInputFlush:
		w.handleFlush()
		if in.done != nil {
			close(in.done)
		}
	}
}

func (w *settingsJournalWorker) owner(ref settingsJournalOwnerRef) *settingsJournalOwnerState {
	o := w.owners[ref.StrategyID]
	if o == nil || o.ref != ref {
		o = &settingsJournalOwnerState{ref: ref, file: w.j.files[ref.Role]}
		if prev := w.owners[ref.StrategyID]; prev != nil {
			o.lastSeq = prev.lastSeq
		}
		w.owners[ref.StrategyID] = o
	}
	return o
}

func (w *settingsJournalWorker) checkSeq(o *settingsJournalOwnerState, seq int64) {
	if seq != o.lastSeq+1 {
		w.breakSegment(o, settingsGapDroppedInput, fmt.Sprintf("input %d arrived after %d", seq, o.lastSeq))
	}
	if seq > o.lastSeq {
		o.lastSeq = seq
	}
}

func (w *settingsJournalWorker) now() string {
	return formatTime(settingsJournalNow())
}

func (w *settingsJournalWorker) handleRoster(roster map[storageRole]map[string]bool) {
	for _, role := range w.j.order {
		jf := w.j.files[role]
		if jf == nil || !jf.available {
			continue
		}
		owners, err := jf.liveOwners()
		if err != nil {
			fmt.Fprintf(os.Stderr, "[settings-journal] WARN: %s journal owner read failed: %v\n", role, err)
			continue
		}
		var rows []settingsJournalRow
		for _, o := range owners {
			if roster[role][o.StorageID] {
				continue
			}
			rows = append(rows, w.retireRow(o.OwnerKey, "absent_at_startup"))
		}
		if err := jf.append(rows); err != nil {
			fmt.Fprintf(os.Stderr, "[settings-journal] WARN: %s journal could not record absent owners: %v\n", role, err)
		}
	}
}

func (w *settingsJournalWorker) retireRow(ownerKey, reason string) settingsJournalRow {
	return newSettingsJournalRow("settings_journal_owner_events", map[string]interface{}{
		"owner_key": ownerKey, "event": "retired", "reason": reason, "at": w.now(), "run_id": w.j.runID,
	})
}

func (w *settingsJournalWorker) bind(o *settingsJournalOwnerState, bookLoaded bool) {
	if o.bound || o.retired {
		return
	}
	if !o.bindTried {
		o.bindTried = true
		o.bookLoaded = bookLoaded
	}
	jf := o.file
	if jf == nil || !jf.available {
		o.unavailable = jf.unavailableReason()
		return
	}
	latest, err := jf.latestOwner(o.ref.StorageID)
	if err != nil {
		o.unavailable = "owner lookup failed: " + err.Error()
		return
	}
	reason := ""
	switch {
	case latest != nil && o.createdKey != "" && latest.OwnerKey == o.createdKey && !latest.Retired:
	case latest == nil:
		reason = "new_owner"
	case latest.Retired:
		reason = "prior_incarnation_retired"
	case latest.Partition != o.ref.Partition:
		reason = "partition_changed"
	case latest.Platform != o.ref.Platform || latest.Type != o.ref.Type:
		reason = "platform_or_type_changed"
	case !o.bookLoaded:
		reason = "book_not_loaded_from_this_file"
	}
	key := ""
	binding := ""
	if reason == "" {
		key = latest.OwnerKey
		binding = "continued"
		if key == o.createdKey {
			binding = o.binding
		}
	} else {
		inc := int64(1)
		if latest != nil {
			inc = latest.Incarnation + 1
		}
		key = fmt.Sprintf("%s|%s|%s|%d", jf.fileID, o.ref.Partition, o.ref.StorageID, inc)
		rows := []settingsJournalRow{}
		if latest != nil && !latest.Retired {
			rows = append(rows, w.retireRow(latest.OwnerKey, "superseded: "+reason))
		}
		rows = append(rows, newSettingsJournalRow("settings_journal_owners", map[string]interface{}{
			"owner_key": key, "file_id": jf.fileID, "partition": o.ref.Partition, "storage_strategy_id": o.ref.StorageID,
			"incarnation": inc, "platform": o.ref.Platform, "strategy_type": o.ref.Type,
			"created_at": w.now(), "created_run": w.j.runID, "binding_reason": reason,
		}))
		if err := jf.append(rows); err != nil {
			o.unavailable = "owner binding failed: " + err.Error()
			return
		}
		o.createdKey = key
		binding = reason
	}
	o.binding = binding
	head, err := jf.latestRevision(key)
	if err != nil {
		o.unavailable = "revision lookup failed: " + err.Error()
		return
	}
	last, err := jf.lastBoundary(key)
	if err != nil {
		o.unavailable = "boundary lookup failed: " + err.Error()
		return
	}
	o.ownerKey = key
	o.bound = true
	o.unavailable = ""
	o.revKnown = false
	if head != nil {
		o.revSeq = head.Seq
		o.revDigest = head.ProjectionDigest
		o.revSource = head.SourceCommit
		o.revAt = head.AdoptedAt
		o.revKnown = true
		o.revCause = "earlier_run"
	}
	if last != nil {
		o.lastSeal = &settingsJournalSealView{RunID: last.RunID, BoundarySeq: last.BoundarySeq, BoundaryAt: last.BoundaryAt, SegmentStartSeq: last.SegmentStartSeq, Generation: last.Generation, RecordDigest: last.RecordDigest}
		cause := settingsJournalCauseUnknown
		if gaps, err := jf.recentGaps(key, 1); err == nil && len(gaps) == 1 && gaps[0].RunID == last.RunID && gaps[0].LastBoundarySeq >= last.BoundarySeq {
			cause = gaps[0].Reason
		}
		o.lastGap = &settingsJournalGapView{Reason: settingsJournalGapRestart, Cause: cause, At: w.now(), LastBoundarySeq: last.BoundarySeq, Persisted: cause != settingsJournalCauseUnknown}
	}
}

func (w *settingsJournalWorker) resyncRevision(o *settingsJournalOwnerState) {
	if !o.resync || !o.bound {
		return
	}
	head, err := o.file.latestRevision(o.ownerKey)
	if err != nil {
		return
	}
	o.resync = false
	o.revKnown = false
	o.revSeq = 0
	if head != nil {
		o.revSeq = head.Seq
		o.revDigest = head.ProjectionDigest
		o.revSource = head.SourceCommit
		o.revAt = head.AdoptedAt
		o.revKnown = true
	}
}

func (w *settingsJournalWorker) breakSegment(o *settingsJournalOwnerState, reason, detail string) {
	if o.pendingGap == nil && !o.gapOpen {
		o.gapOpen = true
		o.gapCtr++
		last := int64(0)
		if o.lastSeal != nil && o.lastSeal.RunID == w.j.runID {
			last = o.lastSeal.BoundarySeq
		}
		o.pendingGap = &settingsJournalPendingGap{seq: o.gapCtr, reason: reason, at: w.now(), lastBoundarySeq: last, detail: detail}
		o.lastGap = &settingsJournalGapView{Reason: reason, At: o.pendingGap.at, LastBoundarySeq: last}
	}
	o.segOpen = false
}

func (w *settingsJournalWorker) gapRow(o *settingsJournalOwnerState) settingsJournalRow {
	g := o.pendingGap
	return newSettingsJournalRow("settings_journal_gaps", map[string]interface{}{
		"owner_key": o.ownerKey, "run_id": w.j.runID, "gap_seq": g.seq, "at": g.at, "reason": g.reason,
		"last_boundary_seq": g.lastBoundarySeq, "detail": g.detail,
	})
}

func (w *settingsJournalWorker) flushGap(o *settingsJournalOwnerState) {
	if !o.bound || o.pendingGap == nil {
		return
	}
	if o.file.append([]settingsJournalRow{w.gapRow(o)}) == nil {
		if o.lastGap != nil {
			o.lastGap.Persisted = true
		}
		o.pendingGap = nil
	}
}

func (w *settingsJournalWorker) handleRevision(in *settingsJournalRevisionInput) {
	o := w.owner(in.Ref)
	w.checkSeq(o, in.Seq)
	w.applyRevision(o, in)
	w.flushGap(o)
	w.publish(o)
}

func (w *settingsJournalWorker) applyRevision(o *settingsJournalOwnerState, in *settingsJournalRevisionInput) {
	if in.Generation > o.gen {
		o.gen = in.Generation
	}
	w.bind(o, in.BookLoaded)
	if !o.bound {
		o.revKnown = false
		if !o.retired {
			o.retryRev = in
		}
		return
	}
	w.resyncRevision(o)
	if o.resync {
		o.revKnown = false
		o.retryRev = in
		return
	}
	if o.revKnown && o.revDigest == in.ProjectionDigest && o.revSource == w.j.source {
		o.retryRev = nil
		return
	}
	reason := settingsGapSettingsChanged
	if o.revKnown && o.revDigest == in.ProjectionDigest {
		reason = settingsGapSourceChanged
	}
	if o.segOpen {
		w.breakSegment(o, reason, in.Cause)
	}
	row := newSettingsJournalRow("settings_journal_revisions", map[string]interface{}{
		"owner_key": o.ownerKey, "revision_seq": o.revSeq + 1, "run_id": w.j.runID, "generation": in.Generation,
		"adopted_at": formatTime(in.AdoptedAt), "cause": in.Cause, "projection_version": settingsProjectionVersion,
		"source_commit": w.j.source, "projection_digest": in.ProjectionDigest, "projection_json": string(in.ProjectionJSON),
	})
	if err := o.file.append([]settingsJournalRow{row}); err != nil {
		o.revKnown = false
		o.resync = true
		o.retryRev = in
		w.breakSegment(o, settingsGapAppendFailed, "revision: "+err.Error())
		return
	}
	o.revSeq++
	o.revDigest = in.ProjectionDigest
	o.revSource = w.j.source
	o.revKnown = true
	o.revCause = in.Cause
	o.revAt = formatTime(in.AdoptedAt)
	o.retryRev = nil
}

func (w *settingsJournalWorker) handleCash(in *settingsJournalCashInput) {
	o := w.owner(in.Ref)
	w.checkSeq(o, in.Seq)
	o.cashCtr++
	o.pendingCash = append(o.pendingCash, settingsJournalPendingCash{seq: o.cashCtr, ev: *in})
	if o.segOpen {
		w.breakSegment(o, settingsGapCashChange, in.Reason)
	}
	w.flushGap(o)
	w.publish(o)
}

func (w *settingsJournalWorker) handleRetire(in *settingsJournalRetireInput) {
	o := w.owner(in.Ref)
	w.checkSeq(o, in.Seq)
	if o.segOpen {
		w.breakSegment(o, settingsGapOwnerRetired, in.Reason)
	}
	w.flushGap(o)
	if o.bound {
		if err := o.file.append([]settingsJournalRow{w.retireRow(o.ownerKey, in.Reason)}); err != nil {
			fmt.Fprintf(os.Stderr, "[settings-journal] WARN: retirement of %s was not recorded (%v); the next start retires it as absent\n", in.Ref.StrategyID, err)
		}
	}
	o.retired = true
	o.bound = false
	o.unavailable = "owner retired: " + in.Reason
	w.publish(o)
}

func (w *settingsJournalWorker) cashRows(o *settingsJournalOwnerState, boundarySeq int64, proven bool, why string) []settingsJournalRow {
	rows := make([]settingsJournalRow, 0, len(o.pendingCash))
	for _, pc := range o.pendingCash {
		ev := pc.ev
		var before interface{}
		if ev.Before != nil {
			before = *ev.Before
		}
		p := 0
		if proven {
			p = 1
			why = ""
		}
		rows = append(rows, newSettingsJournalRow("settings_journal_cash_events", map[string]interface{}{
			"owner_key": o.ownerKey, "run_id": w.j.runID, "event_seq": pc.seq, "at": formatTime(ev.At),
			"reason": ev.Reason, "before_cash": before, "after_cash": ev.After, "bound_boundary_seq": boundarySeq,
			"proven": p, "unproven_reason": why,
		}))
	}
	return rows
}

func (w *settingsJournalWorker) noteControlSpan(o *settingsJournalOwnerState, c *settingsJournalControlSpan) {
	if c == nil {
		return
	}
	if o.ctlSeen > 0 && c.SpanSeq > o.ctlSeen+1 {
		o.ctlLost += c.SpanSeq - o.ctlSeen - 1
		o.ctlLastLoss = settingsGapDroppedInput
	}
	if c.SpanSeq > o.ctlSeen {
		o.ctlSeen = c.SpanSeq
	}
}

func (w *settingsJournalWorker) loseControlSpan(o *settingsJournalOwnerState, c *settingsJournalControlSpan, reason string) {
	if c == nil {
		return
	}
	o.ctlLost++
	o.ctlLastLoss = reason
}

func (w *settingsJournalWorker) controlRow(o *settingsJournalOwnerState, c *settingsJournalControlSpan, in *settingsJournalBoundaryInput, seq int64, at, boundaryDigest string) settingsJournalRow {
	breaks := append([]string(nil), c.Breaks...)
	if c.Partition != o.ref.Partition && !sjContainsString(breaks, controlBreakPartition) {
		breaks = append(breaks, controlBreakPartition)
	}
	if c.Generation != in.Generation && !sjContainsString(breaks, controlBreakGeneration) {
		breaks = append(breaks, controlBreakGeneration)
	}
	sort.Strings(breaks)
	span := *c
	span.Breaks = breaks
	return newSettingsJournalRow("settings_journal_control_spans", map[string]interface{}{
		"owner_key": o.ownerKey, "run_id": w.j.runID, "boundary_seq": seq, "span_seq": c.SpanSeq,
		"partition": o.ref.Partition, "generation": in.Generation, "revision_seq": o.revSeq,
		"projection_digest": o.revDigest, "from_cycle": c.FromCycle, "to_cycle": in.Cycle,
		"covered_from": formatTime(c.CoveredFrom), "covered_to": at, "run_start": boolToInt(c.RunStart),
		"passes": c.Passes, "status": span.status(), "breaks": span.breaksJSON(), "controls": span.controlsJSON(),
		"boundary_digest": boundaryDigest, "previous_span_seq": o.ctlPrevSpan, "previous_boundary_seq": o.ctlPrevSeq,
		"previous_boundary_digest": o.ctlPrevHash,
	})
}

func (w *settingsJournalWorker) handleBoundary(in *settingsJournalBoundaryInput) {
	type pendingWrite struct {
		o    *settingsJournalOwnerState
		rows []settingsJournalRow
		post func()
		fail func(error)
	}
	byRole := make(map[storageRole][]pendingWrite)
	for _, bo := range in.Owners {
		o := w.owner(bo.Ref)
		w.checkSeq(o, bo.Seq)
		if in.Generation > o.gen {
			o.gen = in.Generation
		}
		if !o.bound && !o.retired && o.retryRev == nil {
			w.bind(o, false)
		}
		if o.retryRev != nil {
			w.applyRevision(o, o.retryRev)
		}
		w.noteControlSpan(o, bo.Control)
		if !o.bound {
			w.loseControlSpan(o, bo.Control, settingsGapOwnerUnavailable)
			continue
		}
		saveErr := in.SaveErr[bo.Ref.Role]
		reason := ""
		switch {
		case saveErr != "":
			reason = settingsGapSaveFailed
		case w.j.source == "":
			reason = settingsGapUnknownSource
		case !o.revKnown || o.revDigest != bo.ProjectionDigest || o.revSource != w.j.source:
			reason = settingsGapRevisionUnbound
		case bo.Unstable != "":
			reason = bo.Unstable
		}
		if reason != "" {
			w.loseControlSpan(o, bo.Control, reason)
			w.breakSegment(o, reason, saveErr)
			var rows []settingsJournalRow
			if o.pendingGap != nil {
				rows = append(rows, w.gapRow(o))
			}
			if reason == settingsGapSaveFailed && len(o.pendingCash) > 0 {
				rows = append(rows, w.cashRows(o, 0, false, "state save failed before the event was bound")...)
			}
			oo := o
			byRole[o.ref.Role] = append(byRole[o.ref.Role], pendingWrite{o: o, rows: rows, post: func() {
				oo.pendingGap = nil
				if oo.lastGap != nil {
					oo.lastGap.Persisted = true
				}
				if reason == settingsGapSaveFailed {
					oo.pendingCash = nil
				}
			}, fail: func(err error) {
				if errors.Is(err, errSettingsJournalConflict) {
					oo.pendingGap = nil
					oo.pendingCash = nil
				}
			}})
			continue
		}
		o.boundaryCtr++
		seq := o.boundaryCtr
		at := formatTime(in.At)
		receipt := settingsJournalSaveReceipt{Role: string(bo.Ref.Role), FileID: o.file.fileID, RunID: w.j.runID, Generation: in.Generation, Cycle: in.Cycle, Committed: true}
		extends := o.segOpen && o.pendingGap == nil
		startSeq := o.segStartSeq
		anchorJSON := ""
		var anchor settingsJournalCashAnchor
		var rows []settingsJournalRow
		if !extends {
			startSeq = seq
			view := in.Views[bo.Ref.Role]
			anchor = settingsJournalCashAnchor{Status: settingsJournalAnchorUnknown}
			if view == nil {
				receipt.ReadView = in.ViewReason[bo.Ref.Role]
				if receipt.ReadView == "" {
					receipt.ReadView = "no_pinned_view"
				}
				anchor.Reason = receipt.ReadView
			} else {
				receipt.ReadView = "pinned"
				receipt.DataVersion = view.dataVersion
				cash, cut, why := anchorFromView(view, bo.Ref.StorageID, at)
				if why == "" {
					anchor.Status = settingsJournalAnchorProven
					anchor.Cash = cash
					anchor.Ledger = cut
				} else {
					anchor.Reason = why
				}
			}
			anchor.Receipt = receipt
			anchorJSON = settingsJournalJSON(anchor)
			if o.pendingGap != nil {
				rows = append(rows, w.gapRow(o))
			}
		} else {
			receipt.ReadView = "segment_continues"
		}
		rows = append(rows, newSettingsJournalRow("settings_journal_boundaries", map[string]interface{}{
			"owner_key": o.ownerKey, "run_id": w.j.runID, "boundary_seq": seq, "generation": in.Generation,
			"cycle": in.Cycle, "boundary_at": at, "revision_seq": o.revSeq, "projection_digest": o.revDigest,
			"source_commit": w.j.source, "segment_start_seq": startSeq, "extends_previous": boolToInt(extends),
			"book_cash": bo.BookCash, "save_receipt": settingsJournalJSON(receipt), "cash_anchor": anchorJSON,
		}))
		digest := rows[len(rows)-1].values["record_digest"].(string)
		ctl := bo.Control
		var ctlView *settingsJournalControlView
		if ctl != nil {
			crow := w.controlRow(o, ctl, in, seq, at, digest)
			rows = append(rows, crow)
			ctlView = &settingsJournalControlView{SpanSeq: ctl.SpanSeq, BoundarySeq: seq, CoveredFrom: crow.values["covered_from"].(string),
				CoveredTo: at, Passes: ctl.Passes, Status: crow.values["status"].(string), Acted: ctl.acted()}
			json.Unmarshal([]byte(crow.values["breaks"].(string)), &ctlView.Breaks)
		}
		var engTail settingsJournalEngineTail
		if bo.Engine != nil {
			erow, tail := w.engineRow(o, bo.Engine, seq, at, digest)
			rows = append(rows, erow)
			engTail = tail
		}
		if !extends && len(o.pendingCash) > 0 {
			rows = append(rows, w.cashRows(o, seq, anchor.Status == settingsJournalAnchorProven, "cash anchor unknown: "+anchor.Reason)...)
		}
		oo := o
		byRole[o.ref.Role] = append(byRole[o.ref.Role], pendingWrite{o: o, rows: rows, post: func() {
			if !extends {
				oo.segStartSeq = seq
				oo.segStartAt = at
				oo.segAnchor = anchor.Status
				oo.segAnchorWhy = anchor.Reason
				oo.pendingCash = nil
				if oo.pendingGap != nil && oo.lastGap != nil {
					oo.lastGap.Persisted = true
				}
				oo.pendingGap = nil
			}
			oo.segOpen = true
			oo.gapOpen = false
			oo.lastSeal = &settingsJournalSealView{RunID: w.j.runID, BoundarySeq: seq, BoundaryAt: at, SegmentStartSeq: startSeq, Generation: in.Generation, RecordDigest: digest}
			if ctl != nil {
				oo.ctlPrevSpan = ctl.SpanSeq
				oo.ctlPrevSeq = seq
				oo.ctlPrevHash = digest
				oo.ctlLast = ctlView
			}
			oo.engTail = engTail
		}, fail: func(err error) {
			if errors.Is(err, errSettingsJournalConflict) {
				oo.pendingGap = nil
				oo.pendingCash = nil
			}
			w.loseControlSpan(oo, ctl, settingsGapAppendFailed)
			w.breakSegment(oo, settingsGapAppendFailed, err.Error())
		}})
	}
	roles := make([]string, 0, len(byRole))
	for r := range byRole {
		roles = append(roles, string(r))
	}
	sort.Strings(roles)
	for _, r := range roles {
		writes := byRole[storageRole(r)]
		jf := w.j.files[storageRole(r)]
		for _, pw := range writes {
			if len(pw.rows) == 0 {
				pw.post()
				continue
			}
			if err := jf.append(pw.rows); err != nil {
				pw.fail(err)
				continue
			}
			pw.post()
		}
	}
	for _, bo := range in.Owners {
		if o := w.owners[bo.Ref.StrategyID]; o != nil {
			w.publish(o)
		}
	}
}

func (w *settingsJournalWorker) handleFlush() {
	ids := make([]string, 0, len(w.owners))
	for id := range w.owners {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		o := w.owners[id]
		if !o.bound {
			continue
		}
		if o.segOpen {
			w.breakSegment(o, settingsJournalCauseShutdown, "clean shutdown")
		}
		w.flushGap(o)
		w.publish(o)
	}
}

func (w *settingsJournalWorker) publish(o *settingsJournalOwnerState) {
	v := settingsJournalStrategyView{
		Available:    o.bound,
		Unavailable:  o.unavailable,
		Role:         string(o.ref.Role),
		OwnerKey:     o.ownerKey,
		OwnerBinding: o.binding,
		LastGap:      cloneSettingsGapView(o.lastGap),
		ProcessedSeq: o.lastSeq,
		Generation:   o.gen,
	}
	if !o.bound && v.Unavailable == "" {
		v.Unavailable = settingsGapOwnerUnavailable
	}
	if o.revKnown {
		v.RevisionSeq = o.revSeq
		v.ProjectionDigest = o.revDigest
		v.RevisionCause = o.revCause
		v.RevisionAdoptedAt = o.revAt
	}
	if o.lastSeal != nil {
		seal := *o.lastSeal
		v.LastSealed = &seal
	}
	if o.segOpen && o.lastSeal != nil {
		v.OpenSegment = &settingsJournalSegmentView{
			RunID: w.j.runID, StartSeq: o.segStartSeq, StartAt: o.segStartAt,
			LastSeq: o.lastSeal.BoundarySeq, LastAt: o.lastSeal.BoundaryAt,
			Boundaries: o.lastSeal.BoundarySeq - o.segStartSeq + 1,
			Anchor:     o.segAnchor, AnchorReason: o.segAnchorWhy,
		}
	}
	v.PendingCashEvents = len(o.pendingCash)
	if o.ctlLast != nil || o.ctlLost > 0 {
		cv := settingsJournalControlView{LostSpans: o.ctlLost, LastLoss: o.ctlLastLoss}
		if o.ctlLast != nil {
			cv = *o.ctlLast
			cv.Breaks = append([]string(nil), o.ctlLast.Breaks...)
			cv.Acted = append([]string(nil), o.ctlLast.Acted...)
			cv.LostSpans = o.ctlLost
			cv.LastLoss = o.ctlLastLoss
		}
		v.ControlProof = &cv
	}
	w.j.publish(o.ref.StrategyID, v)
	w.noteProgress(o.ref.StrategyID, o.lastSeq, !o.segOpen)
}

func cloneSettingsGapView(g *settingsJournalGapView) *settingsJournalGapView {
	if g == nil {
		return nil
	}
	c := *g
	return &c
}
