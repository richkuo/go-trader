package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	feedAuthorityV3Capability = "go-trader-capability:feed-weight-record-v3"
	feedAuthorityMembersDir   = "members"
	feedAuthorityDebtsDir     = "debts"
	feedMemberServicePrefix   = "service-"
	feedMemberCommandPrefix   = "command-"
	feedMemberServiceSlots    = 64
	feedMemberCommandSlots    = 128
	feedMemberUnknownAfter    = 2 * feedBudgetWindow
	feedMemberSilentAfter     = 10 * time.Second
	feedDebtWriteWait         = 250 * time.Millisecond
	feedDebtMaxBytes          = 4 << 10
	feedDebtMaxFiles          = 2048
	feedDebtTempAge           = 10 * time.Second
	feedBoundedTxGrace        = 100 * time.Millisecond

	hlSharedWeightEnv     = "GO_TRADER_HL_SHARED_WEIGHT"
	feedWeightInitCommand = "feed-weight-init"

	feedMemberKindScheduler = "scheduler"
	feedMemberKindFeed      = "feed"
)

func hlSharedWeightRequired() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(hlSharedWeightEnv)))
	return v != "" && v != "auto"
}

func feedMemberSlotName(service bool, i int) string {
	if service {
		return fmt.Sprintf("%s%02d", feedMemberServicePrefix, i)
	}
	return fmt.Sprintf("%s%03d", feedMemberCommandPrefix, i)
}

func feedMemberSlotCount(service bool) int {
	if service {
		return feedMemberServiceSlots
	}
	return feedMemberCommandSlots
}

func feedValidMemberSlot(slot string) bool {
	for prefix, width := range map[string]int{feedMemberServicePrefix: 2, feedMemberCommandPrefix: 3} {
		digits, ok := strings.CutPrefix(slot, prefix)
		if !ok || len(digits) != width {
			continue
		}
		n := 0
		for _, c := range digits {
			if c < '0' || c > '9' {
				return false
			}
			n = n*10 + int(c-'0')
		}
		return n < feedMemberSlotCount(prefix == feedMemberServicePrefix)
	}
	return false
}

func feedMemberLockPath(dir, slot string) string {
	return filepath.Join(dir, feedAuthorityMembersDir, slot+".lock")
}

func feedAuthorityDebtDir(dir string) string { return filepath.Join(dir, feedAuthorityDebtsDir) }

func feedMemberLockSlots(dir string) []string {
	entries, err := os.ReadDir(filepath.Join(dir, feedAuthorityMembersDir))
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if slot, ok := strings.CutSuffix(e.Name(), ".lock"); ok && feedValidMemberSlot(slot) {
			out = append(out, slot)
		}
	}
	sort.Strings(out)
	return out
}

func feedAuthorityEvidence(dir string) bool {
	fi, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	if err != nil || !fi.IsDir() {
		return true
	}
	if _, err := os.Lstat(filepath.Join(dir, feedAuthorityRecordName)); !errors.Is(err, os.ErrNotExist) {
		return true
	}
	for _, sub := range []string{feedAuthorityPoliciesDir, feedAuthorityOwnersDir, feedAuthorityMembersDir} {
		if _, err := os.ReadDir(filepath.Join(dir, sub)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return true
		}
	}
	return !feedAuthorityDirEmpty(dir)
}

func (rec *feedAuthRecord) rows() []*feedAuthOwner {
	out := make([]*feedAuthOwner, 0, len(rec.Owners)+len(rec.Members))
	for _, k := range rec.sortedOwnerKeys() {
		out = append(out, rec.Owners[k])
	}
	for _, k := range rec.sortedMemberSlots() {
		out = append(out, rec.Members[k])
	}
	return out
}

func (rec *feedAuthRecord) allRows() map[string]*feedAuthOwner {
	out := make(map[string]*feedAuthOwner, len(rec.Owners)+len(rec.Members))
	for k, o := range rec.Owners {
		out[k] = o
	}
	for k, o := range rec.Members {
		out[k] = o
	}
	return out
}

func (rec *feedAuthRecord) sortedMemberSlots() []string {
	slots := make([]string, 0, len(rec.Members))
	for k := range rec.Members {
		slots = append(slots, k)
	}
	sort.Strings(slots)
	return slots
}

func (rec *feedAuthRecord) chargesByID() map[string]*feedAuthCharge {
	out := map[string]*feedAuthCharge{}
	for _, o := range rec.rows() {
		for _, c := range o.Charges {
			out[c.ID] = c
		}
	}
	return out
}

func (a *feedWeightAuthority) isMember() bool { return a.memberFlag.Load() }

func (a *feedWeightAuthority) label() string {
	if text := a.labelText.Load(); text != nil {
		return *text
	}
	return a.key
}

func (a *feedWeightAuthority) setLabel(text string) { a.labelText.Store(&text) }

func (a *feedWeightAuthority) ownRow(rec *feedAuthRecord) *feedAuthOwner {
	if a.isMember() {
		return rec.Members[a.slot]
	}
	return rec.Owners[a.key]
}

func (a *feedWeightAuthority) heapTime() *feedAnchoredClock {
	a.stateMu.Lock()
	defer a.stateMu.Unlock()
	return a.heapClock
}

func (a *feedWeightAuthority) noteLockWait(d time.Duration) {
	a.lockWait = d
	a.maxLockWait = max(a.maxLockWait, d)
}

func (a *feedWeightAuthority) missingRefusal() *feedWeightRefusal {
	if a.mayCreate || !a.isMember() && !hlSharedWeightRequired() {
		return nil
	}
	if _, err := os.Lstat(a.dir); errors.Is(err, os.ErrNotExist) {
		return feedSharedRefusal(feedWeightCauseSharedStorage, a.absentDetail("directory "+a.dir))
	}
	return nil
}

func (a *feedWeightAuthority) requiredRefusal(op string) *feedWeightRefusal {
	if a.mayCreate || !a.isMember() && !hlSharedWeightRequired() {
		return nil
	}
	return feedSharedRefusal(feedWeightCauseSharedStorage, a.absentDetail("record "+a.recordPath()))
}

func (a *feedWeightAuthority) absentDetail(what string) string {
	if hlSharedWeightRequired() {
		return fmt.Sprintf("the shared weight %s does not exist and %s=required forbids a new one; check that this program uses the shared volume, or run go-trader %s once as the service account", what, hlSharedWeightEnv, feedWeightInitCommand)
	}
	return fmt.Sprintf("the shared weight %s is gone; restore it, or restart this program to run without shared accounting", what)
}

type feedTxCall struct {
	mu   sync.Mutex
	gone bool
}

func (t *feedAuthTx) commitFor(fn func()) {
	call := t.call
	t.onCommit = append(t.onCommit, func() {
		if call == nil {
			fn()
			return
		}
		call.mu.Lock()
		defer call.mu.Unlock()
		if !call.gone {
			fn()
		}
	})
}

func (a *feedWeightAuthority) boundedTx(ctx context.Context, op string, wait time.Duration, fn func(t *feedAuthTx) error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	cancel := func() {}
	if op == feedAuthorityMustSendOp {
		ctx, cancel = context.WithTimeout(ctx, wait)
	}
	call := &feedTxCall{}
	done := make(chan error, 1)
	go func() {
		defer cancel()
		done <- a.tx(ctx, op, func(t *feedAuthTx) error {
			t.call = call
			return fn(t)
		})
	}()
	timer := time.NewTimer(wait + feedBoundedTxGrace)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-timer.C:
	}
	call.mu.Lock()
	defer call.mu.Unlock()
	select {
	case err := <-done:
		return err
	default:
	}
	call.gone = true
	return feedSharedRefusal(feedWeightCauseSharedStorage, fmt.Sprintf("the shared weight transaction %s did not finish within %s", op, wait))
}

type feedSlotHold struct {
	slot     string
	lifetime *os.File
}

func (a *feedWeightAuthority) slotHold() *feedSlotHold {
	if !a.isMember() || !a.registered {
		return nil
	}
	return &feedSlotHold{slot: a.slot, lifetime: a.lifetime}
}

func (t *feedAuthTx) takeMember(h *feedSlotHold) *feedAuthOwner {
	if h == nil {
		return nil
	}
	row := t.rec.Members[h.slot]
	delete(t.rec.Members, h.slot)
	return row
}

func (a *feedWeightAuthority) leaveMember(h *feedSlotHold) {
	if !a.isMember() {
		return
	}
	a.memberFlag.Store(false)
	a.setLabel(a.key)
	a.slot = ""
	if h != nil && h.lifetime != nil {
		h.lifetime.Close()
	}
}

func newFeedWeightMember(role, kind, configPath string, service bool, logf func(string, ...any)) *feedWeightAuthority {
	a := newFeedWeightAuthority(role, configPath, logf)
	a.memberFlag.Store(true)
	a.kind, a.service = kind, service
	if strings.HasPrefix(kind, "tool") {
		a.configPath = ""
	}
	a.setLabel("member")
	return a
}

func (a *feedWeightAuthority) ownerIdentity() feedAuthIdentity {
	return feedAuthIdentity{Role: a.role, ConfigPath: a.configPath, Incarnation: a.incarnation, PID: a.pid, StartedWall: feedWallString(a.startedWall)}
}

func (a *feedWeightAuthority) claimSlot(rows map[string]*feedAuthOwner) (string, *os.File, feedFileID, *feedWeightRefusal) {
	total := feedMemberSlotCount(a.service)
	for i := 0; i < 2*total; i++ {
		slot := feedMemberSlotName(a.service, i%total)
		if i < total && rows[slot] != nil {
			continue
		}
		path := feedMemberLockPath(a.dir, slot)
		f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return "", nil, feedFileID{}, feedSharedRefusal(feedWeightCauseSharedStorage, fmt.Sprintf("open member lock %s: %v", path, err))
		}
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if errors.Is(err, syscall.EWOULDBLOCK) {
			f.Close()
			continue
		}
		if err == nil {
			if fi, serr := f.Stat(); serr == nil {
				if id, ok := feedFileIDOf(fi); ok {
					return slot, f, id, nil
				}
			}
			err = errors.New("it cannot be identified")
		}
		f.Close()
		return "", nil, feedFileID{}, feedSharedRefusal(feedWeightCauseSharedStorage, fmt.Sprintf("member lock %s: %v", path, err))
	}
	class := "command"
	if a.service {
		class = "service"
	}
	return "", nil, feedFileID{}, feedSharedRefusal(feedWeightCauseSharedSlots, fmt.Sprintf("all %d %s slots of the shared weight record are in use; ordinary sends wait for a free slot", total, class))
}

func (a *feedWeightAuthority) registerMemberLocked(ctx context.Context) error {
	if a.registered || a.stopped {
		return nil
	}
	err := a.txLocked(ctx, "register", func(t *feedAuthTx) error {
		slot, f, id, r := a.claimSlot(t.rec.Members)
		if r != nil {
			return r
		}
		t.onFinally = append(t.onFinally, func() {
			if a.lifetime != f {
				f.Close()
			}
		})
		me := &feedAuthOwner{Bounds: map[string]*feedAuthBound{}, Permits: []*feedAuthPermit{}, Charges: []*feedAuthCharge{}}
		if prev := t.rec.Members[slot]; prev != nil {
			if n := t.convertPermits(prev, nil); n > 0 {
				t.logLine("[feed-weight-shared] member=%s previous incarnation %s left %d unresolved permit(s); kept as full charges", slot, prev.Incarnation, n)
			}
			t.endParticipant(slot, prev)
			me.Charges = prev.Charges
		}
		t.readoptHeap(me)
		me.applyIdentity(a.identity())
		me.StartedWall, me.Active, me.EpochID, me.LastNs, me.Demand = feedWallString(a.startedWall), true, t.rec.EpochID, t.now.Ns, a.currentDemand()
		t.rec.Members[slot] = me
		t.dirty = true
		t.onCommit = append(t.onCommit, func() {
			a.slot, a.lifetime, a.lifetimeID = slot, f, id
			a.registered, a.registerErr = true, nil
			a.setLabel(slot)
		})
		t.logLine("[feed-weight-shared] joined the shared weight record: member=%s kind=%s config=%s incarnation=%s directory=%s clock=%s", slot, a.kind, a.configPath, a.incarnation, a.dir, feedBootClockSource)
		return nil
	})
	if err != nil {
		known := a.registerErr != nil && a.registerErr.Error() == err.Error()
		a.registerErr = err
		a.viewMu.Lock()
		if a.view.status.Registry == "ok" || a.view.status.Registry == "" {
			a.view.status.Registry = "unregistered"
		}
		a.view.status.LastRefusal = err.Error()
		a.viewMu.Unlock()
		if !known {
			a.logf("[feed-weight-shared] WARN: kind=%s cannot join the shared weight record at %s (%v); ordinary Hyperliquid requests stay unsent and protection is sent outside the record", a.kind, a.dir, err)
		}
	}
	return err
}

func (a *feedWeightAuthority) memberHeartbeatLocked(ctx context.Context) {
	if a.registered && a.lifetime != nil {
		cur, err := os.Lstat(feedMemberLockPath(a.dir, a.slot))
		id, ok := feedFileID{}, false
		if err == nil {
			id, ok = feedFileIDOf(cur)
		}
		if !ok || id != a.lifetimeID {
			a.logf("[feed-weight-shared] CRITICAL: member=%s lock %s no longer names the held lock file; this program takes a new slot", a.slot, feedMemberLockPath(a.dir, a.slot))
			a.lifetime.Close()
			a.lifetime, a.registered = nil, false
			a.setLabel("member")
		}
	}
	if !a.registered {
		if a.registerMemberLocked(ctx) == nil {
			a.wakeLedgers()
		}
		return
	}
	if err := a.txLocked(ctx, "heartbeat", nil); err != nil {
		a.logf("[feed-weight-shared] member=%s heartbeat: %v", a.label(), err)
	}
	a.wakeLedgers()
}

func (t *feedAuthTx) stampActivity() {
	a := t.a
	if !a.registered {
		return
	}
	me := t.owner()
	if me == nil || me.Incarnation != a.incarnation || !me.Active {
		return
	}
	if d := a.currentDemand(); d != nil && !me.Demand.equal(d) {
		me.Demand = d
		t.dirty = true
	}
	if t.op == "heartbeat" {
		t.dirty = true
	}
	if t.dirty {
		me.LastNs = t.now.Ns
	}
}

func (t *feedAuthTx) holdUncertain(why string) {
	until := t.now.Ns + int64(feedBudgetWindow)
	if until <= t.rec.UncertainUntilNs {
		return
	}
	t.rec.UncertainUntilNs, t.rec.UncertainReason = until, why
	t.dirty = true
	t.logLine("[feed-weight-shared] uncertain use (%s): ordinary sends are held until %s", why, feedWallString(t.now.Wall.Add(feedBudgetWindow)))
}

func (t *feedAuthTx) endParticipant(key string, o *feedAuthOwner) {
	if last := t.a.lastTxNs; o.Active && last > 0 && o.LastNs > 0 && t.now.Ns-last <= int64(feedMemberSilentAfter) && last-o.LastNs > int64(feedMemberSilentAfter) {
		t.holdUncertain(fmt.Sprintf("participant %s was alive and could not write the record before it stopped", key))
	}
	t.chargeOps(key, o, nil)
	o.Demand = nil
}

func (t *feedAuthTx) chargeOps(key string, o *feedAuthOwner, only func(*feedAuthOp) bool) {
	kept := o.Ops[:0]
	for _, op := range o.Ops {
		if only != nil && !only(op) {
			kept = append(kept, op)
			continue
		}
		if rest := op.Bound - op.Charged; rest > 0 {
			o.Charges = append(o.Charges, &feedAuthCharge{ID: op.ID + "-bound", Host: op.Host, Weight: rest, AtNs: t.now.Ns, AtWall: feedWallString(t.now.Wall)})
		}
		t.dirty = true
		t.holdUncertain(fmt.Sprintf("a protective operation of participant %s can send without the record", key))
	}
	o.Ops = kept
}

func (t *feedAuthTx) sweepMembers() {
	a := t.a
	for _, slot := range t.rec.sortedMemberSlots() {
		o := t.rec.Members[slot]
		if !o.Active || a.isMember() && a.registered && slot == a.slot {
			continue
		}
		state, detail := feedProbeLock(feedMemberLockPath(a.dir, slot), false)
		switch {
		case state == feedOwnerDead:
			t.memberDied(slot, o, "lifetime lock free")
		case state == feedOwnerUnknown && t.now.Ns-o.LastNs > int64(feedMemberUnknownAfter):
			t.memberDied(slot, o, detail)
		}
	}
}

func (t *feedAuthTx) memberDied(slot string, o *feedAuthOwner, why string) {
	n := t.convertPermits(o, nil)
	t.endParticipant(slot, o)
	o.Active, o.StoppedNs = false, t.now.Ns
	t.dirty = true
	t.logLine("[feed-weight-shared] member=%s kind=%s stopped (%s): %d unresolved permit(s) kept as full charges, unexpired charges kept", slot, o.Role, why, n)
}

func (t *feedAuthTx) pruneMembers(cut int64) {
	for slot, o := range t.rec.Members {
		kept := o.Charges[:0]
		for _, c := range o.Charges {
			if c.AtNs > cut {
				kept = append(kept, c)
			}
		}
		if len(kept) != len(o.Charges) {
			t.dirty = true
		}
		o.Charges = kept
		if !o.Active && len(o.Permits) == 0 && len(o.Charges) == 0 {
			delete(t.rec.Members, slot)
			t.dirty = true
		}
	}
}

type feedAuthOp struct {
	ID      string `json:"id"`
	Host    string `json:"host"`
	Bound   int    `json:"bound"`
	Charged int    `json:"charged"`
}

func (t *feedAuthTx) noteOpAdmission(me *feedAuthOwner, p *feedRequestPermit) {
	if p.op == nil {
		return
	}
	var row *feedAuthOp
	for _, op := range me.Ops {
		if op.ID == p.op.id && op.Host == p.host {
			row = op
		}
	}
	if row == nil {
		row = &feedAuthOp{ID: p.op.id, Host: p.host, Bound: p.op.bound}
		me.Ops = append(me.Ops, row)
	}
	row.Charged = min(row.Charged+p.cost, feedAuthorityMaxDebt)
	op := p.op
	t.commitFor(func() { op.recorded.Store(true) })
}

func (a *feedWeightAuthority) closeOp(op *hlChildOp, broken bool) {
	if op == nil || !op.recorded.Load() {
		return
	}
	err := a.boundedTx(context.Background(), "op_end", feedAuthorityOrdinaryWait, func(t *feedAuthTx) error {
		me := t.owner()
		if me == nil {
			return nil
		}
		mine := func(row *feedAuthOp) bool { return row.ID == op.id }
		if broken {
			t.chargeOps(a.label(), me, mine)
			return nil
		}
		kept := me.Ops[:0]
		for _, row := range me.Ops {
			if !mine(row) {
				kept = append(kept, row)
			}
		}
		if len(kept) != len(me.Ops) {
			t.dirty = true
		}
		me.Ops = kept
		return nil
	})
	if err != nil {
		a.logf("[feed-weight-shared] member=%s could not close the operation bound %s: %v", a.label(), op.id, err)
	}
}

type feedAuthDebt struct {
	Version     int    `json:"version"`
	ID          string `json:"id"`
	Host        string `json:"host"`
	Weight      int    `json:"weight"`
	BootID      string `json:"boot_id"`
	AtNs        int64  `json:"at_boot_ns"`
	Participant string `json:"participant"`
	Incarnation string `json:"incarnation"`
	Protective  bool   `json:"protective,omitempty"`
	Action      bool   `json:"action,omitempty"`
}

func (d *feedAuthDebt) valid(name string) bool {
	return d.Version == 1 && d.ID != "" && d.ID+".json" == name && d.Host != "" && len(d.Host) <= 256 && feedWeightInRange(d.Weight, feedAuthorityMaxDebt) && d.AtNs >= 0
}

func (a *feedWeightAuthority) cleanStaleDebtTemps() {
	entries, err := os.ReadDir(feedAuthorityDebtDir(a.dir))
	if err != nil {
		return
	}
	for _, e := range entries {
		if !strings.Contains(e.Name(), ".json.tmp-") {
			continue
		}
		if fi, err := e.Info(); err == nil && time.Since(fi.ModTime()) > feedDebtTempAge {
			os.Remove(filepath.Join(feedAuthorityDebtDir(a.dir), e.Name()))
		}
	}
}

func (a *feedWeightAuthority) pauseOutsideRecord(host string) error {
	now, err := readFeedBoot(a.clock)
	if err != nil {
		return nil
	}
	until := int64(0)
	if pp, ok := a.pendingPauses()[host]; ok {
		until = pp.UntilNs
	}
	if rec, state, _, refusal := loadFeedAuthRecord(a.recordPath(), true); refusal == nil && (state == feedAuthLoadOK || state == feedAuthLoadPrevious) && rec.BootID == now.Boot {
		if h := rec.Hosts[host]; h != nil {
			until = max(until, h.PauseUntilNs)
		}
	}
	if until <= now.Ns || until > now.Ns+int64(feedRateLimitPause) {
		return nil
	}
	return &feedHostPausedError{Host: host, Until: a.heapTimeOf(until, now)}
}

func (a *feedWeightAuthority) writeDebt(p *feedRequestPermit) error {
	if err := feedAuthorityHookAt("debt"); err != nil {
		return err
	}
	now, err := readFeedBoot(a.clock)
	if err != nil {
		return err
	}
	data, err := json.Marshal(feedAuthDebt{Version: 1, ID: p.id, Host: p.host, Weight: p.cost, BootID: now.Boot, AtNs: now.Ns,
		Participant: a.label(), Incarnation: a.incarnation, Protective: p.protective, Action: p.action})
	if err != nil {
		return err
	}
	return feedAuthorityWriteFileAtomic(feedAuthorityDebtDir(a.dir), p.id+".json", data, false)
}

func feedBounded(wait time.Duration, fn func() error) error {
	done := make(chan error, 1)
	go func() { done <- fn() }()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-timer.C:
		return fmt.Errorf("it did not finish within %s", wait)
	}
}

func (a *feedWeightAuthority) beforeUnrecorded(p *feedRequestPermit) error {
	var paused *feedHostPausedError
	if err := feedBounded(feedDebtWriteWait, func() error { return a.pauseOutsideRecord(p.host) }); errors.As(err, &paused) {
		return paused
	}
	debt := *p
	if err := feedBounded(feedDebtWriteWait, func() error { return a.writeDebt(&debt) }); err != nil {
		detail := fmt.Sprintf("weight %d of request type %s is not recorded and other programs cannot see it: %v", p.cost, p.reqType, err)
		a.logf("[feed-weight-shared] CRITICAL: participant=%s %s", a.label(), detail)
		a.reportMu.Lock()
		if a.unrecordedDetail != "" {
			a.unrecordedDetail += "; " + detail
		}
		a.reportMu.Unlock()
	}
	return nil
}

func (t *feedAuthTx) absorbDebts() {
	a := t.a
	dir := feedAuthorityDebtDir(a.dir)
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) == 0 {
		return
	}
	me := t.owner()
	if !a.registered || me == nil {
		return
	}
	charged := t.rec.chargesByID()
	open := map[string]bool{}
	byIncarnation := map[string]*feedAuthOwner{}
	for _, o := range t.rec.rows() {
		for _, p := range o.Permits {
			open[p.ID] = true
		}
		if o.Active {
			byIncarnation[o.Incarnation] = o
		}
	}
	var done []string
	added := 0
	for i, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".json") || strings.Contains(name, ".tmp-") {
			continue
		}
		if i >= feedDebtMaxFiles {
			t.holdUncertain("more unrecorded protective requests exist than one transaction can read")
			break
		}
		path := filepath.Join(dir, name)
		d, err := readFeedDebt(path, name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		done = append(done, path)
		if err != nil {
			t.holdUncertain(fmt.Sprintf("the unrecorded request file %s is unreadable: %v", name, err))
			continue
		}
		age := t.now.Ns - d.AtNs
		if d.BootID != t.now.Boot || age >= int64(feedBudgetWindow) {
			continue
		}
		row := byIncarnation[d.Incarnation]
		if row == nil {
			t.holdUncertain(fmt.Sprintf("participant %s stopped while it sent protection outside the record", d.Participant))
		}
		if charged[d.ID] != nil || open[d.ID] {
			continue
		}
		c := &feedAuthCharge{ID: d.ID, Host: d.Host, Weight: d.Weight, AtNs: min(d.AtNs, t.now.Ns), AtWall: feedWallString(t.now.Wall.Add(-time.Duration(max(age, 0))))}
		if row == nil {
			row = me
		} else {
			c.Protective, c.Action = d.Protective, d.Action
		}
		row.Charges = append(row.Charges, c)
		charged[d.ID] = c
		added += d.Weight
		t.dirty = true
	}
	if len(done) == 0 {
		return
	}
	t.onCommit = append(t.onCommit, func() {
		for _, path := range done {
			os.Remove(path)
		}
		if added > 0 {
			t.logs = append(t.logs, fmt.Sprintf("[feed-weight-shared] participant=%s added weight=%d of protective requests that were sent outside the record", a.label(), added))
		}
	})
}

func readFeedDebt(path, name string) (*feedAuthDebt, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, feedDebtMaxBytes+1))
	if err != nil {
		return nil, err
	}
	var d feedAuthDebt
	if len(raw) > feedDebtMaxBytes || json.Unmarshal(raw, &d) != nil || !d.valid(name) {
		return nil, errors.New("it is not a valid debt file")
	}
	return &d, nil
}

type feedSharedMemberStatus struct {
	Slot       string                  `json:"slot"`
	Kind       string                  `json:"kind"`
	ConfigPath string                  `json:"config_path"`
	PID        int                     `json:"pid"`
	Active     bool                    `json:"active"`
	Pending    int64                   `json:"pending"`
	InFlight   int64                   `json:"in_flight"`
	Charged    int64                   `json:"charged"`
	Debt       int64                   `json:"debt"`
	Operations int                     `json:"operations,omitempty"`
	Demand     *feedSharedDemandStatus `json:"demand,omitempty"`
}

func (a *feedWeightAuthority) memberView(st *feedSharedStatus, rec *feedAuthRecord, now feedBootReading) {
	services, commands := 0, 0
	for _, slot := range rec.sortedMemberSlots() {
		o := rec.Members[slot]
		sum := a.ownerStatus(slot, o)
		ms := feedSharedMemberStatus{Slot: slot, Kind: o.Role, ConfigPath: o.ConfigPath, PID: o.PID, Active: o.Active, Pending: sum.Pending, InFlight: sum.InFlight,
			Charged: sum.Charged, Debt: sum.Debt, Operations: len(o.Ops), Demand: o.Demand.status(now.Ns)}
		st.Members = append(st.Members, ms)
		if o.Active {
			if strings.HasPrefix(slot, feedMemberServicePrefix) {
				services++
			} else {
				commands++
			}
		} else {
			st.StoppedOwnerDebt += sum.Charged
		}
		if a.isMember() && a.registered && slot == a.slot {
			st.Pending, st.InFlight, st.Charged, st.Debt = sum.Pending, sum.InFlight, sum.Charged, sum.Debt
		}
	}
	st.ServiceSlots = fmt.Sprintf("%d/%d", services, feedMemberServiceSlots)
	st.CommandSlots = fmt.Sprintf("%d/%d", commands, feedMemberCommandSlots)
	if rec.UncertainUntilNs > now.Ns {
		st.UncertainUntil = feedWallString(now.Wall.Add(time.Duration(rec.UncertainUntilNs - now.Ns)))
		st.UncertainReason = rec.UncertainReason
	}
	st.StaleDemand = rec.staleDemand(now.Ns, nil)
	st.LockWaitMs, st.MaxLockWaitMs = a.lockWait.Milliseconds(), a.maxLockWait.Milliseconds()
}

type hlWeightParticipation struct {
	mu         sync.Mutex
	configured bool
	stopped    bool
	role       string
	kind       string
	service    bool
	configPath string
	logf       func(string, ...any)
	ledgers    []*feedRequestLedger
	market     *feedRequestLedger
	child      *feedRequestLedger
	demand     *feedAuthDemand
	cancel     context.CancelFunc
	active     atomic.Pointer[feedWeightAuthority]
}

var hlWeight = &hlWeightParticipation{}

func (w *hlWeightParticipation) configure(role, kind, configPath string, service bool, logf func(string, ...any)) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.configured {
		return
	}
	if logf == nil {
		logf = func(format string, a ...any) { fmt.Fprintf(os.Stderr, format+"\n", a...) }
	}
	w.configured, w.role, w.kind, w.configPath, w.service, w.logf = true, role, kind, configPath, service, logf
}

func (w *hlWeightParticipation) participates() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.configured
}

func (w *hlWeightParticipation) sharing() *feedWeightAuthority { return w.active.Load() }

func (w *hlWeightParticipation) adopt(a *feedWeightAuthority) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if prior := w.active.Load(); prior != nil && prior != a {
		w.cancel()
		w.cancel = nil
		go prior.stop()
		for _, l := range prior.ledgerSet() {
			a.attach(l)
		}
	}
	a.service = true
	for _, l := range w.ledgers {
		a.attach(l)
	}
	if w.demand != nil {
		a.setDemand(w.demand)
	}
	w.active.Store(a)
}

func (w *hlWeightParticipation) join(ledgers ...*feedRequestLedger) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, l := range ledgers {
		if l == nil {
			continue
		}
		w.ledgers = append(w.ledgers, l)
		if a := w.active.Load(); a != nil && l.sharedAuthority() == nil {
			a.attach(l)
		}
	}
}

func (w *hlWeightParticipation) setKind(kind string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.active.Load() == nil {
		w.kind = kind
	}
}

func (w *hlWeightParticipation) shared() bool {
	if w.active.Load() != nil {
		return true
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.configured && !w.stopped && (hlSharedWeightRequired() || feedAuthorityEvidence(feedAuthorityDir()))
}

func (w *hlWeightParticipation) ensure() *feedWeightAuthority {
	if a := w.active.Load(); a != nil {
		return a
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if a := w.active.Load(); a != nil {
		return a
	}
	if !w.configured || w.stopped || !hlSharedWeightRequired() && !feedAuthorityEvidence(feedAuthorityDir()) {
		return nil
	}
	a := newFeedWeightMember(w.role, w.kind, w.configPath, w.service, w.logf)
	for _, l := range w.ledgers {
		a.attach(l)
	}
	if w.demand != nil {
		a.setDemand(w.demand)
	}
	ctx, cancel := context.WithCancel(context.Background())
	w.cancel = cancel
	w.active.Store(a)
	go a.runHeartbeat(ctx)
	return a
}

func (w *hlWeightParticipation) start(ctx context.Context) {
	if a := w.ensure(); a != nil && a.isMember() {
		feedBounded(feedAuthorityOrdinaryWait, func() error { return a.tx(ctx, "join", func(*feedAuthTx) error { return nil }) })
	}
	go func() {
		ticker := time.NewTicker(feedAuthorityHeartbeat)
		defer ticker.Stop()
		for w.ensure() == nil {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

func newUnlimitedHLLedger() *feedRequestLedger {
	l := newFeedRequestLedger(nil, false, nil)
	l.closeOnSuccess = true
	l.logf = func(format string, a ...any) { fmt.Fprintf(os.Stderr, format+"\n", a...) }
	return l
}

func (w *hlWeightParticipation) ledgerFor(l *feedRequestLedger) *feedRequestLedger {
	a := w.ensure()
	if a == nil {
		return l
	}
	if l == nil {
		l = w.sharedLedger(&w.market)
	}
	if l.sharedAuthority() == nil {
		a.attach(l)
	}
	return l
}

func (w *hlWeightParticipation) sharedLedger(slot **feedRequestLedger) *feedRequestLedger {
	w.mu.Lock()
	defer w.mu.Unlock()
	if *slot == nil {
		*slot = newUnlimitedHLLedger()
	}
	return *slot
}

func (w *hlWeightParticipation) openLedgers() map[string]*feedRequestLedger {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := map[string]*feedRequestLedger{}
	for name, l := range map[string]*feedRequestLedger{"direct_reads": w.market, "python_children": w.child} {
		if l != nil {
			out[name] = l
		}
	}
	return out
}

func (w *hlWeightParticipation) childLedger() *feedRequestLedger {
	return w.ledgerFor(w.sharedLedger(&w.child))
}

func (w *hlWeightParticipation) publishDemand(d *feedAuthDemand) {
	w.mu.Lock()
	w.demand = d
	w.mu.Unlock()
	if a := w.active.Load(); a != nil {
		a.setDemand(d)
		a.boundedTx(context.Background(), "demand", feedAuthorityOrdinaryWait, func(*feedAuthTx) error { return nil })
	}
}

func (w *hlWeightParticipation) stop() {
	w.mu.Lock()
	w.stopped = true
	a, cancel := w.active.Load(), w.cancel
	w.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if a != nil {
		a.stop()
	}
}
