package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

const (
	settingsJournalQueueSize     = 256
	settingsJournalFlushTimeout  = 3 * time.Second
	settingsJournalGapRestart    = "restart"
	settingsJournalCauseUnknown  = "cause_unknown"
	settingsJournalCauseShutdown = "shutdown"
)

const (
	settingsGapSaveFailed       = "save_failed"
	settingsGapUnknownSource    = "unknown_source"
	settingsGapRevisionUnbound  = "revision_unbound"
	settingsGapMidCycleChange   = "setting_changed_mid_cycle"
	settingsGapDroppedInput     = "dropped_input"
	settingsGapAppendFailed     = "append_failed"
	settingsGapSettingsChanged  = "settings_changed"
	settingsGapSourceChanged    = "source_changed"
	settingsGapCashChange       = "out_of_ledger_cash_change"
	settingsGapNotDue           = "not_due"
	settingsGapAdoptionPending  = "adoption_pending"
	settingsGapOwnerRetired     = "owner_retired"
	settingsGapOwnerUnavailable = "owner_unavailable"
	settingsGapUnobservedRun    = "unobserved_run"
	settingsGapStampFailed      = "state_stamp_failed"
)

type settingsJournalInputKind int

const (
	settingsInputRevision settingsJournalInputKind = iota + 1
	settingsInputBoundary
	settingsInputCash
	settingsInputRetire
	settingsInputRoster
	settingsInputFlush
	settingsInputSync
	settingsInputCapture
)

type settingsJournalOwnerRef struct {
	StrategyID string
	Role       storageRole
	StorageID  string
	Partition  string
	Platform   string
	Type       string
}

type settingsJournalRevisionInput struct {
	Ref              settingsJournalOwnerRef
	Seq              int64
	BookLoaded       bool
	Cause            string
	AdoptedAt        time.Time
	Generation       int64
	ProjectionJSON   []byte
	ProjectionDigest string
}

type settingsJournalBoundaryOwner struct {
	Ref              settingsJournalOwnerRef
	Seq              int64
	ProjectionDigest string
	BookCash         float64
	Unstable         string
	Control          *settingsJournalControlSpan
	Engine           *settingsJournalEngineSpan
}

type settingsJournalBoundaryInput struct {
	Generation int64
	Cycle      int64
	At         time.Time
	Owners     []settingsJournalBoundaryOwner
	SaveErr    map[storageRole]string
	Views      map[storageRole]*settingsJournalPinnedView
	ViewReason map[storageRole]string
	Commits    map[storageRole]*stateCommitRef
	Anchors    map[storageRole]*settingsJournalAnchorJob
}

type settingsJournalCashInput struct {
	Ref    settingsJournalOwnerRef
	Seq    int64
	At     time.Time
	Reason string
	Before *float64
	After  float64
}

type settingsJournalRetireInput struct {
	Ref    settingsJournalOwnerRef
	Seq    int64
	At     time.Time
	Reason string
}

type settingsJournalInput struct {
	kind     settingsJournalInputKind
	revision *settingsJournalRevisionInput
	boundary *settingsJournalBoundaryInput
	cash     *settingsJournalCashInput
	retire   *settingsJournalRetireInput
	roster   map[storageRole]map[string]bool
	sync     string
	done     chan struct{}
	capture  *settingsJournalCaptureInput
}

func (b *settingsJournalBoundaryInput) release() {
	for _, v := range b.Views {
		v.release()
	}
	for _, a := range b.Anchors {
		a.abandon()
	}
}

func (in settingsJournalInput) release() {
	if in.boundary != nil {
		in.boundary.release()
	}
}

type settingsJournalCurrent struct {
	ref    settingsJournalOwnerRef
	digest string
	raw    []byte
}

type settingsJournalFileStatus struct {
	Role      string                      `json:"role"`
	Available bool                        `json:"available"`
	Reason    string                      `json:"reason,omitempty"`
	Path      string                      `json:"path,omitempty"`
	JournalID string                      `json:"journal_id,omitempty"`
	Phase     string                      `json:"phase,omitempty"`
	Pair      string                      `json:"pair,omitempty"`
	SizeBytes int64                       `json:"size_bytes"`
	LogBytes  int64                       `json:"log_bytes"`
	Limit     int64                       `json:"limit_bytes"`
	LastPrune *settingsJournalPruneStatus `json:"last_prune,omitempty"`
}

type settingsJournalSegmentView struct {
	RunID        string `json:"run_id"`
	StartSeq     int64  `json:"start_boundary_seq"`
	StartAt      string `json:"start_at"`
	LastSeq      int64  `json:"last_boundary_seq"`
	LastAt       string `json:"last_boundary_at"`
	Boundaries   int64  `json:"boundaries"`
	Anchor       string `json:"cash_anchor"`
	AnchorReason string `json:"cash_anchor_reason,omitempty"`
}

type settingsJournalSealView struct {
	RunID           string `json:"run_id"`
	BoundarySeq     int64  `json:"boundary_seq"`
	BoundaryAt      string `json:"boundary_at"`
	SegmentStartSeq int64  `json:"segment_start_seq"`
	Generation      int64  `json:"generation"`
	RecordDigest    string `json:"record_digest"`
}

type settingsJournalGapView struct {
	Reason          string `json:"reason"`
	Cause           string `json:"cause,omitempty"`
	At              string `json:"at"`
	LastBoundarySeq int64  `json:"last_boundary_seq"`
	Persisted       bool   `json:"persisted"`
}

type settingsJournalControlView struct {
	SpanSeq     int64    `json:"span_seq,omitempty"`
	BoundarySeq int64    `json:"boundary_seq,omitempty"`
	CoveredFrom string   `json:"covered_from,omitempty"`
	CoveredTo   string   `json:"covered_to,omitempty"`
	Passes      int      `json:"passes,omitempty"`
	Status      string   `json:"status,omitempty"`
	Breaks      []string `json:"breaks,omitempty"`
	Acted       []string `json:"acted_controls,omitempty"`
	LostSpans   int64    `json:"lost_spans"`
	LastLoss    string   `json:"last_loss,omitempty"`
}

type settingsJournalStrategyView struct {
	Available         bool                            `json:"available"`
	Unavailable       string                          `json:"unavailable_reason,omitempty"`
	Role              string                          `json:"state_file,omitempty"`
	OwnerKey          string                          `json:"owner_key,omitempty"`
	OwnerBinding      string                          `json:"owner_binding,omitempty"`
	RevisionSeq       int64                           `json:"revision_seq,omitempty"`
	ProjectionDigest  string                          `json:"projection_digest,omitempty"`
	RevisionCause     string                          `json:"revision_cause,omitempty"`
	RevisionAdoptedAt string                          `json:"revision_adopted_at,omitempty"`
	RevisionStatus    string                          `json:"revision_status,omitempty"`
	OpenSegment       *settingsJournalSegmentView     `json:"open_segment,omitempty"`
	LastSealed        *settingsJournalSealView        `json:"last_sealed,omitempty"`
	PendingTail       *settingsJournalPendingTailView `json:"pending_tail,omitempty"`
	LastGap           *settingsJournalGapView         `json:"last_gap,omitempty"`
	PendingCashEvents int                             `json:"pending_cash_events,omitempty"`
	ControlProof      *settingsJournalControlView     `json:"control_proof,omitempty"`
	Generation        int64                           `json:"generation,omitempty"`
	ProcessedSeq      int64                           `json:"-"`
}

type settingsJournalStatus struct {
	RunID           string                      `json:"run_id"`
	Generation      int64                       `json:"generation"`
	AdoptionPending bool                        `json:"adoption_pending"`
	SourceCommit    string                      `json:"source_commit"`
	ProjectionVer   int                         `json:"projection_version"`
	Files           []settingsJournalFileStatus `json:"files"`
	DroppedInputs   int64                       `json:"dropped_inputs,omitempty"`
	RetentionDays   int64                       `json:"retention_days,omitempty"`
}

type settingsJournal struct {
	store    *StateStore
	runID    string
	source   string
	coalesce time.Duration
	files    map[storageRole]*settingsJournalFile
	order    []storageRole
	queue    chan settingsJournalInput
	stopped  chan struct{}
	closed   atomic.Bool
	dropped  atomic.Int64

	capturing atomic.Bool
	endpoint  net.Listener

	cmu        sync.Mutex
	generation int64
	adopting   bool
	seq        map[string]int64
	boundaries map[string]int64
	current    map[string]settingsJournalCurrent
	retry      map[string]*settingsJournalRevisionInput
	retired    map[string]bool

	vmu  sync.Mutex
	view map[string]settingsJournalStrategyView

	worker   *settingsJournalWorker
	controls *controlObserver
	engines  *engineObserver

	retentionDays atomic.Int64
	pruneLimits   settingsJournalPruneLimits
	pruned        map[storageRole]settingsJournalPruneStatus

	life    context.Context
	halt    context.CancelFunc
	anchors *settingsJournalAnchors
}

func settingsJournalSourceCommit() string {
	if rev := ledgerVerifiedRevision(); rev != nil {
		return *rev
	}
	return ""
}

func newSettingsJournalRunID() string {
	return fmt.Sprintf("%s-%d-%s", time.Now().UTC().Format("20060102T150405Z"), os.Getpid(), randomSettingsJournalID()[:8])
}

func startSettingsJournal(store *StateStore, runID string) *settingsJournal {
	j := &settingsJournal{
		store:       store,
		runID:       runID,
		source:      settingsJournalSourceCommit(),
		coalesce:    settingsJournalCoalesceInterval,
		files:       make(map[storageRole]*settingsJournalFile),
		queue:       make(chan settingsJournalInput, settingsJournalQueueSize+1),
		stopped:     make(chan struct{}),
		seq:         make(map[string]int64),
		boundaries:  make(map[string]int64),
		current:     make(map[string]settingsJournalCurrent),
		retry:       make(map[string]*settingsJournalRevisionInput),
		retired:     make(map[string]bool),
		view:        make(map[string]settingsJournalStrategyView),
		controls:    newControlObserver(),
		engines:     newEngineObserver(settingsJournalNow()),
		pruneLimits: settingsJournalPruneTuning,
		pruned:      make(map[storageRole]settingsJournalPruneStatus),
	}
	j.life, j.halt = context.WithCancel(context.Background())
	if store != nil {
		for _, role := range store.order {
			j.files[role] = newSettingsJournalFile(store, role)
			j.order = append(j.order, role)
		}
	}
	j.anchors = newSettingsJournalAnchors(j.life, len(j.order))
	if j.source == "" {
		fmt.Println("[settings-journal] source commit unknown: revisions are recorded but no boundary can seal verified coverage")
	}
	j.worker = newSettingsJournalWorker(j)
	go j.anchors.loop()
	go j.worker.run()
	return j
}

func (j *settingsJournal) active() bool {
	return j != nil && !j.closed.Load()
}

func (j *settingsJournal) awaitOpening(limit time.Duration) {
	if !j.active() {
		return
	}
	for deadline := time.Now().Add(limit); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if !slices.ContainsFunc(j.order, func(role storageRole) bool { return j.files[role].open.Load() == nil }) {
			return
		}
	}
}

func (j *settingsJournal) ownerRef(sc StrategyConfig) (settingsJournalOwnerRef, bool) {
	ref := settingsJournalOwnerRef{StrategyID: sc.ID, Partition: partitionFor(sc).String(), Platform: sc.Platform, Type: sc.Type}
	role, sid, err := j.store.settingsJournalIdentity(sc.ID)
	if err != nil {
		return ref, false
	}
	ref.Role = role
	ref.StorageID = sid
	return ref, true
}

func (j *settingsJournal) nextSeqLocked(id string) int64 {
	j.seq[id]++
	return j.seq[id]
}

func (j *settingsJournal) enqueue(in settingsJournalInput) bool {
	if !j.active() {
		in.release()
		return false
	}
	select {
	case j.queue <- in:
		return true
	default:
		j.dropped.Add(1)
		in.release()
		return false
	}
}

func (j *settingsJournal) adoptLocked(cfg *Config, cause string, bookLoaded map[string]bool, at time.Time) int {
	if cfg == nil {
		return 0
	}
	changed := 0
	var pending []settingsJournalRevisionInput
	for _, sc := range cfg.Strategies {
		ref, ok := j.ownerRef(sc)
		if !ok {
			continue
		}
		raw, digest, err := settingsProjectionCanonical(buildSettingsProjection(cfg, sc))
		if err != nil {
			continue
		}
		cur, seen := j.current[sc.ID]
		if seen && cur.digest == digest && cur.ref == ref {
			continue
		}
		j.current[sc.ID] = settingsJournalCurrent{ref: ref, digest: digest, raw: raw}
		changed++
		pending = append(pending, settingsJournalRevisionInput{
			Ref: ref, BookLoaded: bookLoaded[sc.ID], Cause: cause, AdoptedAt: at,
			ProjectionJSON: raw, ProjectionDigest: digest,
		})
	}
	if changed > 0 {
		j.generation++
	}
	for i := range pending {
		in := pending[i]
		in.Generation = j.generation
		in.Seq = j.nextSeqLocked(in.Ref.StrategyID)
		delete(j.retry, in.Ref.StrategyID)
		if !j.enqueue(settingsJournalInput{kind: settingsInputRevision, revision: &in}) {
			retry := in
			j.retry[in.Ref.StrategyID] = &retry
		}
	}
	return changed
}

func (j *settingsJournal) flushRetriesLocked() {
	ids := make([]string, 0, len(j.retry))
	for id := range j.retry {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		in := *j.retry[id]
		cur, ok := j.current[id]
		if !ok || cur.digest != in.ProjectionDigest {
			delete(j.retry, id)
			continue
		}
		in.Seq = j.nextSeqLocked(id)
		if j.enqueue(settingsJournalInput{kind: settingsInputRevision, revision: &in}) {
			delete(j.retry, id)
		}
	}
}

func (j *settingsJournal) adoptStartup(cfg *Config, bookLoaded map[string]bool) {
	if !j.active() || cfg == nil {
		return
	}
	roster := make(map[storageRole]map[string]bool)
	for _, sc := range cfg.Strategies {
		if ref, ok := j.ownerRef(sc); ok {
			if roster[ref.Role] == nil {
				roster[ref.Role] = make(map[string]bool)
			}
			roster[ref.Role][ref.StorageID] = true
		}
	}
	j.enqueue(settingsJournalInput{kind: settingsInputRoster, roster: roster})
	j.cmu.Lock()
	defer j.cmu.Unlock()
	j.adoptLocked(cfg, "startup", bookLoaded, settingsJournalNow())
	if j.generation == 0 {
		j.generation = 1
	}
}

func (j *settingsJournal) beginAdoption() int64 {
	if !j.active() {
		return 0
	}
	j.controls.noteReload()
	j.cmu.Lock()
	defer j.cmu.Unlock()
	j.adopting = true
	return j.generation
}

func (j *settingsJournal) finishAdoption(cfg *Config, accepted bool) int {
	if !j.active() {
		return 0
	}
	j.cmu.Lock()
	defer j.cmu.Unlock()
	cause := "reload"
	if !accepted {
		cause = "reload_rejected_partial_apply"
	}
	changed := j.adoptLocked(cfg, cause, nil, settingsJournalNow())
	j.adopting = false
	return changed
}

func (j *settingsJournal) captureRuntime(cfg *Config, cause string) int {
	if !j.active() {
		return 0
	}
	j.cmu.Lock()
	defer j.cmu.Unlock()
	j.flushRetriesLocked()
	return j.adoptLocked(cfg, cause, nil, settingsJournalNow())
}

func (j *settingsJournal) noteCash(sc StrategyConfig, reason string, before *float64, after float64) {
	if !j.active() {
		return
	}
	ref, ok := j.ownerRef(sc)
	if !ok {
		return
	}
	j.cmu.Lock()
	in := &settingsJournalCashInput{Ref: ref, Seq: j.nextSeqLocked(sc.ID), At: settingsJournalNow(), Reason: reason, Before: before, After: after}
	j.cmu.Unlock()
	j.enqueue(settingsJournalInput{kind: settingsInputCash, cash: in})
}

func (j *settingsJournal) retire(sc StrategyConfig, reason string) {
	if !j.active() {
		return
	}
	ref, ok := j.ownerRef(sc)
	if !ok {
		return
	}
	j.cmu.Lock()
	j.retired[sc.ID] = true
	in := &settingsJournalRetireInput{Ref: ref, Seq: j.nextSeqLocked(sc.ID), At: settingsJournalNow(), Reason: reason}
	j.cmu.Unlock()
	j.enqueue(settingsJournalInput{kind: settingsInputRetire, retire: in})
}

type settingsJournalCyclePlan struct {
	j       *settingsJournal
	input   *settingsJournalBoundaryInput
	pinRole map[storageRole][]string
	mu      sync.Mutex
}

func (j *settingsJournal) prepareCycle(cfg *Config, due []StrategyConfig, state *AppState, cycle int64) *settingsJournalCyclePlan {
	if !j.active() || cfg == nil || state == nil {
		return nil
	}
	at := settingsJournalNow()
	j.controls.endPass(cfg, state, at)
	j.cmu.Lock()
	defer j.cmu.Unlock()
	if j.adopting {
		return nil
	}
	in := &settingsJournalBoundaryInput{
		Generation: j.generation,
		Cycle:      cycle,
		At:         at,
		SaveErr:    make(map[storageRole]string),
		Views:      make(map[storageRole]*settingsJournalPinnedView),
		ViewReason: make(map[storageRole]string),
		Commits:    make(map[storageRole]*stateCommitRef),
		Anchors:    make(map[storageRole]*settingsJournalAnchorJob),
	}
	plan := &settingsJournalCyclePlan{j: j, input: in, pinRole: make(map[storageRole][]string)}
	byID := strategyConfigByID(cfg.Strategies)
	ids := make([]string, 0, len(due))
	for _, sc := range due {
		ids = append(ids, sc.ID)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if j.retired[id] {
			continue
		}
		sc, ok := byID[id]
		if !ok {
			continue
		}
		cur, ok := j.current[id]
		if !ok {
			continue
		}
		s := state.Strategies[id]
		if s == nil {
			continue
		}
		owner := settingsJournalBoundaryOwner{Ref: cur.ref, ProjectionDigest: cur.digest, BookCash: s.Cash}
		if _, digest, err := settingsProjectionCanonical(buildSettingsProjection(cfg, sc)); err != nil || digest != cur.digest {
			owner.Unstable = settingsGapMidCycleChange
		}
		owner.Control = j.controls.freeze(sc, at, j.generation)
		if engineHistoryApplies(cur.ref.Platform, cur.ref.Type) {
			owner.Engine = j.engines.freeze(id, at)
		}
		in.Owners = append(in.Owners, owner)
		if j.worker.wantsAnchor(id, j.seq[id]) {
			plan.pinRole[cur.ref.Role] = append(plan.pinRole[cur.ref.Role], cur.ref.StorageID)
		}
	}
	if len(in.Owners) == 0 {
		return nil
	}
	return plan
}

func (p *settingsJournalCyclePlan) probe(role storageRole) stateSaveHook {
	if p == nil {
		return nil
	}
	jf := p.j.files[role]
	if jf == nil || jf.pins == nil {
		return nil
	}
	return func(w *sql.Conn, preCommit int64, preErr error, commit *stateCommitRef) {
		var view *settingsJournalPinnedView
		reason := ""
		if len(p.pinRole[role]) > 0 {
			view, reason = jf.pinAfterCommit(w, preCommit, preErr)
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		p.input.Commits[role] = commit
		if view != nil {
			p.input.Views[role] = view
		} else if reason != "" {
			p.input.ViewReason[role] = reason
		}
	}
}

func (p *settingsJournalCyclePlan) startAnchors() {
	for role, view := range p.input.Views {
		delete(p.input.Views, role)
		job, reason := p.j.anchors.submit(role, view, p.pinRole[role], formatTime(p.input.At))
		if job != nil {
			p.input.Anchors[role] = job
		} else {
			p.input.ViewReason[role] = reason
		}
	}
}

func (p *settingsJournalCyclePlan) finish(outcomes map[RiskPartition]error) {
	if p == nil {
		return
	}
	j := p.j
	p.startAnchors()
	for part, err := range outcomes {
		role := j.store.layout.roleForPartition(part)
		msg := ""
		if err != nil {
			msg = err.Error()
		}
		if prev, ok := p.input.SaveErr[role]; ok && prev != "" {
			continue
		}
		p.input.SaveErr[role] = msg
	}
	for i := range p.input.Owners {
		if _, ok := p.input.SaveErr[p.input.Owners[i].Ref.Role]; !ok {
			p.input.SaveErr[p.input.Owners[i].Ref.Role] = "no save outcome for this file"
		}
	}
	j.cmu.Lock()
	j.flushRetriesLocked()
	for i := range p.input.Owners {
		id := p.input.Owners[i].Ref.StrategyID
		p.input.Owners[i].Seq = j.nextSeqLocked(id)
		j.boundaries[id] = p.input.Owners[i].Seq
	}
	j.cmu.Unlock()
	j.enqueue(settingsJournalInput{kind: settingsInputBoundary, boundary: p.input})
}

func (p *settingsJournalCyclePlan) releaseUnused() {
	if p == nil {
		return
	}
	p.input.release()
}

func (j *settingsJournal) close() {
	if j == nil || j.closed.Load() {
		return
	}
	j.halt()
	if j.endpoint != nil {
		j.endpoint.Close()
	}
	done := make(chan struct{})
	select {
	case j.queue <- settingsJournalInput{kind: settingsInputFlush, done: done}:
	case <-time.After(settingsJournalFlushTimeout):
	}
	j.closed.Store(true)
	select {
	case <-done:
		<-j.stopped
		for _, role := range j.order {
			j.files[role].close()
		}
	case <-time.After(settingsJournalFlushTimeout):
		fmt.Fprintln(os.Stderr, "[settings-journal] WARN: shutdown flush timed out; the next start reports the gap cause as unknown")
	}
}

func (j *settingsJournal) status() settingsJournalStatus {
	out := settingsJournalStatus{ProjectionVer: settingsProjectionVersion}
	if j == nil {
		return out
	}
	j.cmu.Lock()
	out.Generation = j.generation
	out.AdoptionPending = j.adopting
	j.cmu.Unlock()
	out.RunID = j.runID
	out.SourceCommit = j.source
	if out.SourceCommit == "" {
		out.SourceCommit = "unknown"
	}
	out.DroppedInputs = j.dropped.Load()
	out.RetentionDays = j.retentionDays.Load()
	for _, role := range j.order {
		jf := j.files[role]
		out.Files = append(out.Files, jf.status(j.lastPrune(role)))
	}
	return out
}

func (j *settingsJournal) publish(id string, v settingsJournalStrategyView) {
	j.vmu.Lock()
	j.view[id] = v
	j.vmu.Unlock()
}

func (j *settingsJournal) strategyView(id string) *settingsJournalStrategyView {
	if j == nil {
		return nil
	}
	j.vmu.Lock()
	v, ok := j.view[id]
	j.vmu.Unlock()
	j.cmu.Lock()
	adopting := j.adopting
	sent := j.seq[id]
	j.cmu.Unlock()
	if !ok {
		return &settingsJournalStrategyView{Unavailable: "no evidence published yet", RevisionStatus: "evidence_pending"}
	}
	switch {
	case adopting:
		v.RevisionStatus = settingsGapAdoptionPending
		v.OpenSegment = nil
	case v.ProcessedSeq < sent:
		v.RevisionStatus = "evidence_pending"
		v.OpenSegment = nil
	default:
		v.RevisionStatus = "current"
	}
	return &v
}

type settingsJournalSnapshot struct {
	RunID      string                                 `json:"run_id"`
	Generation int64                                  `json:"generation"`
	Coherent   bool                                   `json:"coherent"`
	Reason     string                                 `json:"reason,omitempty"`
	Strategies map[string]settingsJournalStrategyView `json:"strategies"`
}

func (j *settingsJournal) Snapshot() settingsJournalSnapshot {
	out := settingsJournalSnapshot{Strategies: map[string]settingsJournalStrategyView{}}
	if j == nil {
		out.Reason = "journal not running"
		return out
	}
	j.cmu.Lock()
	defer j.cmu.Unlock()
	j.vmu.Lock()
	defer j.vmu.Unlock()
	out.RunID = j.runID
	out.Generation = j.generation
	out.Coherent = !j.adopting
	if j.adopting {
		out.Reason = settingsGapAdoptionPending
	}
	ids := make([]string, 0, len(j.view))
	for id := range j.view {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		v := j.view[id]
		if v.ProcessedSeq < j.seq[id] {
			out.Coherent = false
			if out.Reason == "" {
				out.Reason = "evidence_pending"
			}
			v.OpenSegment = nil
		}
		if j.adopting {
			v.OpenSegment = nil
		}
		out.Strategies[id] = v
	}
	return out
}

func (j *settingsJournal) VerifySealedBoundary(id string, seal settingsJournalSealView) error {
	if j == nil {
		return fmt.Errorf("journal not running")
	}
	j.vmu.Lock()
	v, ok := j.view[id]
	j.vmu.Unlock()
	if !ok || v.OwnerKey == "" {
		return fmt.Errorf("strategy %s has no bound journal owner", id)
	}
	jf := j.files[storageRole(v.Role)]
	if jf == nil {
		return fmt.Errorf("no journal for the %s state file", v.Role)
	}
	row, err := jf.boundary(v.OwnerKey, seal.RunID, seal.BoundarySeq)
	if err != nil {
		return err
	}
	if row == nil {
		return fmt.Errorf("boundary %s/%d is not in the journal of the %s state file", seal.RunID, seal.BoundarySeq, v.Role)
	}
	if row.RecordDigest != seal.RecordDigest {
		return fmt.Errorf("boundary %s/%d record digest differs", seal.RunID, seal.BoundarySeq)
	}
	return nil
}

func settingsJournalJSON(v interface{}) string {
	raw, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(raw)
}

type settingsStartupCashStage struct {
	reason string
	cash   map[string]float64
}

func snapshotStrategyCash(state *AppState) map[string]float64 {
	out := make(map[string]float64)
	if state == nil {
		return out
	}
	for id, s := range state.Strategies {
		if s != nil {
			out[id] = s.Cash
		}
	}
	return out
}

func recordStartupCashEvents(j *settingsJournal, cfg *Config, stages []settingsStartupCashStage) {
	if !j.active() || cfg == nil || len(stages) < 2 {
		return
	}
	for _, sc := range cfg.Strategies {
		prev, had := stages[0].cash[sc.ID]
		for _, st := range stages[1:] {
			cur, has := st.cash[sc.ID]
			switch {
			case !had && has:
				j.noteCash(sc, "new_book_seed", nil, cur)
			case had && has && cur != prev:
				before := prev
				j.noteCash(sc, st.reason, &before, cur)
			}
			prev, had = cur, has
		}
	}
}

func recordCashChanges(j *settingsJournal, cfg *Config, before, after map[string]float64, reason string) {
	if !j.active() || cfg == nil {
		return
	}
	for _, sc := range cfg.Strategies {
		b, okB := before[sc.ID]
		a, okA := after[sc.ID]
		if okB && okA && a != b {
			prev := b
			j.noteCash(sc, reason, &prev, a)
		}
	}
}
