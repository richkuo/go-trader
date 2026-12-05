package main

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"time"
)

func (w *diMomentumWorker) process(ctx context.Context, job diMomentumJob) {
	defer func() {
		if r := recover(); r != nil {
			w.deps.Logf("[di-momentum] WARN: advisory job for cycle %d stopped by a panic (%v); trading unaffected\n%s", job.Cycle, r, debug.Stack())
		}
	}()
	calcs := w.calculate(ctx, job)
	for _, it := range job.Items {
		for _, p := range it.Profiles {
			w.evaluate(job, it, p, calcs)
		}
	}
}

func diMomentumBaseView(it diMomentumItem, p diMomentumItemProfile, now time.Time) diMomentumProfileView {
	return diMomentumProfileView{
		Profile: p.Profile.Name, Timeframe: p.Profile.Timeframe, Period: p.Profile.Period, ADXThreshold: p.Profile.threshold(),
		Symbol: it.Symbol, Side: it.Position.Side, Quantity: it.Position.Quantity, Mark: it.Mark,
		Stop: diMomentumStopFor(it.Live, it.Position, it.Mark), UpdatedAt: now.UTC(),
	}
}

func diMomentumFloat(v float64) *float64 {
	return &v
}

func (w *diMomentumWorker) unavailable(key diMomentumProfileKey, view diMomentumProfileView, reason string) {
	view.State = diMomentumStateUnavailable
	view.Reason = reason
	w.deps.Views.publish(key.StrategyID, view)
}

func (w *diMomentumWorker) strategyConfigLocked(id string) (StrategyConfig, bool) {
	if w.deps.Config == nil {
		return StrategyConfig{}, false
	}
	for _, sc := range w.deps.Config.Strategies {
		if sc.ID == id {
			return sc, true
		}
	}
	return StrategyConfig{}, false
}

func (w *diMomentumWorker) currentLocked(it diMomentumItem, p diMomentumItemProfile) string {
	key := diMomentumProfileKey{StrategyID: it.StrategyID, Profile: p.Profile.Name}
	entry, ok := w.deps.Registry.lookup(key)
	if !ok || entry.Epoch != p.Epoch || entry.Digest != p.Digest {
		return "the profile definition changed"
	}
	sc, ok := w.strategyConfigLocked(it.StrategyID)
	if !ok || !diMomentumEnabled(sc) {
		return "the strategy or its alert was removed"
	}
	if w.deps.State == nil {
		return "no state"
	}
	pos, ok := strategyOwnPrimaryPosition(sc, w.deps.State.Strategies[it.StrategyID])
	if !ok {
		return "the position closed"
	}
	if pos.TradePositionID != it.Position.PositionID || pos.Side != it.Position.Side || pos.Quantity != it.Position.Quantity {
		return "the position changed"
	}
	return ""
}

func (w *diMomentumWorker) evaluate(job diMomentumJob, it diMomentumItem, p diMomentumItemProfile, calcs map[diMomentumCalcKey]diMomentumCalc) {
	key := diMomentumProfileKey{StrategyID: it.StrategyID, Profile: p.Profile.Name}
	if entry, ok := w.deps.Registry.lookup(key); !ok || entry.Epoch != p.Epoch {
		return
	}
	tr := w.tracks[key]
	if tr == nil || tr.epoch != p.Epoch {
		tr = &diMomentumTrack{epoch: p.Epoch, firstSeen: tr == nil && p.Startup}
		w.tracks[key] = tr
	}
	if it.Flat {
		tr.observedOther = true
		tr.activation = nil
		tr.firstSeen = false
		tr.lastPositionID = ""
		tr.reach = nil
		w.deps.Views.clear(key)
		return
	}
	now := w.deps.Now()
	view := diMomentumBaseView(it, p, now)
	posID := it.Position.PositionID
	if posID == "" || it.Position.OpenedAt.IsZero() {
		w.unavailable(key, view, "the position has no durable identity yet")
		return
	}
	if it.Position.Side != "long" && it.Position.Side != "short" {
		w.unavailable(key, view, fmt.Sprintf("the position side %q is not long or short", it.Position.Side))
		return
	}
	if tr.lastPositionID != "" && tr.lastPositionID != posID {
		tr.observedOther = true
		tr.activation = nil
		tr.firstSeen = false
		tr.reach = nil
	}
	tr.lastPositionID = posID
	if tr.activation != nil && tr.activation.PositionID != posID {
		tr.activation = nil
		tr.reach = nil
	}
	calc := calcs[diMomentumCalcKey{Key: feedKeyFor(it.FeedSymbol, p.Profile.Timeframe), Period: p.Profile.Period}]
	view.Provenance = calc.Provenance
	if calc.Reason != "" {
		if !tr.failing {
			tr.failing = true
			w.deps.Logf("[di-momentum] %s profile=%s unavailable: %s (logged once until a valid result)", it.StrategyID, p.Profile.Name, calc.Reason)
		}
		w.unavailable(key, view, calc.Reason)
		return
	}
	if tr.failing {
		tr.failing = false
		w.deps.Logf("[di-momentum] %s profile=%s results are valid again", it.StrategyID, p.Profile.Name)
	}
	r := calc.Result
	view.ADX, view.PlusDI, view.MinusDI, view.ATR = diMomentumFloat(r.ADX), diMomentumFloat(r.PlusDI), diMomentumFloat(r.MinusDI), diMomentumFloat(r.ATR)
	view.BarOpenMs, view.BarCloseMs = r.BarOpenMs, r.BoundaryMs
	if r.BoundaryMs <= it.Position.OpenedAt.UTC().UnixMilli() {
		w.unavailable(key, view, "no closed bar has ended since the position opened")
		return
	}
	direction := diMomentumDirection(r.ADX, r.PlusDI, r.MinusDI, p.Profile.threshold())
	state := diMomentumStateFor(direction, it.Position.Side)
	view.Direction = direction
	view.State = state
	if tr.activation != nil && r.BarOpenMs <= tr.activation.LastBarOpenMs {
		w.publishView(key, it, p, tr, view)
		return
	}
	interval, _ := hlCandleIntervalMs(p.Profile.Timeframe)
	obs := diMomentumObservation{BarOpenMs: r.BarOpenMs, BoundaryMs: r.BoundaryMs, State: state, Direction: direction, ADX: r.ADX, PlusDI: r.PlusDI, MinusDI: r.MinusDI, ATR: r.ATR}

	if w.deps.Hook != nil {
		w.deps.Hook("before_recheck", key)
	}
	w.deps.Mu.RLock()
	stale := w.currentLocked(it, p)
	var routes diMomentumRoutes
	var admitted map[storageRole]bool
	if stale == "" {
		sc, _ := w.strategyConfigLocked(it.StrategyID)
		routes = resolveDIMomentumRoutes(w.deps.Notifier, w.deps.Config.Strategies, sc)
		admitted = w.admittedRolesLocked()
	}
	w.deps.Mu.RUnlock()
	if stale != "" {
		w.deps.Logf("[di-momentum] %s profile=%s observation discarded before commit: %s", it.StrategyID, p.Profile.Name, stale)
		return
	}
	if w.deps.Hook != nil {
		w.deps.Hook("before_commit", key)
	}
	mode := diMomentumModeSilent
	if tr.observedOther {
		mode = diMomentumModeFreshOpen
	}
	msgIn := diMomentumMessageInput{StrategyID: it.StrategyID, Symbol: it.Symbol, Side: it.Position.Side, Quantity: it.Position.Quantity,
		Live: it.Live, Profile: p.Profile, Obs: obs, Mark: it.Mark, Stop: view.Stop}
	var draft *diMomentumReachSnapshot
	var outcome *diMomentumOutcomeDraft
	if state == diMomentumStateAgainst && (tr.activation == nil || tr.activation.LastState != diMomentumStateAgainst) {
		draft = w.reachDraft(it, p, calc, view.Stop, now, msgIn, routes.Destinations)
		outcome = buildDIMomentumOutcomeDraft(w.deps.Outcome, w.deps.Reach.loaded(), calc, p.Profile, it.Position, view.Stop, now)
	}
	res, err := w.deps.Store.commit(diMomentumCommitRequest{
		ProcID: it.StrategyID, Part: it.Part, PositionID: posID, Profile: p.Profile, Digest: p.Digest,
		Current: tr.activation, TryResume: tr.firstSeen, NewMode: mode, Obs: obs,
		Message:      func(kind string) string { return formatDIMomentumMessage(kind, msgIn) },
		Destinations: routes.Destinations, RouteReasons: routes.Reasons, Admitted: admitted, Reach: draft,
		Outcome: outcome,
	})
	if err != nil {
		reason := err.Error()
		if errors.Is(err, errDIMomentumContention) {
			reason = "skipped_contention"
		}
		w.deps.Logf("[di-momentum] %s profile=%s bar=%d not recorded: %s (trading unaffected)", it.StrategyID, p.Profile.Name, r.BarOpenMs, reason)
		view.Reason = "not recorded: " + reason
		w.publishView(key, it, p, tr, view)
		return
	}
	tr.firstSeen = false
	act := res.Activation
	tr.activation = &act
	if res.Resumed {
		tr.reach, tr.reachActivation = res.Restored, act.ID
		if res.Restored != nil {
			w.deps.Logf("[di-momentum] %s profile=%s reach snapshot restored for event %s (display only; nothing is resent)", it.StrategyID, p.Profile.Name, res.Restored.EventID[:12])
		} else if res.RestoreReason != "" {
			w.deps.Logf("[di-momentum] %s profile=%s no reach snapshot restored: %s", it.StrategyID, p.Profile.Name, res.RestoreReason)
		}
	}
	if res.Event != nil && res.Event.Kind == diMomentumEventAdverse {
		tr.reach, tr.reachActivation = res.Event.Reach, act.ID
		if res.Event.ReachReason != "" {
			w.deps.Logf("[di-momentum] %s profile=%s event=%s base warning only: %s", it.StrategyID, p.Profile.Name, res.Event.ID[:12], res.Event.ReachReason)
		}
		switch {
		case res.Event.OutcomeReason != "":
			w.deps.Logf("[di-momentum] %s profile=%s event=%s no outcome record: %s (warning unaffected)", it.StrategyID, p.Profile.Name, res.Event.ID[:12], res.Event.OutcomeReason)
		case res.Event.OutcomeUnavailable != "":
			w.deps.Logf("[di-momentum] %s profile=%s event=%s outcome unavailable: %s", it.StrategyID, p.Profile.Name, res.Event.ID[:12], res.Event.OutcomeUnavailable)
		case res.Event.OutcomeRecorded:
			w.deps.Logf("[di-momentum] %s profile=%s event=%s outcome reserved (pending)", it.StrategyID, p.Profile.Name, res.Event.ID[:12])
		}
	}
	if act.LastState != diMomentumStateAgainst || tr.reachActivation != act.ID {
		tr.reach = nil
	}
	view.State = act.LastState
	w.publishView(key, it, p, tr, view)
	if res.Created || res.Resumed {
		how := "created " + act.Mode
		if res.Resumed {
			how = "resumed"
		}
		w.deps.Logf("[di-momentum] %s profile=%s position=%s activation %s %s", it.StrategyID, p.Profile.Name, posID, act.ID[:12], how)
	}
	ev := res.Event
	if ev == nil {
		return
	}
	w.deps.Logf("[di-momentum] %s profile=%s %s event=%s reserved for bar %d (%s; destinations=%d)", it.StrategyID, p.Profile.Name, ev.Kind, ev.ID[:12], r.BarOpenMs, ev.Outcome, len(ev.Attempts))
	for _, at := range ev.Attempts {
		w.handoff(it, p, ev, at, r.BoundaryMs+interval)
	}
}

func (w *diMomentumWorker) handoff(it diMomentumItem, p diMomentumItemProfile, ev *diMomentumEventRecord, at diMomentumAttemptRecord, expiresMs int64) {
	key := diMomentumProfileKey{StrategyID: it.StrategyID, Profile: p.Profile.Name}
	if w.deps.Hook != nil {
		w.deps.Hook("before_handoff", key)
	}
	reason := ""
	content, note := ev.Message, ""
	if ev.Reach != nil && w.deps.Now().UTC().UnixMilli() >= ev.Reach.ArtifactExpiresAtMs {
		content, note = ev.BaseMessage, "the reach rows expired before handoff; the base warning text was sent"
	}
	w.deps.Mu.RLock()
	if stale := w.currentLocked(it, p); stale != "" {
		reason = stale
	} else if w.deps.Now().UTC().UnixMilli() >= expiresMs {
		reason = "the observation expired: a newer bar has closed"
	} else {
		sc, _ := w.strategyConfigLocked(it.StrategyID)
		if !resolveDIMomentumRoutes(w.deps.Notifier, w.deps.Config.Strategies, sc).has(at.dest) {
			reason = "the route changed"
		} else {
			select {
			case w.senderFor(at.Backend) <- diMomentumSendTask{ProcID: it.StrategyID, AttemptID: at.ID, EventID: ev.ID, Dest: at.dest, Content: content, Note: note}:
			default:
				reason = "the sender queue is full"
			}
		}
	}
	w.deps.Mu.RUnlock()
	if reason == "" {
		return
	}
	w.deps.Logf("[di-momentum] %s event=%s backend=%s skipped before handoff: %s", it.StrategyID, ev.ID[:12], at.Backend, reason)
	if err := w.deps.Store.recordAttempt(it.StrategyID, w.admittedRoles(), at.ID, diMomentumOutcomeSkipped, reason); err != nil {
		w.deps.Logf("[di-momentum] %s event=%s skip not recorded (%v); the attempt stays reserved and reads as unknown after restart", it.StrategyID, ev.ID[:12], err)
	}
}

func (w *diMomentumWorker) reachDraft(it diMomentumItem, p diMomentumItemProfile, calc diMomentumCalc, stop *diMomentumStopView, now time.Time,
	msgIn diMomentumMessageInput, dests []diMomentumDestination) *diMomentumReachSnapshot {
	table := w.deps.Reach.loaded()
	if table == nil {
		return nil
	}
	draft, why := buildDIMomentumReachDraft(table, calc, p.Profile, it.Position, stop, now)
	if draft == nil {
		w.deps.Logf("[di-momentum] %s profile=%s no reach rows: %s", it.StrategyID, p.Profile.Name, why)
		return nil
	}
	text := diMomentumEnrichedMessage(formatDIMomentumMessage(diMomentumEventAdverse, msgIn), draft)
	if limit := diMomentumContentLimitFor(dests); limit > 0 && len(text) > limit {
		w.deps.Logf("[di-momentum] %s profile=%s no reach rows: the enriched text (%d bytes) does not fit the %d byte limit of an approved destination", it.StrategyID, p.Profile.Name, len(text), limit)
		return nil
	}
	return draft
}

func (w *diMomentumWorker) reachFor(tr *diMomentumTrack, state string) *diMomentumReachSnapshot {
	if tr == nil || tr.reach == nil || state != diMomentumStateAgainst || tr.activation == nil || tr.reachActivation != tr.activation.ID {
		return nil
	}
	table := w.deps.Reach.loaded()
	if table == nil || table.SHA256 != tr.reach.ArtifactSHA256 || w.deps.Now().UTC().UnixMilli() >= tr.reach.ArtifactExpiresAtMs {
		return nil
	}
	return tr.reach
}

func (w *diMomentumWorker) publishView(key diMomentumProfileKey, it diMomentumItem, p diMomentumItemProfile, tr *diMomentumTrack, view diMomentumProfileView) {
	snap := w.reachFor(tr, view.State)
	if snap == nil {
		w.deps.Views.publish(key.StrategyID, view)
		return
	}
	w.deps.Mu.RLock()
	defer w.deps.Mu.RUnlock()
	if w.currentLocked(it, p) == "" {
		view.Reach = snap.clone()
		view.binding = &diMomentumReachViewBinding{PositionID: it.Position.PositionID, Side: it.Position.Side, Epoch: p.Epoch, Digest: p.Digest,
			ExpiresAtMs: snap.ArtifactExpiresAtMs}
	}
	w.deps.Views.publish(key.StrategyID, view)
}
